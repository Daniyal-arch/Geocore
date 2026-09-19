package feed

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestLiveRiverBasins pulls both Natural Earth files, derives riparians and
// checks the two things that matter: the drawn layer fits its vertex budget,
// and the rivers everyone knows are shared come out shared.
func TestLiveRiverBasins(t *testing.T) {
	liveOrSkip(t)
	// Own context: liveOrSkip's 120 s covers a normal API, not a 7 MB file
	// from GitHub raw on a slow evening plus a mirror retry.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	src := NewRiverBasins()
	pts, err := src.Fetch(ctx)
	report(t, "river_basins", pts, err)
	if len(pts) < 100 {
		t.Fatalf("only %d rivers; expected well over 100 at scalerank <= %d", len(pts), riverMaxScalerank)
	}

	routes, err := src.FetchRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != len(pts) {
		t.Errorf("%d routes for %d points; one line per river expected", len(routes), len(pts))
	}
	vertices, segments := 0, 0
	for _, r := range routes {
		for _, s := range r.Segments {
			segments++
			vertices += len(s)
			for _, c := range s {
				if c[0] < -180 || c[0] > 180 || c[1] < -90 || c[1] > 90 {
					t.Fatalf("%s: coordinate out of range %v — lon/lat swapped?", r.ID, c)
				}
			}
		}
	}
	t.Logf("rivers %d, segments %d, VERTICES %d (budget 60000)", len(routes), segments, vertices)
	if vertices >= 60000 {
		t.Errorf("vertex budget blown: %d >= 60000", vertices)
	}

	// The intelligence is in the shared rivers. Rank by riparian count.
	sort.SliceStable(pts, func(i, j int) bool {
		return pts[i].Props["n_countries"].(int) > pts[j].Props["n_countries"].(int)
	})
	t.Logf("top rivers by riparian count:")
	for _, p := range pts[:min(20, len(pts))] {
		t.Logf("  %2d  %-22s %7.0f km  %s",
			p.Props["n_countries"].(int), p.Label, p.Props["length_km"].(float64),
			strings.Join(p.Props["riparian_countries"].([]string), ", "))
	}

	// Max per name: a name can be two rivers (Colorado), and the one with
	// the most riparians is the one the expectation is about.
	shared := map[string]int{}
	for _, p := range pts {
		name := p.Props["river"].(string)
		shared[name] = max(shared[name], p.Props["n_countries"].(int))
	}
	for _, name := range []string{"Danube", "Nile", "Mekong", "Congo", "Niger"} {
		n, ok := shared[name]
		if !ok {
			t.Errorf("%s missing from the layer", name)
			continue
		}
		if n < 3 {
			t.Errorf("%s: %d riparians; a shared river should have 3+", name, n)
		}
	}
	for _, p := range pts {
		if p.Props["n_countries"].(int) == 0 {
			t.Logf("no riparian derived: %s (%v) — sea outfall or an island?", p.Label, p.Props["length_km"])
		}
	}
}

func TestRiverInRing(t *testing.T) {
	square := []Coord{{0, 0}, {10, 0}, {10, 10}, {0, 10}, {0, 0}}
	if !inRing(square, 5, 5) {
		t.Error("centre should be inside")
	}
	if inRing(square, 15, 5) || inRing(square, 5, -1) {
		t.Error("outside points reported inside")
	}
	// A hole must exclude: a country with an enclave (South Africa/Lesotho).
	hole := []Coord{{4, 4}, {6, 4}, {6, 6}, {4, 6}, {4, 4}}
	countries := []riverCountry{{name: "outer", polys: []riverPolygon{
		{outer: square, holes: [][]Coord{hole}, minX: 0, minY: 0, maxX: 10, maxY: 10}}},
		{name: "enclave", polys: []riverPolygon{
			{outer: hole, minX: 4, minY: 4, maxX: 6, maxY: 6}}}}
	if ci := riverCountryAt(countries, 5, 5); ci != 1 {
		t.Errorf("point in the hole resolved to %d, want the enclave (1)", ci)
	}
	if ci := riverCountryAt(countries, 1, 1); ci != 0 {
		t.Errorf("point outside the hole resolved to %d, want outer (0)", ci)
	}
	if ci := riverCountryAt(countries, 50, 50); ci != -1 {
		t.Errorf("point in no country resolved to %d", ci)
	}
}

func TestRiverOpenPath(t *testing.T) {
	// Crosses the antimeridian once: two segments, no closing leg.
	line := []Coord{{170, 0}, {178, 1}, {-178, 2}, {-170, 3}}
	segs := openPath(line)
	if len(segs) != 2 || len(segs[0]) != 2 || len(segs[1]) != 2 {
		t.Fatalf("want two 2-vertex segments, got %v", segs)
	}
	if segs[1][1] != (Coord{-170, 3}) {
		t.Errorf("last vertex should be the line's end, not a closing point: %v", segs[1])
	}
	if got := openPath([]Coord{{0, 0}, {1, 1}, {2, 2}}); len(got) != 1 || len(got[0]) != 3 {
		t.Errorf("plain line should be one segment: %v", got)
	}
}

func TestRiverThinLine(t *testing.T) {
	// Ten vertices 1 km apart along the equator; at a 3 km tolerance the
	// ends survive and roughly every third interior vertex does.
	var line []Coord
	for i := 0; i < 10; i++ {
		line = append(line, Coord{float64(i) * 0.009, 0})
	}
	got := thinLine(line, 3)
	if got[0] != line[0] || got[len(got)-1] != line[9] {
		t.Errorf("ends not preserved: %v", got)
	}
	if len(got) >= len(line) || len(got) < 3 {
		t.Errorf("thinned to %d of %d vertices", len(got), len(line))
	}
}
