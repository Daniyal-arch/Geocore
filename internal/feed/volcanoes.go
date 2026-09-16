package feed

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Smithsonian Global Volcanism Program — the Holocene volcano catalogue.
//
// WHY THIS FEED EARNS ITS PLACE
// The globe already had a volcano ICON, fed only by whatever NASA EONET happened
// to be reporting that week — usually two or three. This is the authoritative
// list: 1,214 volcanoes that have erupted in the last ~12,000 years, which is
// the layer people actually mean when they say "show me volcanoes".
//
// Served as WFS GeoJSON from the Smithsonian's GeoServer. Verified with a real
// request: 1,214 features, all Point geometry, 2.4 MB.
// THE SMITHSONIAN'S OWN SERVICE IS BEHIND A BOT WALL, so the catalogue comes
// from Wikidata instead.
//
// webservices.volcano.si.edu now answers every request — GetFeature and even
// GetCapabilities — with HTTP 503 and an HTML page titled "Smithsonian request
// verification", after two minutes of waiting. A browser User-Agent does not
// get through either. The service is up and declining automated clients, which
// is their right, and it left this layer dead: it ran for two weeks and then
// reported "upstream down" indefinitely, taking usgs_volcano_alerts with it
// because that feed needs this catalogue to place an alert.
//
// Wikidata carries 1,999 volcanoes with property P1886 — the Global Volcanism
// Program volcano number, the SAME identifier USGS reports alerts against —
// and coordinates for every one. That is more volcanoes than the Holocene
// list's 1,214, keyless, CC0, and the join the alerts feed needs still works.
//
// WHAT IS LOST, and the layer no longer claims otherwise: GVP's curated
// primary-volcano-type and last-eruption-year are not on every Wikidata item,
// so those props appear when known and are absent when not.
const volcanoQuery = `SELECT ?v ?vLabel ?gvp ?coord ?countryLabel ?elev ?typeLabel WHERE {
  ?v wdt:P1886 ?gvp ; wdt:P625 ?coord .
  OPTIONAL { ?v wdt:P17 ?country }
  OPTIONAL { ?v wdt:P2044 ?elev }
  OPTIONAL { ?v wdt:P31 ?type }
  SERVICE wikibase:label { bd:serviceParam wikibase:language "en,mul" }
}`

const (
	volcanoCacheFile = "wikidata-volcanoes.json"
	// Volcanoes do not move. Six days is generous, and the cache means a
	// Wikidata outage cannot blank the layer the way the Smithsonian one did.
	volcanoCacheTTL = 6 * 24 * time.Hour
)

// The GVP number -> position index, shared with the USGS alert feed.
//
// WHY THIS EXISTS: the USGS elevated-volcano API reports which volcanoes are on
// alert and at what colour code, but carries NO COORDINATES. What it does carry
// is `vnum`, the Smithsonian volcano number — the same identifier this feed uses
// to build its point IDs. So the alert feed joins onto this index to find out
// where its volcanoes actually are.
//
// That join only works because both sides key on a stable, published identifier
// rather than on a name. "Great Sitkin" matches; "Great Sitkin Volcano" and
// "Mt. Great Sitkin" would not.
var (
	gvpMu    sync.RWMutex
	gvpIndex map[string][2]float64 // vnum -> {lat, lon}
)

func putGVPIndex(m map[string][2]float64) {
	gvpMu.Lock()
	gvpIndex = m
	gvpMu.Unlock()
}

func getGVPIndex() map[string][2]float64 {
	gvpMu.RLock()
	defer gvpMu.RUnlock()
	return gvpIndex
}

type Volcanoes struct {
	client *http.Client
}

func NewVolcanoes() *Volcanoes {
	return &Volcanoes{client: NewClient(120 * time.Second)}
}

func (v *Volcanoes) Name() string { return "gvp_volcanoes" }

// A CATALOGUE, NOT A LIVE FEED. Volcanoes do not move and the list changes a
// few times a year; the result is cached on disk, so a poll is usually a file
// read.
func (v *Volcanoes) Interval() time.Duration { return 24 * time.Hour }

// Timeout satisfies the optional Timeouter interface. A two-thousand-row
// SPARQL query takes its time, comfortably past the poller's 30 s default.
func (v *Volcanoes) Timeout() time.Duration { return 120 * time.Second }

