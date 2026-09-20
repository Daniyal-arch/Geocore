package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"sort"
	"time"
)

// FEWS NET / IPC acute food insecurity — WHERE people are in crisis right
// now, area by area, not how exposed a country's food supply is on paper.
//
// # THIS IS NOT food_dependence.go
//
// foodsecurity.go (food_dependence in the registry) publishes FAO's cereal
// import dependency ratio: one number per COUNTRY, once a year, saying how
// much of a nation's grain arrives by ship. It is a structural, slow-moving
// exposure metric — Egypt importing most of its wheat is true in a calm year
// and a crisis year alike. This source publishes the opposite kind of fact:
// the IPC's own classification of acute food insecurity, one phase per
// classified AREA — a district, a livelihood zone, occasionally a whole
// country when that is the finest resolution analysed — updated every time
// FEWS NET or a national IPC Technical Working Group publishes a new
// analysis. Where food_dependence says "this country is structurally
// exposed", this layer says "this specific district is in Emergency right
// now". They are meant to be read together, not confused for each other.
//
// IPC phases: 1 Minimal, 2 Stressed, 3 Crisis, 4 Emergency, 5 Famine. Only
// the CURRENT SITUATION scenario is published — not the near-term or
// medium-term PROJECTIONS the same dataset carries, which are a forecast,
// not an observation.
//
// # THE ENDPOINT IGNORES EVERY PAGINATION KNOB IT WAS TRIED WITH
//
// fdw.fews.net is a Django REST Warehouse over the whole FEWS NET/IPC fact
// table, and /api/ipcphase/ is the raw fact table: one row per admin unit
// per scenario per historical reporting period, back to 2009 for some
// countries. Measured against it directly:
//
//   - `limit=`, `page_size=` and `offset=` are ALL SILENTLY IGNORED. A
//     request for `limit=3` returns the same unbounded result set as no
//     limit at all — there is no error, no truncation notice, just every row
//     that matches the other filters. A caller that trusts `limit` will
//     decode a much bigger answer than it expected rather than getting a
//     short one.
//   - `reporting_date__gte=` and similar range lookups are ALSO silently
//     ignored — the response contains rows from 2019 through the present
//     regardless. This is the dangerous kind of trap: it looks like
//     filtering and is not, so it is not relied on here at all.
//   - `format=geojson` answers HTTP 502 (Bad Gateway) on this endpoint, not
//     a smaller or slower success. There is no working geometry to be had
//     from ipcphase, at any query shape tried. See PLACEMENT below for how
//     areas are located instead.
//   - `country_code=` and `scenario=` ARE honoured — confirmed by requesting
//     `country_code=ET` and getting back only Ethiopia, `scenario=CS` and
//     getting back only the Current Situation scenario.
//   - `fields=` trims the response to the named columns, but SILENTLY DROPS
//     SOME OF THEM RATHER THAN ERRORING. A dotted/related-table name such as
//     `geographic_unit__centroid` — which would have joined in the
//     coordinate FEWS's own gazetteer holds for the admin unit, sparing this
//     source a geocoder entirely — is dropped with no warning; so,
//     separately, are `reporting_date`, `projection_start` and
//     `projection_end` THEMSELVES, the very columns a "reporting period"
//     would come from. They are ordinary keys in an unfiltered record, and
//     every other requested column comes back fine; asking for those three
//     specifically just produces a record silently missing three keys. The
//     centroid genuinely exists too (confirmed at
//     /api/geographicunit/{id}/, one row at a time) but joining it here does
//     not scale to the thousands of areas this source publishes one request
//     at a time. So this source reads `modified` instead — a plain column
//     that DOES survive `fields=` — as its notion of "when this
//     classification was last touched", and places every admin unit through
//     the shared geocoder rather than a centroid join.
//
// With no working row limit, the only bound on the download is `scenario=CS`
// itself — cutting out the near/medium-term projections — plus `fields=`
// trimming every column this source does not read. What comes back is still
// the CURRENT SITUATION scenario's ENTIRE HISTORY for every admin unit FEWS
// NET has ever classified: measured at 232,707 rows, decoded in under 30 s.
// There is no second request to make it smaller — this concentrates ALL of
// the reduction into the code below rather than the query string, unlike
// most other sources in this package.
//
// # REDUCING HISTORY TO A CURRENT SNAPSHOT
//
// Every admin unit's CURRENT row is the one with the newest `modified`
// timestamp among rows sharing its fnid — so the whole file is grouped by
// fnid and only the latest survives.
//
// FNID ENCODES A BOUNDARY VINTAGE, NOT JUST A PLACE. When FEWS NET redraws
// its admin units — a livelihood-zone revision, a new administrative map —
// the same real-world place gets a NEW fnid and the old one simply stops
// being reported. Ethiopia's Abaala carries both "ET2021C1020203" (last
// touched 2022) and "ET2023C1020203" (touched through the present). Taking
// the newest row per fnid alone would draw BOTH — one live, one a boundary
// that has not been current in years — as two dots on the same district.
// The fix: after finding each fnid's own newest `modified` value, the
// NEWEST VALUE SEEN ANYWHERE in the file is used as a moving reference
// point, and any fnid whose own newest value falls more than
// fewsStaleWindow behind it is dropped as a retired vintage. This mirrors
// governance.go's govStaleYears — measured from the data's own newest
// point, not from wall-clock "now", because the upstream can itself lag by
// a reporting cycle or two, and comparing against today would then discard
// everything.
//
// pct_phase3/4/5 (the share of an area's POPULATION in that phase or worse)
// are a different question — burden, not classification — and are not
// read here; `value` is the area's own overall IPC phase, always an integer
// 1-5 as a float, and that is what this source publishes.
//
// # PLACEMENT
//
// Every admin unit is a NAME, not a coordinate — geographic_unit_full_name
// ("Abaala, Kilbati, Afar, Ethiopia") goes to the shared, Nominatim-backed
// geocoder that governance.go and food_dependence.go already use for
// countries, restricted to the unit's own country via country_code. Sharing
// the geocoder means sharing its cache file, its disk persistence and its
// one-request-a-second throttle — see geocoder.go's "ONE GEOCODER PER FILE"
// note. Keys carry a "fews:" prefix so an admin unit here can never collide
// with the "country-name:" keys the other sources already keep in the same
// file. THE FIRST RUN IS SLOW: several thousand admin units, each a fresh
// Nominatim lookup at just under 1.1 s apart, can run well past half an
// hour. The table is permanent on disk, so every poll after the first pays
// nothing for a name it has already resolved.
//
// # RIGHTS
//
// FEWS NET / USAID. Public domain — a US government work.
const (
	fewsIPCPhaseURL = "https://fdw.fews.net/api/ipcphase/"

	fewsProvenance = "FEWS NET / USAID, public domain"

	// The layer is refreshed as new IPC analyses are published — a handful
	// of countries a month, not all of them at once — so six hours is often
	// enough to notice a new one quickly without polling an unpaginated,
	// quarter-million-row endpoint any faster than that.
	fewsInterval = 6 * time.Hour

	// Under fewsInterval, so a poll landing exactly on the boundary refreshes
	// rather than finding a cache a few milliseconds inside its TTL and
	// skipping the network for another six hours.
	fewsCacheTTL = 5*time.Hour + 30*time.Minute

	// THE CACHE HOLDS THE REDUCED CURRENT SNAPSHOT, NOT THE UPSTREAM'S
	// ENTIRE HISTORY, so its name carries a version. Change the reduction,
	// the staleness window or the fewsArea shape, and bump this — otherwise
	// the old answer is served for up to fewsCacheTTL while the new code
	// looks like it did nothing.
	fewsCacheFile = "food_insecurity_v1.json"

	// fewsStaleWindow is how far an admin unit's own newest `modified` value
	// may lag the newest `modified` value seen anywhere in the file before
	// it is dropped as a retired boundary vintage or a country FEWS NET has
	// stopped covering. IPC analyses run roughly two to three times a year;
	// 400 days comfortably spans a missed cycle without keeping fnids that
	// have not been touched in well over a year.
	fewsStaleWindow = 400 * 24 * time.Hour
)

