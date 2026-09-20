package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Trade partners — who each country actually sells to and buys from, and how
// dependent that makes it on a single buyer or seller.
//
// A country's total exports is a macro number; ITS TOP EXPORT PARTNER'S SHARE
// OF THAT TOTAL is a strategic fact. Mongolia's economy runs on one buyer;
// Canada's runs on one buyer too, a different one. A trade war, a sanctions
// regime or a single customs decision by the top partner is existential for a
// captive economy and background noise for a diversified one — the debt.go
// layer asks who a country owes money to, this one asks who it needs to keep
// selling to.
//
// # THE PROBE THAT KILLED PROBE 1 AS SPECIFIED
//
// dataservices.imf.org — the "IMF DOTS SDMX JSON keyless" host this file was
// briefed to try first, CompactData shape and all — NO LONGER RESOLVES.
// `nslookup dataservices.imf.org` answers NXDOMAIN, not a timeout or a 404:
// the IMF retired that legacy SDMX 1.0 service entirely, not merely the DOTS
// dataset on it. This is not a WITS/Comtrade fallback situation (probes 2
// and 3 were never needed) — it is the SAME publisher, IMF Statistics
// Department, on ITS OWN DOCUMENTED SUCCESSOR: the SDMX 2.1 REST API at
// api.imf.org, found by resolving that host (it answers) and walking
// /external/sdmx/2.1/dataflow for anything naming "trade". The dataflow is
// called IMTS — "International Trade in Goods (by partner country)" — and
// its own description says outright: "formerly Direction of Trade Statistics
// (DOTS)". Same data family, same publisher, new transport and new shape.
//
// # DIMENSION ORDER AND INDICATOR CODES
//
// The DSD (IMF.STA:DSD_IMTS(1.0.0)) declares four dimensions in this order:
// COUNTRY, INDICATOR, COUNTERPART_COUNTRY, FREQUENCY — a key is built by
// joining values for exactly those four in that order, dot-separated, empty
// for "every value". The two indicators this file wants are XG_FOB_USD
// (exports, free on board) and MG_CIF_USD (imports, cost-insurance-freight)
// — the direct successors of DOTS's TXG_FOB_USD and TMG_CIF_USD the brief
// named. Both indicators are requested in ONE query per reporter by OR-ing
// them with "+" in the INDICATOR slot — half the requests of asking
// separately, and the SDMX REST key syntax for exactly this.
//
// Country codes throughout — both COUNTRY (the reporter) and
// COUNTERPART_COUNTRY (the partner) — are ISO 3166-1 ALPHA-3, unlike the
// brief's alpha-2 assumption for the old DOTS API. That is a small mercy: it
// means every code IMTS returns is exactly what SharedCountries.Resolve
// already expects, no ISO2/ISO3 translation layer needed anywhere in this
// file.
//
// # THE RESPONSE SHAPE, AND THE TRAP IN IT
//
// This is SDMX-JSON 2.1 ("structure-specific" data message), not the old
// CompactData.DataSet.Series[] shape the brief described. A response has
// dataSets[0].series, a map keyed like "0:0:1:0" — one integer per
// dimension, each an INDEX into that dimension's value list — and each
// series holds observations keyed by a further index into the single
// observation dimension's (TIME_PERIOD) value list. Both index lists live
// under structure.dimensions.{series,observation}.
//
// THE TRAP: THOSE INDICES ARE NOT IN REQUEST ORDER. A query for
// "XG_FOB_USD+MG_CIF_USD" (exports asked first) comes back with
// structure.dimensions.series naming INDICATOR's values as
// ["MG_CIF_USD","XG_FOB_USD"] — imports first, alphabetical, not the order
// asked for. Treating series key digit 1 as "the first indicator I asked
// for" silently swaps every country's exports and imports. This file always
// looks the code up by walking structure.dimensions.series and matching on
// the DIMENSION'S id ("INDICATOR", "COUNTERPART_COUNTRY"), then reads the
// VALUE at the index for that dimension specifically — position is never
// assumed, only discovered. debt.go's advanced-endpoint cells have the same
// shaped trap for the same reason (arbitrary concept ordering in a generic
// wire format) and are read the same defensive way.
//
// # THE ALL-REPORTERS CALL IS TOO HEAVY, AS THE BRIEF ANTICIPATED
//
// A single query with an empty COUNTRY slot (every reporter, both
// indicators, one year) was measured against the live API: it did not
// finish inside 60 seconds and curl reported a mid-download timeout having
// already received over half a megabyte. The brief's fallback is exactly
// right: loop reporters instead. Combining both indicators per reporter into
// one request (rather than one request per indicator) is what keeps that
// loop to ONE call per reporter — verified at ~5-6 s each against api.imf.org
// — instead of two, and an 8-worker pool (climatetrace.go's job/result
// channel shape) brings ~215 reporters in under three minutes, comfortably
// inside the 15-minute budget with room to spare for a slow evening.
//
// # THE REPORTER LIST IS THE SHARED COUNTRY TABLE, NOT A HARDCODED ONE
//
// SharedCountries' ~217 real countries (World Bank's table, aggregates
// already dropped) stand in for the brief's "~200 ISO2 reporters" almost
// exactly, and checking WB's list against IMTS's own country codelist found
// only 3 of those 217 absent from IMTS at all (CHI Channel Islands, PSE
// Palestine, XKX Kosovo — none of them IMF members, which is the actual
// reason IMTS does not carry them). Querying an absent code answers HTTP 400
// rather than an empty result; that is treated as an ordinary per-reporter
// failure, logged and skipped, same as any other.
//
// # WHY EVERY COUNTERPART CODE THAT ISN'T A COUNTRY DROPS FOR FREE
//
// IMTS's own COUNTERPART_COUNTRY codelist (CL_IMTS_COUNTRY, 359 entries) is
// ~265 real ISO3 codes plus 94 aggregates — region groupings (GX170
// "Europe"), income/development groupings (G110 "Advanced Economies"),
// customs and currency unions (U019, GASEAN, GSAC), "not specified" catch-
// alls (TX799 "Africa not specified") and the World total itself (G001).
// None of the 94 is three letters — the shortest is four (G001, U019), most
// are five or six. SharedCountries.Resolve's ISO3 path only ever matches a
// three-character code, so every one of these is rejected for free by the
// SAME length check that accepts CAN and CHN, with no special-casing
// needed and no risk of a name collision (their "names", like "Europe" or
// "Africa not specified", are never looked up — Resolve is only ever called
// with the bare code here, never with the IMF's label for it). The live
// test asserts on this directly: G001, the most common one by construction,
// must never appear as a resolved partner.
//
// # THE WORLD ROW IS THE DENOMINATOR, DELIBERATELY, NOT A SUM OF PARTNERS
//
// "Reporter total" for the share_pct calculation comes from G001 (World)
// rather than from summing every resolved bilateral partner. Summing would
// UNDERCOUNT: some of a reporter's trade is filed only against an
// unallocated regional bucket ("Europe not specified") that this file
// correctly drops as unresolvable, and that trade is real even though its
// specific partner is not known. G001 is the published national total —
// verified against real figures on the live API: the United States' G001
// export value for 2023 summed to $2.02 trillion, matching the published
// goods-export total for that year almost exactly, which a sum of only the
// ~190 resolvable bilateral partners would have understated.
//
// # ONE YEAR, FOR BOTH DIRECTIONS OF ONE REPORTER
//
// Exports and imports are not guaranteed to be current through the same
// year for every reporter — one direction can lag the other by a vintage,
// the same ragged-coverage problem debt.go's creditor shares solve by
// pinning numerator and denominator to a shared year. This file does the
// same: the record's single "year" is the newest year in which G001 has a
// value for BOTH exports and imports, found by intersecting the two year
// sets, never each direction's own separate latest. A reporter with no such
// shared year is dropped rather than published with a exports_usd and an
// imports_usd that quietly come from different vintages.
const (
	// The fully-qualified agency,id,version form is used rather than the
	// bare "IMTS" dataflow id (also verified working) so a future dataflow
	// with the same short name under a different agency cannot silently
	// change what this resolves to.
	tradeDataURL = "https://api.imf.org/external/sdmx/2.1/data/IMF.STA,IMTS,1.0.0/%s.XG_FOB_USD+MG_CIF_USD..A?startPeriod=%d"

	tradeExportIndicator = "XG_FOB_USD" // Exports of goods, FOB, US dollar
	tradeImportIndicator = "MG_CIF_USD" // Imports of goods, CIF, US dollar
	tradeWorldCode       = "G001"       // IMTS's own "World" counterpart — the published national total

	tradeCacheFile = "trade-partners_v1.json"
	// A week, matching the brief: this is a snapshot of "who trades with
	// whom right now", not a series, and IMTS itself only moves a handful of
	// times a year per reporter.
	tradeCacheTTL = 7 * 24 * time.Hour

	// The request window. Three years back is generous slack for a reporter
	// whose latest complete vintage lags the current year — the live API
	// answered 2025 as the newest year for the US, Canada and Mongolia alike
	// when today is 2026, so this rarely has to reach further than one year
	// back in practice.
	tradeSeriesBackYears = 3

	// ~215 reporters at ~5-6 s each; see the header note on why 8 workers
	// keeps a cold run to a couple of minutes rather than twenty.
	tradeWorkers = 8

	tradeTopN = 5 // top N partners per direction, per reporter

	tradeProvenance = "IMF International Trade in Goods (by partner country) (IMTS), formerly Direction of " +
		"Trade Statistics (DOTS) — IMF Statistics Department, keyless SDMX 2.1 API at api.imf.org " +
		"(dataflow IMF.STA:IMTS)"
)

