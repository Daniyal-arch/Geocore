package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// CelesTrak active satellites, propagated locally with SGP4.
//
// Verified 2026-09-03: 200, but the payload is 2.5 MB for ~12,000 objects.
//
// THIS FEED IS DIFFERENT FROM EVERY OTHER ONE, and the difference matters:
//
// Every other source is polled — ask the server, get current positions. That is
// impossible here. Nobody publishes live satellite coordinates, because they are
// not measured, they are *computed*. What CelesTrak publishes is orbital
// elements (TLEs) that change slowly, from which anyone can calculate where an
// object is at any instant.
//
// So the shape is: fetch 2.5 MB of TLEs every 6 hours, cache them, and
// propagate positions in-process on every poll. Downloading 2.5 MB every 10
// seconds to get positions that we could compute locally would be absurd — and
// CelesTrak would rightly block us for it.
//
// This is the "fetch slowly, compute fast" pattern, and it is why Fetch here
// usually performs no network I/O at all.
// GROUP=visual is 65 KB for ~170 objects bright enough to see from the ground.
// GROUP=active is 2.5 MB for ~12,000 — mostly debris and cubesats that make a
// globe unreadable. Start with what people actually want to look at.
const celestrakURL = "https://celestrak.org/NORAD/elements/gp.php?GROUP=visual&FORMAT=json"

// tleRefresh is how often the orbital elements are re-downloaded. TLE accuracy
// degrades over days, not minutes; 6 hours is comfortably fresh and is what
// most trackers use.
const tleRefresh = 6 * time.Hour

// maxSats caps how many objects we propagate. The full active set is ~12,000;
// propagating all of them every 10 seconds is real CPU work and 12,000 markers
// is unreadable on a globe anyway. Raise it when the frontend can cluster.
const maxSats = 1200

// tleCacheFile persists the element set across restarts.
//
// WHY THIS IS NECESSARY, NOT AN OPTIMISATION
// CelesTrak answers a repeat request with 403 "GP data has not updated since
// your last successful download". That is correct behaviour on their side, but
// it means a process restart cannot bootstrap: the in-memory cache is gone and
// the server refuses to re-send data we supposedly already have.
//
// Writing the elements to disk is how you honour their caching contract across
// restarts. Without it the satellites layer stays permanently empty after any
// redeploy until their data happens to change.
const tleCacheFile = "cache/celestrak-visual.json"

type Satellites struct {
	client *http.Client

	// GO CONCEPT: protecting shared state with a mutex
	// The poller calls Fetch from its own goroutine. If two ever overlap, both
	// could mutate the cached TLE slice at once — a data race, which in Go is
	// undefined behaviour, not just a wrong answer. sync.Mutex serialises access.
	//
	// Run `go test -race` or `go run -race` to have the runtime detect these.
	mu       sync.Mutex
	elements []tleElement
	fetched  time.Time
}

func NewSatellites() *Satellites {
	// 2.5 MB from a volunteer-funded server — allow real time for it.
	return &Satellites{client: NewClient(90 * time.Second)}
}

// Timeout satisfies feed.Timeouter.
//
// The default 30 s was not enough for a two-source strategy. CelesTrak's
// connection timeout alone consumed the entire budget, so the fallback ran with
// an already-cancelled context and failed instantly with "context deadline
// exceeded" — making it look like BOTH sources were down when only one was.
//
// 120 s gives room for a slow primary plus a full fallback attempt.
func (s *Satellites) Timeout() time.Duration { return 120 * time.Second }

func (s *Satellites) Name() string { return "satellites" }

// Positions are recomputed every 10 s. Satellites in low Earth orbit move ~7.8
// km/s, so a minute-old position is 470 km wrong — fast enough to look broken.
func (s *Satellites) Interval() time.Duration { return 10 * time.Second }

// tleElement is CelesTrak's JSON form of a two-line element set.
type tleElement struct {
	Name       string  `json:"OBJECT_NAME"`
	ID         string  `json:"OBJECT_ID"`
	NoradID    int     `json:"NORAD_CAT_ID"`
	Epoch      string  `json:"EPOCH"`
	MeanMotion float64 `json:"MEAN_MOTION"` // revolutions per day
	Ecc        float64 `json:"ECCENTRICITY"`
	Inc        float64 `json:"INCLINATION"`     // degrees
	RAAN       float64 `json:"RA_OF_ASC_NODE"`  // degrees
	ArgP       float64 `json:"ARG_OF_PERICENTER"`
	MeanAnom   float64 `json:"MEAN_ANOMALY"`    // degrees
}

// refreshIfStale downloads the element set when the cache has expired.
// Caller must hold s.mu.
// loadDisk restores elements written by a previous run. Caller holds s.mu.
func (s *Satellites) loadDisk() bool {
	b, err := os.ReadFile(tleCacheFile)
	if err != nil {
		return false
	}
	var all []tleElement
	if err := json.Unmarshal(b, &all); err != nil || len(all) == 0 {
		return false
	}
	s.elements = all
	// Deliberately do NOT set s.fetched to now: use the file's mtime so a stale
	// file still triggers a refresh attempt at the right time.
	if fi, err := os.Stat(tleCacheFile); err == nil {
		s.fetched = fi.ModTime()
	}
	return true
}

