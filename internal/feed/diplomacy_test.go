package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveDiplomacy pulls the real Lowy Institute Global Diplomacy Index and
// checks the two things that would otherwise fail silently: that the
// bilateral shape survived (every route names both a sender and a host, not
// just a total), and that a fact nobody could mistake for subtle — the United
// States runs well over a hundred posts abroad — is actually in the result.
// Either one going missing means the endpoint, the year path, or the JSON
// shape changed underneath this file.
//
// A cold run downloads a ~1.3 MB export and resolves roughly 270 distinct
// sender and host names against the World Bank country table; liveOrSkip's
// shared 120 s budget is the GEOCORE_LIVE gate only — the deadline used here
// is its own, longer one.
func TestLiveDiplomacy(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	d := NewDiplomacy()
	start := time.Now()
	pts, err := d.Fetch(ctx)
	report(t, "diplomatic_missions", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no sender points: the export decoded to nothing, which is a shape change, not a quiet index")
	}

	routes, err := d.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("no sender->host routes")
	}
	t.Logf("%d sender points, %d missions", len(pts), len(routes))

	var usaAbroad int
	for _, r := range routes {
		from, _ := r.Props["from"].(string)
		to, _ := r.Props["to"].(string)
		if from == "" || to == "" {
			t.Errorf("%s: route missing from/to (from=%q to=%q)", r.ID, from, to)
		}
		if r.Props["sender"] == "" || r.Props["host"] == "" {
			t.Errorf("%s: route missing sender/host name", r.ID)
		}
		if len(r.Segments) != 1 || len(r.Segments[0]) != 2 {
			t.Errorf("%s: expected one capital-to-capital segment, got %d segments", r.ID, len(r.Segments))
		}
		switch r.Props["mission_type"] {
		case "embassy", "consulate", "other":
		default:
			t.Errorf("%s: unexpected mission_type %v", r.ID, r.Props["mission_type"])
		}
		if from == "USA" {
			usaAbroad++
		}
	}
	if usaAbroad <= 100 {
		t.Errorf("USA has %d routes abroad, want more than 100", usaAbroad)
	}

	var usaMissions int
	for _, p := range pts {
		if p.Props["iso3"] == "" || p.Props["iso3"] == nil {
			t.Errorf("%s: empty iso3", p.ID)
		}
		if p.Props["state"] == "" || p.Props["state"] == nil {
			t.Errorf("%s: empty state name", p.ID)
		}
		n, ok := p.Props["missions_abroad"].(int)
		if !ok || n <= 0 {
			t.Errorf("%s: missions_abroad %v, want a positive int", p.ID, p.Props["missions_abroad"])
		}
		switch p.Props["reach_band"] {
		case "global", "regional", "limited":
		default:
			t.Errorf("%s: unexpected reach_band %v", p.ID, p.Props["reach_band"])
		}
		wantBand := reachBand(n)
		if p.Props["reach_band"] != wantBand {
			t.Errorf("%s: reach_band %v inconsistent with missions_abroad %d (want %s)", p.ID, p.Props["reach_band"], n, wantBand)
		}
		if p.Props["iso3"] == "USA" {
			usaMissions = n
		}
	}
	if usaMissions <= 100 {
		t.Errorf("USA missions_abroad is %d, want more than 100", usaMissions)
	}

	sort.Slice(pts, func(i, j int) bool {
		ni, _ := pts[i].Props["missions_abroad"].(int)
		nj, _ := pts[j].Props["missions_abroad"].(int)
		return ni > nj
	})
	t.Log("top 10 senders by missions abroad:")
	for _, p := range pts[:min(10, len(pts))] {
		t.Logf("  %-20s %4d missions, reach=%s", p.Label, p.Props["missions_abroad"], p.Props["reach_band"])
	}
}
