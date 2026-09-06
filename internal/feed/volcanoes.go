package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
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

// The GVP number -> position index, shared with the USGS alert feed.
//
// WHY THIS EXISTS: the USGS elevated-volcano API reports which volcanoes are on
// alert and at what colour code, but carries NO COORDINATES. What it does carry
// is `vnum`, the Smithsonian volcano number — the same identifier this feed uses
// to build its point IDs. So the alert feed joins onto this index to find out
// where its volcanoes actually are.
//
// That join only works because both sides key on a stable, published identifier
// rather than on a name. "Great Sitkin" matches; "Great Sitkin Volcano" and
// "Mt. Great Sitkin" would not.
var (
	gvpMu    sync.RWMutex
	gvpIndex map[string][2]float64 // vnum -> {lat, lon}
)

func putGVPIndex(m map[string][2]float64) {
	gvpMu.Lock()
	gvpIndex = m
	gvpMu.Unlock()
}

func getGVPIndex() map[string][2]float64 {
	gvpMu.RLock()
	defer gvpMu.RUnlock()
	return gvpIndex
}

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
	index := make(map[string][2]float64, len(out.Features))

	for _, f := range out.Features {
		if len(f.Geometry.Coordinates) < 2 {
			continue
		}
		lat, lon := f.Geometry.Coordinates[1], f.Geometry.Coordinates[0]
		index[strconv.Itoa(f.Properties.Number)] = [2]float64{lat, lon}

		props := map[string]any{
			"type":    f.Properties.Type,
			"country": f.Properties.Country,
			"region":  f.Properties.Region,
		}
		// EMITTED EVEN WHEN UNKNOWN, AS AN EXPLICIT null.
		// 367 of the 1,214 volcanoes (30%) have no recorded last-eruption year.
		// Omitting the key made "we do not know" and "it has never erupted"
		// byte-identical, which a person reading a tooltip can shrug off and a
		// consumer joining on this field cannot.
		//
		// Last_Eruption_Year is NEGATIVE FOR BC. West Eifel comes back as -8300,
		// meaning 8300 BC, not "year minus 8300".
		if y := int(f.Properties.LastYear); y != 0 {
			if y < 0 {
				props["last_eruption"] = strconv.Itoa(-y) + " BC"
			} else {
				props["last_eruption"] = strconv.Itoa(y)
			}
		} else {
			props["last_eruption"] = nil
		}

		points = append(points, Point{
			ID:    "gvp-" + strconv.Itoa(f.Properties.Number),
			Lat:   lat,
			Lon:   lon,
			Label: f.Properties.Name,
			// A catalogue has no per-feature timestamp. Stamping the poll time
			// is honest: it says when we learned this, not when it happened.
			Time:  now,
			Props: props,
		})
	}

	putGVPIndex(index)

	return points, nil
}

// ensureGVPIndex loads the catalogue index if nothing has populated it yet.
//
// WHY THIS IS NOT JUST A READ
// usgs_volcano_alerts cannot place its alerts without this index, and the two
// feeds poll independently: GVP runs on a 24-hour timer and takes ~20 seconds to
// pull 2.4 MB, while the alerts feed runs every 15 minutes. At boot the alerts
// feed usually asks first, finds nothing, and then reports "upstream down" for a
// full 15 minutes over a race it has no way to see.
//
// Making the dependency self-sufficient removes the ordering question entirely:
// whoever needs the index first pays for it, and the answer is cached for
// everyone. No poll ordering, no startup sequencing, no shared scheduler.
func ensureGVPIndex(ctx context.Context, client *http.Client) (map[string][2]float64, error) {
	if idx := getGVPIndex(); idx != nil {
		return idx, nil
	}

	v := &Volcanoes{client: client}
	if _, err := v.Fetch(ctx); err != nil {
		return nil, fmt.Errorf("load GVP index: %w", err)
	}

	idx := getGVPIndex()
	if idx == nil {
		return nil, fmt.Errorf("GVP index still empty after a successful fetch")
	}
	return idx, nil
}
