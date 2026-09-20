package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveTradePartners pulls bilateral trade for every reporter the shared
// country table knows and checks the two relationships this layer exists to
// show: Canada's export dependence on the United States, and Mongolia's on
// China — plus the structural guarantees every route and point must hold.
//
// liveOrSkip's own 120 s budget is nowhere near enough for a cold run —
// ~215 reporters at ~5-6 s each over 8 workers is two to three minutes
// before the country table has even finished loading — so its context is
// used only for the GEOCORE_LIVE gate and discarded in favour of one with
// real headroom.
func TestLiveTradePartners(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	tp := NewTradePartners()
	start := time.Now()
	pts, err := tp.Fetch(ctx)
	report(t, "trade_partners", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the IMTS query decoded to nothing, which is a shape change, not a quiet week")
	}

	routes, err := tp.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("no routes")
	}

	byISO3 := map[string]map[string]any{}
	years := map[string]int{}
	type captive struct {
		reporter, partner string
		pct               float64
	}
	var ranked []captive

	for _, p := range pts {
		iso3, _ := p.Props["iso3"].(string)
		if iso3 == "" {
			t.Errorf("%s: no iso3", p.ID)
			continue
		}
		if _, dup := byISO3[iso3]; dup {
			t.Errorf("duplicate reporter %s", iso3)
		}
		byISO3[iso3] = p.Props

		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at null island", p.ID)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinates out of range %.4f,%.4f", p.ID, p.Lat, p.Lon)
		}

		// The World aggregate (G001) is by far the most common non-ISO3
		// counterpart code every reporter's response carries — if it ever
		// leaked through as a "resolved partner" the length-3 filter in
		// CountryTable.Resolve would have to have broken.
		if iso3 == "G001" || iso3 == tradeWorldCode {
			t.Errorf("the World aggregate was published as a reporter")
		}

		band, _ := p.Props["concentration_band"].(string)
		switch band {
		case "captive", "concentrated", "diversified":
		default:
			t.Errorf("%s: concentration_band %q", p.ID, band)
		}

		year, _ := p.Props["year"].(string)
		if len(year) != 4 {
			t.Errorf("%s: year %q", p.ID, year)
		}
		years[year]++

		partner, _ := p.Props["top_export_partner"].(string)
		pct, _ := p.Props["top_export_share_pct"].(float64)
		if partner == "" {
			t.Errorf("%s: no top_export_partner", p.ID)
		}
		if pct <= 0 || pct > 100 {
			t.Errorf("%s: top_export_share_pct %v", p.ID, pct)
		}
		// The band and the share it is derived from must agree.
		switch band {
		case "captive":
			if pct < 50 {
				t.Errorf("%s: captive band but share only %.1f%%", p.ID, pct)
			}
		case "concentrated":
			if pct < 30 || pct >= 50 {
				t.Errorf("%s: concentrated band but share %.1f%%", p.ID, pct)
			}
		case "diversified":
			if pct >= 30 {
				t.Errorf("%s: diversified band but share %.1f%%", p.ID, pct)
			}
		}

		exportsUSD, _ := p.Props["exports_usd"].(int64)
		importsUSD, _ := p.Props["imports_usd"].(int64)
		if exportsUSD <= 0 {
			t.Errorf("%s: exports_usd %v", p.ID, p.Props["exports_usd"])
		}
		if importsUSD <= 0 {
			t.Errorf("%s: imports_usd %v", p.ID, p.Props["imports_usd"])
		}

		reporter, _ := p.Props["reporter"].(string)
		ranked = append(ranked, captive{reporter: reporter, partner: partner, pct: pct})
	}

	fromCount, toCount := 0, 0
	for _, r := range routes {
		from, _ := r.Props["from"].(string)
		to, _ := r.Props["to"].(string)
		if from == "" {
			t.Errorf("%s: no from", r.ID)
		} else {
			fromCount++
		}
		if to == "" {
			t.Errorf("%s: no to", r.ID)
		} else {
			toCount++
		}
		if from == to {
			t.Errorf("%s: from and to are the same country", r.ID)
		}
		if to == "G001" || to == tradeWorldCode || from == "G001" {
			t.Errorf("%s: the World aggregate leaked into a route endpoint", r.ID)
		}
		dir, _ := r.Props["direction"].(string)
		if dir != "export" && dir != "import" {
			t.Errorf("%s: direction %q", r.ID, dir)
		}
		if usd, ok := r.Props["usd"].(int64); !ok || usd <= 0 {
			t.Errorf("%s: usd %v", r.ID, r.Props["usd"])
		}
		if len(r.Segments) != 1 || len(r.Segments[0]) != 2 {
			t.Errorf("%s: want one two-point segment, got %d segment(s)", r.ID, len(r.Segments))
		}
	}
	if fromCount != len(routes) || toCount != len(routes) {
		t.Errorf("every route needs both from and to: %d routes, %d with from, %d with to",
			len(routes), fromCount, toCount)
	}

	// The two relationships this layer exists to make visible.
	if can, ok := byISO3["CAN"]; !ok {
		t.Error("CAN not in the result")
	} else if got := can["top_export_partner"]; got != "United States" {
		t.Errorf("CAN top export partner = %v, want United States", got)
	}
	if mng, ok := byISO3["MNG"]; !ok {
		t.Error("MNG not in the result")
	} else if got := mng["top_export_partner"]; got != "China" {
		t.Errorf("MNG top export partner = %v, want China", got)
	}

	aggDropped, rowsDropped := tp.Stats()
	if aggDropped == 0 {
		t.Error("no aggregate codes were dropped — the aggregate filter did not run against anything")
	}

	sort.Slice(ranked, func(i, j int) bool { return ranked[i].pct > ranked[j].pct })
	t.Logf("%d reporters, %d routes, years seen %v", len(pts), len(routes), years)
	t.Logf("aggregate counterpart codes dropped: %d distinct, %d rows", aggDropped, rowsDropped)
	t.Logf("5 most captive:")
	for _, c := range ranked[:min(5, len(ranked))] {
		t.Logf("  %5.1f%%  %s -> %s", c.pct, c.reporter, c.partner)
	}
}
