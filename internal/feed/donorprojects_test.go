package feed

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestLiveDonorProjects pulls the real OECD CRS "flows" dataflow through the
// dcd-public SDMX gateway: one request, every donor, every recipient, every
// sector, for whichever year turns out to be the latest one OECD has
// published (measured live at 150-250 MB, 70-95 s to download). liveOrSkip
// is still called for the GEOCORE_LIVE gate, but its 120 s budget is nowhere
// near enough for a cold run, so a longer one is built here instead — the
// same shape TestLiveChinaProjects uses for the same reason.
//
// The checks are the failures this source can actually have: a route count
// that drifts from the point count means FetchRoutes and Fetch disagree
// about which activities resolved; a point missing "to" or "from" means a
// property got dropped between donorProjectProps and the point/route split;
// no USA activity at all would mean either the MD_DIM=DD drilldown stopped
// working (falling back to the pre-aggregated, title-less cube) or the
// donor-side resolution broke.
func TestLiveDonorProjects(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	d := NewDonorProjects()
	start := time.Now()
	pts, err := d.Fetch(ctx)
	report(t, "donor_projects", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatalf("no points at all — the CRS query or the MD_DIM=DD drilldown has broken")
	}
	if len(pts) > donorProjectsBudget {
		t.Errorf("%d points exceeds the %d budget", len(pts), donorProjectsBudget)
	}

	routes, err := d.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) != len(pts) {
		t.Errorf("%d routes for %d points — Fetch and FetchRoutes disagree", len(routes), len(pts))
	}
	routeByID := make(map[string]Route, len(routes))
	for _, r := range routes {
		routeByID[r.ID] = r
	}

	var (
		ids          = map[string]bool{}
		donors       = map[string]bool{}
		statusCounts = map[string]int{}
		byRecipient  = map[string]float64{}
		usaSeen      bool
		examples     []Point
	)
	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true

		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinates out of range %.4f,%.4f", p.ID, p.Lat, p.Lon)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at null island", p.ID)
		}

		to, _ := p.Props["to"].(string)
		from, _ := p.Props["from"].(string)
		if to == "" {
			t.Errorf("%s: missing to", p.ID)
		}
		if from == "" {
			t.Errorf("%s: missing from", p.ID)
		}
		if from == "USA" {
			usaSeen = true
		}
		donors[from] = true

		amount, ok := p.Props["amount_usd"].(int64)
		if !ok || amount < int64(donorProjectsMinAmountUSD) {
			t.Errorf("%s: amount_usd %v, want >= %.0f", p.ID, p.Props["amount_usd"], donorProjectsMinAmountUSD)
		}

		if src, _ := p.Props["source"].(string); src == "" {
			t.Errorf("%s: missing source", p.ID)
		}
		if prec, _ := p.Props["precision"].(string); prec == "" {
			t.Errorf("%s: missing precision", p.ID)
		}

		status, _ := p.Props["status"].(string)
		statusCounts[status]++

		donorName, _ := p.Props["donor"].(string)
		byRecipient[to] += float64(amount)
		_ = donorName

		// Every point must have a matching route with the same id, the
		// donor at one end, the point itself at the other, direction: out.
		r, ok := routeByID[p.ID]
		if !ok {
			t.Errorf("%s: no matching route", p.ID)
			continue
		}
		if r.Props["direction"] != "out" {
			t.Errorf("%s: route direction %v, want out", p.ID, r.Props["direction"])
		}
		if len(r.Segments) != 1 || len(r.Segments[0]) != 2 {
			t.Errorf("%s: route has %d segments, want one of two points", p.ID, len(r.Segments))
			continue
		}
		end := r.Segments[0][1]
		if end[0] != p.Lon || end[1] != p.Lat {
			t.Errorf("%s: route's far end %v does not match the point %.4f,%.4f", p.ID, end, p.Lon, p.Lat)
		}

		if len(examples) < 6 {
			examples = append(examples, p)
		}
	}

	if !usaSeen {
		t.Errorf("no USA-donor activity found — expected USAID projects to appear")
	}

	t.Logf("%d points, %d routes, %d distinct donors", len(pts), len(routes), len(donors))
	t.Logf("by status (financial instrument): %v", statusCounts)

	donorList := make([]string, 0, len(donors))
	for dn := range donors {
		donorList = append(donorList, dn)
	}
	sort.Strings(donorList)
	t.Logf("donors represented: %s", strings.Join(donorList, ", "))

	type ranked struct {
		recipient string
		amount    float64
	}
	var top []ranked
	for k, v := range byRecipient {
		top = append(top, ranked{k, v})
	}
	sort.Slice(top, func(i, j int) bool { return top[i].amount > top[j].amount })
	t.Logf("top 10 recipients by total received across all donors:")
	for _, rk := range top[:min(10, len(top))] {
		t.Logf("  $%8.2fbn  %s", rk.amount/1e9, rk.recipient)
	}

	t.Logf("%d examples:", len(examples))
	for _, p := range examples {
		t.Logf("  %s  %s  %s -> %s  $%v  %v  %v  precision=%v",
			p.ID, p.Label, p.Props["from"], p.Props["to"], p.Props["amount_usd"],
			p.Props["status"], p.Props["year"], p.Props["precision"])
	}
}