func (v *Volcanoes) Fetch(ctx context.Context) ([]Point, error) {
	var out sparqlResponse
	if err := cachedJSON("gvp_volcanoes", volcanoCacheFile, volcanoCacheTTL, func() ([]byte, error) {
		q := url.Values{}
		q.Set("query", volcanoQuery)
		q.Set("format", "json")
		return getBody(ctx, v.client, wikidataSPARQL+"?"+q.Encode(),
			map[string]string{"Accept": "application/sparql-results+json"})
	}, &out); err != nil {
		return nil, fmt.Errorf("volcanoes: %w", err)
	}

	now := time.Now().UTC()
	rows := out.Results.Bindings
	points := make([]Point, 0, len(rows))
	index := make(map[string][2]float64, len(rows))
	// vnum -> position in points, so a later row can improve an earlier mark.
	seenAt := make(map[string]int, len(rows))

	for _, b := range rows {
		m := wktPoint.FindStringSubmatch(b["coord"].Value)
		if len(m) != 3 {
			continue
		}
		lon, e1 := strconv.ParseFloat(m[1], 64)
		lat, e2 := strconv.ParseFloat(m[2], 64)
		if e1 != nil || e2 != nil {
			continue
		}
		vnum := strings.TrimSpace(b["gvp"].Value)
		name := b["vLabel"].Value
		if vnum == "" || name == "" || bareQID.MatchString(name) {
			continue
		}
		// AN ITEM WITH SEVERAL P31 VALUES YIELDS SEVERAL ROWS, and which one
		// arrives first is arbitrary. Etna is both a "mountain" and a
		// "stratovolcano"; taking the first row put "mountain" on a volcano
		// layer — true, and useless.
		//
		// Constraining the query to subclasses of volcano fixes it at the
		// source and costs 145 seconds against 7 — a traversal WDQS is slow at
		// and sometimes truncates mid-response. So the rows come back cheaply
		// and the choice is made here: a volcano type beats a generic one.
		t := b["typeLabel"].Value
		if bareQID.MatchString(t) {
			t = ""
		}
		if i, dup := seenAt[vnum]; dup {
			if isVolcanoType(t) {
				if _, had := points[i].Props["type"]; !had {
					points[i].Props["type"] = t
				}
			}
			continue
		}
		index[vnum] = [2]float64{lat, lon}
		seenAt[vnum] = len(points)

		props := map[string]any{"gvp_number": vnum}
		// ONLY A VOLCANO TYPE IS PUBLISHED. Where Wikidata knows only that the
		// thing is a "mountain" or an "island" the field is absent, because on
		// a volcano layer "type: mountain" is true and says nothing — and an
		// absent field reads as "not known", which is what it means.
		if isVolcanoType(t) {
			props["type"] = t
		}
		if c := b["countryLabel"].Value; c != "" && !bareQID.MatchString(c) {
			props["country"] = c
		}
		if e, err := strconv.ParseFloat(b["elev"].Value, 64); err == nil {
			props["elevation_m"] = e
		}
		points = append(points, Point{
			ID:    "gvp-" + vnum,
			Lat:   lat,
			Lon:   lon,
			Label: name,
			// A catalogue has no per-feature timestamp. Stamping the poll time
			// is honest: it says when we learned this, not when it happened.
			Time:  now,
			Props: props,
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("volcanoes: no usable rows in %d bindings", len(rows))
	}
	putGVPIndex(index)
	return points, nil
}

// ensureGVPIndex loads the catalogue index if nothing has populated it yet.
//
// WHY THIS IS NOT JUST A READ
// usgs_volcano_alerts cannot place its alerts without this index, and the two
// feeds poll independently: the catalogue runs on a 24-hour timer while the
// alerts feed runs every 15 minutes. At boot the alerts
// feed usually asks first, finds nothing, and then reports "upstream down" for a
// full 15 minutes over a race it has no way to see.
//
// Making the dependency self-sufficient removes the ordering question entirely:
// whoever needs the index first pays for it, and the answer is cached for
// everyone. No poll ordering, no startup sequencing, no shared scheduler.
func ensureGVPIndex(ctx context.Context, client *http.Client) (map[string][2]float64, error) {
	if idx := getGVPIndex(); idx != nil {
		return idx, nil
	}

	v := &Volcanoes{client: client}
	if _, err := v.Fetch(ctx); err != nil {
		return nil, fmt.Errorf("load GVP index: %w", err)
	}

	idx := getGVPIndex()
	if idx == nil {
		return nil, fmt.Errorf("GVP index still empty after a successful fetch")
	}
	return idx, nil
}

// isVolcanoType says whether a Wikidata class is a KIND OF VOLCANO rather than
// a generic landform. P31 on a volcano is frequently "mountain", "island" or
// "archipelago" — all correct, none of them what a volcano layer means by
// "type".
func isVolcanoType(v any) bool {
	s, _ := v.(string)
	s = strings.ToLower(s)
	if s == "" {
		return false
	}
	for _, kind := range []string{"volcan", "caldera", "crater", "cinder cone",
		"lava dome", "fumarole", "maar", "geyser", "tuff"} {
		if strings.Contains(s, kind) {
			return true
		}
	}
	return false
}
