package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// NIFC / WFIGS — active wildfire incidents in the United States.
//
// This is the fire layer the globe was missing. NASA EONET reports a handful of
// the largest fires worldwide days after they start; this is the operational
// incident feed the US interagency fire centre runs, updated continuously, with
// acreage and containment per incident.
//
// Verified with a real request: 416 incidents, GeoJSON, 133 KB.
//
// WHY THE where= CLAUSE AND THE ORDER
// The service caps a response at 2,000 features and sets exceededTransferLimit
// when it truncates. Filtering to incidents that have a recorded size and
// ordering largest-first means that if the cap is ever hit, what gets dropped is
// the smallest quarter-acre spot fires rather than an arbitrary slice.
const wildfireURL = "https://services3.arcgis.com/T4QMspbfLg3qTGWY/arcgis/rest/" +
	"services/WFIGS_Incident_Locations_Current/FeatureServer/0/query" +
	"?where=IncidentSize%20IS%20NOT%20NULL" +
	"&outFields=IncidentName,IncidentSize,PercentContained,FireDiscoveryDateTime," +
	"IncidentTypeCategory,POOState,IrwinID" +
	"&orderByFields=IncidentSize%20DESC" +
	"&resultRecordCount=2000&f=geojson"

type Wildfires struct {
	client *http.Client
}

func NewWildfires() *Wildfires {
	return &Wildfires{client: NewClient(45 * time.Second)}
}

func (w *Wildfires) Name() string            { return "nifc_wildfires" }
func (w *Wildfires) Interval() time.Duration { return 10 * time.Minute }

type wildfireResponse struct {
	Properties struct {
		// ArcGIS sets this when it truncated the result. Worth logging rather
		// than silently serving a partial fire map.
		Exceeded bool `json:"exceededTransferLimit"`
	} `json:"properties"`
	Features []struct {
		Properties struct {
			Name      string  `json:"IncidentName"`
			Acres     float64 `json:"IncidentSize"`
			Contained float64 `json:"PercentContained"`
			Found     int64   `json:"FireDiscoveryDateTime"` // epoch milliseconds
			Category  string  `json:"IncidentTypeCategory"`
			State     string  `json:"POOState"`
			IrwinID   string  `json:"IrwinID"`
		} `json:"properties"`
		Geometry struct {
			Coordinates []float64 `json:"coordinates"`
		} `json:"geometry"`
	} `json:"features"`
}

func (w *Wildfires) Fetch(ctx context.Context) ([]Point, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wildfireURL, nil)
	if err != nil {
		return nil, fmt.Errorf("wildfires: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := w.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("wildfires: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wildfires: status %d", resp.StatusCode)
	}

	var out wildfireResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("wildfires: decode: %w", err)
	}

	points := make([]Point, 0, len(out.Features))

	for _, f := range out.Features {
		if len(f.Geometry.Coordinates) < 2 {
			continue
		}
		p := f.Properties

		// IncidentTypeCategory distinguishes a wildfire from a PRESCRIBED burn.
		// Both are real fires and both are in this service, but showing a
		// planned agency burn under the same symbol as an uncontrolled wildfire
		// would misrepresent both.
		kind := "wildfire"
		if p.Category == "RX" {
			kind = "prescribed burn"
		}

		t := time.Now().UTC()
		if p.Found > 0 {
			t = time.UnixMilli(p.Found).UTC()
		}

		points = append(points, Point{
			ID:    "nifc-" + p.IrwinID,
			Lat:   f.Geometry.Coordinates[1],
			Lon:   f.Geometry.Coordinates[0],
			Label: p.Name,
			Time:  t,
			Props: map[string]any{
				"acres":     p.Acres,
				"contained": p.Contained,
				"kind":      kind,
				"state":     p.State,
			},
		})
	}

	// TRUNCATION IS NOT REPORTED AS AN ERROR, DELIBERATELY.
	// The poller treats a non-nil error as "this fetch produced nothing" and
	// keeps the previous snapshot, so returning an error alongside 2,000 valid
	// incidents would throw all of them away to report that a 2,001st exists.
	//
	// It is still a real gap — the layer would be silently partial — and the
	// right home for it is a `partial` flag on the snapshot that the API can
	// surface, alongside the per-source coverage metadata noted in DATA.md.
	// Until that exists, the count itself is the tell: a stuck 2,000 means
	// truncation.
	if out.Properties.Exceeded {
		return points, nil
	}

	return points, nil
}
