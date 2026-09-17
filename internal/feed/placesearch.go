package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Place search — "where is Hormuz", answered by the server rather than the browser.
//
// WHY THIS IS NOT A FETCH FROM THE PAGE
// Nominatim's usage policy asks for one request per second from an identified
// application. A browser cannot honour that on behalf of everyone else looking
// at the globe: each tab would keep its own count, keystrokes would each become
// a request, and the identifying user agent is not the page's to set. Routed
// through here it joins the same process-wide gap every other Nominatim caller
// in this package waits for — see throttle in geocoder.go.
//
// HOW THIS DIFFERS FROM THE GEOCODER NEXT DOOR
// That one places warning REGIONS and deliberately accepts only administrative
// boundaries, because its first hit for "Kreis Nordfriesland - Küste" was a
// holiday apartment. A search box wants the opposite: somebody typing "Hormuz"
// means the strait, and "Etna" the mountain, neither of which is an
// administrative anything. So this accepts whatever the gazetteer returns and
// hands back several candidates for the viewer to choose between, rather than
// guessing on their behalf.
type PlaceSearch struct {
	client *http.Client

	mu    sync.Mutex
	cache map[string][]Place
}

// Place is one candidate answer.
type Place struct {
	Name string  `json:"name"`
	Lat  float64 `json:"lat"`
	Lon  float64 `json:"lon"`
	// Kind is the gazetteer's own word for it: "strait", "city", "volcano".
	Kind string `json:"kind,omitempty"`
	// THE BOX MATTERS AS MUCH AS THE POINT. Flying to the centroid of Russia at
	// a fixed height is useless; flying to a box frames the thing that was
	// asked for, whether that is a country or a street. Degrees, and zero when
	// the gazetteer did not give one.
	South float64 `json:"south,omitempty"`
	North float64 `json:"north,omitempty"`
	West  float64 `json:"west,omitempty"`
	East  float64 `json:"east,omitempty"`
}

const placeCacheFile = "place-search.json"

func NewPlaceSearch() *PlaceSearch {
	p := &PlaceSearch{
		client: NewClient(20 * time.Second),
		cache:  map[string][]Place{},
	}
	if b, _, ok := loadCache(placeCacheFile); ok {
		_ = json.Unmarshal(b, &p.cache)
	}
	return p
}

type placeHit struct {
	Lat         string   `json:"lat"`
	Lon         string   `json:"lon"`
	DisplayName string   `json:"display_name"`
	Category    string   `json:"category"`
	Class       string   `json:"class"`
	Type        string   `json:"type"`
	AddressType string   `json:"addresstype"`
	BoundingBox []string `json:"boundingbox"`
}

// Lookup answers a search, from the table when it can.
//
// Searches repeat far more than feed geocoding does — the same few places get
// typed over and over — so a hit costs nothing and, more to the point, does not
// spend the one request per second that the feeds also need.
func (p *PlaceSearch) Lookup(ctx context.Context, q string) ([]Place, error) {
	key := strings.ToLower(strings.TrimSpace(q))
	if key == "" {
		return nil, nil
	}
	p.mu.Lock()
	hit, ok := p.cache[key]
	p.mu.Unlock()
	if ok {
		return hit, nil
	}

	nominatimWait(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	v := url.Values{}
	v.Set("q", q)
	v.Set("format", "jsonv2")
	v.Set("limit", "5")
	// Without this the box is absent and every result is a bare point.
	v.Set("addressdetails", "0")
	// ASK FOR ENGLISH. The gazetteer answers in the local script by default, so
	// searching Hormuz returned تنگه هرمز and Kaliningrad returned Калининград —
	// correct, and unreadable in a label the searcher is meant to pick from.
	v.Set("accept-language", "en")

	b, err := getBody(ctx, p.client, nominatimURL+"?"+v.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("place search: %w", err)
	}
	var hits []placeHit
	if err := json.Unmarshal(b, &hits); err != nil {
		return nil, fmt.Errorf("place search: decode: %w", err)
	}

	out := make([]Place, 0, len(hits))
	for _, h := range hits {
		lat, e1 := strconv.ParseFloat(h.Lat, 64)
		lon, e2 := strconv.ParseFloat(h.Lon, 64)
		if e1 != nil || e2 != nil {
			continue
		}
		kind := h.AddressType
		if kind == "" {
			kind = h.Type
		}
		pl := Place{Name: h.DisplayName, Lat: lat, Lon: lon, Kind: kind}
		// boundingbox is [south, north, west, east], all strings.
		if len(h.BoundingBox) == 4 {
			f := make([]float64, 4)
			good := true
			for i, sv := range h.BoundingBox {
				x, err := strconv.ParseFloat(sv, 64)
				if err != nil {
					good = false
					break
				}
				f[i] = x
			}
			if good {
				pl.South, pl.North, pl.West, pl.East = f[0], f[1], f[2], f[3]
			}
		}
		out = append(out, pl)
	}

	// A MISS IS CACHED TOO. Somebody who types a word the gazetteer does not
	// know will usually type it again, and re-asking spends the shared rate
	// limit to be told the same nothing.
	p.mu.Lock()
	p.cache[key] = out
	b2, err := json.Marshal(p.cache)
	p.mu.Unlock()
	if err == nil {
		saveCache(placeCacheFile, b2)
	}
	return out, nil
}
