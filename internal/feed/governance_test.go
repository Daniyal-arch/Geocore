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

// TestLiveGovernance fetches the real WGI series from the World Bank API and
// places the result.
//
// The shared liveOrSkip budget is two minutes and a COLD run needs more: the
// API answers each indicator in ten to fifteen seconds, and every country the
// shared table has not met costs a Nominatim second. liveOrSkip is still
// called, for the GEOCORE_LIVE gate; the deadline is replaced.
//
// Every assertion below is a failure that would otherwise be silent: an
// aggregate drawn as a country, a null passed off as zero, a band that does
// not match its value, a series that does not contain the year it claims.
func TestLiveGovernance(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewGovernance().Fetch(ctx)
	report(t, "governance", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the API decoded to nothing, which is a shape change, not a quiet day")
	}

	bands := map[string]int{}
	ids := map[string]bool{}
	years := map[string]int{}
	companions := map[string]int{}
	withChange := 0
	type ranked struct {
		label string
		v     float64
	}
	var byStability, byChange []ranked

	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if !strings.HasPrefix(p.ID, "wgi-") {
			t.Errorf("%s: id not under the wgi- prefix", p.ID)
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
		// shape that emptied the filter would be caught here.
		if govAggregateIDs[strings.TrimPrefix(p.ID, "wgi-")] {
			t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
		}
		for _, word := range []string{"income", "World", "IDA", "IBRD", "OECD", "dividend", "Euro area", "small states", "& ", "excluding"} {
			if strings.Contains(country, word) {
				t.Errorf("%s: aggregate leaked as a country: %q", p.ID, country)
			}
		}
		// The Bank's statistical qualifiers must not survive into the label:
		// "Congo, Dem. Rep." is a classification, not a place name.
		if strings.Contains(country, ", ") || strings.Contains(country, "Rep.") || strings.Contains(country, "St. ") {
			t.Errorf("%s: statistical qualifier survived renaming: %q", p.ID, country)
		}

		v, ok := p.Props["political_stability"].(float64)
		if !ok {
			t.Errorf("%s: no political_stability", p.Label)
			continue
		}
		// The scale is "approximately −2.5 to +2.5"; a few decimals beyond
		// that are real (Yemen at −2.75), a whole unit beyond is a
		// different indicator or a percentile rank.
		if v < -3.5 || v > 3.5 {
			t.Errorf("%s: %.2f is off the WGI scale", p.Label, v)
		}
		band, _ := p.Props["stability_band"].(string)
		if band != govBand(v) {
			t.Errorf("%s: band %q does not match value %.2f", p.Label, band, v)
		}
		bands[band]++

		year, _ := p.Props["year"].(string)
		if y, err := strconv.Atoi(year); err != nil || y < 2015 || y > time.Now().Year() {
			t.Errorf("%s: year %q is not a plausible vintage", p.Label, year)
		}
		years[year]++
		if !strings.Contains(p.Label, "("+year+")") {
			t.Errorf("%s: label does not name its year %q", p.Label, year)
		}
		if !strings.Contains(p.Label, "political stability") {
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
			if len(series) > govSeriesYears {
				t.Errorf("%s: series has %d years, want at most %d", p.Label, len(series), govSeriesYears)
			}
		}
		if u, _ := p.Props["series_unit"].(string); u == "" {
			t.Errorf("%s: no series_unit", p.Label)
		}
		for _, c := range wgiCompanions {
			if cv, ok := p.Props[c.prop].(float64); ok {
				companions[c.prop]++
				if cv < -3.5 || cv > 3.5 {
					t.Errorf("%s: %s %.2f is off the WGI scale", p.Label, c.prop, cv)
				}
			}
		}
		if d, ok := p.Props["change_5y"].(float64); ok {
			withChange++
			// The change must be reproducible from the series it claims to
			// summarise; a value the series cannot produce is a stale or
			// mismatched record.
			y, _ := strconv.Atoi(year)
			then, has := series[strconv.Itoa(y-govChangeSpan)]
			if !has {
				t.Errorf("%s: change_5y %.2f but %d is not in the series", p.Label, d, y-govChangeSpan)
			} else if got := govRound(series[year] - then); got != d {
				t.Errorf("%s: change_5y %.2f, series says %.2f", p.Label, d, got)
			}
			byChange = append(byChange, ranked{p.Label, d})
		}
		byStability = append(byStability, ranked{p.Label, v})
	}

	t.Logf("countries placed: %d", len(pts))
	t.Logf("by band: %v", bands)
	t.Logf("by year: %v", years)
	t.Logf("companions present: %v", companions)
	t.Logf("with 5-year change: %d", withChange)
	sort.Slice(byStability, func(i, j int) bool { return byStability[i].v < byStability[j].v })
	t.Log("least stable:")
	for _, r := range byStability[:min(5, len(byStability))] {
		t.Logf("  %+5.2f  %s", r.v, r.label)
	}
	sort.Slice(byChange, func(i, j int) bool { return byChange[i].v < byChange[j].v })
	t.Log("biggest 5-year declines:")
	for _, r := range byChange[:min(5, len(byChange))] {
		t.Logf("  %+5.2f  %s", r.v, r.label)
	}

	// The source covers around two hundred and fifteen economies; a hundred
	// and fifty is the floor below which the parse or the geocoder is failing
	// wholesale.
	if len(pts) < 150 {
		t.Errorf("only %d countries placed — the parse or the geocoder is failing wholesale", len(pts))
	}
	// Both ends of the scale must exist: the Sahel and the war zones at the
	// bottom, the Nordics and the microstates at the top. Losing either
	// means the band thresholds or the sign is wrong.
	if bands["fragile"] == 0 {
		t.Error("no fragile band — Yemen, Mali, Syria and Somalia are all below −1.5")
	}
	if bands["stable"] == 0 {
		t.Error("no stable band — the Nordics are all above +0.5")
	}
	// Every year is published together, so all but a handful of countries
	// share the newest year. Two vintages in the set is a partial file.
	if len(years) > 2 {
		t.Errorf("countries spread over %d vintages %v — the file is partial or the stale filter is off", len(years), years)
	}
	// The companions come from the same table with the same coverage; fewer
	// than most means a request failed and was warned past.
	for _, c := range wgiCompanions {
		if companions[c.prop] < len(pts)*9/10 {
			t.Errorf("%s present on %d of %d countries — the companion request failed", c.prop, companions[c.prop], len(pts))
		}
	}
	if withChange < len(pts)*9/10 {
		t.Errorf("change_5y on %d of %d countries — the series window is too short", withChange, len(pts))
	}
	// Taiwan has no Bank code and is the reason blank codes are kept rather
	// than dropped as aggregates; its absence means the rule regressed.
	if !ids["wgi-taiwan"] {
		t.Error("Taiwan missing — blank-code territories are being dropped as aggregates")
	}
}

