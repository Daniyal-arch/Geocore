package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveRemittances probes the real Data360 bulk CSV end to end — see
// remittances.go's package header for why that, and not an XLSX off
// knomad.org, is what this hits.
//
// COLD START: a possible synchronous country-table refresh (if no other
// source has primed it yet) plus a 6.6 MB CSV download and the resolution of
// every economy code in it. liveOrSkip's 120 s context does not comfortably
// cover both, so a longer one is built here — the same pattern
// migrantstock_test.go and basins_test.go use for their own cold starts.
func TestLiveRemittances(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// Give the shared country table a head start so an unresolved-code log
	// line reflects a genuine miss rather than a table that simply had not
	// loaded yet — Fetch (via download) calls Refresh itself either way.
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			t.Logf("country table refresh: %v (Fetch will retry)", err)
		}
	}

	r := NewRemittances()
	start := time.Now()
	pts, err := r.Fetch(ctx)
	report(t, "remittance_corridors", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("remittance_corridors: %v", err)
	}
	if len(pts) == 0 {
		t.Fatal("no receiving countries at all — the country table or the CSV parse is broken")
	}

	routes, err := r.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("no remittance corridors at all")
	}

	year, _ := pts[0].Props["year"].(int)
	t.Logf("year=%d receivers=%d corridors(routes)=%d", year, len(pts), len(routes))

	// AGGREGATES MUST NEVER LEAK — the exact failure mode the WLD filter in
	// aggregateRemittances exists to prevent. Checked here independently of
	// that filter, by code, the same way migrantstock_test.go double-checks
	// its own aggregate filter by name.
	byCorridor := map[string]bool{}
	for _, rt := range routes {
		from, _ := rt.Props["from"].(string)
		to, _ := rt.Props["to"].(string)
		sender, _ := rt.Props["sender"].(string)
		receiver, _ := rt.Props["receiver"].(string)
		if from == "" || to == "" {
			t.Errorf("route %s: missing from/to (from=%q to=%q)", rt.ID, from, to)
			continue
		}
		if len(from) != 3 || len(to) != 3 {
			t.Errorf("route %s: from/to are not alpha-3 (from=%q to=%q)", rt.ID, from, to)
		}
		if from == remitWorldCode || to == remitWorldCode {
			t.Errorf("route %s: the World aggregate leaked into a corridor (from=%q to=%q)", rt.ID, from, to)
		}
		if from == to {
			t.Errorf("route %s: self-pair leaked (from=to=%q)", rt.ID, from)
		}
		if len(rt.Segments) != 1 || len(rt.Segments[0]) != 2 {
			t.Errorf("route %s: want one two-point segment, got %v", rt.ID, rt.Segments)
		}
		// The floor is applied to the RAW value inside aggregateRemittances,
		// before round1 rounds it to one decimal for display here — a raw
		// 50.03 (a real corridor: GBR->ZMB) correctly clears the floor but
		// displays as exactly "50.0", so the check below is <, not <=.
		usdm, ok := rt.Props["usd_millions"].(float64)
		if !ok || usdm < remitRouteMinUSDm {
			t.Errorf("route %s: usd_millions %v is not above the %.0fm floor", rt.ID, rt.Props["usd_millions"], remitRouteMinUSDm)
		}
		if yr, ok := rt.Props["year"].(int); !ok || yr < 2015 || yr > time.Now().Year() {
			t.Errorf("route %s: year %v is not a plausible vintage", rt.ID, rt.Props["year"])
		}
		if src, _ := rt.Props["source"].(string); src == "" {
			t.Errorf("route %s: no source", rt.ID)
		}
		if sender == "" || receiver == "" {
			t.Errorf("route %s: missing sender/receiver name (sender=%q receiver=%q)", rt.ID, sender, receiver)
		}
		byCorridor[from+"-"+to] = true
	}

	// USA->MEX (the world's single largest bilateral remittance corridor) is
	// the one fact anyone in the field would use to sanity-check this layer.
	if !byCorridor["USA-MEX"] {
		t.Errorf("expected corridor USA-MEX not found among %d routes", len(routes))
	}

	bands := map[string]int{}
	var topReceiver Point
	for _, p := range pts {
		iso3, _ := p.Props["iso3"].(string)
		if iso3 == remitWorldCode {
			t.Errorf("%s: the World aggregate leaked as a receiving country", p.ID)
		}
		if len(iso3) != 3 {
			t.Errorf("%s: iso3 %q is not alpha-3", p.ID, iso3)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: capital at 0,0", p.ID)
		}
		received, ok := p.Props["remittances_received_usd"].(int64)
		if !ok || received <= 0 {
			t.Errorf("%s: remittances_received_usd missing or non-positive: %v", p.ID, p.Props["remittances_received_usd"])
		}
		if topReceiver.Props == nil || received > topReceiver.Props["remittances_received_usd"].(int64) {
			topReceiver = p
		}
		share, ok := p.Props["top_sender_share_pct"].(float64)
		if !ok || share <= 0 || share > 100 {
			t.Errorf("%s: top_sender_share_pct %v outside (0, 100]", p.ID, p.Props["top_sender_share_pct"])
		}
		if ts, _ := p.Props["top_sender"].(string); ts == "" {
			t.Errorf("%s: no top_sender", p.ID)
		}
		band, _ := p.Props["dependence_band"].(string)
		if band != "captive" && band != "concentrated" && band != "diversified" {
			t.Errorf("%s: unexpected dependence_band %q", p.ID, band)
		}
		bands[band]++
	}

	// India was the world's single largest remittance recipient in the 2021
	// vintage this matrix carries ($89bn+) — the second named sanity check.
	if topName, _ := topReceiver.Props["iso3"].(string); topName != "IND" {
		t.Errorf("top receiver by remittances_received_usd is %s, want IND (India)", topName)
	}

	type ranked struct {
		label string
		usdm  float64
	}
	var all []ranked
	for _, rt := range routes {
		usdm, _ := rt.Props["usd_millions"].(float64)
		all = append(all, ranked{rt.Label, usdm})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].usdm > all[j].usdm })
	t.Logf("top 10 corridors by USD millions:")
	for _, rt := range all[:min(10, len(all))] {
		t.Logf("  %12.1f  %s", rt.usdm, rt.label)
	}

	t.Logf("receiving countries: %d", len(pts))
	t.Logf("dependence_band counts: %v", bands)
	if bands["captive"]+bands["concentrated"] == 0 {
		t.Error("no receiver cleared even the concentrated threshold — the share calculation or the thresholds are wrong")
	}
}

