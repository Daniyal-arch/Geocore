package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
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
const celestrakGroupURL = "https://celestrak.org/NORAD/elements/gp.php?GROUP=%s&FORMAT=json"

// The constellations we fetch, MOST SPECIFIC FIRST.
//
// GROUP=visual alone is ~157 objects: the ones bright enough to see by eye. That
// is a nice list and a misleading picture of orbit — there are roughly ten
// thousand active satellites up there and most of them are Starlink.
//
// GROUP=active would return all ~12,000 in one file, but as an undifferentiated
// blob: no way to tell a GPS bird from a cubesat from a spent upper stage. These
// groups cost eleven requests once every six hours and give every satellite a
// CONSTELLATION, which is what makes the layer answer questions — where is GPS,
// how dense is Starlink, what is geostationary above me.
//
// Order is load-bearing: an object appearing in several groups keeps the FIRST
// label, so the ISS reads as a space station rather than as one more bright dot.
var satGroups = []struct{ group, label string }{
	{"stations", "space station"},
	{"visual", "visible"},
	{"gps-ops", "GPS"},
	{"galileo", "Galileo"},
	{"glo-ops", "GLONASS"},
	{"beidou", "BeiDou"},
	{"iridium-NEXT", "Iridium"},
	{"science", "science"},
	{"weather", "weather"},
	{"geo", "geostationary"},
	{"starlink", "Starlink"},
}

// How many group downloads run at once. Eleven parallel requests at a public
// science service is rude; four is brisk and polite.
const satGroupWorkers = 4

// tleRefresh is how often the orbital elements are re-downloaded. TLE accuracy
// degrades over days, not minutes; 6 hours is comfortably fresh and is what
// most trackers use.
const tleRefresh = 6 * time.Hour

// maxSats caps how many objects we propagate. The full active set is ~12,000;
// propagating all of them every 10 seconds is real CPU work and 12,000 markers
// is unreadable on a globe anyway. Raise it when the frontend can cluster.
const maxSats = 12000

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
	// True when the current elements came from the mirror rather than CelesTrak.
	// Drives a much shorter cache TTL — see refreshIfStale.
	fromFallback bool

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
// Sized for STARLINK, which is 4.7 MB on its own — bigger than the other ten
// groups combined. At 120 s it was the one group that never finished, and losing
// it lost roughly eight thousand of the ten thousand objects in orbit. The
// refresh runs once every six hours, so a generous ceiling costs nothing.
func (s *Satellites) Timeout() time.Duration { return 360 * time.Second }

func (s *Satellites) Name() string { return "satellites" }

// Positions are recomputed every 10 s. Satellites in low Earth orbit move ~7.8
// km/s, so a minute-old position is 470 km wrong — fast enough to look broken.
func (s *Satellites) Interval() time.Duration { return 10 * time.Second }

// tleElement is CelesTrak's JSON form of a two-line element set.
type tleElement struct {
	// Not from the JSON — assigned from the group the element arrived in.
	Constellation string `json:"CONSTELLATION,omitempty"`

	Name       string  `json:"OBJECT_NAME"`
	ID         string  `json:"OBJECT_ID"`
	NoradID    int     `json:"NORAD_CAT_ID"`
	Epoch      string  `json:"EPOCH"`
	MeanMotion float64 `json:"MEAN_MOTION"` // revolutions per day
	Ecc        float64 `json:"ECCENTRICITY"`
	Inc        float64 `json:"INCLINATION"`    // degrees
	RAAN       float64 `json:"RA_OF_ASC_NODE"` // degrees
	ArgP       float64 `json:"ARG_OF_PERICENTER"`
	MeanAnom   float64 `json:"MEAN_ANOMALY"` // degrees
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

	// Degraded data is retried far sooner than good data. Six hours of holding a
	// fallback set is six hours of pretending the primary is still down.
	ttl := tleRefresh
	if s.fromFallback {
		ttl = 10 * time.Minute
	}
	if time.Since(s.fetched) < ttl && len(s.elements) > 0 {
		return nil // cache still good — no network at all
	}

	// Bound the PRIMARY attempt separately from the overall deadline.
	//
	// Bounding only the total is not enough: one unreachable host that hangs
	// until the outer deadline leaves nothing for the alternative. Give the
	// primary a slice of the budget so a fallback is always still possible.
	primaryCtx, cancelPrimary := context.WithTimeout(ctx, 300*time.Second)
	defer cancelPrimary()

	all, err := fetchGroups(primaryCtx, s.client)
	if err != nil {
		return s.viaFallback(ctx, err)
	}
	if len(all) > maxSats {
		all = all[:maxSats]
	}

	s.elements = all
	s.fetched = time.Now()
	s.fromFallback = false
	s.saveDisk(all)
	return nil
}

