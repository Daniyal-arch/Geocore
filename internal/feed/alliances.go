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

// Military alliances — who has promised to fight for whom, in the year ATOP
// last carries.
//
// THE SOURCE. Alliance Treaty Obligations and Provisions (ATOP) 5.1 —
// Leeds, Ritter, Mitchell & Long, http://www.atopdata.org — is the standard
// academic record of formal alliance commitments, coded from the actual
// treaty text rather than from membership lists. Correlates of War's own
// Formal Alliances v4.1 was the documented fallback (its dyad-yearly file
// ends in 2012), but ATOP answered on the first probe and is the more
// current of the two, so it is the only source this file downloads.
//
// THE ZIP HOLDS TWELVE FILES: two file formats (Stata, CSV) were never in
// play — CSV was requested directly — but within the CSV zip there are SIX
// units of analysis, each also split into "all obligations" and an
// "NNA" (no-nonaggression) cut:
//
//	atop5_1a*     alliance-phase   (one row per phase of a treaty, no year)
//	atop5_1m*     member           (one row per member of a treaty)
//	atop5_1sy*    state-year       (one row per state per year)
//	atop5_1dy*    dyad-year        (one row per DYAD per year)      <- this one
//	atop5_1ddyr*  directed dyad-year (A-B AND B-A, doubles every count)
//
// atop5_1dy.csv is the only file that is both undirected AND has a year
// dimension. Picking atop5_1ddyr.csv instead is a silent bug: it has the same
// columns, twice the rows, and every alliance gets drawn as two routes lying
// on top of each other. A 2018 pull confirms atop5_1dy.csv is already
// deduplicated on its own terms — mem1 < mem2 on every single row, one row
// per dyad per year — so no directed-to-undirected collapsing is needed here,
// only the defensive merge below for the case a future release breaks that.
//
// THE COLUMNS ARE NAMED mem1/mem2, NOT ccode1/ccode2. They hold exactly what
// a COW ccode holds (mem1=2, mem2=20, dyad=2020 is USA-Canada, ccode 2 and
// 20), but grepping the file for "ccode" finds nothing. Renamed on the way
// in, below.
//
// LATEST YEAR IS DATA-DEFINED, NOT WALL-CLOCK. ATOP 5.1 ends in 2018; there
// is no 2024 row to ask for. "Latest year" means the highest year value
// actually present in the file, whatever that turns out to be on a future
// release.
//
// COUNTRY NAMES. ATOP identifies states by COW numeric code, and the ccode
// -> name table this project was told to use — states2016.csv — no longer
// exists at that name: Correlates of War's current release is States2024.zip
// / statelist2024.csv. It is a SPELL list, not a lookup table: a ccode that
// changed name or was reconstituted carries one row per interval (Yugoslavia
// / Serbia, ccode 345, is three rows). Taking the row with the latest start
// year per ccode is what turns that into "Serbia" — a name the shared
// country table resolves directly — rather than "Yugoslavia", which would
// depend on the successor alias in countries.go instead. Those aliases
// (Yugoslavia, USSR, Czechoslovakia -> their successors) exist for exactly
// this family of source and are not needed for the 2018 cut, since every
// polity that renamed itself before 2018 already carries its current name
// in the spell list's last row — but they are what saves an EARLIER ATOP
// year, if this code is ever pointed at one.
//
// RESOLUTION HAPPENS ON EVERY Fetch, NOT INSIDE download(). The shared
// country table loads in the background (feed.SharedCountries) and can still
// be empty the first time this source polls. Baking resolved ISO3s into the
// 30-day disk cache would freeze "most states unresolved" for a month if the
// table simply had not finished loading yet. download() caches the raw
// ccode-keyed rows and the ccode -> name table; both come from the network
// and both change on a scale of years. Turning ccodes into ISO3 and capitals
// is a handful of map lookups, cheap enough to redo on every poll and too
// important to get wrong once and cache.
//
// THE ROUTE BUDGET. 2018 carries 4,228 distinct allied dyads across all five
// obligation types — over the ~2,500 route budget — so routes are trimmed to
// defense pacts only (1,707 dyads, comfortably under budget) when the full
// set is too large. Point-level summaries (alliance_count, allies) are built
// from the FULL dyad set regardless: the budget limits how many lines get
// drawn on the globe, not how much a state's own profile is allowed to know.
const (
	alliancesZipURL   = "http://www.atopdata.org/uploads/6/9/1/3/69134503/atop_5.1__.csv_.zip"
	alliancesCSVEntry = "ATOP 5.1 (.csv)/atop5_1dy.csv"

	alliancesStatesZipURL = "https://correlatesofwar.org/wp-content/uploads/States2024.zip"
	alliancesStatesEntry  = "States2024/statelist2024.csv"

	// Both files are static academic releases, updated at most once a year.
	// A 30-day poll is only so the disk cache is re-read at all.
	alliancesCacheTTL  = 30 * 24 * time.Hour
	alliancesCacheFile = "military_alliances_v1.json"

	alliancesRouteBudget = 2500

	alliancesMaxAllies = 15

	alliancesProvenance = "Alliance Treaty Obligations and Provisions (ATOP) 5.1, dyad-year format — " +
		"Leeds, Ritter, Mitchell & Long, http://www.atopdata.org; state names via Correlates of War " +
		"State System Membership 2024 — https://correlatesofwar.org"
)

