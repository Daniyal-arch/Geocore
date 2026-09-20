package feed

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// SatNOGS Network — the global amateur ground-station network for hearing
// satellites.
//
// WHAT THIS LAYER CLAIMS
// Every other space layer on this globe answers "where is a satellite".
// This one answers a different question: from where, and by whom, could
// anyone actually HEAR it. SatNOGS is a real-time network of volunteer-run
// receiving stations — a Yaesu rotator and a cross-Yagi on someone's roof,
// as often as not — that automatically schedules and records passes of
// open, non-encrypted satellites and uploads the audio. It is the community
// infrastructure behind an entire layer of open-source satellite tracking;
// a station going dark in a region is a real gap in who can verify what a
// given satellite is doing overhead, in the same way an ADS-B receiver gap
// is a real gap in who can see the air picture.
//
// Keyless, and CC BY-SA 4.0 — the "source" prop on every point carries the
// attribution the licence requires; nothing here needs a registered app.
//
// THE ENDPOINT LOOKS PAGINATED AND ISN'T, AND THAT IS NOT A GUESS.
// Django REST Framework — what network.satnogs.org runs — normally exposes
// pagination two ways: a `Link` response header (RFC 5988) with rel="next",
// or a `next` URL inside a `{"count","next","previous","results"}` envelope,
// and both are the standard first things to check on any DRF API. Checked
// directly with `curl -D -` against
// `https://network.satnogs.org/api/stations/?format=json`: the response is
// HTTP 200, Content-Length 3,470,270, no `Link` header of any kind, and the
// BODY ITSELF IS A BARE JSON ARRAY — `[{...},{...},...]` — not an envelope
// object, so there is no `next` field to find either. It decodes to exactly
// 4,481 stations in that one response. `format=json` on this deployment
// bypasses DRF's paginated renderer entirely (that machinery exists for the
// browsable HTML API); appending `&page=2` on top of it does not error, it
// silently returns the identical full array again, so a naive walker would
// not merely waste a request, it would loop forever re-downloading the same
// 3.4 MB. One request is the whole station list — that is verified, not
// assumed, so the poll below does exactly one GET.
//
// SKIPPING STATIONS WITHOUT COORDINATES MEANS SKIPPING 0,0, NOT NULL.
// lat/lng are never absent from this API — every one of the 4,481 records
// carries numeric fields — but 207 of them (about 5%) carry the exact
// sentinel pair 0,0: an owner who registered a station and never set a real
// location, the same "Null Island" trap the EEZ and dams layers guard
// against elsewhere in this package. A real station in the Gulf of Guinea
// is not impossible, but 207 of them on the same square metre of ocean is
// not that — it is unset data, and it is dropped rather than plotted.
//
// last_seen CAN BE NULL. 1,381 of the 4,481 stations (roughly a third, many
// of them Offline) have never completed an observation and report
// `"last_seen": null` — a fresh or abandoned registration, not a parsing
// failure. Point.Time falls back to the fetch time for those so the layer
// still has something to sort/render by; the prop itself is left explicit
// `null` rather than silently omitted, so the client can tell "never seen"
// from "seen just now".
type SatNOGS struct {
	client *http.Client
}

func NewSatNOGS() *SatNOGS {
	return &SatNOGS{client: NewClient(satnogsTimeout)}
}

func (s *SatNOGS) Name() string { return "satnogs_stations" }

// Interval: ground stations are volunteer hardware, not a live sensor feed —
// a rig goes up, is reconfigured, or goes quiet over days and weeks, never
// minute to minute. Six hours keeps the layer honest without hammering a
// community-run service for a 3.4 MB response that mostly hasn't changed.
func (s *SatNOGS) Interval() time.Duration { return 6 * time.Hour }

// Timeout: one plain GET of ~3.4 MB, and NOT a fast one — measured well
// under 1 s cold, but also measured at 39 KB/s from this environment, which
// alone is 89 s just to read the body. 180 s matches airports.go's budget
// for a similarly single-shot multi-megabyte pull.
//
// TRAP: http.Client.Timeout (set via NewClient, satnogsTimeout below) caps
// the SAME request independently of whatever deadline Timeout() gets the
// poller to grant. The two must agree — a client built with the shorter of
// the two budgets fails on schedule regardless of what the caller allows,
// which is exactly what a 60 s client paired with a 90 s Timeout() did here:
// the client killed the body read at 60 s having received 2.3 of 3.4 MB.
func (s *SatNOGS) Timeout() time.Duration { return satnogsTimeout }

const satnogsTimeout = 180 * time.Second

const (
	satnogsURL = "https://network.satnogs.org/api/stations/?format=json"

	// The cache exists for the restart case cachedJSON's doc comment warns
	// about, not for staying under a rate limit — see the Interval note.
	// The TTL sits well under the poll interval so a restart mid-interval
	// still serves a fresh copy rather than an immediate re-download.
	satnogsCacheFile = "satnogs_stations.json"
	satnogsCacheTTL  = 3 * time.Hour
)

// satnogsAntenna is one antenna on a station's mast. A station can carry
// several — eleven, at the high end measured on this network — because a
// UHF Yagi for a downlink and a VHF turnstile for a weather-satellite pass
// sharing one rotator is completely ordinary amateur practice.
type satnogsAntenna struct {
	Band            string `json:"band"`
	AntennaType     string `json:"antenna_type"`
	AntennaTypeName string `json:"antenna_type_name"`
}

