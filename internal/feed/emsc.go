package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// EMSC — European-Mediterranean Seismological Centre, real-time seismicity.
//
// WHY A SECOND EARTHQUAKE FEED
// USGS is the global authority but its own network is densest over the United
// States; small events in Europe, Turkey, Iran and the Mediterranean either
// arrive late or never make the summary feed at all. EMSC aggregates the
// European national agencies (AFAD, INGV, GEOFON and others) and reports those
// within minutes. The two overlap on large quakes and complement each other on
// small ones, which is precisely the coverage gap worth filling.
//
// minmag=2 keeps this to events a person would care about. Without it the feed
// is dominated by M0-1 microseismicity around instrumented volcanoes.
const emscURL = "https://www.seismicportal.eu/fdsnws/event/1/query" +
	"?format=json&limit=500&minmag=2"

type EMSC struct {
	client *http.Client
}

func NewEMSC() *EMSC {
	return &EMSC{client: NewClient(30 * time.Second)}
}

func (e *EMSC) Name() string            { return "emsc_quakes" }
func (e *EMSC) Interval() time.Duration { return 5 * time.Minute }

type emscResponse struct {
	Features []struct {
		ID         string `json:"id"`
		Properties struct {
			UnID    string  `json:"unid"`
			Mag     float64 `json:"mag"`
			MagType string  `json:"magtype"`
			Depth   float64 `json:"depth"` // kilometres, positive
			Region  string  `json:"flynn_region"`
			Time    string  `json:"time"`
			Auth    string  `json:"auth"`
		} `json:"properties"`
		Geometry struct {
			Coordinates []float64 `json:"coordinates"`
		} `json:"geometry"`
	} `json:"features"`
}

func (e *EMSC) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, emscURL, nil)
	if err != nil {
		return nil, fmt.Errorf("emsc: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("emsc: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("emsc: status %d", resp.StatusCode)
	}

	var out emscResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("emsc: decode: %w", err)
	}

	points := make([]Point, 0, len(out.Features))

	for _, f := range out.Features {
		if len(f.Geometry.Coordinates) < 2 {
			continue
		}

		// DEPTH SIGN DIFFERS FROM USGS — check this before copying usgs.go.
		// USGS puts depth in coordinates[2] as a POSITIVE number of kilometres
		// and it has to be negated to become an altitude. EMSC has already done
		// that: depth 7.0 km arrives as coordinates[2] = -7.0. Negating it here
		// would put every European earthquake 7 km into the sky.
		//
		// The `depth` property is the positive number, so it is used for the
		// altitude and the raw coordinate is ignored — one source of truth
		// rather than two conventions to keep straight.
		altM := -f.Properties.Depth * 1000
		alt := &altM

		// EMSC timestamps are RFC 3339 but with a trailing "Z" after a fractional
		// second that Go's parser handles; a bad one must not drop the event.
		t, err := time.Parse(time.RFC3339, f.Properties.Time)
		if err != nil {
			t = time.Now().UTC()
		}

		id := f.Properties.UnID
		if id == "" {
			id = f.ID
		}

		points = append(points, Point{
			ID:    "emsc-" + id,
			Lat:   f.Geometry.Coordinates[1],
			Lon:   f.Geometry.Coordinates[0],
			Label: f.Properties.Region,
			Alt:   alt,
			Time:  t.UTC(),
			Props: map[string]any{
				// Same key as USGS so the frontend's magnitude scaling and
				// colour ramp apply without a second code path.
				"magnitude": f.Properties.Mag,
				"mag_type":  f.Properties.MagType,
				"depth_km":  f.Properties.Depth,
				"agency":    f.Properties.Auth,
			},
		})
	}

	return points, nil
}
