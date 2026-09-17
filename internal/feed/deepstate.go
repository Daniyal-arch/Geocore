package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DeepStateMap — where the line in Ukraine actually is, as volunteers read it.
//
// # WHY THIS LAYER EXISTS AND WHAT IT IS NOT
//
// There is no official, machine-readable, continuously updated front line for
// this war. Both general staffs publish prose; neither publishes geometry.
// DeepState — a Ukrainian volunteer OSINT team — reads geolocated combat
// footage, unit claims and imagery and redraws the polygons, usually once a
// day. It is the de facto reference the reporting world uses, and it is still
// a volunteer reading of open sources: no chain of custody, no verification
// standard, nobody accountable if it is wrong. Every point and route this
// source emits therefore carries `precision`, `source` and `official` props
// that say so in words, because a front line drawn on a globe LOOKS
// authoritative in a way that a sentence of hedged prose does not, and the map
// must not make a claim the data cannot support.
//
// # THE SHAPE IS THE INFORMATION, AS WITH SIGMETS
//
// An occupied zone is an AREA. Reduced to a dot it says nothing — the whole
// content of "occupied" is where the edge runs. So this source publishes both,
// exactly as sigmets.go does: the outline as a Route (via the optional Router
// interface) and a mark at its centre as a Point, so there is something to
// hover. The outlines are built during Fetch and handed back from FetchRoutes
// without a second round-trip; pulling 628 KB twice per poll from a volunteer
// project would be rude as well as pointless.
//
// # ENDPOINT
//
// Keyless, no documented rate limit, ~628 KB, answers in ~1.2 s (measured over
// three calls). `/history/last` is the most recent PUBLISHED SNAPSHOT, not a
// live position — its own timestamp is what tells a reader how old it is, and
// that timestamp rides on every point.
const deepStateURL = "https://deepstatemap.live/api/history/last"

// deepStateProvenance rides on every point and route. Spelling it out on each
// feature rather than once in the layer's description is deliberate: props
// travel with the feature into tooltips, exports and screenshots, and a layer
// description does not.
const deepStateProvenance = "DeepStateMap — Ukrainian volunteer OSINT project, not an official or government source"

type DeepState struct {
	client *http.Client

	// The poller calls FetchRoutes separately from Fetch, moments later. The
	// outlines built during Fetch are parked here for that call, so one poll
	// is one HTTP request. Same pattern, and same reason, as Sigmets.
	mu     sync.RWMutex
	routes []Route
}

func NewDeepState() *DeepState { return &DeepState{client: NewClient(45 * time.Second)} }

func (d *DeepState) Name() string { return "ukraine_frontline" }

// Interval is 30 minutes, and the arithmetic behind that number matters
// because this is somebody's donated bandwidth.
//
// Snapshots are published ROUGHLY DAILY BUT ON NO SCHEDULE: over the last
// sixty publications the gap between them ran 5.1 h at the shortest, 24.0 h at
// the median and 51.3 h at the longest. There is no hour of the day to line up
// with, so the only lever is how long a new snapshot may sit unnoticed. Thirty
// minutes bounds that staleness at half an hour for 48 requests a day — about
// 30 MB — which is a fair trade for a document this size. Polling faster buys
// minutes on a feed whose content is a day old by construction.
func (d *DeepState) Interval() time.Duration { return 30 * time.Minute }

// deepStateSnapshot is the envelope. NOTE WHAT IS NOT DECLARED HERE: the
// per-feature properties struct below names only `name` and `description`, so
// `fill`, `stroke`, `stroke-width`, `fill-opacity`, `styleHash`,
// `styleMapHash`, `styleUrl`, `icon`, `icon-offset`, `icon-scale` and
// `label-scale` are dropped by the decoder and cannot leak into props by
// accident. Colour is the frontend's decision, and a feed that ships hex codes
// has quietly made it for every client forever.
type deepStateSnapshot struct {
	// ID IS A UNIX TIMESTAMP IN SECONDS, and it is the only trustworthy time
	// in the document. The sibling `datetime` field is a display string with
	// NO YEAR — "15.09 o 00:00", where that middle character is a Ukrainian
	// word meaning "at", not the letter o — so parsing it means guessing a
	// year, and the guess is wrong for a week either side of New Year.
	// Verified against the history index, whose rows carry both: id 1648989208
	// sits on the row dated 03.04, i.e. 2022-04-03.
	ID  int64 `json:"id"`
	Map struct {
		Features []deepStateFeature `json:"features"`
	} `json:"map"`
}

