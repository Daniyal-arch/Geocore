package feed

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLiveSovereignDebt pulls the real World Bank indicators and places the
// result.
//
// The shared liveOrSkip budget is two minutes and a COLD run needs more: the
// five downloads take half a minute between them, and every country the
// shared table has not met costs a Nominatim second. liveOrSkip is still
// called, for the GEOCORE_LIVE gate; the deadline is replaced.
//
// The assertions are the failures that would otherwise be silent: an
// aggregate drawn as a country, a share that cannot be, Georgia in the
// United States.
func TestLiveSovereignDebt(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewSovereignDebt().Fetch(ctx)
	report(t, "sovereign_debt", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the indicators decoded to nothing, which is a shape change, not a quiet day")
	}

	// The lending and regional groupings IDS itself publishes totals for, as
	// seen in the creditor tables; independent of the country-list filter the
	// feed uses, so a list that stopped marking them would be caught here.
	idsAggregates := map[string]bool{
		"EAP": true, "ECA": true, "IDA": true, "IDX": true, "LAC": true, "LDC": true,
		"LIC": true, "LMC": true, "LMY": true, "MIC": true, "MNA": true, "SAS": true,
		"SSA": true, "UMC": true, "WLD": true, "AFE": true, "AFW": true, "ARB": true,
		"HPC": true, "IBD": true, "IBT": true, "SST": true, "FCS": true, "PRE": true,
	}
	bands := map[string]int{}
	ids := map[string]bool{}
	latestYear := ""
	type ranked struct {
		label string
		v     float64
	}
	var byStress []ranked

	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at null island", p.Label)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinates out of range %.4f,%.4f", p.Label, p.Lat, p.Lon)
		}
		if p.Props["precision"] != "country" {
			t.Errorf("%s: precision %v, want country", p.Label, p.Props["precision"])
		}

		iso, _ := p.Props["iso3"].(string)
		country, _ := p.Props["country"].(string)
		if iso == "" || country == "" {
			t.Errorf("%s: iso3 %q country %q", p.ID, iso, country)
		}
		if idsAggregates[iso] || strings.Contains(country, "income") ||
			strings.Contains(country, "&") || strings.Contains(country, "excluding") ||
			strings.Contains(country, "IDA") || strings.Contains(country, "World") ||
			strings.Contains(country, "dividend") || strings.Contains(country, "countries") {
			t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
		}
		if strings.Contains(country, ",") {
			t.Errorf("%s: statistical qualifier survived into the name: %q", p.ID, country)
		}

		ratio, ok := p.Props["debt_service_pct_exports"].(float64)
		if !ok || ratio < 0 || ratio > 500 {
			t.Errorf("%s: service ratio %v", p.ID, p.Props["debt_service_pct_exports"])
		}
		band, _ := p.Props["debt_stress"].(string)
		switch band {
		case "low", "elevated", "high", "critical":
			bands[band]++
		default:
			t.Errorf("%s: band %q", p.ID, band)
		}
		year, _ := p.Props["year"].(string)
		if len(year) != 4 {
			t.Errorf("%s: year %q", p.ID, year)
		}
		if year > latestYear {
			latestYear = year
		}
		series, ok := p.Props["series"].(map[string]float64)
		if !ok || len(series) == 0 {
			t.Errorf("%s: no series", p.ID)
		} else if _, ok := series[year]; !ok {
			t.Errorf("%s: year %s not in its own series", p.ID, year)
		}
		if _, ok := p.Props["series_unit"].(string); !ok {
			t.Errorf("%s: no series_unit", p.ID)
		}

		// Shares are of the total external stock, and the three classes are
		// a subset of it, so each is within [0, 100] and together they do not
		// exceed it (a rounding hair over is not a leak).
		sum := 0.0
		for _, key := range []string{"bilateral_share", "multilateral_share", "bond_share"} {
			if v, ok := p.Props[key].(float64); ok {
				if v < 0 || v > 100 {
					t.Errorf("%s: %s %.1f", p.ID, key, v)
				}
				sum += v
			}
		}
		if sum > 100.5 {
			t.Errorf("%s: creditor shares sum to %.1f%% of the total stock", p.ID, sum)
		}
		if v, ok := p.Props["debt_stock_usd"].(float64); ok && v <= 0 {
			t.Errorf("%s: stock %v", p.ID, v)
		}

		// The two placements the shared table gets wrong for other feeds.
		switch iso {
		case "GEO":
			if p.Lon < 40 || p.Lon > 47 || p.Lat < 41 || p.Lat > 44 {
				t.Errorf("Georgia placed at %.4f,%.4f — that is the US state", p.Lat, p.Lon)
			}
		case "COG":
			if p.Lon < 11 || p.Lon > 19 || p.Lat < -5.1 || p.Lat > 3.8 {
				t.Errorf("Republic of the Congo placed at %.4f,%.4f — outside the country", p.Lat, p.Lon)
			}
		}

		byStress = append(byStress, ranked{p.Label, ratio})
	}

	// IDS is published about a year in arrears; a latest year older than that
	// means the date window or the endpoint has stopped moving.
	if want := time.Now().UTC().Year() - 2; latestYear < strconv.Itoa(want) {
		t.Errorf("latest year %s, want at least %d", latestYear, want)
	}

	sort.Slice(byStress, func(i, j int) bool { return byStress[i].v > byStress[j].v })
	t.Logf("%d countries placed; latest year %s; bands %v", len(pts), latestYear, bands)
	t.Logf("top 5 by debt service / exports:")
	for _, r := range byStress[:min(5, len(byStress))] {
		t.Logf("  %5.1f%%  %s", r.v, r.label)
	}
	for _, p := range pts {
		if iso, _ := p.Props["iso3"].(string); iso == "PAK" || iso == "GEO" || iso == "COG" {
			t.Logf("  %s at %.3f,%.3f  bilateral %v  multilateral %v  bonds %v  gni %v",
				p.Label, p.Lat, p.Lon, p.Props["bilateral_share"], p.Props["multilateral_share"],
				p.Props["bond_share"], p.Props["debt_pct_gni"])
		}
	}
}
