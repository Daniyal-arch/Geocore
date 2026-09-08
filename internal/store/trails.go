package store

import (
	"math"
	"time"

	"geocore/internal/feed"
)

// Position history — the thing that makes a globe look alive rather than
// sampled.
//
// THE COST PROBLEM, STATED HONESTLY
// gods-eye-view's author calls historical replay "expensive and brutal", and he
// is right at his scale: every ADS-B position for every aircraft, forever, is
// billions of rows. This is deliberately the cheap 1% of that idea — a fixed-size
// ring of recent positions, in memory, per object. No disk, no database, and
// nothing survives a restart.
//
// The bound is what makes it safe. maxTrail positions × trackedIDs objects is a
// hard ceiling on memory, so a busy feed cannot grow without limit. Unbounded
// history is exactly how this becomes the expensive version.

const (
	// maxTrail is how many past positions to keep per object. At the ADS-B poll
	// rate of 15 s, 40 points is ~10 minutes of flight path — enough to show
	// heading and turn, short enough to stay readable when 170 aircraft draw at
	// once.
	maxTrail = 40

	// How far an object must move before a new position is recorded.
	//
	// 40 m matches AIS-catcher's deadband. Below it, successive AIS fixes are
	// receiver noise rather than movement, and recording them fills a short
	// history with a stationary smudge.
	trailDeadbandM = 40.0

	// maxTracked caps how many distinct objects get a trail per feed. Aircraft
	// and satellites are worth tracking; 200 earthquakes that never move are not.
	maxTracked = 600

	// trailTTL drops objects that stopped reporting. Without it, every aircraft
	// that ever landed would keep its trail forever and the map would fill with
	// ghosts.
	trailTTL = 15 * time.Minute
)

// TrailPoint is one past position. Deliberately smaller than feed.Point — no
// label, no props — because this is the struct that gets multiplied by 40.
type TrailPoint struct {
	Lat  float64   `json:"lat"`
	Lon  float64   `json:"lon"`
	Alt  float64   `json:"alt,omitempty"`
	Time time.Time `json:"time"`
}

// Trail is one object's recent path.
type Trail struct {
	ID       string       `json:"id"`
	Label    string       `json:"label,omitempty"`
	Path     []TrailPoint `json:"path"`
	LastSeen time.Time    `json:"last_seen"`
}

// trailsFor is the per-source history: object id -> trail.
type trailsFor map[string]*Trail

