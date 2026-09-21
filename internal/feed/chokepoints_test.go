package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveChokepoints probes both live IMF PortWatch ArcGIS services: the
// static 28-chokepoint profile table and the daily transit/trade-volume
// table. See chokepoints.go for how the daily endpoint's item id was
// re-discovered after the one in the original brief 404'd.
func TestLiveChokepoints(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	pts, err := NewChokepoints().Fetch(ctx)
	report(t, "chokepoints", pts, err)
	if err != nil {
		t.Fatalf("chokepoints: %v", err)
	}
	if len(pts) != 28 {
		t.Errorf("expected all 28 PortWatch chokepoints, got %d", len(pts))
	}

	byName := map[string]Point{}
	bands := map[string]int{}
	for _, p := range pts {
		name, _ := p.Props["chokepoint_name"].(string)
		if name == "" {
			t.Errorf("%s: empty chokepoint_name", p.ID)
			continue
		}
		byName[name] = p

		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinates out of range %v,%v", name, p.Lat, p.Lon)
		}
		if p.Props["precision"] != "chokepoint centroid, IMF PortWatch" {
			t.Errorf("%s: precision prop missing or altered: %v", name, p.Props["precision"])
		}
		if p.Props["source"] != "IMF PortWatch, AIS-derived" {
			t.Errorf("%s: source prop missing or altered: %v", name, p.Props["source"])
		}
		band, _ := p.Props["traffic_band"].(string)
		switch band {
		case "critical", "high", "moderate", "low":
			bands[band]++
		default:
			t.Errorf("%s: unexpected traffic_band %q", name, band)
		}
		// pct_of_global_trade is deliberately never set — see the trap
		// documented in chokepoints.go. Catch it coming back if the upstream
		// ever adds the field and this layer should start reading it.
		if _, has := p.Props["pct_of_global_trade"]; has {
			t.Logf("%s: pct_of_global_trade now present upstream — chokepoints.go should be updated to use it", name)
		}
	}
	t.Logf("traffic bands: %v", bands)

	// The three chokepoints the brief singles out — a mundane strait
	// silently absent here means the static/daily join broke for it.
	for _, want := range []string{"Suez Canal", "Panama Canal", "Strait of Hormuz"} {
		if _, ok := byName[want]; !ok {
			t.Errorf("%s missing from chokepoints layer", want)
		}
	}

	sort.Slice(pts, func(i, j int) bool {
		vi, _ := pts[i].Props["vessels_daily"].(int)
		vj, _ := pts[j].Props["vessels_daily"].(int)
		return vi > vj
	})
	t.Logf("28 chokepoints ranked by latest daily vessel count:")
	for _, p := range pts {
		name, _ := p.Props["chokepoint_name"].(string)
		v, hasV := p.Props["vessels_daily"].(int)
		date, _ := p.Props["date"].(string)
		band, _ := p.Props["traffic_band"].(string)
		tons, _ := p.Props["trade_volume_daily_tonnes"].(int)
		if !hasV {
			t.Logf("  %-22s NO DAILY ROW IN LOOKBACK WINDOW (band=%s)", name, band)
			continue
		}
		t.Logf("  %-22s %5d vessels/day  %10d t  [%s]  %s", name, v, tons, band, date)
	}
}
