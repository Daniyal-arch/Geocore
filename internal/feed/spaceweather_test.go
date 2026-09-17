package feed

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestLiveSpaceWeather probes the real SWPC endpoints.
//
// The failure this is really watching for is not a dead endpoint — that is
// loud — but the header row of a CSV-in-JSON product being read as data, which
// publishes a perfectly plausible Kp of 0.00 on the day of a storm. Hence the
// range assertions on the series as well as on the headline value.
func TestLiveSpaceWeather(t *testing.T) {
	ctx := liveOrSkip(t)
	sw := NewSpaceWeather()

	pts, err := sw.Fetch(ctx)
	if err != nil {
		t.Fatalf("space_weather: %v", err)
	}
	// EMPTY IS CORRECT, not a failure: a planetary index has nowhere to stand
	// on a globe. If this ever returns points, somebody has invented a
	// coordinate.
	if len(pts) != 0 {
		t.Errorf("a gauge source must return no points, got %d", len(pts))
	}

	raw := sw.Elements()
	if len(raw) == 0 {
		t.Fatal("nothing published through Elements() — the desk would be empty")
	}
	var gauges []Gauge
	if err := json.Unmarshal(raw, &gauges); err != nil {
		t.Fatalf("decode elements: %v", err)
	}
	if len(gauges) == 0 {
		t.Fatal("no gauges")
	}

	var kp *Gauge
	alerts := 0
	haveCondition := false
	for i := range gauges {
		g := &gauges[i]
		t.Logf("  %-24s %-10s %8.2f %-6s series=%2d  %s",
			g.ID, g.Unit, g.Value, g.Unit, len(g.Series), g.Label)
		if g.Note != "" {
			t.Logf("      note: %s", g.Note)
		}
		switch {
		case g.ID == kpGaugeID:
			kp = g
		case g.ID == conditionGaugeID:
			haveCondition = true
		case strings.HasPrefix(g.ID, alertGaugePrefix):
			alerts++
		}
	}

	if kp == nil {
		t.Fatal("no Kp gauge — the K-index product changed shape")
	}
	// Kp IS DEFINED ON 0-9. Anything outside it is a parse failure wearing a
	// number: a header row read as data, or a column index off by one.
	if kp.Value < 0 || kp.Value > 9 {
		t.Errorf("Kp %.2f is outside 0-9 — header row read as data?", kp.Value)
	}
	if kp.Unit != "Kp" {
		t.Errorf("Kp needs its unit for the client to draw bars, got %q", kp.Unit)
	}
	if len(kp.Series) < 2 {
		t.Errorf("Kp needs a series to draw a sparkline, got %d points", len(kp.Series))
	}
	for period, v := range kp.Series {
		if v < 0 || v > 9 {
			t.Errorf("Kp series %q = %v, outside 0-9 — header row read as data?", period, v)
		}
	}
	// A nil change is legitimate: changePct gives up when the previous period
	// is zero, and a Kp of exactly 0.00 is a real quiet reading.
	if kp.Change == nil {
		t.Logf("no change_pct — the previous period was 0.00, which is quiet, not broken")
	}
	if kp.At.IsZero() || time.Since(kp.At) > 12*time.Hour {
		t.Errorf("latest Kp is stamped %s — stale, or the time column was misread", kp.At)
	}
	if !haveCondition {
		t.Error("no condition line — the reader gets a number with no meaning attached")
	}
	t.Logf("storm-grade alerts in the last %v: %d", swAlertWindow, alerts)
}

// TestKpProductHandlesBothShapes needs no network, and guards the trap that
// matters: SWPC serves this product as CSV-in-JSON (header row first, every
// value a string) AND as typed objects, and has switched between them. Both
// must yield the same two observations, and the header must never become one.
func TestKpProductHandlesBothShapes(t *testing.T) {
	table := []byte(`[["time_tag","Kp","a_running","station_count"],
	  ["2026-09-17 00:00:00.000","3.00","15","8"],
	  ["2026-09-17 03:00:00.000","1.67","6","8"]]`)
	objects := []byte(`[{"time_tag":"2026-09-17T00:00:00","Kp":3.00,"a_running":15,"station_count":8},
	  {"time_tag":"2026-09-17T03:00:00","Kp":1.67,"a_running":6,"station_count":8}]`)

	for name, body := range map[string][]byte{"csv-in-json": table, "objects": objects} {
		got, err := parseKpProduct(body)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// THREE rows in the table form, TWO observations. The header is not one.
		if len(got) != 2 {
			t.Fatalf("%s: want 2 samples, got %d — header row read as data?", name, len(got))
		}
		if got[0].kp != 3.00 || got[1].kp != 1.67 {
			t.Errorf("%s: want 3.00 then 1.67, got %.2f then %.2f", name, got[0].kp, got[1].kp)
		}
		// Sorted oldest first, so the sparkline and changePct read forwards.
		if !got[0].at.Before(got[1].at) {
			t.Errorf("%s: samples out of order: %s then %s", name, got[0].at, got[1].at)
		}
		if got[0].at.Hour() != 0 || got[0].at.Location() != time.UTC {
			t.Errorf("%s: want 00Z UTC, got %s", name, got[0].at)
		}
	}

	// Columns are found by NAME, not position: SWPC reordering them must not
	// silently publish the running A-index as a Kp.
	reordered := []byte(`[["station_count","a_running","Kp","time_tag"],
	  ["8","15","3.00","2026-09-17 00:00:00.000"]]`)
	got, err := parseKpProduct(reordered)
	if err != nil {
		t.Fatalf("reordered: %v", err)
	}
	if len(got) != 1 || got[0].kp != 3.00 {
		t.Errorf("reordered: want one sample of 3.00, got %+v", got)
	}

	// A header and nothing else must be an ERROR, not a silent empty answer
	// that leaves the last good gauge on the desk looking current.
	if _, err := parseKpProduct([]byte(`[["time_tag","Kp"]]`)); err == nil {
		t.Error("a header-only product should fail, not parse to nothing")
	}
}