// synthRemitCountries is a small in-memory country table so parsing and
// aggregation logic can be exercised without a network call. Coordinates are
// each country's real capital; the point is realism, not precision.
func synthRemitCountries() *CountryTable {
	return NewCountryTableFrom([]Country{
		{ISO3: "USA", Name: "United States", Lat: 38.90, Lon: -77.03},
		{ISO3: "CAN", Name: "Canada", Lat: 45.42, Lon: -75.70},
		{ISO3: "FRA", Name: "France", Lat: 48.85, Lon: 2.35},
		{ISO3: "DEU", Name: "Germany", Lat: 52.52, Lon: 13.40},
		{ISO3: "GBR", Name: "United Kingdom", Lat: 51.51, Lon: -0.13},
		{ISO3: "SGP", Name: "Singapore", Lat: 1.35, Lon: 103.82},
		{ISO3: "IND", Name: "India", Lat: 28.61, Lon: 77.21},
		{ISO3: "ARE", Name: "United Arab Emirates", Lat: 24.47, Lon: 54.37},
		{ISO3: "MEX", Name: "Mexico", Lat: 19.43, Lon: -99.13},
		{ISO3: "GTM", Name: "Guatemala", Lat: 14.63, Lon: -90.51},
		{ISO3: "HND", Name: "Honduras", Lat: 14.10, Lon: -87.22},
	})
}

