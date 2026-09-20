package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveArmsTransfers pulls the real SIPRI Trade Register and checks the
// two things that would otherwise fail silently: that the bilateral shape
// survived (every route names both a supplier and a recipient, not just a
// total), and that two relationships this decade is not subtle about —
// the US arming Saudi Arabia, Russia arming India — are actually in the
// result. Either one going missing means the endpoint, the filter body, or
// the CSV column layout changed underneath this file.
//
// A cold run downloads and base64-decodes a ~700 KB export and resolves
// roughly 1,400 supplier/recipient names against the World Bank country
// table; liveOrSkip's shared 120 s budget is the GEOCORE_LIVE gate only; the
// deadline used here is its own, longer one.
func TestLiveArmsTransfers(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	a := NewArmsTransfers()
	start := time.Now()
	pts, err := a.Fetch(ctx)
	report(t, "arms_transfers", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no recipient points: the trade register decoded to nothing, which is a shape change, not a quiet decade")
	}

	routes, err := a.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("no supplier→recipient routes")
	}
	t.Logf("%d recipient points, %d supplier→recipient pairs", len(pts), len(routes))

	var usaToSau, rusToInd bool
	for _, r := range routes {
		from, _ := r.Props["from"].(string)
		to, _ := r.Props["to"].(string)
		if from == "" || to == "" {
			t.Errorf("%s: route missing from/to (from=%q to=%q)", r.ID, from, to)
		}
		if r.Props["supplier"] == "" || r.Props["recipient"] == "" {
			t.Errorf("%s: route missing supplier/recipient name", r.ID)
		}
		if len(r.Segments) != 1 || len(r.Segments[0]) != 2 {
			t.Errorf("%s: expected one capital-to-capital segment, got %d segments", r.ID, len(r.Segments))
		}
		if tiv, _ := r.Props["tiv_musd"].(float64); tiv <= 0 {
			t.Errorf("%s: tiv_musd %v, want positive", r.ID, r.Props["tiv_musd"])
		}
		if from == "USA" && to == "SAU" {
			usaToSau = true
		}
		if from == "RUS" && to == "IND" {
			rusToInd = true
		}
	}
	if !usaToSau {
		t.Error("USA→SAU route missing — the US is Saudi Arabia's largest supplier by a wide margin this decade")
	}
	if !rusToInd {
		t.Error("RUS→IND route missing — Russia has been India's largest supplier this decade")
	}

	sort.Slice(routes, func(i, j int) bool {
		ti, _ := routes[i].Props["tiv_musd"].(float64)
		tj, _ := routes[j].Props["tiv_musd"].(float64)
		return ti > tj
	})
	t.Log("top 10 pairs by TIV delivered in the window:")
	for _, r := range routes[:min(10, len(routes))] {
		t.Logf("  %-45s %8.1f MUSD-TIV over %v", r.Label, r.Props["tiv_musd"], r.Props["years"])
	}

	var singleSupplier []Point
	for _, p := range pts {
		if p.Props["iso3"] == "" || p.Props["iso3"] == nil {
			t.Errorf("%s: empty iso3", p.ID)
		}
		if p.Props["recipient"] == "" || p.Props["recipient"] == nil {
			t.Errorf("%s: empty recipient name", p.ID)
		}
		if total, _ := p.Props["total_tiv_musd"].(float64); total <= 0 {
			t.Errorf("%s: total_tiv_musd %v, want positive", p.ID, p.Props["total_tiv_musd"])
		}
		if n, _ := p.Props["supplier_count"].(int); n <= 0 {
			t.Errorf("%s: supplier_count %v, want at least 1", p.ID, p.Props["supplier_count"])
		}
		top, ok := p.Props["top_suppliers"].([]map[string]any)
		if !ok || len(top) == 0 {
			t.Errorf("%s: missing or empty top_suppliers", p.ID)
		}
		if len(top) > 5 {
			t.Errorf("%s: top_suppliers has %d entries, want at most 5", p.ID, len(top))
		}
		switch p.Props["dependence_band"] {
		case "single", "dual", "diversified":
		default:
			t.Errorf("%s: unexpected dependence_band %v", p.ID, p.Props["dependence_band"])
		}
		if p.Props["dependence_band"] == "single" {
			singleSupplier = append(singleSupplier, p)
		}
	}

	sort.Slice(singleSupplier, func(i, j int) bool {
		ti, _ := singleSupplier[i].Props["total_tiv_musd"].(float64)
		tj, _ := singleSupplier[j].Props["total_tiv_musd"].(float64)
		return ti > tj
	})
	t.Logf("%d recipients single-supplier-dependent (one supplier ≥70%% of their imports)", len(singleSupplier))
	for _, p := range singleSupplier[:min(5, len(singleSupplier))] {
		top, _ := p.Props["top_suppliers"].([]map[string]any)
		var leader string
		if len(top) > 0 {
			leader = top[0]["supplier"].(string)
		}
		t.Logf("  %-20s total %8.1f MUSD-TIV, dependent on %s",
			p.Label, p.Props["total_tiv_musd"], leader)
	}
}
