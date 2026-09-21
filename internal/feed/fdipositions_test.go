package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveFDIPositions pulls bilateral FDI stock positions for every CDIS
// participant the shared country table resolves and checks the structural
// guarantees every point and route must hold, plus logs which economies are
// most captive to a single foreign investor — the relationship this layer
// exists to show.
//
// liveOrSkip's own 120 s budget is nowhere near enough for a cold run, the
// same reason trade_partners' live test builds its own context: the country
// table alone can take a while to load, and looping every CDIS reporter over
// 8 workers is measured in minutes, not seconds.
func TestLiveFDIPositions(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	fp := NewFDIPositions()
	start := time.Now()
	pts, err := fp.Fetch(ctx)
	report(t, "fdi_positions", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the DIP query decoded to nothing, which is a shape change, not a quiet week")
	}

	routes, err := fp.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("no routes")
	}

	reporters := map[string]bool{}
	years := map[string]int{}
	withOutward := 0
	type captive struct {
		host, investor string
		pct            float64
	}
	var ranked []captive

	for _, p := range pts {
		iso3, _ := p.Props["iso3"].(string)
		if iso3 == "" {
			t.Errorf("%s: no iso3", p.ID)
			continue
		}
		if reporters[iso3] {
			t.Errorf("duplicate reporter %s", iso3)
		}
		reporters[iso3] = true

		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at null island", p.ID)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinates out of range %.4f,%.4f", p.ID, p.Lat, p.Lon)
		}

		// G001 is DIP's own World aggregate, the most common non-ISO3
		// counterpart code every reporter's response carries. If it ever
		// leaked through as a "resolved reporter" the length-3 filter in
		// CountryTable.Resolve would have to have broken.
		if iso3 == dipWorldCode {
			t.Errorf("the World aggregate was published as a reporter")
		}

		band, _ := p.Props["dependence_band"].(string)
		switch band {
		case "captive", "concentrated", "diversified":
		default:
			t.Errorf("%s: dependence_band %q", p.ID, band)
		}

		year, _ := p.Props["year"].(string)
		if len(year) != 4 {
			t.Errorf("%s: year %q", p.ID, year)
		}
		years[year]++

		investor, _ := p.Props["top_investor"].(string)
		pct, _ := p.Props["top_investor_share_pct"].(float64)
		if investor == "" {
			t.Errorf("%s: no top_investor", p.ID)
		}
		if pct <= 0 || pct > 100 {
			t.Errorf("%s: top_investor_share_pct %v", p.ID, pct)
		}
		// The band and the share it is derived from must agree — same
		// thresholds trade_partners' concentration_band checks, because
		// dependence_band is computed by the exact same tradeBand function.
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

		inwardUSD, _ := p.Props["inward_fdi_usd"].(int64)
		if inwardUSD <= 0 {
			t.Errorf("%s: inward_fdi_usd %v", p.ID, p.Props["inward_fdi_usd"])
		}
		// outward_fdi_usd is OPTIONAL — see fdipositions.go's header note on
		// asymmetric reporting. When present it must be positive, never a
		// placeholder zero for "not reported".
		if raw, ok := p.Props["outward_fdi_usd"]; ok {
			withOutward++
			if usd, ok := raw.(int64); !ok || usd <= 0 {
				t.Errorf("%s: outward_fdi_usd present but not positive: %v", p.ID, raw)
			}
		}

		country, _ := p.Props["country"].(string)
		ranked = append(ranked, captive{host: country, investor: investor, pct: pct})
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
		if to == dipWorldCode || from == dipWorldCode {
			t.Errorf("%s: the World aggregate leaked into a route endpoint", r.ID)
		}
		investor, _ := r.Props["investor"].(string)
		host, _ := r.Props["host"].(string)
		if investor == "" || host == "" {
			t.Errorf("%s: investor %q / host %q", r.ID, investor, host)
		}
		dir, _ := r.Props["direction"].(string)
		switch dir {
		case "inward":
			// Money flows partner -> reporter: "from" is the investor.
		case "outward":
			// Money flows reporter -> partner: "from" is the investor.
		default:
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

	aggDropped, rowsDropped := fp.Stats()
	if aggDropped == 0 {
		t.Error("no aggregate codes were dropped — the aggregate filter did not run against anything")
	}

	sort.Slice(ranked, func(i, j int) bool { return ranked[i].pct > ranked[j].pct })
	t.Logf("%d reporters, %d routes, %d with outward data, years seen %v",
		len(pts), len(routes), withOutward, years)
	t.Logf("aggregate counterpart codes dropped: %d distinct, %d rows", aggDropped, rowsDropped)
	t.Logf("5 most FDI-captive economies:")
	for _, c := range ranked[:min(5, len(ranked))] {
		t.Logf("  %5.1f%%  %s <- %s", c.pct, c.host, c.investor)
	}
}
