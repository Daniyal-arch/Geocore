package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// FAO AQUASTAT — water dependency, or as close to it as a keyless source
// gets in 2026.
//
// # WHAT THIS WAS SUPPOSED TO BE
//
// AQUASTAT's headline number is the DEPENDENCY RATIO: the share of a
// country's renewable water that falls as rain or snow somewhere else and
// arrives by river — Egypt ~97%, Turkmenistan ~97%, Bangladesh ~91%,
// Pakistan ~78%. It is the number behind every upstream-dam story: Egypt
// cannot lose the Nile the way Brazil could lose a tributary, because Egypt
// has almost no water of its own.
//
// # WHY IT ISN'T, AND WHAT WAS TRIED
//
// Three paths were probed, in order, and none served the dependency ratio
// itself:
//
//  1. data.apps.fao.org/aquastat is a TerriaJS single-page app: the HTML
//     response is a loader shell and three JS bundle tags, nothing a keyless
//     HTTP client can read a CSV link out of, and the AQUASTAT "main
//     database" landing page under fao.org/aquastat links only to further
//     navigation pages, not a file.
//  2. The bulk-download S3 host that foodsecurity.go depends on
//     (bulks-faostat.fao.org, used there for the Food Security domain)
//     answers 403 for every AQUASTAT-shaped object name tried
//     ("Aquastat_E_All_Data_(Normalized).zip" and the upper-case variant).
//     AQUASTAT is not a FAOSTAT domain and is not on that host.
//  3. The World Bank mirrors part of the AQUASTAT survey into WDI, under
//     the ER.H2O.* codes. It does NOT carry the dependency ratio — WDI's
//     indicator catalogue has no water-origin metric at all, only two age-
//     dependency-ratio indicators (SP.POP.DPND*) that are a different
//     subject entirely. This is the path that answers with data, so this
//     layer runs on it. Two things follow, and both are said out loud in
//     every record rather than left for a viewer to discover:
//
//     FIRST, the headline here is NOT the dependency ratio. It is
//     ER.H2O.FWTL.ZS, "annual freshwater withdrawals, total (% of INTERNAL
//     resources)" — how hard a country draws on the water that falls on its
//     own territory, said as a percentage of that internal amount. For a
//     country with real internal resources this reads like an ordinary
//     stress figure. For a country whose internal resources are nearly
//     nothing, it does not: Egypt withdraws about 78 km³ a year against
//     under 1.8 km³ of internal supply, so the indicator reads 7,750% —
//     not a typo, and not out of range for this metric, which has no
//     natural ceiling at 100. That number IS a dependency signal, just an
//     indirect one: nothing on Earth withdraws seventy-seven times what its
//     own rain replaces without a river arriving from somewhere else, fossil
//     groundwater being mined down, or a desalination plant. But it answers
//     "how far past its own means is this country drawing", not "what share
//     of its water crosses a border", and the two questions correlate
//     without being the same question. `dependency_band` is banded on THIS
//     figure — see waterBand — with thresholds picked for a number that can
//     run into the thousands, not the 0–100 scale a true dependency ratio
//     would use.
//
//     SECOND, the companion meant to stand in for "total renewable water
//     per capita" — ER.H2O.INTR.PC — is INTERNAL renewable resources per
//     capita only. WDI does not publish the AQUASTAT total (internal +
//     external) per-capita figure. So Egypt's ~9 m³/person/year here is
//     truthful but half the story: it is what the Nile floodplain generates
//     on its own, not what Egyptians actually have to live on once the
//     river's external two-thirds is counted. The prop name and the note
//     below say "internal", not "total", so nobody mistakes one for the
//     other downstream.
//
// The third companion, ER.H2O.FWST.ZS, needed no substitution: it IS the
// official SDG 6.4.2 metric named in this project's brief — freshwater
// withdrawal as a percentage of AVAILABLE resources, i.e. internal plus
// external inflow, which is the one WDI number that is dependency-adjusted
// even though it is not the ratio itself.
//
// # WHAT THIS IS NOT
//
// Two other layers already draw water on this globe and this one answers a
// different question from both. water_stress.go (WRI Aqueduct, via Resource
// Watch) draws sub-national river-BASIN outlines scored on the same kind of
// withdrawal-over-supply ratio — it says where the ground is dry, at basin
// resolution, without regard to borders. basins.go's TransboundaryBasins
// (TFDD) draws basin outlines too, but for a different purpose again: which
// states share a basin's drainage and how many treaties govern it — the
// diplomacy of a basin, not a country's supply. This layer is neither: one
// mark per COUNTRY, no geometry, answering "how exposed is this country's
// water supply", the way governance.go and state_capacity.go answer their
// own country-level questions. All three can disagree about the same river
// and all three would be right, because they are not measuring the same
// thing.
//
// # THE FLAT-SERIES TRAP
//
// AQUASTAT itself is a survey, not a live count — country desks report
// every few years, not annually — and WDI forward-fills the last reported
// figure across the calendar years in between rather than leaving them
// null. Bangladesh's ER.H2O.FWTL.ZS is the identical 34.1619047619048 for
// EVERY year from 2015 to 2022, to fourteen significant figures: one survey
// round, copied eight times. That is not a caching bug in this file if it
// shows up again in the cached series; it is what the source does. Trend
// language ("has changed since X") would misrepresent a single reading as a
// span of observations, which is why this layer, unlike governance.go and
// state_capacity.go, publishes no 5-year change figure.
//
// Keyless, WDI (source 2, the default). Three requests a day — the
// headline plus two companions, ~700 KB each — plus the shared country
// table for the aggregate filter, cached for twenty hours.
const waterURL = "https://api.worldbank.org/v2/country/all/indicator/%s?format=json&per_page=20000&date=%d:%d"