// Every aggregate id in the Bank's country table as of 2026 that could
// plausibly be confused with a country: regions, income groups, lending
// categories, the World. Kept as an exact list so the test does not depend
// on the same table the feed filters with.
var govAggregateIDs = map[string]bool{
	"AFE": true, "AFR": true, "AFW": true, "ARB": true, "CEB": true, "CSS": true,
	"EAP": true, "EAR": true, "EAS": true, "ECA": true, "ECS": true, "EMU": true,
	"EUU": true, "FCS": true, "HIC": true, "HPC": true, "IBD": true, "IBT": true,
	"IDA": true, "IDB": true, "IDX": true, "INX": true, "LAC": true, "LCN": true,
	"LDC": true, "LIC": true, "LMC": true, "LMY": true, "LTE": true, "MEA": true,
	"MIC": true, "MNA": true, "NAC": true, "OED": true, "OSS": true, "PRE": true,
	"PSS": true, "PST": true, "SAS": true, "SSA": true, "SSF": true, "SST": true,
	"TEA": true, "TEC": true, "TLA": true, "TMN": true, "TSA": true, "TSS": true,
	"UMC": true, "WLD": true,
}

// TestGovName needs no network. The renames are where a country quietly
// becomes the wrong place — "Congo, Rep." searched literally lands on the
// bigger Congo — and the cases are too specific to rely on the live run
// exercising them all.
func TestGovName(t *testing.T) {
	cases := map[string]string{
		"Bahamas, The":                   "Bahamas",
		"Gambia, The":                    "Gambia",
		"Congo, Dem. Rep.":               "Democratic Republic of the Congo",
		"Congo, Rep.":                    "Congo",
		"Egypt, Arab Rep.":               "Egypt",
		"Iran, Islamic Rep.":             "Iran",
		"Korea, Dem. People's Rep.":      "North Korea",
		"Korea, Rep.":                    "South Korea",
		"Kyrgyz Republic":                "Kyrgyzstan",
		"Lao PDR":                        "Laos",
		"Micronesia, Fed. Sts.":          "Federated States of Micronesia",
		"Puerto Rico (US)":               "Puerto Rico",
		"Russian Federation":             "Russia",
		"Slovak Republic":                "Slovakia",
		"Somalia, Fed. Rep.":             "Somalia",
		"St. Kitts and Nevis":            "Saint Kitts and Nevis",
		"St. Vincent and the Grenadines": "Saint Vincent and the Grenadines",
		"Syrian Arab Republic":           "Syria",
		"Taiwan, China":                  "Taiwan",
		"Turkiye":                        "Türkiye",
		"Venezuela, RB":                  "Venezuela",
		"Viet Nam":                       "Vietnam",
		"Virgin Islands (U.S.)":          "United States Virgin Islands",
		"Yemen, Rep.":                    "Yemen",
		"Hong Kong SAR, China":           "Hong Kong",
		"Central African Republic":       "Central African Republic",
		"Dominican Republic":             "Dominican Republic",
		"Mali":                           "Mali",
	}
	for in, want := range cases {
		if got := govName(in); got != want {
			t.Errorf("govName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGovBand(t *testing.T) {
	cases := map[float64]string{
		-2.75: "fragile", -1.51: "fragile", -1.5: "fragile",
		-1.49: "unstable", -0.51: "unstable", -0.5: "unstable",
		-0.49: "moderate", 0: "moderate", 0.5: "moderate",
		0.51: "stable", 1.6: "stable",
	}
	for v, want := range cases {
		if got := govBand(v); got != want {
			t.Errorf("govBand(%v) = %q, want %q", v, got, want)
		}
	}
}

func TestGovChange(t *testing.T) {
	series := map[string]float64{"2019": 0.61, "2022": -0.2, "2024": -0.44}
	if d, ok := govChange(series, "2024"); !ok || govRound(d) != -1.05 {
		t.Errorf("govChange 2024 = %.2f %v, want -1.05 true", d, ok)
	}
	if _, ok := govChange(series, "2022"); ok {
		t.Error("govChange 2022 should be absent: 2017 is not in the series")
	}
	if _, ok := govChange(series, "x"); ok {
		t.Error("govChange on a non-year should be absent")
	}
}

// govRound must round half away from zero on BOTH sides of zero; the
// existing round2 truncates negatives toward zero, which is why this feed
// does not use it.
func TestGovRound(t *testing.T) {
	cases := map[float64]float64{-2.494: -2.49, -2.486: -2.49, -2.496: -2.5, -0.006: -0.01, 0.006: 0.01, 1.234: 1.23, 0: 0}
	for in, want := range cases {
		if got := govRound(in); got != want {
			t.Errorf("govRound(%v) = %v, want %v", in, got, want)
		}
	}
	if math.Signbit(govRound(-0.004)) {
		t.Error("govRound(-0.004) is negative zero, which serialises as \"-0\"")
	}
}