// Alliances publishes one line per allied dyad in the latest year ATOP
// carries, and one point per state summarising its alliance network.
type Alliances struct {
	client *http.Client

	// routes is built during Fetch and handed to FetchRoutes straight after —
	// same one-poll-one-download shape as basins.go and EEZ.
	mu     sync.RWMutex
	routes []Route
}

func NewAlliances() *Alliances {
	// ATOP's zip is 2.5 MB and the COW states zip is 10 KB; both answer in
	// seconds normally. Three minutes covers a slow academic web host on a
	// bad day, and leaves room for a country-table Refresh if the shared
	// table has not loaded yet.
	return &Alliances{client: NewClient(3 * time.Minute)}
}

func (a *Alliances) Name() string { return "alliances" }

// Interval matches the cache TTL: the disk copy is what makes a monthly poll
// survive restarts without re-downloading two static files.
func (a *Alliances) Interval() time.Duration { return alliancesCacheTTL }

func (a *Alliances) Timeout() time.Duration { return 5 * time.Minute }

// allianceDyad is one row of the cached, ccode-keyed data: two Correlates of
// War country codes and which obligation types their alliance carries in the
// cached year.
type allianceDyad struct {
	Ccode1  int  `json:"ccode1"`
	Ccode2  int  `json:"ccode2"`
	Defense bool `json:"defense"`
	Offense bool `json:"offense"`
	Neutral bool `json:"neutral"`
	Nonagg  bool `json:"nonagg"`
	Consul  bool `json:"consul"`
}

// allianceCache is what military_alliances_v1.json holds: the raw dyad rows
// for the latest year, and the ccode -> name table needed to resolve them.
// Neither field is the FINAL answer — see the comment above Fetch for why
// resolution is not done before this is written.
type allianceCache struct {
	Year   int               `json:"year"`
	Dyads  []allianceDyad    `json:"dyads"`
	States map[string]string `json:"states"` // ccode (decimal string) -> COW state name
}

// resolvedDyad is one allied pair after both ccodes have become countries,
// keyed the way every route and point below is keyed: from.ISO3 < to.ISO3.
type resolvedDyad struct {
	from, to Country
	d        allianceDyad
}

func (a *Alliances) Fetch(ctx context.Context) ([]Point, error) {
	var cache allianceCache
	if err := cachedJSON("alliances", alliancesCacheFile, alliancesCacheTTL, func() ([]byte, error) {
		return a.download(ctx)
	}, &cache); err != nil {
		return nil, fmt.Errorf("alliances: %w", err)
	}

	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			slog.Warn("alliances: country table unavailable, dyads will not resolve this poll", "err", err)
		}
	}

	dyads, unresolved := resolveDyads(cache, countries)
	for name := range unresolved {
		slog.Warn("alliances: unresolved COW state", "ccode_and_name", name)
	}

	states := aggregateStates(dyads)

	routeDyads := dyads
	trimmedToDefense := false
	if len(dyads) > alliancesRouteBudget {
		trimmedToDefense = true
		var defenseOnly []resolvedDyad
		for _, d := range dyads {
			if d.d.Defense {
				defenseOnly = append(defenseOnly, d)
			}
		}
		routeDyads = defenseOnly
		slog.Warn("alliances: dyad count over route budget, publishing defense pacts only",
			"dyads", len(dyads), "budget", alliancesRouteBudget, "defense_pacts", len(defenseOnly))
	}

	now := time.Now().UTC()
	points := buildAlliancePoints(states, cache.Year, now)
	routes := buildAllianceRoutes(routeDyads, cache.Year)

	a.mu.Lock()
	a.routes = routes
	a.mu.Unlock()

	slog.Info("alliances: built", "year", cache.Year, "states", len(points),
		"dyads", len(dyads), "routes", len(routes), "route_budget_trimmed", trimmedToDefense)
	return points, nil
}

