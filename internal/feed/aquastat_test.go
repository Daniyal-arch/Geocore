package feed

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLiveWaterDependency fetches the real WDI series from the World Bank
// API and places the result.
//
// The shared liveOrSkip budget is two minutes and a COLD run needs more: the
// API answers each indicator in ten to fifteen seconds, and every country
// the shared table has not met costs a Nominatim second — same shape as
// TestLiveGovernance and TestLiveStateCapacity. liveOrSkip is still called,
// for the GEOCORE_LIVE gate; the deadline is replaced with the feed's own.
func TestLiveWaterDependency(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewWaterDependency().Fetch(ctx)
	report(t, "water_dependency", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the API decoded to nothing, which is a shape change, not a quiet day")
	}

	bands := map[string]int{}
	ids := map[string]bool{}
	years := map[string]int{}
	companions := map[string]int{}
	newest := ""
	// obtainedTrueRatio stays false for this implementation: the AQUASTAT
	// dependency ratio itself was not reachable (see the doc comment in
	// aquastat.go), so every point carries the fallback note. The Egypt
	// assertion below is written to apply IF a future version starts
	// serving the real ratio — it must not silently start checking a
	// number this source was never asked to produce.
	obtainedTrueRatio := true
	type ranked struct {
		label string
		v     float64
	}
	var byWithdrawal []ranked
	var egypt *Point

	for i, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if !strings.HasPrefix(p.ID, "water-") {
			t.Errorf("%s: id not under the water- prefix", p.ID)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at null island", p.Label)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinates out of range %.4f,%.4f", p.Label, p.Lat, p.Lon)
		}
		if p.Props["precision"] != "country" {
			t.Errorf("%s: precision %v, want country", p.Label, p.Props["precision"])
		}

		country, _ := p.Props["country"].(string)
		if country == "" {
			t.Errorf("%s: no country prop", p.ID)
		}
		// AGGREGATES ARE THE THING MOST EASILY LET THROUGH. Same check as
		// governance_test.go and statecapacity_test.go, against the same
		// Bank table, by id and by name independently of the feed's own
		// filter.
		iso := strings.TrimPrefix(p.ID, "water-")
		if govAggregateIDs[iso] {
			t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
		}
		if len(iso) != 3 {
			t.Errorf("%s: id is not an alpha-3 code: %q", p.ID, country)
		}
		for _, word := range []string{"income", "World", "IDA", "IBRD", "OECD", "dividend", "Euro area", "small states", "& ", "excluding", "Aggregates", "Arab World"} {
			if strings.Contains(country, word) {
				t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
			}
		}
		if strings.Contains(country, ", ") || strings.Contains(country, "Rep.") || strings.Contains(country, "St. ") {
			t.Errorf("%s: statistical qualifier survived renaming: %q", p.ID, country)
		}

		v, ok := p.Props["withdrawal_pct_internal_resources"].(float64)
		if !ok {
			t.Errorf("%s: no withdrawal_pct_internal_resources", p.Label)
			continue
		}
		// Unlike a bounded percentage, this indicator has no ceiling —
		// Egypt measures in the thousands (see the doc comment). The
		// sanity ceiling here is generous on purpose: it exists to catch a
		// unit change (e.g. cubic kilometres mistaken for a percentage),
		// not to bound a real value.
		if v < 0 || v > 20000 {
			t.Errorf("%s: %.1f%% is off the scale", p.Label, v)
		}
		band, _ := p.Props["dependency_band"].(string)
		if band != waterBand(v) {
			t.Errorf("%s: band %q does not match value %.2f", p.Label, band, v)
		}
		bands[band]++

		year, _ := p.Props["year"].(string)
		if y, err := strconv.Atoi(year); err != nil || y < 2010 || y > time.Now().Year() {
			t.Errorf("%s: year %q is not a plausible vintage", p.Label, year)
		}
		years[year]++
		if year > newest {
			newest = year
		}
		if !strings.Contains(p.Label, "("+year+")") {
			t.Errorf("%s: label does not name its year %q", p.Label, year)
		}
		if !strings.Contains(p.Label, "internal renewable resources") {
			t.Errorf("%s: label does not say what the number is", p.Label)
		}
		series, _ := p.Props["series"].(map[string]float64)
		if len(series) == 0 {
			t.Errorf("%s: no series", p.Label)
		} else {
			sv, has := series[year]
			if !has {
				t.Errorf("%s: shown year %q is not in the series", p.Label, year)
			} else if govRound(sv) != v {
				t.Errorf("%s: series value %.4f at %s does not match shown %.2f", p.Label, sv, year, v)
			}
			if len(series) > waterSeriesYears {
				t.Errorf("%s: series has %d years, want at most %d", p.Label, len(series), waterSeriesYears)
			}
		}
		if u, _ := p.Props["series_unit"].(string); u == "" {
			t.Errorf("%s: no series_unit", p.Label)
		}
		note, hasNote := p.Props["note"].(string)
		if !hasNote || note == "" {
			// The fallback note is the one thing standing between this
			// layer and a viewer mistaking a withdrawal-stress figure for
			// AQUASTAT's dependency ratio; it must always be present while
			// this feed runs on the WDI substitute.
			t.Errorf("%s: no fallback note — is a viewer being told this is not the AQUASTAT ratio?", p.Label)
		} else {
			obtainedTrueRatio = false
		}

		for _, c := range waterCompanions {
			cv, ok := p.Props[c.prop].(float64)
			if !ok {
				continue
			}
			companions[c.prop]++
			cy, _ := p.Props[c.prop+"_year"].(string)
			if y, err := strconv.Atoi(cy); err != nil || y < 2010 || y > time.Now().Year() {
				t.Errorf("%s: %s %.2f carries year %q", p.Label, c.prop, cv, cy)
			}
		}

		if country == "Egypt" {
			pp := pts[i]
			egypt = &pp
		}
		byWithdrawal = append(byWithdrawal, ranked{p.Label, v})
	}

	t.Logf("countries placed: %d", len(pts))
	t.Logf("newest year: %s", newest)
	t.Logf("by band: %v", bands)
	t.Logf("by year: %v", years)
	t.Logf("companions present: %v", companions)
	sort.Slice(byWithdrawal, func(i, j int) bool { return byWithdrawal[i].v > byWithdrawal[j].v })
	t.Log("top 10 most dependent (highest withdrawal vs internal resources):")
	for _, r := range byWithdrawal[:min(10, len(byWithdrawal))] {
		t.Logf("  %8.1f%%  %s", r.v, r.label)
	}

	// The real dependency ratio is 0-100 by construction; Egypt's own is
	// ~97%. This only applies if a future version of this feed starts
	// serving that number instead of the WDI substitute — asserting it
	// against today's withdrawal-stress figure (which reads in the
	// thousands for Egypt) would be asserting the wrong claim on purpose.
	if obtainedTrueRatio {
		if egypt == nil {
			t.Error("dependency ratio obtained but Egypt is missing from the result")
		} else if v, _ := egypt.Props["withdrawal_pct_internal_resources"].(float64); v < 90 {
			t.Errorf("Egypt at %.1f, want >= 90 for the true dependency ratio", v)
		}
	} else if egypt == nil {
		t.Error("Egypt missing from the result — it should be one of the best-covered countries in this series")
	}

	// The headline covers around two hundred economies before the stale
	// filter; a hundred and twenty is the floor below which the parse or
	// the geocoder is failing wholesale.
	if len(pts) < 120 {
		t.Errorf("only %d countries placed — the parse or the geocoder is failing wholesale", len(pts))
	}
	if bands["critical"] == 0 {
		t.Error("no critical band — Egypt, Bahrain, Turkmenistan and the Gulf states all draw many times their internal resources")
	}
	if bands["moderate"] == 0 {
		t.Error("no moderate band — most of the world draws well under its internal resources")
	}
	ny, _ := strconv.Atoi(newest)
	for y, n := range years {
		if yy, _ := strconv.Atoi(y); yy < ny-waterStaleYears {
			t.Errorf("%d countries shown at vintage %s, older than the stale floor %d", n, y, ny-waterStaleYears)
		}
	}
	// Both companions come from the same database and the same kind of
	// survey as the headline, so coverage should be close to it; well
	// under half means a request failed and was warned past rather than
	// failing the poll.
	for _, c := range waterCompanions {
		if companions[c.prop] < len(pts)/2 {
			t.Errorf("%s present on %d of %d countries — the companion request may have failed", c.prop, companions[c.prop], len(pts))
		}
	}
}

// TestWaterBand needs no network. 100% is the line past which a country
// draws more than its entire internal renewable supply; 40% is FAO/WRI's
// usual high-stress line applied to the internal-only denominator.
func TestWaterBand(t *testing.T) {
	cases := map[float64]string{
		0: "moderate", 39.9: "moderate",
		40: "high", 99.9: "high",
		100: "critical", 7750: "critical",
	}
	for v, want := range cases {
		if got := waterBand(v); got != want {
			t.Errorf("waterBand(%v) = %q, want %q", v, got, want)
		}
	}
}

// TestWaterLabel needs no network: the label must name both the figure and
// its year, since the figure alone (a bare percentage that can run into the
// thousands) reads as a typo without them.
func TestWaterLabel(t *testing.T) {
	got := waterLabel("Egypt", 7750, "2022")
	if !strings.Contains(got, "Egypt") || !strings.Contains(got, "7750") || !strings.Contains(got, "(2022)") {
		t.Errorf("waterLabel = %q, missing country, value or year", got)
	}
	if !strings.Contains(got, "internal renewable resources") {
		t.Errorf("waterLabel = %q, does not say what the number is", got)
	}
}