const (
	waterHeadline = "ER.H2O.FWTL.ZS" // Annual freshwater withdrawals, total (% of internal resources)

	waterCacheFile = "wdi-water-dependency.json"
	// Twenty hours, under the 24 h interval, so a poll that lands exactly a
	// day after the last one refreshes rather than finding a cache a few
	// milliseconds inside its TTL.
	waterCacheTTL = 20 * time.Hour
	// A decade of series, same as governance.go and state_capacity.go,
	// though the flat-series trap above means several of those ten points
	// are often one survey round repeated rather than ten observations.
	waterSeriesYears = 10
	// A country whose last figure is older than this, counted from the
	// newest year in the file, has stopped being surveyed and is dropped.
	waterStaleYears = 2
)

// The two companions, in the order they appear as properties. The prop name
// is the key of the record's companion series too, so the cache file reads
// as the layer does.
var waterCompanions = []struct{ code, prop string }{
	{"ER.H2O.INTR.PC", "internal_freshwater_pc_m3"}, // internal only — see the doc comment
	{"ER.H2O.FWST.ZS", "water_stress_pct"},           // SDG 6.4.2, dependency-adjusted
}

// waterNote is carried on every point so the substitution is visible beside
// the number, not only in source code a viewer of the map will never read.
const waterNote = "AQUASTAT's dependency ratio (share of renewable water originating abroad) was not reachable through a keyless bulk file or API; this figure is World Bank WDI's ER.H2O.FWTL.ZS, freshwater withdrawal as a percentage of INTERNAL renewable resources only, which can exceed 100% and is a proxy for dependency rather than the ratio itself"

type WaterDependency struct {
	client *http.Client
	geo    *geocoder
}

func NewWaterDependency() *WaterDependency {
	return &WaterDependency{
		client: NewClient(90 * time.Second),
		geo:    newGeocoder("radar-countries.json"), // shares the country table
	}
}

func (w *WaterDependency) Name() string { return "water_dependency" }

// The survey behind this refreshes on its own schedule, not daily — see the
// flat-series trap above — but the poll is daily anyway so a new round is
// picked up within a day of WDI publishing it, and so whatever a network
// blip left unplaced gets a second pass at the geocoder.
func (w *WaterDependency) Interval() time.Duration { return 24 * time.Hour }

// The first run geocodes whatever countries the shared table has not
// already met, at one Nominatim request a second. Governance, state
// capacity, food dependence and displacement have usually placed nearly all
// of them by the time this feed runs.
func (w *WaterDependency) Timeout() time.Duration { return 10 * time.Minute }

