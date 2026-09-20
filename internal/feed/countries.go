package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Countries — the one table every relationship layer resolves through.
//
// A bilateral dataset names its two ends however its publisher does: "Korea,
// Rep." here, "South Korea" there, "KOR" in a third, and 410 in a fourth
// (Correlates of War). Before any of them can be joined into a country
// profile they must agree on an identity, and the identity this project uses
// is ISO 3166-1 alpha-3. This table is where a name or a code becomes one.
//
// The World Bank's /v2/country/all answers with 295 rows — every country and
// the Bank's own regional and income aggregates — each carrying the alpha-3,
// the alpha-2, the Bank's name, and THE CAPITAL WITH ITS COORDINATES. That
// last part is the reason to prefer it over any other gazetteer: an arc
// between two states should land on their capitals, not on a centroid the
// geocoder guessed at, and the Bank already knows where Ottawa is.
//
// Aggregates are dropped the same way governance.go drops them: region.id
// of "NA" marks a grouping, and a grouping is not a country.
//
// Loaded once per process in the background, on the SharedScreening /
// SharedGCAT shape: a caller that arrives before the table is ready gets a
// miss, not a wait. Cached on disk for thirty days — the table changes when
// a country changes its name, which is a once-a-decade event.
const (
	countriesCacheFile = "wb-countries.json"
	countriesCacheTTL  = 30 * 24 * time.Hour
	countriesRetry     = 10 * time.Minute
	countriesMinRows   = 150
)

// Country is one row of the shared table.
type Country struct {
	ISO3    string  `json:"iso3"`
	ISO2    string  `json:"iso2"`
	Name    string  `json:"name"`
	Capital string  `json:"capital,omitempty"`
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
	Region  string  `json:"region,omitempty"`
	Income  string  `json:"income,omitempty"`
}

// CountryTable answers name and code lookups. Safe for concurrent use.
type CountryTable struct {
	client *http.Client

	mu     sync.RWMutex
	byISO3 map[string]Country
	byISO2 map[string]string // alpha-2 -> alpha-3
	byName map[string]string // normalised name -> alpha-3
	loaded bool
}

func NewCountryTable() *CountryTable {
	return &CountryTable{
		client: NewClient(60 * time.Second),
		byISO3: map[string]Country{},
		byISO2: map[string]string{},
		byName: map[string]string{},
	}
}

func (t *CountryTable) Loaded() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.loaded
}

func (t *CountryTable) Count() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.byISO3)
}

// ByISO3 answers from the table only.
func (t *CountryTable) ByISO3(iso3 string) (Country, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	c, ok := t.byISO3[strings.ToUpper(strings.TrimSpace(iso3))]
	return c, ok
}

// Resolve accepts an alpha-3, an alpha-2, or a name in any of the spellings
// the statistical sources use, and answers the country. The name path runs
// through govName, so "Korea, Rep." and "South Korea" both resolve to KOR.
func (t *CountryTable) Resolve(s string) (Country, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Country{}, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	up := strings.ToUpper(s)
	if len(up) == 3 {
		if c, ok := t.byISO3[up]; ok {
			return c, true
		}
	}
	if len(up) == 2 {
		if iso3, ok := t.byISO2[up]; ok {
			return t.byISO3[iso3], true
		}
	}
	if iso3, ok := t.byName[countryKey(govName(s))]; ok {
		return t.byISO3[iso3], true
	}
	if iso3, ok := t.byName[countryKey(s)]; ok {
		return t.byISO3[iso3], true
	}
	return Country{}, false
}

// All returns every country, in no particular order.
func (t *CountryTable) All() []Country {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]Country, 0, len(t.byISO3))
	for _, c := range t.byISO3 {
		out = append(out, c)
	}
	return out
}

// countryKey is the normalised form names are indexed under: lower-case,
// diacritics left alone, punctuation and articles dropped.
func countryKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "the ")
	s = strings.NewReplacer(".", "", ",", "", "'", "", "’", "", "-", " ", "&", "and").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

