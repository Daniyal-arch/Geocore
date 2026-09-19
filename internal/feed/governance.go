package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Worldwide Governance Indicators — how stable, and how governed, each
// country is, year by year.
//
// Six estimates per country per year, from the World Bank's WGI project:
// political stability and absence of violence, government effectiveness,
// rule of law, control of corruption, voice and accountability, regulatory
// quality. Each is a composite of thirty-odd surveys and expert assessments,
// scaled to roughly −2.5 (worst) to +2.5 (best), world mean zero. Annual, so
// the layer is context rather than alarm: it tells you that Mali sits at
// −2.5 and Niger has lost a full point since 2019, which is the ground the
// coup and conflict layers' events stand on. Country-level by nature; the
// mark goes on the country and says so.
//
// POLITICAL STABILITY IS THE HEADLINE. It is the one of the six that moves
// on a timescale a globe cares about, and the one that predicts the others'
// events. The other five ride along as properties. The number to watch
// beside the level is the FIVE-YEAR CHANGE: a country that is falling is more
// interesting than one that is merely low, and a −0.4 that was +0.6 five
// years ago (Niger, Burkina Faso, Myanmar) is the pattern that precedes
// everything else on the map.
//
// THE INDICATOR CODES WERE RENAMED. The WGI series lived for years under
// bare codes — PV.EST, GE.EST, RL.EST — and every tutorial on the internet
// still uses them. The 2025 refresh moved the set under a GOV_WGI_ prefix
// (GOV_WGI_PV.EST and so on) and the old codes now answer with an empty
// data array and HTTP 200, which is the worst kind of failure: nothing
// breaks, the layer is simply empty. The new codes work with or without
// `source=3` (the WGI database); the source id is given anyway so a future
// rename of the code inside WDI cannot silently change what is served.
//
// Keyless. Six requests a day — one per indicator, each ~700 KB — plus the
// country table for the aggregate filter, cached for twenty hours.
const wgiURL = "https://api.worldbank.org/v2/country/all/indicator/%s?format=json&per_page=20000&source=3&date=%d:%d"

// The country table is the only reliable way to tell an aggregate from a
// country: World Bank data endpoints return regions, income groups and
// lending categories in the same shape as countries, with an ISO3-looking
// code (WLD, HIC, SSF) and a `region` of "NA". See collect for what this
// source actually returns, which is different again.
const wbCountriesURL = "https://api.worldbank.org/v2/country/all?format=json&per_page=400"

const (
	wgiStability = "GOV_WGI_PV.EST"

	govCacheFile = "wgi-governance.json"
	// Twenty hours, under the 24 h interval, so a poll that lands exactly a
	// day after the last one refreshes rather than finding a cache a few
	// milliseconds inside its TTL.
	govCacheTTL = 20 * time.Hour
	// A decade of series is what the sparkline is for. The request asks for
	// two years more than that so the window is full even in the months
	// after a new year is published, and the record is then trimmed to ten
	// years counted back from the newest year in the file.
	govSeriesYears = 10
	// The 5-year change compares the newest year with the one five before.
	govChangeSpan = 5
	// A territory whose last figure is older than this, counted from the
	// newest year in the file, is no longer being assessed and is dropped —
	// the Netherlands Antilles, dissolved in 2010, is still in the table
	// with values through 2017.
	govStaleYears = 2
)

// The five companions, in the order they appear as properties. The prop
// name is the key of the record's companion series too, so the cache file
// reads as the layer does.
var wgiCompanions = []struct{ code, prop string }{
	{"GOV_WGI_GE.EST", "government_effectiveness"},
	{"GOV_WGI_RL.EST", "rule_of_law"},
	{"GOV_WGI_CC.EST", "control_of_corruption"},
	{"GOV_WGI_VA.EST", "voice_accountability"},
	{"GOV_WGI_RQ.EST", "regulatory_quality"},
}

type Governance struct {
	client *http.Client
	geo    *geocoder
}

func NewGovernance() *Governance {
	return &Governance{
		client: NewClient(90 * time.Second),
		geo:    newGeocoder("radar-countries.json"), // shares the country table
	}
}

func (g *Governance) Name() string { return "governance" }

// The data is published once a year; the poll is daily so a new vintage is
// picked up within a day of appearing, and so that whatever a network blip
// left unplaced gets a second pass at the geocoder.
func (g *Governance) Interval() time.Duration { return 24 * time.Hour }