// waterRow is one country-year of one indicator as the API returns it.
type waterRow struct {
	Country struct {
		ID   string `json:"id"`
		Name string `json:"value"`
	} `json:"country"`
	ISO3  string   `json:"countryiso3code"`
	Date  string   `json:"date"`
	Value *float64 `json:"value"`
}

type waterRecord struct {
	ISO    string             `json:"iso"`
	Name   string             `json:"name"`
	Series map[string]float64 `json:"series"` // withdrawal % of internal resources, year -> value
	// Companions as year -> value under their prop name, so "latest" can be
	// found per indicator: coverage differs between the two.
	Companions map[string]map[string]float64 `json:"companions,omitempty"`
}

func (w *WaterDependency) Fetch(ctx context.Context) ([]Point, error) {
	var records []waterRecord
	if err := cachedJSON("water_dependency", waterCacheFile, waterCacheTTL, func() ([]byte, error) {
		recs, err := w.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("water_dependency: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	for _, r := range records {
		value, year := latestOf(r.Series)
		if year == "" {
			continue
		}
		// govName (governance.go) turns "Egypt, Arab Rep." into "Egypt": same
		// Bank, same statistical names, same gazetteer on the other side.
		name := govName(r.Name)
		id := "country-name:" + strings.ToLower(name)
		loc, ok := w.geo.lookup(id)
		if !ok {
			loc, ok = w.geo.resolve(ctx, id, name, "")
		}
		if !ok {
			slog.Warn("water_dependency: country could not be placed", "country", r.Name)
			continue
		}
		props := map[string]any{
			"country":                            name,
			"withdrawal_pct_internal_resources":  govRound(value),
			"dependency_band":                    waterBand(value),
			"year":                               year,
			"series":                             r.Series,
			"series_unit":                        "freshwater withdrawal, % of internal renewable resources (World Bank WDI ER.H2O.FWTL.ZS)",
			"precision":                          "country",
			"note":                               waterNote,
		}
		for _, c := range waterCompanions {
			if v, y := latestOf(r.Companions[c.prop]); y != "" {
				props[c.prop] = govRound(v)
				props[c.prop+"_year"] = y
			}
		}
		points = append(points, Point{
			ID:    "water-" + r.ISO,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: waterLabel(name, value, year),
			Time:  now,
			Props: props,
		})
	}
	w.geo.save()
	if len(points) == 0 {
		return nil, fmt.Errorf("water_dependency: none of %d countries could be placed", len(records))
	}
	return points, nil
}

// collect fetches the country table, the headline indicator and the two
// companions, and reduces them to one record per country. The shape mirrors
// governance.go's collect and state_capacity.go's collect exactly; see
// either for why the trim-then-stale order matters.
func (w *WaterDependency) collect(ctx context.Context) ([]waterRecord, error) {
	aggregates, err := w.aggregates(ctx)
	if err != nil {
		return nil, fmt.Errorf("country table: %w", err)
	}

	to := time.Now().UTC().Year()
	from := to - waterSeriesYears - 1

	rows, err := w.indicator(ctx, waterHeadline, from, to)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", waterHeadline, err)
	}
	byISO := map[string]*waterRecord{}
	newest := 0
	for _, row := range rows {
		year, ok := waterKey(row, aggregates)
		if !ok {
			continue
		}
		rec := byISO[row.ISO3]
		if rec == nil {
			rec = &waterRecord{ISO: row.ISO3, Name: row.Country.Name, Series: map[string]float64{}}
			byISO[row.ISO3] = rec
		}
		rec.Series[row.Date] = *row.Value
		if year > newest {
			newest = year
		}
	}
	if len(byISO) == 0 {
		return nil, fmt.Errorf("%s: no country-years with a value in %d rows — has the code been renamed?", waterHeadline, len(rows))
	}

	// The companions are optional: a country with no per-capita figure is
	// still on the map, and an indicator whose request failed costs one
	// property, not the layer. The headline is the only thing that can fail
	// the poll.
	floor := strconv.Itoa(newest - waterSeriesYears + 1)
	for _, c := range waterCompanions {
		rows, err := w.indicator(ctx, c.code, from, to)
		if err != nil {
			slog.Warn("water_dependency: companion unavailable", "indicator", c.code, "err", err)
			continue
		}
		series := map[string]map[string]float64{}
		cNewest := 0
		for _, row := range rows {
			year, ok := waterKey(row, aggregates)
			if !ok {
				continue
			}
			if byISO[row.ISO3] == nil {
				continue // a companion for a country with no headline figure has nothing to attach to
			}
			if series[row.ISO3] == nil {
				series[row.ISO3] = map[string]float64{}
			}
			series[row.ISO3][row.Date] = *row.Value
			if year > cNewest {
				cNewest = year
			}
		}
		cStale := strconv.Itoa(cNewest - waterStaleYears)
		for iso, ser := range series {
			govTrim(ser, floor)
			if _, latest := latestOf(ser); latest == "" || latest < cStale {
				continue
			}
			rec := byISO[iso]
			if rec.Companions == nil {
				rec.Companions = map[string]map[string]float64{}
			}
			rec.Companions[c.prop] = ser
		}
	}

	// Trim the headline to the decade ending at the newest year in the
	// file, and drop countries no longer surveyed.
	stale := strconv.Itoa(newest - waterStaleYears)
	out := make([]waterRecord, 0, len(byISO))
	for _, r := range byISO {
		govTrim(r.Series, floor)
		if _, latest := latestOf(r.Series); latest == "" || latest < stale {
			continue
		}
		out = append(out, *r)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("every one of %d countries is stale against %d", len(byISO), newest)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ISO < out[j].ISO })
	return out, nil
}

