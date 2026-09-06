package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Submarine cables — the routes, and where they come ashore.
//
// TeleGeography's public map data, in two parts that belong to one layer:
//
//	Fetch       -> 1,925 landing points, the places cables terminate
//	FetchRoutes -> 728 cable routes, 14,205 vertices between them
//
// The routes are the point of this layer. A landing point says the internet
// arrives at Marseille; the route says where it goes and which chokepoints it
// crosses on the way, which is the part nobody can infer.
//
// EVERY CABLE ARRIVES AS MultiLineString, AND THE PIECES MUST STAY SEPARATE.
// TeleGeography pre-splits each cable where it crosses the antimeridian, so a
// trans-Pacific cable is two runs that happen to belong to the same name.
// Concatenating them draws a straight line back across the whole planet — the
// single most visible way to get this layer wrong.
//
// NOTE THE HOST. The TeleGeography GitHub raw paths that older projects use now
// return 404; the live site's API still serves both files.
const (
	cableLandingURL = "https://www.submarinecablemap.com/api/v3/landing-point/landing-point-geo.json"
	cableRouteURL   = "https://www.submarinecablemap.com/api/v3/cable/cable-geo.json"
	// Per-cable detail. The geometry file carries only id, name and colour;
	// length, owners, year and planned status live one file down.
	cableDetailURL = "https://www.submarinecablemap.com/api/v3/cable/%s.json"
)

// How many cable-detail requests are in flight at once.
//
// 728 files at roughly 1 KB each is about a megabyte, fetched once a day. Eight
// at a time finishes in ~20 seconds and keeps us a well-behaved guest on a free
// public service; unbounded goroutines would open 728 sockets at once and read
// as an attack.
const cableDetailWorkers = 8

type CableLandings struct {
	client *http.Client
}

func NewCableLandings() *CableLandings {
	return &CableLandings{client: NewClient(60 * time.Second)}
}

func (c *CableLandings) Name() string { return "submarine_cables" }

// Standing infrastructure, not an event stream. A landing point is commissioned
// once and sits there for decades.
func (c *CableLandings) Interval() time.Duration { return 24 * time.Hour }

func (c *CableLandings) Timeout() time.Duration { return 240 * time.Second }

