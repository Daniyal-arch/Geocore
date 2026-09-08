package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TomTom traffic incidents — jams, roadworks, closures and accidents.
//
// THE ONLY SOURCE HERE THAT CANNOT BE POLLED GLOBALLY, AND NOT FOR COST REASONS.
// There is no global traffic endpoint and there could not be a useful one: a
// single London bounding box is 642 KB of road geometry, and traffic is a
// street-level phenomenon that means nothing at globe zoom. Asking for the world
// would be asking for tens of gigabytes to draw something invisible.
//
// So this source implements BboxFetcher and is served live from
// /feeds/{source}/bbox when a viewer looks somewhere. Its ordinary Fetch returns
// nothing, deliberately: there is no sensible global answer to cache.
//
// The free tier is also capped per day, which makes on-demand the only shape
// that works — a poll would burn the quota on places nobody is looking at.
const trafficURL = "https://api.tomtom.com/traffic/services/5/incidentDetails"

type Traffic struct {
	client *http.Client
	key    string
}

// NewTraffic returns nil without a key.
func NewTraffic(key string) Source {
	if key == "" {
		return nil
	}
	return &Traffic{client: NewClient(45 * time.Second), key: key}
}

func (t *Traffic) Name() string { return "traffic" }

// Long, because Fetch does no work. The interval exists only to satisfy the
// poller; the real cadence is however often somebody asks about a place.
func (t *Traffic) Interval() time.Duration { return 24 * time.Hour }

// Fetch returns nothing, on purpose.
//
// A global traffic snapshot is not a thing that exists. The layer appears in the
// list at zero and fills in when a viewer asks about somewhere — which is what
// the per-layer "show all in view" control is for.
func (t *Traffic) Fetch(ctx context.Context) ([]Point, error) {
	return []Point{}, nil
}

// FetchBbox satisfies BboxFetcher.
func (t *Traffic) FetchBbox(ctx context.Context, minLon, minLat, maxLon, maxLat float64) ([]Point, error) {
	// TomTom wants minLon,minLat,maxLon,maxLat — longitude first, both times.
	bbox := fmt.Sprintf("%.5f,%.5f,%.5f,%.5f", minLon, minLat, maxLon, maxLat)

	// The `fields` parameter is a BRACED GRAPHQL-ISH SELECTION, not a comma list.
	// Omitting it returns a minimal response with no delay, no description and no
	// category — the three things that make an incident worth drawing.
	fields := "{incidents{type,geometry{type,coordinates},properties{iconCategory," +
		"magnitudeOfDelay,events{description},startTime,endTime,delay,length}}}"

	q := url.Values{}
	q.Set("key", t.key)
	q.Set("bbox", bbox)
	q.Set("fields", fields)
	q.Set("language", "en-GB")
	q.Set("timeValidityFilter", "present")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trafficURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("traffic: build request: %w", Redact(err, t.key))
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := t.client.Do(req)
	if err != nil {
		// The key is a QUERY PARAMETER here, so url.Error embeds it in every
		// transport failure. Same trap as FIRMS.
		return nil, fmt.Errorf("traffic: request: %w", Redact(err, t.key))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("traffic: 403 — key rejected or daily quota exhausted")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("traffic: status %d", resp.StatusCode)
	}

	var out struct {
		Incidents []struct {
			Properties struct {
				IconCategory int     `json:"iconCategory"`
				Magnitude    int     `json:"magnitudeOfDelay"`
				StartTime    string  `json:"startTime"`
				EndTime      string  `json:"endTime"`
				Delay        *int    `json:"delay"`
				Length       float64 `json:"length"`
				Events       []struct {
					Description string `json:"description"`
				} `json:"events"`
			} `json:"properties"`
			Geometry struct {
				Type string `json:"type"`
				// LineString gives [][2]float64; a Point gives []float64. Decoded
				// loosely and normalised below rather than guessing which.
				Coordinates json.RawMessage `json:"coordinates"`
			} `json:"geometry"`
		} `json:"incidents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("traffic: decode: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(out.Incidents))

	for i, inc := range out.Incidents {
		lon, lat, ok := firstCoord(inc.Geometry.Coordinates)
		if !ok {
			continue
		}

		desc := ""
		if len(inc.Properties.Events) > 0 {
			desc = strings.TrimSpace(inc.Properties.Events[0].Description)
		}
		if desc == "" {
			desc = trafficCategory(inc.Properties.IconCategory)
		}

		props := map[string]any{
			"category": trafficCategory(inc.Properties.IconCategory),
			// 0 unknown, 1 minor, 2 moderate, 3 major, 4 undefined. Kept as the
			// number AND a word: the number sorts, the word reads.
			"severity": trafficSeverity(inc.Properties.Magnitude),
		}
		if inc.Properties.Delay != nil {
			props["delay_s"] = *inc.Properties.Delay
		}
		if inc.Properties.Length > 0 {
			props["length_m"] = int(inc.Properties.Length)
		}
		if inc.Properties.EndTime != "" {
			props["ends"] = inc.Properties.EndTime
		}

		t := now
		if inc.Properties.StartTime != "" {
			if parsed, err := time.Parse(time.RFC3339, inc.Properties.StartTime); err == nil {
				t = parsed.UTC()
			}
		}

		points = append(points, Point{
			// TomTom incidents carry no stable id in this projection, so one is
			// composed from position and index. Traffic is ephemeral enough that
			// a durable identity would not buy anything.
			ID:    fmt.Sprintf("tt-%.4f-%.4f-%d", lat, lon, i),
			Lat:   lat,
			Lon:   lon,
			Label: desc,
			Time:  t,
			Props: props,
		})
	}

	return points, nil
}

// firstCoord pulls the first [lon, lat] out of either a Point or a LineString.
func firstCoord(raw json.RawMessage) (lon, lat float64, ok bool) {
	if len(raw) == 0 {
		return 0, 0, false
	}
	// LineString: [[lon,lat], ...]
	var line [][]float64
	if json.Unmarshal(raw, &line) == nil && len(line) > 0 && len(line[0]) >= 2 {
		return line[0][0], line[0][1], true
	}
	// Point: [lon,lat]
	var pt []float64
	if json.Unmarshal(raw, &pt) == nil && len(pt) >= 2 {
		return pt[0], pt[1], true
	}
	return 0, 0, false
}

// trafficCategory names TomTom's iconCategory codes.
func trafficCategory(c int) string {
	switch c {
	case 1:
		return "accident"
	case 2:
		return "fog"
	case 3:
		return "dangerous conditions"
	case 4:
		return "rain"
	case 5:
		return "ice"
	case 6:
		return "jam"
	case 7:
		return "lane closed"
	case 8:
		return "road closed"
	case 9:
		return "roadworks"
	case 10:
		return "wind"
	case 11:
		return "flooding"
	case 14:
		return "broken down vehicle"
	}
	return "incident"
}

func trafficSeverity(m int) string {
	switch m {
	case 1:
		return "minor"
	case 2:
		return "moderate"
	case 3:
		return "major"
	}
	return "unknown"
}
