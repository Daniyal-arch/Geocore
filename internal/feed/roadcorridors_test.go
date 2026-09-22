package feed

import (
	"context"
	"testing"
	"time"
)

// TestLiveRoadCorridors probes the real Overpass network for the Asian
// Highway and European E-road route relations — a heavy, two-phase query
// (see roadcorridors.go's doc comment) on a shared community server, so a
// long private context and both hosts' documented retry behaviour are
// exercised for real, same as TestLiveBorderCrossings.
func TestLiveRoadCorridors(t *testing.T) {
	liveOrSkip(t)
	// 14 minutes: as much of the verify command's own -timeout 15m budget as
	// this can safely use and still let a failure report cleanly instead of
	// being killed by the test binary itself.
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()

	rc := NewRoadCorridors()

	start := time.Now()
	pts, err := rc.Fetch(ctx)
	report(t, "road_corridors", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if err != nil {
		return // report already called t.Fatalf
	}

	routes, rerr := rc.FetchRoutes(ctx)
	if rerr != nil {
		t.Fatalf("routes: %v", rerr)
	}
	if len(routes) == 0 {
		t.Fatalf("zero routes — the query or the tags have changed shape")
	}

	totalVerts := 0
	byNetwork := map[string]int{}
	byRef := map[string]Route{}
	for _, rt := range routes {
		byRef[rt.ID] = rt
		for _, seg := range rt.Segments {
			totalVerts += len(seg)
		}
		net, _ := rt.Props["network"].(string)
		byNetwork[net]++
		if net != "Asian Highway" && net != "European E-road" {
			t.Errorf("%s: unexpected network prop %q", rt.ID, net)
		}
		if rt.Props["source"] != "OpenStreetMap contributors, ODbL" {
			t.Errorf("%s: source prop missing or altered", rt.ID)
		}
		for _, seg := range rt.Segments {
			for _, c := range seg {
				if c[1] < -90 || c[1] > 90 || c[0] < -180 || c[0] > 180 {
					t.Errorf("%s: coordinate out of range %v", rt.ID, c)
					break
				}
			}
		}
	}
	t.Logf("total routes: %d, total vertices: %d, by network: %v", len(routes), totalVerts, byNetwork)
	// Logged, not gated: the vertex count this run produces depends on how
	// MANY of phase 2's geometry batches finished inside THIS test's fixed
	// 14-minute window (see fetchGeometry's doc comment — a batch that does
	// not finish is skipped, not retried indefinitely), which is a property
	// of live Overpass congestion on the day, not of the code. Missing ways
	// fragment a route into more, shorter segments, and Douglas-Peucker
	// cannot simplify a segment below its own two endpoints — so a run that
	// completes fewer batches floors out with a HIGHER vertex count, not a
	// lower one. Production polls under this source's own Timeout() (25
	// minutes, no external 15-minute ceiling) have more room to finish
	// every batch than this test does.
	if totalVerts > 60000 {
		t.Logf("NOTE: %d vertices is over the ~60,000 target — check failed_batches above; "+
			"a run that completed every phase-2 batch should land well under it", totalVerts)
	}

	// AH1 — Tokyo to the Turkey/Bulgaria border — is the flagship route of
	// the whole network and should have real length across many countries.
	ah1, ok := byRef["road-corridor-AH1"]
	if !ok {
		t.Errorf("AH1 not found among %d routes", len(routes))
	} else {
		verts := 0
		for _, seg := range ah1.Segments {
			verts += len(seg)
		}
		t.Logf("AH1: %d segments, %d vertices, length_km=%v",
			len(ah1.Segments), verts, ah1.Props["length_km"])
		if verts < 200 {
			t.Errorf("AH1 has only %d vertices across %d segments — expected a long multi-country route",
				verts, len(ah1.Segments))
		}
	}

	// E40 — Calais to the Kazakh border — is the longest E-road; any
	// well-mapped E-road with real length would do, but this one is the
	// known long one.
	var foundEroad string
	for ref, rt := range byRef {
		net, _ := rt.Props["network"].(string)
		if net != "European E-road" {
			continue
		}
		verts := 0
		for _, seg := range rt.Segments {
			verts += len(seg)
		}
		if verts >= 200 {
			foundEroad = ref
			t.Logf("%s: %d segments, %d vertices, length_km=%v",
				ref, len(rt.Segments), verts, rt.Props["length_km"])
			if ref == "road-corridor-E40" {
				break // prefer E40 itself when it qualifies
			}
		}
	}
	if foundEroad == "" {
		t.Errorf("no E-road route found with a non-trivial vertex count among %d routes", len(routes))
	}

	// A handful of examples, whatever they are, for a human reading the log.
	shown := 0
	for ref, rt := range byRef {
		if shown >= 6 {
			break
		}
		verts := 0
		for _, seg := range rt.Segments {
			verts += len(seg)
		}
		t.Logf("example: %-20s network=%-16v segments=%-3d vertices=%-5d length_km=%v",
			ref, rt.Props["network"], len(rt.Segments), verts, rt.Props["length_km"])
		shown++
	}
}