// TestAggregateRemittances exercises the WLD-aggregate trap, the self-pair
// and unresolved-code drops, the route floor/cap interaction, and all three
// dependence bands — without a network call.
func TestAggregateRemittances(t *testing.T) {
	rows := []remitRow{
		// Mexico: 8 real senders (one self-pair and two unresolved codes
		// dropped), receiving 46.2% of its TRUE total from the US — a total
		// that does NOT equal the sum of the bilateral rows below it, on
		// purpose (1300 vs. 1255), to prove the share is read from the WLD
		// row and never summed.
		{Sender: "WLD", Receiver: "MEX", Year: 2021, USDMillions: 1300},
		{Sender: "USA", Receiver: "MEX", Year: 2021, USDMillions: 600},
		{Sender: "CAN", Receiver: "MEX", Year: 2021, USDMillions: 300},
		{Sender: "FRA", Receiver: "MEX", Year: 2021, USDMillions: 100},
		{Sender: "DEU", Receiver: "MEX", Year: 2021, USDMillions: 80},
		{Sender: "GBR", Receiver: "MEX", Year: 2021, USDMillions: 60},
		{Sender: "SGP", Receiver: "MEX", Year: 2021, USDMillions: 55}, // 6th sender above the $50m floor -- cut by the top-5 cap
		{Sender: "IND", Receiver: "MEX", Year: 2021, USDMillions: 40}, // below the floor: counts toward sender_count, no route
		{Sender: "ARE", Receiver: "MEX", Year: 2021, USDMillions: 20}, // below the floor
		{Sender: "MEX", Receiver: "MEX", Year: 2021, USDMillions: 77}, // self-pair: must be dropped
		{Sender: "XXX", Receiver: "MEX", Year: 2021, USDMillions: 10}, // unresolved sender: must be dropped
		{Sender: "MEX", Receiver: "YYY", Year: 2021, USDMillions: 10}, // unresolved receiver: must be dropped

		// Guatemala: one sender at 91.7% -- captive.
		{Sender: "WLD", Receiver: "GTM", Year: 2021, USDMillions: 60},
		{Sender: "USA", Receiver: "GTM", Year: 2021, USDMillions: 55},

		// Honduras: two senders, both AT OR BELOW the $50m floor (45 and 35
		// are not > 50), so zero routes from Honduras despite it having a
		// real, resolvable receiver profile -- proves the floor is a strict
		// ">", not ">=".
		{Sender: "WLD", Receiver: "HND", Year: 2021, USDMillions: 200},
		{Sender: "USA", Receiver: "HND", Year: 2021, USDMillions: 45},
		{Sender: "MEX", Receiver: "HND", Year: 2021, USDMillions: 35},

		// France as a RECEIVER (distinct from its role as a sender to Mexico
		// above -- a country can be both): one sender at exactly 50, the
		// floor's own boundary, again producing zero routes.
		{Sender: "WLD", Receiver: "FRA", Year: 2021, USDMillions: 55},
		{Sender: "GBR", Receiver: "FRA", Year: 2021, USDMillions: 50},

		// The global grand total and a sender's own total-sent row: neither
		// is a fact about a receiving country and both must be ignored.
		{Sender: "WLD", Receiver: "WLD", Year: 2021, USDMillions: 999999},
		{Sender: "IND", Receiver: "WLD", Year: 2021, USDMillions: 12345},
	}

	agg := aggregateRemittances(rows, synthRemitCountries())

	if agg.Year != 2021 {
		t.Errorf("year = %d, want 2021", agg.Year)
	}

	byISO3 := map[string]remitReceiver{}
	for _, rc := range agg.Receivers {
		if _, dup := byISO3[rc.ISO3]; dup {
			t.Errorf("duplicate receiver %s", rc.ISO3)
		}
		byISO3[rc.ISO3] = rc
		if rc.ISO3 == "WLD" {
			t.Error("the World aggregate leaked as a receiver")
		}
	}
	if len(agg.Receivers) != 4 {
		t.Fatalf("got %d receivers, want 4 (MEX, GTM, HND, FRA): %+v", len(agg.Receivers), agg.Receivers)
	}

	mex := byISO3["MEX"]
	if mex.ReceivedUSDM != 1300 {
		t.Errorf("MEX received = %v, want 1300 (the WLD row, not the 1255 bilateral sum)", mex.ReceivedUSDM)
	}
	if mex.SenderCount != 8 {
		t.Errorf("MEX sender_count = %d, want 8 (self-pair and two unresolved codes excluded)", mex.SenderCount)
	}
	if mex.TopSenderISO3 != "USA" || mex.TopSenderSharePct != round1(100*600.0/1300.0) {
		t.Errorf("MEX top sender = %s at %.1f%%, want USA at %.1f%%", mex.TopSenderISO3, mex.TopSenderSharePct, round1(100*600.0/1300.0))
	}
	if mex.DependenceBand != "concentrated" {
		t.Errorf("MEX dependence_band = %q, want concentrated (46.2%% is >=30 and <50)", mex.DependenceBand)
	}

	gtm := byISO3["GTM"]
	if gtm.DependenceBand != "captive" || gtm.SenderCount != 1 {
		t.Errorf("GTM = %+v, want captive band, sender_count 1", gtm)
	}

	hnd := byISO3["HND"]
	if hnd.DependenceBand != "diversified" || hnd.SenderCount != 2 {
		t.Errorf("HND = %+v, want diversified band, sender_count 2", hnd)
	}

	fra := byISO3["FRA"]
	if fra.DependenceBand != "captive" || fra.SenderCount != 1 {
		t.Errorf("FRA = %+v, want captive band, sender_count 1", fra)
	}

	// Routes: MEX capped to 5 of its 6 above-floor senders (SGP dropped by
	// the cap despite clearing the floor); GTM keeps its one; HND and FRA
	// contribute none, both floor-boundary cases.
	if len(agg.Pairs) != 6 {
		t.Fatalf("got %d routes, want 6: %+v", len(agg.Pairs), agg.Pairs)
	}
	seen := map[string]bool{}
	for _, p := range agg.Pairs {
		if p.ReceiverISO3 == "WLD" || p.SenderISO3 == "WLD" {
			t.Errorf("the World aggregate leaked into a route: %+v", p)
		}
		if p.SenderISO3 == p.ReceiverISO3 {
			t.Errorf("self-pair leaked into a route: %+v", p)
		}
		if p.USDMillions <= remitRouteMinUSDm {
			t.Errorf("route at or below the floor leaked: %+v", p)
		}
		seen[p.SenderISO3+"-"+p.ReceiverISO3] = true
	}
	if seen["SGP-MEX"] {
		t.Error("SGP-MEX should have been cut by the top-5-per-receiver cap")
	}
	if !seen["USA-MEX"] || !seen["CAN-MEX"] || !seen["FRA-MEX"] || !seen["DEU-MEX"] || !seen["GBR-MEX"] {
		t.Errorf("expected MEX's top 5 senders all present, got %v", seen)
	}
	if seen["USA-HND"] || seen["MEX-HND"] {
		t.Error("HND corridors at/below the floor should not have produced routes")
	}
	if seen["GBR-FRA"] {
		t.Error("the exactly-50 FRA corridor should not have produced a route (floor is a strict '>')")
	}
}

