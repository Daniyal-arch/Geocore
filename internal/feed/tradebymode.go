package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Trade by mode of transportation — how much of a country's goods trade
// physically moves by air versus by sea, with a visual arc between major
// cargo airports standing in for the air-mode share.
//
// # THE HONEST SCOPE, STATED PLAINLY, UP FRONT
//
// THIS IS A UNITED STATES-ONLY LAYER. There is no clean, single, global
// source for bilateral trade broken out by transport mode — that is not an
// oversight in this file, it is the actual state of the data. The US Census
// Bureau's International Trade API is the one reporter that publishes this
// split cleanly, for free, by API. It reports on the UNITED STATES' OWN
// TRADE ONLY: unlike IMF IMTS (tradepartners.go) or OECD CRS
// (donorprojects.go), there is no "reporter" dimension to loop over — the
// whole dataset IS the US Census Bureau describing US trade. One reporter,
// one point.
//
// A Eurostat/Comext companion (the EU side, per-member-state) was probed and
// DROPPED. Two probes: the SDMX 2.1 dataflow search endpoint
// (.../dataflow/ESTAT/all/latest?search=...) silently ignores the `search`
// query parameter — it returned the full ~2.6 MB dataflow catalogue, not a
// filtered result, so grepping the catalogue locally for "mode of transport"
// in any dataflow name or description found nothing. The brief's own guessed
// dataset code, DS-045409, answers a clean 404: "is not available for
// dissemination." Eurostat's Comext detailed trade data DOES carry a
// transport-mode dimension, but it lives in the bulk/detailed Comext system,
// not as a queryable SDMX dissemination dataflow, and chasing it further was
// exactly the "excessive time for a bonus" case the brief warned against.
// Dropped, per instruction, rather than forced. US Census alone is a real,
// honestly-scoped source, and that is what this file publishes.
//
// # WHERE THE MODE SPLIT ACTUALLY LIVES — AND THE GUESS THAT WAS WRONG
//
// The brief guessed the mode-of-transport dimension might be called `DF` or
// `MOT` and said explicitly: do not guess, read variables.json. That was the
// right call, because the guess was wrong. A live, keyless fetch of
// https://api.census.gov/data/timeseries/intltrade/exports/hs/variables.json
// (7,890 bytes, 200 OK, no key needed for the variable catalogue itself)
// shows `DF` is documented as "1-character Domestic or Foreign Code" —
// domestic exports versus re-exports, nothing to do with transport. There is
// no `MOT` variable at all. There is no queryable "mode of transportation"
// DIMENSION in this API — mode is not something you filter by, it is
// something you select as separate MEASURES, already split out on every row:
//
//	ALL_VAL_MO / ALL_VAL_YR   Total Value (exports; all modes combined)
//	AIR_VAL_MO / AIR_VAL_YR   Air Value
//	VES_VAL_MO / VES_VAL_YR   Vessel Value
//
// (imports/hs carries the same AIR_VAL_YR / VES_VAL_YR pair, confirmed the
// same way against imports/hs/variables.json — 13,710 bytes, 200 OK — but
// imports has no ALL_VAL_YR at all; its headline total is GEN_VAL_YR,
// "General Imports, Total Value", the customs-value figure that is the
// standard "US imports" number. CON_VAL_YR, "Imports for Consumption", is a
// narrower alternative valuation this file does not use.)
//
// ALL_VAL / GEN_VAL are the sum of air, vessel, AND every other mode —
// rail, truck, pipeline, mail, "other". Air and vessel together do NOT equal
// the total, and the gap is not noise: trucked and railed freight across the
// Canadian and Mexican land borders is a large share of US trade and carries
// neither an AIR_VAL nor a VES_VAL dollar. `air_share_pct` on the published
// point is therefore explicitly documented as the air share OF AIR-PLUS-
// VESSEL ONLY, not of total trade — see the "coverage" prop on every point,
// stated in the same words as this comment so a viewer never has to find
// this file to learn the caveat.
//
// # THE QUERY SHAPE, AND WHAT COULD NOT BE LIVE-VERIFIED
//
// Two request shapes against exports/hs and imports/hs, four calls total:
//
//	National total (one row, no country breakdown):
//	  get=ALL_VAL_YR,AIR_VAL_YR,VES_VAL_YR&COMM_LVL=HS0&time=YYYY-12&key=...
//	Per-partner breakdown (one row per trading partner):
//	  get=CTY_CODE,CTY_NAME,AIR_VAL_YR,VES_VAL_YR&COMM_LVL=HS0&time=YYYY-12&key=...
//
// `COMM_LVL=HS0` is Census's documented "total across all commodities"
// aggregation level from its own published API user guides — the
// variables.json label for COMM_LVL only enumerates HS2/HS4/HS6/HS10 as
// examples and does not itself spell out HS0, so this specific value is
// carried over from Census's public guide conventions, not confirmed by the
// variable catalogue text alone. Likewise, whether CTY_CODE/CTY_NAME
// appearing in `get=` (breakdown) versus being left out entirely (collapses
// to one grand-total row) behaves the way this file assumes follows the same
// "default displayed" convention documented for every other predicate
// variable in this dataset (DISTRICT, E_COMMODITY, DF all carry the same
// flag) — but it was NOT possible to issue an actual data query and see a
// real row: https://api.census.gov/data/timeseries/intltrade/exports/hs
// answers ANY query, valid or not, with HTTP 200 and an HTML "Missing Key"
// page when `key` is absent or wrong, before validating anything else about
// the request. THIS SANDBOX HAS NO CENSUS_API_KEY, so nothing past the
// variables.json / examples.json / dataset-catalogue (.json) endpoints —
// all of which ARE keyless and WERE fetched live — could be exercised
// end-to-end. TestLiveTradeByMode in the test file runs the real query when
// a key is present and is written to fail loudly if any of the shape
// assumptions above turn out wrong; see the test's own comment.
//
// The `time` parameter's format ("YYYY-MM") and the fact that `_YR`
// variables are year-to-date-as-of-that-month (so time=YYYY-12 reads as the
// full calendar year) both come from the same documented Census convention.
// As a defensive check against silently misreading that convention — e.g.
// getting a single month's value where a full year was intended — a fetched
// national export total under tbmSanityFloorUSD is rejected outright and
// this file falls back to an earlier year rather than publish a number that
// would be a full order of magnitude below any real US annual export total.
//
// # A CENSUS API KEY IS REQUIRED
//
// NewTradeByMode(censusKey) returns Source(nil) without one — the same
// pattern feed.NewFIRMS and feed.NewOpenSky use, so the registry's nil check
// in Add quietly drops this source rather than panicking on a nil client.
// Env var: CENSUS_API_KEY. Free at https://api.census.gov/data/key_signup.html.
//
// # PARTNER-COUNTRY RESOLUTION
//
// Census's own CTY_NAME strings ("GERMANY", "UNITED KINGDOM", "CHINA,
// PEOPLES REPUBLIC OF", "KOREA, SOUTH", ...) are resolved through
// SharedCountries(nil).Resolve, exactly like every other relationship layer
// in this package (see tradepartners.go). Names that fail to resolve —
// Census's own aggregate/special codes ("OPEC", customs-district groupings,
// "FREE TRADE ZONES") among them — are silently uncountable as partners and
// are dropped from the route layer the same defensive way tradepartners.go
// drops IMF's non-ISO3 aggregate codes. This never touches the two national
// TOTAL fields, which come from their own dedicated no-breakdown query and
// so cannot be affected by which partner names do or do not resolve.
//
// # AIRPORT GEOMETRY — REUSING airports.go, NOT REDEFINING IT
//
// This file calls straight into NewAirports().Fetch(ctx) — the exact same
// OurAirports large_airport list airports.go already downloads and filters
// — rather than re-fetching or re-parsing the 12.7 MB airports CSV itself.
// airports.go carries no traffic-rank field (OurAirports doesn't publish
// one), so "the reporter's highest-traffic-looking large airport" has no
// column to sort by. Two rules, both documented here because they are a
// judgement call the brief explicitly asked to be made and written down:
//
//  1. USA is hardcoded to JFK (tbmKnownHubs) — New York's international
//     gateway, and the country most people would name first for US
//     international air freight and passenger volume. This is a documented
//     choice, not a claim about measured cargo tonnage (Memphis, FedEx's
//     hub, actually outranks it on tonnage alone); it is the reporter this
//     file's only reporter needs, so one hardcoded entry is proportionate.
//  2. Every partner country falls back to a DETERMINISTIC rule: the
//     alphabetically-first (by OurAirports `ident`) large_airport in that
//     country that carries a non-blank IATA code. This is an arbitrary but
//     REPRODUCIBLE and AUDITABLE pick, not a traffic judgement — it exists
//     so two runs against the same airports data draw the same arc, and it
//     is stated here so nobody mistakes "first alphabetically" for "busiest."
//
// A partner with no large airport carrying an IATA code at all (some small
// island states) gets no route — there is nothing honest to draw.
//
// # GREAT-CIRCLE GEOMETRY
//
// Each route is a single two-point Segment, from-airport to to-airport —
// the same shape tradepartners.go and donorprojects.go already use for
// every capital-to-capital arc in this package. The frontend renders
// geodesic (great-circle) curvature between the two endpoints; this file
// does not hand-sample intermediate points along the curve, because nothing
// else in the package does either. `precision` on every route says plainly
// what this is: an approximation of the trade lane between two hub
// airports, not a real flight corridor.
const (
	censusExportsURL = "https://api.census.gov/data/timeseries/intltrade/exports/hs"
	censusImportsURL = "https://api.census.gov/data/timeseries/intltrade/imports/hs"

	tbmCacheFile = "trade-by-mode_v1.json"
	// A month: this is an annual-snapshot dataset (one calendar year's
	// cumulative totals) revised occasionally, not something that moves
	// week to week. Matches the brief's 30 d.
	tbmCacheTTL = 30 * 24 * time.Hour

	// How many Decembers back to try before giving up. Census usually has
	// the prior calendar year's figures finalised well before this file
	// would ever need to reach past 2, but a slow revision cycle or a
	// government-shutdown publishing gap are both real things that have
	// happened to this exact data series, so a little slack is cheap.
	tbmYearsBack = 4

	tbmTopN = 10 // top N partners by export air value, for the route layer

	// A real US annual export total has not been below the low hundreds of
	// billions in decades; $100bn is a floor low enough to never reject a
	// genuine year and high enough to catch "this is actually one month's
	// figure, not a year's" outright — see the header note on why this
	// check exists at all.
	tbmSanityFloorUSD = 100_000_000_000

	tbmProvenance = "US Census Bureau, International Trade API (timeseries/intltrade), exports/hs + " +
		"imports/hs — AIR_VAL_YR/VES_VAL_YR measures, COMM_LVL=HS0 (all commodities), calendar-year " +
		"cumulative (YYYY-12 year-to-date fields). US-reported trade only; air_share_pct excludes " +
		"rail/truck/pipeline/other modes."
)

