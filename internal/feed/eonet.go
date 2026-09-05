package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// NASA EONET — Earth Observatory Natural Event Tracker.
//
// Verified 2026-09-02: HTTP 200, no auth.
// Curated natural events — wildfires, storms, volcanoes, icebergs — each with a
// track of positions over time rather than a single point. Used by Third-Eye
// and world-intel-mcp.
const eonetURL = "https://eonet.gsfc.nasa.gov/api/v3/events?status=open&limit=200"

type EONET struct {
	client *http.Client
}

func NewEONET() *EONET {
	return &EONET{client: NewClient(25 * time.Second)}
}

func (e *EONET) Name() string            { return "nasa_eonet" }
func (e *EONET) Interval() time.Duration { return 30 * time.Minute }

type eonetResponse struct {
	Events []struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		Categories []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"categories"`
		Geometry []struct {
			Date           string  `json:"date"`
			Type           string  `json:"type"`
			MagnitudeValue float64 `json:"magnitudeValue"`
			MagnitudeUnit  string  `json:"magnitudeUnit"`
			// Point -> [lon, lat]; Polygon -> nested. Decode loosely and
			// handle both, because EONET mixes them in one array.
			Coordinates json.RawMessage `json:"coordinates"`
		} `json:"geometry"`
	} `json:"events"`
}

func (e *EONET) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, eonetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("eonet: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("eonet: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("eonet: status %d", resp.StatusCode)
	}

	var out eonetResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("eonet: decode: %w", err)
	}

	points := make([]Point, 0, len(out.Events))

	for _, ev := range out.Events {
		if len(ev.Geometry) == 0 {
			continue
		}
		// An event carries a track. Take the most recent position — the last
		// entry — because that is where the thing is now.
		g := ev.Geometry[len(ev.Geometry)-1]

		lat, lon, ok := decodeEONETCoords(g.Coordinates, g.Type)
		if !ok {
			continue // polygon we could not reduce; skip rather than guess
		}

		ts, err := time.Parse(time.RFC3339, g.Date)
		if err != nil {
			ts = time.Now().UTC()
		}

		category := ""
		if len(ev.Categories) > 0 {
			category = ev.Categories[0].Title
		}

		props := map[string]any{
			"category":    category,
			"track_len":   len(ev.Geometry),
		}
		if g.MagnitudeUnit != "" {
			props["magnitude"] = g.MagnitudeValue
			props["magnitude_unit"] = g.MagnitudeUnit
		}

		points = append(points, Point{
			ID:    ev.ID,
			Lat:   lat,
			Lon:   lon,
			Label: ev.Title,
			Time:  ts.UTC(),
			Props: props,
		})
	}

	return points, nil
}

// decodeEONETCoords handles both geometry shapes EONET emits.
//
// Point:   [lon, lat]
// Polygon: [[[lon,lat],[lon,lat],...]]  -> we take the first vertex, which is
//          a deliberate simplification: good enough to place a marker, wrong if
//          you need the real footprint. Revisit when polygons matter.
func decodeEONETCoords(raw json.RawMessage, geomType string) (lat, lon float64, ok bool) {
	if geomType == "Point" {
		var pt []float64
		if err := json.Unmarshal(raw, &pt); err != nil || len(pt) < 2 {
			return 0, 0, false
		}
		return pt[1], pt[0], true
	}

	var poly [][][]float64
	if err := json.Unmarshal(raw, &poly); err != nil {
		return 0, 0, false
	}
	if len(poly) == 0 || len(poly[0]) == 0 || len(poly[0][0]) < 2 {
		return 0, 0, false
	}
	return poly[0][0][1], poly[0][0][0], true
}
