package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

// World Bank International Debt Statistics — who owes how much, to whom, and
// whether they can keep paying.
//
// Three headline figures per borrowing country: the external debt stock in
// dollars, that stock as a share of national income, and — the one the layer
// is coloured by — DEBT SERVICE AS A SHARE OF EXPORT EARNINGS. The stock says
// how deep the hole is; the service ratio says how much of every dollar the
// country earns abroad goes straight back out to creditors, which is the
// number that decides whether the next payment is made. Pakistan at 40% and
// El Salvador at 96% are a different situation from India at 10%, whatever
// the stocks say.
//
// The fourth thing is WHO THE CREDITORS ARE. IDS splits public and publicly
// guaranteed debt by creditor class — bilateral (other governments, which in
// this decade largely means China), multilateral (IMF, World Bank, regional
// development banks) and bonds (the market). A country owing mostly to
// multilaterals has a lender that will restructure; one owing mostly to
// bondholders has a lender that will litigate; one owing mostly to a single
// bilateral has a lender with an agenda. Each class is carried as a share of
// the total external stock so that concentration can be read off the mark.
//
// IDS covers the ~120 low- and middle-income countries that report to the
// World Bank's Debtor Reporting System. Rich countries are absent by design,
// not by failure; nobody owes the World Bank a report on France. Country-level
// by nature; the mark goes on the country and says so.
//
// Keyless. Five requests a day, cached as the reduced records.

// THE HEADLINE INDICATORS ARE MIRRORED IN WDI (source 2, the default) and
// answer at the ordinary indicator endpoint. THE CREDITOR BREAKDOWN IS NOT.
// DT.DOD.BLAT.CD, .MLAT.CD and .PBND.CD are all listed under source 6, and
// asking the ordinary endpoint for them — with or without source=6, for one
// country or all — answers HTTP 200 and a one-element envelope reading "The
// indicator was not found. It may have been deleted or archived." They are
// neither. IDS is a four-dimensional dataset, country × series × time ×
// COUNTERPART-AREA (the creditor), and the two-dimensional endpoint has no way
// to say which creditor's slice is wanted, so it reports the series as
// missing. The advanced endpoint under /v2/sources/6/ takes the counterpart
// dimension explicitly; WLD is the all-creditors total, which is the figure
// the printed tables carry.
//
// Both endpoints page. per_page is set far above the row count and the page
// count is checked, because a silently truncated first page is a layer with
// the alphabet's first half in it.
const (
	debtWDIURL       = "https://api.worldbank.org/v2/country/all/indicator/%s?format=json&per_page=20000&date=%d:%d"
	debtIDSURL       = "https://api.worldbank.org/v2/sources/6/country/all/series/%s/counterpart-area/WLD/time/%s?format=json&per_page=20000"
	debtCountriesURL = "https://api.worldbank.org/v2/country?format=json&per_page=400"
)

// Indicator codes. The three headline ones from WDI; the three creditor ones
// from IDS proper, see above.
const (
	debtIndStock        = "DT.DOD.DECT.CD"    // External debt stocks, total (DOD, current US$)
	debtIndService      = "DT.TDS.DECT.EX.ZS" // Total debt service (% of exports of goods, services and primary income)
	debtIndGNI          = "DT.DOD.DECT.GN.ZS" // External debt stocks (% of GNI)
	debtIndBilateral    = "DT.DOD.BLAT.CD"    // PPG, bilateral (DOD, current US$)
	debtIndMultilateral = "DT.DOD.MLAT.CD"    // PPG, multilateral (DOD, current US$)
	debtIndBonds        = "DT.DOD.PBND.CD"    // PPG, bonds (DOD, current US$)
)

const (
	debtCacheFile = "sovereign-debt.json"
	// Twenty hours, under the 24 h interval, so a poll that lands exactly a day
	// after the last one refreshes rather than finding a cache a few
	// milliseconds inside its TTL.
	debtCacheTTL = 20 * time.Hour
	// IDS goes back to 1970. A decade is the trend the series is for; the
	// current year is asked for and comes back null until the vintage that
	// carries it is published, a year or so after the fact.
	debtSeriesFrom = 2014
)

type SovereignDebt struct {
	client *http.Client
	geo    *geocoder
}