type deepStateFeature struct {
	Geometry struct {
		Type string `json:"type"`
		// Held raw because the nesting depth depends on Type, and a struct
		// cannot express that. Point is [lon,lat,alt]; Polygon is a list of
		// rings; MultiPolygon a list of those.
		Coords json.RawMessage `json:"coordinates"`
	} `json:"geometry"`
	Properties struct {
		Name string `json:"name"`
		Desc string `json:"description"`
	} `json:"properties"`
}

// deepStateTemplate matches the moustache suffixes DeepState hangs off some
// machine keys: "geoJSON.status.dismissed_at {{at:25.03}}". Left in place they
// would reach a tooltip as literal braces, and they also fragment the key —
// sixteen distinct keys in today's snapshot that are all one status. Captured,
// then stripped, never published raw.
var deepStateTemplate = regexp.MustCompile(`\{\{\s*([a-zA-Z_]+)\s*:\s*([^}]*?)\s*\}\}`)

// deepStateIconOnly matches a `description` that is only a rendering hint —
// "{icon=enemy}", "{icon=arrow_12}", "{icon=moscow_ship,size=32}". 388 of the
// 527 features carry one of these and nothing else. It is styling, so it is
// dropped; the remaining 56 descriptions are real prose and are kept.
//
// The arrow_8..arrow_16 tokens on attack-direction marks are tempting: they
// plainly encode WHICH WAY the arrow points, which is most of the content of
// an attack direction. They are not published, because nine sprite names do
// not map onto eight compass sectors in any way that can be checked, and a
// bearing guessed from a sprite index is an invented coordinate wearing a
// degree sign.
var deepStateIconOnly = regexp.MustCompile(`^\s*\{icon=[^}]*\}\s*$`)

var deepStateNonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// deepStateEditorial lists machine keys this source deliberately does not
// publish, with the reason for each.
//
// DeepState's file carries a SECOND LAYER that has nothing to do with the
// front line: an editorial and satirical one, sharing the
// `geoJSON.territories.*` namespace with the genuine occupations. It draws
// Kaliningrad, Karelia, Petsamo, Salla, the southern Kurils and Estonian and
// Latvian border districts as "temporarily occupied", marks Robert Fico with a
// clown icon, and pins Pyongyang under a joke key. On DeepState's own site,
// surrounded by its own voice, that reads as the polemic it is. Rendered as a
// polygon on a neutral globe next to USGS earthquakes it reads as a factual
// claim that Latvia is under occupation — which is false, and which we would
// be the ones asserting.
//
// Keyed on the machine key rather than on the label precisely because the key
// is the stable identifier — that is what it is for — while the label is the
// part that gets edited.
//
// This is the one place this source decides what not to show, and deleting the
// map is a one-line revert if that call is wrong.
var deepStateEditorial = map[string]string{
	"geoJSON.territories.prussia":            "Kaliningrad as 'occupied East Prussia' — irredentist commentary",
	"geoJSON.territories.karelia":            "Karelia as 'temporarily occupied' — commentary on 1940, not this war",
	"geoJSON.territories.petsamo":            "Petsamo as 'occupied' — commentary on 1944, not this war",
	"geoJSON.territories.salla":              "Salla as 'occupied' — commentary on 1940, not this war",
	"geoJSON.territories.kuril":              "southern Kurils as 'occupied' — a Russo-Japanese dispute, not this war",
	"geoJSON.territories.ichkeria":           "Chechnya as 'occupied' — commentary on 1995/2009, not this war",
	"geoJSON.territories.estonia":            "Estonian border districts as 'occupied' — not a claim Estonia makes",
	"geoJSON.territories.latvia":             "Latvian border districts as 'occupied' — not a claim Latvia makes",
	"geoJSON.territories.pechorsky-district": "Pechorsky district as 'occupied' — the same border commentary",
	"geoJSON.territories.lollybomb":          "Pyongyang, joke key, joke marker",
	"geoJSON.fitso":                          "a caricature of Robert Fico, not geospatial data",
	// City pins carrying nothing beyond the city name. A globe already knows
	// where Kyiv is; these are basemap furniture that arrived in the same file.
	"geoJSON.territories.kyiv":   "city label, not an observation",
	"geoJSON.territories.moscow": "city label, not an observation",
	"geoJSON.territories.minsk":  "city label, not an observation",
}

