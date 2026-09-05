package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// NOAA National Hurricane Center — active tropical cyclones.
//
// Verified 2026-09-03: 200, 16 KB, activeStorms array populated.
//
// COVERAGE CAVEAT: the NHC covers the Atlantic and Eastern/Central Pacific only.
// Western Pacific and Indian Ocean storms come from JTWC and are NOT included
// here. A globe showing this feed alone is empty over Asia during typhoon
// season, which looks like a bug and is actually a basin boundary. Say so in
// the UI rather than letting people assume the ocean is quiet.
const nhcURL = "https://www.nhc.noaa.gov/CurrentStorms.json"

type Cyclones struct {
	client *http.Client
}

func NewCyclones() *Cyclones {
	return &Cyclones{client: NewClient(20 * time.Second)}
}

func (c *Cyclones) Name() string { return "tropical_cyclones" }

// NHC issues advisories every 6 hours, with intermediate updates. 30 minutes
// catches intermediates promptly without hammering a government endpoint.
func (c *Cyclones) Interval() time.Duration { return 30 * time.Minute }

type nhcResponse struct {
	ActiveStorms []struct {
		ID             string `json:"id"`
		Name           string `json:"name"`
		Classification string `json:"classification"`
		// NHC sends coordinates TWICE: "latitude" as a hemisphere string
		// ("32.5N") and "latitudeNumeric" as a signed float (32.5). Use the
		// numeric pair — it removes a whole class of hemisphere-sign bugs.
		// Found by inspecting the real payload rather than assuming.
		LatNum         float64 `json:"latitudeNumeric"`
		LonNum         float64 `json:"longitudeNumeric"`
		IntensityKT    string  `json:"intensity"`
		PressureMB     string  `json:"pressure"`
		// These two are JSON NUMBERS, not strings — unlike intensity/pressure
		// beside them. Mixed typing in one object is common and is why every
		// feed here was verified against live output before being written.
		MovementDir    int     `json:"movementDir"`
		MovementSpeed  int     `json:"movementSpeed"`
		LastUpdate     string `json:"lastUpdate"`
		BinNumber      string `json:"binNumber"`
	} `json:"activeStorms"`
}

// parseHemiCoord turns "24.9N" or "71.4W" into a signed decimal degree.
//
// South and West are negative. Getting this wrong mirrors storms into the wrong
// hemisphere — and because Atlantic storms are all north/west, the mistake
// looks plausible until someone checks a map.
func parseHemiCoord(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	hemi := s[len(s)-1]
	num := s[:len(s)-1]
	v, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
	if err != nil {
		return 0, false
	}
	switch hemi {
	case 'S', 's', 'W', 'w':
		return -v, true
	case 'N', 'n', 'E', 'e':
		return v, true
	default:
		// No hemisphere letter — try the whole string as a signed number.
		v, err := strconv.ParseFloat(s, 64)
		return v, err == nil
	}
}

func (c *Cyclones) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nhcURL, nil)
	if err != nil {
		return nil, fmt.Errorf("cyclones: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cyclones: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cyclones: status %d", resp.StatusCode)
	}

	var out nhcResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("cyclones: decode: %w", err)
	}

	points := make([]Point, 0, len(out.ActiveStorms))
	for _, s := range out.ActiveStorms {
		// Guard against a decoded-but-empty record landing at null island.
		if s.LatNum == 0 && s.LonNum == 0 {
			continue
		}
		lat, lon := s.LatNum, s.LonNum

		when, err := time.Parse(time.RFC3339, s.LastUpdate)
		if err != nil {
			when = time.Now().UTC()
		}

		kt, _ := parseFloat(s.IntensityKT)
		mb, _ := parseFloat(s.PressureMB)

		points = append(points, Point{
			ID:    s.ID,
			Lat:   lat,
			Lon:   lon,
			Label: strings.TrimSpace(s.Classification + " " + s.Name),
			Time:  when.UTC(),
			Props: map[string]any{
				"classification": s.Classification,
				"name":           s.Name,
				"intensity_kt":   kt,
				"pressure_mb":    mb,
				"movement_dir":   s.MovementDir,
				"movement_kt":    s.MovementSpeed,
				"basin":          s.BinNumber,
			},
		})
	}
	return points, nil
}
