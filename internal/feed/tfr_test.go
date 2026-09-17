package feed

import (
	"strings"
	"testing"
	"time"
)

// TestLiveTFR probes the real FAA feed, both halves of it: the list, and the
// per-NOTAM detail documents that are the only place coordinates exist.
//
// The assertions below are the ones that would have caught the mistakes this
// source was written around — a point placed at a state centroid, a navaid
// read as a boundary vertex, a timestamp shifted by a timezone that was never
// applied to it.
func TestLiveTFR(t *testing.T) {
	ctx := liveOrSkip(t)
	src := NewTFR()

	pts, err := src.Fetch(ctx)
	report(t, "faa_tfr", pts, err)

	types := map[string]int{}
	precisions := map[string]int{}
	for _, p := range pts {
		types[tfrStr(p.Props["type"])]++
		precisions[tfrStr(p.Props["precision"])]++
	}
	t.Logf("by type: %v", types)
	t.Logf("by precision: %v", precisions)

	if len(pts) == 0 {
		return // report() has already said so loudly
	}

	// EVERY POINT SAYS HOW IT WAS PLACED. That is the rule this source exists
	// to demonstrate; a point without it is a coordinate of unknown origin.
	for _, p := range pts {
		if tfrStr(p.Props["precision"]) == "" {
			t.Errorf("%s: no precision property", p.ID)
		}
		if p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%s: null island", p.ID)
		}
		// US and its territories. Guam is the western edge (145°E) and the
		// Aleutians the eastern one, so a point outside this box is either a
		// sign error or a vertex read from the wrong subtree.
		if p.Lat < 13 || p.Lat > 72 {
			t.Errorf("%s: latitude %.4f is outside the United States", p.ID, p.Lat)
		}
		if p.Lon > -60 && p.Lon < 140 {
			t.Errorf("%s: longitude %.4f is outside the United States", p.ID, p.Lon)
		}
	}

	// Most of the layer must come from the FAA's own geometry. If this ever
	// flips to mostly-geocoded, the detail endpoint has moved and the layer
	// has quietly become a list of town centres.
	fromGeometry := 0
	for k, n := range precisions {
		if strings.HasPrefix(k, "centre of the outline") {
			fromGeometry += n
		}
	}
	if fromGeometry*2 < len(pts) {
		t.Errorf("only %d of %d points came from filed geometry — has the detail endpoint moved?",
			fromGeometry, len(pts))
	}

	// The outlines. One route per filed area, and no point may be far from its
	// own outline — which is the check that catches trap #1, because a navaid
	// vertex dragged into the ring shows up as an implausible extent.
	routes, err := src.FetchRoutes(ctx)
	if err != nil {
		t.Fatalf("routes: %v", err)
	}
	t.Logf("routes: %d outlines for %d points", len(routes), len(pts))
	if len(routes) < fromGeometry {
		t.Errorf("every placed area needs an outline: %d routes, %d geometric points",
			len(routes), fromGeometry)
	}
	for _, p := range pts {
		ext, ok := p.Props["extent_nm"].(float64)
		if !ok {
			continue
		}
		// The largest TFR in the current corpus is the 30 NM presidential
		// ring. A hundred nautical miles would mean a vertex from somewhere
		// else entirely got into the polygon.
		if ext > 100 {
			t.Errorf("%s: extent %.1f NM is too large to be one restriction", p.ID, ext)
		}
		if ext <= 0 {
			t.Errorf("%s: extent %.1f NM — an outline with no size", p.ID, ext)
		}
	}

	// Dates. Trap #2 is a silent four-to-ten hour shift, so the check is that
	// the window makes sense rather than that it equals any particular value:
	// nothing on this list may already have expired, because the FAA removes
	// expired TFRs from it.
	now := time.Now().UTC()
	for _, p := range pts {
		exp := tfrStr(p.Props["expires"])
		if exp == "" || exp == "none filed" {
			continue
		}
		when, err := time.Parse(time.RFC3339, exp)
		if err != nil {
			t.Errorf("%s: unparseable expiry %q", p.ID, exp)
			continue
		}
		if when.Before(now.Add(-24 * time.Hour)) {
			t.Errorf("%s: expired %s ago but is still listed — timezone handling?",
				p.ID, now.Sub(when).Round(time.Hour))
		}
	}

	// The type this source is really for. Not an error when absent — the
	// President is not always travelling — but worth saying out loud.
	if types["vip"] == 0 {
		t.Log("no VIP TFRs open right now")
	} else {
		for _, p := range pts {
			if tfrStr(p.Props["type"]) != "vip" {
				continue
			}
			t.Logf("VIP: %.4f,%.4f  %s  %v NM  %s..%s", p.Lat, p.Lon, p.Label,
				p.Props["extent_nm"], tfrStr(p.Props["effective"]), tfrStr(p.Props["expires"]))
		}
	}
}

// TestTFRCoordRejectsWhatItDoesNotUnderstand needs no network. The rule this
// protects is the one the whole source is built on: never invent a coordinate.
func TestTFRCoordRejectsWhatItDoesNotUnderstand(t *testing.T) {
	for _, c := range []struct {
		in   string
		max  float64
		want float64
	}{
		{"39.55007115N", 90, 39.55007115},
		{"120.05833333W", 180, -120.05833333},
		{"081.57222222W", 180, -81.57222222}, // zero-padded, as the FAA writes it
		{"13.44583333N", 90, 13.44583333},    // Guam
	} {
		got, ok := tfrCoord(c.in, c.max)
		if !ok || got != c.want {
			t.Errorf("tfrCoord(%q) = %v,%v, want %v,true", c.in, got, ok, c.want)
		}
	}

	// DDMMSS is the form the FAA uses elsewhere in its estate. Read as a
	// decimal it is 393,300 degrees, and a source that silently accepted it
	// would put a mark at a number rather than a place.
	for _, bad := range []string{"393300N", "", "N", "39.5", "39.5X", "-39.5N", "200.0W", "abcN"} {
		if v, ok := tfrCoord(bad, 180); ok {
			t.Errorf("tfrCoord(%q) accepted and returned %v", bad, v)
		}
	}
}

