package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveGasPipelines probes the pinned SciGRID_gas IGGIELGN v1.1.2 Zenodo
// record (id 4767098) — see gaspipelines.go's doc comment for why this is
// the record to use and not the similarly-named "SciGRID_gas Cons".
//
// COLD START DOWNLOADS A 21 MB ZIP, THEN PARSES THE FULL 6,323-SEGMENT
// NETWORK (not just the 226 cross-border ones) before country_code filtering
// narrows it down. liveOrSkip's own 120 s context is only the gate; a
// longer one is built here for the cold path, the same reasoning
// gridinterconnectors.go's live test gives. A second run is served from
// ./cache and is fast.
//
// THE CHECKS THAT MATTER MOST: Germany and Ukraine are both real major
// transit countries in this network (Germany the western hub the whole
// continent's pipes converge on; Ukraine the historic Russia-to-Europe
// transit corridor, still carrying named crossings like Uzhgorod and
// Budince in this dataset) — at least one cross-border segment touching
// each is asserted on directly, proof the geometry splice, the country join
// and the "XX"/offshore exclusion all worked together, not just that SOME
// rows survived.
func TestLiveGasPipelines(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	g := NewGasPipelines()
	start := time.Now()
	pts, err := g.Fetch(ctx)
	report(t, "gas_pipelines", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Millisecond))
	if err != nil {
		return // report already called t.Fatalf
	}
	// Measured: 226 cross-border segments in this release. A much smaller
	// count means the country-code join or the "XX" exclusion broke.
	if len(pts) < 100 {
		t.Fatalf("only %d cross-border segments; expected roughly 226", len(pts))
	}

	routes, rerr := g.FetchRoutes(ctx)
	if rerr != nil {
		t.Fatalf("routes: %v", rerr)
	}
	if len(routes) != len(pts) {
		t.Errorf("every segment needs a route: %d points, %d routes", len(pts), len(routes))
	}

	var totalVerts int
	ids := map[string]bool{}
	var germanyEx, ukraineEx []Route
	byLabel := map[string]Route{}

	for _, r := range routes {
		byLabel[r.ID] = r
		if ids[r.ID] {
			t.Errorf("duplicate id %s", r.ID)
		}
		ids[r.ID] = true

		if len(r.Segments) != 1 {
			t.Errorf("%s: expected exactly one segment (one spliced LineString), got %d", r.ID, len(r.Segments))
		}
		for _, seg := range r.Segments {
			if len(seg) < 2 {
				t.Errorf("%s: segment of %d vertices", r.ID, len(seg))
			}
			totalVerts += len(seg)
			for _, c := range seg {
				if c[0] < -180 || c[0] > 180 || c[1] < -90 || c[1] > 90 {
					t.Errorf("%s: vertex out of range %v", r.ID, c)
					break
				}
			}
		}

		from, _ := r.Props["from"].(string)
		to, _ := r.Props["to"].(string)
		if len(from) != 3 || len(to) != 3 {
			t.Errorf("%s: from/to should be ISO3, got %q/%q", r.ID, from, to)
		}
		if from == to {
			t.Errorf("%s: from == to (%s) — not actually cross-border", r.ID, from)
		}
		if r.Props["precision"] != gasPrecision {
			t.Errorf("%s: precision prop missing or altered", r.ID)
		}
		if r.Props["source"] != gasProvenance {
			t.Errorf("%s: source prop missing or altered", r.ID)
		}
		if r.Props["name"] == nil || r.Props["name"] == "" {
			t.Errorf("%s: empty name prop", r.ID)
		}

		if from == "DEU" || to == "DEU" {
			germanyEx = append(germanyEx, r)
		}
		if from == "UKR" || to == "UKR" {
			ukraineEx = append(ukraineEx, r)
		}
	}

	t.Logf("%d cross-border segments, %d routes, %d total vertices (budget %d)",
		len(pts), len(routes), totalVerts, gasVertexBudget)
	if totalVerts >= gasVertexBudget {
		t.Errorf("%d vertices is at/over the %d budget", totalVerts, gasVertexBudget)
	}

	if len(germanyEx) == 0 {
		t.Errorf("no cross-border segment involving Germany among %d routes", len(routes))
	}
	if len(ukraineEx) == 0 {
		t.Errorf("no cross-border segment involving Ukraine among %d routes", len(routes))
	}

	sort.Slice(germanyEx, func(i, j int) bool { return germanyEx[i].ID < germanyEx[j].ID })
	sort.Slice(ukraineEx, func(i, j int) bool { return ukraineEx[i].ID < ukraineEx[j].ID })

	t.Logf("Germany-involving examples (%d total):", len(germanyEx))
	for _, r := range germanyEx[:min(5, len(germanyEx))] {
		t.Logf("  %-45s %v -> %v  name=%v  diameter_mm=%v  capacity_mcm_per_day=%v",
			r.ID, r.Props["from"], r.Props["to"], r.Props["name"],
			r.Props["diameter_mm"], r.Props["capacity_mcm_per_day"])
	}
	t.Logf("Ukraine-involving examples (%d total):", len(ukraineEx))
	for _, r := range ukraineEx[:min(5, len(ukraineEx))] {
		t.Logf("  %-45s %v -> %v  name=%v  diameter_mm=%v  capacity_mcm_per_day=%v",
			r.ID, r.Props["from"], r.Props["to"], r.Props["name"],
			r.Props["diameter_mm"], r.Props["capacity_mcm_per_day"])
	}

	// A handful of named interconnection-point matches, whatever they are,
	// for a human reading the log — proof the border-point join is doing
	// real work and not silently matching nothing.
	named := 0
	shown := 0
	for _, r := range routes {
		if ip, ok := r.Props["interconnection_point"].(string); ok && ip != "" {
			named++
			if shown < 8 {
				t.Logf("named crossing: %-25s %v-%v  %s", ip, r.Props["from"], r.Props["to"], r.ID)
				shown++
			}
		}
	}
	t.Logf("%d of %d segments matched a named IGGIELGN border point", named, len(routes))
	if named == 0 {
		t.Errorf("zero segments matched a named border point — the coordinate join likely broke")
	}
}
