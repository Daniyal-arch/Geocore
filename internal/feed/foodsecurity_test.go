package feed

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestLiveFoodDependence downloads the real FAOSTAT Food Security zip and
// places the result.
//
// The shared liveOrSkip budget is two minutes and a COLD run needs more: the
// download and parse take seconds, but every country the shared table has
// not met costs a Nominatim second, and there can be a hundred of them.
// liveOrSkip is still called, for the GEOCORE_LIVE gate; the deadline is
// replaced.
//
// Every assertion below is a failure that would otherwise be silent: an
// aggregate drawn as a country, an apostrophe in an id, a value the formula
// cannot produce, a 100% artefact passed off as current.
func TestLiveFoodDependence(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewFoodDependence().Fetch(ctx)
	report(t, "food_dependence", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the file decoded to nothing, which is a shape change, not a quiet day")
	}

	bands := map[string]int{}
	ids := map[string]bool{}
	var noted []string
	type ranked struct {
		label string
		v     float64
	}
	var byDep []ranked

	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if strings.Contains(p.ID, "'") {
			t.Errorf("%s: the M49 apostrophe leaked into the id", p.ID)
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
		// AGGREGATES ARE THE THING MOST EASILY LET THROUGH. The name check
		// covers the forty-odd groupings by name; the two that FAO put in the
		// country code range are checked by their M49 id, because "China" is
		// also the name mainland China is published under after renaming.
		if foodAggregateNames[country] || strings.Contains(country, "economies") ||
			strings.Contains(country, "Countries") || strings.Contains(country, "excluding") {
			t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
		}
		if p.ID == "food-159" || p.ID == "food-202" {
			t.Errorf("%s: FAO composite (China 351 / Sub-Saharan Africa 420) leaked: %q", p.ID, country)
		}
		if strings.Contains(p.Label, " (") && !strings.Contains(p.Label, "(20") {
			t.Errorf("%s: statistical qualifier survived into the label: %q", p.ID, p.Label)
		}

		v, ok := p.Props["cereal_import_dependency_pct"].(float64)
		if !ok {
			t.Errorf("%s: no cereal_import_dependency_pct", p.Label)
			continue
		}
		// imports / (production + imports − exports) cannot exceed 100 unless
		// the denominator is smaller than the imports, which needs exports to
		// exceed production — then it is negative, not above 100.
		if v > 100 {
			t.Errorf("%s: ratio %.1f above 100", p.Label, v)
		}
		band, _ := p.Props["dependence"].(string)
		if band != foodBand(v) {
			t.Errorf("%s: band %q does not match value %.1f", p.Label, band, v)
		}
		bands[band]++

		year, _ := p.Props["year"].(string)
		if len(year) != 9 || year[4] != '-' {
			t.Errorf("%s: year %q is not a three-year window", p.Label, year)
		}
		if !strings.Contains(p.Label, "("+year+")") {
			t.Errorf("%s: label does not name its window %q", p.Label, year)
		}
		series, _ := p.Props["series"].(map[string]float64)
		if len(series) == 0 {
			t.Errorf("%s: no series", p.Label)
		} else if _, has := series[year]; !has {
			t.Errorf("%s: shown window %q is not in the series", p.Label, year)
		}
		if u, _ := p.Props["series_unit"].(string); u == "" {
			t.Errorf("%s: no series_unit", p.Label)
		}
		// A noted point is one where the latest window was rejected as the
		// missing-production artefact, so the shown window must be earlier
		// than the last one in the series — otherwise the note is lying.
		if note, _ := p.Props["note"].(string); note != "" {
			keys := make([]string, 0, len(series))
			for k := range series {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if year >= keys[len(keys)-1] {
				t.Errorf("%s: noted as artefact but shows the latest window %q", p.Label, year)
			}
			noted = append(noted, p.Label)
		}
		byDep = append(byDep, ranked{p.Label, v})
	}

	t.Logf("countries placed: %d", len(pts))
	t.Logf("by band: %v", bands)
	if len(noted) > 0 {
		t.Logf("100%% artefact held back (expected: Moldova as of the 2026 vintage): %v", noted)
	}
	sort.Slice(byDep, func(i, j int) bool { return byDep[i].v > byDep[j].v })
	t.Log("most import-dependent:")
	for _, r := range byDep[:min(5, len(byDep))] {
		t.Logf("  %6.1f%%  %s", r.v, r.label)
	}
	t.Log("largest net exporters:")
	for i := len(byDep) - 1; i >= 0 && i >= len(byDep)-5; i-- {
		t.Logf("  %7.1f%%  %s", byDep[i].v, byDep[i].label)
	}

	// The file covers around two hundred countries; a hundred is the floor
	// below which the parse or the geocoder is failing wholesale.
	if len(pts) < 100 {
		t.Errorf("only %d countries placed — the parse or the geocoder is failing wholesale", len(pts))
	}
	// Both ends of the scale must exist: the Gulf and the islands at the top,
	// the breadbaskets below zero. Losing either means the band function or
	// the sign is wrong.
	if bands["critical"] == 0 {
		t.Error("no critical band — a dozen islands and the Gulf states import everything")
	}
	if bands["exporter"] == 0 {
		t.Error("no exporters — negative ratios have been lost, and they are real")
	}
}

// Every grouping in the FS area code table as of the July 2026 vintage,
// other than the two in the country code range, which the live test catches
// by id. Kept as an exact list so a country whose name contains a region word
// — "South Africa", "Micronesia (Federated States of)" — is not caught.
var foodAggregateNames = map[string]bool{
	"World": true, "Africa": true, "Asia": true, "Europe": true, "Oceania": true,
	"Eastern Africa": true, "Middle Africa": true, "Northern Africa": true,
	"Southern Africa": true, "Western Africa": true, "Sub-Saharan Africa": true,
	"Northern America": true, "Central America": true, "Caribbean": true,
	"South America": true, "Latin America and the Caribbean": true,
	"Northern America and Europe": true,
	"Central Asia":                true, "Eastern Asia": true, "Southern Asia": true,
	"South-eastern Asia": true, "Western Asia": true,
	"Central Asia and Southern Asia": true, "Eastern Asia and South-eastern Asia": true,
	"Western Asia and Northern Africa": true,
	"Eastern Europe":                   true, "Northern Europe": true, "Southern Europe": true,
	"Western Europe":            true,
	"Australia and New Zealand": true, "Melanesia": true, "Micronesia": true,
	"Polynesia": true, "Oceania excluding Australia and New Zealand": true,
	"High-income economies": true, "Upper-middle-income economies": true,
	"Lower-middle-income economies": true, "Low-income economies": true,
	"Land Locked Developing Countries (LLDCs)":   true,
	"Least Developed Countries (LDCs)":           true,
	"Low Income Food Deficit Countries (LIFDCs)": true,
	"Small Island Developing States (SIDS)":      true,
}

// TestFoodCurrent needs no network. The artefact rule is the one piece of
// judgement in the feed and the cases it must and must not fire on are too
// specific to rely on a live file containing them.
func TestFoodCurrent(t *testing.T) {
	cases := []struct {
		name   string
		series map[string]float64
		value  float64
		window string
		noted  bool
	}{
		{
			// Moldova, 2026 vintage: exporter, then two exact 100s.
			"artefact after a net-export window",
			map[string]float64{"2018-2020": -72.7, "2019-2021": -69.4, "2020-2022": 100, "2021-2023": 100},
			-69.4, "2019-2021", true,
		},
		{
			// Djibouti: grows nothing and never has. Every window is 100 and
			// there is no lower window before the run to reject it against.
			"genuine total dependence",
			map[string]float64{"2019-2021": 100, "2020-2022": 100, "2021-2023": 100},
			100, "2021-2023", false,
		},
		{
			// Jordan-shaped: high and climbing to 100 is plausible, the
			// window before the run is above the threshold.
			"climb to 100 from high",
			map[string]float64{"2019-2021": 96.8, "2020-2022": 98.2, "2021-2023": 100},
			100, "2021-2023", false,
		},
		{
			// 99.9 is not 100. The rule is about the exact value the formula
			// produces with a zero, not about "nearly everything".
			"99.9 is a real number",
			map[string]float64{"2019-2021": 12, "2020-2022": 99.9, "2021-2023": 99.9},
			99.9, "2021-2023", false,
		},
		{
			"ordinary latest",
			map[string]float64{"2019-2021": 44, "2020-2022": 43.4, "2021-2023": 42.8},
			42.8, "2021-2023", false,
		},
		{
			"empty",
			map[string]float64{},
			0, "", false,
		},
	}
	for _, c := range cases {
		v, w, note := foodCurrent(c.series)
		if v != c.value || w != c.window || (note != "") != c.noted {
			t.Errorf("%s: got %.1f %q noted=%v, want %.1f %q noted=%v",
				c.name, v, w, note != "", c.value, c.window, c.noted)
		}
	}
}

func TestFoodName(t *testing.T) {
	cases := map[string]string{
		"Bolivia (Plurinational State of)": "Bolivia",
		"Iran (Islamic Republic of)":       "Iran",
		// Deliberately NOT plain "Micronesia" — that is also a FAO region
		// aggregate, and the live test caught the country wearing its name.
		"Micronesia (Federated States of)":                     "Federated States of Micronesia",
		"Netherlands (Kingdom of the)":                         "Netherlands",
		"China, mainland":                                      "China",
		"China, Hong Kong SAR":                                 "Hong Kong",
		"China, Taiwan Province of":                            "Taiwan",
		"Democratic People's Republic of Korea":                "North Korea",
		"Republic of Korea":                                    "South Korea",
		"United Kingdom of Great Britain and Northern Ireland": "United Kingdom",
		"Viet Nam":      "Vietnam",
		"Côte d'Ivoire": "Cote d'Ivoire",
		"Guinea-Bissau": "Guinea-Bissau",
		"Egypt":         "Egypt",
	}
	for in, want := range cases {
		if got := foodName(in); got != want {
			t.Errorf("foodName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFoodBand(t *testing.T) {
	cases := map[float64]string{
		-1894.1: "exporter", -0.3: "exporter", 0: "exporter",
		0.1: "low", 24.9: "low", 25: "medium", 49.9: "medium",
		50: "high", 74.9: "high", 75: "critical", 100: "critical",
	}
	for v, want := range cases {
		if got := foodBand(v); got != want {
			t.Errorf("foodBand(%v) = %q, want %q", v, got, want)
		}
	}
	if !foodAggregate(5000) || !foodAggregate(351) || !foodAggregate(420) || !foodAggregate(9011) {
		t.Error("a known aggregate code passed as a country")
	}
	if foodAggregate(41) || foodAggregate(299) || foodAggregate(59) {
		t.Error("a country code was rejected as an aggregate")
	}
}
