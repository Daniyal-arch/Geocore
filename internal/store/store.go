// Package store holds the most recent points for every feed, in memory.
//
// THIS IS THE WHOLE LATENCY STRATEGY.
//
// A user request never touches an upstream API. Background pollers write here on
// their own schedule; HTTP handlers read from here and return in microseconds.
// OpenSky taking 60 seconds to refresh is irrelevant to your response time.
//
// That is why the language choice mattered less than the architecture — but Go
// makes this pattern cheap: the pollers are goroutines costing ~2 KB each.
package store

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"geocore/internal/feed"
)

// Snapshot is one feed's latest state, plus how it went.
type Snapshot struct {
	Source    string       `json:"source"`
	Points    []feed.Point `json:"points"`
	Count     int          `json:"count"`
	UpdatedAt time.Time    `json:"updated_at"`
	// Err is the last error as a string, or empty. Exposing this matters: a feed
	// that silently returns nothing looks identical to a feed with no events.
	// Say which it is.
	Err string `json:"error,omitempty"`

	// THE SILENT-FAILURE FIELDS.
	//
	// An error is the easy case: something said no, and it is on the record.
	// The dangerous case is a source that answers 200 with nothing — FIRMS
	// served a CSV header and zero rows worldwide for days, and nothing in
	// the system could tell that from "no fires today" without a person
	// noticing the globe looked wrong.
	//
	// So the store remembers when a source last had data and how many polls
	// in a row have come back empty. A layer that has NEVER had data is a
	// different problem from one that went quiet, and both are different from
	// a genuinely quiet feed like cyclones in a calm week — which is why this
	// is reported rather than judged here.
	LastData   time.Time `json:"last_data,omitempty"`
	EmptyPolls int       `json:"empty_polls,omitempty"`

	// Version increases on every change to this snapshot (new points or a new
	// error). It comes from one store-wide sequence, so it is unique across
	// sources and doubles as the SSE event id and the HTTP ETag.
	Version uint64 `json:"version"`
}

// Store is a concurrent-safe map of source name -> snapshot.
//
// GO CONCEPT: zero values and embedding
// sync.RWMutex is usable at its zero value, so embedding it means Store works
// with no constructor. But we still provide New() for clarity about the map.
type Store struct {
	// GO CONCEPT: RWMutex
	// A plain Mutex lets one goroutine in at a time. RWMutex allows unlimited
	// concurrent READERS, blocking only when a writer holds it. This workload is
	// read-heavy — many HTTP requests, one poller per feed — so RWMutex is right.
	//
	// Maps in Go are NOT safe for concurrent use. Two goroutines writing one map
	// crashes the process outright. This mutex is not optional.
	mu   sync.RWMutex
	data map[string]Snapshot
	// trails is position history per source -> object id. Only feeds listed in
	// TrailSources populate it; see trails.go for the bounding strategy.
	trails map[string]trailsFor
	// routes is line geometry per source. Separate from data because a route is
	// not a point and squeezing one into the other is how you end up with a
	// cable rendered as 40 disconnected dots.
	routes map[string][]feed.Route
	// elements is the raw model a source can publish instead of positions —
	// currently orbital elements. Stored opaquely: the store has no business
	// knowing what a satellite is.
	elements map[string]json.RawMessage

	// Versions of the non-point parts, from the same sequence as
	// Snapshot.Version.
	routesVer map[string]uint64
	elemVer   map[string]uint64

	// seq is the store-wide version sequence. Atomic so a version can be
	// taken without widening any critical section.
	seq atomic.Uint64

	// changes announces every mutation.
	//
	// PUBLISHED WHILE THE STORE LOCK IS HELD, so subscribers see changes in
	// exactly version order. Publishing after Unlock lets two writers take
	// versions 5 and 6 and announce them as 6, 5. Holding the lock costs
	// nothing measurable: Publish only does non-blocking channel sends, and
	// the broker never calls back into the store, so the lock order is always
	// store, then broker, and cannot deadlock.
	changes *Broker
}

func New() *Store {
	return &Store{
		data:      make(map[string]Snapshot),
		trails:    make(map[string]trailsFor),
		routes:    make(map[string][]feed.Route),
		elements:  make(map[string]json.RawMessage),
		routesVer: make(map[string]uint64),
		elemVer:   make(map[string]uint64),
		changes:   NewBroker(),
	}
}

// Changes returns the broker that announces every mutation.
func (s *Store) Changes() *Broker { return s.changes }

