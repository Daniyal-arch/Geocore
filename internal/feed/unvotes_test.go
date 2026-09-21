package feed

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestLiveUNVotes probes the real Harvard Dataverse download: the dataset
// listing call, the ~145 MB agreement-scores CSV, and the COW states zip
// alliances.go already fetches.
//
// COLD START IS DOMINATED BY THE CSV, NOT THE PARSE. The file itself is the
// slow part — a slow academic host on a bad day is the reason NewUNVotes
// gives its client 8 minutes and this test gives itself 10, the same
// generous-timeout shape TestLiveAlliances and TestLiveTradePartners use
// for their own slow cold starts.
func TestLiveUNVotes(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			t.Logf("country table refresh: %v (Fetch will retry)", err)
		}
	}

	u := NewUNVotes()
	start := time.Now()
	pts, err := u.Fetch(ctx)
	report(t, "un_votes", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("un_votes: %v", err)
	}
	if len(pts) == 0 {
		t.Fatalf("no states at all — the dataset listing, the CSV parse, or the country table is broken")
	}

	routes, err := u.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatalf("no alignment routes at all")
	}

	year, _ := pts[0].Props["year"].(int)
	session, _ := pts[0].Props["session"].(int)
	t.Logf("year=%d session=%d states=%d routes=%d", year, session, len(pts), len(routes))
	if year < 2015 || year > time.Now().Year() {
		t.Errorf("year %d looks wrong for a dataset covering 1946 onward", year)
	}

	// Every route must carry both ends, one two-point segment, and an
	// agreement_pct that is actually a percentage — the properties the
	// whole layer exists to guarantee.
	for _, r := range routes[:min(20, len(routes))] {
		from, _ := r.Props["from"].(string)
		to, _ := r.Props["to"].(string)
		if from == "" || to == "" {
			t.Errorf("route %s: missing from/to (from=%q to=%q)", r.ID, from, to)
		}
		if len(r.Segments) != 1 || len(r.Segments[0]) != 2 {
			t.Errorf("route %s: want one two-point segment, got %v", r.ID, r.Segments)
		}
		pct, _ := r.Props["agreement_pct"].(float64)
		if pct < 0 || pct > 100 {
			t.Errorf("route %s: agreement_pct %v out of range", r.ID, pct)
		}
		shared, _ := r.Props["shared_votes"].(int)
		if shared < unvotesMinSharedVotes {
			t.Errorf("route %s: shared_votes %d below the floor of %d", r.ID, shared, unvotesMinSharedVotes)
		}
	}

	type ranked struct {
		iso3, state, ally string
		pct               float64
	}
	var aligned []ranked
	for _, p := range pts {
		iso3, _ := p.Props["iso3"].(string)
		state, _ := p.Props["state"].(string)
		ally, _ := p.Props["closest_ally"].(string)
		pct, _ := p.Props["closest_ally_pct"].(float64)
		band, _ := p.Props["bloc_alignment"].(string)
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: capital at 0,0", p.ID)
		}
		switch band {
		case "aligned", "independent":
		default:
			t.Errorf("%s: bloc_alignment %q", p.ID, band)
		}
		if (band == "aligned") != (pct >= unvotesAlignedThreshold) {
			t.Errorf("%s: bloc_alignment %q inconsistent with closest_ally_pct %.1f", p.ID, band, pct)
		}
		aligned = append(aligned, ranked{iso3, state, ally, pct})
	}
	sort.Slice(aligned, func(i, j int) bool { return aligned[i].pct > aligned[j].pct })
	t.Logf("top 10 closest pairs:")
	for _, r := range aligned[:min(10, len(aligned))] {
		t.Logf("  %-4s %-30s <-> %-25s %.1f%%", r.iso3, r.state, r.ally, r.pct)
	}
}

func TestUnvoteBlocAlignment(t *testing.T) {
	for pct, want := range map[float64]string{
		100:   "aligned",
		90:    "aligned",
		89.99: "independent",
		50:    "independent",
		0:     "independent",
	} {
		if got := unvoteBlocAlignment(pct); got != want {
			t.Errorf("unvoteBlocAlignment(%v) = %q, want %q", pct, got, want)
		}
	}
}

