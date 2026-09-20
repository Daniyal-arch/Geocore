package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveChinaProjects pulls the real AidData GCDF 3.0 release: page
// discovery, a ~27 MB ZIP, and a 44 MB worksheet parsed with no third-party
// library. liveOrSkip is still called for the GEOCORE_LIVE gate, but its
// 120 s budget is nowhere near enough for a cold run, so a longer one is
// built here instead of using the context it returns.
//
// The checks are the failures this source can actually have: a route count
// that drifts from the point count means FetchRoutes and Fetch disagree
// about which projects resolved; a point missing "to" or "from" means a
// property got dropped between chinaProjectProps and the point/route split;
// a status outside the five this layer draws means the filter in
// parseGCDFRows stopped filtering.
func TestLiveChinaProjects(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	c := NewChinaProjects()
	start := time.Now()
	pts, err := c.Fetch(ctx)
	report(t, "china_projects", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if len(pts) < 1000 {
		t.Fatalf("only %d points; GCDF 3.0 clears the status/amount filter on roughly 5,800 rows", len(pts))
	}
	if len(pts) > chinaProjectsBudget {
		t.Errorf("%d points exceeds the %d budget", len(pts), chinaProjectsBudget)
	}

	routes, err := c.FetchRoutes(ctx)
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
		ids                     = map[string]bool{}
		statusCounts            = map[string]int{}
		byRecipient             = map[string]float64{}
		siteCount, capitalCount int
		examples                []Point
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
		if from != "CHN" {
			t.Errorf("%s: from %q, want CHN", p.ID, from)
		}

		status, _ := p.Props["status"].(string)
		if !chinaProjectsStatuses[status] {
			t.Errorf("%s: status %q is not one this layer should draw", p.ID, status)
		}
		statusCounts[status]++

		amount, ok := p.Props["amount_usd"].(int64)
		if !ok || amount < int64(chinaProjectsMinAmountUSD) {
			t.Errorf("%s: amount_usd %v, want >= %.0f", p.ID, p.Props["amount_usd"], chinaProjectsMinAmountUSD)
		}

		switch p.Props["precision"] {
		case "project site":
			siteCount++
		case "country":
			capitalCount++
		default:
			t.Errorf("%s: precision %v", p.ID, p.Props["precision"])
		}

		if src, _ := p.Props["source"].(string); src == "" {
			t.Errorf("%s: missing source", p.ID)
		}

		recipient, _ := p.Props["recipient"].(string)
		byRecipient[recipient] += float64(amount)

		// Every point must have a matching route with the same id, Beijing
		// at one end, the point itself at the other, and direction: out.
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
		// The shared table's coordinate for China is the World Bank's own
		// capitalCity lat/lon, which lands a little outside city centre
		// (measured at 116.286, 40.0495) — the box is Beijing municipality,
		// not the Forbidden City.
		start := r.Segments[0][0]
		if start[0] < 115.5 || start[0] > 117.5 || start[1] < 39.4 || start[1] > 40.5 {
			t.Errorf("%s: route's near end %v is not Beijing", p.ID, start)
		}

		if len(examples) < 3 {
			examples = append(examples, p)
		}
	}

	t.Logf("%d points, %d routes, by status: %v", len(pts), len(routes), statusCounts)
	t.Logf("project site: %d (%.0f%%), recipient capital: %d (%.0f%%)",
		siteCount, 100*float64(siteCount)/float64(len(pts)),
		capitalCount, 100*float64(capitalCount)/float64(len(pts)))
	if siteCount == 0 {
		t.Errorf("no project placed at a site; the ADM1 join has failed")
	}

	type ranked struct {
		recipient string
		amount    float64
	}
	var top []ranked
	for k, v := range byRecipient {
		top = append(top, ranked{k, v})
	}
	sort.Slice(top, func(i, j int) bool { return top[i].amount > top[j].amount })
	t.Logf("top 10 recipients by total filtered amount:")
	for _, r := range top[:min(10, len(top))] {
		t.Logf("  $%8.1fbn  %s", r.amount/1e9, r.recipient)
	}

	t.Logf("3 examples:")
	for _, p := range examples {
		t.Logf("  %s  %s  %s -> %s  $%v  %v  %v  precision=%v",
			p.ID, p.Label, p.Props["from"], p.Props["to"], p.Props["amount_usd"],
			p.Props["status"], p.Props["year"], p.Props["precision"])
	}
}
