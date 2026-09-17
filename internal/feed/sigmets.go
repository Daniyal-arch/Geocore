package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SIGMETs — the hazards aviation is actively being warned about, worldwide.
//
// A SIGMET is issued when a flight information region has weather significant
// enough to route around: embedded thunderstorms, severe turbulence, icing,
// mountain wave, a tropical cyclone, or volcanic ash. Two things make it worth
// a layer of its own rather than a footnote on the weather one.
//
// FIRST, IT IS A DECISION, NOT AN OBSERVATION. Someone with responsibility has
// looked at the situation and told every aircraft in a named region about it.
// That is a different and much stronger claim than a satellite pixel.
//
// SECOND, THE SHAPE IS THE INFORMATION. A SIGMET is an AREA — the polygon is
// what the message is about, and reducing it to a dot throws away the part a
// reader needs. So this source publishes both: a mark at the centre, which is
// what you hover, and the outline as a route, which is what you read.
//
// Volcanic ash deserves particular note. VA SIGMETs are the operational
// consequence of the volcano layer: an eruption matters to the world mostly
// through the airspace it closes, and this is where that shows up.
//
// Two endpoints, because the US and the rest of the world are served
// separately and in different shapes. Both are keyless.
const (
	sigmetIntlURL = "https://aviationweather.gov/api/data/isigmet?format=json"
	sigmetUSURL   = "https://aviationweather.gov/api/data/airsigmet?format=json"
)

type Sigmets struct {
	client *http.Client

	// FetchRoutes is called by the poller separately from Fetch, and fetching
	// twice would double the load on the AWC for one layer's worth of data.
	// So the outlines built during Fetch are kept here for the route call that
	// follows it.
	mu     sync.RWMutex
	routes []Route
}

func NewSigmets() *Sigmets { return &Sigmets{client: NewClient(60 * time.Second)} }

func (s *Sigmets) Name() string { return "sigmets" }

// SIGMETs are issued for a few hours at a time and amended as conditions move.
func (s *Sigmets) Interval() time.Duration { return 10 * time.Minute }

// sigmetRaw covers BOTH endpoints, whose field names disagree for the same
// quantities — the international feed says base/top/dir/spd, the US one says
// altitudeLow1/altitudeHi1/movementDir/movementSpd. Decoding into one struct
// with both spellings is far less error-prone than two near-identical types.
type sigmetRaw struct {
	ICAO    string `json:"icaoId"`
	FIRID   string `json:"firId"`
	FIRName string `json:"firName"`
	Series  string `json:"seriesId"`
	Hazard  string `json:"hazard"`
	Qual    string `json:"qualifier"`
	Geom    string `json:"geom"`
	From    int64  `json:"validTimeFrom"`
	To      int64  `json:"validTimeTo"`
	Receipt string `json:"receiptTime"`

	// international
	Base json.Number `json:"base"`
	Top  json.Number `json:"top"`
	Dir  string      `json:"dir"`
	Spd  string      `json:"spd"`
	Raw  string      `json:"rawSigmet"`

	// US
	AltLow  json.Number `json:"altitudeLow1"`
	AltHi   json.Number `json:"altitudeHi1"`
	MoveDir json.Number `json:"movementDir"`
	MoveSpd json.Number `json:"movementSpd"`
	RawUS   string      `json:"rawAirSigmet"`
	Type    string      `json:"airSigmetType"`

	// COORDS HAS TWO SHAPES AND THE FIELD THAT SAYS WHICH IS ONE LETTER.
	// geom "AREA" gives a flat list of vertices; geom "AREAS" — issued when
	// one message covers several disjoint cells, which is common over Africa —
	// gives a list OF those lists. Decoding straight into a vertex slice works
	// for 123 of today's 124 messages and then fails the whole endpoint on the
	// 124th, which is how the international half of this layer first came back
	// empty. Held raw and sorted out below.
	Coords json.RawMessage `json:"coords"`
}

