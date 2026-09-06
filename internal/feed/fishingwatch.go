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

// Global Fishing Watch — vessel behaviour events.
//
// NOT Global Forest Watch. Both abbreviate to GFW and both issue credentials
// with `aud: gfw`; this is the fishing one, and the token is a Bearer JWT rather
// than a plain API key.
//
// WHY THIS IS THE MOST INTERESTING FEED IN THE REGISTRY
// Everything else here reports where something IS. This reports where something
// BEHAVED ODDLY — and it is derived, not observed:
//
//   - an AIS GAP is a vessel that stopped transmitting. GFW classifies whether
//     the silence looks deliberate, by checking that reception in that area was
//     good enough that the vessel should have been heard.
//   - an ENCOUNTER is two vessels holding station together in open water long
//     enough to transfer catch, fuel or people.
//
// Neither is in any raw feed. A vessel going dark is, by definition, absent from
// the AIS stream we already carry — the interesting event is the ABSENCE, and
// only somebody reconciling expected against actual receptions can see it.
//
// NEEDS A FREE TOKEN: https://globalfishingwatch.org/our-apis/
const gfwEventsURL = "https://gateway.api.globalfishingwatch.org/v3/events"

const (
	// How far back to ask. Events are published with a lag and revised, so a
	// short window would show a thin and misleadingly quiet ocean.
	gfwWindow = 7 * 24 * time.Hour

	// Per request. The API rejects `limit` without `offset`, and 27,076
	// encounters were logged in ten days — this layer is a SAMPLE of recent
	// activity, not a census, and says so in the docs.
	gfwLimit = 500
)

// GFWEvents serves one event dataset. Two are registered; the shape is identical
// and only the dataset name and presentation differ.
type GFWEvents struct {
	client  *http.Client
	token   string
	name    string
	dataset string
}

// NewGFWGaps reports vessels that stopped transmitting AIS.
func NewGFWGaps(token string) Source {
	if token == "" {
		return nil
	}
	return &GFWEvents{
		client:  NewClient(90 * time.Second),
		token:   token,
		name:    "gfw_ais_gaps",
		dataset: "public-global-gaps-events:latest",
	}
}

// NewGFWEncounters reports vessels meeting at sea.
func NewGFWEncounters(token string) Source {
	if token == "" {
		return nil
	}
	return &GFWEvents{
		client:  NewClient(90 * time.Second),
		token:   token,
		name:    "gfw_encounters",
		dataset: "public-global-encounters-events:latest",
	}
}

func (g *GFWEvents) Name() string { return g.name }

// Events are batch-published, not streamed. Six-hourly is well inside their
// revision cadence and keeps us light on a free research API.
func (g *GFWEvents) Interval() time.Duration { return 6 * time.Hour }

func (g *GFWEvents) Timeout() time.Duration { return 120 * time.Second }

type gfwEventsResponse struct {
	Total   int `json:"total"`
	Entries []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Start    string `json:"start"`
		End      string `json:"end"`
		Position struct {
			Lat float64 `json:"lat"`
			Lon float64 `json:"lon"`
		} `json:"position"`
		Vessel struct {
			Name  string `json:"name"`
			SSVID string `json:"ssvid"`
			Flag  string `json:"flag"`
			Type  string `json:"type"`
		} `json:"vessel"`
		Gap *struct {
			IntentionalDisabling bool `json:"intentionalDisabling"`
			// BOTH OF THESE ARE flexFloat FOR A REASON — see the type below.
			// distanceKm arrives QUOTED and durationHours does not, in the same
			// object, in the same response.
			DistanceKm    flexFloat `json:"distanceKm"`
			DurationHours flexFloat `json:"durationHours"`
		} `json:"gap"`
		Encounter *struct {
			MedianDistanceKm flexFloat `json:"medianDistanceKilometers"`
			MedianSpeedKnots flexFloat `json:"medianSpeedKnots"`
			Type             string    `json:"type"`
			PotentialRisk    bool      `json:"potentialRisk"`
			Vessel           struct {
				Name string `json:"name"`
				Flag string `json:"flag"`
			} `json:"vessel"`
		} `json:"encounter"`
	} `json:"entries"`
}