func NewSovereignDebt() *SovereignDebt {
	return &SovereignDebt{
		client: NewClient(90 * time.Second),
		geo:    newGeocoder("radar-countries.json"), // shares the country table
	}
}

func (d *SovereignDebt) Name() string { return "sovereign_debt" }

// IDS is published once a year with occasional revisions; WDI's mirror is
// refreshed a few times a year. Daily is enough to notice either within a
// day and costs nothing in between.
func (d *SovereignDebt) Interval() time.Duration { return 24 * time.Hour }

// Five downloads of up to 1.4 MB each — the creditor request alone takes
// fifteen to twenty seconds on the World Bank's side — and then a cold run
// geocodes whatever the shared table has not met, at one Nominatim request a
// second. The displacement and food feeds have usually placed most of the
// hundred and twenty; the rest cost a second each.
func (d *SovereignDebt) Timeout() time.Duration { return 8 * time.Minute }

// debtRecord is what survives the five downloads: one reporting country, six
// indicators, each as year -> value. Coverage differs between them — a
// country with a 2024 stock may have its last service ratio in 2023 — so each
// keeps its own years and "latest" is found per indicator.
type debtRecord struct {
	ISO  string `json:"iso"`  // alpha-3, the id
	ISO2 string `json:"iso2"` // alpha-2, restricts the gazetteer search
	Name string `json:"name"` // World Bank's statistical name

	Service      map[string]float64 `json:"service"` // the series
	Stock        map[string]float64 `json:"stock,omitempty"`
	GNI          map[string]float64 `json:"gni,omitempty"`
	Bilateral    map[string]float64 `json:"bilateral,omitempty"`
	Multilateral map[string]float64 `json:"multilateral,omitempty"`
	Bonds        map[string]float64 `json:"bonds,omitempty"`
}