type sigmetVertex struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// sigmetRings normalises both shapes to a list of rings.
func sigmetRings(raw json.RawMessage) [][]Coord {
	if len(raw) == 0 {
		return nil
	}
	toRing := func(vs []sigmetVertex) []Coord {
		ring := make([]Coord, 0, len(vs))
		for _, v := range vs {
			ring = append(ring, Coord{v.Lon, v.Lat})
		}
		return ring
	}
	var flat []sigmetVertex
	if err := json.Unmarshal(raw, &flat); err == nil {
		if len(flat) == 0 {
			return nil
		}
		return [][]Coord{toRing(flat)}
	}
	var nested [][]sigmetVertex
	if err := json.Unmarshal(raw, &nested); err != nil {
		return nil
	}
	out := make([][]Coord, 0, len(nested))
	for _, vs := range nested {
		if r := toRing(vs); len(r) >= 3 {
			out = append(out, r)
		}
	}
	return out
}

// hazardNames spells out the codes. The two endpoints do not even agree on
// these: the international feed says "TS", the US one "CONVECTIVE".
var hazardNames = map[string]string{
	"TS":         "Thunderstorms",
	"TSGR":       "Thunderstorms with hail",
	"TURB":       "Severe turbulence",
	"ICE":        "Severe icing",
	"MTW":        "Mountain wave",
	"VA":         "Volcanic ash",
	"TC":         "Tropical cyclone",
	"DS":         "Duststorm",
	"SS":         "Sandstorm",
	"RDOACT":     "Radioactive cloud",
	"CONVECTIVE": "Thunderstorms",
	"IFR":        "Instrument conditions",
	"MTN OBSCN":  "Mountains obscured",
}

// qualifierNames expand the intensity prefix. "EMBD TS" — thunderstorms buried
// inside other cloud, so a pilot cannot see them coming — is a materially
// worse warning than plain TS, and dropping the prefix would lose that.
var qualifierNames = map[string]string{
	"EMBD": "embedded",
	"OBSC": "obscured",
	"FRQ":  "frequent",
	"SQL":  "squall line",
	"ISOL": "isolated",
	"OCNL": "occasional",
	"SEV":  "severe",
	"MOD":  "moderate",
	"HVY":  "heavy",
}

func (s *Sigmets) Fetch(ctx context.Context) ([]Point, error) {
	type result struct {
		scope string
		raws  []sigmetRaw
		err   error
	}
	out := make(chan result, 2)
	for _, src := range []struct{ scope, url string }{
		{"international", sigmetIntlURL},
		{"US", sigmetUSURL},
	} {
		go func() {
			b, err := getBody(ctx, s.client, src.url, nil)
			if err != nil {
				out <- result{scope: src.scope, err: err}
				return
			}
			var raws []sigmetRaw
			if err := json.Unmarshal(b, &raws); err != nil {
				out <- result{scope: src.scope, err: err}
				return
			}
			out <- result{scope: src.scope, raws: raws}
		}()
	}

	var (
		points []Point
		routes []Route
		failed int
	)
	for i := 0; i < 2; i++ {
		r := <-out
		if r.err != nil {
			failed++
			slog.Warn("sigmets: endpoint failed", "scope", r.scope, "err", r.err)
			continue
		}
		for _, raw := range r.raws {
			for _, got := range sigmetPoints(raw, r.scope) {
				points = append(points, got.pt)
				if got.rt != nil {
					routes = append(routes, *got.rt)
				}
			}
		}
	}
	if failed == 2 {
		return nil, fmt.Errorf("sigmets: both endpoints unavailable")
	}

	// Stable order so the layer does not reshuffle between polls.
	sort.Slice(points, func(i, j int) bool { return points[i].ID < points[j].ID })

	s.mu.Lock()
	s.routes = routes
	s.mu.Unlock()

	return points, nil
}

// FetchRoutes satisfies the optional Router interface, handing back the
// outlines built by the most recent Fetch rather than fetching again.
func (s *Sigmets) FetchRoutes(ctx context.Context) ([]Route, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.routes, nil
}

type sigmetShape struct {
	pt Point
	rt *Route
}

