package feed

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"
)

// GPS interference, derived from what aircraft already broadcast.
//
// HOW THIS WORKS, AND WHY IT COSTS NO NEW REQUESTS
// Every ADS-B position carries a Navigation Integrity Category — the aircraft's
// own statement of how much it trusts its GPS fix. Under jamming or spoofing
// that number drops, and because thousands of aircraft report it continuously,
// the share of degraded reports in an area is a live map of interference. This
// is the method gpsjam.org uses, and the raw material is already arriving:
// the civil layer's five-minute sweep sees ~9,000 aircraft, and readsb puts
// `nic` on every one of them.
//
// So the civil fetch feeds a grid as it goes, and this source reads the grid.
// No extra upstream traffic; adsb.fi is asked exactly as often as before.
//
// Measured before building it: 16% of aircraft over eastern Europe reported a
// degraded fix against 2% over the US Midwest, in the same minute.
//
// WHAT COUNTS AS DEGRADED
// NIC 7 means the position is contained within 0.2 NM; below that the
// containment radius opens up fast. NIC <= 6 is the conventional line and it
// is the one gpsjam draws. Aircraft that do not report NIC at all are ignored,
// not counted as degraded.
//
// THE GRID
// One-degree cells, a rolling hour. Jamming zones — Kaliningrad, the Black
// Sea, the eastern Mediterranean — are hundreds of kilometres across, so a
// finer grid would only spread the same aircraft thinner. A cell needs a
// minimum of samples before it says anything: two aircraft with a bad fix is
// an anecdote, and this layer must not turn one faulty transponder into a
// jamming report.
const (
	gpsDegradedNIC = 6  // this or lower is a degraded fix
	gpsWindow      = 12 // sweeps kept; at 5 min each, one hour
	// Reports a cell needs before it is drawn. Even in clean airspace ~2% of
	// aircraft report a poor fix from their own equipment, so a cell at 15%
	// on sixteen reports is two old business jets, not a jammer. Thirty
	// reports is where a percentage starts to mean something; a busy cell
	// gathers that in the first few sweeps, an empty one never draws.
	gpsMinSamples = 30
	gpsMinPercent = 2 // below this the cell is normal and not drawn

	// Below this, low NIC is the airport, not the sky. Ten thousand feet is
	// where the terminal area ends and where gpsjam draws the same line.
	gpsMinAltitudeFt = 10_000
)

type gpsCell struct{ degraded, total int }

type gpsSnapshot struct {
	at    time.Time
	cells map[[2]int]gpsCell
}

// gpsGrid accumulates one snapshot per civil sweep and sums the last hour.
type gpsGrid struct {
	mu      sync.Mutex
	current map[[2]int]gpsCell
	window  []gpsSnapshot
}

var gpsInterference = &gpsGrid{}

// begin starts a new sweep's snapshot.
func (g *gpsGrid) begin() {
	g.mu.Lock()
	g.current = map[[2]int]gpsCell{}
	g.mu.Unlock()
}

// add records one aircraft's fix quality. nic is nil when not reported.
func (g *gpsGrid) add(lat, lon float64, nic *int) {
	if nic == nil || lat == 0 && lon == 0 {
		return
	}
	key := [2]int{int(math.Floor(lat)), int(math.Floor(lon))}
	g.mu.Lock()
	if g.current == nil {
		g.current = map[[2]int]gpsCell{}
	}
	c := g.current[key]
	c.total++
	if *nic <= gpsDegradedNIC {
		c.degraded++
	}
	g.current[key] = c
	g.mu.Unlock()
}

// commit seals the sweep into the rolling window.
func (g *gpsGrid) commit() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.current) == 0 {
		return
	}
	g.window = append(g.window, gpsSnapshot{at: time.Now(), cells: g.current})
	if len(g.window) > gpsWindow {
		g.window = g.window[len(g.window)-gpsWindow:]
	}
	g.current = nil
}

// sum totals the window per cell.
func (g *gpsGrid) sum() (map[[2]int]gpsCell, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[[2]int]gpsCell{}
	for _, s := range g.window {
		for k, c := range s.cells {
			t := out[k]
			t.degraded += c.degraded
			t.total += c.total
			out[k] = t
		}
	}
	return out, len(g.window)
}

// GPSInterference is the source that publishes the grid.
//
// TWO WAYS TO BE FED, depending on which civil-aircraft source is registered.
// When adsb.fi is the civil layer, its sweep fills the grid as a side effect
// and this source only reads — zero extra requests. When OpenSky is the civil
// layer, nothing sweeps adsb.fi, and OpenSky's API carries no integrity
// fields at all; so this source runs the adsb.fi sweep itself, on a slower
// cadence, and discards the aircraft. The sweep is eighty requests over
// ninety seconds every ten minutes, inside adsb.fi's one-per-second limit.
type GPSInterference struct {
	sweeper *ADSBCivil // nil when the civil layer already sweeps adsb.fi
}

func NewGPSInterference(sweeper *ADSBCivil) *GPSInterference {
	return &GPSInterference{sweeper: sweeper}
}

func (s *GPSInterference) Name() string { return "gps_interference" }

// Same cadence as the sweep that feeds it; slower when this source IS the
// sweep, because then it is the only thing asking adsb.fi.
func (s *GPSInterference) Interval() time.Duration {
	if s.sweeper != nil {
		return 10 * time.Minute
	}
	return 5 * time.Minute
}

// A sweep takes about ninety seconds; reading the grid takes none.
func (s *GPSInterference) Timeout() time.Duration {
	if s.sweeper != nil {
		return 6 * time.Minute
	}
	return 30 * time.Second
}

func (s *GPSInterference) Fetch(ctx context.Context) ([]Point, error) {
	if s.sweeper != nil {
		// The sweep fills the grid on its way through; the aircraft it
		// returns are the civil layer's business, not ours.
		if _, err := s.sweeper.Fetch(ctx); err != nil {
			return nil, fmt.Errorf("gps interference: sweep: %w", err)
		}
	}

	cells, sweeps := gpsInterference.sum()
	if sweeps == 0 {
		// The civil layer has not completed a sweep yet. Not an error — the
		// first one takes about ninety seconds after start.
		return []Point{}, nil
	}

	now := time.Now().UTC()
	points := make([]Point, 0, 64)
	for k, c := range cells {
		if c.total < gpsMinSamples {
			continue
		}
		pct := 100 * float64(c.degraded) / float64(c.total)
		if pct < gpsMinPercent {
			continue
		}
		level := "elevated"
		if pct >= 10 {
			level = "high"
		}
		lat, lon := float64(k[0])+0.5, float64(k[1])+0.5
		points = append(points, Point{
			ID:    fmt.Sprintf("gps-%d-%d", k[0], k[1]),
			Lat:   lat,
			Lon:   lon,
			Label: fmt.Sprintf("GPS interference — %.0f%% of aircraft degraded", pct),
			Time:  now,
			Props: map[string]any{
				"level":        level,
				"degraded_pct": math.Round(pct*10) / 10,
				"degraded":     c.degraded,
				"samples":      c.total,
				"window_min":   sweeps * int(s.Interval().Minutes()),
				"cell":         "1° × 1°",
				// Not a location of a jammer: the area where aircraft report
				// bad fixes. The source is somewhere with line of sight to it.
				"precision": "1-degree cell",
			},
		})
	}
	return points, nil
}