func (d *SovereignDebt) Fetch(ctx context.Context) ([]Point, error) {
	var records []debtRecord
	if err := cachedJSON("sovereign_debt", debtCacheFile, debtCacheTTL, func() ([]byte, error) {
		recs, err := d.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("sovereign_debt: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	for _, r := range records {
		// No service ratio means nothing to colour by. A handful of reporters
		// publish a stock and no service figure; they are context without a
		// signal and are left out rather than drawn grey.
		ratio, year := latestOf(r.Service)
		if year == "" {
			continue
		}
		name := debtName(r.Name)
		id := debtGeoID(r.ISO, name)
		loc, ok := d.geo.lookup(id)
		if !ok {
			loc, ok = d.geo.resolve(ctx, id, name, strings.ToLower(r.ISO2))
		}
		if !ok {
			slog.Warn("sovereign_debt: country could not be placed", "country", r.Name)
			continue
		}
		props := map[string]any{
			"country":                  name,
			"iso3":                     r.ISO,
			"debt_service_pct_exports": ratio,
			"debt_stress":              debtBand(ratio),
			"year":                     year,
			"series":                   r.Service,
			"series_unit":              "debt service, % of exports of goods, services and primary income",
			"precision":                "country",
		}
		if v, y := latestOf(r.GNI); y != "" {
			props["debt_pct_gni"] = v
		}
		if stock, y := latestOf(r.Stock); y != "" {
			props["debt_stock_usd"] = stock
		}
		// THE SHARES ARE OF THE TOTAL EXTERNAL STOCK, NOT OF EACH OTHER. The
		// three creditor classes cover public and publicly guaranteed debt
		// only; the remainder — IMF credit, commercial bank loans, private
		// non-guaranteed borrowing, short-term trade credit — is real debt
		// with real creditors. Shares that summed to 100 across three classes
		// would say Zambia owes nothing to anyone but governments,
		// development banks and bondholders, which is the opposite of what
		// made its restructuring hard. Numerator and denominator are taken
		// from the same year, the latest the creditor tables reach, which can
		// trail the headline year by a vintage.
		if _, cy := latestOf(r.Bilateral); cy != "" {
			if stock, ok := r.Stock[cy]; ok && stock > 0 {
				for key, series := range map[string]map[string]float64{
					"bilateral_share":    r.Bilateral,
					"multilateral_share": r.Multilateral,
					"bond_share":         r.Bonds,
				} {
					if v, ok := series[cy]; ok {
						props[key] = math.Round(v/stock*1000) / 10
					}
				}
				if cy != year {
					props["creditor_year"] = cy
				}
			}
		}
		points = append(points, Point{
			ID:    "debt-" + r.ISO,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — debt service %.0f%% of exports (%s)", name, ratio, year),
			Time:  now,
			Props: props,
		})
	}
	d.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("sovereign_debt: none of %d countries could be placed", len(records))
	}
	return points, nil
}

// collect makes the five requests and reduces them to one record per
// reporting country. All five must succeed: a vintage assembled from four
// fresh indicators and one that failed would carry shares whose numerator and
// denominator disagree, and cachedJSON serves the previous complete copy on
// failure anyway.
func (d *SovereignDebt) collect(ctx context.Context) ([]debtRecord, error) {
	aggregates, err := d.aggregates(ctx)
	if err != nil {
		return nil, fmt.Errorf("country list: %w", err)
	}
	from, to := debtSeriesFrom, time.Now().UTC().Year()

	byISO := map[string]*debtRecord{}
	record := func(iso, iso2, name string) *debtRecord {
		rec := byISO[iso]
		if rec == nil {
			rec = &debtRecord{ISO: iso, ISO2: iso2, Name: name, Service: map[string]float64{}}
			byISO[iso] = rec
		}
		return rec
	}
	put := func(m *map[string]float64, year string, v float64) {
		if *m == nil {
			*m = map[string]float64{}
		}
		(*m)[year] = v
	}

	headline := []struct {
		code string
		pick func(*debtRecord) *map[string]float64
	}{
		{debtIndService, func(r *debtRecord) *map[string]float64 { return &r.Service }},
		{debtIndStock, func(r *debtRecord) *map[string]float64 { return &r.Stock }},
		{debtIndGNI, func(r *debtRecord) *map[string]float64 { return &r.GNI }},
	}
	for _, h := range headline {
		rows, err := d.indicator(ctx, h.code, from, to)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", h.code, err)
		}
		for _, row := range rows {
			// The income-group aggregates (XD "High income" and friends)
			// carry an alpha-2 id and an EMPTY alpha-3, which is the first
			// filter; the regional and lending-group aggregates carry a real
			// looking alpha-3 (AFE, IDA, LMY) and are caught by the list.
			if row.Value == nil || row.ISO == "" || aggregates[row.ISO] {
				continue
			}
			put(h.pick(record(row.ISO, row.Country.ID, row.Country.Value)), row.Date, *row.Value)
		}
	}
	if len(byISO) == 0 {
		return nil, fmt.Errorf("no countries in the headline indicators")
	}

	cells, err := d.creditors(ctx, from, to)
	if err != nil {
		return nil, fmt.Errorf("creditor breakdown: %w", err)
	}
	for _, c := range cells {
		if c.value == nil || aggregates[c.iso] {
			continue
		}
		// Only countries the headline indicators know. The creditor tables
		// list a few more (small islands with a bilateral loan and no
		// service figure) that have nothing to be drawn by.
		rec := byISO[c.iso]
		if rec == nil {
			continue
		}
		switch c.series {
		case debtIndBilateral:
			put(&rec.Bilateral, c.year, *c.value)
		case debtIndMultilateral:
			put(&rec.Multilateral, c.year, *c.value)
		case debtIndBonds:
			put(&rec.Bonds, c.year, *c.value)
		}
	}

	out := make([]debtRecord, 0, len(byISO))
	for _, r := range byISO {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ISO < out[j].ISO })
	return out, nil
}