// fixtureCountries is a small, self-contained country table so
// buildUNVoteLayer can be exercised with no network and no disk cache — the
// same NewCountryTableFrom shape alliances_test.go's merge test uses.
func fixtureCountries() *CountryTable {
	return NewCountryTableFrom([]Country{
		{ISO3: "USA", Name: "United States", Lat: 38.9, Lon: -77.0},
		{ISO3: "CAN", Name: "Canada", Lat: 45.4, Lon: -75.7},
		{ISO3: "GBR", Name: "United Kingdom", Lat: 51.5, Lon: -0.1},
		{ISO3: "FRA", Name: "France", Lat: 48.85, Lon: 2.35},
		{ISO3: "DEU", Name: "Germany", Lat: 52.5, Lon: 13.4},
		{ISO3: "RUS", Name: "Russia", Lat: 55.75, Lon: 37.6},
		{ISO3: "CHN", Name: "China", Lat: 39.9, Lon: 116.4},
	})
}

// TestBuildUNVoteLayerRanksAndCaps covers the shape of the whole
// aggregation: grouping directed rows by reporter, the >=20-shared-vote
// floor, the top-5/bottom-5 cap, the aligned/independent threshold, and the
// three ways a row can legitimately drop out (unknown ccode, a name the
// country table does not know, and a ccode pair that resolves to the same
// ISO3 as the reporter itself).
func TestBuildUNVoteLayerRanksAndCaps(t *testing.T) {
	states := map[string]string{
		"2":   "United States",
		"20":  "Canada",
		"200": "United Kingdom",
		"220": "France",
		"255": "Germany",
		"365": "Russia",
		"710": "China",
		"999": "Fictional Country", // present in the states table, absent from the country table
		"888": "United States",     // a second ccode landing on the reporter's own ISO3
	}
	cache := unvotesCache{
		Year:    2024,
		Session: 79,
		States:  states,
		Rows: []unvoteRow{
			// USA's six candidate partners, deliberately out of rank order.
			{Ccode1: 2, Ccode2: 220, Agree: 0.70, NVotes1: 90, NVotes2: 88}, // France
			{Ccode1: 2, Ccode2: 20, Agree: 0.95, NVotes1: 90, NVotes2: 85},  // Canada — closest
			{Ccode1: 2, Ccode2: 710, Agree: 0.25, NVotes1: 90, NVotes2: 91}, // China — most opposed, pushed out of top5
			{Ccode1: 2, Ccode2: 200, Agree: 0.93, NVotes1: 90, NVotes2: 89}, // UK
			{Ccode1: 2, Ccode2: 365, Agree: 0.30, NVotes1: 90, NVotes2: 87}, // Russia
			{Ccode1: 2, Ccode2: 255, Agree: 0.65, NVotes1: 90, NVotes2: 86}, // Germany

			// The mirrored direction real data carries for the USA-Canada
			// pair (see the header note on the doubled-dyad shape) — this
			// must populate ONLY Canada's own neighbour list, never add a
			// second Canada entry to USA's.
			{Ccode1: 20, Ccode2: 2, Agree: 0.95, NVotes1: 85, NVotes2: 90},

			// Below the shared-vote floor: min(12,15)=12 < 20. Must be
			// dropped before name resolution is even attempted, and must
			// not appear anywhere in the output.
			{Ccode1: 2, Ccode2: 20, Agree: 0.10, NVotes1: 12, NVotes2: 15},

			// ccode2 has no entry in the states table at all.
			{Ccode1: 2, Ccode2: 777, Agree: 0.50, NVotes1: 50, NVotes2: 50},

			// ccode2 has a name in the states table, but that name is not
			// in the country table.
			{Ccode1: 2, Ccode2: 999, Agree: 0.50, NVotes1: 50, NVotes2: 50},

			// ccode2 resolves to the SAME ISO3 as the reporter (a renamed
			// or reunified state carrying a second code) — must not appear
			// as USA's own closest ally.
			{Ccode1: 2, Ccode2: 888, Agree: 0.99, NVotes1: 50, NVotes2: 50},
		},
	}

	points, routes, stats := buildUNVoteLayer(cache, fixtureCountries(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	if stats.droppedShared != 1 {
		t.Errorf("droppedShared = %d, want 1 (the min(12,15)=12 row)", stats.droppedShared)
	}
	if len(stats.unresolved) != 2 {
		t.Errorf("unresolved = %v, want exactly 2 entries (ccode 777, and Fictional Country)", stats.unresolved)
	}

	byISO3 := map[string]Point{}
	for _, p := range points {
		byISO3[p.Props["iso3"].(string)] = p
	}

	usa, ok := byISO3["USA"]
	if !ok {
		t.Fatal("USA not in the result")
	}
	if got := usa.Props["closest_ally"]; got != "Canada" {
		t.Errorf("USA closest_ally = %v, want Canada", got)
	}
	if got := usa.Props["closest_ally_pct"]; got != 95.0 {
		t.Errorf("USA closest_ally_pct = %v, want 95", got)
	}
	if got := usa.Props["most_opposed"]; got != "China" {
		t.Errorf("USA most_opposed = %v, want China (pushed out of the top 5, still the floor of the bottom 5)", got)
	}
	if got := usa.Props["most_opposed_pct"]; got != 25.0 {
		t.Errorf("USA most_opposed_pct = %v, want 25", got)
	}
	if got := usa.Props["bloc_alignment"]; got != "aligned" {
		t.Errorf("USA bloc_alignment = %v, want aligned (closest partner at 95%% >= 90%%)", got)
	}
	if got := usa.Props["session"]; got != 79 {
		t.Errorf("USA session = %v, want 79", got)
	}

	// Exactly 5 routes out of USA's 6 valid partners — the 6th (China, the
	// lowest) is surfaced only as most_opposed, never as a route.
	var usaRoutes []Route
	for _, r := range routes {
		if r.Props["from"] == "USA" {
			usaRoutes = append(usaRoutes, r)
		}
	}
	if len(usaRoutes) != 5 {
		t.Fatalf("USA has %d outgoing routes, want 5 (top-5, China excluded)", len(usaRoutes))
	}
	for _, r := range usaRoutes {
		if r.Props["to"] == "CHN" {
			t.Errorf("China (lowest agreement) must not have a route: %s", r.ID)
		}
		if r.Props["to"] == "USA" {
			t.Errorf("USA must never route to itself: %s", r.ID)
		}
		if r.ID != "unvote-USA-"+r.Props["to"].(string) {
			t.Errorf("route id %q does not match the unvote-<from>-<to> convention", r.ID)
		}
	}

	// Canada has exactly one valid neighbour (the mirrored row) — closest
	// and most_opposed collapse onto the same partner, the documented
	// thin-data edge case rather than a bug.
	can, ok := byISO3["CAN"]
	if !ok {
		t.Fatal("CAN not in the result")
	}
	if can.Props["closest_ally"] != "United States" || can.Props["most_opposed"] != "United States" {
		t.Errorf("CAN with a single neighbour should show that same partner on both ends, got closest=%v most_opposed=%v",
			can.Props["closest_ally"], can.Props["most_opposed"])
	}

	// Neither the unresolved partner, the fictional country, nor the
	// reporter's own second ccode may surface as a reporter or a route
	// endpoint anywhere in the output.
	for _, p := range points {
		if strings.Contains(p.Props["state"].(string), "Fictional") {
			t.Errorf("fictional country leaked into points: %s", p.ID)
		}
	}
	for _, r := range routes {
		if r.Props["to"] == "" || r.Props["from"] == "" {
			t.Errorf("route %s missing an endpoint", r.ID)
		}
	}
}

// TestParseAgreementScores covers the CSV shape itself: the unnamed
// row-index column R's write.csv leaves in place, more than one year mixed
// together in file order (never sorted by year), and a row too malformed
// to parse.
func TestParseAgreementScores(t *testing.T) {
	csvText := `"","session.x","ccode1","ccode2","agree","year","IdealPointFP.x","NVotesFP.x","IdealPointFP.y","NVotesFP.y","IdealPointDistance"
"1",78,2,20,0.9,2023,1.1,80,2.2,79,1.0
"2",79,2,20,0.95,2024,1.1,90,2.2,85,1.0
"3",79,20,2,0.95,2024,2.2,85,1.1,90,1.0
"4",79,2,200,0.93,2024,1.1,90,2.3,89,1.0
"5",79,2,NOTANUMBER,0.5,2024,1.1,90,2.3,89,1.0
`
	rows, year, session, err := parseAgreementScores([]byte(csvText))
	if err != nil {
		t.Fatalf("parseAgreementScores: %v", err)
	}
	if year != 2024 {
		t.Errorf("year = %d, want 2024 (the max year present, not file order)", year)
	}
	if session != 79 {
		t.Errorf("session = %d, want 79", session)
	}
	// Row 1 (year 2023) and row 5 (malformed ccode2) must both be dropped,
	// leaving rows 2, 3 and 4.
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3: %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r.Ccode1 == 2 && r.Ccode2 == 0 {
			t.Errorf("a malformed row survived parsing: %+v", r)
		}
	}

	t.Run("missing required column", func(t *testing.T) {
		bad := `"","ccode1","ccode2"
"1",2,20
`
		if _, _, _, err := parseAgreementScores([]byte(bad)); err == nil {
			t.Error("want an error when the agree/year/session columns are absent, got nil")
		}
	})
}
