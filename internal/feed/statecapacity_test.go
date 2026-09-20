package feed

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLiveStateCapacity fetches the real WDI series from the World Bank API
// and places the result.
//
// The shared liveOrSkip budget is two minutes and a COLD run needs more: the
// API answers each indicator in ten to fifteen seconds, and every country the
// shared table has not met costs a Nominatim second. liveOrSkip is still
// called, for the GEOCORE_LIVE gate; the deadline is replaced.
//
// Every assertion below is a failure that would otherwise be silent: an
// aggregate drawn as a country, a null passed off as zero, a band that does
// not match its value, a series that does not contain the year it claims, a
// stale vintage that should have been dropped.
func TestLiveStateCapacity(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewStateCapacity().Fetch(ctx)
	report(t, "state_capacity", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the API decoded to nothing, which is a shape change, not a quiet day")
	}

	bands := map[string]int{}
	ids := map[string]bool{}
	years := map[string]int{}
	companions := map[string]int{}
	newest := ""
	type ranked struct {
		label string
		v     float64
	}
	var byReserves, byInflation []ranked

	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if !strings.HasPrefix(p.ID, "scap-") {
			t.Errorf("%s: id not under the scap- prefix", p.ID)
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
		// AGGREGATES ARE THE THING MOST EASILY LET THROUGH. The feed filters
		// by the Bank's own country table; this checks the result by id and
		// by name, independently of that table, so a change in the table's
		// shape that emptied the filter would be caught here. The id list is
		// the one governance_test.go keeps; same Bank, same aggregates.
		iso := strings.TrimPrefix(p.ID, "scap-")
		if govAggregateIDs[iso] {
			t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
		}
		if len(iso) != 3 {
			// Every WDI country carries an alpha-3; an alpha-2 here is an
			// income-group aggregate that got past both filters.
			t.Errorf("%s: id is not an alpha-3 code: %q", p.ID, country)
		}
		for _, word := range []string{"income", "World", "IDA", "IBRD", "OECD", "dividend", "Euro area", "small states", "& ", "excluding", "Aggregates"} {
			if strings.Contains(country, word) {
				t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
			}
		}
		// The Bank's statistical qualifiers must not survive into the label:
		// "Egypt, Arab Rep." is a classification, not a place name.
		if strings.Contains(country, ", ") || strings.Contains(country, "Rep.") || strings.Contains(country, "St. ") {
			t.Errorf("%s: statistical qualifier survived renaming: %q", p.ID, country)
		}

		v, ok := p.Props["reserve_months"].(float64)
		if !ok {
			t.Errorf("%s: no reserve_months", p.Label)
			continue
		}
		// Libya at 31 months is the top of the real range; a hundred would
		// be a different indicator (reserves in dollars, or in weeks).
		if v < 0 || v > 60 {
			t.Errorf("%s: %.2f months is off the scale", p.Label, v)
		}
		band, _ := p.Props["reserve_band"].(string)
		if band != scapBand(v) {
			t.Errorf("%s: band %q does not match value %.2f", p.Label, band, v)
		}
		bands[band]++

		year, _ := p.Props["year"].(string)
		if y, err := strconv.Atoi(year); err != nil || y < 2015 || y > time.Now().Year() {
			t.Errorf("%s: year %q is not a plausible vintage", p.Label, year)
		}
		years[year]++
		if year > newest {
			newest = year
		}
		if !strings.Contains(p.Label, "("+year+")") {
			t.Errorf("%s: label does not name its year %q", p.Label, year)
		}
		if !strings.Contains(p.Label, "months of import cover") {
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
			if len(series) > scapSeriesYears {
				t.Errorf("%s: series has %d years, want at most %d", p.Label, len(series), scapSeriesYears)
			}
		}
		if u, _ := p.Props["series_unit"].(string); u == "" {
			t.Errorf("%s: no series_unit", p.Label)
		}
		for _, c := range scapCompanions {
			cv, ok := p.Props[c.prop].(float64)
			if !ok {
				continue
			}
			companions[c.prop]++
			// A companion value without its year is a number with no date on
			// it, which on a ragged-vintage source is a number with no meaning.
			cy, _ := p.Props[c.prop+"_year"].(string)
			if y, err := strconv.Atoi(cy); err != nil || y < 2015 || y > time.Now().Year() {
				t.Errorf("%s: %s %.2f carries year %q", p.Label, c.prop, cv, cy)
			}
			if c.prop == "inflation" {
				byInflation = append(byInflation, ranked{p.Label + " " + cy, cv})
			}
		}
		byReserves = append(byReserves, ranked{p.Label, v})
	}

	t.Logf("countries placed: %d", len(pts))
	t.Logf("by band: %v", bands)
	t.Logf("by year: %v", years)
	t.Logf("companions present: %v", companions)
	sort.Slice(byReserves, func(i, j int) bool { return byReserves[i].v < byReserves[j].v })
	t.Log("lowest reserve cover:")
	for _, r := range byReserves[:min(5, len(byReserves))] {
		t.Logf("  %5.2f months  %s", r.v, r.label)
	}
	sort.Slice(byInflation, func(i, j int) bool { return byInflation[i].v > byInflation[j].v })
	t.Log("highest inflation:")
	for _, r := range byInflation[:min(5, len(byInflation))] {
		t.Logf("  %6.1f %%  %s", r.v, r.label)
	}

	// The headline covers a hundred and seventy-odd economies, of which a
	// hundred and sixty are current; a hundred and twenty is the floor below
	// which the parse, the stale filter or the geocoder is failing wholesale.
	if len(pts) < 120 {
		t.Errorf("only %d countries placed — the parse or the geocoder is failing wholesale", len(pts))
	}
	// Both ends must exist: the eurozone and the crisis countries at the
	// bottom, the oil exporters at the top. Losing either means the band
	// thresholds or the units are wrong.
	if bands["critical"] == 0 {
		t.Error("no critical band — Luxembourg alone is at 0.06 months")
	}
	if bands["adequate"] == 0 {
		t.Error("no adequate band — Libya, Russia and Saudi Arabia are all above 6 months")
	}
	// The vintages are ragged by nature (see the source header), but nothing
	// older than the stale window may survive: a country that last reported
	// years ago is a different country now.
	ny, _ := strconv.Atoi(newest)
	for y, n := range years {
		if yy, _ := strconv.Atoi(y); yy < ny-scapStaleYears {
			t.Errorf("%d countries shown at vintage %s, older than the stale floor %d", n, y, ny-scapStaleYears)
		}
	}
	// The companions come from the same database; population growth covers
	// every economy and inflation nearly every one, so fewer than most means
	// a request failed and was warned past. Military spending is SIPRI's and
	// genuinely thinner, so its floor is lower.
	for _, c := range scapCompanions {
		floor := len(pts) * 4 / 5
		if c.prop == "military_pct_gdp" {
			floor = len(pts) / 2
		}
		if companions[c.prop] < floor {
			t.Errorf("%s present on %d of %d countries — the companion request failed", c.prop, companions[c.prop], len(pts))
		}
	}
}

// TestScapBand needs no network: the thresholds are the IMF's three-month
// line and its double, and the edges matter — exactly three months is thin,
// not critical.
func TestScapBand(t *testing.T) {
	cases := map[float64]string{
		0.06: "critical", 2.99: "critical", 3: "thin", 5.99: "thin", 6: "adequate", 31.6: "adequate",
	}
	for v, want := range cases {
		if got := scapBand(v); got != want {
			t.Errorf("scapBand(%v) = %q, want %q", v, got, want)
		}
	}
}
