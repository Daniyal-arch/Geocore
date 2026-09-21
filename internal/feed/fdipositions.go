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

// FDI positions — the IMF Coordinated Direct Investment Survey (CDIS):
// bilateral inward and outward foreign direct investment STOCK positions,
// who owns how much of whose economy, not who trades with whom.
//
// trade_partners.go asks who a country needs to keep selling to; this one
// asks who OWNS it. A trade partner can be replaced with a tariff and a
// decade of pain. A single foreign parent holding half a country's inward
// FDI stock cannot be replaced at all on any useful timescale — that
// ownership is the capital already sunk in the ground. Same publisher
// (IMF Statistics Department), same transport (api.imf.org SDMX 2.1), a
// different question entirely.
//
// # THE DATAFLOW IS CALLED DIP, NOT CDIS — SAME TRAP AS IMTS/DOTS
//
// Walking /external/sdmx/2.1/dataflow (Accept: application/json) for "CDIS"
// finds nothing by that name. It shows up under "DIP" — "Direct Investment
// Positions by Counterpart Economy (formerly CDIS)" — exactly the same
// rename-on-transport-migration trade_partners.go already documented for
// IMTS/DOTS. The fully-qualified dataflow is IMF.STA:DIP(12.0.1); its DSD is
// IMF.STA:DSD_DIP(13.0.0). Both version numbers are read off the live
// dataflow list, not guessed — an IMF dataflow's version climbs over time,
// and the live test is what notices if 12.0.1 is ever retired.
//
// # THE DIMENSION LIST HAS FIVE MEMBERS, IN A DIFFERENT ORDER THAN IMTS
//
// DSD_DIP declares COUNTRY, DV_TYPE, INDICATOR, COUNTERPART_COUNTRY,
// FREQUENCY, in that order — five dimensions where IMTS has four, and
// INDICATOR/COUNTERPART_COUNTRY sit at different positions (2 and 3) than
// they do in IMTS (1 and 2). Reusing sdmxResponse/parseSDMXKey/sdmxObsValue
// from tradepartners.go as-is is exactly the point of that file's own
// defensive design: every series key digit is read by looking up the
// dimension's declared ID in structure.dimensions.series, never by
// assuming a fixed slot. Nothing here has to know DIP's dimension count or
// order in advance because that file's helpers already don't either.
//
// # DV_TYPE IS A DIMENSION HERE, AND ONLY "O" IS WANTED
//
// CDIS publishes two parallel data value types per indicator: "O" (Reported
// official data — the country's own survey response) and "SCC" (Derived
// using counterparty information — a mirror figure synthesised FROM
// counterpart countries' reports, for economies that do not participate or
// do not report a direction themselves). This file fixes DV_TYPE=O in every
// query. Pulling both would mean two competing values for the same
// reporter-partner-year cell with no principled way to prefer one — and
// mixing a country's own figure with a mirror estimate of a DIFFERENT
// country's figure under one "inward_fdi_usd" number would silently blend
// two different measurement methods. SCC exists precisely to cover
// non-participants; a non-participant simply gets no point here, the same
// way an IMTS reporter with no series gets skipped.
//
// # WHICH 2 OF 20 INDICATOR CODES: THE HEADLINE NET POSITION, ALL/ALL
//
// CL_DIP_INDICATOR carries 20 codes, not 2 — inward and outward each broken
// out by gross assets, gross liabilities, and net, crossed with instrument
// (debt only / equity only / all financial instruments) and by entity type
// (fellow enterprises only / resident financial intermediaries only /
// non-financial resident enterprises only / all entities). The two this
// file uses are INWD_D_NETLA_FALL_ALL and OTWD_D_NETAL_FALL_ALL — Net
// position, All financial instruments, All entities, i.e. the single
// headline stock figure CDIS is known for, not a slice of it. Live-checked
// against the World row: the United States' 2024 INWD_D_NETLA_FALL_ALL
// summed to $5.71 trillion and OTWD_D_NETAL_FALL_ALL to $6.83 trillion
// against G001 (World) — both match published US inward/outward FDI
// position figures for that year, confirming these are the right two codes
// out of twenty and not a partial instrument or entity slice.
//
// # SCALE:"Millions" IN THE ATTRIBUTES IS DESCRIPTIVE, NOT A MULTIPLIER
//
// Every response carries a dataset-level SCALE attribute reading "6"
// ("Millions"). Multiplying OBS_VALUE by it would be wrong: the same live
// USA/World check above — $5.71 trillion inward — is the RAW OBS_VALUE
// ("5707721000000") with no scaling applied. SCALE here describes the
// precision the source data was originally tabulated at, not a transform
// the consumer must apply; api.imf.org always answers in ones, the same
// convention IMTS uses and trade_partners.go already relies on without
// comment. Applying the multiplier would inflate every figure a
// million-fold into obvious nonsense — Aruba alone would out-invest the
// entire United States GDP many times over — which is the tell if this
// assumption is ever wrong for a future dataflow.
//
// # REPORTING IS ASYMMETRIC: MANY REPORT INWARD ONLY, SO YEARS ARE NOT SHARED
//
// trade_partners.go pins exports and imports to their INTERSECTION year,
// because a trading country reports both almost by definition. FDI position
// reporting has no such symmetry: Mongolia, live-checked, has five years of
// INWD_D_NETLA_FALL_ALL against World and ZERO observations of
// OTWD_D_NETAL_FALL_ALL — not a lagging vintage, an absent direction,
// because plenty of CDIS participants collect inward positions and never
// ran an outward survey at all. Intersecting years the way trade_partners
// does would report Mongolia as having no data whatsoever, which is false —
// it has excellent inward data. So the two directions here each keep their
// OWN latest year independently: a reporter is published as long as it has
// SOME inward year (inward is what top_investor and dependence_band are
// judged on, so it is the one required direction), and outward_fdi_usd is
// added to the point only when that reporter separately has an outward
// year — omitted, not zeroed, so "no outward data" is never drawn as "zero
// invested abroad".
//
// # THE COUNTRY CODELIST AND THE WORLD DENOMINATOR WORK LIKE IMTS'S
//
// CL_DIP_COUNTRY mixes ~265 real ISO3 codes with regional/income/"not
// specified" aggregates (GX225 "North and Central America", TX983 "Not
// Specified (including Confidential)", and so on) — none of them three
// characters, all dropped for free by the same length-3 check in
// CountryTable.Resolve that IMTS relies on, no special-casing needed here
// either. G001 "World" is present the same way it is in IMTS, and is used
// the same way: as the published reporter total for the share_pct
// denominator, not a sum of resolved bilateral partners, for the identical
// reason trade_partners.go gives — some of a reporter's position is filed
// against an unallocated regional bucket, and that share is real even
// though IMTS-style resolution cannot say which country it belongs to.
//
// # AN ABSENT REPORTER ANSWERS 400, THE SAME TRAP IMTS ALREADY NAMES
//
// Querying a country the DIP dataflow has no data for at all — live-checked
// against Somalia — answers HTTP 400, not an empty series list. This is
// exactly the trap trade_partners.go's header already documents for IMTS
// and needs no new handling: getBody's ordinary non-200 error path turns it
// into a per-reporter failure the worker pool logs and skips.
//
// # ROUTE ENDPOINTS ARE INVESTOR->HOST, NOT ALWAYS REPORTER->PARTNER
//
// trade_partners.go's routes always run from-reporter-to-partner and carry
// a separate "direction" flag to say which way the goods actually moved.
// This file draws the geometry itself as the money flow: "from" is always
// the investing country's capital and "to" is always the country being
// invested in, regardless of which one is this record's reporter. For an
// inward row the partner is the investor and the reporter is the host; for
// an outward row the reporter is the investor and the partner is the host.
// An arrow on the globe therefore always means "capital moved this way",
// never "reporter on the left" — the ownership question this layer exists
// to answer.
const (
	// The fully-qualified agency,id,version form, for the same reason
	// tradeDataURL uses it: a future dataflow reusing the bare "DIP" name
	// under a different agency must not silently change what this resolves
	// to. DV_TYPE is fixed to O (reported official data — see header) and
	// both indicators are requested together, one call per reporter, the
	// same "+"-joined OR that halves trade_partners.go's request count.
	dipDataURL = "https://api.imf.org/external/sdmx/2.1/data/IMF.STA,DIP,12.0.1/%s.O." +
		"INWD_D_NETLA_FALL_ALL+OTWD_D_NETAL_FALL_ALL..A?startPeriod=%d"

	dipInwardIndicator  = "INWD_D_NETLA_FALL_ALL" // Inward, net position, all instruments, all entities
	dipOutwardIndicator = "OTWD_D_NETAL_FALL_ALL" // Outward, net position, all instruments, all entities
	dipWorldCode        = "G001"                  // DIP's own "World" counterpart — the published reporter total

	dipCacheFile = "fdi-positions_v1.json"
	// A week: this is "who owns how much of whom right now", the same
	// snapshot cadence as trade_partners, and CDIS itself is an annual
	// survey that does not move faster than that.
	dipCacheTTL = 7 * 24 * time.Hour

	// Four years back rather than trade_partners' three: an annual POSITION
	// survey with voluntary participation lags further for slower reporters
	// than a customs-derived trade flow does, and the live check found every
	// probed reporter's newest vintage was already 2024 with today at
	// 2026 — this is slack for the stragglers, not the typical case.
	dipSeriesBackYears = 4

	// ~150-190 CDIS participants (fewer than IMTS's ~215 trade reporters —
	// participation in an FDI position survey is opt-in in a way customs
	// reporting is not) at a similar few seconds each; 8 workers keeps a
	// cold run to a couple of minutes, same measured shape as trade_partners.
	dipWorkers = 8

	dipTopN = 5 // top N partners per direction, per reporter

	dipProvenance = "IMF Coordinated Direct Investment Survey (CDIS), published as Direct Investment " +
		"Positions by Counterpart Economy (DIP) — IMF Statistics Department, keyless SDMX 2.1 API at " +
		"api.imf.org (dataflow IMF.STA:DIP)"
)

