package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Smithsonian Global Volcanism Program — the Holocene volcano catalogue.
//
// WHY THIS FEED EARNS ITS PLACE
// The globe already had a volcano ICON, fed only by whatever NASA EONET happened
// to be reporting that week — usually two or three. This is the authoritative
// list: 1,214 volcanoes that have erupted in the last ~12,000 years, which is
// the layer people actually mean when they say "show me volcanoes".
//
// Served as WFS GeoJSON from the Smithsonian's GeoServer. Verified with a real
// request: 1,214 features, all Point geometry, 2.4 MB.
const volcanoURL = "https://webservices.volcano.si.edu/geoserver/GVP-VOTW/ows" +
	"?service=WFS&version=2.0.0&request=GetFeature" +
	"&typeName=GVP-VOTW:Smithsonian_VOTW_Holocene_Volcanoes" +
	"&outputFormat=application/json"

type Volcanoes struct {
	client *http.Client
}

func NewVolcanoes() *Volcanoes {
	return &Volcanoes{client: NewClient(120 * time.Second)}
}

func (v *Volcanoes) Name() string { return "gvp_volcanoes" }

// A CATALOGUE, NOT A LIVE FEED. The Holocene list changes when the Smithsonian
// revises it — a few times a year at most. Polling it every five minutes would
// move 2.4 MB for nothing and is exactly the kind of thing that gets a client
// blocked from a public science service.
func (v *Volcanoes) Interval() time.Duration { return 24 * time.Hour }

// Timeout satisfies the optional Timeouter interface. GeoServer takes its time
// assembling 2.4 MB, comfortably past the poller's 30 s default.
func (v *Volcanoes) Timeout() time.Duration { return 120 * time.Second }

type volcanoResponse struct {
	Features []struct {
		Properties struct {
			Number   int     `json:"Volcano_Number"`
			Name     string  `json:"Volcano_Name"`
			Type     string  `json:"Primary_Volcano_Type"`
			Landform string  `json:"Volcanic_Landform"`
			LastYear float64 `json:"Last_Eruption_Year"`
			Country  string  `json:"Country"`
			Region   string  `json:"Region"`
			// Geological_Summary IS DELIBERATELY NOT DECODED. It is a multi-
			// paragraph essay per volcano; carrying it would turn a 1,214-point
			// layer into megabytes of prose that the globe never displays and
			// the browser re-downloads on every refresh.
		} `json:"properties"`
		Geometry struct {
			// [lon, lat] — longitude FIRST.
			Coordinates []float64 `json:"coordinates"`
		} `json:"geometry"`
	} `json:"features"`
}

func (v *Volcanoes) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, volcanoURL, nil)
	if err != nil {
		return nil, fmt.Errorf("volcanoes: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("volcanoes: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("volcanoes: status %d", resp.StatusCode)
	}

	var out volcanoResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("volcanoes: decode: %w", err)
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(out.Features))

	for _, f := range out.Features {
		if len(f.Geometry.Coordinates) < 2 {
			continue
		}

		props := map[string]any{
			"type":    f.Properties.Type,
			"country": f.Properties.Country,
			"region":  f.Properties.Region,
		}
		// Last_Eruption_Year is NEGATIVE FOR BC. West Eifel comes back as -8300,
		// meaning 8300 BC, not "year minus 8300". Rendering it raw would print
		// "-8300" next to a volcano; formatting it says something true.
		if y := int(f.Properties.LastYear); y != 0 {
			if y < 0 {
				props["last_eruption"] = strconv.Itoa(-y) + " BC"
			} else {
				props["last_eruption"] = strconv.Itoa(y)
			}
		}

		points = append(points, Point{
			ID:    "gvp-" + strconv.Itoa(f.Properties.Number),
			Lat:   f.Geometry.Coordinates[1],
			Lon:   f.Geometry.Coordinates[0],
			Label: f.Properties.Name,
			// A catalogue has no per-feature timestamp. Stamping the poll time
			// is honest: it says when we learned this, not when it happened.
			Time:  now,
			Props: props,
		})
	}

	return points, nil
}
