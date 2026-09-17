package feed

import (
	"strings"
	"testing"
)

// TestLiveDeepState probes the real DeepStateMap snapshot.
//
// The checks below are not decoration. Every one of them is a failure this
// source actually hit while being written, and each would otherwise be silent:
// a trilingual string reaching a label, a machine key reaching a label, a
// "{{at:...}}" template reaching a reader, a front line drawn somewhere other
// than Ukraine, or the outlines quietly going missing while the centre marks
// keep the layer looking populated.
func TestLiveDeepState(t *testing.T) {
	ctx := liveOrSkip(t)
	d := NewDeepState()

	pts, err := d.Fetch(ctx)
	report(t, "ukraine_frontline", pts, err)
	if len(pts) == 0 {
		t.Fatal("no points: the snapshot decoded to nothing, which is never a quiet day here")
	}

	var (
		categories = map[string]int{}
		statuses   = map[string]int{}
		inUkraine  int
		outside    []string
		ids        = map[string]bool{}
	)
	for _, p := range pts {
		// THE LABEL IS THE THING MOST EASILY GOT WRONG. Upstream's `name` is
		// "<Ukrainian> /// <English> /// geoJSON.some.key", so a label holding
		// "///", "geoJSON." or "{{" means the splitter picked the wrong
		// segment — and it would still look like a plausible tooltip.
		if p.Label == "" {
			t.Errorf("%s: empty label", p.ID)
		}
		if strings.Contains(p.Label, "///") {
			t.Errorf("%s: raw trilingual name leaked into the label: %q", p.ID, p.Label)
		}
		if strings.Contains(p.Label, "geoJSON.") {
			t.Errorf("%s: machine key leaked into the label: %q", p.ID, p.Label)
		}
		if strings.Contains(p.Label, "{{") || strings.Contains(p.Label, "}}") {
			t.Errorf("%s: template suffix leaked into the label: %q", p.ID, p.Label)
		}
		if strings.Contains(p.Label, " ") {
			t.Errorf("%s: NO-BREAK SPACE survived cleaning: %q", p.ID, p.Label)
		}
		// Styling has no business on the wire; colour is the frontend's job.
		for _, junk := range []string{"fill", "stroke", "styleHash", "styleMapHash",
			"styleUrl", "icon", "icon-offset", "icon-scale", "label-scale"} {
			if _, bad := p.Props[junk]; bad {
				t.Errorf("%s: styling prop %q published", p.ID, junk)
			}
		}
		// Provenance is the whole reason this source is allowed on the map.
		if p.Props["precision"] == nil || p.Props["precision"] == "" {
			t.Errorf("%s: no precision prop", p.ID)
		}
		if p.Props["source"] != deepStateProvenance {
			t.Errorf("%s: provenance missing or altered: %v", p.ID, p.Props["source"])
		}
		if p.Props["official"] != false {
			t.Errorf("%s: official flag must be present and false, got %v", p.ID, p.Props["official"])
		}
		if p.Time.IsZero() {
			t.Errorf("%s: zero time", p.ID)
		}
		if ids[p.ID] {
			t.Errorf("duplicate id %s", p.ID)
		}
		ids[p.ID] = true

		if c, _ := p.Props["category"].(string); c != "" {
			categories[c]++
		}
		if s, _ := p.Props["status"].(string); s != "" {
			statuses[s]++
		}

		// Ukraine and the basing areas that shoot into it. Airfields in
		// Belarus and southern Russia legitimately sit outside the tighter
		// box, so this asserts on the BULK rather than on every mark, and
		// prints the strays so a genuine drift is visible rather than assumed.
		if p.Lat >= 44 && p.Lat <= 53 && p.Lon >= 22 && p.Lon <= 41 {
			inUkraine++
		} else if len(outside) < 20 {
			outside = append(outside, p.Label)
		}
	}

	t.Logf("by category: %v", categories)
	t.Logf("by status:   %v", statuses)
	t.Logf("inside 44-53N / 22-41E: %d of %d", inUkraine, len(pts))
	if len(outside) > 0 {
		t.Logf("outside that box (expected: Belarusian and Russian airfields, older occupations): %v", outside)
	}
	if inUkraine*10 < len(pts)*8 {
		t.Errorf("only %d of %d points fall in the Ukraine box — coordinates are probably swapped",
			inUkraine, len(pts))
	}

	// The front line is the point of the layer. If the status family ever
	// stops decoding, the layer still shows hundreds of unit pins and looks
	// perfectly healthy, which is exactly how this kind of thing goes unnoticed.
	if categories["frontline"] == 0 {
		t.Error("no frontline features — the geoJSON.status.* family failed to classify")
	}
	for _, want := range []string{"occupied", "liberated", "unknown", "attack_direction"} {
		if statuses[want] == 0 {
			t.Errorf("status %q absent — the key vocabulary has moved", want)
		}
	}
	// The editorial drop list must not be doing more than it claims.
	if categories["unit"] == 0 || categories["airbase"] == 0 {
		t.Error("units or airbases missing entirely")
	}

	routes, err := d.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("no routes: every polygon must publish its outline")
	}
	t.Logf("routes: %d", len(routes))

	// Cached, not re-fetched: a second call with no intervening Fetch must
	// return the same outlines rather than hitting the network again.
	again, err := d.FetchRoutes(ctx)
	if err != nil || len(again) != len(routes) {
		t.Errorf("FetchRoutes is not serving the cache: %d then %d (%v)", len(routes), len(again), err)
	}

	var verts int
	for _, r := range routes {
		if len(r.Segments) == 0 {
			t.Errorf("route %s has no segments", r.ID)
		}
		if strings.Contains(r.Label, "///") || strings.Contains(r.Label, "geoJSON.") {
			t.Errorf("route %s: raw name leaked into the label: %q", r.ID, r.Label)
		}
		if r.Props["source"] != deepStateProvenance {
			t.Errorf("route %s: provenance missing", r.ID)
		}
		for _, seg := range r.Segments {
			verts += len(seg)
			for _, c := range seg {
				// Coord is [lon, lat]. Latitudes past 90 in slot 1 is what a
				// swap looks like; Ukraine's longitudes are all inside 90, so
				// a swap here would otherwise go unnoticed.
				if c[1] < -90 || c[1] > 90 {
					t.Fatalf("route %s: latitude %v out of range — lon/lat swapped?", r.ID, c[1])
				}
			}
		}
	}
	t.Logf("route vertices: %d", verts)

	// Every polygon emits exactly one centre mark, so routes can never
	// outnumber points.
	if len(routes) > len(pts) {
		t.Errorf("%d routes but only %d points: a polygon lost its centre mark", len(routes), len(pts))
	}

	for _, p := range pts[:min(6, len(pts))] {
		t.Logf("  %.4f,%.4f  %-46s  %v/%v", p.Lat, p.Lon, p.Label,
			p.Props["category"], p.Props["status"])
	}
}

