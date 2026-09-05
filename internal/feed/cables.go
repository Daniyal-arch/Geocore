package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Submarine cable landing points — where the internet comes ashore.
//
// TeleGeography's public map data. Landing points are the part of the submarine
// cable network that fits Point: a specific place on a coast where one or more
// cables terminate. The cable ROUTES are LineStrings and are not here — Point
// cannot represent a route, and adding a geometry concept is tracked separately
// in DATA.md.
//
// This layer is genuinely useful on its own. A cyclone bearing down on a landing
// point, or an earthquake near one, is a connectivity story, and the landing
// point is where that story is actually located.
//
// NOTE THE HOST. The TeleGeography GitHub raw paths that older projects use now
// return 404; the live site's API still serves this. Verified: 361 KB GeoJSON.
const cableLandingURL = "https://www.submarinecablemap.com/api/v3/landing-point/landing-point-geo.json"

type CableLandings struct {
	client *http.Client
}

func NewCableLandings() *CableLandings {
	return &CableLandings{client: NewClient(60 * time.Second)}
}

func (c *CableLandings) Name() string { return "cable_landings" }

// Standing infrastructure, not an event stream. A landing point is commissioned
// once and sits there for decades.
func (c *CableLandings) Interval() time.Duration { return 24 * time.Hour }

func (c *CableLandings) Timeout() time.Duration { return 90 * time.Second }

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
