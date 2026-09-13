package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Dams, from Wikidata.
//
// WHY WIKIDATA AND NOT THE OBVIOUS DAM DATABASES
// Three were tried first and each failed for a concrete reason:
//
//   - GRanD, the standard academic database, is behind SEDAC registration.
//   - GOODD's figshare record could not be resolved — the article id 404s and
//     the search API returns nothing for it.
//   - OpenStreetMap via Overpass is the obvious open answer and CANNOT SERVE A
//     GLOBAL QUERY: `waterway=dam` worldwide returned HTTP 504 from both the
//     main endpoint and the kumi mirror. It works per-region, which would mean
//     tiling the planet for a layer that never changes.
//
// Wikidata answers globally in twelve seconds and is CC0 — no attribution
// obligation, no redistribution restriction, which matters for a public repo.
//
// REQUIRING A HEIGHT IS THE FILTER. Asking for every dam returns dikes, weirs
// and flood barriers by the tens of thousands; the unfiltered query hit an
// 8,000-row limit and was still mostly Dutch polder infrastructure. A recorded
// height is a decent proxy for "somebody considered this dam notable", and it
// gives 14,493 named structures worldwide.
const wikidataSPARQL = "https://query.wikidata.org/sparql"

// HEIGHT MUST BE READ WITH ITS UNIT, and this is not optional.
//
// The short form `wdt:P2048 ?height` gives a bare number with no unit, and
// Wikidata does not normalise: 156 dams record their height in FEET, one in
// centimetres, three with no unit at all. Taken as metres, Oroville Dam reads as
// 770 m — it is 235 m, or 770 feet — and it sorts above every genuine record on
// the planet. The tallest dam in the world is 305 m, so anything above that in
// the output is a unit error rather than a discovery.
//
// Reaching the unit costs the longer statement path through psv: and roughly
// twenty seconds more, which is the correct price for not publishing nonsense.
const damQuery = `SELECT ?dam ?damLabel ?coord ?countryLabel ?height ?unitLabel WHERE {
  ?dam wdt:P31/wdt:P279* wd:Q12323 ;
       wdt:P625 ?coord .
  ?dam p:P2048/psv:P2048 ?hv .
  ?hv wikibase:quantityAmount ?height ; wikibase:quantityUnit ?unit .
  OPTIONAL { ?dam wdt:P17 ?country }
  SERVICE wikibase:label { bd:serviceParam wikibase:language "en,mul" }
}`

type Dams struct {
	client *http.Client
}

func NewDams() *Dams {
	return &Dams{client: NewClient(180 * time.Second)}
}

func (d *Dams) Name() string { return "dams" }

// They are dams. Weekly is generous.
func (d *Dams) Interval() time.Duration { return 7 * 24 * time.Hour }

// The unit-aware query takes ~38 s against ~12 s for the bare one. Budgeted
// generously because a partial SPARQL response arrives as HTTP 200 with
// truncated JSON, not as an error.
func (d *Dams) Timeout() time.Duration { return 300 * time.Second }

// The SPARQL result, cached across restarts.
//
// This query costs Wikidata roughly forty seconds of real query time, and WDQS
// throttles a client that asks repeatedly — it stops mid-response, which arrives
// as HTTP 200 with truncated JSON rather than as a refusal. Three restarts in
// half an hour was enough to trigger it.
//
// Dams do not move and are not built often. One success carries the layer for a
// week, which is also the poll interval; the TTL sits just under it.
const (
	damCacheFile = "wikidata-dams.json"
	damCacheTTL  = 6 * 24 * time.Hour
)