// TradePartners publishes, per reporting country, its top five export
// destinations and top five import origins by value, with each partner's
// share of the reporter's published total — and one line per reporter-
// partner pair as a Route from capital to capital.
type TradePartners struct {
	client *http.Client

	// routes is built during Fetch and handed to FetchRoutes straight after
	// — the same one-poll-one-build shape as alliances.go and basins.go.
	mu                sync.RWMutex
	routes            []Route
	aggregatesDropped int // distinct non-ISO3 counterpart codes seen, dropped
	rowsDropped       int // total partner rows dropped for failing to resolve
}

func NewTradePartners() *TradePartners {
	return &TradePartners{client: NewClient(30 * time.Second)}
}

func (t *TradePartners) Name() string { return "trade_partners" }

func (t *TradePartners) Interval() time.Duration { return tradeCacheTTL }

// ~215 reporters over 8 workers at ~5-6 s each measures to two to three
// minutes cold; this leaves generous room for a slow evening on the IMF's
// side without approaching the 15-minute hard ceiling.
func (t *TradePartners) Timeout() time.Duration { return 12 * time.Minute }

// tradePartnerRow is one counterpart's value at the record's chosen year —
// raw and unresolved: the code may be a real country or one of IMTS's own
// aggregates, decided at Fetch time, not baked into the cache. See the
// header note on why resolution happens fresh on every poll.
type tradePartnerRow struct {
	Code  string  `json:"code"`
	Value float64 `json:"value"`
}