// aggregates returns the alpha-3 codes of every "country" in the World Bank's
// list that is a grouping rather than a country: regions, income groups,
// lending categories, the world. They are the first rows of every indicator
// response and would otherwise be drawn as countries.
//
// The indicator rows themselves do not say. The country object on a data row
// is {id, value} and nothing else; the region field that marks an aggregate
// ("NA", "Aggregates") lives only on the country list, so the list is fetched
// once per collect and used as the filter. 78 of its 295 entries are
// aggregates.
func (d *SovereignDebt) aggregates(ctx context.Context) (map[string]bool, error) {
	b, err := getBody(ctx, d.client, debtCountriesURL, nil)
	if err != nil {
		return nil, err
	}
	var env []json.RawMessage
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(env) < 2 {
		return nil, debtEnvelopeError(env)
	}
	var meta struct {
		Pages int `json:"pages"`
	}
	if err := json.Unmarshal(env[0], &meta); err == nil && meta.Pages > 1 {
		return nil, fmt.Errorf("country list paginated into %d pages; raise per_page", meta.Pages)
	}
	var rows []struct {
		ID     string `json:"id"`
		Region struct {
			ID string `json:"id"`
		} `json:"region"`
	}
	if err := json.Unmarshal(env[1], &rows); err != nil {
		return nil, fmt.Errorf("decode country list: %w", err)
	}
	agg := map[string]bool{}
	for _, r := range rows {
		if r.Region.ID == "NA" {
			agg[r.ID] = true
		}
	}
	if len(agg) == 0 {
		return nil, fmt.Errorf("no aggregates among %d countries: the region marker has changed", len(rows))
	}
	return agg, nil
}

// debtRow is one country-year of one indicator at the ordinary endpoint.
// value is null for every year the country has not reported, and there are
// more nulls than numbers: every country is listed for every year asked for.
type debtRow struct {
	Country struct {
		ID    string `json:"id"` // alpha-2
		Value string `json:"value"`
	} `json:"country"`
	ISO   string   `json:"countryiso3code"`
	Date  string   `json:"date"`
	Value *float64 `json:"value"`
}

// indicator fetches one WDI indicator for every country and every year in
// [from, to]. The response is a two-element array, [metadata, rows]; a
// failure is a ONE-element array carrying a message, at HTTP 200.
func (d *SovereignDebt) indicator(ctx context.Context, code string, from, to int) ([]debtRow, error) {
	b, err := getBody(ctx, d.client, fmt.Sprintf(debtWDIURL, code, from, to), nil)
	if err != nil {
		return nil, err
	}
	var env []json.RawMessage
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(env) < 2 {
		return nil, debtEnvelopeError(env)
	}
	var meta struct {
		Pages int `json:"pages"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(env[0], &meta); err == nil && meta.Pages > 1 {
		return nil, fmt.Errorf("%d rows paginated into %d pages; raise per_page", meta.Total, meta.Pages)
	}
	var rows []debtRow
	if err := json.Unmarshal(env[1], &rows); err != nil {
		return nil, fmt.Errorf("decode rows: %w", err)
	}
	return rows, nil
}

// debtEnvelopeError turns the World Bank's error envelope into an error that
// says what it said. The shape is
//
//	[{"message":[{"id":"175","key":"Invalid format","value":"The indicator was not found. ..."}]}]
//
// and it arrives with status 200, so it is the decoder, not the transport,
// that has to notice.
func debtEnvelopeError(env []json.RawMessage) error {
	if len(env) == 0 {
		return fmt.Errorf("empty response")
	}
	var msg struct {
		Message []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"message"`
	}
	if json.Unmarshal(env[0], &msg) == nil && len(msg.Message) > 0 {
		return fmt.Errorf("api: %s: %s", msg.Message[0].Key, msg.Message[0].Value)
	}
	return fmt.Errorf("one-element response with no message")
}

// debtCell is one observation from the advanced endpoint, flattened. The
// wire shape is a list of {concept, id, value} triples per cell in NO FIXED
// ORDER — Country, Time, Series, Counterpart-Area in one response and
// Country, Counterpart-Area, Series, Time in another — so each is read by
// its concept name.
type debtCell struct {
	iso    string
	series string
	year   string
	value  *float64
}

