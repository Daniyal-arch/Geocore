package feed

import (
	"context"
	"fmt"
	"math"
	"sort"
	"testing"
)

// TestLiveWaterLevels probes the real CO-OPS API.
//
// The thing most worth catching here is not "did it return points" but "is the
// number right". Surge is a DIFFERENCE between two separate API products, and
// every way it goes wrong produces plausible-looking output: a datum mismatch
// shifts every station by a constant, a timestamp mismatch adds a slice of the
// tide's slope, and a silent HTTP-200 error empties one station without
// emptying the layer. All three are checked below.
func TestLiveWaterLevels(t *testing.T) {
	// liveOrSkip gates on GEOCORE_LIVE and hands back a two-minute context. A
	// COLD run of this feed does not fit in two minutes, and is not meant to:
	// it declares Timeout() of four minutes because a first poll has to build
	// the prediction table — ~62 deliberately paced requests — before it fetches
	// a single observation. So gate on liveOrSkip, then give Fetch the budget
	// the source itself asks for.
	//
	// This is not a detail. The first run of this test used the two-minute
	// context, died mid-fan-out, and PASSED: the stations are polled in region
	// order, so Alaska and the Pacific were simply never reached and the series
	// step ran against an already-cancelled context. A half-finished poll grades
	// as a quiet day unless you make it impossible.
	liveOrSkip(t)
	wl := NewWaterLevels()
	ctx, cancel := context.WithTimeout(context.Background(), wl.Timeout())
	defer cancel()

	pts, err := wl.Fetch(ctx)
	report(t, "water_levels", pts, err)
	if len(pts) == 0 {
		return
	}

	regions := map[string]int{}
	states := map[string]bool{}
	withSeries := 0

	for _, p := range pts {
		id := p.Props["station"]

		// Every point must carry the surge claim itself. A point without it is
		// a gauge reading dressed up as a surge reading.
		obs, okO := p.Props["observed_m"].(float64)
		pred, okP := p.Props["predicted_m"].(float64)
		surge, okS := p.Props["surge_m"].(float64)
		if !okO || !okP || !okS {
			t.Errorf("station %v: missing observed/predicted/surge: %v", id, p.Props)
			continue
		}

		// The arithmetic, restated. This catches a future refactor that fills
		// surge_m from something other than these two numbers.
		if d := math.Abs((obs - pred) - surge); d > 0.002 {
			t.Errorf("station %v: surge %.3f != observed %.3f - predicted %.3f", id, surge, obs, pred)
		}

		// A DATUM MISMATCH IS THE FAILURE THIS CATCHES. Observation and
		// prediction must both be MLLW; if one silently came back on a
		// different datum the residual picks up the offset between them, which
		// is typically one to several metres and never goes away. Real surge
		// outside a landfalling hurricane is a few tens of centimetres, and
		// even Katrina's record was under 9 m.
		if math.Abs(surge) > 5 {
			t.Errorf("station %v: implausible surge %.3f m — datum mismatch?", id, surge)
		}

		if p.Props["precision"] != "tide gauge, surveyed position" {
			t.Errorf("station %v: wrong precision %v", id, p.Props["precision"])
		}
		if p.Props["datum"] != "MLLW" {
			t.Errorf("station %v: wrong datum %v", id, p.Props["datum"])
		}
		if want := coopsSurgeState(surge); p.Props["surge_state"] != want {
			t.Errorf("station %v: surge_state %v, want %v", id, p.Props["surge_state"], want)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("station %v: null island", id)
		}
		if p.Time.IsZero() {
			t.Errorf("station %v: no observation time", id)
		}

		if r, ok := p.Props["region"].(string); ok {
			regions[r]++
		}
		if s, ok := p.Props["state"].(string); ok {
			states[s] = true
		}

		if s, ok := p.Props["series"].(map[string]float64); ok {
			withSeries++
			if p.Props["series_unit"] != "surge, m" {
				t.Errorf("station %v: series without the right unit: %v", id, p.Props["series_unit"])
			}
			if len(s) < 2 {
				t.Errorf("station %v: a one-point series is not a series", id)
			}
			for k, v := range s {
				if math.Abs(v) > 5 {
					t.Errorf("station %v: implausible surge %.3f in series at %s", id, v, k)
				}
			}
		}
	}

	// COVERAGE IS PART OF THE CLAIM. This layer deliberately polls a subset, so
	// the thing that can quietly rot is a whole coast dropping out — which is
	// exactly what happened during development when a burst of requests got the
	// client throttled and every Pacific station returned 403.
	t.Logf("by region: %v", regions)
	t.Logf("%d states/territories, %d stations with a surge series", len(states), withSeries)
	// EVERY region, not a hand-picked few. The first version of this check
	// listed four coasts and passed while Alaska and the Pacific were empty.
	for _, r := range coopsRegions {
		if regions[r.name] == 0 {
			t.Errorf("no stations reporting in region %q — throttled, cancelled, or the selection broke?", r.name)
		}
	}
	if len(pts) < 25 {
		t.Errorf("only %d stations reporting; expected ~50+ of the selected set", len(pts))
	}

	// The headline: where is the water furthest from where the moon says it
	// should be? On a calm day these are tens of centimetres; during a
	// hurricane the top of this list is the story.
	sorted := append([]Point(nil), pts...)
	sort.Slice(sorted, func(i, j int) bool {
		return math.Abs(sorted[i].Props["surge_m"].(float64)) > math.Abs(sorted[j].Props["surge_m"].(float64))
	})
	t.Log("largest departures from prediction:")
	for _, p := range sorted[:min(8, len(sorted))] {
		t.Logf("  %+.3f m  obs %.3f / pred %.3f  %-34s %v",
			p.Props["surge_m"], p.Props["observed_m"], p.Props["predicted_m"],
			p.Label, p.Props["region"])
	}

	// Print one surge history in full. The series is the part a reader can
	// sanity-check by eye — surge drifting smoothly over two days is physical,
	// a sawtooth between buckets means the prediction is being matched to the
	// wrong minute and the tide's slope is leaking into the residual.
	for _, p := range sorted {
		s, ok := p.Props["series"].(map[string]float64)
		if !ok {
			continue
		}
		keys := make([]string, 0, len(s))
		for k := range s {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Logf("48-hour surge at %s (%s):", p.Label, p.Props["series_unit"])
		for _, k := range keys {
			t.Logf("    %s  %+.3f", k, s[k])
		}
		break
	}
}

// TestCoopsPredAtMatchesTheStamp pins the single most dangerous arithmetic in
// this feed, and needs no network.
//
// The observation and the prediction come from two different requests. The
// prediction response runs a few six-minute steps INTO THE FUTURE while the
// observation lags behind, so "the last prediction" and "the prediction now"
// are routinely different numbers. Taking the wrong one does not fail — it
// quietly reports the tide's slope as storm surge.
func TestCoopsPredAtMatchesTheStamp(t *testing.T) {
	// Anchorage-like: a fast tide, ~0.12 m per six-minute step.
	pred := map[string]float64{
		"2026-09-17 11:36": 3.281,
		"2026-09-17 11:42": 3.161,
		"2026-09-17 11:48": 3.042,
		"2026-09-17 11:54": 2.923,
	}
	got, ok := coopsPredAt(pred, "2026-09-17 11:48")
	if !ok || got != 3.042 {
		t.Fatalf("exact match: got %v (%v), want 3.042", got, ok)
	}

	// The naive version — last entry in the response — against an observation
	// stamped 11:48. The error is bigger than most real surges.
	if err := math.Abs(2.923 - got); err < 0.1 {
		t.Fatalf("test is not exercising the trap: error only %.3f", err)
	}

	// One step off the grid is tolerated.
	if _, ok := coopsPredAt(pred, "2026-09-17 11:51"); ok {
		t.Error("11:51 is not in the table and is not within one step of a key")
	}
	if v, ok := coopsPredAt(map[string]float64{"2026-09-17 12:00": 2.8}, "2026-09-17 11:54"); !ok || v != 2.8 {
		t.Errorf("neighbour lookup should find the next step: got %v (%v)", v, ok)
	}

	// Beyond one step, no surge beats a wrong surge.
	if _, ok := coopsPredAt(pred, "2026-09-17 14:00"); ok {
		t.Error("a two-hour gap must not resolve to a prediction")
	}
	if _, ok := coopsPredAt(pred, "garbage"); ok {
		t.Error("an unparseable stamp must not resolve")
	}
}

// TestCoopsSelectBoundsTheFanOut checks the thing that protects the upstream:
// the selection must stay small, skip the Great Lakes, and not spend a whole
// region's quota on one harbour.
func TestCoopsSelectBoundsTheFanOut(t *testing.T) {
	var meta coopsMeta
	add := func(id, state string, lat, lon float64, greatLakes bool, aff string) {
		meta.Stations = append(meta.Stations, struct {
			ID           string  `json:"id"`
			Name         string  `json:"name"`
			State        string  `json:"state"`
			Lat          float64 `json:"lat"`
			Lng          float64 `json:"lng"`
			GreatLakes   bool    `json:"greatlakes"`
			Affiliations string  `json:"affiliations"`
		}{ID: id, Name: "gauge " + id, State: state, Lat: lat, Lng: lon,
			GreatLakes: greatLakes, Affiliations: aff})
	}

	// Thirty gauges inside one ship channel, ~1 km apart — the Houston case.
	for i := 0; i < 30; i++ {
		add(fmt.Sprintf("87700%02d", i), "TX", 29.5+float64(i)*0.01, -94.9, false, "PORTS")
	}
	// Two genuinely separate places on the same coast.
	add("8770001", "LA", 29.2, -90.5, false, "NWLON")
	add("8770002", "FL", 27.9, -82.4, false, "NWLON")
	// Great Lakes: no MLLW and no predictions, so surge cannot be computed.
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("90870%02d", i), "NY", 43.0+float64(i)*0.5, -79.0, true, "NWLON")
	}

	sel := coopsSelect(meta)
	if len(sel) == 0 {
		t.Fatal("selected nothing")
	}
	for _, s := range sel {
		if s.Region != "gulf" && s.Region != "midatlantic" {
			t.Errorf("unexpected region %q", s.Region)
		}
		if s.State == "NY" {
			t.Errorf("station %s is a Great Lakes gauge and has no surge to report", s.ID)
		}
	}

	// The ship-channel cluster spans ~33 km, so 25 km separation should admit
	// very few of it — certainly not all thirty.
	channel := 0
	for _, s := range sel {
		if s.Lon == -94.9 {
			channel++
		}
	}
	if channel > 4 {
		t.Errorf("took %d gauges from one ship channel; thinning is not working", channel)
	}
	t.Logf("selected %d stations, %d from the clustered channel", len(sel), channel)

	// And the whole point: the fan-out is bounded by the quotas, not by how
	// many gauges the network happens to have.
	total := 0
	for _, r := range coopsRegions {
		total += r.quota
	}
	if len(sel) > total {
		t.Errorf("selected %d stations, above the total quota %d", len(sel), total)
	}
	t.Logf("one poll costs at most %d observation requests (+%d series)", total, coopsSeriesMax)
}
