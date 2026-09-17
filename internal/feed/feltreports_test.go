package feed

import (
	"math"
	"testing"
	"time"
)

// TestLiveFeltReports probes the real EMSC testimonies service.
//
// It uses liveOrSkip from feed_test.go, so it is inert unless GEOCORE_LIVE=1:
//
//	GEOCORE_LIVE=1 go test ./internal/feed/ -run TestLiveFeltReports -v -count=1
//
// The assertions are aimed at the ways this particular feed can die QUIETLY.
// A feed that returns zero points announces itself; one that returns three
// hundred points with every testimony count silently zero, or every quake
// seven kilometres in the sky, looks perfectly healthy on a globe.
func TestLiveFeltReports(t *testing.T) {
	ctx := liveOrSkip(t)

	f := NewFeltReports()
	pts, err := f.Fetch(ctx)
	report(t, "felt_reports", pts, err)
	if len(pts) == 0 {
		return
	}

	var (
		withCount, withIntensity, withRadius, withSeries, withFirst int
		maxCount                                                    int
		periods                                                     = map[string]bool{}
	)

	for _, p := range pts {
		// COORDINATES. The epicentre is the one thing that must never be
		// invented, and 0,0 is what an unparsed number looks like.
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: null island — did a coordinate fail to parse?", p.ID)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinate off the planet: %.4f,%.4f", p.ID, p.Lat, p.Lon)
		}

		// ALTITUDE. The trap emsc.go documents, in its mirror image: ev_depth
		// here is POSITIVE kilometres and has to be negated. A positive
		// altitude means the negation was dropped and every earthquake is
		// floating above the ground.
		if p.Alt == nil {
			t.Errorf("%s: no altitude", p.ID)
		} else if *p.Alt > 0 {
			t.Errorf("%s: altitude %.0f m is ABOVE ground — depth sign flipped", p.ID, *p.Alt)
		}

		// THE HEADLINE. This layer's entire claim is the testimony count; a
		// point without one is an EMSC quake layer with extra steps.
		n, ok := p.Props["testimonies"].(int)
		if !ok {
			t.Errorf("%s: no testimony count", p.ID)
			continue
		}
		if n < 1 {
			t.Errorf("%s: %d testimonies — this endpoint only lists felt events", p.ID, n)
		}
		withCount++
		if n > maxCount {
			maxCount = n
		}

		// TIME. A week's window, with a little slack for clock skew; a
		// timestamp far in the past means feltTime silently failed and
		// substituted time.Now, or worse, did not.
		if age := time.Since(p.Time); age > 8*24*time.Hour || age < -time.Hour {
			t.Errorf("%s: event time %s is outside the requested window", p.ID, p.Time)
		}

		if p.Props["precision"] == nil {
			t.Errorf("%s: every point must say what its coordinate means", p.ID)
		}

		if v, ok := p.Props["felt_intensity"].(float64); ok {
			withIntensity++
			// EMS-98 runs I to XII. The corrected scale tops out at 11.0.
			if v < 1 || v > 12 {
				t.Errorf("%s: felt intensity %.1f is off the EMS-98 scale", p.ID, v)
			}
		}
		if v, ok := p.Props["felt_radius_km"].(float64); ok {
			withRadius++
			// Half the planet's circumference. Anything near it means the
			// haversine or the lon/lat column order is wrong.
			if v < 0 || v > 20000 {
				t.Errorf("%s: felt radius %.0f km is impossible", p.ID, v)
			}
		}
		if v, ok := p.Props["first_report_min"].(float64); ok {
			withFirst++
			if v < 0 {
				t.Errorf("%s: first report %.1f min BEFORE the quake", p.ID, v)
			}
		}

		if s, ok := p.Props["series"].(map[string]float64); ok {
			withSeries++
			if p.Props["series_unit"] == nil {
				t.Errorf("%s: series without series_unit gets no label in the panel", p.ID)
			}
			var total float64
			for k, v := range s {
				periods[k] = true
				if v < 0 {
					t.Errorf("%s: negative count in bin %q", p.ID, k)
				}
				total += v
			}
			if total < feltSeriesMin {
				t.Errorf("%s: series of %.0f reports is below the %d minimum",
					p.ID, total, feltSeriesMin)
			}
		}
	}

	t.Logf("counts=%d  intensity=%d  radius=%d  first_report=%d  series=%d  busiest=%d testimonies",
		withCount, withIntensity, withRadius, withFirst, withSeries, maxCount)
	t.Logf("series periods seen: %v", periods)

	// The enrichment is allowed to be absent — the bundle is cached and may
	// legitimately fail — but if it is absent EVERY time, that is the silent
	// failure worth shouting about rather than passing green.
	if withRadius == 0 {
		t.Log("NO testimony detail at all: the bundle failed, or every event " +
			"is newer than the cache TTL. Re-run; if it persists the ZIP " +
			"shape or the CSV columns have changed.")
	}

	// THE WHOLE POINT OF THE LAYER, asserted rather than assumed: the
	// most-felt earthquake is routinely not the biggest one. This is a log,
	// not a failure — a week where the two happen to agree is possible — but
	// if it never fires the layer has stopped being different from emsc.go.
	var topFelt, topMag Point
	for _, p := range pts {
		if n, _ := p.Props["testimonies"].(int); n > 0 {
			if c, _ := topFelt.Props["testimonies"].(int); n > c {
				topFelt = p
			}
		}
		if m, _ := p.Props["magnitude"].(float64); m > 0 {
			if c, _ := topMag.Props["magnitude"].(float64); m > c {
				topMag = p
			}
		}
	}
	if topFelt.ID != "" && topMag.ID != "" {
		fm, _ := topFelt.Props["magnitude"].(float64)
		mm, _ := topMag.Props["magnitude"].(float64)
		fn, _ := topFelt.Props["testimonies"].(int)
		mn, _ := topMag.Props["testimonies"].(int)
		t.Logf("most FELT: %s (M%.1f, %d reports)", topFelt.Label, fm, fn)
		t.Logf("most  BIG: %s (M%.1f, %d reports)", topMag.Label, mm, mn)
		if topFelt.ID != topMag.ID && fm < mm {
			t.Logf("ranking differs from a magnitude layer by %.1f magnitude units "+
				"— this is the layer earning its place", mm-fm)
		}
	}
}

