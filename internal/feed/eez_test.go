package feed

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestLiveEEZ probes the real Marine Regions WFS.
//
// The checks are the failures this source can actually have. The vertex
// budget is the one that matters most: over it, the globe stalls; far under
// it, the guard has over-coarsened and the median lines are straight lines
// between endpoints. The rest catch the layer looking populated while the
// intelligence has gone: disputed zones absent, `pol_type` missing, a
// provenance string altered, a centroid at 0,0.
//
// COLD START IS SLOW. With no cache in ./cache this downloads 16 MB from a
// server that delivers 40 KB/s — several minutes even with three pages in
// flight. liveOrSkip's 120 s context cannot cover that, so it is used as the
// gate only and a longer context is built here. A second run is instant.
func TestLiveEEZ(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	e := NewEEZ()
	start := time.Now()
	pts, err := e.Fetch(ctx)
	report(t, "eez", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if len(pts) < 250 {
		t.Fatalf("only %d zones; v12 has 285", len(pts))
	}

	var (
		polTypes = map[string]int{}
		ids      = map[string]bool{}
		disputed []string
		joint    []string
	)
	for _, p := range pts {
		if p.Label == "" {
			t.Errorf("%s: empty label", p.ID)
		}
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: centroid out of range %v,%v", p.ID, p.Lat, p.Lon)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: centroid at 0,0 — a null x_1/y_1 slipped through", p.ID)
		}
		if p.Props["precision"] != eezZonePrecision {
			t.Errorf("%s: precision prop missing or altered: %v", p.ID, p.Props["precision"])
		}
		if p.Props["source"] != eezProvenance {
			t.Errorf("%s: provenance missing or altered: %v", p.ID, p.Props["source"])
		}
		if _, ok := p.Props["mrgid"].(int); !ok {
			t.Errorf("%s: mrgid missing", p.ID)
		}
		if s, _ := p.Props["sovereign"].(string); s == "" {
			t.Errorf("%s: no sovereign", p.ID)
		}
		pt, _ := p.Props["pol_type"].(string)
		if pt == "" {
			t.Errorf("%s: no pol_type", p.ID)
		}
		polTypes[pt]++
		switch pt {
		case "Overlapping claim":
			disputed = append(disputed, p.Label)
			if p.Props["disputed"] != true {
				t.Errorf("%s: overlapping claim not flagged disputed", p.ID)
			}
		case "Joint regime":
			joint = append(joint, p.Label)
		}
	}
	t.Logf("zones by pol_type: %v", polTypes)
	// v12: 229 / 35 / 21. The overlapping and joint zones ARE the layer's
	// point; if the vocabulary shifts they vanish silently.
	if polTypes["200NM"] < 200 {
		t.Errorf("only %d 200NM zones", polTypes["200NM"])
	}
	if polTypes["Overlapping claim"] < 20 {
		t.Errorf("only %d overlapping claims — pol_type vocabulary moved?", polTypes["Overlapping claim"])
	}
	if polTypes["Joint regime"] < 10 {
		t.Errorf("only %d joint regimes — pol_type vocabulary moved?", polTypes["Joint regime"])
	}
	for _, want := range []string{"Kuril", "Senkaku", "South China Sea", "Falkland", "Western Sahara"} {
		found := false
		for _, l := range disputed {
			if strings.Contains(l, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no overlapping-claim zone mentioning %q", want)
		}
	}
	t.Logf("disputed zones (%d): %v", len(disputed), disputed[:min(8, len(disputed))])
	t.Logf("joint regimes (%d): %v", len(joint), joint[:min(6, len(joint))])

	routes, err := e.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) < 2000 {
		t.Fatalf("only %d boundary lines; v12 has 2,349", len(routes))
	}
	again, err := e.FetchRoutes(ctx)
	if err != nil || len(again) != len(routes) {
		t.Errorf("FetchRoutes is not serving the cache: %d then %d (%v)", len(routes), len(again), err)
	}

	var (
		verts     int
		lineTypes = map[string]int{}
		dispLines int
		rids      = map[string]bool{}
		sample    []string
	)
	for _, r := range routes {
		if rids[r.ID] {
			t.Errorf("duplicate route id %s", r.ID)
		}
		rids[r.ID] = true
		if len(r.Segments) == 0 {
			t.Errorf("route %s has no segments", r.ID)
		}
		if r.Props["source"] != eezProvenance {
			t.Errorf("route %s: provenance missing", r.ID)
		}
		lt, _ := r.Props["pol_type"].(string)
		if lt == "" {
			t.Errorf("route %s: no pol_type", r.ID)
		}
		lineTypes[lt]++
		if r.Props["disputed"] == true {
			dispLines++
			if len(sample) < 6 {
				sample = append(sample, r.Label+" ["+lt+"]")
			}
		}
		for _, seg := range r.Segments {
			if len(seg) < 2 {
				t.Errorf("route %s: segment with %d vertices", r.ID, len(seg))
			}
			verts += len(seg)
			for _, c := range seg {
				if c[1] < -90 || c[1] > 90 {
					t.Fatalf("route %s: latitude %v out of range — lon/lat swapped?", r.ID, c[1])
				}
				if c[0] < -180 || c[0] > 180 {
					t.Fatalf("route %s: longitude %v out of range", r.ID, c[0])
				}
			}
		}
	}
	t.Logf("routes: %d, VERTICES: %d (budget %d)", len(routes), verts, eezVertexBudget)
	t.Logf("lines by pol_type: %v", lineTypes)
	t.Logf("disputed lines: %d, e.g. %v", dispLines, sample)

	if verts > eezVertexBudget {
		t.Errorf("VERTEX BUDGET EXCEEDED: %d > %d", verts, eezVertexBudget)
	}
	// Measured 34,562 at 0.002°. Under ten thousand means the guard has
	// doubled the tolerance several times and the lines are now caricatures.
	if verts < 10000 {
		t.Errorf("only %d vertices — over-simplified, or most lines lost", verts)
	}
	for _, want := range []string{"200 NM", "Median line", "Treaty", "Unsettled median line (land)", "Joint regime"} {
		if lineTypes[want] == 0 {
			t.Errorf("line type %q absent — the line_type vocabulary moved", want)
		}
	}
	if dispLines < 20 {
		t.Errorf("only %d disputed lines; v12 has ~70 Unsettled* lines", dispLines)
	}
	// Both zones a line separates should be named on it more often than not.
	named := 0
	for _, r := range routes {
		if r.Props["eez1"] != nil {
			named++
		}
	}
	if named*2 < len(routes) {
		t.Errorf("only %d of %d lines name the zone they bound", named, len(routes))
	}

	for _, r := range routes[:min(4, len(routes))] {
		b, _ := json.Marshal(r.Props)
		t.Logf("  %-50s %s", r.Label, string(b))
	}
}