func sigmetPoints(raw sigmetRaw, scope string) []sigmetShape {
	rings := sigmetRings(raw.Coords)
	if len(rings) == 0 {
		// Some messages are issued for a whole FIR with no polygon at all.
		// Without an area there is nothing honest to draw.
		return nil
	}
	from := time.Unix(raw.From, 0).UTC()
	to := time.Unix(raw.To, 0).UTC()
	if raw.To > 0 && to.Before(time.Now().Add(-1*time.Hour)) {
		// Expired more than an hour ago. The feed does clear these, but an
		// amended message can linger, and a stale hazard area is a lie.
		return nil
	}

	hazard := strings.ToUpper(strings.TrimSpace(raw.Hazard))
	name := hazardNames[hazard]
	if name == "" && hazard != "" {
		name = hazard
	}
	if name == "" {
		name = "Hazard"
	}
	if q := qualifierNames[strings.ToUpper(strings.TrimSpace(raw.Qual))]; q != "" {
		// ONLY IF IT IS NOT ALREADY SAYING IT. The hazard names below already
		// carry an intensity for the codes that only ever arrive severe —
		// "Severe turbulence", "Severe icing" — and blindly prefixing the
		// qualifier produced "Severe severe turbulence" on the live globe.
		if !strings.Contains(strings.ToLower(name), q) {
			name = upperFirst(q) + " " + strings.ToLower(name)
		}
	}

	region := strings.TrimSpace(raw.FIRName)
	if region == "" {
		region = strings.TrimSpace(raw.FIRID)
	}
	if region == "" {
		// The US endpoint names no FIR — every message is issued by KKCI, so
		// saying so tells a reader nothing. The states the message covers are
		// on their own line in the text, and those are what a reader wants.
		region = sigmetUSRegion(raw.RawUS)
	}
	if region == "" {
		region = strings.TrimSpace(raw.ICAO)
	}

	props := map[string]any{
		"hazard": hazard,
		"scope":  scope,
		"fir":    region,
		"issuer": strings.TrimSpace(raw.ICAO),
		// The polygon IS the message; the mark sits at its centre so there is
		// something to hover, and says so rather than implying a position.
		"precision": "centre of the warned area",
	}
	if raw.Qual != "" {
		props["qualifier"] = raw.Qual
	}
	if raw.Series != "" {
		props["series"] = raw.Series
	}
	if !from.IsZero() && raw.From > 0 {
		props["valid_from"] = from.Format(time.RFC3339)
	}
	if raw.To > 0 {
		props["valid_to"] = to.Format(time.RFC3339)
	}
	// Altitudes are FLIGHT LEVELS in feet, and "top FL530" is the number that
	// tells a reader whether a storm is one an airliner can climb over.
	if v, ok := firstNumber(raw.Top, raw.AltHi); ok {
		props["top_ft"] = v
	}
	if v, ok := firstNumber(raw.Base, raw.AltLow); ok {
		props["base_ft"] = v
	}
	if v, ok := firstNumber(raw.MoveSpd, json.Number(strings.TrimSpace(raw.Spd))); ok && v > 0 {
		props["move_kt"] = v
	}
	if v, ok := firstNumber(raw.MoveDir, json.Number(strings.TrimSpace(raw.Dir))); ok {
		props["move_deg"] = v
	} else if d := strings.TrimSpace(raw.Dir); d != "" && d != "-" {
		props["move_dir"] = d
	}
	if txt := sigmetBody(raw.Raw + raw.RawUS); txt != "" {
		props["raw"] = txt
	}

	label := name
	if region != "" {
		label += " — " + region
	}

	out := make([]sigmetShape, 0, len(rings))
	for i, ring := range rings {
		if len(ring) < 3 {
			continue
		}
		lat, lon := ringCentre(ring)
		id := fmt.Sprintf("sigmet-%s-%s-%s-%d", scope, raw.ICAO, raw.Series, raw.From)
		if len(rings) > 1 {
			// A multi-area message is several hazards sharing one text, so
			// each gets its own id rather than overwriting its siblings.
			id = fmt.Sprintf("%s-%d", id, i)
		}
		// Each area carries its own copy so a later edit to one cannot reach
		// the others through a shared map.
		areaProps := make(map[string]any, len(props)+1)
		for k, v := range props {
			areaProps[k] = v
		}
		if len(rings) > 1 {
			areaProps["area"] = fmt.Sprintf("%d of %d", i+1, len(rings))
		}
		pt := Point{
			ID:    id,
			Lat:   lat,
			Lon:   lon,
			Label: label,
			Time:  from,
			Props: areaProps,
		}
		if raw.From == 0 {
			pt.Time = time.Now().UTC()
		}
		out = append(out, sigmetShape{
			pt: pt,
			rt: &Route{
				ID:    id,
				Label: label,
				// THE OUTLINE CARRIES WHAT THE MARK CARRIES.
				//
				// It used to carry {hazard, scope} and nothing else, on the
				// assumption that anyone wanting detail would hover the mark at
				// the centre. On a globe that is exactly backwards: the outline
				// is the big target and the mark is a dot inside it, so the
				// shape is what a cursor actually lands on — and it answered
				// with two fields and no altitude, no validity, no text.
				Segments: closedRing(ring),
				Props:    areaProps,
			},
		})
	}
	return out
}