// Set replaces a feed's snapshot after a successful poll.
func (s *Store) Set(source string, points []feed.Point) {
	// Record history BEFORE taking the lock — AppendTrails locks internally, and
	// Go's sync.Mutex is NOT reentrant. Locking twice from one goroutine
	// deadlocks the process instantly, with no error. This ordering is load
	// bearing, not stylistic.
	s.AppendTrails(source, points)

	now := time.Now().UTC()

	s.mu.Lock() // exclusive: no readers, no other writers
	prev := s.data[source]
	snap := Snapshot{
		Source:    source,
		Points:    points,
		Count:     len(points),
		UpdatedAt: now,
		LastData:  prev.LastData,
		Version:   s.seq.Add(1),
	}
	if len(points) > 0 {
		snap.LastData = now
		snap.EmptyPolls = 0
	} else {
		snap.EmptyPolls = prev.EmptyPolls + 1
	}
	s.data[source] = snap
	s.changes.Publish(Change{
		Source: source, Kind: KindPoints, Version: snap.Version,
		Count: snap.Count, At: now,
	})
	s.mu.Unlock()
}

// SetErr records a failed poll WITHOUT discarding the last good data.
//
// A transient upstream blip should not blank the map. Stale-but-labelled beats
// empty: the user sees the points and a note that the last refresh failed.
func (s *Store) SetErr(source string, err error) {
	s.mu.Lock()
	snap := s.data[source] // zero Snapshot if absent — maps return zero, never panic
	snap.Source = source
	snap.Err = err.Error()
	snap.Version = s.seq.Add(1) // the body changed: the error is part of it
	s.data[source] = snap
	s.changes.Publish(Change{
		Source: source, Kind: KindPoints, Version: snap.Version,
		Count: snap.Count, Err: snap.Err, At: time.Now().UTC(),
	})
	s.mu.Unlock()
}

// Version reports the current version of one part of a source, and whether
// that part exists. It is the cheap question an HTTP handler asks before
// deciding whether a client's cached copy is still good: no points are copied.
func (s *Store) Version(source string, kind Kind) (uint64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch kind {
	case KindRoutes:
		v, ok := s.routesVer[source]
		return v, ok
	case KindElements:
		v, ok := s.elemVer[source]
		return v, ok
	default:
		snap, ok := s.data[source]
		return snap.Version, ok
	}
}

// Versions lists the current version of every part of every source, as
// changes. A subscriber that reconnects compares these with what it holds and
// refetches only what differs: synchronisation by state, not by replaying a
// log, so there is no log to keep and nothing to miss.
func (s *Store) Versions() []Change {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Change, 0, len(s.data)+len(s.routesVer)+len(s.elemVer))
	for src, snap := range s.data {
		out = append(out, Change{Source: src, Kind: KindPoints, Version: snap.Version,
			Count: snap.Count, Err: snap.Err, At: snap.UpdatedAt})
	}
	for src, v := range s.routesVer {
		out = append(out, Change{Source: src, Kind: KindRoutes, Version: v, Count: len(s.routes[src])})
	}
	for src, v := range s.elemVer {
		out = append(out, Change{Source: src, Kind: KindElements, Version: v})
	}
	return out
}

// Get returns one snapshot and whether it exists.
//
// GO CONCEPT: the comma-ok idiom
// `v, ok := m[k]` — ok is false when the key is missing. Used everywhere for
// maps, type assertions and channel receives.
func (s *Store) Get(source string) (Snapshot, bool) {
	s.mu.RLock() // shared: many readers at once
	defer s.mu.RUnlock()

	snap, ok := s.data[source]
	return snap, ok
}

// All returns every snapshot.
//
// Note it copies into a new map. Returning s.data directly would hand the caller
// a reference to shared state that other goroutines are still writing to —
// a data race the mutex would not protect against, because the caller reads it
// after the lock is released.
func (s *Store) All() map[string]Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make(map[string]Snapshot, len(s.data))
	for k, v := range s.data {
		out[k] = v
	}
	return out
}

// SetRoutes replaces the line geometry for a source.
func (s *Store) SetRoutes(source string, routes []feed.Route) {
	s.mu.Lock()
	s.routes[source] = routes
	v := s.seq.Add(1)
	s.routesVer[source] = v
	s.changes.Publish(Change{Source: source, Kind: KindRoutes, Version: v,
		Count: len(routes), At: time.Now().UTC()})
	s.mu.Unlock()
}

// Routes returns the line geometry for a source, or nil if it has none.
//
// The slice is returned as-is rather than copied: routes are replaced wholesale
// by the poller and never mutated in place, so a reader can safely hold one.
func (s *Store) Routes(source string) []feed.Route {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.routes[source]
}

// SetElements replaces a source's published model.
func (s *Store) SetElements(source string, raw json.RawMessage) {
	s.mu.Lock()
	s.elements[source] = raw
	v := s.seq.Add(1)
	s.elemVer[source] = v
	s.changes.Publish(Change{Source: source, Kind: KindElements, Version: v,
		At: time.Now().UTC()})
	s.mu.Unlock()
}

// Elements returns a source's published model, or nil.
func (s *Store) Elements(source string) json.RawMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.elements[source]
}