type sparqlResponse struct {
	Results struct {
		Bindings []map[string]struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"bindings"`
	} `json:"results"`
}

// Wikidata returns points as the WKT literal "Point(lon lat)" — longitude
// first, inside a string, with no separate numeric fields.
var wktPoint = regexp.MustCompile(`Point\(([-0-9.eE]+)\s+([-0-9.eE]+)\)`)

// A Q-id where a label should be means the item has no label in any language we
// asked for. Showing "Q17406763" on a globe is worse than showing nothing.
var bareQID = regexp.MustCompile(`^Q\d+$`)

// toMetres converts a Wikidata quantity to metres, reporting whether it could.
//
// An unrecognised unit is DROPPED rather than assumed to be metres. A missing
// height is honest; a wrong one sorts to the top of the layer and is believed.
func toMetres(v float64, unit string) (float64, bool) {
	switch strings.ToLower(unit) {
	case "metre", "meter", "m":
		return v, true
	case "foot", "feet", "ft":
		return v * 0.3048, true
	case "centimetre", "centimeter", "cm":
		return v / 100, true
	case "kilometre", "kilometer", "km":
		return v * 1000, true
	}
	return 0, false
}

func (d *Dams) Fetch(ctx context.Context) ([]Point, error) {
	body, err := cachedBody("dams", damCacheFile, damCacheTTL, func() ([]byte, error) {
		return d.query(ctx)
	})
	if err != nil {
		return nil, fmt.Errorf("dams: %w", err)
	}

	// A SPARQL query that exceeds the server's time budget returns HTTP 200 with
	// TRUNCATED JSON — the connection simply stops mid-array. A decode error here
	// usually means the query got slower or we are being throttled, not that the
	// schema changed, so the byte count is worth reporting.
	var out sparqlResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("dams: decode %d bytes (query may have timed out server-side): %w",
			len(body), err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(out.Results.Bindings))

	// ONE ROW PER STATEMENT, NOT PER DAM.
	//
	// Walking `p:P2048/psv:P2048` to reach the unit also reaches every height
	// statement a dam has, and Wikidata often holds several — structural height,
	// height above the valley floor, a figure someone added from a different
	// source. Hoover Dam came back three times at 376 m, 376 m and 221.4 m (the
	// true structural height), so the globe showed three Hoover Dams stacked on
	// each other and the layer sorted by the wrong one.
	//
	// Keeping the SMALLEST plausible height is deliberate: the alternatives all
	// measure from something lower down — a valley floor, a foundation, a
	// riverbed — so the largest figure is the one most likely to be measuring
	// something other than the dam.
	seen := make(map[string]int, len(out.Results.Bindings))

	for _, b := range out.Results.Bindings {
		m := wktPoint.FindStringSubmatch(b["coord"].Value)
		if len(m) != 3 {
			continue
		}
		lon, err1 := strconv.ParseFloat(m[1], 64)
		lat, err2 := strconv.ParseFloat(m[2], 64)
		if err1 != nil || err2 != nil {
			continue
		}

		name := b["damLabel"].Value
		if name == "" || bareQID.MatchString(name) {
			continue
		}

		props := map[string]any{}
		// HEIGHT IS NOT ALWAYS A NUMBER. Wikidata models "unknown value" as a
		// blank node, so this field can arrive as
		// "http://www.wikidata.org/.well-known/genid/04ae4a61...". Parsing it
		// blindly panics a naive float conversion; here it simply means the
		// height is unknown despite the property existing.
		if h, err := strconv.ParseFloat(b["height"].Value, 64); err == nil && h > 0 {
			// IMPLAUSIBLE HEIGHTS ARE DROPPED, not shown.
			// Jinping-I, the tallest dam on Earth, is 305 m. Anything materially
			// above that is a bad record or a measurement of something else —
			// and because this layer sorts and sizes by height, one wrong figure
			// takes the top of the list and is believed.
			if m, ok := toMetres(h, b["unitLabel"].Value); ok && m <= 350 {
				props["height_m"] = m
			}
		}
		if c := b["countryLabel"].Value; c != "" && !bareQID.MatchString(c) {
			props["country"] = c
		}
		if uri := b["dam"].Value; uri != "" {
			props["wikidata"] = strings.TrimPrefix(uri, "http://www.wikidata.org/entity/")
		}

		id := "dam-" + strings.TrimPrefix(b["dam"].Value, "http://www.wikidata.org/entity/")

		if idx, dup := seen[id]; dup {
			// Already have this dam; keep whichever height is smaller.
			prev, hasPrev := points[idx].Props["height_m"].(float64)
			next, hasNext := props["height_m"].(float64)
			if hasNext && (!hasPrev || next < prev) {
				points[idx].Props["height_m"] = next
			}
			continue
		}

		seen[id] = len(points)
		points = append(points, Point{
			ID:    id,
			Lat:   lat,
			Lon:   lon,
			Label: name,
			Time:  now,
			Props: props,
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("dams: no usable rows in %d bindings", len(out.Results.Bindings))
	}
	return points, nil
}

// query runs the SPARQL request and returns the raw result.
func (d *Dams) query(ctx context.Context) ([]byte, error) {
	q := url.Values{}
	q.Set("query", damQuery)
	q.Set("format", "json")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		wikidataSPARQL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	// Wikidata requires a descriptive User-Agent and throttles generic ones.
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/sparql-results+json")

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}