// TestTFRTimeIsUTCWhateverTheDocumentSays pins trap #2 down in a test, because
// it is invisible: the wrong reading produces a perfectly well-formed time.
//
// 6/1502 carries codeTimeZone CDT and dateEffective 2026-09-11T19:00:00, and
// its own NOTAM text reads "EFFECTIVE 2609111900 UTC (1400 LOCAL 09/11/26)".
// The timestamp is already UTC. Applying CDT to it would produce midnight on
// the 12th and make a restriction look five hours younger than it is.
func TestTFRTimeIsUTCWhateverTheDocumentSays(t *testing.T) {
	got, ok := tfrTime("2026-09-11T19:00:00")
	if !ok {
		t.Fatal("dateEffective did not parse")
	}
	want := time.Date(2026, 9, 11, 19, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("want %s, got %s", want, got)
	}
	if _, ok := tfrTime(""); ok {
		t.Error("an absent date must not become the zero time dressed as an answer")
	}

	// A permanent restriction — no expiry filed — is active, not expired.
	if !tfrActive(tfrDetail{Effective: want}, want.Add(time.Hour)) {
		t.Error("no expiry filed should mean still in force")
	}
	if tfrActive(tfrDetail{Effective: want}, want.Add(-time.Hour)) {
		t.Error("a restriction that has not started yet is not active")
	}
	if tfrActive(tfrDetail{Effective: want, Expires: want.Add(time.Hour)}, want.Add(2*time.Hour)) {
		t.Error("a restriction past its expiry is not active")
	}
}

// TestTFRCeilingReadsFlightLevels: "FL 910" is 91,000 feet. Four space
// operations TFRs are filed this way, and reading the number as feet would put
// a rocket corridor below the traffic pattern.
func TestTFRCeilingReadsFlightLevels(t *testing.T) {
	if ft, ref, ok := tfrCeiling("ALT", "910", "FL"); !ok || ft != 91000 || ref != "MSL" {
		t.Errorf("FL910 = %d %s %v, want 91000 MSL true", ft, ref, ok)
	}
	if ft, ref, ok := tfrCeiling("HEI", "400", "FT"); !ok || ft != 400 || ref != "AGL" {
		t.Errorf("400 ft AGL = %d %s %v", ft, ref, ok)
	}
	// The nationwide drone NOTAMs file a ceiling of zero, which is not a
	// ceiling of zero feet.
	if _, _, ok := tfrCeiling("HEI", "0", "FT"); ok {
		t.Error("a zero ceiling is an absent one, not a real limit")
	}
}

// TestTFRTypeHandlesWhatItHasNotSeen. Seven type values exist today; the FAA
// has added them before. An unknown one must arrive as an honest point, not be
// dropped and not be lied about.
func TestTFRTypeHandlesWhatItHasNotSeen(t *testing.T) {
	if slug, label := tfrType("VIP"); slug != "vip" || label != "VIP movement" {
		t.Errorf("VIP -> %q %q", slug, label)
	}
	if slug, _ := tfrType("AIR SHOWS/SPORTS"); slug != "air_show" {
		t.Errorf("air show slug %q", slug)
	}
	slug, label := tfrType("NUCLEAR/CHEMICAL EVENT")
	if slug == "" || strings.ContainsAny(slug, " /") {
		t.Errorf("an unseen type must still produce a usable slug, got %q", slug)
	}
	if label == "" {
		t.Errorf("an unseen type must still produce a label")
	}
	if slug, label := tfrType(""); slug != "unknown" || label == "" {
		t.Errorf("empty type -> %q %q", slug, label)
	}
}

// TestTFRSortRingsPutsTheOuterRingFirst. A VIP TFR is a 10 NM core inside a
// 30 NM ring, and the point belongs on the outer one — that is the extent of
// the restriction, and the number a reader recognises.
func TestTFRSortRingsPutsTheOuterRingFirst(t *testing.T) {
	inner := []Coord{{-77.5, 39.6}, {-77.4, 39.6}, {-77.4, 39.7}, {-77.5, 39.7}}
	outer := []Coord{{-78.0, 39.2}, {-77.0, 39.2}, {-77.0, 40.1}, {-78.0, 40.1}}
	rings := [][]Coord{inner, outer}
	tfrSortRings(rings)
	if len(tfrLargestRing(rings)) == 0 || rings[0][0] != outer[0] {
		t.Errorf("the outer ring must sort first, got %v", rings[0][0])
	}

	lat, lon := ringCentre(outer)
	if ext := tfrExtentNM(lat, lon, outer); ext < 20 || ext > 50 {
		t.Errorf("extent of a ~1° box should be tens of NM, got %.1f", ext)
	}
}

// tfrStr reads a prop as a string without panicking on an absent or oddly typed
// one — the test must report a shape change, not die of it.
func tfrStr(v any) string {
	s, _ := v.(string)
	return s
}