// FDIPositions publishes, per reporting country, its top five inward
// investors and top five outward destinations by net FDI stock position,
// with each partner's share of the reporter's published total — and one
// line per reporter-partner pair as a Route running investor to host.
type FDIPositions struct {
	client *http.Client

	// routes is built during Fetch and handed to FetchRoutes straight
	// after — the same one-poll-one-build shape as trade_partners.go.
	mu                sync.RWMutex
	routes            []Route
	aggregatesDropped int // distinct non-ISO3 counterpart codes seen, dropped
	rowsDropped       int // total partner rows dropped for failing to resolve
}

func NewFDIPositions() *FDIPositions {
	return &FDIPositions{client: NewClient(30 * time.Second)}
}

func (f *FDIPositions) Name() string { return "fdi_positions" }

func (f *FDIPositions) Interval() time.Duration { return dipCacheTTL }

// Timeout budgets for a cold run over every CDIS participant found in the
// shared country table, 8 workers wide — see the header note on why that
// set is smaller than trade_partners' but the same worker-pool shape.
func (f *FDIPositions) Timeout() time.Duration { return 15 * time.Minute }

// dipRecord is one reporter, each direction keeping its OWN latest year —
// see the header note on why this does not intersect the way
// trade_partners' tradeRecord does. YearOut is empty when the reporter has
// no outward series at all, which is common and not an error.
type dipRecord struct {
	Reporter     string            `json:"reporter"` // ISO3
	YearIn       string            `json:"year_in"`
	InwardTotal  float64           `json:"inward_total"` // World (G001), net position, USD
	Inward       []tradePartnerRow `json:"inward"`       // every counterpart but World, at YearIn
	YearOut      string            `json:"year_out,omitempty"`
	OutwardTotal float64           `json:"outward_total,omitempty"`
	Outward      []tradePartnerRow `json:"outward,omitempty"`
}