// deepStateStatus maps the `geoJSON.status.*` leaf onto a stable vocabulary.
//
// "dismissed" is DeepState's own rendering of the Ukrainian for "liberated"
// and is a mistranslation — their English label on the very same feature reads
// "Liberated". Classifying on the key and then naming the value ourselves is
// exactly why the key is the thing to switch on: the English text can be fixed
// upstream tomorrow without anything downstream noticing.
var deepStateStatus = map[string]string{
	"occupied":         "occupied",
	"dismissed":        "liberated",
	"dismissed_at":     "liberated",
	"unknown":          "unknown",
	"attack_direction": "attack_direction",
}

func (d *DeepState) Fetch(ctx context.Context) ([]Point, error) {
	b, err := getBody(ctx, d.client, deepStateURL, nil)
	if err != nil {
		return nil, fmt.Errorf("deepstate: %w", err)
	}
	var snap deepStateSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return nil, fmt.Errorf("deepstate: decode %d bytes: %w", len(b), err)
	}
	if len(snap.Map.Features) == 0 {
		return nil, fmt.Errorf("deepstate: snapshot %d holds no features", snap.ID)
	}

	at := deepStateTime(snap.ID)

	var (
		points   []Point
		routes   []Route
		seen     = map[string]int{}
		skipped  int
		unusable int
	)
	for _, f := range snap.Map.Features {
		english, key, tmpl := deepStateName(f.Properties.Name)
		if _, drop := deepStateEditorial[key]; drop {
			skipped++
			continue
		}
		if english == "" {
			// Nothing readable at all. A nameless polygon on a front-line map
			// is worse than no polygon, because it still draws.
			unusable++
			continue
		}

		category, status := deepStateClassify(key)

		// One id per feature. Upstream supplies none — there is no feature id
		// anywhere in the document — so it is built from the machine key plus
		// an ordinal within that key, in upstream order. Stable for anything
		// whose key is unique, and stable across polls for the rest as long as
		// DeepState does not reorder the file, which is the best available
		// given what is published. A coordinate-derived id was the
		// alternative and is worse: it changes every time a unit MOVES, which
		// is the one case where continuity is the whole point.
		base := deepStateSlug(key)
		seen[base]++
		id := fmt.Sprintf("ukr-front-%s-%d", base, seen[base])

		props := map[string]any{
			"category": category,
			"source":   deepStateProvenance,
			// Not an official source, and "is this official?" is the first
			// question a front line invites. Answer it before it is asked.
			"official": false,
			"snapshot": at.Format(time.RFC3339),
		}
		if key != "" {
			props["key"] = key
		}
		if status != "" {
			props["status"] = status
		}
		if v := tmpl["at"]; v != "" {
			// "25.03", sometimes a range like "27.03 - 31.03". DAY AND MONTH
			// WITH NO YEAR, and this war has now run across four of them, so
			// it is published as the text it is rather than resolved into a
			// date that would be a guess. Named _text to say so.
			props["status_date_text"] = v
		}
		if note := deepStateNote(f.Properties.Desc); note != "" {
			props["note"] = note
		}

		switch f.Geometry.Type {
		case "Point":
			lon, lat, ok := deepStatePoint(f.Geometry.Coords)
			if !ok {
				unusable++
				continue
			}
			props["precision"] = "volunteer OSINT estimate, not a surveyed or official position"
			points = append(points, Point{
				ID: id, Lat: lat, Lon: lon, Label: english, Time: at, Props: props,
			})

		case "Polygon", "MultiPolygon":
			rings := deepStateRings(f.Geometry.Type, f.Geometry.Coords)
			if len(rings) == 0 || len(rings[0]) < 3 {
				unusable++
				continue
			}
			// The OUTER ring is rings[0]; anything after it is a hole. Three
			// of today's 125 polygons have them. The centre comes from the
			// outer ring alone — averaging a hole's vertices in would drag the
			// mark off the shape it belongs to.
			lat, lon := ringCentre(rings[0])
			props["precision"] = "centre of a volunteer-drawn area; the outline is the claim, this mark is only somewhere to hover"
			points = append(points, Point{
				ID: id, Lat: lat, Lon: lon, Label: english, Time: at, Props: props,
			})

			// Every ring, holes included, so the drawn outline matches the
			// area the feature actually covers. closedRing closes each loop
			// and splits it at the antimeridian; nothing left in this theatre
			// goes near 180°, but the Kuril entry did before it was dropped
			// above, and the next volunteer edit might.
			var segs []Segment
			for _, ring := range rings {
				if len(ring) < 3 {
					continue
				}
				segs = append(segs, closedRing(ring)...)
			}
			if len(segs) == 0 {
				continue
			}
			routes = append(routes, Route{
				ID:       id,
				Label:    english,
				Segments: segs,
				// Deliberately a fresh map, not a share of props: a route and
				// its centre mark are two objects, and a later edit to one
				// must not reach the other through a shared reference.
				Props: map[string]any{
					"category": category,
					"status":   status,
					"source":   deepStateProvenance,
					"official": false,
				},
			})

		default:
			// A layer dying silently because upstream changed shape is the
			// standing failure mode for every feed in this package. Say it
			// out loud instead.
			unusable++
			slog.Warn("deepstate: unhandled geometry", "type", f.Geometry.Type, "key", key)
		}
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("deepstate: snapshot %d yielded no usable features from %d",
			snap.ID, len(snap.Map.Features))
	}
	if unusable > 0 {
		slog.Warn("deepstate: features skipped as unusable", "count", unusable)
	}
	slog.Debug("deepstate: built layer", "points", len(points), "routes", len(routes),
		"editorial_skipped", skipped, "snapshot", at)

	d.mu.Lock()
	d.routes = routes
	d.mu.Unlock()

	return points, nil
}