// tbmKnownHubs overrides the deterministic alphabetical fallback for
// reporters this file has an actual opinion about. See the header note —
// USA only, because USA is the only reporter this source has.
var tbmKnownHubs = map[string]string{
	"US": "JFK",
}

// TradeByMode publishes one point — the United States — carrying its
// national air/vessel export and import split, plus one route per top-10
// export-by-air partner from the US hub airport to the partner's.
type TradeByMode struct {
	client *http.Client
	key    string

	mu              sync.RWMutex
	routes          []Route
	partnersDropped int // partner rows that had air export value but no resolvable country or no airport
}

// NewTradeByMode requires a Census API key — see the header note. A nil
// return here is what makes cmd/server/main.go's
// reg.Add(feed.NewTradeByMode(os.Getenv("CENSUS_API_KEY"))) safe to call
// unconditionally, exactly like feed.NewFIRMS and feed.NewOpenSky.
func NewTradeByMode(censusKey string) Source {
	if censusKey == "" {
		return nil
	}
	return &TradeByMode{client: NewClient(30 * time.Second), key: censusKey}
}

func (t *TradeByMode) Name() string { return "trade_by_mode" }

func (t *TradeByMode) Interval() time.Duration { return tbmCacheTTL }

// Four small Census calls plus one potentially-slow 12.7 MB OurAirports CSV
// fetch (airports.go's own client budgets 180 s for that alone). This
// polls once every 30 days, so a generous ceiling costs nothing.
func (t *TradeByMode) Timeout() time.Duration { return 200 * time.Second }