func (g *GFWEvents) Fetch(ctx context.Context) ([]Point, error) {
	now := time.Now().UTC()

	q := url.Values{}
	// The bracketed array parameter must be encoded — an unencoded
	// `datasets[0]=` is mangled by some clients and shells before it is sent.
	q.Set("datasets[0]", g.dataset)
	q.Set("start-date", now.Add(-gfwWindow).Format("2006-01-02"))
	q.Set("end-date", now.Format("2006-01-02"))
	q.Set("limit", fmt.Sprint(gfwLimit))
	// OFFSET IS MANDATORY WHENEVER LIMIT IS SENT. Omitting it returns 422 with
	// "If you send the limit property then the offset property is required",
	// which reads like an auth problem if you are not looking closely.
	q.Set("offset", "0")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gfwEventsURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("gfw %s: build request: %w", g.name, err)
	}
	// Bearer, not a bare key header. A plain `x-api-key` gets 401 here.
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("User-Agent", userAgent)

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gfw %s: request: %w", g.name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// The body carries the actual complaint (bad dataset, expired token,
		// missing offset) and the status alone does not. Never include the URL:
		// it is clean here, but the header is not, and this is the function most
		// likely to be copied for the next authenticated source.
		return nil, fmt.Errorf("gfw %s: status %d", g.name, resp.StatusCode)
	}

	var out gfwEventsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("gfw %s: decode: %w", g.name, err)
	}

	points := make([]Point, 0, len(out.Entries))

	for _, e := range out.Entries {
		if e.Position.Lat == 0 && e.Position.Lon == 0 {
			continue // null island, not the Gulf of Guinea
		}

		props := map[string]any{}
		if e.Vessel.Name != "" {
			// Vessel names arrive padded and sometimes carry the MMSI inline.
			props["vessel"] = strings.TrimSpace(e.Vessel.Name)
		}
		if e.Vessel.Flag != "" {
			props["flag"] = e.Vessel.Flag
		}
		if e.Vessel.SSVID != "" {
			props["mmsi"] = e.Vessel.SSVID
		}
		if e.Vessel.Type != "" {
			props["vessel_type"] = e.Vessel.Type
		}

		label := strings.TrimSpace(e.Vessel.Name)
		if label == "" {
			label = "Unknown vessel"
		}

		if e.Gap != nil {
			// The single most useful bit in this feed: GFW's own judgement that
			// the silence was deliberate rather than a coverage hole.
			props["intentional"] = e.Gap.IntentionalDisabling
			props["dark_hours"] = round1(float64(e.Gap.DurationHours))
			props["gap_distance_km"] = round1(float64(e.Gap.DistanceKm))
			if e.Gap.IntentionalDisabling {
				label += " — went dark"
			}
		}
		if e.Encounter != nil {
			props["encounter_type"] = e.Encounter.Type
			props["potential_risk"] = e.Encounter.PotentialRisk
			props["separation_km"] = float64(e.Encounter.MedianDistanceKm)
			if n := strings.TrimSpace(e.Encounter.Vessel.Name); n != "" {
				props["met_vessel"] = n
				label += " ↔ " + n
			}
		}

		points = append(points, Point{
			ID:    "gfw-" + e.ID,
			Lat:   e.Position.Lat,
			Lon:   e.Position.Lon,
			Label: label,
			Time:  gfwTime(e.Start),
			Props: props,
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("gfw %s: no events in the last %d days", g.name, int(gfwWindow.Hours()/24))
	}
	return points, nil
}

// flexFloat decodes a number that may or may not be quoted.
//
// THIS IS NOT DEFENSIVE PROGRAMMING, IT IS REQUIRED.
// A single gap event contains, side by side:
//
//	"durationHours": 25990.216666666667      <- number
//	"distanceKm": "9485.931255372321"        <- string
//	"impliedSpeedKnots": "0.197..."          <- string
//	"positionsPerDaySatReception": 23.92     <- number
//
// Typing all of them float64 fails the WHOLE decode on the first quoted field,
// which is exactly how this layer arrived empty with "cannot unmarshal string
// into Go struct field ... of type float64" while the sibling encounters feed
// worked perfectly. Mixed numeric encoding within one object is common in APIs
// assembled from more than one upstream, and it cannot be assumed away.
type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	// Strip surrounding quotes if present, then parse either way.
	t := strings.TrimSpace(string(b))
	if t == "null" || t == `""` {
		*f = 0
		return nil
	}
	t = strings.Trim(t, `"`)
	var v float64
	if _, err := fmt.Sscanf(t, "%g", &v); err != nil {
		// An unparseable number is not worth failing the whole response for.
		*f = 0
		return nil
	}
	*f = flexFloat(v)
	return nil
}

func gfwTime(s string) time.Time {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Now().UTC()
}

func round1(f float64) float64 {
	return float64(int(f*10)) / 10
}