// sigmetBody drops the OUTLOOK block that US convective SIGMETs append.
//
// Every one of the eleven US messages carries the SAME multi-paragraph
// outlook, which is four times the length of the message itself and identical
// across all of them — so kept whole, the tooltip is mostly boilerplate that
// says nothing about the hazard being hovered.
func sigmetBody(txt string) string {
	if i := strings.Index(txt, "OUTLOOK VALID"); i > 0 {
		txt = txt[:i]
	}
	return squash(txt)
}

// sigmetUSRegion pulls the state list out of a US convective SIGMET.
//
// The text runs: header, bulletin id, "VALID UNTIL ...", then a bare line of
// state abbreviations ("NY PA OH LE"), then the "FROM" geometry. The state
// line is the one immediately before FROM.
func sigmetUSRegion(raw string) string {
	lines := strings.Split(raw, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "FROM ") && i > 0 {
			prev := squash(lines[i-1])
			// Guard against the geometry line being first: a state list is
			// short, upper-case and has no digits.
			if prev == "" || len(prev) > 40 || strings.ContainsAny(prev, "0123456789-") {
				return ""
			}
			return prev
		}
	}
	return ""
}

// firstNumber returns the first of the candidates that parses as a number.
// The two endpoints populate different spellings of the same field and leave
// the other null, so "whichever one is there" is exactly the rule.
func firstNumber(cands ...json.Number) (float64, bool) {
	for _, c := range cands {
		s := strings.TrimSpace(string(c))
		if s == "" || s == "null" || s == "-" {
			continue
		}
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			return v, true
		}
	}
	return 0, false
}

// ringCentre averages the vertices, UNWRAPPING LONGITUDE FIRST.
//
// Oakland Oceanic's FIR straddles the antimeridian and issues about a tenth of
// all international SIGMETs. Averaging +179 and -179 naively gives 0 — a mark
// in the Gulf of Guinea for a storm in the Pacific.
func ringCentre(ring []Coord) (lat, lon float64) {
	if len(ring) == 0 {
		return 0, 0
	}
	var sumLat, sumLon float64
	prev := ring[0][0]
	unwrapped := prev
	for i, c := range ring {
		if i > 0 {
			d := c[0] - prev
			if d > 180 {
				d -= 360
			} else if d < -180 {
				d += 360
			}
			unwrapped += d
			prev = c[0]
		}
		sumLon += unwrapped
		sumLat += c[1]
	}
	lat = sumLat / float64(len(ring))
	lon = math.Mod(sumLon/float64(len(ring))+540, 360) - 180
	return lat, lon
}

// closedRing turns the vertex list into drawable segments, closing the loop and
// SPLITTING AT THE ANTIMERIDIAN.
//
// This is the failure the Route type's own doc comment warns about: a polygon
// with a vertex at 178°E and the next at 177°W is 5° wide, but drawn as one
// run it becomes a 355° band straight across the planet. Any Pacific SIGMET
// shows it instantly.
func closedRing(ring []Coord) []Segment {
	if len(ring) < 2 {
		return nil
	}
	pts := ring
	// Close the loop unless the source already did.
	first, last := ring[0], ring[len(ring)-1]
	if first[0] != last[0] || first[1] != last[1] {
		pts = append(append(make([]Coord, 0, len(ring)+1), ring...), first)
	}

	var (
		segs Segment
		out  []Segment
	)
	segs = append(segs, pts[0])
	for i := 1; i < len(pts); i++ {
		if math.Abs(pts[i][0]-pts[i-1][0]) > 180 {
			if len(segs) > 1 {
				out = append(out, segs)
			}
			segs = Segment{pts[i]}
			continue
		}
		segs = append(segs, pts[i])
	}
	if len(segs) > 1 {
		out = append(out, segs)
	}
	return out
}