func (f *FDIPositions) Fetch(ctx context.Context) ([]Point, error) {
	var records []dipRecord
	if err := cachedJSON("fdi_positions", dipCacheFile, dipCacheTTL, func() ([]byte, error) {
		recs, err := f.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("fdi_positions: %w", err)
	}

	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			slog.Warn("fdi_positions: country table unavailable, nothing resolves this poll", "err", err)
		}
	}

	now := time.Now().UTC()
	var points []Point
	var routes []Route
	aggregateCodes := map[string]bool{}
	rowsDropped := 0
	reportersDropped := 0
	latestYear := ""
	withOutward := 0

	for _, r := range records {
		reporter, ok := countries.Resolve(r.Reporter)
		if !ok {
			reportersDropped++
			slog.Warn("fdi_positions: reporter could not be resolved", "reporter", r.Reporter)
			continue
		}
		// Same trap trade_partners.go names: a few real territories carry
		// blank coordinates in the World Bank's table. Publishing them at
		// 0,0 draws a false mark in the Gulf of Guinea.
		if reporter.Lat == 0 && reporter.Lon == 0 {
			reportersDropped++
			slog.Warn("fdi_positions: reporter has no capital coordinates in the country table", "reporter", r.Reporter)
			continue
		}

		// tradeTopPartners is reused as-is: resolve, drop aggregates, rank,
		// keep top N — identical shape whether the value is a trade flow or
		// an FDI stock.
		topInward, droppedIn := tradeTopPartners(r.Inward, countries, r.InwardTotal, dipTopN)
		for _, code := range droppedIn {
			aggregateCodes[code] = true
			rowsDropped++
		}
		// dependence_band and top_investor are judged on inward — a
		// reporter with nothing left after dropping aggregates has nothing
		// to band, the same rule trade_partners applies to exports.
		if len(topInward) == 0 {
			reportersDropped++
			continue
		}

		var topOutward []tradeRanked
		if r.YearOut != "" {
			var droppedOut []string
			topOutward, droppedOut = tradeTopPartners(r.Outward, countries, r.OutwardTotal, dipTopN)
			for _, code := range droppedOut {
				aggregateCodes[code] = true
				rowsDropped++
			}
		}

		// tradeBand is reused directly rather than redefined: the brief's
		// dependence_band uses the exact same 50%/30% captive/concentrated
		// split as trade_partners' concentration_band, and sharing the one
		// definition is what keeps the two from ever drifting apart.
		band := tradeBand(topInward[0].sharePct)
		props := map[string]any{
			"iso3":                   reporter.ISO3,
			"country":                reporter.Name,
			"inward_fdi_usd":         int64(r.InwardTotal),
			"top_investor":           topInward[0].country.Name,
			"top_investor_share_pct": topInward[0].sharePct,
			"year":                   r.YearIn,
			"dependence_band":        band,
			"source":                 dipProvenance,
		}
		// Omitted, not zeroed, when the reporter has no outward series at
		// all — see the header note on why that is common and not a gap.
		if r.YearOut != "" && len(topOutward) > 0 {
			props["outward_fdi_usd"] = int64(r.OutwardTotal)
			withOutward++
		}

		points = append(points, Point{
			ID:  "fdi-" + reporter.ISO3,
			Lat: reporter.Lat,
			Lon: reporter.Lon,
			Label: fmt.Sprintf("%s — %.0f%% of inward FDI from %s (%s)",
				reporter.Name, topInward[0].sharePct, topInward[0].country.Name, r.YearIn),
			Time:  now,
			Props: props,
		})

		for _, p := range topInward {
			routes = append(routes, dipRoute("inward", reporter, p, r.YearIn))
		}
		for _, p := range topOutward {
			routes = append(routes, dipRoute("outward", reporter, p, r.YearOut))
		}
		if r.YearIn > latestYear {
			latestYear = r.YearIn
		}
	}

	f.mu.Lock()
	f.routes = routes
	f.aggregatesDropped = len(aggregateCodes)
	f.rowsDropped = rowsDropped
	f.mu.Unlock()

	slog.Info("fdi_positions: built", "reporters", len(points), "routes", len(routes), "year", latestYear,
		"reporters_with_outward", withOutward, "reporters_dropped", reportersDropped,
		"aggregate_codes_dropped", len(aggregateCodes), "aggregate_rows_dropped", rowsDropped)

	if len(points) == 0 {
		return nil, fmt.Errorf("fdi_positions: none of %d records resolved to a reporter with inward FDI partners", len(records))
	}
	return points, nil
}

