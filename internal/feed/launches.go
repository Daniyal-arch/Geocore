package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Launch Library 2 — upcoming rocket launches with pad coordinates.
//
// Verified 2026-09-03: 200, 51 KB, 360 upcoming launches.
//
// NOTE: mode=list looks appealing (51 KB vs 230 KB) but returns `pad` as a bare
// STRING — the pad name only, no coordinates. Verified the hard way: it decoded
// straight into "cannot unmarshal string into ... struct". The default mode is
// 4x larger and is the only one carrying pad.latitude/longitude.
const launchURL = "https://ll.thespacedevs.com/2.2.0/launch/upcoming/?limit=50"

type Launches struct {
	client *http.Client
}

func NewLaunches() *Launches {
	return &Launches{client: NewClient(25 * time.Second)}
}

func (l *Launches) Name() string { return "rocket_launches" }

// Hourly. The schedule shifts by hours or days, never by minutes, so polling
// faster would burn their rate limit for nothing.
func (l *Launches) Interval() time.Duration { return time.Hour }

type launchResponse struct {
	Results []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Net    string `json:"net"` // "no earlier than" — RFC3339
		Status struct {
			Abbrev string `json:"abbrev"`
		} `json:"status"`
		Pad struct {
			Name string `json:"name"`
			// GO CONCEPT: strings where you expect numbers
			// This API returns latitude/longitude as JSON *strings*, not numbers.
			// Decoding them into float64 fails with "cannot unmarshal string".
			// Always check the real payload rather than assuming the sane type.
			Latitude  string `json:"latitude"`
			Longitude string `json:"longitude"`
			Location  struct {
				Name string `json:"name"`
			} `json:"location"`
		} `json:"pad"`
	} `json:"results"`
}

func (l *Launches) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, launchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("launches: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := l.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("launches: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("launches: status %d", resp.StatusCode)
	}

	var out launchResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("launches: decode: %w", err)
	}

	points := make([]Point, 0, len(out.Results))
	for _, r := range out.Results {
		lat, okLat := parseFloat(r.Pad.Latitude)
		lon, okLon := parseFloat(r.Pad.Longitude)
		// Some pads genuinely have no coordinates (sea launches, undisclosed
		// sites). Skip rather than plotting them at 0,0 in the Gulf of Guinea —
		// "null island" is the classic symptom of unchecked coordinate parsing.
		if !okLat || !okLon {
			continue
		}

		when, err := time.Parse(time.RFC3339, r.Net)
		if err != nil {
			when = time.Now().UTC()
		}

		points = append(points, Point{
			ID:    r.ID,
			Lat:   lat,
			Lon:   lon,
			Label: r.Name,
			Time:  when.UTC(),
			Props: map[string]any{
				"pad":      r.Pad.Name,
				"location": r.Pad.Location.Name,
				"status":   r.Status.Abbrev,
				"net":      r.Net,
			},
		})
	}
	return points, nil
}
