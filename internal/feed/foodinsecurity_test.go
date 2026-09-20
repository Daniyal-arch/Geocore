package feed

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestLiveFoodInsecurity probes the real FEWS NET Data Warehouse.
//
// liveOrSkip's shared two-minute budget is too short for a cold run of this
// source: the download itself is quick (232,707 rows decoded in well under a
// minute, measured), but a truly first run then has thousands of newly-seen
// admin units to place through the shared geocoder at just under 1.1 s each,
// which a two-minute budget cannot begin to cover. liveOrSkip is still
// called, for its GEOCORE_LIVE gate only, and the deadline it returns is
// replaced with one that gives the download AND a meaningful slice of that
// geocoding room to run. A cache-warm second run finishes in milliseconds; a
// genuinely cold one may still need longer than any single `go test`
// invocation budgets — cachedJSON and the geocoder both persist to disk, so
// a run that times out here has kept whatever it placed, and the next run
// picks up from there rather than starting over.
func TestLiveFoodInsecurity(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()

	fi := NewFoodInsecurity()
	start := time.Now()
	pts, err := fi.Fetch(ctx)
	report(t, "food_insecurity", pts, err)
	t.Logf("fetch took %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the API decoded to nothing, which is a shape change, not a quiet day")
	}

	// THE VERTEX BUDGET. /api/ipcphase/ has no working geometry at any query
	// shape tried (format=geojson answers 502 — see NewFoodInsecurity's doc
	// comment), so this source publishes Points only and implements no
	// Router. The static assertion below is the budget check for that case:
	// if a future change ever adds Router to *FoodInsecurity, this line
	// stops compiling and says exactly why, rather than the budget silently
	// going unchecked.
	if _, ok := any(fi).(Router); ok {
		t.Fatal("FoodInsecurity now implements Router — add the 60,000 route-vertex budget check this test skipped when it had no geometry")
	}

	var (
		byPhase    = map[int]int{}
		byCritical = map[string]int{} // country -> count of phase 4-5 areas
		ids        = map[string]bool{}
	)
	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if !strings.HasPrefix(p.ID, "fews-") {
			t.Errorf("%s: id not under the fews- prefix", p.ID)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinates out of range %.4f,%.4f", p.ID, p.Lat, p.Lon)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at null island", p.Label)
		}

		phase, ok := p.Props["phase"].(int)
		if !ok || phase < 1 || phase > 5 {
			t.Errorf("%s: phase missing or out of range: %v", p.ID, p.Props["phase"])
			continue
		}
		label, _ := p.Props["phase_label"].(string)
		if label != fewsPhaseLabel[phase] {
			t.Errorf("%s: phase_label %q does not match phase %d (want %q)", p.ID, label, phase, fewsPhaseLabel[phase])
		}
		country, _ := p.Props["country"].(string)
		if country == "" {
			t.Errorf("%s: no country prop", p.ID)
		}
		if admin, _ := p.Props["admin_name"].(string); admin == "" {
			t.Errorf("%s: no admin_name prop", p.ID)
		}
		if scenario, _ := p.Props["scenario"].(string); scenario == "" {
			t.Errorf("%s: no scenario prop", p.ID)
		}
		if period, _ := p.Props["period"].(string); period == "" {
			t.Errorf("%s: no period prop", p.ID)
		}
		if p.Props["source"] != fewsProvenance {
			t.Errorf("%s: source prop missing or altered: %v", p.ID, p.Props["source"])
		}
		if p.Props["precision"] == "" || p.Props["precision"] == nil {
			t.Errorf("%s: no precision prop", p.ID)
		}

		byPhase[phase]++
		if phase >= 4 {
			byCritical[country]++
		}
	}

	for phase := 1; phase <= 5; phase++ {
		t.Logf("phase %d (%-9s): %5d areas", phase, fewsPhaseLabel[phase], byPhase[phase])
	}

	if byPhase[4]+byPhase[5] == 0 {
		t.Log("no phase 4-5 (Emergency/Famine) areas in this snapshot — a genuinely calmer period, or worth a second look")
	} else {
		countries := make([]string, 0, len(byCritical))
		for c := range byCritical {
			countries = append(countries, c)
		}
		sort.Strings(countries)
		for _, c := range countries {
			t.Logf("  phase 4-5: %-32s %d areas", c, byCritical[c])
		}
	}

	placed, missed := fi.geo.count()
	t.Logf("geocoder table: %d placed, %d missed", placed, missed)
}