// tradeRecord is one reporter, one shared year, both directions — what
// survives the download and what the cache holds.
type tradeRecord struct {
	Reporter     string            `json:"reporter"` // ISO3
	Year         string            `json:"year"`
	ExportsTotal float64           `json:"exports_total"` // World (G001), FOB USD
	ImportsTotal float64           `json:"imports_total"` // World (G001), CIF USD
	Exports      []tradePartnerRow `json:"exports"`       // every counterpart but World, at Year
	Imports      []tradePartnerRow `json:"imports"`
}

func (t *TradePartners) Fetch(ctx context.Context) ([]Point, error) {
	var records []tradeRecord
	if err := cachedJSON("trade_partners", tradeCacheFile, tradeCacheTTL, func() ([]byte, error) {
		recs, err := t.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("trade_partners: %w", err)
	}

	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			slog.Warn("trade_partners: country table unavailable, nothing resolves this poll", "err", err)
		}
	}

	now := time.Now().UTC()
	var points []Point
	var routes []Route
	aggregateCodes := map[string]bool{}
	rowsDropped := 0
	reportersDropped := 0
	latestYear := ""

	for _, r := range records {
		reporter, ok := countries.Resolve(r.Reporter)
		if !ok {
			reportersDropped++
			slog.Warn("trade_partners: reporter could not be resolved", "reporter", r.Reporter)
			continue
		}
		// A few real territories carry blank coordinates in the World
		// Bank's table — countries.go's own header note names the Channel
		// Islands; live data adds Curaçao, Gibraltar and Sint Maarten, all
		// of which IMTS happily reports trade for. Publishing them at 0,0
		// would draw a false cluster in the Gulf of Guinea, so they are
		// dropped here rather than resolved onto Null Island.
		if reporter.Lat == 0 && reporter.Lon == 0 {
			reportersDropped++
			slog.Warn("trade_partners: reporter has no capital coordinates in the country table", "reporter", r.Reporter)
			continue
		}

		topExports, droppedE := tradeTopPartners(r.Exports, countries, r.ExportsTotal, tradeTopN)
		topImports, droppedI := tradeTopPartners(r.Imports, countries, r.ImportsTotal, tradeTopN)
		for _, code := range droppedE {
			aggregateCodes[code] = true
			rowsDropped++
		}
		for _, code := range droppedI {
			aggregateCodes[code] = true
			rowsDropped++
		}

		// concentration_band is judged on export dependence; a reporter with
		// nothing left after dropping aggregates has nothing to band.
		if len(topExports) == 0 {
			reportersDropped++
			continue
		}

		band := tradeBand(topExports[0].sharePct)
		props := map[string]any{
			"iso3":                 reporter.ISO3,
			"reporter":             reporter.Name,
			"top_export_partner":   topExports[0].country.Name,
			"top_export_share_pct": topExports[0].sharePct,
			"exports_usd":          int64(r.ExportsTotal),
			"imports_usd":          int64(r.ImportsTotal),
			"year":                 r.Year,
			"concentration_band":   band,
			"source":               tradeProvenance,
		}
		if len(topImports) > 0 {
			props["top_import_partner"] = topImports[0].country.Name
			props["top_import_share_pct"] = topImports[0].sharePct
		}

		points = append(points, Point{
			ID:  "trade-" + reporter.ISO3,
			Lat: reporter.Lat,
			Lon: reporter.Lon,
			Label: fmt.Sprintf("%s — %.0f%% of exports to %s (%s)",
				reporter.Name, topExports[0].sharePct, topExports[0].country.Name, r.Year),
			Time:  now,
			Props: props,
		})

		for _, p := range topExports {
			routes = append(routes, tradeRoute("export", reporter, p, r.Year))
		}
		for _, p := range topImports {
			routes = append(routes, tradeRoute("import", reporter, p, r.Year))
		}
		if r.Year > latestYear {
			latestYear = r.Year
		}
	}

	t.mu.Lock()
	t.routes = routes
	t.aggregatesDropped = len(aggregateCodes)
	t.rowsDropped = rowsDropped
	t.mu.Unlock()

	slog.Info("trade_partners: built", "reporters", len(points), "routes", len(routes), "year", latestYear,
		"reporters_dropped", reportersDropped, "aggregate_codes_dropped", len(aggregateCodes),
		"aggregate_rows_dropped", rowsDropped)

	if len(points) == 0 {
		return nil, fmt.Errorf("trade_partners: none of %d records resolved to a reporter with export partners", len(records))
	}
	return points, nil
}

