package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveConflictDyads probes the real UCDP Dyadic Dataset release and the
// shared country table together — same cold-start shape as
// TestLiveAlliances: a fresh process may need to load both the release zip
// AND the World Bank country table (if nothing else has warmed it yet)
// before a single dyad can be placed on a capital, so this gets its own
// longer budget rather than liveOrSkip's shared 120 s one.
func TestLiveConflictDyads(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			t.Logf("country table refresh: %v (Fetch will retry)", err)
		}
	}

	cd := NewConflictDyads()
	start := time.Now()
	pts, err := cd.Fetch(ctx)
	report(t, "conflict_dyads", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("conflict_dyads: %v", err)
	}
	if len(pts) == 0 {
		t.Fatalf("no states at all — the country table or the UCDP parse is broken")
	}

	routes, err := cd.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatalf("no conflict dyad routes at all")
	}

	// Every route must carry both ends — a route with a missing from/to is a
	// line the client cannot draw or attribute.
	byDyad := map[string]map[string]any{}
	warCount, activeCount := 0, 0
	for _, r := range routes {
		from, _ := r.Props["from"].(string)
		to, _ := r.Props["to"].(string)
		if from == "" || to == "" {
			t.Errorf("route %s: missing from/to (from=%q to=%q)", r.ID, from, to)
			continue
		}
		if len(r.Segments) != 1 || len(r.Segments[0]) != 2 {
			t.Errorf("route %s: want one two-point (capital-to-capital) segment, got %v", r.ID, r.Segments)
		}
		byDyad[from+"-"+to] = r.Props
		if iv, _ := r.Props["intensity"].(int); iv == 2 {
			warCount++
		}
		if active, _ := r.Props["active"].(bool); active {
			activeCount++
		}
	}

	// Russia-Ukraine is the one dyad this layer would be pointless without —
	// must be present and coded as a war.
	ru, ok := byDyad["RUS-UKR"]
	if !ok {
		t.Errorf("RUS-UKR dyad not found among %d routes", len(routes))
	} else {
		if label, _ := ru["intensity_label"].(string); label != "War" {
			t.Errorf("RUS-UKR: want intensity_label %q, got %q", "War", label)
		}
		if iv, _ := ru["intensity"].(int); iv != 2 {
			t.Errorf("RUS-UKR: want intensity 2, got %v", iv)
		}
		if active, _ := ru["active"].(bool); !active {
			t.Errorf("RUS-UKR: want active true, got false (props: %+v)", ru)
		}
	}

	t.Logf("dyads=%d war=%d active=%d states=%d", len(routes), warCount, activeCount, len(pts))

	bandCount := map[string]int{}
	for _, p := range pts {
		band, _ := p.Props["conflict_band"].(string)
		switch band {
		case "war", "active", "historical":
		default:
			t.Errorf("%s: unexpected conflict_band %q", p.ID, band)
		}
		bandCount[band]++
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: capital at 0,0", p.ID)
		}
	}
	t.Logf("conflict_band: %v", bandCount)

	sort.Slice(pts, func(i, j int) bool {
		ai, _ := pts[i].Props["active_conflicts"].(int)
		aj, _ := pts[j].Props["active_conflicts"].(int)
		return ai > aj
	})
	t.Logf("top states by active_conflicts:")
	for _, p := range pts[:min(10, len(pts))] {
		t.Logf("  %-20s active_conflicts=%v band=%v", p.Label, p.Props["active_conflicts"], p.Props["conflict_band"])
	}
}

func TestConflictIntensityLabel(t *testing.T) {
	for level, want := range map[int]string{1: "Minor", 2: "War", 0: "Minor", 3: "Minor"} {
		if got := conflictIntensityLabel(level); got != want {
			t.Errorf("conflictIntensityLabel(%d) = %q, want %q", level, got, want)
		}
	}
}

func TestConflictTypeLabel(t *testing.T) {
	for code, want := range map[string]string{
		"1": "Extrasystemic",
		"2": "Interstate",
		"3": "Internal",
		"4": "Internationalized internal",
		"9": "9", // unknown code: passed through rather than swallowed
	} {
		if got := conflictTypeLabel(code); got != want {
			t.Errorf("conflictTypeLabel(%q) = %q, want %q", code, got, want)
		}
	}
}

// TestParseDyadicCSVBytes covers the two traps that would otherwise fail
// silently: a non-state or one-sided row (blank gwno on one side) must be
// dropped, and a dyad with more than one year on file must collapse to only
// its latest — not appear twice, not keep the earlier year.
func TestParseDyadicCSVBytes(t *testing.T) {
	const csvData = `dyad_id,conflict_id,location,side_a,side_a_id,side_a_2nd,side_b,side_b_id,side_b_2nd,incompatibility,territory_name,year,intensity_level,type_of_conflict,start_date,start_prec,start_date2,start_prec2,gwno_a,gwno_a_2nd,gwno_b,gwno_b_2nd,gwno_loc,region,version
14117,13243,"Russia, Ukraine",Government of Russia (Soviet Union),57,,Government of Ukraine,61,,3,Crimea,2022,2,2,2014-03-18,1,2022-02-24,1,365,,369,,"365, 369",1,26.1
14117,13243,"Russia, Ukraine",Government of Russia (Soviet Union),57,,Government of Ukraine,61,,3,Crimea,2025,2,2,2014-03-18,1,2022-02-24,1,365,,369,,"365, 369",1,26.1
11990,11349,China,Government of China,135,,ETIM,1156,,1,East Turkestan,2008,1,3,1990-04-05,1,2008-08-10,1,710,,,,710,3,26.1
462,213,"China, Taiwan",Government of China,135,,Government of Taiwan,713,,1,Taiwan,1958,2,2,1949-01-01,5,1958-08-23,1,710,,713,,710,3,26.1
`
	rows, maxYear, err := parseDyadicCSVBytes([]byte(csvData))
	if err != nil {
		t.Fatalf("parseDyadicCSVBytes: %v", err)
	}
	if maxYear != 2025 {
		t.Errorf("maxYear = %d, want 2025", maxYear)
	}
	// dyad 11990 (China vs ETIM) has no gwno_b — a one-sided/non-state row —
	// and must be dropped entirely, leaving only the two state-vs-state
	// dyads (14117 collapsed to one row, plus 462).
	if len(rows) != 2 {
		t.Fatalf("want 2 state-vs-state dyads, got %d: %+v", len(rows), rows)
	}
	byID := map[string]dyadRow{}
	for _, r := range rows {
		byID[r.DyadID] = r
	}
	if _, ok := byID["11990"]; ok {
		t.Errorf("dyad 11990 has blank gwno_b and must have been dropped as non-state/one-sided")
	}
	ru, ok := byID["14117"]
	if !ok {
		t.Fatalf("dyad 14117 missing from parsed rows")
	}
	if ru.Year != 2025 {
		t.Errorf("dyad 14117: want the LATEST year 2025 kept, got %d — the 2022 row must have been overwritten, not appended", ru.Year)
	}
	if ru.Intensity != 2 {
		t.Errorf("dyad 14117: want intensity 2, got %d", ru.Intensity)
	}
	if _, ok := byID["462"]; !ok {
		t.Errorf("dyad 462 (China vs Taiwan) missing from parsed rows")
	}
}