// waterKey decides whether a row is a country-year worth keeping. It drops
// null values, aggregates by either of their ids (see the country table
// note in governance.go — the same World Bank shape applies here), and rows
// whose year does not parse.
func waterKey(row waterRow, aggregates map[string]bool) (year int, ok bool) {
	if row.Value == nil || row.ISO3 == "" || row.Country.Name == "" {
		return 0, false
	}
	if aggregates[row.ISO3] || aggregates[row.Country.ID] {
		return 0, false
	}
	y, err := strconv.Atoi(row.Date)
	if err != nil {
		return 0, false
	}
	return y, true
}

// aggregates returns every id — three-letter and two-letter — the Bank's
// country table marks as a grouping rather than a country. Copied from
// governance.go and state_capacity.go, which explain why both id forms are
// kept: income-group aggregates only carry the alpha-2.
func (w *WaterDependency) aggregates(ctx context.Context) (map[string]bool, error) {
	b, err := getBody(ctx, w.client, wbCountriesURL, nil)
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
	delete(agg, "") // a blank id must never be in the set — see governance.go
	if n < 40 {
		return nil, fmt.Errorf("only %d aggregates in %d countries — the region field has moved", n, len(countries))
	}
	return agg, nil
}

// indicator fetches one WDI series for every country over a year range. The
// response shape and both its traps — [metadata, rows] rather than an
// object, and a ONE-element array on an unknown code — are exactly
// governance.go's; see indicator() there for the detail.
func (w *WaterDependency) indicator(ctx context.Context, code string, from, to int) ([]waterRow, error) {
	b, err := getBody(ctx, w.client, fmt.Sprintf(waterURL, code, from, to), nil)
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
		return nil, fmt.Errorf("result paginated (%d pages) — per_page ceiling has dropped", meta.Pages)
	}
	var rows []waterRow
	if err := json.Unmarshal(out[1], &rows); err != nil {
		return nil, fmt.Errorf("decode rows: %w", err)
	}
	return rows, nil
}

// waterBand categorises the headline by withdrawal pressure on a country's
// OWN internal water, not by how much of its water crosses a border — see
// the doc comment at the top of this file for why that distinction matters
// here and not in a layer with the real dependency ratio. 100% is the line
// past which a country is drawing more than its entire internal renewable
// supply every year, which nothing does without a transboundary river,
// fossil groundwater being mined down, or the sea; 40% is FAO/WRI's usual
// "high water stress" line, applied here to the more conservative
// internal-only denominator, which is the safer direction to be wrong in.
func waterBand(v float64) string {
	switch {
	case v >= 100:
		return "critical"
	case v >= 40:
		return "high"
	}
	return "moderate"
}

func waterLabel(name string, v float64, year string) string {
	return fmt.Sprintf("%s — freshwater withdrawal at %.0f%% of internal renewable resources (%s)", name, v, year)
}