// countryAliases are the spellings the relationship sources use that the
// Bank's table does not: SIPRI, ATOP, UN DESA and AidData each have a house
// style. Keyed by countryKey output. Extend as sources are added — every
// unresolved name in a live test is a candidate for this list.
var countryAliases = map[string]string{
	"united states of america":         "USA",
	"us":                               "USA",
	"uk":                               "GBR",
	"britain":                          "GBR",
	"great britain":                    "GBR",
	"russian federation":               "RUS",
	"south korea":                      "KOR",
	"korea south":                      "KOR",
	"republic of korea":                "KOR",
	"north korea":                      "PRK",
	"korea north":                      "PRK",
	"dprk":                             "PRK",
	"iran":                             "IRN",
	"syria":                            "SYR",
	"laos":                             "LAO",
	"vietnam":                          "VNM",
	"viet nam":                         "VNM",
	"czech republic":                   "CZE",
	"czechia":                          "CZE",
	"turkey":                           "TUR",
	"türkiye":                          "TUR",
	"turkiye":                          "TUR",
	"uae":                              "ARE",
	"united arab emirates":             "ARE",
	"drc":                              "COD",
	"dr congo":                         "COD",
	"democratic republic of congo":     "COD",
	"democratic republic of the congo": "COD",
	"congo democratic republic":        "COD",
	"congo dr":                         "COD",
	"congo kinshasa":                   "COD",
	"congo":                            "COG",
	"republic of congo":                "COG",
	"republic of the congo":            "COG",
	"congo brazzaville":                "COG",
	"congo republic":                   "COG",
	"ivory coast":                      "CIV",
	"cote divoire":                     "CIV",
	"côte divoire":                     "CIV",
	"cabo verde":                       "CPV",
	"cape verde":                       "CPV",
	"eswatini":                         "SWZ",
	"swaziland":                        "SWZ",
	"myanmar":                          "MMR",
	"burma":                            "MMR",
	"macedonia":                        "MKD",
	"north macedonia":                  "MKD",
	"bosnia":                           "BIH",
	"bosnia and herzegovina":           "BIH",
	"bosnia herzegovina":               "BIH",
	"moldova":                          "MDA",
	"republic of moldova":              "MDA",
	"tanzania":                         "TZA",
	"united republic of tanzania":      "TZA",
	"bolivia":                          "BOL",
	"venezuela":                        "VEN",
	"brunei":                           "BRN",
	"gambia":                           "GMB",
	"bahamas":                          "BHS",
	"micronesia":                       "FSM",
	"federated states of micronesia":   "FSM",
	"palestine":                        "PSE",
	"state of palestine":               "PSE",
	"palestinian territories":          "PSE",
	"west bank and gaza":               "PSE",
	"taiwan":                           "TWN",
	"taiwan china":                     "TWN",
	"hong kong":                        "HKG",
	"hong kong sar china":              "HKG",
	"macao":                            "MAC",
	"macau":                            "MAC",
	"kosovo":                           "XKX",
	"east timor":                       "TLS",
	"timor leste":                      "TLS",
	"slovakia":                         "SVK",
	"kyrgyzstan":                       "KGZ",
	"kyrgyz republic":                  "KGZ",
	"egypt":                            "EGY",
	"yemen":                            "YEM",
	"somalia":                          "SOM",
	"saint kitts and nevis":            "KNA",
	"st kitts and nevis":               "KNA",
	"saint lucia":                      "LCA",
	"st lucia":                         "LCA",
	"saint vincent and the grenadines": "VCT",
	"st vincent and the grenadines":    "VCT",
	"united states virgin islands":     "VIR",
	"virgin islands us":                "VIR",
	"china peoples republic of":        "CHN",
	"peoples republic of china":        "CHN",
	"china":                            "CHN",
	"germany federal republic of":      "DEU",
	"german federal republic":          "DEU",
	"united kingdom":                   "GBR",
	"united states":                    "USA",
	"soviet union":                     "RUS", // successor, for datasets that still carry it
	"ussr":                             "RUS",
	"yugoslavia":                       "SRB", // successor state for treaty datasets
	"serbia and montenegro":            "SRB",
	"serbia":                           "SRB",
	"czechoslovakia":                   "CZE",
	"antigua and barbuda":              "ATG",
	"trinidad and tobago":              "TTO",
}

// Refresh downloads and indexes the table.
func (t *CountryTable) Refresh(ctx context.Context) error {
	var rows []Country
	err := cachedJSON("countries", countriesCacheFile, countriesCacheTTL, func() ([]byte, error) {
		return t.collect(ctx)
	}, &rows)
	if err != nil {
		return err
	}
	if len(rows) < countriesMinRows {
		return fmt.Errorf("countries: only %d rows, want at least %d", len(rows), countriesMinRows)
	}
	t.index(rows)
	return nil
}

// NewCountryTableFrom builds a loaded table from rows already in hand —
// for tests, and for any caller that has its own country list.
func NewCountryTableFrom(rows []Country) *CountryTable {
	t := NewCountryTable()
	t.index(rows)
	return t
}

func (t *CountryTable) index(rows []Country) {
	byISO3 := make(map[string]Country, len(rows))
	byISO2 := make(map[string]string, len(rows))
	byName := make(map[string]string, len(rows)*2)
	for _, c := range rows {
		byISO3[c.ISO3] = c
		if c.ISO2 != "" {
			byISO2[c.ISO2] = c.ISO3
		}
		byName[countryKey(c.Name)] = c.ISO3
		byName[countryKey(govName(c.Name))] = c.ISO3
	}
	// Aliases are applied last so a house spelling wins over a Bank spelling
	// that happens to collide, and only for countries the table holds.
	for k, iso3 := range countryAliases {
		if _, ok := byISO3[iso3]; ok {
			byName[k] = iso3
		}
	}
	t.mu.Lock()
	t.byISO3, t.byISO2, t.byName, t.loaded = byISO3, byISO2, byName, true
	t.mu.Unlock()
}

