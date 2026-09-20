package feed

import (
	"context"
	"sort"
	"testing"
	"time"
)

// TestLiveRIPEAtlas probes the real atlas.ripe.net, walking ~31 pages.
func TestLiveRIPEAtlas(t *testing.T) {
	liveOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	pts, err := NewRIPEAtlas().Fetch(ctx)
	report(t, "ripe_atlas", pts, err)

	if len(pts) < 5000 {
		t.Fatalf("only %d probes; expected several thousand connected probes", len(pts))
	}

	byCountry := map[string]int{}
	anchors := 0
	ids := map[string]bool{}
	for _, p := range pts {
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: coordinate out of range %v,%v", p.ID, p.Lat, p.Lon)
		}
		cc, _ := p.Props["country_code"].(string)
		byCountry[cc]++
		if b, _ := p.Props["is_anchor"].(bool); b {
			anchors++
		}
		if p.Props["source"] != ripeProvenance {
			t.Errorf("%s: source prop missing or altered", p.ID)
		}
		if _, ok := p.Props["probes_in_country"].(int); !ok {
			t.Errorf("%s: probes_in_country missing or wrong type", p.ID)
		}
	}
	if anchors == 0 {
		t.Error("no anchors at all — is_anchor may have changed shape")
	}

	type kv struct {
		cc string
		n  int
	}
	var ranked []kv
	for cc, n := range byCountry {
		if cc != "" {
			ranked = append(ranked, kv{cc, n})
		}
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].n > ranked[j].n })
	t.Logf("countries with a connected probe: %d", len(ranked))
	for _, r := range ranked[:min(10, len(ranked))] {
		t.Logf("top: %s = %d probes", r.cc, r.n)
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].n < ranked[j].n })
	for _, r := range ranked[:min(5, len(ranked))] {
		t.Logf("thin coverage: %s = %d probe(s)", r.cc, r.n)
	}

	for _, p := range pts[:min(3, len(pts))] {
		t.Logf("example: %s  %.4f,%.4f  %q  kind=%v cc=%v asn=%v",
			p.ID, p.Lat, p.Lon, p.Label, p.Props["kind"], p.Props["country_code"], p.Props["asn"])
	}
}