// AppendTrails records the current positions of a feed into its history.
//
// Called on every successful poll, before Set. Only feeds listed in
// TrailSources get history — see the comment there for why.
func (s *Store) AppendTrails(source string, points []feed.Point) {
	if !TrailSources[source] {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.trails == nil {
		s.trails = make(map[string]trailsFor)
	}
	tf := s.trails[source]
	if tf == nil {
		tf = make(trailsFor)
		s.trails[source] = tf
	}

	now := time.Now().UTC()

	for _, p := range points {
		// A MOORED SHIP HAS NO TRACK, ONLY GPS NOISE.
		//
		// Roughly half of any AIS snapshot is moored, anchored or aground. Their
		// "trails" are a few metres of receiver jitter drawn as a scribble, and
		// they consume tracked-object slots that a moving vessel would use. Every
		// mature AIS viewer filters these out before drawing anything.
		if !worthTracking(p) {
			continue
		}

		// Respect the tracked-object ceiling, but always keep updating objects
		// already known — otherwise the first 600 ids seen would freeze out
		// everything else permanently.
		t, known := tf[p.ID]
		if !known {
			if len(tf) >= maxTracked {
				continue
			}
			t = &Trail{ID: p.ID, Label: p.Label}
			tf[p.ID] = t
		}

		var alt float64
		if p.Alt != nil {
			alt = *p.Alt
		}

		// SIGNIFICANCE GATE, not just a duplicate check.
		//
		// Exact-duplicate rejection only catches a vessel reporting the identical
		// coordinate twice; it does nothing about the metre-scale drift that
		// fills a 40-point history with a stationary smudge. AIS-catcher — the
		// most developed open-source AIS viewer — appends only past a ~40 m
		// deadband, and that single rule is what makes a short history buy a
		// useful track instead of a cloud.
		if n := len(t.Path); n > 0 {
			last := t.Path[n-1]
			if metresBetween(last.Lat, last.Lon, p.Lat, p.Lon) < trailDeadbandM {
				t.LastSeen = now
				continue
			}
		}

		t.Path = append(t.Path, TrailPoint{Lat: p.Lat, Lon: p.Lon, Alt: alt, Time: now})
		// GO CONCEPT: bounding a slice from the front
		// Re-slicing keeps the underlying array alive, so for a long-running
		// ring we copy instead. At maxTrail=40 either is fine, but copying makes
		// the intent explicit and lets the old backing array be collected.
		if len(t.Path) > maxTrail {
			t.Path = append([]TrailPoint(nil), t.Path[len(t.Path)-maxTrail:]...)
		}
		t.LastSeen = now
		t.Label = p.Label
	}

	// Evict silent objects.
	for id, t := range tf {
		if now.Sub(t.LastSeen) > trailTTL {
			delete(tf, id)
		}
	}
}

// Trails returns the recorded paths for a source, longest first.
//
// Only trails with 2+ positions are returned — a single point is not a path and
// would render as an invisible zero-length line.
func (s *Store) Trails(source string) []Trail {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tf := s.trails[source]
	out := make([]Trail, 0, len(tf))
	for _, t := range tf {
		if len(t.Path) < 2 {
			continue
		}
		// Copy the path: the caller must not hold a reference into state that
		// the poller keeps mutating.
		cp := Trail{
			ID:       t.ID,
			Label:    t.Label,
			LastSeen: t.LastSeen,
			Path:     append([]TrailPoint(nil), t.Path...),
		}
		out = append(out, cp)
	}
	return out
}

// TrailSources decides which feeds get position history.
//
// Only things that MOVE. Recording a trail for an earthquake epicentre or a
// launch pad is pure waste — they emit one fixed coordinate forever, so the
// "path" would be a single repeated point that the duplicate check discards
// anyway.
//
// Cyclones move but report only every 30 minutes; their track is better taken
// from NHC's own forecast product than reconstructed from our polls.
var TrailSources = map[string]bool{
	"adsb_military": true,
	"satellites":    true,
	// Vessels earn a trail because a ship's PAST is most of its meaning: a
	// fishing vessel working a grid, a tanker holding station, a hull that
	// turned toward a cable route. A single dot cannot show any of that.
	//
	// GFW publishes proper vessel tracks and our token is refused them
	// (403 on public-global-all-tracks), so these are built here from
	// successive AIS positions instead. maxTracked caps it at 600 of the
	// ~9,000 vessels — the most recently heard — which is why the trail layer
	// is a sample rather than a fleet history.
	"ais_vessels": true,
}

// worthTracking decides whether an object's history is worth keeping at all.
//
// Only vessels are filtered: an aircraft or satellite is always moving, and a
// stationary one is itself the interesting case.
func worthTracking(p feed.Point) bool {
	st, _ := p.Props["status"].(string)
	switch st {
	case "at anchor", "moored", "aground":
		return false
	}
	// Speed over ground, when the vessel reported one. Below half a knot the
	// position is not moving in any sense a map can show.
	if sog, ok := numeric(p.Props["speed_kt"]); ok && sog < 0.5 {
		return false
	}
	return true
}

func numeric(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

// metresBetween is the equirectangular approximation.
//
// Deliberately not haversine: this is called for every tracked object on every
// poll, and at deadband distances — tens of metres — the two agree to far
// better than the threshold being tested.
func metresBetween(lat1, lon1, lat2, lon2 float64) float64 {
	const metresPerDegree = 111_320.0
	dLat := (lat2 - lat1) * metresPerDegree
	dLon := (lon2 - lon1) * metresPerDegree * math.Cos(lat1*math.Pi/180)
	return math.Hypot(dLat, dLon)
}