// The API is slow — ten to fifteen seconds per indicator on a good day, and
// the six-indicator form of the request took a hundred — and the first run
// geocodes whatever countries the shared table has not already met, at one
// Nominatim request a second. Two hundred and sixteen entities, of which the
// displacement and food feeds have usually placed most.
func (g *Governance) Timeout() time.Duration { return 10 * time.Minute }

// wgiRow is one country-year of one indicator as the API returns it.
//
// `value` is null for a year the indicator does not cover, and there are a
// hundred or so of those per indicator; a pointer keeps "missing" distinct
// from "zero", which on a scale centred on zero is a real value.
type wgiRow struct {
	Country struct {
		ID   string `json:"id"`
		Name string `json:"value"`
	} `json:"country"`
	ISO3  string   `json:"countryiso3code"`
	Date  string   `json:"date"`
	Value *float64 `json:"value"`
}

type govRecord struct {
	ISO    string             `json:"iso"` // ISO3, or a slug for a territory the Bank does not code
	Name   string             `json:"name"`
	Series map[string]float64 `json:"series"` // political stability, year -> estimate
	// Companions as year -> value under their prop name, so "latest" can be
	// found per indicator: coverage differs slightly between the six.
	Companions map[string]map[string]float64 `json:"companions,omitempty"`
}

func (g *Governance) Fetch(ctx context.Context) ([]Point, error) {
	var records []govRecord
	if err := cachedJSON("governance", govCacheFile, govCacheTTL, func() ([]byte, error) {
		recs, err := g.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("governance: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	for _, r := range records {
		value, year := latestOf(r.Series)
		if year == "" {
			continue
		}
		name := govName(r.Name)
		id := "country-name:" + strings.ToLower(name)
		loc, ok := g.geo.lookup(id)
		if !ok {
			loc, ok = g.geo.resolve(ctx, id, name, "")
		}
		if !ok {
			slog.Warn("governance: country could not be placed", "country", r.Name)
			continue
		}
		props := map[string]any{
			"country":             name,
			"political_stability": govRound(value),
			"stability_band":      govBand(value),
			"year":                year,
			"series":              r.Series,
			"series_unit":         "political stability estimate (−2.5 to +2.5)",
			"precision":           "country",
		}
		for _, c := range wgiCompanions {
			if v, y := latestOf(r.Companions[c.prop]); y != "" {
				props[c.prop] = govRound(v)
			}
		}
		if d, ok := govChange(r.Series, year); ok {
			props["change_5y"] = govRound(d)
		}
		points = append(points, Point{
			ID:    "wgi-" + r.ISO,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — political stability %+.1f (%s)", name, value, year),
			Time:  now,
			Props: props,
		})
	}
	g.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("governance: none of %d countries could be placed", len(records))
	}
	return points, nil
}

// collect fetches the country table, the headline indicator and the five
// companions, and reduces them to one record per country.
//
// WHAT THIS SOURCE RETURNS, WHICH IS NOT WHAT THE BANK'S OTHERS DO. Asked for
// `country/all`, a WDI indicator answers with 266 entities: 217 economies
// and every aggregate the Bank publishes. The WGI source answers with 216:
// no aggregates at all — and nine TERRITORIES the Bank's country table does
// not carry, with `countryiso3code` and `country.id` both blank: Anguilla,
// the Cook Islands, French Guiana, Jersey, Martinique, Niue, Réunion, the
// Netherlands Antilles and Taiwan. So the obvious rule — blank code means
// aggregate, drop it — is exactly wrong here: it would keep nothing that
// needed dropping and would lose Taiwan. The aggregate filter goes through
// the country table instead, and a blank-code entity is kept under a slug of
// its name. If a later vintage does start returning aggregates they will
// carry a Bank code, and the table will catch them.
func (g *Governance) collect(ctx context.Context) ([]govRecord, error) {
	aggregates, err := g.aggregates(ctx)
	if err != nil {
		return nil, fmt.Errorf("country table: %w", err)
	}

	to := time.Now().UTC().Year()
	from := to - govSeriesYears - 1

	rows, err := g.indicator(ctx, wgiStability, from, to)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", wgiStability, err)
	}
	byKey := map[string]*govRecord{}
	newest := 0
	for _, row := range rows {
		key, year, ok := govKey(row, aggregates)
		if !ok {
			continue
		}
		rec := byKey[key]
		if rec == nil {
			rec = &govRecord{ISO: key, Name: row.Country.Name, Series: map[string]float64{}}
			byKey[key] = rec
		}
		rec.Series[row.Date] = *row.Value
		if year > newest {
			newest = year
		}
	}
	if len(byKey) == 0 {
		return nil, fmt.Errorf("%s: no country-years with a value in %d rows — has the code been renamed again?", wgiStability, len(rows))
	}

	// The companions are optional: a country with no rule-of-law figure is
	// still on the map, and an indicator whose request failed costs five
	// properties, not the layer. The headline is the only thing that can
	// fail the poll.
	for _, c := range wgiCompanions {
		rows, err := g.indicator(ctx, c.code, from, to)
		if err != nil {
			slog.Warn("governance: companion unavailable", "indicator", c.code, "err", err)
			continue
		}
		for _, row := range rows {
			key, _, ok := govKey(row, aggregates)
			if !ok {
				continue
			}
			rec := byKey[key]
			if rec == nil {
				continue // a companion for a country with no stability figure has nothing to attach to
			}
			if rec.Companions == nil {
				rec.Companions = map[string]map[string]float64{}
			}
			if rec.Companions[c.prop] == nil {
				rec.Companions[c.prop] = map[string]float64{}
			}
			rec.Companions[c.prop][row.Date] = *row.Value
		}
	}

	// Trim every series to the decade ending at the newest year in the file,
	// and drop entities that are no longer assessed.
	floor := strconv.Itoa(newest - govSeriesYears + 1)
	stale := strconv.Itoa(newest - govStaleYears)
	out := make([]govRecord, 0, len(byKey))
	for _, r := range byKey {
		govTrim(r.Series, floor)
		for _, s := range r.Companions {
			govTrim(s, floor)
		}
		if _, latest := latestOf(r.Series); latest == "" || latest < stale {
			continue
		}
		out = append(out, *r)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("every one of %d countries is stale against %d", len(byKey), newest)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ISO < out[j].ISO })
	return out, nil
}