// TestEEZSimplify needs no network. Douglas–Peucker is easy to get subtly
// wrong — dropping the corner, keeping the noise — and the live probe cannot
// tell a good 34,000 vertices from a bad one.
func TestEEZSimplify(t *testing.T) {
	// Noise well inside tolerance along a straight line collapses to its ends.
	var noisy []Coord
	for i := 0; i < 1000; i++ {
		y := 0.0
		if i%2 == 1 {
			y = 0.0001
		}
		noisy = append(noisy, Coord{float64(i) * 0.01, y})
	}
	if got := simplifyLine(noisy, 0.002); len(got) != 2 {
		t.Errorf("straight noisy line: got %d vertices, want 2", len(got))
	}

	// A real corner survives.
	corner := []Coord{{0, 0}, {1, 0}, {1, 1}}
	if got := simplifyLine(corner, 0.002); len(got) != 3 {
		t.Errorf("corner: got %d vertices, want 3", len(got))
	}

	// A closed loop (first == last) must not collapse to nothing: the
	// farthest-point rule handles the zero-length chord.
	loop := []Coord{{0, 0}, {1, 0}, {1, 1}, {0, 1}, {0, 0}}
	if got := simplifyLine(loop, 0.002); len(got) < 4 {
		t.Errorf("closed loop: got %d vertices, want at least 4", len(got))
	}

	// Short inputs pass through untouched.
	if got := simplifyLine([]Coord{{0, 0}, {1, 1}}, 1); len(got) != 2 {
		t.Errorf("two-point line: got %d", len(got))
	}
}

func TestEEZSplitDateline(t *testing.T) {
	segs := eezSplitDateline([]Coord{{178, 0}, {179, 0}, {-179, 0}, {-178, 0}})
	if len(segs) != 2 || len(segs[0]) != 2 || len(segs[1]) != 2 {
		t.Errorf("dateline split: got %v", segs)
	}
	// No jump, one segment.
	if segs := eezSplitDateline([]Coord{{0, 0}, {1, 1}, {2, 2}}); len(segs) != 1 || len(segs[0]) != 3 {
		t.Errorf("plain line: got %v", segs)
	}
	// A lone vertex stranded by a split is not a drawable segment.
	if segs := eezSplitDateline([]Coord{{179, 0}, {-179, 0}}); len(segs) != 0 {
		t.Errorf("two stranded vertices: got %v, want none", segs)
	}
}

func TestEEZGeometry(t *testing.T) {
	ls, err := eezGeometry("LineString", json.RawMessage(`[[1,2],[3,4]]`))
	if err != nil || len(ls) != 1 || len(ls[0]) != 2 || ls[0][1] != (Coord{3, 4}) {
		t.Errorf("LineString: %v %v", ls, err)
	}
	ls, err = eezGeometry("MultiLineString", json.RawMessage(`[[[1,2],[3,4]],[[5,6],[7,8],[9,10]]]`))
	if err != nil || len(ls) != 2 || len(ls[1]) != 3 {
		t.Errorf("MultiLineString: %v %v", ls, err)
	}
	if _, err := eezGeometry("Polygon", json.RawMessage(`[]`)); err == nil {
		t.Error("Polygon should be rejected")
	}
	if n, ok := eezNumber(float64(2349)); !ok || n != 2349 {
		t.Errorf("numberMatched as number: %d %v", n, ok)
	}
	if _, ok := eezNumber("unknown"); ok {
		t.Error("numberMatched 'unknown' should not parse")
	}
}
