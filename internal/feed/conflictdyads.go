// UCDP Dyadic Dataset — which STATES are fighting which states, not what
// happened where. conflict.go (UCDP GED) and ucdp_conflict in the conflict
// group already cover individual lethal events; this is the relationship
// layer next to alliances.go and arms_transfers.go: one arc per state-vs-state
// armed conflict, capital to capital, and one mark per state summarising how
// many it is in and how serious the worst of them has been.
//
// THE DYADIC DATASET IS A DYAD-YEAR PANEL, ONE ROW PER YEAR A DYAD WAS
// RECORDED. A dyad that fought in 1988 and never again has a row for 1988 and
// none after; a dyad still going has a row for the dataset's latest year.
// "Take latest year per dyad" (dyad_id, not the country pair — see the TRAP
// below) is therefore both the simplest read and the correct one: the
// occupant of that row already IS the dyad's current status.
//
// TRAP: THE VERSION REQUESTED, v25.1, NO LONGER EXISTS ON UCDP'S DOWNLOAD
// PAGE. It was superseded by v26.1 before this file was written (checked
// live). Rather than hardcode a stale, now-404 filename, this downloads the
// real latest — v26.1 — and says so honestly in the source string below.
// UCDP ships one dated zip per release with the version baked into the
// filename and no "latest" alias to probe, so — like basins.go's static
// GitHub Pages release — bumping the version here is a manual, occasionally
// necessary chore, and a 404 on conflictDyadsZipURL is the symptom.
//
// TRAP: THERE IS NO ep_end COLUMN IN THIS FILE. The brief for this source
// named one, but ep_end/ep_end_date belongs to the separate UCDP/PRIO Armed
// Conflict Dataset (the conflict-level one), not the Dyadic dataset actually
// downloaded here — confirmed against the real v26.1 header, reproduced in
// need below. This turns out not to cost anything: because every row is
// already "the dyad's status in year Y" (see above), the dyad-year panel
// shape gives the same signal ep_end would have — a dyad with no row past
// year N had already gone quiet by N. "active" is therefore computed purely
// from recency: the dyad's latest row is from THIS year or last year.
//
// TRAP: THE STATE-VS-STATE FILTER IS gwno PRESENCE, NOT type_of_conflict.
// Both gwno_a and gwno_b are set only when that side is a government with a
// Gleditsch-Ward code — the direct test for "is this a state" the brief asks
// for. Empirically, on v26.1, that is exactly the 155 rows coded
// type_of_conflict==2 (interstate) and no others; nothing here assumes that
// holds forever, since gwno presence is the more literal and more robust of
// the two tests.
//
// TRAP: A HANDFUL OF DYADS ARE COALITIONS, NOT PAIRS. side_a or side_b
// occasionally holds several governments joined by ", " — the Arab coalition
// against Israel in 1948, the UK+US against Yemen in 2024-25. That joined
// string does not match any single country name, CountryTable.Resolve fails
// on it, and it is logged as unresolved and dropped rather than guessed at
// (which member would even be "the" origin?) or silently split into routes
// nobody coded. Five of 53 state-vs-state dyads in v26.1 are lost this way.
//
// TRAP: "Government of " MUST BE STRIPPED BEFORE Resolve, OR NOTHING
// RESOLVES. UCDP writes every side as "Government of X"; neither govName nor
// countryKey in countries.go strip that prefix (they exist to fix World Bank
// and other statistical-source spellings, not this one), so passing the raw
// column value fails resolution on literally every row, state-vs-state or
// not. Stripped here, once, before Resolve — which still does its own
// parenthetical-stripping and alias work, so "Russia (Soviet Union)" still
// finds RUS and "Government of Yemen (North Yemen)" still finds YEM via the
// existing "yemen" alias.
//
// TRAP: A FEW SIDES NAME STATES THAT NO LONGER EXIST. South Yemen, South
// Vietnam, and the former princely state of Hyderabad all take part in old
// interstate dyads and none has a modern ISO3 in the World Bank capitals
// table every relationship layer here resolves through. Logged as
// unresolved and dropped — correctly: there is no capital to put the mark on.
//
// WHAT IS CACHED is the filtered, latest-per-dyad row set — not the ~600 KB
// raw CSV, and not the resolved result either. Resolution happens on every
// Fetch, not inside download(), for the same reason as alliances.go: the
// shared country table loads in the background and may still be empty the
// first time this polls, and baking "mostly unresolved" into a 24 h cache
// would freeze that for a day rather than one poll.
package feed

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// The entry inside the zip is named for its version (Dyadic_v26_1.csv)
	// and is found by extension rather than hardcoded name — see the TRAP
	// above about the version living in the filename.
	conflictDyadsZipURL = "https://ucdp.uu.se/downloads/dyadic/ucdp-dyadic-261-csv.zip"

	// Published roughly annually; 24 h is only so a fixed release is re-read
	// at all after a restart, same reasoning as every static-file source in
	// this package.
	conflictDyadsCacheTTL  = 24 * time.Hour
	conflictDyadsCacheFile = "ucdp_conflict_dyads_v1.json"

	conflictDyadsProvenance = "UCDP Dyadic Dataset v26.1"
)