// TestAlertGaugesReadTheScaleNotTheNoise: two thirds of alerts.json is
// specialist housekeeping, and one of the storm-grade messages is a
// CANCELLATION that repeats the words of the warning it cancels.
func TestAlertGaugesReadTheScaleNotTheNoise(t *testing.T) {
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	body := []byte(`[
	  {"product_id":"K05A","issue_datetime":"2026-09-16 17:51:10.343",
	   "message":"Space Weather Message Code: ALTK05\r\nSerial Number: 2049\r\n\r\nALERT: Geomagnetic K-index of 5 \nThreshold Reached: 2026 Sep 16 1744 UTC\r\nNOAA Scale: G1 - Minor"},
	  {"product_id":"A30F","issue_datetime":"2026-09-15 21:01:32.307",
	   "message":"Space Weather Message Code: WATA30\r\n\r\nCANCEL WATCH: Geomagnetic Storm Category G2 Predicted \r\nConditions no longer warrant watch criteria."},
	  {"product_id":"EF3A","issue_datetime":"2026-09-16 18:00:00.000",
	   "message":"CONTINUED ALERT: Electron 2MeV Integral Flux exceeded 1,000pfu\r\nContinuation of Serial Number: 1\r\n"},
	  {"product_id":"K04W","issue_datetime":"2026-09-16 19:00:00.000",
	   "message":"WARNING: Geomagnetic K-index of 4 expected\r\nValid From: 2026 Sep 16 1900 UTC"},
	  {"product_id":"K05A","issue_datetime":"2026-08-01 00:00:00.000",
	   "message":"ALERT: Geomagnetic K-index of 7 \r\nNOAA Scale: G3 - Strong"}
	]`)

	got, err := alertGauges(body, now)
	if err != nil {
		t.Fatalf("alerts: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 storm-grade rows, got %d: %+v", len(got), got)
	}
	for _, g := range got {
		t.Logf("  %s  %s  (%s)", g.ID, g.Label, g.Note)
		if g.Unit != "headline" {
			t.Errorf("an alert row has no value; unit must be headline, got %q", g.Unit)
		}
	}

	// Newest first, and gaugeSet sorts by id, so the ids must order that way.
	if got[0].ID >= got[1].ID {
		t.Errorf("ids must sort newest-first: %s then %s", got[0].ID, got[1].ID)
	}
	// The K-index alert says nothing about G1 in its headline; the row must.
	if !strings.Contains(got[0].Label, "G1") {
		t.Errorf("a K-index-of-5 row must name the storm level, got %q", got[0].Label)
	}
	// THE CANCELLATION TRAP: a cancel must never read as an active warning.
	if !strings.HasPrefix(got[1].Label, "Cancel watch:") {
		t.Errorf("a cancellation must announce itself, got %q", got[1].Label)
	}
	// The electron flux and the K-index-of-4 are below storm threshold, and
	// the G3 from six weeks ago is history rather than news.
	for _, g := range got {
		if strings.Contains(g.Label, "Electron") || strings.Contains(g.Label, "of 4") {
			t.Errorf("specialist traffic leaked onto the desk: %q", g.Label)
		}
		if now.Sub(g.At) > swAlertWindow {
			t.Errorf("stale alert presented as current: %s (%s)", g.Label, g.At)
		}
	}
}

// TestKpStormLevel: the mapping is the difference between a number and a
// meaning, and its floor is the part that is easy to get wrong.
func TestKpStormLevel(t *testing.T) {
	cases := []struct {
		kp    float64
		level int
		word  string
	}{
		{0.00, 0, "quiet"},
		{2.67, 0, "quiet"},
		{3.00, 0, "unsettled"},
		{4.00, 0, "active"},
		// Kp ARRIVES IN THIRDS and 4.67 is not a storm — rounding it up to 5
		// would announce a G1 that SWPC has not declared.
		{4.67, 0, "active"},
		{5.00, 1, "minor"},
		{6.33, 2, "moderate"},
		{7.00, 3, "strong"},
		{8.67, 4, "severe"},
		{9.00, 5, "extreme"},
	}
	for _, c := range cases {
		level, word := kpStormLevel(c.kp)
		if level != c.level || word != c.word {
			t.Errorf("Kp %.2f: want G%d %s, got G%d %s", c.kp, c.level, c.word, level, word)
		}
	}
	if got := conditionText(6.00, 2, "moderate"); !strings.Contains(got, "G2") {
		t.Errorf("the condition line must name the G level, got %q", got)
	}
	if got := conditionText(1.67, 0, "quiet"); strings.Contains(got, "G0") {
		t.Errorf("below threshold there is no storm to name, got %q", got)
	}
}