// FetchRoutes hands back the lines built by the most recent Fetch.
func (t *TradePartners) FetchRoutes(ctx context.Context) ([]Route, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.routes, nil
}

// Stats reports how many distinct non-ISO3 (aggregate) counterpart codes,
// and how many partner rows in total, the most recent Fetch dropped. Exists
// for the live test to check the aggregate filter without re-deriving it
// from the published points, which by construction never carry one.
func (t *TradePartners) Stats() (aggregatesDropped, rowsDropped int) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.aggregatesDropped, t.rowsDropped
}

// tradeRanked is one partner after resolution: a real country, its value and
// its share of the reporter's published total.
type tradeRanked struct {
	country  Country
	valueUSD float64
	sharePct float64
}

// tradeTopPartners resolves every row against the shared country table,
// drops whatever does not resolve (returned separately, for the caller to
// count), ranks what is left by value and keeps the top n.
func tradeTopPartners(rows []tradePartnerRow, countries *CountryTable, total float64, n int) ([]tradeRanked, []string) {
	var resolved []tradeRanked
	var dropped []string
	for _, row := range rows {
		if row.Value <= 0 {
			continue // a revision artefact, not a real flow
		}
		c, ok := countries.Resolve(row.Code)
		if !ok || (c.Lat == 0 && c.Lon == 0) {
			// Unresolvable, or resolvable but placeless — see the Fetch
			// comment on Curaçao, Gibraltar and Sint Maarten. Either way
			// there is no capital to draw a line to.
			dropped = append(dropped, row.Code)
			continue
		}
		pct := 0.0
		if total > 0 {
			pct = govRound(row.Value / total * 100)
		}
		resolved = append(resolved, tradeRanked{country: c, valueUSD: row.Value, sharePct: pct})
	}
	sort.Slice(resolved, func(i, j int) bool { return resolved[i].valueUSD > resolved[j].valueUSD })
	if len(resolved) > n {
		resolved = resolved[:n]
	}
	return resolved, dropped
}