// ConflictDyads publishes one arc per state-vs-state armed conflict dyad (its
// latest recorded year) and one mark per state summarising its conflicts.
type ConflictDyads struct {
	client *http.Client

	// FetchRoutes reads what the most recent Fetch built — same one-poll,
	// one-download shape as alliances.go and arms_transfers.go.
	mu     sync.RWMutex
	routes []Route
}

func NewConflictDyads() *ConflictDyads {
	// The zip is under 100 KB; three minutes is headroom for a country-table
	// Refresh landing inside the same poll if nothing else has warmed it yet.
	return &ConflictDyads{client: NewClient(2 * time.Minute)}
}

func (c *ConflictDyads) Name() string { return "conflict_dyads" }

// Interval matches the cache TTL: the disk copy is what makes a daily poll
// survive a restart without re-downloading and re-parsing the release.
func (c *ConflictDyads) Interval() time.Duration { return conflictDyadsCacheTTL }

func (c *ConflictDyads) Timeout() time.Duration { return 3 * time.Minute }

// dyadRow is one state-vs-state dyad's LATEST recorded year — the shape
// download() reduces the release to. Names are exactly what UCDP writes
// (side_a/side_b), unstripped, so the raw provenance survives the cache; the
// "Government of " strip happens at resolution time in Fetch.
type dyadRow struct {
	DyadID         string `json:"dyad_id"`
	SideA          string `json:"side_a"`
	SideB          string `json:"side_b"`
	Year           int    `json:"year"`
	Intensity      int    `json:"intensity"` // 1 = minor (<1,000 deaths that year), 2 = war
	TypeOfConflict string `json:"type_of_conflict"`
	StartDate      string `json:"start_date"`
}

// dyadCache is what ucdp_conflict_dyads_v1.json holds.
type dyadCache struct {
	Dyads []dyadRow `json:"dyads"`
}