func TestParseRemitCSV(t *testing.T) {
	csvText := `"OTHER","REF_AREA","COMP_BREAKDOWN_1","TIME_PERIOD","OBS_VALUE"
"x","USA","WB_KNOMAD_MEX","2021","52595.34"
"x","WLD","WB_KNOMAD_IND","2021","89375.15"
"x","IND","WB_KNOMAD_WLD","2021","12345.6"
"x","WLD","WB_KNOMAD_WLD","2021","781075.70"
"x","US","WB_KNOMAD_MEX","2021","1.0"
"x","USA","BADPREFIX_MEX","2021","1.0"
"x","USA","WB_KNOMAD_MEX","2021","notanumber"
`
	rows, err := parseRemitCSV([]byte(csvText))
	if err != nil {
		t.Fatalf("parseRemitCSV: %v", err)
	}
	// Four valid rows: a 2-char sender, a receiver with the wrong prefix
	// (left too long after trimming), and a non-numeric value are each
	// dropped rather than erroring the whole file.
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4: %+v", len(rows), rows)
	}
	want := remitRow{Sender: "USA", Receiver: "MEX", Year: 2021, USDMillions: 52595.34}
	if rows[0] != want {
		t.Errorf("rows[0] = %+v, want %+v", rows[0], want)
	}
	if rows[3].Sender != "WLD" || rows[3].Receiver != "WLD" {
		t.Errorf("rows[3] = %+v, want the WLD-WLD grand total row", rows[3])
	}
}

func TestParseRemitCSVBOM(t *testing.T) {
	csvText := "\xef\xbb\xbf" + `"REF_AREA","COMP_BREAKDOWN_1","TIME_PERIOD","OBS_VALUE"
"USA","WB_KNOMAD_MEX","2021","52595.34"
`
	rows, err := parseRemitCSV([]byte(csvText))
	if err != nil {
		t.Fatalf("parseRemitCSV with BOM: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
}

func TestRemitDependenceBand(t *testing.T) {
	cases := []struct {
		share float64
		want  string
	}{
		{0, "diversified"},
		{29.9, "diversified"},
		{30.0, "concentrated"},
		{35, "concentrated"},
		{49.9, "concentrated"},
		{50.0, "captive"},
		{75, "captive"},
		{100, "captive"},
	}
	for _, tc := range cases {
		if got := remitDependenceBand(tc.share); got != tc.want {
			t.Errorf("remitDependenceBand(%v) = %q, want %q", tc.share, got, tc.want)
		}
	}
}
