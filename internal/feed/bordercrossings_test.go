package feed

import (
	"context"
	"testing"
	"time"
)

// TestLiveBorderCrossings probes the real Overpass network — a heavy,
// unbounded query on a shared community server, so a long private context
// and both hosts' documented retry behaviour are exercised for real.
func TestLiveBorderCrossings(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewBorderCrossings().Fetch(ctx)
	report(t, "border_crossings", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))

	if len(pts) < 3000 {
		t.Fatalf("only %d crossings; expected several thousand worldwide", len(pts))
	}

	byBand := map[string]int{}
	ids := map[string]bool{}
	named := 0
	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinate out of range %v,%v", p.ID, p.Lat, p.Lon)
		}
		if p.Props["source"] != "OpenStreetMap contributors, ODbL" {
			t.Errorf("%s: source prop missing or altered", p.ID)
		}
		band, _ := p.Props["access_band"].(string)
		switch band {
		case "24h", "restricted", "open":
		default:
			t.Errorf("%s: unexpected access_band %q", p.ID, band)
		}
		byBand[band]++
		if _, ok := p.Props["name"]; ok {
			named++
		}
	}
	t.Logf("total: %d, named: %d, by band: %v", len(pts), named, byBand)

	for _, p := range pts[:min(5, len(pts))] {
		t.Logf("example: %s  %.4f,%.4f  %q  band=%v country=%v",
			p.ID, p.Lat, p.Lon, p.Label, p.Props["access_band"], p.Props["country"])
	}
}