// Fetch decodes the cached, filtered dyads, resolves both sides against the
// shared country table, and parks the arcs for FetchRoutes.
func (c *ConflictDyads) Fetch(ctx context.Context) ([]Point, error) {
	var cache dyadCache
	if err := cachedJSON("conflict_dyads", conflictDyadsCacheFile, conflictDyadsCacheTTL, func() ([]byte, error) {
		return c.download(ctx)
	}, &cache); err != nil {
		return nil, fmt.Errorf("conflict_dyads: %w", err)
	}

	// SHARED TABLE, per this project's convention: a caller that arrives
	// before the background load finishes calls Refresh itself, once.
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			slog.Warn("conflict_dyads: country table unavailable, dyads will not resolve this poll", "err", err)
		}
	}

	now := time.Now().UTC()
	// No ep_end in this dataset (see package TRAP) — recency is the only
	// signal available, and per the brief a dyad counts as active if its
	// latest row is from this year or last year.
	activeCutoff := now.Year() - 1

	// Local type: a per-state rollup, built while walking the resolved
	// dyads once below. Kept function-local (basins.go's download() does the
	// same with `shape`) since nothing outside Fetch needs it.
	type convState struct {
		c           Country
		activeCount int
		hasWar      bool
		hasActive   bool
	}
	states := map[string]*convState{}
	touch := func(cc Country, active, isWar bool) {
		s, ok := states[cc.ISO3]
		if !ok {
			s = &convState{c: cc}
			states[cc.ISO3] = s
		}
		if active {
			s.activeCount++
			s.hasActive = true
		}
		if isWar {
			s.hasWar = true
		}
	}

	unresolved := map[string]bool{}
	routes := make([]Route, 0, len(cache.Dyads))
	for _, d := range cache.Dyads {
		from, ok1 := countries.Resolve(strings.TrimPrefix(d.SideA, "Government of "))
		to, ok2 := countries.Resolve(strings.TrimPrefix(d.SideB, "Government of "))
		if !ok1 {
			unresolved[d.SideA] = true
		}
		if !ok2 {
			unresolved[d.SideB] = true
		}
		if !ok1 || !ok2 || from.ISO3 == "" || to.ISO3 == "" || from.ISO3 == to.ISO3 {
			continue
		}

		active := d.Year >= activeCutoff
		isWar := d.Intensity == 2

		routes = append(routes, Route{
			ID:    fmt.Sprintf("conflict-%s-%s-%d", from.ISO3, to.ISO3, d.Year),
			Label: from.Name + " – " + to.Name,
			Segments: []Segment{{
				{from.Lon, from.Lat},
				{to.Lon, to.Lat},
			}},
			Props: map[string]any{
				"from":             from.ISO3,
				"to":               to.ISO3,
				"side_a":           strings.TrimPrefix(d.SideA, "Government of "),
				"side_b":           strings.TrimPrefix(d.SideB, "Government of "),
				"year":             d.Year,
				"intensity":        d.Intensity,
				"intensity_label":  conflictIntensityLabel(d.Intensity),
				"type_of_conflict": conflictTypeLabel(d.TypeOfConflict),
				"active":           active,
				"start_date":       d.StartDate,
				"source":           conflictDyadsProvenance,
			},
		})

		touch(from, active, isWar)
		touch(to, active, isWar)
	}
	for name := range unresolved {
		slog.Warn("conflict_dyads: unresolved side name", "name", name)
	}

	iso3s := make([]string, 0, len(states))
	for iso3 := range states {
		iso3s = append(iso3s, iso3)
	}
	sort.Strings(iso3s)

	// conflict_band ranks a state by the worst thing true of it: ever having
	// been in a war-intensity dyad outranks merely having an active one
	// today, which outranks having none — see the package comment for why a
	// state can be "war" while its own war-dyad is not this year's active().
	points := make([]Point, 0, len(iso3s))
	for _, iso3 := range iso3s {
		s := states[iso3]
		band := "historical"
		switch {
		case s.hasWar:
			band = "war"
		case s.hasActive:
			band = "active"
		}
		points = append(points, Point{
			ID:    "conflict-state-" + iso3,
			Lat:   s.c.Lat,
			Lon:   s.c.Lon,
			Label: s.c.Name,
			Time:  now,
			Props: map[string]any{
				"iso3":             iso3,
				"state":            s.c.Name,
				"active_conflicts": s.activeCount,
				"conflict_band":    band,
				"source":           conflictDyadsProvenance,
			},
		})
	}

	c.mu.Lock()
	c.routes = routes
	c.mu.Unlock()

	warCount, activeCount := 0, 0
	for _, r := range routes {
		if iv, _ := r.Props["intensity"].(int); iv == 2 {
			warCount++
		}
		if active, _ := r.Props["active"].(bool); active {
			activeCount++
		}
	}
	slog.Info("conflict_dyads: built", "states", len(points), "dyads", len(routes),
		"war", warCount, "active", activeCount, "unresolved", len(unresolved))
	return points, nil
}

// FetchRoutes hands back the arcs built by the most recent Fetch.
func (c *ConflictDyads) FetchRoutes(ctx context.Context) ([]Route, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.routes, nil
}