// govKey decides whether a row is a country-year worth keeping and, if so,
// under which id. It drops null values, aggregates, and rows with no name.
func govKey(row wgiRow, aggregates map[string]bool) (key string, year int, ok bool) {
	if row.Value == nil || row.Country.Name == "" {
		return "", 0, false
	}
	if aggregates[row.ISO3] || aggregates[row.Country.ID] {
		return "", 0, false
	}
	y, err := strconv.Atoi(row.Date)
	if err != nil {
		return "", 0, false
	}
	key = row.ISO3
	if key == "" {
		key = slug(govName(row.Country.Name))
	}
	return key, y, true
}

// aggregates returns every id — three-letter and two-letter — the Bank's
// country table marks as a grouping rather than a country. Aggregates have
// `region.id` of "NA"; countries have a real region. Seventy-eight of them as
// of 2026: regions (AFE, SSF), income groups (HIC, LIC), lending categories
// (IDA, IBD), and the World (WLD).
func (g *Governance) aggregates(ctx context.Context) (map[string]bool, error) {
	b, err := getBody(ctx, g.client, wbCountriesURL, nil)
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	if err := json.Unmarshal(b, &out); err != nil || len(out) < 2 {
		return nil, fmt.Errorf("decode %d bytes: not a [meta, data] pair", len(b))
	}
	var countries []struct {
		ID     string `json:"id"`
		ISO2   string `json:"iso2Code"`
		Region struct {
			ID string `json:"id"`
		} `json:"region"`
	}
	if err := json.Unmarshal(out[1], &countries); err != nil {
		return nil, fmt.Errorf("decode country list: %w", err)
	}
	agg := map[string]bool{}
	n := 0
	for _, c := range countries {
		if c.Region.ID != "NA" {
			continue
		}
		n++
		agg[c.ID] = true
		agg[c.ISO2] = true
	}
	// A blank id must never be in the set: the WGI territories carry blank
	// codes, and a blank key would drop every one of them.
	delete(agg, "")
	// The table has never had fewer than seventy; a handful means the shape
	// changed and nothing would be filtered.
	if n < 40 {
		return nil, fmt.Errorf("only %d aggregates in %d countries — the region field has moved", n, len(countries))
	}
	return agg, nil
}