// FetchRoutes hands back the lines built by the most recent Fetch.
func (f *FDIPositions) FetchRoutes(ctx context.Context) ([]Route, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.routes, nil
}

// Stats reports how many distinct non-ISO3 (aggregate) counterpart codes,
// and how many partner rows in total, the most recent Fetch dropped. Exists
// for the live test, the same reason trade_partners.go's Stats does.
func (f *FDIPositions) Stats() (aggregatesDropped, rowsDropped int) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.aggregatesDropped, f.rowsDropped
}

// dipRoute is one reporter-partner line. Unlike tradeRoute, "from" and "to"
// are NOT always the reporter and the partner — see the header note on why
// the geometry itself is the money flow (investor -> host) rather than
// always running reporter -> partner with direction carried only in a prop.
func dipRoute(direction string, reporter Country, p tradeRanked, year string) Route {
	investor, host := p.country, reporter // inward: the partner invests IN the reporter
	if direction == "outward" {
		investor, host = reporter, p.country // outward: the reporter invests IN the partner
	}
	return Route{
		ID:    fmt.Sprintf("fdi-%s-%s-%s", direction, reporter.ISO3, p.country.ISO3),
		Label: investor.Name + " → " + host.Name,
		Segments: []Segment{{
			{investor.Lon, investor.Lat},
			{host.Lon, host.Lat},
		}},
		Props: map[string]any{
			"from":      investor.ISO3,
			"to":        host.ISO3,
			"investor":  investor.Name,
			"host":      host.Name,
			"direction": direction,
			"usd":       int64(p.valueUSD),
			"share_pct": p.sharePct,
			"year":      year,
			"source":    dipProvenance,
		},
	}
}

