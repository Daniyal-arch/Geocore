package feed

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// LIVE PROBES ARE OPT-IN.
//
// Every source in this package is verified against the real upstream before it
// is registered, and keeping those probes around is worth it — an API that
// changes shape underneath us is the single most common way a layer dies, and
// it dies silently. But a test that needs the internet is not a test anybody
// can run in a checkout, so `go test ./...` must not touch the network.
//
//	go test ./internal/feed/ -run TestLive -v          # skips everything
//	GEOCORE_LIVE=1 go test ./internal/feed/ -run TestLive -v
func liveOrSkip(t *testing.T) context.Context {
	t.Helper()
	if os.Getenv("GEOCORE_LIVE") == "" {
		t.Skip("set GEOCORE_LIVE=1 to probe the real upstream")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func report(t *testing.T, name string, pts []Point, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if len(pts) == 0 {
		// Not a failure in itself — a quiet day is a real answer — but it is
		// the exact symptom of a source that has stopped working, so say so
		// loudly rather than passing green.
		t.Logf("%s: NO POINTS. Quiet day, or the upstream changed shape?", name)
		return
	}
	t.Logf("%s: %d points", name, len(pts))
	for _, p := range pts[:min(4, len(pts))] {
		b, _ := json.Marshal(p.Props)
		t.Logf("  %.4f,%.4f  %s  [%s]  %s",
			p.Lat, p.Lon, p.Label, p.Time.Format(time.RFC3339), string(b))
	}
}

func TestLiveTsunami(t *testing.T) {
	pts, err := NewTsunami().Fetch(liveOrSkip(t))
	report(t, "tsunami", pts, err)
	// Both warning centres should be present; one missing means one endpoint
	// went quiet, which is the failure this layer exists to notice.
	seen := map[string]bool{}
	for _, p := range pts {
		seen[p.Props["centre"].(string)] = true
	}
	for _, c := range []string{"NTWC", "PTWC"} {
		if !seen[c] {
			t.Logf("no current message from %s", c)
		}
	}
}

func TestLiveStormReports(t *testing.T) {
	pts, err := NewStormReports().Fetch(liveOrSkip(t))
	report(t, "storm_reports", pts, err)
	for _, p := range pts {
		// The three-CSVs-in-one trap shows up here: a header row read as data
		// produces a report at latitude 0 with a kind of "lat".
		switch p.Props["kind"] {
		case "tornado", "wind", "hail":
		default:
			t.Errorf("unexpected report kind %q — did a section header parse as data?", p.Props["kind"])
		}
	}
}

func TestLiveSigmets(t *testing.T) {
	ctx := liveOrSkip(t)
	s := NewSigmets()
	pts, err := s.Fetch(ctx)
	report(t, "sigmets", pts, err)

	// Both endpoints, not just the one that happens to decode. The
	// international half silently dropped out once because a single message
	// used the plural geometry shape, and the layer still looked populated.
	scopes := map[string]int{}
	for _, p := range pts {
		scopes[p.Props["scope"].(string)]++
	}
	t.Logf("by scope: %v", scopes)
	if scopes["international"] == 0 {
		t.Error("no international SIGMETs — the isigmet endpoint failed to decode")
	}

	routes, err := s.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) != len(pts) {
		t.Errorf("every area needs an outline: %d points, %d routes", len(pts), len(routes))
	}
}

// TestClosedRing needs no network: the antimeridian is the case that cannot be
// relied on to appear in live data, and is the one that breaks visibly.
func TestClosedRing(t *testing.T) {
	ring := []Coord{{178, 10}, {-178, 10}, {-178, 20}, {178, 20}}

	segs := closedRing(ring)
	if len(segs) < 2 {
		t.Fatalf("a ring straddling 180° must be split, got %d segment(s)", len(segs))
	}
	for _, seg := range segs {
		for i := 1; i < len(seg); i++ {
			if d := seg[i][0] - seg[i-1][0]; d > 180 || d < -180 {
				t.Fatalf("segment still jumps the antimeridian: %v -> %v", seg[i-1], seg[i])
			}
		}
	}

	lat, lon := ringCentre(ring)
	if lat != 15 {
		t.Errorf("centre latitude: want 15, got %v", lat)
	}
	// Averaging +178 and -178 naively gives 0 — the Gulf of Guinea, for a
	// hazard in the Pacific.
	if lon > -179 && lon < 179 {
		t.Errorf("centre longitude should be near ±180, got %v", lon)
	}

	// A ring that does not cross stays whole.
	plain := []Coord{{10, 10}, {20, 10}, {20, 20}, {10, 20}}
	if got := closedRing(plain); len(got) != 1 {
		t.Errorf("an ordinary ring should be one segment, got %d", len(got))
	}
}

func TestSpcTimeStraddlesTheConvectiveDay(t *testing.T) {
	// The file has no dates in it. 12Z starts the day; anything before 12Z
	// belongs to the following calendar date, or a storm that has already
	// happened is stamped 24 hours in the future.
	day := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)

	evening := spcTime(day, "1853")
	if evening.Day() != 15 || evening.Hour() != 18 {
		t.Errorf("1853 should be the 15th at 18:53Z, got %s", evening)
	}
	overnight := spcTime(day, "0006")
	if overnight.Day() != 16 || overnight.Hour() != 0 {
		t.Errorf("0006 should roll to the 16th, got %s", overnight)
	}
	if !overnight.After(evening) {
		t.Errorf("an overnight report must come after an evening one: %s vs %s", overnight, evening)
	}

	// convectiveDay picks the 12Z boundary the current moment falls after.
	if got := convectiveDay(time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC)); got.Day() != 15 {
		t.Errorf("09Z belongs to the previous convective day, got %s", got)
	}
	if got := convectiveDay(time.Date(2026, 9, 16, 13, 0, 0, 0, time.UTC)); got.Day() != 16 {
		t.Errorf("13Z belongs to today's convective day, got %s", got)
	}
}

