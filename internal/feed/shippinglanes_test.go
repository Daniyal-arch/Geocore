package feed

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"
)

// TestLaneNormLon needs no network: the antimeridian fold is the one piece
// of arithmetic this whole file depends on to merge the maritime network's
// Bering Strait dual representation (see shippinglanes.go's header) into a
// single graph node, and it is easy to get the sign wrong at the boundary.
func TestLaneNormLon(t *testing.T) {
	cases := []struct{ in, want float64 }{
		{190.8498, -169.1502}, // the actual Bering Strait case this file hit
		{-169.1502, -169.1502},
		{0, 0},
		{180, -180}, // the ±180 boundary: both names the same meridian
		{-180, -180},
		{360, 0},
		{-190, 170},
	}
	for _, c := range cases {
		if got := laneNormLon(c.in); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("laneNormLon(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestLaneHarborRankOrdersBySize needs no network. This ranking is the fix
// for the trap documented in shippinglanes.go's header: a strict "prefer L,
// then M" reading would have given India — every one of its seven embedded
// WPI ports rates no higher than S — no gateway at all.
func TestLaneHarborRankOrdersBySize(t *testing.T) {
	l, m, s, v, blank := laneHarborRank("L"), laneHarborRank("M"), laneHarborRank("S"),
		laneHarborRank("V"), laneHarborRank("")
	if !(l > m && m > s && s > v && v > blank) {
		t.Errorf("ranks not strictly ordered: L=%d M=%d S=%d V=%d blank=%d", l, m, s, v, blank)
	}
}

// TestLaneGraphDijkstraPicksShorterPath needs no network: a small synthetic
// network — a four-edge loop A-B-C-D-A plus a direct diagonal A-C that is
// materially shorter than either two-edge route around the loop — proves
// buildLaneGraph merges repeated vertices into one node and shortestPath
// actually minimises, rather than merely returning A PATH.
func TestLaneGraphDijkstraPicksShorterPath(t *testing.T) {
	raw := `{"features":[
		{"geometry":{"type":"LineString","coordinates":[[0,0],[0,1],[1,1],[1,0],[0,0]]}},
		{"geometry":{"type":"LineString","coordinates":[[0,0],[1,1]]}}
	]}`
	var fc laneNetworkFC
	if err := json.Unmarshal([]byte(raw), &fc); err != nil {
		t.Fatalf("test fixture: %v", err)
	}

	g, err := buildLaneGraph(fc)
	if err != nil {
		t.Fatalf("buildLaneGraph: %v", err)
	}
	// Four distinct vertices: (0,0) (0,1) (1,1) (1,0). The loop's closing
	// (0,0) and the diagonal's repeated (0,0)/(1,1) must not mint new nodes.
	if len(g.lat) != 4 {
		t.Fatalf("want 4 merged nodes, got %d", len(g.lat))
	}

	aID, aAway := g.nearest(0, 0)
	cID, cAway := g.nearest(1, 1)
	if aAway > 0.001 || cAway > 0.001 {
		t.Fatalf("nearest() did not find an exact match: aAway=%v cAway=%v", aAway, cAway)
	}

	path, km, ok := g.shortestPath(aID, cID)
	if !ok {
		t.Fatal("no path found between A and C")
	}
	if len(path) != 2 {
		t.Errorf("want the 2-node direct diagonal, got a %d-node path: %v", len(path), path)
	}
	direct := feltHaversineKm(0, 0, 1, 1)
	if math.Abs(km-direct) > 0.01 {
		t.Errorf("shortest path length %v should equal the direct edge %v", km, direct)
	}
	// Sanity check that this is a real minimisation and not a coincidence
	// of there being only one path: the long way around the loop (two
	// edges of the same length as A-B) is measurably longer.
	viaLoop := 2 * feltHaversineKm(0, 0, 0, 1)
	if km >= viaLoop {
		t.Errorf("direct path %.1f km should be shorter than the two-edge loop route ~%.1f km", km, viaLoop)
	}
}

// TestLiveShippingLanes probes the real pipeline end to end: download (or
// reuse the cache of) genthalili/searoute-py's maritime network, build the
// graph, resolve gateways from the embedded World Port Index, read
// trade_partners' own on-disk cache, and run Dijkstra for every resulting
// pair. Own context rather than liveOrSkip's 120 s: a cold run does a real
// download plus in-process routing for hundreds of pairs, budgeted
// generously (measured cold at well under two seconds of compute once the
// network file is in hand — see shippinglanes.go's header for the numbers).
func TestLiveShippingLanes(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	s := NewShippingLanes()
	start := time.Now()
	pts, err := s.Fetch(ctx)
	elapsed := time.Since(start)
	report(t, "shipping_lanes", pts, err)
	t.Logf("total Fetch (network graph + gateways + trade join + Dijkstra for every pair) took %s",
		elapsed.Round(time.Millisecond))

	routes, err := s.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("0 routes")
	}
	if len(routes) != len(pts) {
		t.Errorf("expected one midpoint mark per route: %d routes, %d points", len(routes), len(pts))
	}

	var totalNodes int
	byPair := map[string]Route{}
	for _, r := range routes {
		if len(r.Segments) == 0 {
			t.Errorf("%s: no segments", r.ID)
			continue
		}
		nodes := 0
		for _, seg := range r.Segments {
			if len(seg) < 2 {
				t.Errorf("%s: segment with %d point(s)", r.ID, len(seg))
			}
			nodes += len(seg)
			for _, c := range seg {
				if c[0] < -180 || c[0] > 180 || c[1] < -90 || c[1] > 90 {
					t.Errorf("%s: vertex out of range %v", r.ID, c)
				}
			}
		}
		totalNodes += nodes

		from, _ := r.Props["from"].(string)
		to, _ := r.Props["to"].(string)
		if len(from) != 3 || len(to) != 3 {
			t.Errorf("%s: from/to not ISO3: %q -> %q", r.ID, from, to)
		}
		dist, _ := r.Props["distance_km"].(float64)
		gc, _ := r.Props["great_circle_km"].(float64)
		if dist <= 0 || gc <= 0 {
			t.Errorf("%s: distance_km=%v great_circle_km=%v", r.ID, dist, gc)
		}
		// A real sea route can never be shorter than the straight chord
		// between its ends — that is the one invariant that must hold for
		// every single route, not just the proof pair below.
		if dist < gc-1 {
			t.Errorf("%s: distance_km %.0f is shorter than the great circle %.0f — routing is broken", r.ID, dist, gc)
		}
		if r.Props["precision"] != lanePrecision {
			t.Errorf("%s: precision prop missing or altered", r.ID)
		}
		if r.Props["source"] != laneProvenance {
			t.Errorf("%s: source prop missing or altered", r.ID)
		}
		byPair[from+"->"+to] = r
	}

	avgNodes := float64(totalNodes) / float64(len(routes))
	t.Logf("%d routes, %d total path nodes, avg %.1f nodes/route", len(routes), totalNodes, avgNodes)
	if avgNodes < 5 {
		t.Errorf("avg %.1f nodes/route looks like straight two-point chords, not real network routing", avgNodes)
	}

	// THE PROOF: a South Asia -> Europe pair must visibly detour through
	// Suez, not draw a chord across Iran and the Caucasus. India and
	// Pakistan, not Bangladesh or Sri Lanka, because the embedded WPI slice
	// carries zero ports for either of the latter two — see the "second,
	// louder gap" in shippinglanes.go's header — so they never get a
	// gateway to route from at all.
	european := []string{"GBR", "DEU", "NLD", "FRA", "ITA", "ESP", "BEL"}
	var proof Route
	var found bool
	for _, sa := range []string{"IND", "PAK"} {
		for _, eu := range european {
			if r, ok := byPair[sa+"->"+eu]; ok {
				proof, found = r, true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		t.Fatalf("no South Asia -> Europe route found among %d routes", len(routes))
	}

	dist, _ := proof.Props["distance_km"].(float64)
	gc, _ := proof.Props["great_circle_km"].(float64)
	nodes, _ := proof.Props["route_nodes"].(int)
	ratio := dist / gc
	t.Logf("PROOF %s: %s -> %s via %v -> %v: %d path nodes, distance_km=%.0f, great_circle_km=%.0f, ratio=%.2f",
		proof.ID, proof.Props["from_country"], proof.Props["to_country"],
		proof.Props["from_port"], proof.Props["to_port"], nodes, dist, gc, ratio)

	// Real sea routing detours materially versus the chord — measured at
	// 1.71-2.04x on the actual India/Pakistan -> Europe pairs while
	// building this file (see shippinglanes.go's header). 1.15 is a
	// conservative floor, not the measured value.
	if ratio < 1.15 {
		t.Errorf("route/great-circle ratio %.2f is too close to 1.0 — looks like a straight line, not real routing", ratio)
	}

	// The direct check: the path must actually pass near the Suez Canal,
	// not merely be longer than the chord for some unrelated reason.
	var nearSuez bool
	for _, seg := range proof.Segments {
		for _, c := range seg {
			lon, lat := c[0], c[1]
			if lat > 27 && lat < 33 && lon > 30 && lon < 35 {
				nearSuez = true
			}
		}
	}
	if !nearSuez {
		t.Errorf("%s does not pass near Suez (27-33N, 30-35E) — did the graph route around Africa instead?", proof.ID)
	}
}