// fetchGroups downloads every constellation group and merges them.
//
// A group that fails is SKIPPED, not fatal. Starlink alone is 4.7 MB and the
// most likely to time out; losing it should thin the layer, not blank it. Only
// an empty merged result counts as failure.
func fetchGroups(ctx context.Context, client *http.Client) ([]tleElement, error) {
	type result struct {
		idx   int
		label string
		els   []tleElement
	}

	sem := make(chan struct{}, satGroupWorkers)
	out := make([]result, len(satGroups))
	var wg sync.WaitGroup
	var failed int64

	for i, g := range satGroups {
		wg.Add(1)
		go func(i int, group, label string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			els, err := fetchOneGroup(ctx, client, group)
			if err != nil {
				atomic.AddInt64(&failed, 1)
				// FALL BACK TO THIS GROUP'S OWN CACHED COPY.
				//
				// CelesTrak answers 403 "GP data has not updated since your last
				// successful download" per group per client. That is a cache
				// directive, not a rejection — and skipping the group on it makes
				// the satellite count silently drop by whatever that group held.
				// It is how Starlink, the ISS and the visible set all vanished at
				// once while the layer reported no error at all.
				if cached := loadGroup(group); len(cached) > 0 {
					out[i] = result{idx: i, label: label, els: cached}
				}
				return
			}
			saveGroup(group, els)
			out[i] = result{idx: i, label: label, els: els}
		}(i, g.group, g.label)
	}
	wg.Wait()

	// Merge in declaration order so the first group claiming an object wins its
	// label. Dedupe on NORAD id, which is the actual identity — object names
	// repeat and change.
	seen := make(map[int]bool, 12000)
	merged := make([]tleElement, 0, 12000)
	for _, r := range out {
		for _, e := range r.els {
			if e.NoradID == 0 || seen[e.NoradID] {
				continue
			}
			seen[e.NoradID] = true
			e.Constellation = r.label
			merged = append(merged, e)
		}
	}

	if len(merged) == 0 {
		return nil, fmt.Errorf("celestrak: all %d groups failed", len(satGroups))
	}
	if n := atomic.LoadInt64(&failed); n > 0 {
		// Not an error — the merge succeeded — but a silent partial layer is
		// exactly what this whole function exists to stop happening.
		slog.Warn("some satellite groups unavailable, used cache where possible",
			"failed_groups", n, "of", len(satGroups), "objects", len(merged))
	}
	return merged, nil
}

// Per-group disk cache. One file each, so a 403 on Starlink cannot cost us the
// ISS, and a restart during a throttle window still has elements to propagate.
func groupCachePath(group string) string {
	return filepath.Join("cache", "celestrak-"+group+".json")
}

func loadGroup(group string) []tleElement {
	b, err := os.ReadFile(groupCachePath(group))
	if err != nil {
		return nil
	}
	var els []tleElement
	if json.Unmarshal(b, &els) != nil {
		return nil
	}
	return els
}

func saveGroup(group string, els []tleElement) {
	if len(els) == 0 {
		return
	}
	b, err := json.Marshal(els)
	if err != nil {
		return
	}
	_ = os.MkdirAll("cache", 0o755)
	// Temp-then-rename: a partial write must never become the cache.
	tmp := groupCachePath(group) + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, groupCachePath(group))
	}
}