// tbmPartnerRow is one trading partner's air/vessel value in both
// directions, at the record's chosen year. Raw and unresolved — Census's
// own CTY_NAME, not yet run through SharedCountries.
type tbmPartnerRow struct {
	Code         string  `json:"code"` // Census CTY_CODE — the reliable join key across the two directions
	Name         string  `json:"name"` // Census CTY_NAME
	ExportAir    float64 `json:"export_air"`
	ExportVessel float64 `json:"export_vessel"`
	ImportAir    float64 `json:"import_air"`
	ImportVessel float64 `json:"import_vessel"`
}

// tbmRecord is what survives the download and what the disk cache holds:
// one calendar year, the US national totals in both directions, and every
// partner's air/vessel breakdown for the route layer.
type tbmRecord struct {
	Year string `json:"year"`

	ExportTotalUSD  float64 `json:"export_total_usd"` // ALL_VAL_YR, no country breakdown
	ExportAirUSD    float64 `json:"export_air_usd"`
	ExportVesselUSD float64 `json:"export_vessel_usd"`

	ImportTotalUSD  float64 `json:"import_total_usd"` // GEN_VAL_YR, no country breakdown
	ImportAirUSD    float64 `json:"import_air_usd"`
	ImportVesselUSD float64 `json:"import_vessel_usd"`

	Partners []tbmPartnerRow `json:"partners"`
}

