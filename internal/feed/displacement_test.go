package feed

import (
	"context"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestLiveDisplacement pulls the real IDMC IDU 180-day feed.
//
//	GEOCORE_LIVE=1 go test ./internal/feed/ -run TestLiveDisplacement -v -count=1
//
// liveOrSkip's shared 120-second budget is replaced with a longer one of its
// own: the cold download alone was measured at anywhere from 15 s to over
// 60 s across repeated live runs (see the NewDisplacement comment), because
// the redirect target is a freshly-signed S3 object generated per request,
// not a warm CDN edge — and that is before ~4,000 records get decoded.
//
// The assertions target the ways this feed dies quietly: a figure that
// decoded as the wrong type, a displacement_type outside the two the
// upstream actually uses, an event dated outside the window its own URL
// promises, or the licence trap silently dropped from "source".
func TestLiveDisplacement(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	key := os.Getenv("IDMC_CLIENT_ID")
	if key == "" {
		t.Skip("IDMC_CLIENT_ID not set; register one at internal-displacement.org/database/displacement-data")
	}
	pts, err := NewDisplacement(key).Fetch(ctx)
	report(t, "displacement_events", pts, err)
	if len(pts) == 0 {
		return
	}

	ids := map[string]bool{}
	byType := map[string]int{}
	byCountryFigure := map[string]int{}

	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s — dedupe on record id failed", p.ID)
		}
		ids[p.ID] = true

		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at null island", p.ID)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinate off the planet: %.4f,%.4f", p.ID, p.Lat, p.Lon)
		}

		typ, _ := p.Props["displacement_type"].(string)
		if typ != "Conflict" && typ != "Disaster" {
			t.Errorf("%s: displacement_type %q, want Conflict or Disaster", p.ID, typ)
		}
		byType[typ]++

		figure, ok := p.Props["figure"].(int)
		if !ok || figure <= 0 {
			t.Errorf("%s: figure %v, want a positive int", p.ID, p.Props["figure"])
		}

		country, _ := p.Props["country"].(string)
		if country == "" {
			t.Errorf("%s: no country", p.ID)
		}
		byCountryFigure[country] += figure

		if iso, ok := p.Props["iso3"].(string); !ok || iso == "" {
			t.Errorf("%s: no iso3", p.ID)
		}
		if event, ok := p.Props["event"].(string); !ok || event == "" {
			t.Errorf("%s: no event name", p.ID)
		}
		if p.Props["precision"] != "event location as reported by IDMC" {
			t.Errorf("%s: precision %v", p.ID, p.Props["precision"])
		}

		// The licence trap: this must survive onto every point, not live only
		// in a source comment nobody reads at the point of reuse.
		src, _ := p.Props["source"].(string)
		low := strings.ToLower(src)
		if !strings.Contains(low, "non-commercial") || !strings.Contains(src, "CC BY-NC-SA") {
			t.Errorf("%s: source %q does not carry the non-commercial licence trap", p.ID, src)
		}

		// The URL is last-180-days; a wide but bounded slack covers clock
		// skew and same-day reporting lag without masking a genuinely stale
		// feed.
		if age := time.Since(p.Time); age > 200*24*time.Hour || age < -48*time.Hour {
			t.Errorf("%s: event time %s outside the 180-day window", p.ID, p.Time)
		}
	}

	if byType["Conflict"] == 0 || byType["Disaster"] == 0 {
		t.Errorf("expected both Conflict and Disaster events, got %v", byType)
	}

	type ranked struct {
		country string
		figure  int
	}
	top := make([]ranked, 0, len(byCountryFigure))
	for c, f := range byCountryFigure {
		top = append(top, ranked{c, f})
	}
	sort.Slice(top, func(i, j int) bool { return top[i].figure > top[j].figure })

	byFigureDesc := append([]Point(nil), pts...)
	sort.Slice(byFigureDesc, func(i, j int) bool {
		fi, _ := byFigureDesc[i].Props["figure"].(int)
		fj, _ := byFigureDesc[j].Props["figure"].(int)
		return fi > fj
	})

	t.Logf("%d events; by type: %v", len(pts), byType)
	t.Logf("top 5 countries by total figure:")
	for _, r := range top[:min(5, len(top))] {
		t.Logf("  %10s  %s", commas(int64(r.figure)), r.country)
	}
	t.Logf("three examples (largest by figure):")
	for _, p := range byFigureDesc[:min(3, len(byFigureDesc))] {
		t.Logf("  %s", p.Label)
	}
}
