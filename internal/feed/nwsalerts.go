package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// US National Weather Service — active severe weather alerts.
//
// Verified 2026-09-03: 200, 835 KB. Note it REJECTS a `limit` parameter with
// HTTP 400 — passing one is what broke the first attempt.
//
// COVERAGE: United States and territories only. There is no global equivalent;
// Meteoalarm covers Europe but its legacy feed now 404s, so EU alerts are
// deferred until a working endpoint is confirmed.
const nwsURL = "https://api.weather.gov/alerts/active?status=actual&message_type=alert"

type NWSAlerts struct {
	client *http.Client
}

func NewNWSAlerts() *NWSAlerts {
	// 835 KB and occasionally slow — this endpoint needs a longer timeout than
	// the small JSON feeds.
	return &NWSAlerts{client: NewClient(45 * time.Second)}
}

func (n *NWSAlerts) Name() string            { return "nws_alerts" }
func (n *NWSAlerts) Interval() time.Duration { return 5 * time.Minute }

type nwsResponse struct {
	Features []struct {
		ID       string `json:"id"`
		Geometry *struct {
			Type string `json:"type"`
			// Polygon coordinates nest as [ring][point][lon,lat]; MultiPolygon
			// adds another level. Decoding into `any` and walking it lets one
			// field handle both without two struct definitions.
			Coordinates any `json:"coordinates"`
		} `json:"geometry"`
		Properties struct {
			Event       string `json:"event"`
			Severity    string `json:"severity"`
			Urgency     string `json:"urgency"`
			Certainty   string `json:"certainty"`
			Headline    string `json:"headline"`
			AreaDesc    string `json:"areaDesc"`
			Effective   string `json:"effective"`
			Expires     string `json:"expires"`
			SenderName  string `json:"senderName"`
		} `json:"properties"`
	} `json:"features"`
}

// centroid walks arbitrarily nested coordinate arrays and averages every
// [lon,lat] pair it finds.
//
// This is a *representative point*, not a true centroid — good enough to place
// a marker, wrong for area calculations. Many alerts also have NO geometry at
// all (they reference county zones by id instead), and those are skipped.
//
// GO CONCEPT: type switches
// `v := x.(type)` inside a switch tests the dynamic type held in an `any`.
// It is how you walk JSON of unknown shape safely — no casting, no panics.
func centroid(coords any) (lat, lon float64, ok bool) {
	var sumLat, sumLon float64
	var n int

	var walk func(any)
	walk = func(c any) {
		arr, isArr := c.([]any)
		if !isArr || len(arr) == 0 {
			return
		}
		// A [lon,lat] pair is a 2-element array of numbers.
		if len(arr) >= 2 {
			if x, okX := arr[0].(float64); okX {
				if y, okY := arr[1].(float64); okY {
					sumLon += x
					sumLat += y
					n++
					return
				}
			}
		}
		for _, item := range arr {
			walk(item)
		}
	}
	walk(coords)

	if n == 0 {
		return 0, 0, false
	}
	return sumLat / float64(n), sumLon / float64(n), true
}

func (n *NWSAlerts) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nwsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("nws: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	// weather.gov serves GeoJSON only when asked for it.
	req.Header.Set("Accept", "application/geo+json")

	resp, err := n.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("nws: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nws: status %d", resp.StatusCode)
	}

	var out nwsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("nws: decode: %w", err)
	}

	points := make([]Point, 0, len(out.Features))
	for _, f := range out.Features {
		// Zone-referenced alerts carry no geometry. Skipping them means the map
		// shows fewer alerts than the API reports — expected, not a bug.
		if f.Geometry == nil {
			continue
		}
		lat, lon, ok := centroid(f.Geometry.Coordinates)
		if !ok {
			continue
		}

		when, err := time.Parse(time.RFC3339, f.Properties.Effective)
		if err != nil {
			when = time.Now().UTC()
		}

		points = append(points, Point{
			ID:    f.ID,
			Lat:   lat,
			Lon:   lon,
			Label: f.Properties.Event,
			Time:  when.UTC(),
			Props: map[string]any{
				"severity":  f.Properties.Severity,
				"urgency":   f.Properties.Urgency,
				"certainty": f.Properties.Certainty,
				"headline":  f.Properties.Headline,
				"area":      f.Properties.AreaDesc,
				"expires":   f.Properties.Expires,
				"sender":    f.Properties.SenderName,
			},
		})
	}
	return points, nil
}