func (t *TradeByMode) Fetch(ctx context.Context) ([]Point, error) {
	var rec tbmRecord
	if err := cachedJSON("trade_by_mode", tbmCacheFile, tbmCacheTTL, func() ([]byte, error) {
		r, err := t.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(r)
	}, &rec); err != nil {
		return nil, fmt.Errorf("trade_by_mode: %w", err)
	}

	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			slog.Warn("trade_by_mode: country table unavailable, this poll cannot place the USA point", "err", err)
		}
	}
	usa, ok := countries.Resolve("USA")
	if !ok || (usa.Lat == 0 && usa.Lon == 0) {
		return nil, fmt.Errorf("trade_by_mode: could not resolve USA in the country table")
	}

	exportDenom := rec.ExportAirUSD + rec.ExportVesselUSD
	airSharePct, seaSharePct := 0.0, 0.0
	if exportDenom > 0 {
		airSharePct = govRound(rec.ExportAirUSD / exportDenom * 100)
		seaSharePct = govRound(rec.ExportVesselUSD / exportDenom * 100)
	}
	importDenom := rec.ImportAirUSD + rec.ImportVesselUSD
	importAirSharePct := 0.0
	if importDenom > 0 {
		importAirSharePct = govRound(rec.ImportAirUSD / importDenom * 100)
	}

	now := time.Now().UTC()
	props := map[string]any{
		"iso3":                 usa.ISO3,
		"reporter":             usa.Name,
		"air_export_usd":       int64(rec.ExportAirUSD),
		"sea_export_usd":       int64(rec.ExportVesselUSD),
		"air_share_pct":        airSharePct,
		"sea_share_pct":        seaSharePct,
		"air_import_usd":       int64(rec.ImportAirUSD),
		"sea_import_usd":       int64(rec.ImportVesselUSD),
		"import_air_share_pct": importAirSharePct,
		"total_export_usd":     int64(rec.ExportTotalUSD),
		"total_import_usd":     int64(rec.ImportTotalUSD),
		"year":                 rec.Year,
		"coverage": "USA only — the US Census Bureau reports the United States' own trade; there is no " +
			"clean single global source for bilateral trade by transport mode. air_share_pct (and " +
			"import_air_share_pct) is the air share of AIR-PLUS-VESSEL ONLY — rail, truck, pipeline and " +
			"other land/other modes are excluded from that ratio, and are a real share of US trade, " +
			"especially with Canada and Mexico.",
		"source": tbmProvenance,
	}
	label := fmt.Sprintf("United States — exports %.0f%% air / %.0f%% sea (air+sea only) (%s)",
		airSharePct, seaSharePct, rec.Year)
	point := Point{ID: "trade-mode-USA", Lat: usa.Lat, Lon: usa.Lon, Label: label, Time: now, Props: props}

	routes, dropped := t.buildRoutes(ctx, rec, usa, countries)
	t.mu.Lock()
	t.routes = routes
	t.partnersDropped = dropped
	t.mu.Unlock()

	slog.Info("trade_by_mode: built", "year", rec.Year, "partners", len(rec.Partners),
		"routes", len(routes), "partners_dropped", dropped)

	return []Point{point}, nil
}