// FetchRoutes hands back the lines built by the most recent Fetch.
func (a *Alliances) FetchRoutes(ctx context.Context) ([]Route, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.routes, nil
}

// resolveDyads turns ccode-keyed rows into ISO3-keyed ones, and merges any
// pair of rows that land on the same ISO3 pair.
//
// A MERGE, NOT AN OVERWRITE, IS THE ONLY SAFE CHOICE HERE. Two different COW
// codes resolving to the same ISO3 in the same year would mean a renamed or
// reunified state carrying two dyad rows against the same partner — OR-ing
// the five obligation flags together is the only reading that does not
// silently drop a real commitment one of the two rows recorded.
func resolveDyads(cache allianceCache, countries *CountryTable) ([]resolvedDyad, map[string]bool) {
	unresolved := map[string]bool{}
	byKey := map[string]*resolvedDyad{}
	var order []string

	resolve := func(ccode int) (Country, bool) {
		name := cache.States[strconv.Itoa(ccode)]
		if name == "" {
			unresolved[fmt.Sprintf("ccode %d (no name in states table)", ccode)] = true
			return Country{}, false
		}
		c, ok := countries.Resolve(name)
		if !ok {
			unresolved[fmt.Sprintf("ccode %d %q", ccode, name)] = true
		}
		return c, ok
	}

	for _, d := range cache.Dyads {
		c1, ok1 := resolve(d.Ccode1)
		c2, ok2 := resolve(d.Ccode2)
		if !ok1 || !ok2 || c1.ISO3 == "" || c2.ISO3 == "" || c1.ISO3 == c2.ISO3 {
			continue
		}
		from, to := c1, c2
		if to.ISO3 < from.ISO3 {
			from, to = to, from
		}
		key := from.ISO3 + "-" + to.ISO3
		if existing, ok := byKey[key]; ok {
			existing.d.Defense = existing.d.Defense || d.Defense
			existing.d.Offense = existing.d.Offense || d.Offense
			existing.d.Neutral = existing.d.Neutral || d.Neutral
			existing.d.Nonagg = existing.d.Nonagg || d.Nonagg
			existing.d.Consul = existing.d.Consul || d.Consul
			continue
		}
		byKey[key] = &resolvedDyad{from: from, to: to, d: d}
		order = append(order, key)
	}

	sort.Strings(order)
	out := make([]resolvedDyad, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out, unresolved
}

// stateAgg is one state's alliance-network summary, built from every dyad it
// appears in — the full set, never the budget-trimmed one.
type stateAgg struct {
	c             Country
	allianceCount int
	defenseCount  int
	allies        []string
}

func aggregateStates(dyads []resolvedDyad) map[string]*stateAgg {
	states := map[string]*stateAgg{}
	touch := func(c, other Country, defense bool) {
		s, ok := states[c.ISO3]
		if !ok {
			s = &stateAgg{c: c}
			states[c.ISO3] = s
		}
		s.allianceCount++
		s.allies = append(s.allies, other.Name)
		if defense {
			s.defenseCount++
		}
	}
	for _, d := range dyads {
		touch(d.from, d.to, d.d.Defense)
		touch(d.to, d.from, d.d.Defense)
	}
	return states
}

// allianceBand classifies a state by its defense-pact count, not its total
// alliance count: a nonaggression pact and a mutual-defense treaty are not
// the same promise, and the band is meant to answer "who has actually agreed
// to fight for this state", not "how many treaties has it signed".
func allianceBand(defensePacts int) string {
	switch {
	case defensePacts >= 4:
		return "networked"
	case defensePacts >= 1:
		return "few"
	default:
		return "isolated"
	}
}

func buildAlliancePoints(states map[string]*stateAgg, year int, now time.Time) []Point {
	iso3s := make([]string, 0, len(states))
	for iso3 := range states {
		iso3s = append(iso3s, iso3)
	}
	sort.Strings(iso3s)

	points := make([]Point, 0, len(iso3s))
	for _, iso3 := range iso3s {
		s := states[iso3]
		sort.Strings(s.allies)
		allies := s.allies
		if len(allies) > alliancesMaxAllies {
			allies = allies[:alliancesMaxAllies]
		}
		points = append(points, Point{
			ID:    "alliance-" + iso3,
			Lat:   s.c.Lat,
			Lon:   s.c.Lon,
			Label: s.c.Name,
			Time:  now,
			Props: map[string]any{
				"iso3":               iso3,
				"state":              s.c.Name,
				"year":               year,
				"alliance_count":     s.allianceCount,
				"defense_pact_count": s.defenseCount,
				"allies":             strings.Join(allies, ", "),
				"alliance_band":      allianceBand(s.defenseCount),
				"source":             alliancesProvenance,
			},
		})
	}
	return points
}

// allianceType names the strongest obligation a dyad carries. Ranked by how
// much the state has actually promised: fighting alongside a partner
// (defense, offense) is a stronger commitment than merely staying out of a
// partner's wars (neutrality, nonaggression), and consultation — a promise
// only to talk — sits between the two: weaker than a fighting pledge, but
// more than a promise of mere restraint.
func allianceType(d allianceDyad) string {
	switch {
	case d.Defense:
		return "defense"
	case d.Offense:
		return "offense"
	case d.Consul:
		return "consultation"
	case d.Neutral:
		return "neutrality"
	case d.Nonagg:
		return "nonaggression"
	default:
		// Not observed in the 2018 cut — every atopally=1 row there carries
		// at least one flag — but a future release is not guaranteed to keep
		// that property, and dropping the dyad silently would be worse than
		// labelling it honestly.
		return "unspecified"
	}
}

func buildAllianceRoutes(dyads []resolvedDyad, year int) []Route {
	routes := make([]Route, 0, len(dyads))
	for _, d := range dyads {
		routes = append(routes, Route{
			ID:    "ally-" + d.from.ISO3 + "-" + d.to.ISO3,
			Label: d.from.Name + " – " + d.to.Name,
			Segments: []Segment{{
				{d.from.Lon, d.from.Lat},
				{d.to.Lon, d.to.Lat},
			}},
			Props: map[string]any{
				"from":          d.from.ISO3,
				"to":            d.to.ISO3,
				"state_a":       d.from.Name,
				"state_b":       d.to.Name,
				"year":          year,
				"defense":       d.d.Defense,
				"offense":       d.d.Offense,
				"neutrality":    d.d.Neutral,
				"nonaggression": d.d.Nonagg,
				"consultation":  d.d.Consul,
				"alliance_type": allianceType(d.d),
				"source":        alliancesProvenance,
			},
		})
	}
	return routes
}

// download fetches the ATOP dyad-year CSV and the COW state list, and
// returns them as the raw, unresolved cache payload — see the Fetch comment
// for why resolution is not done here.
func (a *Alliances) download(ctx context.Context) ([]byte, error) {
	zipBytes, err := getBody(ctx, a.client, alliancesZipURL, nil)
	if err != nil {
		return nil, fmt.Errorf("atop zip: %w", err)
	}
	dyads, year, err := parseATOPDyadYear(zipBytes)
	if err != nil {
		return nil, fmt.Errorf("atop csv: %w", err)
	}
	if len(dyads) == 0 {
		return nil, fmt.Errorf("atop: no dyad-year rows for the latest year")
	}

	statesZip, err := getBody(ctx, a.client, alliancesStatesZipURL, nil)
	if err != nil {
		return nil, fmt.Errorf("cow states: %w", err)
	}
	states, err := parseCOWStates(statesZip)
	if err != nil {
		return nil, fmt.Errorf("cow states csv: %w", err)
	}
	if len(states) < 100 {
		return nil, fmt.Errorf("cow states: only %d entries, want at least 100", len(states))
	}

	slog.Info("alliances: downloaded", "year", year, "dyads", len(dyads), "states", len(states))
	return json.Marshal(allianceCache{Year: year, Dyads: dyads, States: states})
}

// csvField reads column i of rec, or "" if the row is short a field — a
// ragged row must not panic a whole poll over one bad record.
func csvField(rec []string, i int) string {
	if i < 0 || i >= len(rec) {
		return ""
	}
	return strings.TrimSpace(rec[i])
}

// parseATOPDyadYear reads atop5_1dy.csv out of the ATOP 5.1 release zip and
// returns every row for the MOST RECENT year the file carries — see the
// package-level comment for why this is the one file, of twelve, that is
// both undirected and dated.
func parseATOPDyadYear(zipBytes []byte) ([]allianceDyad, int, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return nil, 0, fmt.Errorf("open zip: %w", err)
	}
	f, err := zr.Open(alliancesCSVEntry)
	if err != nil {
		return nil, 0, fmt.Errorf("open %s: %w", alliancesCSVEntry, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, 0, fmt.Errorf("read %s: %w", alliancesCSVEntry, err)
	}

	rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		return nil, 0, fmt.Errorf("decode csv: %w", err)
	}
	if len(rows) < 2 {
		return nil, 0, fmt.Errorf("%d rows", len(rows))
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[strings.TrimSpace(h)] = i
	}
	// mem1/mem2 ARE the ccode1/ccode2 this project's other documentation
	// names — see the package comment. Everything else is exactly what it
	// says.
	need := []string{"year", "mem1", "mem2", "defense", "offense", "neutral", "nonagg", "consul"}
	for _, c := range need {
		if _, ok := col[c]; !ok {
			return nil, 0, fmt.Errorf("missing column %q in header %q", c, rows[0])
		}
	}

	type row struct {
		year int
		d    allianceDyad
	}
	var all []row
	maxYear := 0
	for _, rec := range rows[1:] {
		y, err := strconv.Atoi(csvField(rec, col["year"]))
		if err != nil {
			continue
		}
		c1, err1 := strconv.Atoi(csvField(rec, col["mem1"]))
		c2, err2 := strconv.Atoi(csvField(rec, col["mem2"]))
		if err1 != nil || err2 != nil {
			continue
		}
		all = append(all, row{
			year: y,
			d: allianceDyad{
				Ccode1:  c1,
				Ccode2:  c2,
				Defense: csvField(rec, col["defense"]) == "1",
				Offense: csvField(rec, col["offense"]) == "1",
				Neutral: csvField(rec, col["neutral"]) == "1",
				Nonagg:  csvField(rec, col["nonagg"]) == "1",
				Consul:  csvField(rec, col["consul"]) == "1",
			},
		})
		if y > maxYear {
			maxYear = y
		}
	}
	if maxYear == 0 {
		return nil, 0, fmt.Errorf("no parseable year column in %d rows", len(rows)-1)
	}

	out := make([]allianceDyad, 0, len(all))
	for _, r := range all {
		if r.year == maxYear {
			out = append(out, r.d)
		}
	}
	return out, maxYear, nil
}

