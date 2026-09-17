package feed

import (
	"strings"
	"testing"
)

// TestLiveCensorship probes OONI's aggregation API and checks the three things
// that would break this layer silently: the schema, the placement, and the
// distinction between confirmed blocking and "looked odd".
func TestLiveCensorship(t *testing.T) {
	pts, err := NewCensorship().Fetch(liveOrSkip(t))
	report(t, "censorship", pts, err)
	if len(pts) == 0 {
		t.Fatal("no countries — OONI answered, or the aggregation schema moved")
	}

	seen := map[string]bool{}
	for _, p := range pts {
		cc, _ := p.Props["country_code"].(string)
		if len(cc) != 2 {
			t.Errorf("%s: country_code %q is not an ISO-2 code", p.ID, cc)
		}
		if seen[cc] {
			t.Errorf("%s appears twice — the per-country reduction is not reducing", cc)
		}
		seen[cc] = true

		// A country centroid is only legitimate because the point says it is
		// one. If this word ever goes missing the layer is inventing
		// coordinates without admitting it.
		if p.Props["precision"] != "country" {
			t.Errorf("%s: precision is %v, must be \"country\"", cc, p.Props["precision"])
		}
		// Plausible coordinates, and NOT null island — 0,0 is what a failed
		// geocode looks like when nobody checks.
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
			t.Errorf("%s: impossible coordinates %.4f,%.4f", cc, p.Lat, p.Lon)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: placed at 0,0 — a failed geocode reached the globe", cc)
		}
		if p.Time.IsZero() {
			t.Errorf("%s: no timestamp", cc)
		}

		// Every mark earns its place one of exactly two ways.
		conf := asInt(p.Props["confirmed_7d"])
		appsRaw, hasApps := p.Props["apps_unreachable"].(string)
		if conf < censorshipMinConfirmed && !hasApps {
			t.Errorf("%s: %d confirmed and no unreachable apps — why is it on the map?", cc, conf)
		}
		if conf < censorshipMinConfirmed && p.Props["kind"] != "apps unreachable" {
			t.Errorf("%s: %d confirmed but kind is %v", cc, conf, p.Props["kind"])
		}
		// The label must never claim a confirmed count the mark does not have.
		if conf < censorshipMinConfirmed && strings.Contains(p.Label, "confirmed") {
			t.Errorf("%s: label claims confirmed blocks with only %d: %q", cc, conf, p.Label)
		}

		// THE REGRESSION THAT MATTERS. openvpn is 100% anomalous worldwide and
		// torsf 70% — reporting them put "OpenVPN blocked" on Norway and "Tor
		// blocked" on the United States. Neither test may ever reach a point,
		// whether by being re-added to censorshipApps or by the world-baseline
		// guard failing to fire.
		low := strings.ToLower(appsRaw)
		for _, dead := range []string{"openvpn", "snowflake"} {
			if strings.Contains(low, dead) {
				t.Errorf("%s: %q is a worldwide-broken test, not censorship: %q", cc, dead, appsRaw)
			}
		}
	}

	// The layer's own subject: the countries whose censorship is documented
	// and continuous. If NONE of them is present, something upstream of the
	// thresholds has gone wrong, even though the feed returned points.
	heavy := 0
	for _, cc := range []string{"RU", "IR", "CN"} {
		if seen[cc] {
			heavy++
		}
	}
	if heavy == 0 {
		t.Error("none of RU, IR, CN present — the confirmed counts are not being read")
	}

	// Quiet censors: block by dropping packets, so they serve no blockpage and
	// confirm nothing. Not a failure if absent in a given week — probe
	// coverage moves — but worth seeing, because their absence was the whole
	// reason for the second inclusion route.
	for _, cc := range []string{"PK", "BY", "AZ", "MM"} {
		if seen[cc] {
			t.Logf("quiet censor present on app evidence: %s", cc)
		}
	}

	placed, missed := NewCensorship().geo.count()
	t.Logf("%d countries marked; shared country table holds %d placed, %d missed",
		len(pts), placed, missed)
}

func asInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	}
	return 0
}

// TestCensorshipWorthMarking needs no network. The two inclusion routes are
// the whole editorial judgement of this layer, and the case that matters —
// a country with zero confirmed blocks that unmistakably blocks apps — cannot
// be relied on to appear in any given week of live data.
func TestCensorshipWorthMarking(t *testing.T) {
	cases := []struct {
		name string
		rec  censorRecord
		want bool
	}{
		{"confirmed blocking", censorRecord{Confirmed: 5, Total: 1000}, true},
		{"one stray blockpage match", censorRecord{Confirmed: 1, Total: 500000}, false},
		{"quiet censor, apps dropped", censorRecord{
			Apps: []censorApp{{Name: "Signal", Rate: 1.0, N: 330}}}, true},
		{"app blocked but barely measured", censorRecord{
			Apps: []censorApp{{Name: "Signal", Rate: 1.0, N: 12}}}, false},
		{"app merely flaky", censorRecord{
			Apps: []censorApp{{Name: "Tor", Rate: 0.75, N: 4000}}}, false},
		{"nothing at all", censorRecord{Total: 90000}, false},
	}
	for _, c := range cases {
		if got := censorshipWorthMarking(&c.rec); got != c.want {
			t.Errorf("%s: want %v, got %v", c.name, c.want, got)
		}
	}
}