// FetchRoutes hands back the arcs built by the most recent Fetch.
func (t *TradeByMode) FetchRoutes(ctx context.Context) ([]Route, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.routes, nil
}

// Stats reports how many routes the most recent Fetch built and how many
// candidate partners (positive air export value) were dropped for failing
// to resolve to a country or to a country with a usable airport. Exists for
// the live test, the same shape as TradePartners.Stats.
func (t *TradeByMode) Stats() (routes, partnersDropped int) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.routes), t.partnersDropped
}

// tbmAirport is the small slice of an airports.go Point this file actually
// needs: an IATA code and a place to draw a line to.
type tbmAirport struct {
	IATA string
	Name string
	Lat  float64
	Lon  float64
}

// tbmPickHubs turns airports.go's large_airport points into one candidate
// hub per ISO2 country — see the header note on the two-part rule (a small
// hardcoded override, deterministic alphabetical fallback otherwise).
func tbmPickHubs(airportPts []Point) map[string]tbmAirport {
	type candidate struct {
		ident string
		apt   tbmAirport
	}
	byCountry := map[string][]candidate{}
	for _, p := range airportPts {
		iso2, _ := p.Props["country"].(string)
		iata, _ := p.Props["iata"].(string)
		if iso2 == "" || iata == "" {
			continue // nothing to key a route label on without an IATA code
		}
		ident := strings.TrimPrefix(p.ID, "apt-")
		byCountry[iso2] = append(byCountry[iso2], candidate{
			ident: ident,
			apt:   tbmAirport{IATA: iata, Name: p.Label, Lat: p.Lat, Lon: p.Lon},
		})
	}

	hubs := make(map[string]tbmAirport, len(byCountry))
	for iso2, list := range byCountry {
		sort.Slice(list, func(i, j int) bool { return list[i].ident < list[j].ident })
		hubs[iso2] = list[0].apt // deterministic fallback — see header note
	}
	for iso2, wantIATA := range tbmKnownHubs {
		for _, c := range byCountry[iso2] {
			if c.apt.IATA == wantIATA {
				hubs[iso2] = c.apt
				break
			}
		}
	}
	return hubs
}