// tradeBand is the category the layer colours by: how much of a reporter's
// exports rest on its single largest buyer. The 50/30 split follows the
// brief's own thresholds — half of everything sold going to one partner is
// a captive relationship in the plainest sense; a third is enough that a
// single policy decision abroad moves the whole economy; below that, no one
// partner can do that alone.
func tradeBand(topExportSharePct float64) string {
	switch {
	case topExportSharePct >= 50:
		return "captive"
	case topExportSharePct >= 30:
		return "concentrated"
	}
	return "diversified"
}

// tradeRoute is one reporter-partner line, capital to capital. from and to
// are always the reporter and the partner respectively, whichever direction
// the trade runs — direction carries the semantics, from/to carry the
// geometry endpoints, and the two are never swapped for an import row.
func tradeRoute(direction string, reporter Country, p tradeRanked, year string) Route {
	arrow := "→"
	if direction == "import" {
		arrow = "←"
	}
	return Route{
		ID:    fmt.Sprintf("trade-%s-%s-%s", direction, reporter.ISO3, p.country.ISO3),
		Label: reporter.Name + " " + arrow + " " + p.country.Name,
		Segments: []Segment{{
			{reporter.Lon, reporter.Lat},
			{p.country.Lon, p.country.Lat},
		}},
		Props: map[string]any{
			"from":      reporter.ISO3,
			"to":        p.country.ISO3,
			"reporter":  reporter.Name,
			"partner":   p.country.Name,
			"direction": direction,
			"usd":       int64(p.valueUSD),
			"share_pct": p.sharePct,
			"year":      year,
			"source":    tradeProvenance,
		},
	}
}