func TestTsunamiLevelReadsTheCategoryNotTheProse(t *testing.T) {
	// Every message these centres send ends with a glossary sentence naming
	// all four levels. Reading the level off the message body classifies a
	// routine "no danger" statement as a tsunami warning.
	if got := tsunamiLevel("Information"); got != "information" {
		t.Errorf("want information, got %q", got)
	}
	if got := tsunamiLevel("Warning"); got != "warning" {
		t.Errorf("want warning, got %q", got)
	}
	glossary := "An information statement indicates that an earthquake has occurred, " +
		"but does not pose a tsunami threat, or that a tsunami warning, advisory, " +
		"or watch has been issued for another section of the ocean."
	if got := tsunamiLevel(pick(tsunamiCategory, "<strong>Category:</strong> Information<br/>"+glossary)); got != "information" {
		t.Errorf("the glossary must not promote a statement to a warning, got %q", got)
	}
}

func TestLivePlaceSearch(t *testing.T) {
	ctx := liveOrSkip(t)
	ps := NewPlaceSearch()
	// A strait, a volcano, a city and a canal: none of them is an
	// administrative boundary, which is exactly what the region geocoder next
	// door refuses and what a search box is mostly asked for.
	for _, q := range []string{"Strait of Hormuz", "Etna", "Kaliningrad", "Suez Canal"} {
		got, err := ps.Lookup(ctx, q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		if len(got) == 0 {
			t.Errorf("%s: no results", q)
			continue
		}
		p := got[0]
		t.Logf("%-18s -> %.3f,%.3f [%s] %s", q, p.Lat, p.Lon, p.Kind, p.Name)
		if p.Name != "" && strings.ToLower(p.Name) == p.Name {
			t.Errorf("%s: name looks untranslated: %q", q, p.Name)
		}
	}
}