func fetchOneGroup(ctx context.Context, client *http.Client, group string) ([]tleElement, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf(celestrakGroupURL, group), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// 403 here is CelesTrak's "GP data has not updated since your last
	// successful download" cache directive, not a rejection. At group level it
	// simply means skip this one.
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("group %s: status %d", group, resp.StatusCode)
	}

	var els []tleElement
	if err := json.NewDecoder(resp.Body).Decode(&els); err != nil {
		return nil, fmt.Errorf("group %s: decode: %w", group, err)
	}
	return els, nil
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
	s.fromFallback = true

	// THE FALLBACK RESULT IS DELIBERATELY NOT WRITTEN TO DISK.
	//
	// It had been, and it poisoned the cache: the mirror pages at 100/50/20 and
	// returned 50 objects, those 50 were persisted, and the six-hour cache then
	// served them happily while CelesTrak — which was working the whole time —
	// was never retried. The layer sat at 50 satellites out of ten thousand and
	// reported no error, because from its own point of view nothing had failed.
	//
	// The disk cache exists to survive a restart with GOOD elements. Degraded
	// data is worth using right now and never worth remembering.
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

	// WHO OWNS IT. A TLE says where an object is and nothing about whose it
	// is; GCAT says whose it is and nothing about where. Joined on the NORAD
	// number, twelve thousand anonymous dots become a map of which states
	// hold the sky. The index loads in the background and never blocks —
	// see SharedGCAT in gcat.go; until it is loaded the dots simply draw
	// without an owner, which is the right failure.
	gcat := SharedGCAT(nil)

	for _, e := range s.elements {
		lat, lon, altKm, ok := propagate(e, now)
		if !ok {
			continue
		}
		altM := altKm * 1000
		props := map[string]any{
			// The constellation is what makes ten thousand dots answerable:
			// "where is GPS", "how dense is Starlink", "what is
			// geostationary above me". It also feeds the colour-by control.
			"constellation": e.Constellation,
			"norad_id":      e.NoradID,
			"object_id":     e.ID,
			"altitude_km":   math.Round(altKm),
			"period_min":    math.Round(1440 / e.MeanMotion),
		}
		if g := gcat.Lookup(e.NoradID); g != nil {
			// The STATE is the geopolitical fact and the operator is the
			// detail: Starlink's owner code is SPXS ("SpaceX/Seattle"), so a
			// reader wanting "American" asks the state, never the owner code.
			// Soviet-era objects carry SU, not RU; GCAT keeps the distinction
			// and so do we. NORAD 25544 resolves to "Zarya" with status GRP
			// (attached to a parent) — the ISS is a compound object in GCAT.
			if g.StateName != "" {
				props["state"] = g.StateName
			}
			if g.State != "" {
				props["state_code"] = g.State
			}
			if g.OwnerName != "" {
				props["owner"] = g.OwnerName
			}
			if g.Class != "" {
				props["object_class"] = g.Class
			}
			if g.Status != "" {
				props["gcat_status"] = g.Status
			}
			if g.LaunchDate != "" {
				props["launched"] = g.LaunchDate
			}
			if g.Bus != "" {
				props["bus"] = g.Bus
			}
		}
		points = append(points, Point{
			ID:    fmt.Sprintf("sat-%d", e.NoradID),
			Lat:   lat,
			Lon:   lon,
			Label: e.Name,
			Alt:   &altM,
			Time:  now,
			Props: props,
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
		muEarth = 398600.4418 // km^3/s^2, standard gravitational parameter
		rEarth  = 6378.137    // km, equatorial radius
		twoPi   = 2 * math.Pi
		deg2rad = math.Pi / 180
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

// Elements satisfies the optional Elementer interface.
//
// WHY THE CLIENT GETS ORBITS RATHER THAN POSITIONS
// Propagated positions for 12,000 satellites are 3.2 MB, and every one of them
// is stale ten seconds later — so the browser was downloading, parsing and
// rebuilding 3.2 MB every ten seconds just to keep dots moving. That is roughly
// 19 MB a minute to display something the client could have computed itself.
//
// The elements are the same 12,000 objects expressed as ORBITS, which change
// only when CelesTrak revises them — every six hours, and usually less. The
// client propagates locally at frame rate, which is both far cheaper and
// smoother than ten-second jumps.
//
// The trade is that the propagation model now has to exist in two places. It is
// worth it: this is the difference between a layer that costs 19 MB a minute
// and one that costs 2 MB every six hours.
func (s *Satellites) Elements() json.RawMessage {
	// A plain Mutex, not RWMutex — this type already uses one, and Elements is
	// called once per poll rather than per request.
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.elements) == 0 {
		return nil
	}
	raw, err := json.Marshal(s.elements)
	if err != nil {
		return nil
	}
	return raw
}