// fewsPhaseLabel is the IPC scale this source publishes against. Built from
// the numeric `value` this source reads, not from the upstream's own
// `description` text, so the label is stable even if FEWS NET reworks its
// wording ("Catastrophe" has been used for Famine-adjacent contexts
// elsewhere in the IPC ecosystem; this source always says "Famine").
var fewsPhaseLabel = map[int]string{
	1: "Minimal",
	2: "Stressed",
	3: "Crisis",
	4: "Emergency",
	5: "Famine",
}

type FoodInsecurity struct {
	client *http.Client
	geo    *geocoder
}

func NewFoodInsecurity() *FoodInsecurity {
	return &FoodInsecurity{
		// One unpaginated request for the whole Current Situation history —
		// measured at 232,707 rows, decoded well under a minute. Generous
		// margin anyway: an upstream this quirky about its query parameters
		// earns a wide client timeout on general principle, and the real
		// cost on a cold run is the geocoding after it, not this request.
		client: NewClient(10 * time.Minute),
		geo:    newGeocoder("radar-countries.json"), // shares the country/place table
	}
}

func (f *FoodInsecurity) Name() string { return "food_insecurity" }

// Interval matches fewsInterval; the disk cache (TTL just under it) is what
// makes a restart cheap rather than a fresh download every time.
func (f *FoodInsecurity) Interval() time.Duration { return fewsInterval }

