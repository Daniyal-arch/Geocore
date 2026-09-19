package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// adsb.lol — live military aircraft, no API key.
//
// Verified 2026-09-02: 309 aircraft, HTTP 200, no auth.
// This is the feed gods-eye-view and IRONSIGHT both use for military ADS-B.
//
// COVERAGE HONESTY: ADS-B is receiver-based, so coverage follows volunteer
// ground stations. There are real holes over Africa, Asia, Latin America and
// oceans. Surface that in the UI rather than implying global coverage.
const adsbMilURL = "https://api.adsb.lol/v2/mil"

type ADSB struct {
	client *http.Client
}

func NewADSB() *ADSB {
	return &ADSB{client: NewClient(20 * time.Second)}
}

func (a *ADSB) Name() string { return "adsb_military" }

// 15s is polite for a feed that updates every few seconds. adsb.lol is
// volunteer-funded — do not hammer it.
func (a *ADSB) Interval() time.Duration { return 15 * time.Second }

type adsbResponse struct {
	AC []struct {
		Hex     string  `json:"hex"`
		Flight  string  `json:"flight"` // callsign, space-padded
		R       string  `json:"r"`      // registration
		T       string  `json:"t"`      // ICAO type code, e.g. "C17"
		Lat     float64 `json:"lat"`
		Lon     float64 `json:"lon"`
		AltBaro any     `json:"alt_baro"` // int feet, OR the string "ground"
		GS      float64 `json:"gs"`       // ground speed, knots
		Track   float64 `json:"track"`    // heading, degrees
		Squawk  string  `json:"squawk"`
		Seen    float64 `json:"seen"`
	} `json:"ac"`
	Now   int64 `json:"now"`
	Total int   `json:"total"`
}

func (a *ADSB) Fetch(ctx context.Context) ([]Point, error) {
	// The shared screening list, for the join below. Loads in the background
	// on first use and never blocks; see SharedScreening in screening.go.
	screening := SharedScreening(nil)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, adsbMilURL, nil)
	if err != nil {
		return nil, fmt.Errorf("adsb: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("adsb: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("adsb: status %d", resp.StatusCode)
	}

	var out adsbResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("adsb: decode: %w", err)
	}

	now := time.UnixMilli(out.Now).UTC()
	points := make([]Point, 0, len(out.AC))

	for _, ac := range out.AC {
		// Aircraft without a position fix still appear in the feed. Skip them
		// rather than plotting everything at 0,0 in the Gulf of Guinea.
		if ac.Lat == 0 && ac.Lon == 0 {
			continue
		}

		// alt_baro is an int OR the string "ground" — a JSON union. Decoding it
		// into `any` and switching on the concrete type is the idiomatic fix.
		//
		// GO CONCEPT: type switch
		// `switch v := x.(type)` inspects what an interface actually holds.
		// Numbers from encoding/json arrive as float64 unless told otherwise.
		var alt *float64
		onGround := false
		switch v := ac.AltBaro.(type) {
		case float64:
			m := v * 0.3048 // feet -> metres
			alt = &m
		case string:
			if v == "ground" {
				onGround = true
				zero := 0.0
				alt = &zero
			}
		}

		label := strings.TrimSpace(ac.Flight)
		if label == "" {
			label = ac.R // fall back to registration
		}
		if label == "" {
			label = ac.Hex
		}

		props := map[string]any{
			"registration": ac.R,
			"aircraft":     ac.T,
			"speed_kt":     ac.GS,
			"heading":      ac.Track,
			"squawk":       ac.Squawk,
			"on_ground":    onGround,
		}
		// THE SCREENING JOIN — the same list the vessel layer consults, on the
		// aircraft side. OFAC names its aircraft by tail number (an Il-76 as
		// "EP-GOL"), and the feeder derives the registration from the
		// broadcast hex, so a registration is a defensible key where a vessel
		// NAME was not: unique within its registry at any moment. It is not
		// welded to the airframe like an IMO — re-registration changes it —
		// so the basis is published for the reader to weigh.
		if hit, basis := screening.MatchAircraft(ac.R, ac.Hex); hit != nil {
			for k, val := range screeningProps(hit, basis) {
				props[k] = val
			}
			label = "⚠ " + label
		}

		points = append(points, Point{
			ID:    ac.Hex,
			Lat:   ac.Lat,
			Lon:   ac.Lon,
			Label: label,
			Alt:   alt,
			Time:  now,
			Props: props,
		})
	}

	return points, nil
}
