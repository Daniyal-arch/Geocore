package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveAlliances probes the real ATOP and Correlates of War downloads.
//
// COLD START IS SLOWER THAN MOST: two zips, a CSV parse of 136k rows, and —
// if the shared country table has not finished its own background load yet
// — a World Bank country-table Refresh on top of that. liveOrSkip's 120 s
// context does not comfortably cover all three, so a longer one is built
// here, the same pattern EEZ and the basins test use.
func TestLiveAlliances(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// Give the shared country table a head start and let it finish loading
	// before the assertions below need it — Fetch will call Refresh itself
	// if this hasn't landed yet, but doing it up front keeps the log for
	// unresolved names limited to genuine misses rather than a cold table.
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			t.Logf("country table refresh: %v (Fetch will retry)", err)
		}
	}

	a := NewAlliances()
	start := time.Now()
	pts, err := a.Fetch(ctx)
	report(t, "alliances", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("alliances: %v", err)
	}
	if len(pts) == 0 {
		t.Fatalf("no states at all — the country table or the ATOP parse is broken")
	}

	routes, err := a.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatalf("no alliance routes at all")
	}

	year, _ := pts[0].Props["year"].(int)
	t.Logf("year=%d states=%d dyads(routes)=%d", year, len(pts), len(routes))

	// Every route must carry both ends — this is the one property the whole
	// layer exists to guarantee, since a route with a missing from/to is a
	// line the client cannot draw or attribute.
	byDyad := map[string]bool{}
	for _, r := range routes {
		from, _ := r.Props["from"].(string)
		to, _ := r.Props["to"].(string)
		if from == "" || to == "" {
			t.Errorf("route %s: missing from/to (from=%q to=%q)", r.ID, from, to)
			continue
		}
		if len(r.Segments) != 1 || len(r.Segments[0]) != 2 {
			t.Errorf("route %s: want one two-point segment, got %v", r.ID, r.Segments)
		}
		byDyad[from+"-"+to] = true
	}

	// USA-GBR (the Atlantic core of NATO) and RUS-BLR (the CSTO's tightest
	// pair) are both long-standing defense pacts that must survive even the
	// budget's defense-only trim. Keyed by from < to lexically: GBR < USA,
	// BLR < RUS.
	for _, want := range []string{"GBR-USA", "BLR-RUS"} {
		if !byDyad[want] {
			t.Errorf("expected dyad %s not found among %d routes", want, len(routes))
		}
	}

	// Top 10 most-allied states by defense pact count — the number this
	// layer's whole point is to surface. Logged, not asserted: which state
	// tops the list is data, not a fact this test should pin down.
	type ranked struct {
		iso3    string
		state   string
		defense int
		total   int
		band    string
	}
	var all []ranked
	for _, p := range pts {
		iso3, _ := p.Props["iso3"].(string)
		state, _ := p.Props["state"].(string)
		defense, _ := p.Props["defense_pact_count"].(int)
		total, _ := p.Props["alliance_count"].(int)
		band, _ := p.Props["alliance_band"].(string)
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: capital at 0,0", p.ID)
		}
		if band == "" {
			t.Errorf("%s: missing alliance_band", p.ID)
		}
		all = append(all, ranked{iso3, state, defense, total, band})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].defense > all[j].defense })
	t.Logf("top 10 by defense pact count:")
	for _, r := range all[:min(10, len(all))] {
		t.Logf("  %-4s %-30s defense=%-4d total=%-4d band=%s", r.iso3, r.state, r.defense, r.total, r.band)
	}
}

func TestAllianceType(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    allianceDyad
		want string
	}{
		{"defense wins over everything", allianceDyad{Defense: true, Offense: true, Consul: true, Neutral: true, Nonagg: true}, "defense"},
		{"offense beats consultation", allianceDyad{Offense: true, Consul: true}, "offense"},
		{"consultation beats neutrality", allianceDyad{Consul: true, Neutral: true}, "consultation"},
		{"neutrality beats nonaggression", allianceDyad{Neutral: true, Nonagg: true}, "neutrality"},
		{"nonaggression alone", allianceDyad{Nonagg: true}, "nonaggression"},
		{"nothing set", allianceDyad{}, "unspecified"},
	} {
		if got := allianceType(tc.d); got != tc.want {
			t.Errorf("%s: allianceType(%+v) = %q, want %q", tc.name, tc.d, got, tc.want)
		}
	}
}

func TestAllianceBand(t *testing.T) {
	for defense, want := range map[int]string{
		0: "isolated",
		1: "few",
		3: "few",
		4: "networked",
		9: "networked",
	} {
		if got := allianceBand(defense); got != want {
			t.Errorf("allianceBand(%d) = %q, want %q", defense, got, want)
		}
	}
}

// TestResolveDyadsMergesSameISO3Pair covers the defensive merge: two
// different COW ccodes that resolve to the SAME ISO3 pair (a renamed or
// reunified state carrying two rows) must OR their flags together rather
// than one row silently overwriting the other.
func TestResolveDyadsMergesSameISO3Pair(t *testing.T) {
	countries := NewCountryTableFrom([]Country{
		{ISO3: "USA", Name: "United States", Lat: 38.9, Lon: -77.0},
		{ISO3: "GBR", Name: "United Kingdom", Lat: 51.5, Lon: -0.1},
	})
	cache := allianceCache{
		Year: 2000,
		States: map[string]string{
			"2":   "United States",
			"200": "United Kingdom",
			"666": "United Kingdom", // a second, made-up ccode landing on the same ISO3
		},
		Dyads: []allianceDyad{
			{Ccode1: 2, Ccode2: 200, Defense: true},
			{Ccode1: 2, Ccode2: 666, Consul: true},
		},
	}
	got, unresolved := resolveDyads(cache, countries)
	if len(unresolved) != 0 {
		t.Fatalf("unexpected unresolved names: %v", unresolved)
	}
	if len(got) != 1 {
		t.Fatalf("want one merged dyad, got %d: %+v", len(got), got)
	}
	d := got[0]
	if !d.d.Defense || !d.d.Consul {
		t.Errorf("merge lost a flag: %+v", d.d)
	}
	if d.from.ISO3 != "GBR" || d.to.ISO3 != "USA" {
		t.Errorf("from/to not lexically ordered: %s/%s", d.from.ISO3, d.to.ISO3)
	}
}