// download fetches the release zip and reduces it to the filtered,
// latest-per-dyad row set — the bytes cachedJSON writes to disk. No country
// resolution happens here; see the package comment for why.
func (c *ConflictDyads) download(ctx context.Context) ([]byte, error) {
	zipBytes, err := getBody(ctx, c.client, conflictDyadsZipURL, nil)
	if err != nil {
		return nil, fmt.Errorf("zip: %w", err)
	}
	rows, maxYear, err := parseDyadicZip(zipBytes)
	if err != nil {
		return nil, fmt.Errorf("csv: %w", err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("no state-vs-state dyads in %d bytes", len(zipBytes))
	}
	slog.Info("conflict_dyads: downloaded", "dyads", len(rows), "max_year", maxYear)
	return json.Marshal(dyadCache{Dyads: rows})
}

// parseDyadicZip opens the one CSV entry in the release zip — found by
// extension, not by a hardcoded name, since the name carries the version
// (see the package TRAP) — and hands its bytes to parseDyadicCSVBytes.
func parseDyadicZip(zipBytes []byte) ([]dyadRow, int, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return nil, 0, fmt.Errorf("open zip: %w", err)
	}
	var f *zip.File
	for _, zf := range zr.File {
		if strings.HasSuffix(strings.ToLower(zf.Name), ".csv") {
			f = zf
			break
		}
	}
	if f == nil {
		return nil, 0, fmt.Errorf("no .csv entry among %d files in zip", len(zr.File))
	}
	rc, err := f.Open()
	if err != nil {
		return nil, 0, fmt.Errorf("open %s: %w", f.Name, err)
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		return nil, 0, fmt.Errorf("read %s: %w", f.Name, err)
	}
	return parseDyadicCSVBytes(raw)
}

// parseDyadicCSVBytes decodes the Dyadic CSV and reduces it to one row per
// state-vs-state dyad_id: the row from its latest recorded year. Split out
// from parseDyadicZip so it can be tested directly against an in-memory CSV,
// no zip required.
func parseDyadicCSVBytes(raw []byte) ([]dyadRow, int, error) {
	records, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		return nil, 0, fmt.Errorf("decode csv: %w", err)
	}
	if len(records) < 2 {
		return nil, 0, fmt.Errorf("%d rows", len(records))
	}
	col := map[string]int{}
	for i, h := range records[0] {
		col[strings.TrimSpace(strings.ToLower(h))] = i
	}
	need := []string{"dyad_id", "side_a", "side_b", "year", "intensity_level", "type_of_conflict", "gwno_a", "gwno_b", "start_date"}
	for _, n := range need {
		if _, ok := col[n]; !ok {
			return nil, 0, fmt.Errorf("missing column %q in header %q", n, records[0])
		}
	}

	// Keep only state-vs-state rows (gwno set on both sides — see the
	// package TRAP on why this and not type_of_conflict), then the single
	// latest-year row per dyad_id.
	latest := map[string]dyadRow{}
	maxYear := 0
	for _, rec := range records[1:] {
		if csvField(rec, col["gwno_a"]) == "" || csvField(rec, col["gwno_b"]) == "" {
			continue // non-state or one-sided: no Gleditsch-Ward code on one side
		}
		year, err := strconv.Atoi(csvField(rec, col["year"]))
		if err != nil {
			continue
		}
		if year > maxYear {
			maxYear = year
		}
		dyadID := csvField(rec, col["dyad_id"])
		if dyadID == "" {
			continue
		}
		intensity, _ := strconv.Atoi(csvField(rec, col["intensity_level"]))
		row := dyadRow{
			DyadID:         dyadID,
			SideA:          csvField(rec, col["side_a"]),
			SideB:          csvField(rec, col["side_b"]),
			Year:           year,
			Intensity:      intensity,
			TypeOfConflict: csvField(rec, col["type_of_conflict"]),
			StartDate:      csvField(rec, col["start_date"]),
		}
		if cur, ok := latest[dyadID]; !ok || row.Year > cur.Year {
			latest[dyadID] = row
		}
	}

	out := make([]dyadRow, 0, len(latest))
	for _, row := range latest {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DyadID < out[j].DyadID })
	return out, maxYear, nil
}

// conflictIntensityLabel names UCDP's own two-point scale: below 1,000
// battle-related deaths in that dyad-year is "minor", at or above is "war".
func conflictIntensityLabel(level int) string {
	if level == 2 {
		return "War"
	}
	return "Minor"
}

// conflictTypeLabel names the type_of_conflict codes from the UCDP codebook.
// The state-vs-state filter above means every row published here carries
// code 2 today (verified against v26.1), but the mapping is complete rather
// than assuming that invariant holds on a future release.
func conflictTypeLabel(code string) string {
	switch code {
	case "1":
		return "Extrasystemic"
	case "2":
		return "Interstate"
	case "3":
		return "Internal"
	case "4":
		return "Internationalized internal"
	}
	return code
}