func (t *CountryTable) collect(ctx context.Context) ([]byte, error) {
	b, err := getBody(ctx, t.client, wbCountriesURL, nil)
	if err != nil {
		return nil, err
	}
	var env []json.RawMessage
	if err := json.Unmarshal(b, &env); err != nil || len(env) < 2 {
		return nil, fmt.Errorf("decode %d bytes: not a [meta, data] pair", len(b))
	}
	var raw []struct {
		ID          string `json:"id"`
		ISO2        string `json:"iso2Code"`
		Name        string `json:"name"`
		CapitalCity string `json:"capitalCity"`
		Longitude   string `json:"longitude"`
		Latitude    string `json:"latitude"`
		Region      struct {
			ID    string `json:"id"`
			Value string `json:"value"`
		} `json:"region"`
		Income struct {
			Value string `json:"value"`
		} `json:"incomeLevel"`
	}
	if err := json.Unmarshal(env[1], &raw); err != nil {
		return nil, fmt.Errorf("decode country list: %w", err)
	}
	out := make([]Country, 0, len(raw))
	for _, r := range raw {
		if r.Region.ID == "NA" || len(r.ID) != 3 {
			continue // an aggregate, or a territory the Bank carries without a code
		}
		c := Country{
			ISO3:    r.ID,
			ISO2:    r.ISO2,
			Name:    govName(r.Name),
			Capital: r.CapitalCity,
			Region:  strings.TrimSpace(r.Region.Value),
			Income:  strings.TrimSpace(r.Income.Value),
		}
		// A few real countries carry blank coordinates in the Bank's table
		// (the Channel Islands, for instance). They stay in the table for
		// name resolution and are simply not placeable.
		fmt.Sscanf(r.Latitude, "%f", &c.Lat)
		fmt.Sscanf(r.Longitude, "%f", &c.Lon)
		out = append(out, c)
	}
	if len(out) < countriesMinRows {
		return nil, fmt.Errorf("only %d countries after dropping aggregates — the table changed shape", len(out))
	}
	// THE BANK'S TABLE IS NOT THE WORLD. Taiwan is a party to every arms and
	// trade dataset this project reads and is absent from the Bank's list
	// entirely; the Palestinian territories are present with a blank
	// capital. Both are added or repaired here so a real SIPRI row does not
	// fail like a typo. Coordinates are the capitals.
	seen := map[string]int{}
	for i, c := range out {
		seen[c.ISO3] = i
	}
	for _, extra := range []Country{
		{ISO3: "TWN", ISO2: "TW", Name: "Taiwan", Capital: "Taipei", Lat: 25.033, Lon: 121.565, Region: "East Asia & Pacific", Income: "High income"},
		{ISO3: "PSE", ISO2: "PS", Name: "Palestinian Territories", Capital: "Ramallah", Lat: 31.899, Lon: 35.204, Region: "Middle East & North Africa", Income: "Lower middle income"},
		{ISO3: "XKX", ISO2: "XK", Name: "Kosovo", Capital: "Pristina", Lat: 42.663, Lon: 21.165, Region: "Europe & Central Asia", Income: "Upper middle income"},
	} {
		if i, ok := seen[extra.ISO3]; ok {
			if out[i].Lat == 0 && out[i].Lon == 0 {
				out[i].Capital, out[i].Lat, out[i].Lon = extra.Capital, extra.Lat, extra.Lon
			}
			continue
		}
		out = append(out, extra)
	}
	return json.Marshal(out)
}

// --- shared process-wide instance --------------------------------------------

var (
	sharedCountries     *CountryTable
	sharedCountriesOnce sync.Once
	sharedCountriesMu   sync.Mutex
	sharedCountriesBusy bool
	sharedCountriesTry  time.Time
)

// SharedCountries returns the process-wide table, starting a background load
// if none is loaded, running, or recently failed. Never blocks.
func SharedCountries(log *slog.Logger) *CountryTable {
	sharedCountriesOnce.Do(func() { sharedCountries = NewCountryTable() })
	t := sharedCountries

	sharedCountriesMu.Lock()
	if t.Loaded() || sharedCountriesBusy || time.Since(sharedCountriesTry) < countriesRetry {
		sharedCountriesMu.Unlock()
		return t
	}
	sharedCountriesBusy = true
	sharedCountriesTry = time.Now()
	sharedCountriesMu.Unlock()

	go func() {
		defer func() {
			sharedCountriesMu.Lock()
			sharedCountriesBusy = false
			sharedCountriesMu.Unlock()
		}()
		if err := t.Refresh(context.Background()); err != nil {
			if log != nil {
				log.Warn("country table unavailable; profiles cannot resolve names until the next try",
					"err", err, "retry_in", countriesRetry)
			}
			return
		}
		if log != nil {
			log.Info("country table loaded", "countries", t.Count())
		}
	}()
	return t
}
