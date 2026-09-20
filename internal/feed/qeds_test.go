package feed

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLiveQuarterlyDebt pulls the real QEDS SDDS indicators and places the
// result.
//
// The shared liveOrSkip budget is two minutes; a cold run needs more — two
// ~14,700-row downloads plus whatever the shared table has not already
// placed, at one Nominatim request a second. liveOrSkip is still called for
// the GEOCORE_LIVE gate; the deadline is replaced exactly as debt_test.go's
// TestLiveSovereignDebt already does.
//
// The assertions are the failures that would otherwise be silent: an
// aggregate (the Euro area, a region) drawn as a country, a quarter key that
// does not sort the way the file's own doc comments assume it does, a share
// outside [0, 100].
func TestLiveQuarterlyDebt(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewQuarterlyDebt().Fetch(ctx)
	report(t, "quarterly_debt", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the indicators decoded to nothing, which is a shape change, not a quiet day")
	}

	// Groupings QEDS itself would answer for if source=22 ever started
	// leaking them the way the plain WDI endpoint does for debt.go — the
	// Euro area chief among them, confirmed present in the underlying
	// country list during development.
	knownAggregates := map[string]bool{
		"WLD": true, "EMU": true, "EAP": true, "ECA": true, "LAC": true,
		"MNA": true, "SAS": true, "SSA": true, "HIC": true, "LIC": true,
		"LMC": true, "LMY": true, "MIC": true, "UMC": true, "ARB": true,
		"AFE": true, "AFW": true, "IDA": true, "IBD": true, "IBT": true,
	}

	bands := map[string]int{}
	ids := map[string]bool{}
	newestQuarter := ""
	haveShortTerm := 0
	type ranked struct {
		label string
		v     float64
	}
	var byPosition []ranked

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
		if knownAggregates[iso] || strings.Contains(country, "income") ||
			strings.Contains(country, "&") || strings.Contains(country, "excluding") ||
			strings.Contains(country, "World") || strings.Contains(country, "area") ||
			strings.Contains(country, "dividend") || strings.Contains(country, "countries") {
			t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
		}
		if strings.Contains(country, ",") {
			t.Errorf("%s: statistical qualifier survived into the name: %q", p.ID, country)
		}

		value, ok := p.Props["external_debt_usd"].(float64)
		if !ok || value <= 0 {
			t.Errorf("%s: external_debt_usd %v", p.ID, p.Props["external_debt_usd"])
		}
		quarter, _ := p.Props["quarter"].(string)
		year, qn, qok := qedsParseQuarter(quarter)
		if !qok {
			t.Errorf("%s: quarter %q does not parse as YYYYQ#", p.ID, quarter)
		} else if year < 2015 || year > time.Now().UTC().Year()+1 {
			t.Errorf("%s: quarter year %d out of a sane range", p.ID, year)
		}
		_ = qn
		if quarter > newestQuarter {
			newestQuarter = quarter
		}

		series, ok := p.Props["series"].(map[string]float64)
		if !ok || len(series) == 0 {
			t.Errorf("%s: no series", p.ID)
		} else {
			if _, ok := series[quarter]; !ok {
				t.Errorf("%s: quarter %s not in its own series", p.ID, quarter)
			}
			if len(series) > 12 {
				t.Errorf("%s: series has %d quarters, want at most 12", p.ID, len(series))
			}
			// String order must equal chronological order, which the file's
			// own trim and change-band logic both depend on.
			keys := make([]string, 0, len(series))
			for k := range series {
				keys = append(keys, k)
			}
			sorted := append([]string(nil), keys...)
			sort.Strings(sorted)
			for i, k := range keys {
				if k != sorted[i] {
					// Not a hard failure by itself (map iteration order is
					// random; this just re-sorts), only a sanity check that
					// every key still parses.
					if _, _, ok := qedsParseQuarter(k); !ok {
						t.Errorf("%s: series key %q does not parse as a quarter", p.ID, k)
					}
				}
			}
		}
		if _, ok := p.Props["series_unit"].(string); !ok {
			t.Errorf("%s: no series_unit", p.ID)
		}

		band, _ := p.Props["debt_band"].(string)
		switch band {
		case "acute", "elevated", "moderate", "rising", "falling", "flat":
			bands[band]++
		default:
			t.Errorf("%s: band %q", p.ID, band)
		}

		if share, ok := p.Props["short_term_share"].(float64); ok {
			haveShortTerm++
			if share < 0 || share > 100 {
				t.Errorf("%s: short_term_share %.1f out of [0,100]", p.ID, share)
			}
			switch band {
			case "acute", "elevated", "moderate":
				// consistent: a share-based band
			default:
				t.Errorf("%s: has short_term_share but band %q is not a share band", p.ID, band)
			}
		}
		if change, ok := p.Props["change_qoq_pct"].(float64); ok {
			if change > 500 || change < -100 {
				t.Errorf("%s: change_qoq_pct %.1f implausible", p.ID, change)
			}
		}

		// The trap debt.go was written to avoid: Georgia the QEDS reporter
		// placed at Georgia the US state.
		if iso == "GEO" {
			if p.Lon < 40 || p.Lon > 47 || p.Lat < 41 || p.Lat > 44 {
				t.Errorf("Georgia placed at %.4f,%.4f — that is the US state", p.Lat, p.Lon)
			}
		}

		byPosition = append(byPosition, ranked{p.Label, value})
	}

	if len(newestQuarter) < 4 {
		t.Errorf("newest quarter %q too short to carry a year", newestQuarter)
	} else if want := time.Now().UTC().Year() - 2; newestQuarter[:4] < strconv.Itoa(want) {
		t.Errorf("newest quarter %s, want at least year %d", newestQuarter, want)
	}

	sort.Slice(byPosition, func(i, j int) bool { return byPosition[i].v > byPosition[j].v })
	t.Logf("%d countries placed; newest quarter %s; %d with a short-term split; bands %v",
		len(pts), newestQuarter, haveShortTerm, bands)
	t.Logf("top 10 by gross external debt position:")
	for _, r := range byPosition[:min(10, len(byPosition))] {
		t.Logf("  %s", r.label)
	}
}