// FetchRoutes satisfies the optional Router interface, handing back the
// outlines the last Fetch built rather than downloading 628 KB a second time.
func (d *DeepState) FetchRoutes(ctx context.Context) ([]Route, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.routes, nil
}

// deepStateTime turns the snapshot id into a time, refusing to believe it if
// it is implausible.
//
// The id being a unix timestamp is an OBSERVED REGULARITY, NOT A DOCUMENTED
// CONTRACT, and a feed that silently stamps every point with 1970 because the
// field changed meaning is worse than one that stamps them with now. The lower
// bound is the invasion; the upper allows a little clock skew.
func deepStateTime(id int64) time.Time {
	t := time.Unix(id, 0).UTC()
	invasion := time.Date(2022, 2, 24, 0, 0, 0, 0, time.UTC)
	if t.Before(invasion) || t.After(time.Now().Add(24*time.Hour)) {
		slog.Warn("deepstate: snapshot id is not a plausible timestamp", "id", id)
		return time.Now().UTC()
	}
	return t
}

// deepStateName pulls the English label and the machine key out of the
// trilingual `name` field.
//
// THE FIELD IS THREE VALUES IN ONE STRING, SEPARATED BY "///":
//
//	"<Ukrainian> /// Unknown status /// geoJSON.status.unknown"
//
// Publishing it whole would put Ukrainian, English and an internal identifier
// in one tooltip; classifying on the English instead would break the moment
// somebody fixes a typo. So: classify on the key, label on the English, and
// never let the raw string out.
//
// Three shapes have to be handled, all present in a single live snapshot:
//
//   - three segments, 524 of 527 features — the documented case;
//   - TWO segments, no key at all (the 132nd and 328th brigade markers). Taking
//     "the last segment" as the key, which is the obvious implementation, hands
//     back "328th Airborne Assault Regiment" as a machine key and the Ukrainian
//     text as the label. Both wrong, and neither throws;
//   - FOUR segments, where the key appears twice in two spellings
//     ("geoJSON.units.bars-13" then "geoJSON.units.bars.13").
//
// The rule that survives all three: the key is the FIRST segment beginning
// with "geoJSON.", and English is the segment immediately before it. With no
// key at all, English is the last segment. That also degrades correctly if a
// fourth language is ever inserted ahead of the key.
func deepStateName(raw string) (english, key string, tmpl map[string]string) {
	parts := strings.Split(raw, "///")
	for i := range parts {
		// TrimSpace, not a manual cut: these segments are padded with U+00A0
		// NO-BREAK SPACE about as often as with a plain one, and several end
		// in a newline. Go's unicode.IsSpace covers U+00A0, so TrimSpace does
		// the right thing here — but note that squash() does NOT, because Go's
		// regexp \s is ASCII-only. That asymmetry is a real trap and is why
		// deepStateClean exists.
		parts[i] = strings.TrimSpace(parts[i])
	}

	keyIdx := -1
	for i, p := range parts {
		if strings.HasPrefix(p, "geoJSON.") {
			keyIdx = i
			break
		}
	}

	tmpl = map[string]string{}
	switch {
	case keyIdx > 0:
		key = parts[keyIdx]
		english = parts[keyIdx-1]
	case keyIdx == 0:
		// A key with nothing before it. There is no label to be had, and the
		// key is not one: an identifier in a tooltip is a leak, not a name.
		key = parts[0]
	default:
		english = parts[len(parts)-1]
	}

	for _, m := range deepStateTemplate.FindAllStringSubmatch(key, -1) {
		tmpl[strings.ToLower(m[1])] = m[2]
	}
	key = strings.TrimSpace(deepStateTemplate.ReplaceAllString(key, ""))

	return deepStateClean(english), key, tmpl
}

