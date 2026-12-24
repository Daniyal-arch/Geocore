package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// GDACS — Global Disaster Alert and Coordination System (UN/EC).
//
// Verified 2026-09-02: 100 events, HTTP 200, no auth.
// Earthquakes, cyclones, floods, volcanoes, droughts and wildfires with a
// Green/Orange/Red alert level. world-intel-mcp uses this; none of the four
// globe repos do, so it is cheap differentiation.
const gdacsURL = "https://www.gdacs.org/gdacsapi/api/events/geteventlist/SEARCH" +
	"?fromDate=&toDate=&alertlevel=Green;Orange;Red"

type GDACS struct {
	client *http.Client
}

// GDACS is slow — measured at 20.7 s for a normal response, and it timed out
// entirely at 30 s. 60 s is not generosity, it is the observed requirement.
func NewGDACS() *GDACS {
	return &GDACS{client: NewClient(90 * time.Second)}
}

// Timeout satisfies feed.Timeouter. Measured: 34.9 s and 38.1 s on two
// consecutive live calls. 90 s is headroom over observed worst case, not a guess.
func (g *GDACS) Timeout() time.Duration { return 90 * time.Second }

func (g *GDACS) Name() string            { return "gdacs_disasters" }
func (g *GDACS) Interval() time.Duration { return 15 * time.Minute }

type gdacsResponse struct {
	Features []struct {
		Geometry struct {
			Coordinates []float64 `json:"coordinates"` // [lon, lat]
		} `json:"geometry"`
		Properties struct {
			EventID    json.Number `json:"eventid"` // sometimes int, sometimes string
			EventType  string      `json:"eventtype"`
			EventName  string      `json:"eventname"`
			AlertLevel string      `json:"alertlevel"`
			FromDate   string      `json:"fromdate"`
			Country    string      `json:"country"`
			HTMLDesc   string      `json:"htmldescription"`
			Severity   struct {
				Severity     float64 `json:"severity"`
				SeverityText string  `json:"severitytext"`
			} `json:"severitydata"`
		} `json:"properties"`
	} `json:"features"`
}

// eventTypeName expands GDACS's two-letter codes.
var eventTypeName = map[string]string{
	"EQ": "Earthquake",
	"TC": "Tropical Cyclone",
	"FL": "Flood",
	"VO": "Volcano",
	"DR": "Drought",
	"WF": "Wildfire",
}

func (g *GDACS) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gdacsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("gdacs: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gdacs: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gdacs: status %d", resp.StatusCode)
	}

	var out gdacsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gdacs: decode: %w", err)
	}

	points := make([]Point, 0, len(out.Features))

	for _, f := range out.Features {
		if len(f.Geometry.Coordinates) < 2 {
			continue
		}
		p := f.Properties

		// GDACS timestamps have no timezone suffix; they are UTC.
		ts, err := time.Parse("2006-01-02T15:04:05", p.FromDate)
		if err != nil {
			ts = time.Now().UTC()
		}

		name := p.EventName
		if name == "" {
			// Many earthquakes have no name — build one that reads properly.
			name = eventTypeName[p.EventType]
			if name == "" {
				name = p.EventType
			}
			if p.Country != "" {
				name += " — " + p.Country
			}
		}

		points = append(points, Point{
			ID:    "gdacs_" + p.EventID.String(),
			Lat:   f.Geometry.Coordinates[1],
			Lon:   f.Geometry.Coordinates[0],
			Label: name,
			Time:  ts.UTC(),
			Props: map[string]any{
				"event_type":    eventTypeName[p.EventType],
				"alert_level":   p.AlertLevel, // Green | Orange | Red — drive colour from this
				"severity":      p.Severity.Severity,
				"severity_text": p.Severity.SeverityText,
				"country":       p.Country,
			},
		})
	}

	return points, nil
}