// collect enumerates the shared country table as the reporter list and
// downloads each reporter's combined exports+imports in one request,
// spread over a bounded worker pool. It returns raw, unresolved records —
// see the header note on why resolution belongs in Fetch, not here.
func (t *TradePartners) collect(ctx context.Context) ([]tradeRecord, error) {
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			return nil, fmt.Errorf("country table: %w", err)
		}
	}
	reporters := countries.All()
	if len(reporters) == 0 {
		return nil, fmt.Errorf("no reporters in the country table")
	}

	from := time.Now().UTC().Year() - tradeSeriesBackYears

	type job struct{ iso3 string }
	type result struct {
		iso3 string
		rec  *tradeRecord
		err  error
	}
	jobs := make(chan job)
	results := make(chan result)

	var wg sync.WaitGroup
	for i := 0; i < tradeWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				rec, err := t.fetchReporter(ctx, j.iso3, from)
				results <- result{j.iso3, rec, err}
			}
		}()
	}
	go func() {
		for _, c := range reporters {
			jobs <- job{c.ISO3}
		}
		close(jobs)
	}()
	go func() { wg.Wait(); close(results) }()

	var out []tradeRecord
	failed := 0
	for r := range results {
		if r.err != nil {
			failed++
			slog.Debug("trade_partners: reporter unavailable", "reporter", r.iso3, "err", r.err)
			continue
		}
		out = append(out, *r.rec)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("none of %d reporters returned usable trade data", len(reporters))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Reporter < out[j].Reporter })
	slog.Info("trade_partners: downloaded", "reporters_queried", len(reporters),
		"reporters_ok", len(out), "reporters_failed", failed, "from_year", from)
	return out, nil
}

// sdmxDimValue is one coded value of one dimension, as the SDMX-JSON
// structure section lists it.
type sdmxDimValue struct {
	ID string `json:"id"`
}

// sdmxDim is one dimension's declared value list, in the order the series
// or observation keys index into.
type sdmxDim struct {
	ID     string         `json:"id"`
	Values []sdmxDimValue `json:"values"`
}

// sdmxSeries is one series: an observation, keyed by index into the
// observation dimension's value list, per period.
type sdmxSeries struct {
	Observations map[string][]json.RawMessage `json:"observations"`
}

// sdmxResponse is the SDMX-JSON 2.1 data message shape api.imf.org answers
// with — see the header note for why this differs from the CompactData
// shape the brief described, and why series/observation keys are read by
// looking up each dimension's id rather than trusting digit position.
type sdmxResponse struct {
	DataSets []struct {
		Series map[string]sdmxSeries `json:"series"`
	} `json:"dataSets"`
	Structure struct {
		Dimensions struct {
			Series      []sdmxDim `json:"series"`
			Observation []sdmxDim `json:"observation"`
		} `json:"dimensions"`
	} `json:"structure"`
}