// satnogsStation is the REDUCED view of the upstream schema: only the
// fields this layer uses. The real payload also carries per-rig detail this
// globe has no use for — client_version, target_utilization, a photo,
// a free-text description — and decoding straight into this narrower shape
// is what "cache the parsed reduced slice" means here: cachedJSON below
// decodes the 3.4 MB response directly into []satnogsStation rather than
// into a full intermediate type, so nothing this layer never reads is ever
// held or re-walked.
type satnogsStation struct {
	ID           int     `json:"id"`
	Name         string  `json:"name"`
	Lat          float64 `json:"lat"`
	Lng          float64 `json:"lng"`
	Altitude     float64 `json:"altitude"`
	Status       string  `json:"status"`
	QTHLocator   string  `json:"qthlocator"`
	Observations int     `json:"observations"`
	// A pointer because "never observed anything" (null) and "observed at
	// the Unix epoch" are different claims, and this API makes the first
	// one routinely — see the doc comment above.
	LastSeen *string          `json:"last_seen"`
	Antenna  []satnogsAntenna `json:"antenna"`
}

func (s *SatNOGS) Fetch(ctx context.Context) ([]Point, error) {
	var stations []satnogsStation
	err := cachedJSON("satnogs_stations", satnogsCacheFile, satnogsCacheTTL, func() ([]byte, error) {
		return getBody(ctx, s.client, satnogsURL, nil)
	}, &stations)
	if err != nil {
		return nil, fmt.Errorf("satnogs_stations: %w", err)
	}
	if len(stations) == 0 {
		return nil, fmt.Errorf("satnogs_stations: decoded to 0 stations")
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(stations))
	byStatus := map[string]int{}
	noCoord := 0

	for _, st := range stations {
		// Null Island trap — see the doc comment above. This is the only
		// filter: a station with any other coordinate, however implausible,
		// is still the owner's claim about where it is and is kept.
		if st.Lat == 0 && st.Lng == 0 {
			noCoord++
			continue
		}

		at := now
		var lastSeen any // stays JSON null when the station has never reported
		if st.LastSeen != nil {
			if t, perr := time.Parse(time.RFC3339, *st.LastSeen); perr == nil {
				at = t.UTC()
				lastSeen = at.Format(time.RFC3339)
			}
		}

		byStatus[st.Status]++

		points = append(points, Point{
			ID:    fmt.Sprintf("satnogs-%d", st.ID),
			Lat:   st.Lat,
			Lon:   st.Lng,
			Label: satnogsLabel(st),
			Time:  at,
			Props: map[string]any{
				"status":       st.Status,
				"station_id":   st.ID,
				"antennas":     satnogsAntennaSummary(st.Antenna),
				"observations": st.Observations,
				"altitude_m":   st.Altitude,
				"last_seen":    lastSeen,
				// A registered lat/lng, not a surveyed structure — see the
				// water-level gauges next door for what "surveyed" looks
				// like instead. An owner can and does place their station
				// wherever their map click landed.
				"precision": "station coordinates as registered by the owner",
				"source":    "SatNOGS Network, CC BY-SA 4.0",
			},
		})
	}

	if len(points) == 0 {
		return nil, fmt.Errorf("satnogs_stations: %d stations, none with usable coordinates", len(stations))
	}
	slog.Debug("satnogs_stations: fetched", "total", len(stations),
		"plotted", len(points), "no_coord", noCoord, "by_status", byStatus)
	return points, nil
}

func satnogsLabel(st satnogsStation) string {
	name := strings.TrimSpace(st.Name)
	if name == "" {
		name = fmt.Sprintf("Station %d", st.ID)
	}
	return fmt.Sprintf("%s — %s", name, st.Status)
}

// satnogsAntennaShort renames the handful of SatNOGS antenna_type codes that
// are catch-alls rather than a real type ("other omni", "other direct") or
// are needlessly technical for a tooltip ("paralindy", "ground"). Everything
// else the API returns (yagi, turnstile, quadrafilar, helical, eggbeater,
// dipole, discone, vertical, patch, lindenblad, v-dipole, parabolic) is
// already a short, usable word and is passed through unchanged.
var satnogsAntennaShort = map[string]string{
	"other omni":   "omni",
	"other direct": "directional",
	"paralindy":    "lindenblad",
	"ground":       "ground-plane",
}

// satnogsAntennaSummary condenses a station's rig into the short line a
// tooltip has room for, e.g. "UHF turnstile, VHF cross-yagi". 466 of the
// 4,481 stations list no antenna at all — a registration nobody finished —
// which is reported honestly rather than papered over with a made-up rig.
//
// Capped at four combinations, deduplicated: the busiest station measured
// carries eleven antenna entries, most of them repeats of the same
// band+type pair (dual-polarity feeds, redundant rigs), and eleven-way
// summary would swamp the label for exactly the stations most worth
// reading about.
func satnogsAntennaSummary(ants []satnogsAntenna) string {
	if len(ants) == 0 {
		return "none listed"
	}
	seen := make(map[string]bool, len(ants))
	var parts []string
	for _, a := range ants {
		band := strings.TrimSpace(a.Band)
		if band == "" {
			continue
		}
		typ := satnogsAntennaShort[a.AntennaType]
		if typ == "" {
			typ = a.AntennaType
		}
		if typ == "" {
			continue
		}
		part := band + " " + typ
		if seen[part] {
			continue
		}
		seen[part] = true
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "none listed"
	}
	const max = 4
	if len(parts) > max {
		return strings.Join(parts[:max], ", ") + fmt.Sprintf(" +%d more", len(parts)-max)
	}
	return strings.Join(parts, ", ")
}
