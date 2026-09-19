package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// adsb.fi — civil aircraft, worldwide, by tiling.
//
// WHY TILING, WHICH LOOKS ABSURD UNTIL YOU CHECK THE ALTERNATIVES
// There is no free global "all aircraft" endpoint that a public project can use:
//
//   - OpenSky HAS one (/api/states/all, ~10,500 aircraft in a single call) and
//     its terms forbid it here. Operational use "including integration into a
//     live product, service, or automated system" needs written permission, and
//     redistribution is prohibited outright — non-profit status is explicitly
//     not an exemption.
//   - adsb.lol, which we already use for military, has NO global endpoint at
//     all. Only filtered subsets and a 250 nm radius. Tiling it hits aggressive
//     undocumented 429s that persist for many minutes.
//   - airplanes.live closed its public API — every endpoint now returns 403 with
//     "contact us by email".
//   - adsb.one's documentation is archived and its repo redirects to a
//     read-only archive.
//   - ADSBExchange's free tier ended with the JETNET acquisition.
//
// adsb.fi is the one aggregator still openly serving anonymous requests and
// honouring its documented one-request-per-second limit. Each call returns every
// aircraft within 250 nautical miles, WITH registration and type inline — which
// OpenSky does not provide at all.
//
// LICENCE: adsb.fi asks for non-commercial use and attribution with a link to
// their home page. That attribution is in the frontend footer. Anyone taking
// this commercial needs to talk to them first — see KEYS.md.
const adsbFiURL = "https://opendata.adsb.fi/api/v3/lat/%.4f/lon/%.4f/dist/250"

const (
	// Their documented limit is one request per second. Sitting slightly under
	// it costs a few seconds per sweep and keeps us unambiguously inside the
	// rule rather than arguing about clock skew.
	adsbFiSpacing = 1100 * time.Millisecond

	// A 250 nm circle is about 463 km — the maximum radius the endpoint accepts.
	// Full global coverage would need ~800 of them, which is neither necessary
	// nor polite: aircraft are concentrated over a few dozen regions, and the
	// ocean tiles that fill the gaps are mostly empty.
)

// Tile centres, chosen for where aircraft actually are.
//
// THIS IS AN EDITORIAL CHOICE AND THE LAYER SHOULD SAY SO. It is not global
// coverage; it is the world's busy airspace plus the main oceanic crossings.
// Southern oceans, central Africa, Siberia and the poles are deliberately thin,
// which mirrors where ADS-B ground receivers exist anyway — the gaps in this
// list and the gaps in the underlying network largely coincide.
var adsbFiTiles = []struct{ lat, lon float64 }{
	// North America
	{47.5, -122.3}, {37.6, -122.4}, {33.9, -118.4}, {33.4, -112.0},
	{39.9, -104.7}, {32.9, -97.0}, {29.8, -95.3}, {41.9, -87.9},
	{33.6, -84.4}, {25.8, -80.3}, {40.6, -73.8}, {42.4, -71.0},
	{45.5, -73.6}, {43.7, -79.6}, {49.2, -123.2}, {19.4, -99.1},
	// South America
	{4.7, -74.1}, {-12.0, -77.1}, {-23.6, -46.6}, {-34.8, -58.5},
	{-33.4, -70.8}, {-15.8, -47.9},
	// Europe
	{51.5, -0.5}, {48.9, 2.4}, {50.0, 8.6}, {52.3, 4.8},
	{40.5, -3.6}, {41.8, 12.3}, {55.6, 12.6}, {59.7, 17.9},
	{52.2, 20.9}, {47.4, 19.3}, {41.3, 28.7}, {55.9, 37.4},
	{53.4, -2.3}, {45.5, 9.3}, {37.9, 23.9}, {50.1, 14.3},
	// Middle East and Africa
	{25.3, 55.4}, {24.5, 39.7}, {30.1, 31.4}, {33.3, 44.2},
	{-26.1, 28.2}, {6.6, 3.3}, {-1.3, 36.9}, {14.7, -17.5},
	{31.8, 35.2}, {35.7, 51.3},
	// Asia
	{28.6, 77.1}, {19.1, 72.9}, {13.0, 80.2}, {24.9, 67.2},
	{13.7, 100.7}, {1.4, 104.0}, {3.1, 101.7}, {-6.1, 106.7},
	{14.5, 121.0}, {22.3, 113.9}, {31.2, 121.3}, {39.5, 116.4},
	{37.5, 126.8}, {35.8, 140.4}, {34.4, 135.2}, {25.1, 121.2},
	{43.1, 131.9}, {55.0, 82.9}, {41.3, 69.3},
	// Oceania and the crossings
	{-33.9, 151.2}, {-37.7, 144.8}, {-27.4, 153.1}, {-31.9, 115.9},
	{-36.9, 174.8}, {21.3, -157.9}, {28.5, -16.3}, {64.1, -21.9},
	{53.4, -6.3}, {38.7, -27.2},
}