// buildRoutes ranks partners by export air value, keeps the top N that
// resolve to both a country and a hub airport, and draws one arc each from
// the US hub to the partner's.
func (t *TradeByMode) buildRoutes(ctx context.Context, rec tbmRecord, usa Country, countries *CountryTable) ([]Route, int) {
	airportPts, err := NewAirports().Fetch(ctx)
	if err != nil {
		slog.Warn("trade_by_mode: airports unavailable, air-mode routes skipped this poll", "err", Redact(err, t.key))
		return nil, len(rec.Partners)
	}
	hubs := tbmPickHubs(airportPts)
	fromHub, ok := hubs["US"]
	if !ok {
		slog.Warn("trade_by_mode: no candidate US large airport with an IATA code — air-mode routes skipped")
		return nil, len(rec.Partners)
	}

	type ranked struct {
		country  Country
		hub      tbmAirport
		valueUSD float64
	}
	var candidates []ranked
	dropped := 0
	for _, p := range rec.Partners {
		if p.ExportAir <= 0 {
			continue // no air export value at all for this partner — not a candidate, not a drop
		}
		c, ok := countries.Resolve(p.Name)
		if !ok || (c.Lat == 0 && c.Lon == 0) {
			dropped++
			continue
		}
		hub, ok := hubs[c.ISO2]
		if !ok {
			dropped++
			continue
		}
		candidates = append(candidates, ranked{country: c, hub: hub, valueUSD: p.ExportAir})
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].valueUSD > candidates[j].valueUSD })
	if len(candidates) > tbmTopN {
		dropped += len(candidates) - tbmTopN
		candidates = candidates[:tbmTopN]
	}

	routes := make([]Route, 0, len(candidates))
	for _, r := range candidates {
		routes = append(routes, Route{
			ID: fmt.Sprintf("trade-mode-air-%s-%s", usa.ISO3, r.country.ISO3),
			Label: fmt.Sprintf("USA (%s) %s air trade %s (%s), $%.1fbn",
				fromHub.IATA, "→", r.hub.IATA, r.country.Name, r.valueUSD/1e9),
			Segments: []Segment{{
				Coord{fromHub.Lon, fromHub.Lat},
				Coord{r.hub.Lon, r.hub.Lat},
			}},
			Props: map[string]any{
				"from":          usa.ISO3,
				"to":            r.country.ISO3,
				"air_value_usd": int64(r.valueUSD),
				"year":          rec.Year,
				"from_airport":  fromHub.IATA,
				"to_airport":    r.hub.IATA,
				"precision":     "major-airport great circle — an approximation of the trade lane, not a real flight corridor",
				"source":        tbmProvenance,
			},
		})
	}
	return routes, dropped
}

// collect downloads one calendar year of US trade-by-mode data, trying the
// most recent complete year first and stepping back if Census has not yet
// published it (or a sanity check rejects it — see the header note).
func (t *TradeByMode) collect(ctx context.Context) (*tbmRecord, error) {
	nowYear := time.Now().UTC().Year()
	var lastErr error
	for back := 1; back <= tbmYearsBack; back++ {
		year := nowYear - back
		rec, err := t.tryYear(ctx, year)
		if err == nil {
			slog.Info("trade_by_mode: downloaded", "year", year, "partners", len(rec.Partners))
			return rec, nil
		}
		lastErr = err
		slog.Debug("trade_by_mode: year unavailable, trying an earlier one", "year", year, "err", Redact(err, t.key))
	}
	return nil, fmt.Errorf("no usable year in the last %d calendar years: %w", tbmYearsBack, lastErr)
}