// parseCOWStates reads ccode -> current state name out of the Correlates of
// War State System Membership release — see the package comment for why the
// file is States2024.zip / statelist2024.csv rather than states2016.csv, and
// why the LATEST spell per ccode is the row kept.
func parseCOWStates(zipBytes []byte) (map[string]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	f, err := zr.Open(alliancesStatesEntry)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", alliancesStatesEntry, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", alliancesStatesEntry, err)
	}

	rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("decode csv: %w", err)
	}
	if len(rows) < 2 {
		return nil, fmt.Errorf("%d rows", len(rows))
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[strings.TrimSpace(h)] = i
	}
	for _, c := range []string{"ccode", "statenme", "styear"} {
		if _, ok := col[c]; !ok {
			return nil, fmt.Errorf("missing column %q in header %q", c, rows[0])
		}
	}

	type entry struct {
		styear int
		name   string
	}
	best := map[string]entry{}
	for _, rec := range rows[1:] {
		cc := csvField(rec, col["ccode"])
		name := csvField(rec, col["statenme"])
		if cc == "" || name == "" {
			continue
		}
		sy, _ := strconv.Atoi(csvField(rec, col["styear"]))
		if cur, ok := best[cc]; !ok || sy > cur.styear {
			best[cc] = entry{styear: sy, name: name}
		}
	}
	out := make(map[string]string, len(best))
	for cc, e := range best {
		out[cc] = e.name
	}
	return out, nil
}
