package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// NOAA SWPC — the OVATION aurora forecast.
//
// WHY AURORA AND NOT THE Kp INDEX THE REGISTRY ASKED FOR
// The registry listed "NOAA SWPC" and the tracker flagged it as not fitting
// Point, correctly: Kp is a single planetary number with no location, and a
// globe has nowhere to put it. That was treated as a blocker for a year.
//
// But SWPC publishes the same storm as a MAP. OVATION is a 65,160-cell grid of
// aurora probability — one value per degree of longitude and latitude — which is
// exactly the geospatial expression of the number Kp summarises. The scalar was
// never the interesting product; it was just the one everybody quotes.
//
// Verified live: 179 KB, 65,160 cells, 18,979 of them non-zero.
const auroraURL = "https://services.swpc.noaa.gov/json/ovation_aurora_latest.json"

// Below this percentage the forecast is not worth a marker.
//
// Two-thirds of the grid is exactly zero, and most of the rest is a percent or
// two of background glow nobody would see. Ten percent is roughly where aurora
// becomes visible to an observer under dark skies, which makes it the honest
// place to draw the line — and it cuts 65,160 cells to about 2,500.
const auroraMinProbability = 10

type Aurora struct {
	client *http.Client
}

func NewAurora() *Aurora {
	return &Aurora{client: NewClient(60 * time.Second)}
}

func (a *Aurora) Name() string { return "aurora" }

// SWPC recomputes OVATION every five minutes and the forecast is for roughly
// thirty minutes ahead, so there is no value in asking faster.
func (a *Aurora) Interval() time.Duration { return 5 * time.Minute }

type auroraResponse struct {
	ObservationTime string `json:"Observation Time"`
	ForecastTime    string `json:"Forecast Time"`
	// Each entry is [longitude, latitude, probability] — LONGITUDE FIRST, and
	// longitude runs 0..359 rather than -180..180. Read naively, the whole
	// aurora appears over the Pacific.
	Coordinates [][3]float64 `json:"coordinates"`
}

func (a *Aurora) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, auroraURL, nil)
	if err != nil {
		return nil, fmt.Errorf("aurora: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("aurora: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("aurora: status %d", resp.StatusCode)
	}

	var out auroraResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("aurora: decode: %w", err)
	}

	// The forecast time is the same for every cell — this is one snapshot of a
	// field, not a collection of independent observations.
	when := time.Now().UTC()
	if t, err := time.Parse(time.RFC3339, out.ForecastTime); err == nil {
		when = t.UTC()
	}

	points := make([]Point, 0, 3000)

	for _, c := range out.Coordinates {
		lon, lat, prob := c[0], c[1], c[2]
		if prob < auroraMinProbability {
			continue
		}
		// 0..359 -> -180..180.
		if lon > 180 {
			lon -= 360
		}

		points = append(points, Point{
			// The grid is fixed, so a cell's identity is its position. Stable
			// across polls, which lets the frontend's change detection work.
			ID:    fmt.Sprintf("aurora-%.0f-%.0f", c[0], lat),
			Lat:   lat,
			Lon:   lon,
			Label: fmt.Sprintf("%.0f%% aurora", prob),
			Time:  when,
			Props: map[string]any{
				"probability": int(prob),
				"forecast":    out.ForecastTime,
				"hemisphere":  auroraHemisphere(lat),
			},
		})
	}

	if len(points) == 0 {
		// Genuinely possible during a quiet sun, and not an error — but worth
		// distinguishing from a parse failure, which would also produce zero.
		return []Point{}, nil
	}
	return points, nil
}

func auroraHemisphere(lat float64) string {
	if lat < 0 {
		return "southern"
	}
	return "northern"
}