type ADSBCivil struct {
	client *http.Client
}

func NewADSBCivil() *ADSBCivil {
	return &ADSBCivil{client: NewClient(45 * time.Second)}
}

func (a *ADSBCivil) Name() string { return "adsb_civil" }

// One sweep is ~80 tiles at 1.1 s each — about 90 seconds of wall time. Five
// minutes between sweeps leaves the service alone for most of the interval and
// still refreshes faster than most aircraft cross a tile.
func (a *ADSBCivil) Interval() time.Duration { return 5 * time.Minute }

// Comfortably longer than a sweep, so a few slow tiles cannot kill the whole
// layer just as it finishes.
func (a *ADSBCivil) Timeout() time.Duration { return 6 * time.Minute }

type adsbFiResponse struct {
	// The key is `ac`, NOT `aircraft`. Checked against a live response before
	// writing this — the obvious guess decodes to an empty list and a layer that
	// silently shows nothing.
	AC []struct {
		Hex      string      `json:"hex"`
		Flight   string      `json:"flight"`
		Reg      string      `json:"r"`
		Type     string      `json:"t"`
		Desc     string      `json:"desc"`
		Lat      float64     `json:"lat"`
		Lon      float64     `json:"lon"`
		AltBaro  altOrGround `json:"alt_baro"`
		GS       float64     `json:"gs"`
		Track    float64     `json:"track"`
		Squawk   string      `json:"squawk"`
		Emerg    string      `json:"emergency"`
		Category string      `json:"category"`
		// Navigation Integrity Category, the aircraft's own statement of how
		// much it trusts its GPS fix. A pointer, because absent and zero mean
		// different things: an old transponder says nothing, a jammed one says
		// zero. Feeds the GPS-interference grid — see gpsgrid.go.
		NIC *int `json:"nic"`
		// How the position was obtained: "adsb_icao" is the aircraft's own
		// broadcast; "mlat" is triangulated by receivers and carries no NIC
		// the aircraft ever stated. Only the former says anything about GPS.
		Source string `json:"type"`
	} `json:"ac"`
}

func (a *ADSBCivil) Fetch(ctx context.Context) ([]Point, error) {
	// Deduped across tiles: adjacent 250 nm circles overlap substantially, and
	// hex is the aircraft's real identity.
	seen := make(map[string]Point, 8000)
	var failed int

	// One snapshot of fix quality per sweep, for the interference layer. Every
	// aircraft counts, including the duplicates deduped below — a report is a
	// report, and the same aircraft seen from two tiles is two readings of the
	// same cell.
	gpsInterference.begin()
	defer gpsInterference.commit()

	for _, t := range adsbFiTiles {
		if ctx.Err() != nil {
			break
		}

		batch, err := a.tile(ctx, t.lat, t.lon)
		if err != nil {
			failed++
		} else {
			for _, p := range batch {
				// First tile to report an aircraft wins. They are the same
				// observation; a second copy adds nothing.
				if _, dup := seen[p.ID]; !dup {
					seen[p.ID] = p
				}
			}
		}

		// Serial, spaced, deliberately. Their limit is per second and a burst of
		// eighty parallel requests would be indistinguishable from an attack.
		select {
		case <-ctx.Done():
		case <-time.After(adsbFiSpacing):
		}
	}

	if len(seen) == 0 {
		return nil, fmt.Errorf("adsb civil: no aircraft from %d tiles (%d failed)", len(adsbFiTiles), failed)
	}

	points := make([]Point, 0, len(seen))
	for _, p := range seen {
		points = append(points, p)
	}
	// Stable order so the frontend's change detection is not defeated by map
	// iteration order alone.
	sort.Slice(points, func(i, j int) bool { return points[i].ID < points[j].ID })
	return points, nil
}

