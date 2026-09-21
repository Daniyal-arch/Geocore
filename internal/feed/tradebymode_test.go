package feed

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestLiveTradeByMode exercises the real Census International Trade API.
//
// It is gated on TWO things, not one: liveOrSkip's usual GEOCORE_LIVE opt-in,
// AND a real CENSUS_API_KEY — because unlike most of this package's live
// tests, this one cannot fall back to "run against a keyless preview and
// hope." Every data query this file issues answers HTTP 200 with an HTML
// "Missing Key" page when the key is absent or wrong (confirmed live while
// writing tradebymode.go), and that page decodes as neither valid JSON nor
// a useful error — so running this test without a real key would not
// produce a meaningful skip, it would produce a confusing decode failure.
// CENSUS_API_KEY is free (https://api.census.gov/data/key_signup.html) and
// will not exist in most test environments, so this skips cleanly rather
// than failing when it is absent.
//
// What a pass actually confirms, beyond "it returned points": that
// COMM_LVL=HS0 really does mean "total across all commodities" (the one
// piece of the query shape tradebymode.go's header note says could NOT be
// confirmed without a key), that omitting CTY_CODE from `get=` really does
// collapse to one national total row while including it really does break
// out one row per partner, and that AIR_VAL_YR/VES_VAL_YR really are
// present and non-degenerate on both exports/hs and imports/hs.
func TestLiveTradeByMode(t *testing.T) {
	liveOrSkip(t)
	key := os.Getenv("CENSUS_API_KEY")
	if key == "" {
		t.Skip("set CENSUS_API_KEY to probe the real Census International Trade API " +
			"(free: https://api.census.gov/data/key_signup.html) — this test cannot " +
			"produce a meaningful result without one, see the comment above")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	src := NewTradeByMode(key)
	if src == nil {
		t.Fatal("NewTradeByMode returned nil with a non-empty key")
	}
	tbm := src.(*TradeByMode)

	start := time.Now()
	pts, err := tbm.Fetch(ctx)
	report(t, "trade_by_mode", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))

	if len(pts) != 1 {
		t.Fatalf("got %d points, want exactly 1 (USA) — see header note on this source having no "+
			"reporter dimension", len(pts))
	}
	p := pts[0]

	if iso3, _ := p.Props["iso3"].(string); iso3 != "USA" {
		t.Errorf("iso3 = %v, want USA", p.Props["iso3"])
	}
	if p.Lat == 0 && p.Lon == 0 {
		t.Errorf("USA point placed at null island")
	}

	airExport, ok1 := p.Props["air_export_usd"].(int64)
	seaExport, ok2 := p.Props["sea_export_usd"].(int64)
	if !ok1 || !ok2 {
		t.Fatalf("air_export_usd/sea_export_usd missing or wrong type: %v / %v", p.Props["air_export_usd"], p.Props["sea_export_usd"])
	}
	// Real US annual air-plus-vessel export value has been well into the
	// hundreds of billions for decades on EACH side; a few billion would
	// mean the year-to-date convention was misread (a single month, not a
	// year) despite the tbmSanityFloorUSD check on the total.
	if airExport < 1_000_000_000 {
		t.Errorf("air_export_usd = %d — implausibly small for a full year", airExport)
	}
	if seaExport < 1_000_000_000 {
		t.Errorf("sea_export_usd = %d — implausibly small for a full year", seaExport)
	}

	sharePct, ok := p.Props["air_share_pct"].(float64)
	if !ok {
		t.Fatalf("air_share_pct missing or wrong type: %v", p.Props["air_share_pct"])
	}
	if sharePct <= 0 || sharePct >= 100 {
		t.Errorf("air_share_pct = %v, want strictly between 0 and 100 (US trade is genuinely mixed-mode)", sharePct)
	}

	total := airExport + seaExport
	wantShare := govRound(float64(airExport) / float64(total) * 100)
	if d := sharePct - wantShare; d > 0.01 || d < -0.01 {
		t.Errorf("air_share_pct = %v, recomputed from air/sea = %v — arithmetic drifted", sharePct, wantShare)
	}

	if year, _ := p.Props["year"].(string); year == "" {
		t.Errorf("year missing")
	} else {
		t.Logf("year = %s", year)
	}
	if src, _ := p.Props["source"].(string); src == "" {
		t.Errorf("source missing")
	}
	if cov, _ := p.Props["coverage"].(string); cov == "" {
		t.Errorf("coverage note missing — this is the honesty label, it must always be present")
	}

	routes, err := tbm.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	routesBuilt, partnersDropped := tbm.Stats()
	t.Logf("%d routes built, %d candidate partners dropped (unresolved country or no airport)",
		routesBuilt, partnersDropped)

	if len(routes) == 0 {
		t.Errorf("no air-mode routes at all — either the partner breakdown query or the airport " +
			"hub lookup broke")
	}
	if len(routes) > 10 {
		t.Errorf("%d routes, want at most 10 (top-N by air value)", len(routes))
	}

	prevValue := int64(1) << 62
	for _, r := range routes {
		if len(r.Segments) != 1 || len(r.Segments[0]) != 2 {
			t.Errorf("%s: route has %d segments, want one of two points", r.ID, len(r.Segments))
			continue
		}
		from := r.Segments[0][0]
		to := r.Segments[0][1]
		if from[0] == 0 && from[1] == 0 {
			t.Errorf("%s: from-airport at null island", r.ID)
		}
		if to[0] == 0 && to[1] == 0 {
			t.Errorf("%s: to-airport at null island", r.ID)
		}
		if r.Props["from"] != "USA" {
			t.Errorf("%s: from = %v, want USA", r.ID, r.Props["from"])
		}
		if fa, _ := r.Props["from_airport"].(string); fa == "" {
			t.Errorf("%s: from_airport missing", r.ID)
		}
		if ta, _ := r.Props["to_airport"].(string); ta == "" {
			t.Errorf("%s: to_airport missing", r.ID)
		}
		wantPrecision := "major-airport great circle — an approximation of the trade lane, not a real flight corridor"
		if prec, _ := r.Props["precision"].(string); prec != wantPrecision {
			t.Errorf("%s: precision = %q, want %q", r.ID, prec, wantPrecision)
		}
		value, ok := r.Props["air_value_usd"].(int64)
		if !ok {
			t.Errorf("%s: air_value_usd missing or wrong type: %v", r.ID, r.Props["air_value_usd"])
			continue
		}
		if value > prevValue {
			t.Errorf("%s: air_value_usd %d out of order after %d — routes must be ranked descending", r.ID, value, prevValue)
		}
		prevValue = value
		t.Logf("  %s  %v -> %v  $%.2fbn  %v -> %v",
			r.ID, r.Props["from"], r.Props["to"], float64(value)/1e9, r.Props["from_airport"], r.Props["to_airport"])
	}
}