// deepStateClean makes a label fit to show.
//
// Two things squash() alone will not do. First, U+00A0 sits INSIDE labels as
// well as between segments — "Engels Airfield (Sign. KARAKUL)" — and Go's
// regexp \s does not match it, so squash leaves it: invisible until it breaks
// a search or a line-wrap. Second, a stray "{{at:...}}" must never reach a
// reader; the key is where those live, but belt and braces.
func deepStateClean(s string) string {
	s = strings.ReplaceAll(s, " ", " ")
	s = deepStateTemplate.ReplaceAllString(s, "")
	return squash(html.UnescapeString(s))
}

// deepStateNote extracts the English half of a feature's description.
//
// The same "///" trilingual trick as `name`, with two extra wrinkles: the
// separators are wrapped in HTML ("<br>///<br>"), and the machine segment is a
// bare reference like "geoJSON.descriptions.#35" rather than a dotted key. 388
// of 527 descriptions are not prose at all but a rendering directive —
// "{icon=enemy}" — and those are dropped.
//
// Taking the English half is also the decent thing to do. The Ukrainian text
// in these notes is wartime invective about the invading army; the English
// half, which DeepState wrote itself, is plain. Which half to publish is a
// real editorial choice and this is the one to make.
func deepStateNote(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || deepStateIconOnly.MatchString(raw) {
		return ""
	}
	parts := strings.Split(raw, "///")
	pick := parts[len(parts)-1]
	for i, p := range parts {
		if strings.Contains(p, "geoJSON.") && i > 0 {
			pick = parts[i-1]
			break
		}
	}
	// stripTags takes the <br> separators, and any anchor tags with them.
	return deepStateClean(stripTags(pick))
}