// creditors fetches the three creditor-class stocks for every country, all
// creditors combined, for the years in [from, to].
func (d *SovereignDebt) creditors(ctx context.Context, from, to int) ([]debtCell, error) {
	years := make([]string, 0, to-from+1)
	for y := from; y <= to; y++ {
		years = append(years, fmt.Sprintf("YR%d", y))
	}
	series := strings.Join([]string{debtIndBilateral, debtIndMultilateral, debtIndBonds}, ";")
	b, err := getBody(ctx, d.client, fmt.Sprintf(debtIDSURL, series, strings.Join(years, ";")), nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Pages  int `json:"pages"`
		Total  int `json:"total"`
		Source struct {
			Data []struct {
				Variable []struct {
					Concept string `json:"concept"`
					ID      string `json:"id"`
					Value   string `json:"value"`
				} `json:"variable"`
				Value *float64 `json:"value"`
			} `json:"data"`
		} `json:"source"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if out.Pages > 1 {
		return nil, fmt.Errorf("%d cells paginated into %d pages; raise per_page", out.Total, out.Pages)
	}
	if len(out.Source.Data) == 0 {
		return nil, fmt.Errorf("no cells in %d bytes", len(b))
	}
	cells := make([]debtCell, 0, len(out.Source.Data))
	for _, c := range out.Source.Data {
		var cell debtCell
		cell.value = c.Value
		for _, v := range c.Variable {
			switch v.Concept {
			case "Country":
				cell.iso = v.ID
			case "Series":
				cell.series = v.ID
			case "Time":
				cell.year = v.Value // id is "YR2024", value is "2024"
			}
		}
		if cell.iso == "" || cell.series == "" || cell.year == "" {
			continue
		}
		cells = append(cells, cell)
	}
	return cells, nil
}

// debtName turns the World Bank's statistical names into names a gazetteer
// knows and a label can carry. Explicit renames first; then the part after a
// comma is dropped, which is where the Bank keeps its constitutional
// qualifiers: "Egypt, Arab Rep.", "Gambia, The", "Yemen, Rep.", "Venezuela,
// RB".
func debtName(s string) string {
	if n, ok := debtRenames[s]; ok {
		return n
	}
	if i := strings.Index(s, ","); i > 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

var debtRenames = map[string]string{
	// The comma rule would make both Congos "Congo".
	"Congo, Dem. Rep.": "Democratic Republic of the Congo",
	"Congo, Rep.":      "Republic of the Congo",
	// And both Koreas "Korea".
	"Korea, Dem. People's Rep.": "North Korea",
	"Korea, Rep.":               "South Korea",
	// And "Micronesia", which is also a Pacific region — the food feed was
	// caught by exactly that.
	"Micronesia, Fed. Sts.":          "Federated States of Micronesia",
	"Hong Kong SAR, China":           "Hong Kong",
	"Macao SAR, China":               "Macao",
	"Iran, Islamic Rep.":             "Iran",
	"Kyrgyz Republic":                "Kyrgyzstan",
	"Lao PDR":                        "Laos",
	"Russian Federation":             "Russia",
	"Slovak Republic":                "Slovakia",
	"Syrian Arab Republic":           "Syria",
	"Viet Nam":                       "Vietnam",
	"St. Kitts and Nevis":            "Saint Kitts and Nevis",
	"St. Lucia":                      "Saint Lucia",
	"St. Vincent and the Grenadines": "Saint Vincent and the Grenadines",
}

// debtGeoID is the key the country is placed under in the shared table.
//
// The plain "country-name:<name>" key is what the displacement, outbreak and
// food feeds use, and sharing it means a country any of them has placed costs
// this feed nothing. Every resolution this feed makes itself is restricted to
// the country's own alpha-2 code, so a name that is also a US state or a
// river cannot land there.
//
// Two entries already in the shared table were made without that restriction
// and are wrong: "Georgia" is the US state, and "Congo" is a point inside
// the Democratic Republic. Congo is sidestepped by its full name, "Republic
// of the Congo", a key nothing has written. Georgia has no other name, so it
// gets a key of its own and is resolved fresh, correctly.
func debtGeoID(iso3, name string) string {
	if iso3 == "GEO" {
		return "country-iso:" + iso3
	}
	return "country-name:" + strings.ToLower(name)
}

// debtBand is the category the layer colours by.
//
// The IMF–World Bank debt sustainability framework puts its debt-service-to-
// exports thresholds at 10, 15 and 21% depending on how much a country can
// carry; these bands are coarser and deliberately so. Under 10% is a country
// paying its way; 20% is where programmes start; 35% is where every third
// export dollar leaves again, and the countries above it in 2024 — El
// Salvador, Haiti, Egypt, Mozambique, Pakistan — are the ones the
// restructuring news is about.
func debtBand(v float64) string {
	switch {
	case v < 10:
		return "low"
	case v < 20:
		return "elevated"
	case v < 35:
		return "high"
	}
	return "critical"
}