func (a *ADSBCivil) tile(ctx context.Context, lat, lon float64) ([]Point, error) {
	// The shared screening list, for the join below. Loads in the background
	// on first use and never blocks; see SharedScreening in screening.go.
	screening := SharedScreening(nil)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf(adsbFiURL, lat, lon), nil)
	if err != nil {
		return nil, err
	}
	// A named User-Agent is both politeness and self-interest: adsb.fi sits
	// behind Cloudflare, which blocks some default agents outright, and it gives
	// them someone to contact rather than an IP to block.
	req.Header.Set("User-Agent", userAgent)

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tile %.1f,%.1f: status %d", lat, lon, resp.StatusCode)
	}

	var out adsbFiResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(out.AC))

	for _, ac := range out.AC {
		if ac.Hex == "" || ac.Lat == 0 && ac.Lon == 0 {
			continue
		}
		// ONLY AIRCRAFT IN CRUISE, WITH THEIR OWN POSITION. On the ground and
		// on approach, low NIC is routine — no sky view, transponder quirks —
		// and the first grid put its worst cell on Frankfurt airport at 41%
		// "degraded", which is not jamming, it is taxiing. MLAT positions are
		// computed by receivers and say nothing about the aircraft's GPS.
		if !ac.AltBaro.onGround && ac.AltBaro.feet >= gpsMinAltitudeFt &&
			strings.HasPrefix(ac.Source, "adsb") {
			gpsInterference.add(ac.Lat, ac.Lon, ac.NIC)
		}

		var alt *float64
		if ac.AltBaro.onGround {
			z := 0.0
			alt = &z
		} else if ac.AltBaro.feet != 0 {
			m := ac.AltBaro.feet * 0.3048
			alt = &m
		}

		label := strings.TrimSpace(ac.Flight)
		if label == "" {
			label = strings.TrimSpace(ac.Reg)
		}
		if label == "" {
			label = strings.ToUpper(ac.Hex)
		}

		props := map[string]any{
			"hex":   ac.Hex,
			"track": ac.Track,
		}
		if r := strings.TrimSpace(ac.Reg); r != "" {
			props["registration"] = r
		}
		if t := strings.TrimSpace(ac.Type); t != "" {
			props["aircraft"] = t
		}
		if d := strings.TrimSpace(ac.Desc); d != "" {
			props["model"] = d
		}
		if ac.GS > 0 {
			props["speed_kt"] = ac.GS
		}
		if ac.Squawk != "" {
			props["squawk"] = ac.Squawk
		}
		if ac.AltBaro.onGround {
			props["on_ground"] = true
		}
		// 7500 hijack, 7600 radio failure, 7700 general emergency. The field is
		// usually the string "none", which is not an emergency and must not be
		// shown as one.
		if e := strings.TrimSpace(ac.Emerg); e != "" && e != "none" {
			props["emergency"] = e
		}
		// THE SCREENING JOIN — the same list the vessel layer consults. A
		// registration is unique within its registry at any moment and the
		// feeder derives it from the broadcast hex, so it is a defensible key
		// where a vessel NAME was not; it is not welded to the airframe like an
		// IMO, so the basis is published for the reader to weigh.
		if hit, basis := screening.MatchAircraft(ac.Reg, ac.Hex); hit != nil {
			for k, val := range screeningProps(hit, basis) {
				props[k] = val
			}
			label = "⚠ " + label
		}

		points = append(points, Point{
			ID:    "adsbfi-" + ac.Hex,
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

// altOrGround decodes alt_baro, which is an INT OR THE STRING "ground".
//
// The same trap as adsb.lol's field of the same name. A plain float64 makes the
// whole response fail to decode the moment one aircraft is parked, which is
// always.
type altOrGround struct {
	feet     float64
	onGround bool
}

func (a *altOrGround) UnmarshalJSON(b []byte) error {
	t := strings.TrimSpace(string(b))
	if t == "null" {
		return nil
	}
	if strings.HasPrefix(t, `"`) {
		if strings.Contains(strings.ToLower(t), "ground") {
			a.onGround = true
		}
		return nil
	}
	return json.Unmarshal(b, &a.feet)
}