// deepStateClassify turns a machine key into a category and, for front-line
// features, a status. The key is dotted and hierarchical, so the family is its
// first component after the prefix: geoJSON.<family>.<leaf>.
func deepStateClassify(key string) (category, status string) {
	if !strings.HasPrefix(key, "geoJSON.") {
		return "unclassified", ""
	}
	comps := strings.Split(strings.TrimPrefix(key, "geoJSON."), ".")
	family := comps[0]
	leaf := ""
	if len(comps) > 1 {
		leaf = comps[1]
	}

	switch family {
	case "status":
		status = deepStateStatus[leaf]
		if status == "" {
			// A new status leaf is a change worth seeing rather than
			// swallowing, and the key is already machine-safe.
			status = leaf
		}
		return "frontline", status
	case "units":
		return "unit", ""
	case "airfield", "airport", "airbase":
		return "airbase", ""
	case "territories":
		// What survives deepStateEditorial: Crimea, the CADR/CALR, Tuzla,
		// Transnistria, Abkhazia and the Tskhinvali district — occupations
		// recognised as such internationally, which predate the 2022 line
		// rather than moving with it.
		return "occupied_territory", ""
	}
	// Snake Island, the Kerch bridge, the wreck of the Moskva: singular
	// fixtures of this war, each with a key all to itself.
	return "landmark", ""
}

// deepStateSlug makes an id fragment out of a machine key.
func deepStateSlug(key string) string {
	s := strings.ToLower(strings.TrimPrefix(key, "geoJSON."))
	s = strings.Trim(deepStateNonSlug.ReplaceAllString(s, "-"), "-")
	if s == "" {
		return "unkeyed"
	}
	return s
}

// deepStatePoint reads a Point's coordinates.
//
// EVERY COORDINATE IN THIS FILE IS A TRIPLE — [lon, lat, 0] — because the data
// began life as KML, where the third slot is altitude. All 15,364 of them are
// exactly 0, across points and ring vertices alike, so it is padding rather
// than elevation; publishing it as Alt would put every unit in this war at sea
// level on purpose. Dropped.
func deepStatePoint(raw json.RawMessage) (lon, lat float64, ok bool) {
	var c []float64
	if err := json.Unmarshal(raw, &c); err != nil || len(c) < 2 {
		return 0, 0, false
	}
	// GeoJSON order, longitude FIRST — which is also this upstream's order, so
	// there is no swap to do. The bug the Coord doc comment warns about puts
	// Ukraine in Somalia.
	return c[0], c[1], deepStateValid(c[0], c[1])
}

// deepStateRings normalises Polygon and MultiPolygon to a flat list of rings,
// outer ring first. MultiPolygon does not appear in today's snapshot; it is
// handled because a volunteer merging two zones in their editor is all it
// would take to produce one, and the alternative is losing a front-line
// polygon without a word.
func deepStateRings(kind string, raw json.RawMessage) [][]Coord {
	toRing := func(src [][]float64) []Coord {
		ring := make([]Coord, 0, len(src))
		for _, c := range src {
			if len(c) < 2 || !deepStateValid(c[0], c[1]) {
				continue
			}
			ring = append(ring, Coord{c[0], c[1]})
		}
		return ring
	}

	if kind == "Polygon" {
		var rings [][][]float64
		if err := json.Unmarshal(raw, &rings); err != nil {
			return nil
		}
		out := make([][]Coord, 0, len(rings))
		for _, r := range rings {
			out = append(out, toRing(r))
		}
		return out
	}

	var polys [][][][]float64
	if err := json.Unmarshal(raw, &polys); err != nil {
		return nil
	}
	var out [][]Coord
	for _, p := range polys {
		for _, r := range p {
			out = append(out, toRing(r))
		}
	}
	return out
}

// deepStateValid rejects the two ways a coordinate here can be junk: out of
// range, or Null Island. 0,0 is in the Gulf of Guinea and is what a missing
// value looks like once it has been through a JSON decoder.
func deepStateValid(lon, lat float64) bool {
	if lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return false
	}
	return lat != 0 || lon != 0
}
