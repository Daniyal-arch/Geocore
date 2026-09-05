package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// USGS earthquakes. Chosen as the first feed because it needs no API key, has a
// documented stable endpoint, updates every ~5 minutes, and produces something
// visible on a globe within minutes of starting.
//
// Feed: all earthquakes, past day. GeoJSON.
const usgsURL = "https://earthquake.usgs.gov/earthquakes/feed/v1.0/summary/all_day.geojson"

// USGS implements feed.Source.
//
// It holds its own *http.Client rather than using http.DefaultClient, because
// the default has NO TIMEOUT. A hung upstream would leak a goroutine forever.
// This is the single most common production bug in Go HTTP code.
type USGS struct {
	client *http.Client
}

// NewUSGS builds the source with a sane client.
func NewUSGS() *USGS {
	return &USGS{
		client: NewClient(20 * time.Second),
	}
}

func (u *USGS) Name() string            { return "usgs_quakes" }
func (u *USGS) Interval() time.Duration { return 5 * time.Minute }

// usgsResponse mirrors only the parts of the GeoJSON we actually use.
//
// GO CONCEPT: decoding JSON
// You do not have to model the whole payload. encoding/json ignores any field
// in the JSON that has no matching struct field. Declare what you need.
//
// These types are lowercase = private to this package. Nothing outside needs them.
type usgsResponse struct {
	Features []struct {
		ID         string `json:"id"`
		Properties struct {
			Mag   float64 `json:"mag"`
			Place string  `json:"place"`
			Time  int64   `json:"time"` // epoch milliseconds
			URL   string  `json:"url"`
		} `json:"properties"`
		Geometry struct {
			// GeoJSON order is [lon, lat, depth] — longitude FIRST.
			// Getting this backwards puts everything in the wrong hemisphere and
			// is the most common geospatial bug there is.
			Coordinates []float64 `json:"coordinates"`
		} `json:"geometry"`
	} `json:"features"`
}

// Fetch performs one poll.
func (u *USGS) Fetch(ctx context.Context) ([]Point, error) {
	// Build the request with the context attached, so cancelling ctx aborts it.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, usgsURL, nil)
	if err != nil {
		// GO CONCEPT: error wrapping
		// %w wraps the original error so callers can inspect it with errors.Is /
		// errors.As, while the message stays readable. Use %w, not %v.
		return nil, fmt.Errorf("usgs: build request: %w", err)
	}
	// Identify yourself. Some providers block unidentified clients outright —
	// Reddit does exactly this.
	req.Header.Set("User-Agent", userAgent)

	resp, err := u.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("usgs: request: %w", err)
	}
	// GO CONCEPT: defer
	// Runs when the surrounding function returns, on every path including panics.
	// Closing the body is mandatory — skipping it leaks the connection.
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("usgs: status %d", resp.StatusCode)
	}

	// Decode straight from the response stream rather than reading it all into
	// memory first. Cheaper, and it matters once payloads get large.
	var out usgsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("usgs: decode: %w", err)
	}

	// Pre-allocate with the length we know: make([]T, 0, n) sets capacity so
	// append never has to grow and copy the backing array.
	points := make([]Point, 0, len(out.Features))

	// GO CONCEPT: range
	// `for _, f := range xs` iterates values. `_` discards the index — Go refuses
	// to compile if you declare a variable and never use it.
	for _, f := range out.Features {
		// Defensive: a malformed feature would panic on index [1].
		// Never trust the shape of someone else's JSON.
		if len(f.Geometry.Coordinates) < 2 {
			continue
		}
		lon, lat := f.Geometry.Coordinates[0], f.Geometry.Coordinates[1]

		var alt *float64
		if len(f.Geometry.Coordinates) >= 3 {
			// Depth is km below surface, so negative altitude in metres.
			d := -f.Geometry.Coordinates[2] * 1000
			alt = &d
		}

		points = append(points, Point{
			ID:    f.ID,
			Lat:   lat,
			Lon:   lon,
			Label: f.Properties.Place,
			Alt:   alt,
			Time:  time.UnixMilli(f.Properties.Time).UTC(),
			Props: map[string]any{
				"magnitude": f.Properties.Mag,
				"url":       f.Properties.URL,
			},
		})
	}

	return points, nil
}
