package feed

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLiveStudentMobility fetches the real UIS series and places the
// result.
//
// The shared liveOrSkip budget is two minutes; a cold run needs more, the
// same reasoning as statecapacity_test.go's own note — the shared country
// table this source primes off of may not have met every UIS territory
// yet, and each unmet one costs a Nominatim second. liveOrSkip is still
// called, for the GEOCORE_LIVE gate; the deadline is replaced.
//
// Every assertion below is a failure that would otherwise be silent: an
// aggregate drawn as a country (the exact trap that made 26454 look like
// the right indicator when it was a bilateral breakdown of it — see the
// source header), a null passed off as zero, a band that does not match
// its value, a series that does not contain the year it claims, a label
// whose number does not match its own prop.
func TestLiveStudentMobility(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewStudentMobility().Fetch(ctx)
	report(t, "student_mobility", pts, err)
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
		v     int64
	}
	var byInbound []ranked

	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if !strings.HasPrefix(p.ID, "sm-") {
			t.Errorf("%s: id not under the sm- prefix", p.ID)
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
		// AGGREGATES ARE THE THING MOST EASILY LET THROUGH — see the
		// source header on 26454 vs 26637. UIS's own geoUnitType=NATIONAL
		// filter is trusted to keep them out server-side; this checks the
		// result independently, by id and by name, the same way
		// statecapacity_test.go checks its own World-Bank-filtered feed,
		// reusing governance_test.go's aggregate id list since both
		// sources share the same World Bank country table for names.
		iso := strings.TrimPrefix(p.ID, "sm-")
		if govAggregateIDs[iso] {
			t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
		}
		if len(iso) != 3 {
			t.Errorf("%s: id is not an alpha-3 code: %q", p.ID, country)
		}
		for _, word := range []string{"income", "World", "IDA", "IBRD", "OECD", "dividend", "Euro area", "small states", "& ", "excluding", "Aggregates"} {
			if strings.Contains(country, word) {
				t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
			}
		}
		// The Bank's statistical qualifiers must not survive into the
		// label: "Egypt, Arab Rep." is a classification, not a place name.
		if strings.Contains(country, ", ") || strings.Contains(country, "Rep.") || strings.Contains(country, "St. ") {
			t.Errorf("%s: statistical qualifier survived renaming: %q", p.ID, country)
		}

		v, ok := p.Props["inbound_students"].(int64)
		if !ok {
			t.Errorf("%s: no inbound_students (or wrong type)", p.Label)
			continue
		}
		// The US and the UK sit under a million; two million is a
		// different indicator (total foreign-born tertiary enrolment,
		// say) wearing this one's name.
		if v < 0 || v > 2_000_000 {
			t.Errorf("%s: %d inbound students is off the scale", p.Label, v)
		}
		band, _ := p.Props["mobility_band"].(string)
		if band != smBand(v) {
			t.Errorf("%s: band %q does not match value %d", p.Label, band, v)
		}
		bands[band]++

		year, _ := p.Props["year"].(string)
		if y, err := strconv.Atoi(year); err != nil || y < 2015 || y > time.Now().Year()+1 {
			t.Errorf("%s: year %q is not a plausible vintage", p.Label, year)
		}
		years[year]++
		if year > newest {
			newest = year
		}
		if !strings.Contains(p.Label, "("+year+")") {
			t.Errorf("%s: label does not name its year %q", p.Label, year)
		}
		if !strings.Contains(p.Label, "inbound students") {
			t.Errorf("%s: label does not say what the number is", p.Label)
		}
		if !strings.Contains(p.Label, commaInt(v)) {
			t.Errorf("%s: label does not carry the comma-grouped count for %d", p.Label, v)
		}

		series, _ := p.Props["series"].(map[string]float64)
		if len(series) == 0 {
			t.Errorf("%s: no series", p.Label)
		} else {
			sv, has := series[year]
			if !has {
				t.Errorf("%s: shown year %q is not in the series", p.Label, year)
			} else if int64(math.Round(sv)) != v {
				t.Errorf("%s: series value %.0f at %s does not match shown %d", p.Label, sv, year, v)
			}
			if len(series) > smSeriesYears {
				t.Errorf("%s: series has %d years, want at most %d", p.Label, len(series), smSeriesYears)
			}
		}
		if u, _ := p.Props["series_unit"].(string); u == "" {
			t.Errorf("%s: no series_unit", p.Label)
		}

		if ov, ok := p.Props["outbound_students"].(int64); ok {
			companions["outbound_students"]++
			cy, _ := p.Props["outbound_students_year"].(string)
			if y, err := strconv.Atoi(cy); err != nil || y < 2015 || y > time.Now().Year()+1 {
				t.Errorf("%s: outbound_students %d carries year %q", p.Label, ov, cy)
			}
		}
		if rv, ok := p.Props["inbound_mobility_rate_pct"].(float64); ok {
			companions["inbound_mobility_rate_pct"]++
			if rv < 0 || rv > 100 {
				t.Errorf("%s: inbound_mobility_rate_pct %.2f out of range", p.Label, rv)
			}
			cy, _ := p.Props["inbound_mobility_rate_pct_year"].(string)
			if y, err := strconv.Atoi(cy); err != nil || y < 2015 || y > time.Now().Year()+1 {
				t.Errorf("%s: inbound_mobility_rate_pct %.2f carries year %q", p.Label, rv, cy)
			}
		}

		byInbound = append(byInbound, ranked{p.Label, v})
	}

	t.Logf("countries placed: %d", len(pts))
	t.Logf("newest year: %s", newest)
	t.Logf("by band: %v", bands)
	t.Logf("by year: %v", years)
	t.Logf("companions present: %v", companions)
	sort.Slice(byInbound, func(i, j int) bool { return byInbound[i].v > byInbound[j].v })
	t.Log("top 10 inbound:")
	for _, r := range byInbound[:min(10, len(byInbound))] {
		t.Logf("  %10s  %s", commaInt(r.v), r.label)
	}

	// UIS's inbound headline covers roughly 150 economies of the ~200
	// reporting anything at all; well under a hundred means the parse,
	// the name join or the geocoder is failing wholesale.
	if len(pts) < 80 {
		t.Errorf("only %d countries placed — the parse or the geocoder is failing wholesale", len(pts))
	}
	// Both ends must exist: Germany, the US, the UK and Australia anchor
	// the hub band every year this indicator has existed; losing it means
	// the band thresholds or the units (number vs. thousands) are wrong.
	if bands["hub"] == 0 {
		t.Error("no hub band — Germany alone hosts well over 100,000 inbound students")
	}
	if bands["minor"] == 0 {
		t.Error("no minor band — most reporting countries host under 20,000")
	}
	// The vintages are ragged by nature (see the source header), but
	// nothing older than the stale window may survive.
	ny, _ := strconv.Atoi(newest)
	for y, n := range years {
		if yy, _ := strconv.Atoi(y); yy < ny-smStaleYears {
			t.Errorf("%d countries shown at vintage %s, older than the stale floor %d", n, y, ny-smStaleYears)
		}
	}
	// Companions come from different, sparser indicators than the
	// headline; a floor well under total coverage still catches a request
	// that failed outright rather than one that is merely thinner.
	for _, c := range smCompanions {
		floor := len(pts) / 2
		if companions[c.prop] < floor {
			t.Errorf("%s present on %d of %d countries — the companion request failed", c.prop, companions[c.prop], len(pts))
		}
	}
}

// TestSmBand needs no network: the thresholds are the ones the source
// header and symbols.ts agree on, and the edges matter — exactly 100,000
// is a hub, one under is not.
func TestSmBand(t *testing.T) {
	cases := map[int64]string{
		0: "minor", 19_999: "minor", 20_000: "regional", 99_999: "regional",
		100_000: "hub", 438_260: "hub",
	}
	for v, want := range cases {
		if got := smBand(v); got != want {
			t.Errorf("smBand(%d) = %q, want %q", v, got, want)
		}
	}
}

// TestCommaInt needs no network: the label's whole job is to make a count
// like 438260 readable as "438,260", and the boundary cases — under a
// thousand, exactly a thousand, negative — are where an off-by-one in the
// grouping shows up.
func TestCommaInt(t *testing.T) {
	cases := map[int64]string{
		0: "0", 5: "5", 999: "999", 1000: "1,000", 1234: "1,234",
		438_260: "438,260", 1_000_000: "1,000,000", -1234: "-1,234",
	}
	for v, want := range cases {
		if got := commaInt(v); got != want {
			t.Errorf("commaInt(%d) = %q, want %q", v, got, want)
		}
	}
}