// fetchReporter downloads one reporter's exports and imports, both
// indicators in one request, and reduces them to a single shared year —
// see the header note on why that year is an intersection, not either
// direction's own latest.
func (t *TradePartners) fetchReporter(ctx context.Context, iso3 string, from int) (*tradeRecord, error) {
	url := fmt.Sprintf(tradeDataURL, iso3, from)
	// api.imf.org's content negotiation defaults to SDMX-ML XML, not JSON,
	// for any request that does not ask for application/json explicitly —
	// confirmed live: the identical query with no Accept header answers 200
	// with a well-formed <?xml ...?> body of the same byte count a failed
	// decode reported here. Every other source in this package leaves hdr
	// nil because its upstream defaults to JSON; this is the one that does
	// not.
	b, err := getBody(ctx, t.client, url, map[string]string{"Accept": "application/json"})
	if err != nil {
		return nil, err
	}
	var resp sdmxResponse
	if err := json.Unmarshal(b, &resp); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(resp.DataSets) == 0 || len(resp.DataSets[0].Series) == 0 {
		return nil, fmt.Errorf("no series")
	}
	ds := resp.DataSets[0]
	seriesDims := resp.Structure.Dimensions.Series
	obsDims := resp.Structure.Dimensions.Observation
	if len(obsDims) == 0 || len(obsDims[0].Values) == 0 {
		return nil, fmt.Errorf("no observation dimension")
	}
	years := obsDims[0].Values

	pos := map[string]int{}
	for i, d := range seriesDims {
		pos[d.ID] = i
	}
	indPos, ok1 := pos["INDICATOR"]
	cpPos, ok2 := pos["COUNTERPART_COUNTRY"]
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("missing INDICATOR or COUNTERPART_COUNTRY dimension")
	}

	exports := map[string]map[string]float64{} // partner code -> year -> value
	imports := map[string]map[string]float64{}

	for key, s := range ds.Series {
		idx, err := parseSDMXKey(key)
		if err != nil || indPos >= len(idx) || cpPos >= len(idx) {
			continue
		}
		if idx[indPos] >= len(seriesDims[indPos].Values) || idx[cpPos] >= len(seriesDims[cpPos].Values) {
			continue
		}
		indicator := seriesDims[indPos].Values[idx[indPos]].ID
		partner := seriesDims[cpPos].Values[idx[cpPos]].ID

		var target map[string]map[string]float64
		switch indicator {
		case tradeExportIndicator:
			target = exports
		case tradeImportIndicator:
			target = imports
		default:
			continue
		}
		for obsKey, obs := range s.Observations {
			oi, err := strconv.Atoi(obsKey)
			if err != nil || oi < 0 || oi >= len(years) {
				continue
			}
			v, ok := sdmxObsValue(obs)
			if !ok {
				continue
			}
			year := years[oi].ID
			if target[partner] == nil {
				target[partner] = map[string]float64{}
			}
			target[partner][year] = v
		}
	}

	year := tradeSharedYear(exports[tradeWorldCode], imports[tradeWorldCode])
	if year == "" {
		return nil, fmt.Errorf("no year with both export and import totals for World")
	}

	rec := &tradeRecord{
		Reporter:     iso3,
		Year:         year,
		ExportsTotal: exports[tradeWorldCode][year],
		ImportsTotal: imports[tradeWorldCode][year],
	}
	for code, series := range exports {
		if code == tradeWorldCode {
			continue
		}
		if v, ok := series[year]; ok {
			rec.Exports = append(rec.Exports, tradePartnerRow{Code: code, Value: v})
		}
	}
	for code, series := range imports {
		if code == tradeWorldCode {
			continue
		}
		if v, ok := series[year]; ok {
			rec.Imports = append(rec.Imports, tradePartnerRow{Code: code, Value: v})
		}
	}
	sort.Slice(rec.Exports, func(i, j int) bool { return rec.Exports[i].Code < rec.Exports[j].Code })
	sort.Slice(rec.Imports, func(i, j int) bool { return rec.Imports[i].Code < rec.Imports[j].Code })
	return rec, nil
}

// tradeSharedYear returns the newest year present in both World series — see
// the header note on why numerator and denominator, and exports and
// imports, must share one year rather than each finding its own latest.
func tradeSharedYear(exportsWorld, importsWorld map[string]float64) string {
	var years []string
	for y := range exportsWorld {
		if _, ok := importsWorld[y]; ok {
			years = append(years, y)
		}
	}
	if len(years) == 0 {
		return ""
	}
	sort.Strings(years) // four-digit year strings sort correctly as text
	return years[len(years)-1]
}

// parseSDMXKey splits a series key like "0:0:1:0" into its per-dimension
// indices.
func parseSDMXKey(key string) ([]int, error) {
	var idx []int
	start := 0
	for i := 0; i <= len(key); i++ {
		if i == len(key) || key[i] == ':' {
			n, err := strconv.Atoi(key[start:i])
			if err != nil {
				return nil, fmt.Errorf("bad series key %q: %w", key, err)
			}
			idx = append(idx, n)
			start = i + 1
		}
	}
	return idx, nil
}

// sdmxObsValue reads OBS_VALUE, element zero of an observation array. IMTS
// sends it as a quoted string ("637586269"), but this reads either a string
// or a bare JSON number so a future API tweak to unquoted numbers does not
// silently zero every value — the same defensive shape debtRow's pointer
// field guards against a null being misread as zero.
func sdmxObsValue(obs []json.RawMessage) (float64, bool) {
	if len(obs) == 0 {
		return 0, false
	}
	var raw any
	if err := json.Unmarshal(obs[0], &raw); err != nil || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case string:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, false
		}
		return f, true
	case float64:
		return v, true
	}
	return 0, false
}