// tryYear issues the four Census calls for one candidate year — see the
// header note for the exact shapes and what could and could not be
// confirmed live without a key.
func (t *TradeByMode) tryYear(ctx context.Context, year int) (*tbmRecord, error) {
	ts := fmt.Sprintf("%d-12", year)

	expTotal, err := t.censusRows(ctx, censusExportsURL, map[string]string{
		"get":      "ALL_VAL_YR,AIR_VAL_YR,VES_VAL_YR",
		"COMM_LVL": "HS0",
		"time":     ts,
	})
	if err != nil {
		return nil, fmt.Errorf("export totals %d: %w", year, err)
	}
	if len(expTotal) == 0 {
		return nil, fmt.Errorf("export totals %d: no rows (not yet published)", year)
	}

	impTotal, err := t.censusRows(ctx, censusImportsURL, map[string]string{
		"get":      "GEN_VAL_YR,AIR_VAL_YR,VES_VAL_YR",
		"COMM_LVL": "HS0",
		"time":     ts,
	})
	if err != nil {
		return nil, fmt.Errorf("import totals %d: %w", year, err)
	}
	if len(impTotal) == 0 {
		return nil, fmt.Errorf("import totals %d: no rows (not yet published)", year)
	}

	rec := &tbmRecord{
		Year:            strconv.Itoa(year),
		ExportTotalUSD:  tbmFloat(expTotal[0]["ALL_VAL_YR"]),
		ExportAirUSD:    tbmFloat(expTotal[0]["AIR_VAL_YR"]),
		ExportVesselUSD: tbmFloat(expTotal[0]["VES_VAL_YR"]),
		ImportTotalUSD:  tbmFloat(impTotal[0]["GEN_VAL_YR"]),
		ImportAirUSD:    tbmFloat(impTotal[0]["AIR_VAL_YR"]),
		ImportVesselUSD: tbmFloat(impTotal[0]["VES_VAL_YR"]),
	}
	if rec.ExportTotalUSD < tbmSanityFloorUSD {
		return nil, fmt.Errorf("export total for %d is $%.0f — below the sanity floor, likely a "+
			"misread of the year-to-date convention rather than a real annual total", year, rec.ExportTotalUSD)
	}

	expRows, err := t.censusRows(ctx, censusExportsURL, map[string]string{
		"get":      "CTY_CODE,CTY_NAME,AIR_VAL_YR,VES_VAL_YR",
		"COMM_LVL": "HS0",
		"time":     ts,
	})
	if err != nil {
		return nil, fmt.Errorf("export partner breakdown %d: %w", year, err)
	}
	impRows, err := t.censusRows(ctx, censusImportsURL, map[string]string{
		"get":      "CTY_CODE,CTY_NAME,AIR_VAL_YR,VES_VAL_YR",
		"COMM_LVL": "HS0",
		"time":     ts,
	})
	if err != nil {
		return nil, fmt.Errorf("import partner breakdown %d: %w", year, err)
	}

	byCode := map[string]*tbmPartnerRow{}
	for _, r := range expRows {
		code := r["CTY_CODE"]
		if code == "" {
			continue
		}
		row := byCode[code]
		if row == nil {
			row = &tbmPartnerRow{Code: code, Name: r["CTY_NAME"]}
			byCode[code] = row
		}
		row.ExportAir = tbmFloat(r["AIR_VAL_YR"])
		row.ExportVessel = tbmFloat(r["VES_VAL_YR"])
	}
	for _, r := range impRows {
		code := r["CTY_CODE"]
		if code == "" {
			continue
		}
		row := byCode[code]
		if row == nil {
			row = &tbmPartnerRow{Code: code, Name: r["CTY_NAME"]}
			byCode[code] = row
		}
		row.ImportAir = tbmFloat(r["AIR_VAL_YR"])
		row.ImportVessel = tbmFloat(r["VES_VAL_YR"])
	}
	partners := make([]tbmPartnerRow, 0, len(byCode))
	for _, row := range byCode {
		partners = append(partners, *row)
	}
	sort.Slice(partners, func(i, j int) bool { return partners[i].Code < partners[j].Code })
	rec.Partners = partners
	return rec, nil
}

// censusRows performs one Census API call and reduces its answer — a JSON
// array of arrays, header row first, values as JSON strings or null — into
// one map per data row, keyed by the header. key is always attached; every
// other predicate/get parameter comes from params.
func (t *TradeByMode) censusRows(ctx context.Context, baseURL string, params map[string]string) ([]map[string]string, error) {
	q := url.Values{}
	for k, v := range params {
		q.Set(k, v)
	}
	q.Set("key", t.key)

	b, err := getBody(ctx, t.client, baseURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, Redact(err, t.key)
	}

	var table [][]json.RawMessage
	if err := json.Unmarshal(b, &table); err != nil {
		// The most likely cause of a decode failure here is the "Missing
		// Key" HTML page Census answers with HTTP 200 for an absent or bad
		// key — see the header note. That page starts with `<`, which is
		// exactly what makes json.Unmarshal fail, so this error is already
		// diagnostic without inspecting the body further.
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(table) == 0 {
		return nil, nil
	}

	header := make([]string, len(table[0]))
	for i, h := range table[0] {
		header[i] = censusCell(h)
	}
	rows := make([]map[string]string, 0, len(table)-1)
	for _, r := range table[1:] {
		row := make(map[string]string, len(header))
		for i, c := range r {
			if i < len(header) {
				row[header[i]] = censusCell(c)
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// censusCell reads one JSON cell as a string. Census normally quotes every
// value, including numbers, but this also accepts a bare JSON number or a
// null (read as "") so a future API tweak does not silently misparse.
func censusCell(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return ""
}

// tbmFloat parses a Census value cell, treating anything unparseable
// (including a blank/suppressed cell) as zero rather than failing the row.
func tbmFloat(s string) float64 {
	if s == "" {
		return 0
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return f
}
