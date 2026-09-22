package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveGridInterconnectors probes the pinned v0.3 PyPSA-Eur Zenodo record.
//
// COLD START DOWNLOADS ~16-20 MB (lines.csv dominates). liveOrSkip's 120 s
// context is the gate only; a longer one is built here for the cold path,
// same as basins.go's live test. A second run is served from ./cache.
//
// THE CHECK THAT MATTERS MOST: at least one DC link this test can identify by
// hand as a real, named, cross-border HVDC cable — proof the country join
// and the WKT reconstruction both worked, not just that SOME rows survived.
// NordLink (Germany-Norway, 525 kV, 1400 MW) and IFA1 (France-UK, 270 kV,
// 2000 MW) are checked because their (country pair, voltage, capacity)
// fingerprint is unique in the dataset — see the "NO NAME FIELD ANYWHERE"
// note in gridinterconnectors.go for the links whose fingerprint is NOT
// unique (GB-FR at 320 kV/1000 MW: IFA2 and ElecLink, indistinguishable by
// rating alone) and are deliberately not asserted on here for that reason.
func TestLiveGridInterconnectors(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	g := NewGridInterconnectors()
	start := time.Now()
	pts, err := g.Fetch(ctx)
	report(t, "grid_interconnectors", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Millisecond))
	if len(pts) < 150 {
		t.Fatalf("only %d cross-border records; expected roughly 200 AC + 29 DC", len(pts))
	}

	routes, err := g.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) != len(pts) {
		t.Errorf("every record needs a route: %d points, %d routes", len(pts), len(routes))
	}

	var vertices, segments int
	for _, r := range routes {
		if len(r.Segments) == 0 {
			t.Errorf("%s: route with no segments", r.ID)
			continue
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
	t.Logf("%d records, %d segments, %d vertices (budget %d)", len(routes), segments, vertices, gridVertexBudget)
	if vertices >= gridVertexBudget {
		t.Errorf("%d vertices is at/over the %d budget", vertices, gridVertexBudget)
	}

	type dcExample struct {
		from, to string
		voltage  float64
		capacity float64
		id       string
	}
	var acCount, dcCount int
	var dcExamples []dcExample
	ids := map[string]bool{}

	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if p.Label == "" {
			t.Errorf("%s: empty label", p.ID)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: midpoint out of range %v,%v", p.ID, p.Lat, p.Lon)
		}
		from, _ := p.Props["from"].(string)
		to, _ := p.Props["to"].(string)
		if len(from) != 3 || len(to) != 3 {
			t.Errorf("%s: from/to should be ISO3, got %q/%q", p.ID, from, to)
		}
		if from == to {
			t.Errorf("%s: from == to (%s) — not actually cross-border", p.ID, from)
		}
		if p.Props["precision"] != gridPrecision {
			t.Errorf("%s: precision prop missing or altered", p.ID)
		}
		if p.Props["source"] != gridProvenance {
			t.Errorf("%s: source prop missing or altered", p.ID)
		}

		switch p.Props["kind"] {
		case "AC":
			acCount++
			if _, ok := p.Props["circuits"]; !ok {
				t.Errorf("%s: AC record missing circuits", p.ID)
			}
			if _, ok := p.Props["capacity_mw"]; ok {
				t.Errorf("%s: AC record should not carry capacity_mw — the source has no MW rating for AC lines", p.ID)
			}
		case "DC":
			dcCount++
			cap, ok := p.Props["capacity_mw"].(float64)
			if !ok || cap <= 0 {
				t.Errorf("%s: DC record missing capacity_mw", p.ID)
			}
			v, _ := p.Props["voltage_kv"].(float64)
			dcExamples = append(dcExamples, dcExample{from: from, to: to, voltage: v, capacity: cap, id: p.ID})
		default:
			t.Errorf("%s: unexpected kind %v", p.ID, p.Props["kind"])
		}
	}

	t.Logf("%d AC cross-border lines, %d DC cross-border links", acCount, dcCount)
	if acCount < 100 {
		t.Errorf("only %d AC cross-border lines; the v0.3 file has ~200", acCount)
	}
	if dcCount < 20 {
		t.Errorf("only %d DC cross-border links; the v0.3 file has ~29 of 37 total", dcCount)
	}

	sort.Slice(dcExamples, func(i, j int) bool { return dcExamples[i].id < dcExamples[j].id })
	t.Logf("DC link examples (country pair, voltage, capacity):")
	for _, e := range dcExamples {
		t.Logf("  %s-%s  %5.0f kV  %5.0f MW  %s", e.from, e.to, e.voltage, e.capacity, e.id)
	}

	// hasFingerprint reports whether some DC link connects the two given
	// countries (in either bus order) at roughly the given voltage/capacity —
	// the identification method documented in gridinterconnectors.go, applied
	// here only to the two links whose fingerprint is unique in the dataset.
	hasFingerprint := func(a, b string, voltage, capacity float64) bool {
		for _, e := range dcExamples {
			pairMatch := (e.from == a && e.to == b) || (e.from == b && e.to == a)
			if pairMatch && near(e.voltage, voltage, 5) && near(e.capacity, capacity, 5) {
				return true
			}
		}
		return false
	}

	if !hasFingerprint("DEU", "NOR", 525, 1400) {
		t.Errorf("NordLink (Germany-Norway, 525 kV, 1400 MW) not found among %d DC links", dcCount)
	}
	if !hasFingerprint("GBR", "FRA", 270, 2000) {
		t.Errorf("IFA1 (France-UK, 270 kV, 2000 MW) not found among %d DC links", dcCount)
	}
}

func near(got, want, tol float64) bool {
	d := got - want
	if d < 0 {
		d = -d
	}
	return d <= tol
}