// Timeout has to cover a cold poll where BOTH the ~30 s download AND
// geocoding every newly-seen admin unit happen back to back — thousands of
// them at just under 1.1 s apart on a truly first run. Once the geocoder
// table and the data cache both exist, a poll is milliseconds; this budget
// is for the day both are missing, and cachedJSON's "stale beats empty" rule
// means a poll that still runs past it costs a retry, not an empty layer.
func (f *FoodInsecurity) Timeout() time.Duration { return 90 * time.Minute }

// fewsRow is one record as /api/ipcphase/ returns it, trimmed by `fields=`
// to the columns this source reads. `modified` stands in for a reporting
// period — see the doc comment on why reporting_date itself cannot be
// requested this way.
type fewsRow struct {
	FNID         string   `json:"fnid"`
	Country      string   `json:"country"`
	CountryCode  string   `json:"country_code"`
	UnitName     string   `json:"geographic_unit_name"`
	UnitFullName string   `json:"geographic_unit_full_name"`
	UnitType     string   `json:"unit_type"`
	Value        *float64 `json:"value"` // pointer: null is common for rows this source skips
	Modified     string   `json:"modified"`
	Scenario     string   `json:"scenario"`
	ScenarioName string   `json:"scenario_name"`
}

// fewsArea is one CURRENT classified area, in the shape the cache stores —
// the reduced answer, not the raw history above.
type fewsArea struct {
	FNID        string `json:"fnid"`
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	AdminName   string `json:"admin_name"`
	UnitType    string `json:"unit_type"`
	Phase       int    `json:"phase"`
	Modified    string `json:"modified"` // full timestamp, kept for the "period" prop
	Scenario    string `json:"scenario_name"`
}

func fewsURL() string {
	q := url.Values{}
	q.Set("format", "json")
	// The one filter this source relies on to keep the download to a single
	// scenario. See the doc comment: date filters are ignored, so this and
	// fields= are the entire query-string budget available.
	q.Set("scenario", "CS")
	q.Set("fields", "fnid,country,country_code,geographic_unit_name,"+
		"geographic_unit_full_name,unit_type,value,modified,scenario,scenario_name")
	return fewsIPCPhaseURL + "?" + q.Encode()
}

