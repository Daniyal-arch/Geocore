package store

import (
	"encoding/json"

	"geocore/internal/feed"
)

// REPLICATION: VERSIONS ARE ASSIGNED ONCE, BY THE WRITER.
//
// In a scaled-out deployment one process polls and many serve. The serving
// replicas install what the poller produced through the methods below, and
// they ADOPT the poller's versions instead of minting their own. The same
// data therefore has the same version, ETag and SSE event id on every replica,
// so a load balancer can send a browser to any of them and its cached copy and
// its Last-Event-ID stay valid.
//
// Each method is idempotent and order-safe: a version not newer than the one
// held is ignored. Replication can deliver a message twice or late (pub/sub
// redelivery after a reconnect, a reconciliation pass racing a live message)
// without ever moving a replica backwards.

// SeedVersions raises the version sequence to at least min.
//
// A newly elected poller seeds its sequence with its election epoch shifted
// into the high bits, so every version it issues is greater than any version
// of any earlier leader. Late writes from a deposed leader are then older by
// construction, and replicas reject them: the epoch works as a fencing token.
func (s *Store) SeedVersions(min uint64) {
	for {
		cur := s.seq.Load()
		if cur >= min || s.seq.CompareAndSwap(cur, min) {
			return
		}
	}
}

// raiseSeq keeps the local sequence at or above an adopted version, so
// Versions() and any later local write stay consistent with it.
func (s *Store) raiseSeq(v uint64) { s.SeedVersions(v) }

// Replicate installs a snapshot produced elsewhere, keeping its version and
// its timestamps. It reports whether the snapshot was newer and applied.
func (s *Store) Replicate(snap Snapshot) bool {
	s.mu.Lock()
	if cur, ok := s.data[snap.Source]; ok && cur.Version >= snap.Version {
		s.mu.Unlock()
		return false
	}
	s.data[snap.Source] = snap
	s.raiseSeq(snap.Version)
	s.changes.Publish(Change{Source: snap.Source, Kind: KindPoints, Version: snap.Version,
		Count: snap.Count, Err: snap.Err, At: snap.UpdatedAt})
	s.mu.Unlock()

	// Trails are rebuilt locally from the replicated positions, so a serving
	// replica draws the same movement history as the poller would.
	if snap.Err == "" {
		s.AppendTrails(snap.Source, snap.Points)
	}
	return true
}

// ReplicateRoutes installs line geometry produced elsewhere.
func (s *Store) ReplicateRoutes(source string, routes []feed.Route, version uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.routesVer[source]; ok && cur >= version {
		return false
	}
	s.routes[source] = routes
	s.routesVer[source] = version
	s.raiseSeq(version)
	s.changes.Publish(Change{Source: source, Kind: KindRoutes, Version: version, Count: len(routes)})
	return true
}

// ReplicateElements installs a model produced elsewhere.
func (s *Store) ReplicateElements(source string, raw json.RawMessage, version uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.elemVer[source]; ok && cur >= version {
		return false
	}
	s.elements[source] = raw
	s.elemVer[source] = version
	s.raiseSeq(version)
	s.changes.Publish(Change{Source: source, Kind: KindElements, Version: version})
	return true
}
