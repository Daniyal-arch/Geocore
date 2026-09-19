package feed

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestLiveMineralConcentration downloads the real World Mining Data workbook,
// reads it with the in-package xlsx reader, and places the result.
//
// liveOrSkip's two-minute budget is kept for the GEOCORE_LIVE gate only; a
// cold run has a 320 KB download plus a Nominatim second for every country
// the shared table has not met, so the deadline is replaced.
//
// The two named assertions are the two facts anyone in the field would use
// to sanity-check the layer: DR Congo mines most of the world's cobalt and
// China most of its rare earths. If either is not the top producer, the
// sheet mapping or the share column has moved.
func TestLiveMineralConcentration(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	start := time.Now()
	pts, err := NewMineralConcentration().Fetch(ctx)
	report(t, "mineral_concentration", pts, err)
	t.Logf("fetched in %s", time.Since(start).Round(time.Second))
	if len(pts) == 0 {
		t.Fatal("no points: the workbook decoded to nothing, which is a shape change")
	}

	top := map[string]Point{} // commodity -> its largest producer
	ids := map[string]bool{}
	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if strings.ContainsAny(p.ID, " '(),.") {
			t.Errorf("id %q has characters a selector will choke on", p.ID)
		}
		share, _ := p.Props["share_pct"].(float64)
		if share < mineralMinShare || share > 100 {
			t.Errorf("%s: share_pct %.1f outside [%.0f, 100]", p.ID, share, mineralMinShare)
		}
		if p.Props["precision"] != "country" {
			t.Errorf("%s: precision %v, want country", p.ID, p.Props["precision"])
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at null island", p.ID)
		}
		c, _ := p.Props["commodity"].(string)
		if best, ok := top[c]; !ok || share > best.Props["share_pct"].(float64) {
			top[c] = p
		}
	}

	commodities := make([]string, 0, len(top))
	for c := range top {
		commodities = append(commodities, c)
	}
	sort.Strings(commodities)
	for _, c := range commodities {
		p := top[c]
		t.Logf("%-12s %-15s %5.1f%%  rank %v  %v %v of %v  HHI %v  (%v)",
			c, p.Props["country"], p.Props["share_pct"], p.Props["rank"],
			p.Props["production"], p.Props["unit"], p.Props["world_total"],
			p.Props["hhi"], p.Props["year"])
	}
	if len(commodities) < 10 {
		t.Errorf("only %d commodities parsed of %d wanted", len(commodities), len(mineralSheets))
	}

	if p, ok := top["cobalt"]; !ok {
		t.Error("no cobalt points at all")
	} else if p.Props["country"] != "DR Congo" {
		t.Errorf("cobalt top producer is %v, want DR Congo", p.Props["country"])
	} else if !strings.HasPrefix(p.Label, "DR Congo — cobalt, ") {
		t.Errorf("cobalt label %q not in the documented shape", p.Label)
	}
	if p, ok := top["rare earths"]; !ok {
		t.Error("no rare earths points at all")
	} else if p.Props["country"] != "China" {
		t.Errorf("rare earths top producer is %v, want China", p.Props["country"])
	}
}