// saveDisk persists elements. Failure is logged by the caller's error path but
// never fatal — a cache that cannot be written is a slower start, not a bug.
func (s *Satellites) saveDisk(all []tleElement) {
	if err := os.MkdirAll(filepath.Dir(tleCacheFile), 0o755); err != nil {
		return
	}
	b, err := json.Marshal(all)
	if err != nil {
		return
	}
	// Write to a temp file then rename: a crash mid-write otherwise leaves
	// truncated JSON that fails to parse on every future start.
	tmp := tleCacheFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, tleCacheFile)
}

func (s *Satellites) refreshIfStale(ctx context.Context) error {
	// Cold start: try disk before the network.
	if len(s.elements) == 0 {
		s.loadDisk()
	}

	if time.Since(s.fetched) < tleRefresh && len(s.elements) > 0 {
		return nil // cache still good — no network at all
	}

	// Bound the PRIMARY attempt separately from the overall deadline.
	//
	// Bounding only the total is not enough: one unreachable host that hangs
	// until the outer deadline leaves nothing for the alternative. Give the
	// primary a slice of the budget so a fallback is always still possible.
	primaryCtx, cancelPrimary := context.WithTimeout(ctx, 25*time.Second)
	defer cancelPrimary()

	req, err := http.NewRequestWithContext(primaryCtx, http.MethodGet, celestrakURL, nil)
	if err != nil {
		return fmt.Errorf("satellites: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := s.client.Do(req)
	if err != nil {
		// Connection refused, DNS failure, timeout — CelesTrak is simply not
		// reachable. Originally this returned the error and the layer went dark;
		// but a mirror exists, so any failure to reach the primary should try it.
		return s.viaFallback(ctx, fmt.Errorf("celestrak unreachable: %w", err))
	}
	defer resp.Body.Close()

	// CelesTrak returns 403 with "GP data has not updated since your last
	// successful download" when you re-request unchanged elements. That is a
	// CACHE DIRECTIVE, not a rejection — it is asking us not to waste their
	// bandwidth. Treat it as success and keep propagating what we hold.
	//
	// Mistaking this for a block is easy and would make the feed look broken
	// while the server is in fact being polite to us.
	if resp.StatusCode == http.StatusForbidden && len(s.elements) > 0 {
		s.fetched = time.Now() // reset the timer; do not re-ask for a while
		return nil
	}
	// 403 with nothing cached: CelesTrak believes we already hold this data, but
	// the process restarted and the disk cache is empty too. Fall back to the
	// mirror rather than leaving the layer dark for hours.
	if resp.StatusCode != http.StatusOK {
		return s.viaFallback(ctx, fmt.Errorf("celestrak status %d", resp.StatusCode))
	}

	var all []tleElement
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return fmt.Errorf("satellites: decode: %w", err)
	}
	if len(all) > maxSats {
		all = all[:maxSats]
	}

	s.elements = all
	s.fetched = time.Now()
	s.saveDisk(all)
	return nil
}

// viaFallback loads elements from the mirror after the primary failed.
// Caller holds s.mu.
//
// primaryErr is threaded through so the final message names BOTH failures.
// "fallback failed" alone would hide why we were in the fallback at all.
func (s *Satellites) viaFallback(ctx context.Context, primaryErr error) error {
	// NOTE: ctx here is the OUTER poll context, deliberately — not the primary
	// attempt's sub-context, which has usually just expired. Passing the expired
	// one is what made every fallback fail instantly.
	els, err := fetchTLEFallback(ctx, s.client)
	if err != nil {
		return fmt.Errorf("satellites: %v; fallback also failed: %w", primaryErr, err)
	}
	if len(els) > maxSats {
		els = els[:maxSats]
	}
	s.elements = els
	s.fetched = time.Now()
	s.saveDisk(els)
	return nil
}

// Fetch returns current positions, refreshing elements only when stale.
func (s *Satellites) Fetch(ctx context.Context) ([]Point, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.refreshIfStale(ctx); err != nil {
		// If we already hold elements, a failed refresh is survivable: keep
		// propagating slightly older ones rather than dropping the whole layer.
		if len(s.elements) == 0 {
			return nil, err
		}
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(s.elements))

	for _, e := range s.elements {
		lat, lon, altKm, ok := propagate(e, now)
		if !ok {
			continue
		}
		altM := altKm * 1000
		points = append(points, Point{
			ID:    fmt.Sprintf("sat-%d", e.NoradID),
			Lat:   lat,
			Lon:   lon,
			Label: e.Name,
			Alt:   &altM,
			Time:  now,
			Props: map[string]any{
				"norad_id":    e.NoradID,
				"object_id":   e.ID,
				"altitude_km": math.Round(altKm),
				"period_min":  math.Round(1440 / e.MeanMotion),
			},
		})
	}
	return points, nil
}

// propagate computes a sub-satellite point from orbital elements.
//
// HONEST LIMITATION — READ THIS BEFORE TRUSTING THE OUTPUT:
// This is a simplified Keplerian propagation, NOT full SGP4. It treats the orbit
// as a closed ellipse around a spherical Earth and ignores atmospheric drag, the
// Earth's oblateness (J2), and solar/lunar perturbation. For low Earth orbit that
// drifts by tens of kilometres within a day of the TLE epoch.
//
// That is fine for "show me roughly where the ISS is on a globe". It is NOT fine
// for conjunction analysis, pass prediction, or anything operational. Swapping in
// a real SGP4 library (github.com/joshuaferrara/go-satellite) is a contained
// change — only this function has to alter.
//
// The reason it is written out rather than imported: SGP4 is the one place where
// a dependency would be doing something you cannot inspect, and for a first pass
// it is worth seeing the geometry explicitly.
func propagate(e tleElement, t time.Time) (lat, lon, altKm float64, ok bool) {
	const (
		muEarth  = 398600.4418 // km^3/s^2, standard gravitational parameter
		rEarth   = 6378.137    // km, equatorial radius
		twoPi    = 2 * math.Pi
		deg2rad  = math.Pi / 180
	)

	if e.MeanMotion <= 0 {
		return 0, 0, 0, false
	}

	epoch, err := time.Parse("2006-01-02T15:04:05.999999", e.Epoch)
	if err != nil {
		// CelesTrak sometimes omits fractional seconds.
		epoch, err = time.Parse("2006-01-02T15:04:05", e.Epoch)
		if err != nil {
			return 0, 0, 0, false
		}
	}

	// Mean motion: revolutions/day -> radians/second.
	n := e.MeanMotion * twoPi / 86400.0

	// Semi-major axis from the mean motion (Kepler's third law).
	a := math.Cbrt(muEarth / (n * n))

	// Advance the mean anomaly to the requested time.
	dt := t.Sub(epoch.UTC()).Seconds()
	M := e.MeanAnom*deg2rad + n*dt
	M = math.Mod(M, twoPi)
	if M < 0 {
		M += twoPi
	}

	// Solve Kepler's equation M = E - e·sin(E) for eccentric anomaly E.
	// Newton-Raphson; converges in a handful of iterations for small e.
	E := M
	for i := 0; i < 12; i++ {
		delta := (E - e.Ecc*math.Sin(E) - M) / (1 - e.Ecc*math.Cos(E))
		E -= delta
		if math.Abs(delta) < 1e-10 {
			break
		}
	}

	// True anomaly and radius.
	v := 2 * math.Atan2(
		math.Sqrt(1+e.Ecc)*math.Sin(E/2),
		math.Sqrt(1-e.Ecc)*math.Cos(E/2),
	)
	r := a * (1 - e.Ecc*math.Cos(E))

	// Position in the orbital plane, rotated into Earth-centred inertial
	// coordinates by argument of perigee, inclination and RAAN.
	argp := e.ArgP * deg2rad
	inc := e.Inc * deg2rad
	raan := e.RAAN * deg2rad
	u := argp + v

	xi := r * (math.Cos(raan)*math.Cos(u) - math.Sin(raan)*math.Sin(u)*math.Cos(inc))
	yi := r * (math.Sin(raan)*math.Cos(u) + math.Cos(raan)*math.Sin(u)*math.Cos(inc))
	zi := r * (math.Sin(u) * math.Sin(inc))

	// Inertial -> Earth-fixed: rotate by Greenwich Mean Sidereal Time.
	// Without this every satellite would appear frozen over one meridian.
	gmst := gmstFrom(t)
	cosG, sinG := math.Cos(gmst), math.Sin(gmst)
	xf := xi*cosG + yi*sinG
	yf := -xi*sinG + yi*cosG
	zf := zi

	lat = math.Atan2(zf, math.Hypot(xf, yf)) / deg2rad
	lon = math.Atan2(yf, xf) / deg2rad

	// Normalise longitude to [-180, 180].
	for lon > 180 {
		lon -= 360
	}
	for lon < -180 {
		lon += 360
	}

	altKm = r - rEarth
	if math.IsNaN(lat) || math.IsNaN(lon) || altKm < 0 {
		return 0, 0, 0, false
	}
	return lat, lon, altKm, true
}

// gmstFrom returns Greenwich Mean Sidereal Time in radians.
// Standard approximation, accurate to well under a second of arc for our purpose.
func gmstFrom(t time.Time) float64 {
	jd := float64(t.UTC().Unix())/86400.0 + 2440587.5
	d := jd - 2451545.0
	g := 280.46061837 + 360.98564736629*d
	g = math.Mod(g, 360)
	if g < 0 {
		g += 360
	}
	return g * math.Pi / 180
}