// indicator fetches one WGI series for every country over a year range.
//
// The response is a two-element array — [metadata, rows] — rather than an
// object, and on an unknown indicator code it is a ONE-element array holding
// an error message, still with HTTP 200. Both shapes are handled: the second
// is reported as the error it is.
func (g *Governance) indicator(ctx context.Context, code string, from, to int) ([]wgiRow, error) {
	b, err := getBody(ctx, g.client, fmt.Sprintf(wgiURL, code, from, to), nil)
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(out) < 2 {
		return nil, fmt.Errorf("no data array: %s", strings.TrimSpace(string(b[:min(len(b), 200)])))
	}
	var meta struct {
		Pages int `json:"pages"`
	}
	_ = json.Unmarshal(out[0], &meta)
	if meta.Pages > 1 {
		// 216 entities × 12 years is 2,600 rows against a page of 20,000. If
		// this ever trips the API has changed its ceiling, and silently
		// serving page one would lose every country after the letter M.
		return nil, fmt.Errorf("result paginated (%d pages) — per_page ceiling has dropped", meta.Pages)
	}
	var rows []wgiRow
	if err := json.Unmarshal(out[1], &rows); err != nil {
		return nil, fmt.Errorf("decode rows: %w", err)
	}
	return rows, nil
}

// govTrim removes years before floor, in place.
func govTrim(series map[string]float64, floor string) {
	for y := range series {
		if y < floor {
			delete(series, y)
		}
	}
}

// govChange is the newest value minus the one five years before it. Absent
// if the earlier year is not in the series — a country first assessed three
// years ago has no five-year trend, and inventing one from a shorter span
// would make it look calmer or wilder than it is.
func govChange(series map[string]float64, latest string) (float64, bool) {
	y, err := strconv.Atoi(latest)
	if err != nil {
		return 0, false
	}
	then, ok := series[strconv.Itoa(y-govChangeSpan)]
	if !ok {
		return 0, false
	}
	return series[latest] - then, true
}

// govBand is the category the layer colours by. The scale is roughly −2.5
// to +2.5 with a world mean of zero; the bands are half-deviations either
// side of it, with everything below −1.5 — Yemen, Mali, Syria, Somalia,
// Afghanistan, Sudan, the DRC — as fragile.
func govBand(v float64) string {
	switch {
	case v <= -1.5:
		return "fragile"
	case v <= -0.5:
		return "unstable"
	case v <= 0.5:
		return "moderate"
	}
	return "stable"
}

// govRound is two decimals, rounding half away from zero. Not the round2 in
// markets.go, which converts through int and so truncates toward zero for
// negatives — on a scale where half the values are negative that would bias
// every one of them upward. math.Round keeps the sign of a value that rounds
// to nothing, and −0 serialises as "-0": Aruba's five-year change of −0.005
// came out that way on the first live run.
func govRound(v float64) float64 {
	r := math.Round(v*100) / 100
	if r == 0 {
		return 0
	}
	return r
}

// govName turns the Bank's statistical names into names a gazetteer knows
// and a label can carry. "Congo, Dem. Rep.", "Korea, Rep." and "Yemen, Rep."
// are precise as classifications and useless as queries — and "Congo, Rep."
// searched literally lands on the wrong Congo. Explicit renames first, then
// the ", The" and " (…)" qualifiers are dropped from whatever remains.
// Spellings match what the shared country table already holds from the
// displacement and food feeds, so most names cost no Nominatim round trip.
func govName(s string) string {
	if n, ok := govRenames[s]; ok {
		return n
	}
	s = strings.TrimSuffix(s, ", The")
	if i := strings.Index(s, " ("); i > 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

var govRenames = map[string]string{
	"Congo, Dem. Rep.":               "Democratic Republic of the Congo",
	"Congo, Rep.":                    "Congo",
	"Egypt, Arab Rep.":               "Egypt",
	"Hong Kong SAR, China":           "Hong Kong",
	"Macao SAR, China":               "Macao",
	"Iran, Islamic Rep.":             "Iran",
	"Korea, Dem. People's Rep.":      "North Korea",
	"Korea, Rep.":                    "South Korea",
	"Kyrgyz Republic":                "Kyrgyzstan",
	"Lao PDR":                        "Laos",
	"Micronesia, Fed. Sts.":          "Federated States of Micronesia",
	"Russian Federation":             "Russia",
	"Slovak Republic":                "Slovakia",
	"Somalia, Fed. Rep.":             "Somalia",
	"St. Kitts and Nevis":            "Saint Kitts and Nevis",
	"St. Lucia":                      "Saint Lucia",
	"St. Vincent and the Grenadines": "Saint Vincent and the Grenadines",
	"Syrian Arab Republic":           "Syria",
	"Taiwan, China":                  "Taiwan",
	"Turkiye":                        "Türkiye",
	"Venezuela, RB":                  "Venezuela",
	"Viet Nam":                       "Vietnam",
	"Virgin Islands (U.S.)":          "United States Virgin Islands",
	"West Bank and Gaza":             "Palestinian Territories",
	"Yemen, Rep.":                    "Yemen",
	"Brunei Darussalam":              "Brunei",
}