// TestFeltSeriesKeysSortChronologically needs no network. Lexicographic order
// is what symbols.ts applies to period keys, and a set of labels that sorts
// wrong produces a curve that reads backwards with no error anywhere — the
// failure this file most wants to catch and the one live data cannot.
func TestFeltSeriesKeysSortChronologically(t *testing.T) {
	mins := []float64{0, 4.9, 5, 14.9, 15, 59.9, 60, 600}
	var last string
	var seen []string
	for _, m := range mins {
		k := feltBin(m)
		if k == last {
			continue
		}
		if last != "" && k < last {
			t.Errorf("bin %q (%.1f min) sorts BEFORE %q — the period selector "+
				"would list the curve out of order", k, m, last)
		}
		last = k
		seen = append(seen, k)
	}
	if len(seen) != 4 {
		t.Errorf("want 4 distinct bins across 0-600 min, got %d: %v", len(seen), seen)
	}
}

// TestFeltTimeIsNotRFC3339 pins the two timestamp shapes this service uses and
// the pandas NaT that older testimony rows carry.
func TestFeltTimeIsNotRFC3339(t *testing.T) {
	got, ok := feltTime("2026-09-17T07:09:27.190 UTC")
	if !ok {
		t.Fatal("the search endpoint's own timestamp format failed to parse")
	}
	if got.Year() != 2026 || got.Month() != time.September || got.Day() != 17 || got.Hour() != 7 {
		t.Errorf("parsed to the wrong instant: %s", got)
	}
	if _, ok := feltTime("2026-09-10T12:28:22.000 UTC"); !ok {
		t.Error("the testimony CSV's timestamp format failed to parse")
	}
	// NaT is not a time and must not become the zero time, which would date a
	// report to the year 1 and put it 2000 years before the earthquake.
	if _, ok := feltTime("NaT UTC"); ok {
		t.Error("NaT must not parse")
	}
	if _, ok := feltTime(""); ok {
		t.Error("empty must not parse")
	}
}

// TestFeltDistanceIsGreatCircle guards the two ways the radius goes wrong:
// swapping the lon/lat columns the CSV supplies in GeoJSON order, and treating
// degrees as if they were flat.
func TestFeltDistanceIsGreatCircle(t *testing.T) {
	// One degree of latitude is ~111 km anywhere.
	if d := feltHaversineKm(45, 16, 46, 16); math.Abs(d-111.2) > 1 {
		t.Errorf("one degree of latitude should be ~111 km, got %.1f", d)
	}
	// One degree of LONGITUDE at 45°N is only ~78.6 km. A flat metric gives
	// 111 km here, which is how a felt radius quietly inflates by 40%.
	if d := feltHaversineKm(45, 16, 45, 17); math.Abs(d-78.6) > 1 {
		t.Errorf("one degree of longitude at 45N should be ~78.6 km, got %.1f", d)
	}
	if d := feltHaversineKm(45, 16, 45, 16); d != 0 {
		t.Errorf("a point is zero from itself, got %v", d)
	}
}

// TestFeltPercentileIgnoresTheOutlier is the reason neither the maximum
// intensity nor the maximum distance is published. Both numbers below are the
// real shape of the live data: 310 reports clustered within 20 km, and one
// from 171 km away that an M2.8 cannot have been felt at.
func TestFeltPercentileIgnoresTheOutlier(t *testing.T) {
	v := make([]float64, 0, 310)
	for i := 0; i < 309; i++ {
		v = append(v, 6+float64(i%14))
	}
	v = append(v, 171)

	p90 := feltPercentile(v, 0.90)
	if p90 > 25 {
		t.Errorf("the 90th percentile followed the outlier: %.0f km", p90)
	}
	if med := feltPercentile(v, 0.5); med < 6 || med > 20 {
		t.Errorf("median %.0f km is outside the cluster it should sit in", med)
	}
	// The degenerate cases the CSV can produce.
	if got := feltPercentile(nil, 0.9); got != 0 {
		t.Errorf("empty should be 0, got %v", got)
	}
	if got := feltPercentile([]float64{4.5}, 0.9); got != 4.5 {
		t.Errorf("a single report is its own percentile, got %v", got)
	}
}