// collect enumerates the shared country table as the candidate reporter
// list and downloads each reporter's combined inward+outward positions in
// one request, spread over a bounded worker pool — the identical shape
// trade_partners.go's collect uses, including treating a reporter DIP has
// nothing for (HTTP 400 — see header) as an ordinary skip rather than a
// fatal error.
func (f *FDIPositions) collect(ctx context.Context) ([]dipRecord, error) {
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

	from := time.Now().UTC().Year() - dipSeriesBackYears

	type job struct{ iso3 string }
	type result struct {
		iso3 string
		rec  *dipRecord
		err  error
	}
	jobs := make(chan job)
	results := make(chan result)

	var wg sync.WaitGroup
	for i := 0; i < dipWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				rec, err := f.fetchReporter(ctx, j.iso3, from)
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

	var out []dipRecord
	failed := 0
	withOutward := 0
	for r := range results {
		if r.err != nil {
			failed++
			slog.Debug("fdi_positions: reporter unavailable", "reporter", r.iso3, "err", r.err)
			continue
		}
		if r.rec.YearOut != "" {
			withOutward++
		}
		out = append(out, *r.rec)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("none of %d reporters returned usable FDI position data", len(reporters))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Reporter < out[j].Reporter })
	slog.Info("fdi_positions: downloaded", "reporters_queried", len(reporters),
		"reporters_ok", len(out), "reporters_failed", failed, "reporters_with_outward", withOutward,
		"from_year", from)
	return out, nil
}

// fetchReporter downloads one reporter's inward and outward net positions,
// both indicators in one request, and reduces each direction to ITS OWN
// latest year — see the header note on why the two directions are not
// intersected onto one shared year the way trade_partners' exports and
// imports are.
//
// Decoding reuses sdmxResponse, parseSDMXKey and sdmxObsValue from
// tradepartners.go unchanged: DIP's series keys carry five indices where
// IMTS's carry four, and INDICATOR/COUNTERPART_COUNTRY sit at different
// positions in that key, but every one of those three helpers finds its
// dimension by walking structure.dimensions.series and matching on id, never
// by assuming a position — the entire reason that shape does not need to
// change for a differently-shaped dataflow.
func (f *FDIPositions) fetchReporter(ctx context.Context, iso3 string, from int) (*dipRecord, error) {
	url := fmt.Sprintf(dipDataURL, iso3, from)
	// Same content-negotiation trap tradepartners.go documents for
	// api.imf.org generally: without an explicit Accept header this answers
	// SDMX-ML XML, not JSON.
	b, err := getBody(ctx, f.client, url, map[string]string{"Accept": "application/json"})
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

	inward := map[string]map[string]float64{} // partner code -> year -> value
	outward := map[string]map[string]float64{}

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
		case dipInwardIndicator:
			target = inward
		case dipOutwardIndicator:
			target = outward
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

	yearIn := dipLatestYear(inward[dipWorldCode])
	if yearIn == "" {
		return nil, fmt.Errorf("no year with an inward World total")
	}

	rec := &dipRecord{
		Reporter:    iso3,
		YearIn:      yearIn,
		InwardTotal: inward[dipWorldCode][yearIn],
	}
	for code, series := range inward {
		if code == dipWorldCode {
			continue
		}
		if v, ok := series[yearIn]; ok {
			rec.Inward = append(rec.Inward, tradePartnerRow{Code: code, Value: v})
		}
	}

	// Outward is optional — see the header note on Mongolia-shaped
	// reporters that report inward only.
	if yearOut := dipLatestYear(outward[dipWorldCode]); yearOut != "" {
		rec.YearOut = yearOut
		rec.OutwardTotal = outward[dipWorldCode][yearOut]
		for code, series := range outward {
			if code == dipWorldCode {
				continue
			}
			if v, ok := series[yearOut]; ok {
				rec.Outward = append(rec.Outward, tradePartnerRow{Code: code, Value: v})
			}
		}
	}

	sort.Slice(rec.Inward, func(i, j int) bool { return rec.Inward[i].Code < rec.Inward[j].Code })
	sort.Slice(rec.Outward, func(i, j int) bool { return rec.Outward[i].Code < rec.Outward[j].Code })
	return rec, nil
}

// dipLatestYear returns the newest year present in a World series, or "" if
// the series is empty — the direction-independent replacement for
// trade_partners' tradeSharedYear, which intersects two directions instead
// of finding one's own latest. See the header note on why intersecting is
// wrong here.
func dipLatestYear(worldSeries map[string]float64) string {
	if len(worldSeries) == 0 {
		return ""
	}
	var years []string
	for y := range worldSeries {
		years = append(years, y)
	}
	sort.Strings(years) // four-digit year strings sort correctly as text
	return years[len(years)-1]
}
