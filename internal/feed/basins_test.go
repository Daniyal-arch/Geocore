package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveTransboundaryBasins probes the TFDD GitHub Pages copy of the 2018
// basin release.
//
// The checks are the failures this source can actually have. The vertex
// budget is the one that matters most: over it, the globe stalls. The rest
// catch the layer looking populated while the joins have gone quiet: every
// basin with no riparians means the BCU file moved or its BCODE column was
// renamed; the Danube with no treaties means the CSV did. Filenames are
// dated, so an upstream refresh is a 404 here, not a silent change.
//
// COLD START DOWNLOADS 8 MB. GitHub Pages is quick about it, but liveOrSkip's
// 120 s context is the gate only and a longer one is built here. A second
// run is served from ./cache and takes milliseconds.
func TestLiveTransboundaryBasins(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	b := NewTransboundaryBasins()
	start := time.Now()
	pts, err := b.Fetch(ctx)
	report(t, "transboundary_basins", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Millisecond))
	if len(pts) < 300 {
		t.Fatalf("only %d basins; the 2018 file has 310", len(pts))
	}

	routes, err := b.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) < 300 {
		t.Fatalf("only %d outlines for %d basins", len(routes), len(pts))
	}

	var vertices, segments int
	for _, r := range routes {
		if len(r.Segments) == 0 {
			t.Errorf("%s: outline with no segments", r.ID)
		}
		for _, s := range r.Segments {
			segments++
			vertices += len(s)
			if len(s) < 2 {
				t.Errorf("%s: segment of %d vertices", r.ID, len(s))
			}
			for _, c := range s {
				if c[0] < -180 || c[0] > 180 || c[1] < -90 || c[1] > 90 {
					t.Errorf("%s: vertex out of range %v", r.ID, c)
					break
				}
			}
		}
	}
	t.Logf("%d basins, %d outlines, %d segments, %d vertices (budget %d)",
		len(pts), len(routes), segments, vertices, basinsVertexBudget)
	if vertices >= basinsVertexBudget {
		t.Errorf("%d vertices is over the %d budget", vertices, basinsVertexBudget)
	}
	if vertices < 5000 {
		t.Errorf("%d vertices is far under budget; the guard has over-coarsened", vertices)
	}

	var (
		ids          = map[string]bool{}
		noCountries  int
		withTreaties int
		byName       = map[string]Point{}
	)
	for _, p := range pts {
		if p.Label == "" {
			t.Errorf("%s: empty label", p.ID)
		}
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		byName[p.Label] = p
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: centre out of range %v,%v", p.ID, p.Lat, p.Lon)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: centre at 0,0", p.ID)
		}
		if p.Props["precision"] != basinsPrecision {
			t.Errorf("%s: precision prop missing or altered: %v", p.ID, p.Props["precision"])
		}
		if p.Props["source"] != basinsProvenance {
			t.Errorf("%s: provenance missing or altered: %v", p.ID, p.Props["source"])
		}
		n, ok := p.Props["n_countries"].(int)
		if !ok {
			t.Errorf("%s: n_countries missing", p.ID)
		}
		if n == 0 {
			noCountries++
		}
		if n < 2 && n != 0 {
			t.Errorf("%s: %d riparian for an international basin", p.ID, n)
		}
		if tr, _ := p.Props["treaties"].(int); tr > 0 {
			withTreaties++
		}
		if a, _ := p.Props["area_km2"].(float64); a <= 0 {
			t.Errorf("%s: area_km2 %v", p.ID, a)
		}
	}
	// The BCU join is what makes this layer more than an outline. Every
	// basin has at least two units by definition; more than a handful with
	// none means the join failed, not that the data changed.
	if noCountries > 5 {
		t.Errorf("%d basins have no riparian countries; the BCU join has failed", noCountries)
	}
	t.Logf("%d basins with at least one treaty on record", withTreaties)
	if withTreaties < 100 {
		t.Errorf("only %d basins with treaties; the 2018 CSV gives 130+", withTreaties)
	}

	sort.Slice(pts, func(i, j int) bool {
		return pts[i].Props["n_countries"].(int) > pts[j].Props["n_countries"].(int)
	})
	for _, p := range pts[:8] {
		t.Logf("  %-28s %2d riparians, %3d treaties, %9.0f km2 — %s",
			p.Label, p.Props["n_countries"], p.Props["treaties"], p.Props["area_km2"],
			p.Props["riparian_countries"])
	}

	for name, min := range map[string]int{"Danube": 15, "Nile": 10, "Niger": 9, "Congo/Zaire": 9} {
		p, ok := byName[name]
		if !ok {
			t.Errorf("%s missing", name)
			continue
		}
		if n, _ := p.Props["n_countries"].(int); n < min {
			t.Errorf("%s: %d riparians, expected at least %d", name, n, min)
		}
	}
	if d := byName["Danube"]; d.Props != nil {
		if tr, _ := d.Props["treaties"].(int); tr < 20 {
			t.Errorf("Danube: %d treaties, the 2018 CSV has 46", tr)
		}
	}
}