// TestDeepStateName needs no network. The two- and four-segment name shapes
// are rare enough that a live probe cannot be relied on to contain them, and
// they are precisely the ones the obvious implementation gets wrong.
func TestDeepStateName(t *testing.T) {
	cases := []struct {
		raw      string
		english  string
		key      string
		template string
	}{
		{
			"Статус /// Unknown status /// geoJSON.status.unknown\n",
			"Unknown status", "geoJSON.status.unknown", "",
		},
		{
			// Template suffix: captured, stripped from the key, never in the label.
			"Звільнено 25.03 /// Liberated 25.03 /// geoJSON.status.dismissed_at {{at:25.03}}",
			"Liberated 25.03", "geoJSON.status.dismissed_at", "25.03",
		},
		{
			// Two segments, NO machine key. "last segment is the key" would
			// return the English text as a key and the Ukrainian as the label.
			"132-га бригада /// 132nd separate motorized rifle brigade",
			"132nd separate motorized rifle brigade", "", "",
		},
		{
			// Four segments: the key appears twice. Take the first.
			"БАРС-13 /// 13nd squad BARS /// geoJSON.units.bars-13 /// geoJSON.units.bars.13",
			"13nd squad BARS", "geoJSON.units.bars-13", "",
		},
	}
	for _, c := range cases {
		en, key, tmpl := deepStateName(c.raw)
		if en != c.english {
			t.Errorf("english: got %q want %q", en, c.english)
		}
		if key != c.key {
			t.Errorf("key: got %q want %q", key, c.key)
		}
		if tmpl["at"] != c.template {
			t.Errorf("template at: got %q want %q", tmpl["at"], c.template)
		}
	}

	// Description: HTML separators, an English middle and a bare machine
	// reference that is not a dotted key.
	got := deepStateNote("<b>x</b><br>///<br>Occupied in 1992 by 14-th Army.<br>/// geoJSON.descriptions.#35")
	if got != "Occupied in 1992 by 14-th Army." {
		t.Errorf("note: got %q", got)
	}
	if got := deepStateNote("{icon=enemy}"); got != "" {
		t.Errorf("icon directive is styling and must be dropped, got %q", got)
	}
}