type cableLandingResponse struct {
	Features []struct {
		Properties struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"properties"`
		Geometry struct {
			Type        string    `json:"type"`
			Coordinates []float64 `json:"coordinates"`
		} `json:"geometry"`
	} `json:"features"`
}

func (c *CableLandings) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cableLandingURL, nil)
	if err != nil {
		return nil, fmt.Errorf("cables: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cables: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cables: status %d", resp.StatusCode)
	}

	var out cableLandingResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("cables: decode: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(out.Features))

	for _, f := range out.Features {
		// Only Point geometries; the same API serves LineStrings elsewhere and
		// a defensive check costs nothing.
		if f.Geometry.Type != "Point" || len(f.Geometry.Coordinates) < 2 {
			continue
		}

		// Landing point names arrive as "Bude, United Kingdom". Splitting gives
		// a short label for the map and the country as a filterable property,
		// rather than one string that is neither.
		name := f.Properties.Name
		country := ""
		if i := strings.LastIndex(name, ", "); i > 0 {
			country = name[i+2:]
			name = name[:i]
		}

		points = append(points, Point{
			ID:    "cable-lp-" + f.Properties.ID,
			Lat:   f.Geometry.Coordinates[1],
			Lon:   f.Geometry.Coordinates[0],
			Label: name,
			Time:  now,
			Props: map[string]any{
				"country": country,
				"kind":    "submarine cable landing",
			},
		})
	}

	return points, nil
}

type cableRouteResponse struct {
	Features []struct {
		Properties struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Color string `json:"color"`
		} `json:"properties"`
		Geometry struct {
			Type string `json:"type"`
			// MultiLineString: a list of runs, each a list of [lon, lat].
			Coordinates [][][]float64 `json:"coordinates"`
		} `json:"geometry"`
	} `json:"features"`
}

// FetchRoutes satisfies the optional Router interface.
func (c *CableLandings) FetchRoutes(ctx context.Context) ([]Route, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cableRouteURL, nil)
	if err != nil {
		return nil, fmt.Errorf("cables: build route request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cables: route request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cables: routes status %d", resp.StatusCode)
	}

	var out cableRouteResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("cables: decode routes: %w", err)
	}

	routes := make([]Route, 0, len(out.Features))

	for _, f := range out.Features {
		if f.Geometry.Type != "MultiLineString" {
			continue
		}

		segs := make([]Segment, 0, len(f.Geometry.Coordinates))
		for _, run := range f.Geometry.Coordinates {
			// A run of one vertex is not a line and Cesium rejects it.
			if len(run) < 2 {
				continue
			}
			seg := make(Segment, 0, len(run))
			for _, xy := range run {
				if len(xy) < 2 {
					continue
				}
				seg = append(seg, Coord{xy[0], xy[1]})
			}
			if len(seg) >= 2 {
				segs = append(segs, seg)
			}
		}
		if len(segs) == 0 {
			continue
		}

		routes = append(routes, Route{
			ID:       "cable-" + f.Properties.ID,
			Label:    f.Properties.Name,
			Segments: segs,
			Props: map[string]any{
				// The dataset ships a colour per cable, and using it is what
				// makes 728 overlapping routes readable rather than a single
				// tangle — neighbouring cables on the same corridor separate.
				"color": f.Properties.Color,
			},
		})
	}

	if len(routes) == 0 {
		return nil, fmt.Errorf("cables: parsed 0 usable routes")
	}

	c.enrich(ctx, routes)
	return routes, nil
}

type cableDetail struct {
	Length    string `json:"length"`
	Owners    string `json:"owners"`
	Suppliers string `json:"suppliers"`
	// rfs_year is an INT here while the sibling `rfs` field is a string. Typing
	// this as a string makes the whole document fail to decode, which would have
	// silently dropped enrichment on all 728 cables while everything still
	// rendered — the failure would have looked like "the API has no detail".
	RFSYear    int    `json:"rfs_year"`
	IsPlanned  bool   `json:"is_planned"`
	URL        string `json:"url"`
	LandingPts []struct {
		Name string `json:"name"`
	} `json:"landing_points"`
}

// enrich fills in per-cable detail, in place and best-effort.
//
// A cable whose detail request fails still renders with its geometry and name —
// losing the whole layer because one of 728 small files timed out would be a bad
// trade. Failures are silent by design here; the layer's own count is unchanged
// either way.
func (c *CableLandings) enrich(ctx context.Context, routes []Route) {
	sem := make(chan struct{}, cableDetailWorkers)
	var wg sync.WaitGroup
	var mu sync.Mutex

	for i := range routes {
		// The route ID is prefixed for global uniqueness; the upstream wants the
		// bare slug back.
		slug := strings.TrimPrefix(routes[i].ID, "cable-")
		if slug == "" {
			continue
		}

		wg.Add(1)
		go func(i int, slug string) {
			defer wg.Done()

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			d, err := c.detail(ctx, slug)
			if err != nil {
				return
			}

			mu.Lock()
			defer mu.Unlock()
			props := routes[i].Props
			if d.Length != "" {
				props["length"] = d.Length
			}
			if d.Owners != "" {
				props["owners"] = d.Owners
			}
			if d.RFSYear > 0 {
				props["rfs_year"] = d.RFSYear
			}
			if d.URL != "" {
				props["url"] = d.URL
			}
			props["planned"] = d.IsPlanned
			props["landing_points"] = len(d.LandingPts)
		}(i, slug)
	}

	wg.Wait()
}

func (c *CableLandings) detail(ctx context.Context, slug string) (*cableDetail, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf(cableDetailURL, url.PathEscape(slug)), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var d cableDetail
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return nil, err
	}
	return &d, nil
}
