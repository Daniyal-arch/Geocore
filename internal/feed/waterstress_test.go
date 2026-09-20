package feed

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestLiveWaterStress probes the real Resource Watch Carto table.
//
// The checks are the failures this source can actually have. The vertex
// budget is the one that matters most: over it, the globe stalls. The rest
// catch the layer looking populated while the intelligence has gone: a
// category below the cut-off slipping in, a basin with no outline, a name
// still wearing its Python brackets, a centre at 0,0, the provenance string
// altered.
//
// liveOrSkip's 120 s context is the gate only; the download is four seconds
// but a cold poll that has to coarsen twice is three of them, so a longer
// context is built here. A second run reads ./cache and is instant.
func TestLiveWaterStress(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	w := NewWaterStress()
	start := time.Now()
	pts, err := w.Fetch(ctx)
	report(t, "water_stress", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Millisecond))
	if len(pts) < 2000 {
		t.Fatalf("only %d basins; the table has 2,256 at bws_cat >= 3", len(pts))
	}

	routes, err := w.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) != len(pts) {
		t.Errorf("%d routes for %d points; every basin should have an outline", len(routes), len(pts))
	}

	var (
		byCat   = map[string]int{}
		ids     = map[string]bool{}
		bracket int
	)
	for _, p := range pts {
		if p.Label == "" {
			t.Errorf("%s: empty label", p.ID)
		}
		// Brackets or a quote at either end mean the Python-list wrapper
		// survived. An apostrophe INSIDE is fine: Ob', Kal'mius, Qu'Appelle
		// and 29 others are spelt that way.
		if strings.ContainsAny(p.Label, "[]") || strings.HasPrefix(p.Label, "'") ||
			strings.HasSuffix(p.Label, "'") || strings.HasPrefix(p.Label, "\"") {
			bracket++
		}
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: centre out of range %v,%v", p.ID, p.Lat, p.Lon)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: centre at 0,0", p.ID)
		}
		cat, ok := p.Props["bws_cat"].(int)
		if !ok {
			t.Errorf("%s: bws_cat missing or not an int: %v", p.ID, p.Props["bws_cat"])
			continue
		}
		if cat < waterStressMinCat {
			t.Errorf("%s: bws_cat %d is below the cut-off %d", p.ID, cat, waterStressMinCat)
		}
		label, _ := p.Props["bws_label"].(string)
		if label == "" {
			t.Errorf("%s: bws_label missing", p.ID)
		}
		byCat[label]++
		if p.Props["precision"] != waterStressPrecision {
			t.Errorf("%s: precision prop missing or altered: %v", p.ID, p.Props["precision"])
		}
		if p.Props["source"] != waterStressProvenance {
			t.Errorf("%s: source prop missing or altered: %v", p.ID, p.Props["source"])
		}
		if _, ok := p.Props["pfaf_id"].(int); !ok {
			t.Errorf("%s: pfaf_id missing", p.ID)
		}
		if _, ok := p.Props["bws_score"].(float64); !ok {
			t.Errorf("%s: bws_score missing", p.ID)
		}
	}
	if bracket > 0 {
		t.Errorf("%d labels still carry Python list brackets or quotes", bracket)
	}

	// Both categories must be present. Only one means the WHERE changed or
	// the upstream re-binned.
	for _, want := range []string{"High (40-80%)", "Extremely High (>80%)"} {
		if byCat[want] == 0 {
			t.Errorf("no basins labelled %q", want)
		}
	}
	cats := make([]string, 0, len(byCat))
	for c := range byCat {
		cats = append(cats, c)
	}
	sort.Strings(cats)
	for _, c := range cats {
		t.Logf("%-24s %5d basins", c, byCat[c])
	}

	// THE VERTEX BUDGET. Counted from what is actually published, not from
	// the cache file's own claim, so a closedRing that started adding points
	// would be caught here.
	var (
		verts    int
		segments int
		maxVerts int
		maxID    string
	)
	for _, r := range routes {
		if len(r.Segments) == 0 {
			t.Errorf("%s: route with no segments", r.ID)
		}
		n := 0
		for _, s := range r.Segments {
			if len(s) < 2 {
				t.Errorf("%s: segment with %d points", r.ID, len(s))
			}
			n += len(s)
			segments++
			for _, c := range s {
				if c[0] < -180 || c[0] > 180 || c[1] < -90 || c[1] > 90 {
					t.Errorf("%s: vertex out of range %v", r.ID, c)
					break
				}
			}
		}
		verts += n
		if n > maxVerts {
			maxVerts, maxID = n, r.ID+" "+r.Label
		}
	}
	t.Logf("%d routes, %d segments, %d vertices (budget %d); largest %s with %d",
		len(routes), segments, verts, waterStressVertexBudget, maxID, maxVerts)
	if verts >= waterStressVertexBudget {
		t.Errorf("%d vertices, budget is %d", verts, waterStressVertexBudget)
	}
	if verts < 20000 {
		t.Errorf("only %d vertices; the guard has over-coarsened (46,971 measured at 0.05°)", verts)
	}

	// The four sub-100 km² basins whose simplified geometry is NULL upstream
	// must still arrive, via the COALESCE. Cayman Islands is the one anybody
	// would notice missing.
	for _, id := range []string{"bws-762040", "bws-454090", "bws-151505", "bws-155817"} {
		if !ids[id] {
			t.Errorf("%s missing: the COALESCE(ST_Simplify, the_geom) fallback is not working", id)
		}
	}

	// Examples: the first few Extremely High basins with a recognisable name,
	// so a reader of the log can sanity-check them against a map.
	shown := 0
	for _, p := range pts {
		if p.Props["bws_cat"] != 4 || shown >= 8 {
			continue
		}
		major, _ := p.Props["major_basin"].(string)
		t.Logf("example: %s %-32s %-40s %.1f,%.1f score %v",
			p.ID, p.Label, major, p.Lat, p.Lon, p.Props["bws_score"])
		shown++
	}
	for _, want := range []string{"Cayman Islands", "Delta"} {
		for _, p := range pts {
			if p.Label == want {
				t.Logf("example: %s %s (%s) %.2f,%.2f %v", p.ID, p.Label, p.Props["major_basin"], p.Lat, p.Lon, p.Props["bws_label"])
			}
		}
	}
}

// TestWaterStressName covers the Python-list wrapper the table puts around
// its names, including the comma-inside-a-name and apostrophe cases that a
// naive split gets wrong.
func TestWaterStressName(t *testing.T) {
	cases := map[string]string{
		"['Wadi El Naqa']":                         "Wadi El Naqa",
		"['Africa, Red Sea - Gulf of Aden Coast']": "Africa, Red Sea - Gulf of Aden Coast",
		"['Souss - Massa', 'Sahara']":              "Souss - Massa / Sahara",
		"[\"Côte d'Ivoire\"]":                      "Côte d'Ivoire",
		"[\"Côte d'Ivoire\", 'Sassandra']":         "Côte d'Ivoire / Sassandra",
		"":                                         "",
		"[]":                                       "",
		"Plain":                                    "Plain",
	}
	for in, want := range cases {
		if got := waterStressName(in); got != want {
			t.Errorf("waterStressName(%q) = %q, want %q", in, got, want)
		}
	}
}