func (f *FoodInsecurity) Fetch(ctx context.Context) ([]Point, error) {
	var areas []fewsArea
	if err := cachedJSON("food_insecurity", fewsCacheFile, fewsCacheTTL, func() ([]byte, error) {
		return f.collect(ctx)
	}, &areas); err != nil {
		return nil, fmt.Errorf("food_insecurity: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(areas))
	byPhase := map[int]int{}
	unplaced := 0
	for _, a := range areas {
		id := "fews:" + a.FNID
		loc, ok := f.geo.lookup(id)
		if !ok {
			loc, ok = f.geo.resolve(ctx, id, a.AdminName, a.CountryCode)
		}
		if !ok {
			unplaced++
			continue
		}

		// The gazetteer found the unit itself, or only the region it sits
		// in — meteoalarm.go's Approx convention: say which, in words, so a
		// reader never mistakes a province-level guess for the district.
		precision := "administrative unit centre"
		if loc.Approx {
			precision = "coarser match — the admin unit was not found by name; placed at its enclosing region instead"
		}

		label := fewsPhaseLabel[a.Phase]
		props := map[string]any{
			"phase":       a.Phase,
			"phase_label": label,
			"country":     a.Country,
			"admin_name":  a.AdminName,
			"period":      fewsPeriod(a.Modified),
			"scenario":    a.Scenario,
			"precision":   precision,
			"source":      fewsProvenance,
			"fnid":        a.FNID,
			"unit_type":   a.UnitType,
		}
		points = append(points, Point{
			ID:    "fews-" + a.FNID,
			Lat:   loc.Lat,
			Lon:   loc.Lon,
			Label: fmt.Sprintf("%s — %s (IPC Phase %d)", a.AdminName, label, a.Phase),
			Time:  now,
			Props: props,
		})
		byPhase[a.Phase]++
	}
	f.geo.save()
	if unplaced > 0 {
		slog.Warn("food_insecurity: admin units could not be placed", "count", unplaced, "of", len(areas))
	}
	if len(points) == 0 {
		return nil, fmt.Errorf("food_insecurity: none of %d classified areas could be placed", len(areas))
	}
	slog.Info("food_insecurity: built", "areas", len(points),
		"phase1", byPhase[1], "phase2", byPhase[2], "phase3", byPhase[3],
		"phase4", byPhase[4], "phase5", byPhase[5])
	return points, nil
}

// collect downloads the whole Current Situation history in one request and
// reduces it to the current snapshot. It is the `download` half of
// cachedJSON, so its bytes are decoded — and only then written — by the
// caller.
func (f *FoodInsecurity) collect(ctx context.Context) ([]byte, error) {
	b, err := getBody(ctx, f.client, fewsURL(), nil)
	if err != nil {
		return nil, err
	}
	var rows []fewsRow
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("zero rows for scenario=CS — the endpoint or the filter has changed shape")
	}

	// Pass 1: the newest `modified` per fnid, and the newest value seen
	// anywhere — the moving reference point the staleness cut uses.
	type latest struct {
		row fewsRow
		mod string
	}
	byFNID := make(map[string]latest, 8192)
	var newest string
	for _, r := range rows {
		if r.FNID == "" || r.Value == nil || r.Scenario != "CS" || r.Modified == "" {
			continue
		}
		if r.Modified > newest {
			newest = r.Modified
		}
		if cur, ok := byFNID[r.FNID]; !ok || r.Modified > cur.mod {
			byFNID[r.FNID] = latest{row: r, mod: r.Modified}
		}
	}
	if newest == "" {
		return nil, fmt.Errorf("no usable `modified` values in %d rows", len(rows))
	}

	// Pass 2: drop retired boundary vintages (see the doc comment), keep an
	// integer 1-5 phase, and reduce to the compact cache shape.
	floor := fewsStaleFloor(newest)
	out := make([]fewsArea, 0, len(byFNID))
	dropped := 0
	for fnid, l := range byFNID {
		if floor != "" && l.mod < floor {
			dropped++
			continue
		}
		phase := fewsPhase(*l.row.Value)
		if phase == 0 {
			continue
		}
		name := squash(l.row.UnitFullName)
		if name == "" {
			name = squash(l.row.UnitName)
		}
		if name == "" {
			continue
		}
		out = append(out, fewsArea{
			FNID:        fnid,
			Country:     squash(l.row.Country),
			CountryCode: l.row.CountryCode,
			AdminName:   name,
			UnitType:    l.row.UnitType,
			Phase:       phase,
			Modified:    l.mod,
			Scenario:    squash(l.row.ScenarioName),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%d admin units decoded, none within %s of the newest value %s",
			len(byFNID), fewsStaleWindow, newest)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FNID < out[j].FNID })

	slog.Info("food_insecurity: reduced", "history_rows", len(rows), "admin_units", len(byFNID),
		"current", len(out), "dropped_stale", dropped, "newest_modified", newest)
	return json.Marshal(out)
}

// fewsPhase turns the upstream's float `value` into a validated IPC phase.
// It is reported as a whole number wearing a float type (4.0, not 4 or
// "4"); anything outside 1-5 — a null already filtered above, or a code this
// source has not seen — comes back 0, which the caller treats as "skip".
func fewsPhase(v float64) int {
	p := int(math.Round(v))
	if p < 1 || p > 5 {
		return 0
	}
	return p
}

// fewsPeriod trims a `modified` timestamp ("2026-07-10T18:03:51") to its
// month ("2026-07") for the "period" prop — a day-and-time is more precision
// than a reporting cycle actually carries.
func fewsPeriod(modified string) string {
	if len(modified) >= 7 {
		return modified[:7]
	}
	return modified
}

// fewsStaleFloor is the earliest `modified` value, as of newest, that counts
// as current. A value that fails to parse returns "" — the caller's guard
// then keeps everything rather than discarding the whole file over one
// malformed value, favouring a stale point over a missing one.
func fewsStaleFloor(newest string) string {
	t, err := time.Parse("2006-01-02T15:04:05", newest)
	if err != nil {
		return ""
	}
	return t.Add(-fewsStaleWindow).Format("2006-01-02T15:04:05")
}
