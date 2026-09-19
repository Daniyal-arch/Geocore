package feed

import (
	"context"
	"testing"
	"time"
)

// TestLiveIODA probes Georgia Tech's IODA API and checks the things that
// would break this layer silently: the envelope, the reduction from a stream
// of level transitions to "currently out", and the placement of both kinds
// of entity.
//
// The shared liveOrSkip budget is two minutes and a COLD run needs more: the
// region alerts call alone has taken over a minute, and every region the
// shared table has not met costs a Nominatim second. liveOrSkip is still
// what decides whether the test runs at all.
func TestLiveIODA(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	o := NewIODA()
	now := time.Now().UTC()
	from := now.Add(-iodaWindow)

	// The raw stream first, so a change in its shape is visible as such.
	total := 0
	for _, et := range []string{"country", "region"} {
		alerts, err := o.alerts(ctx, et, from, now)
		if err != nil {
			t.Fatalf("%s alerts: %v", et, err)
		}
		levels := map[string]int{}
		sources := map[string]int{}
		for _, a := range alerts {
			levels[a.Level]++
			sources[a.Datasource]++
			if a.Time == 0 || a.Entity.Code == "" {
				t.Errorf("%s alert without time or entity code: %+v", et, a)
			}
			if et == "region" && a.Entity.Attrs.CountryCode == "" {
				t.Errorf("region %q (%s) carries no country_code — regions cannot be placed without it", a.Entity.Name, a.Entity.Code)
			}
		}
		current := iodaReduce(alerts)
		t.Logf("%s: %d alerts in 24 h, levels %v, datasources %v, currently out: %d",
			et, len(alerts), levels, sources, len(current))
		total += len(alerts)
		// The default limit is 500 and the stream is ascending; exactly 500
		// is the signature of truncation, not a coincidence.
		if len(alerts) == 500 {
			t.Errorf("%s: exactly 500 alerts — the limit parameter is not being honoured", et)
		}
	}
	if total == 0 {
		t.Log("no alerts at all in 24 h — a very quiet day, or the API changed shape")
	}

	pts, err := o.Fetch(ctx)
	report(t, "ioda_outages", pts, err)

	countries, regions := 0, 0
	seen := map[string]bool{}
	for _, p := range pts {
		if seen[p.ID] {
			t.Errorf("%s appears twice — the per-entity reduction is not reducing", p.ID)
		}
		seen[p.ID] = true
		switch p.Props["entity_type"] {
		case "country":
			countries++
			if p.Props["precision"] != "country" {
				t.Errorf("%s: precision %v, want country", p.ID, p.Props["precision"])
			}
		case "region":
			regions++
			if p.Props["country"] == "" {
				t.Errorf("%s: region without a country", p.ID)
			}
		default:
			t.Errorf("%s: unexpected entity_type %v", p.ID, p.Props["entity_type"])
		}
		if p.Props["level"] == "normal" || p.Props["level"] == "" {
			t.Errorf("%s: level %q is not an outage — a cleared alert leaked through", p.ID, p.Props["level"])
		}
		if p.Props["datasource"] == "" {
			t.Errorf("%s: no datasource", p.ID)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: at null island — a failed geocode nobody checked", p.ID)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: impossible coordinates %.4f,%.4f", p.ID, p.Lat, p.Lon)
		}
		if p.Time.IsZero() || p.Time.After(now.Add(time.Minute)) {
			t.Errorf("%s: implausible start %v", p.ID, p.Time)
		}
	}
	t.Logf("placed: %d countries, %d regions", countries, regions)
	for _, p := range pts {
		if p.Props["entity_type"] == "region" {
			t.Logf("  region example: %s  %.4f,%.4f  %s  score=%v", p.Label, p.Lat, p.Lon, p.Props["precision"], p.Props["score"])
			break
		}
	}
	for _, p := range pts {
		if p.Props["entity_type"] == "country" {
			t.Logf("  country example: %s  %.4f,%.4f  %s", p.Label, p.Lat, p.Lon, p.Props["link"])
			break
		}
	}
}
