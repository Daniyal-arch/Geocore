package feed

import (
	"context"
	"testing"
	"time"
)

// TestLiveSatNOGS probes the real network.satnogs.org.
//
// A longer, private context is built here rather than relying on
// liveOrSkip's 120 s one: this is a single 3.4 MB download from a
// community-run box with no SLA, and a 120 s ceiling has been seen to be
// tight for other single-shot pulls of similar size elsewhere in this
// package (EEZ's cold start is the extreme version of the same problem).
// liveOrSkip is still used, just as the GEOCORE_LIVE gate.
func TestLiveSatNOGS(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	pts, err := NewSatNOGS().Fetch(ctx)
	report(t, "satnogs_stations", pts, err)

	// Measured at 4,481 stations total, ~207 sitting at the 0,0 sentinel and
	// dropped. A count far below that is the symptom this test exists to
	// catch: the endpoint quietly starting to paginate after all, or the
	// schema changing shape under `format=json`.
	if len(pts) < 2000 {
		t.Fatalf("only %d stations with coordinates; expected several thousand", len(pts))
	}

	byStatus := map[string]int{}
	ids := map[string]bool{}
	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true

		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinate out of range %v,%v", p.ID, p.Lat, p.Lon)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: sitting at 0,0 — the Null Island filter let one through", p.ID)
		}

		status, _ := p.Props["status"].(string)
		switch status {
		case "Online", "Testing", "Offline":
		default:
			t.Errorf("%s: unexpected status %q", p.ID, status)
		}
		byStatus[status]++

		if p.Props["precision"] != "station coordinates as registered by the owner" {
			t.Errorf("%s: precision prop missing or altered: %v", p.ID, p.Props["precision"])
		}
		if p.Props["source"] != "SatNOGS Network, CC BY-SA 4.0" {
			t.Errorf("%s: source prop missing or altered: %v", p.ID, p.Props["source"])
		}
		if _, ok := p.Props["station_id"].(int); !ok {
			t.Errorf("%s: station_id missing or wrong type: %v", p.ID, p.Props["station_id"])
		}
		if _, ok := p.Props["antennas"].(string); !ok {
			t.Errorf("%s: antennas summary missing or wrong type", p.ID)
		}
		// last_seen must be present as a key even when its value is null —
		// see the doc comment on satnogsStation.LastSeen.
		if _, ok := p.Props["last_seen"]; !ok {
			t.Errorf("%s: last_seen key absent (should be present, possibly null)", p.ID)
		}
	}
	t.Logf("by status: %v", byStatus)
	if byStatus["Online"] == 0 {
		t.Error("no Online stations at all — the status field may have changed shape")
	}

	for _, p := range pts[:min(3, len(pts))] {
		t.Logf("example: %s  %.4f,%.4f  %q  status=%v antennas=%v obs=%v last_seen=%v",
			p.ID, p.Lat, p.Lon, p.Label,
			p.Props["status"], p.Props["antennas"], p.Props["observations"], p.Props["last_seen"])
	}
}
