package store

import "time"

// Health is a source's state, derived from its snapshot and its cadence.
//
// The snapshot already records what happened (last success, last data, last
// error, empty polls in a row). Health turns that record into one word an
// operator, a dashboard or an alert can act on. It is computed, not stored,
// so it can never disagree with the facts it is computed from.
type Health string

const (
	// HealthWarming: no poll has finished yet (normal right after start).
	HealthWarming Health = "warming"
	// HealthOK: the last poll succeeded recently, with data.
	HealthOK Health = "ok"
	// HealthDegraded: the last poll failed, but data from a recent success
	// is still being served. Stale-but-labelled beats empty.
	HealthDegraded Health = "degraded"
	// HealthStale: the last success is older than the source's cadence
	// allows. The data on the map may no longer be true.
	HealthStale Health = "stale"
	// HealthQuiet: polls succeed but have returned nothing several times in
	// a row. Sometimes true (no cyclones this week), sometimes a silent
	// upstream failure; reported, not judged.
	HealthQuiet Health = "quiet"
	// HealthDown: polls fail and the source has never had data.
	HealthDown Health = "down"
	// HealthOnDemand: the source has no cadence; it answers per request.
	HealthOnDemand Health = "on_demand"
)

// AllHealth lists every state, for metrics that report a count per state.
var AllHealth = []Health{HealthWarming, HealthOK, HealthDegraded, HealthStale,
	HealthQuiet, HealthDown, HealthOnDemand}

const (
	// staleAfterIntervals: how many missed cadences make data stale. Two,
	// because one late poll (backoff, a slow upstream) is normal.
	staleAfterIntervals = 2
	// staleGrace absorbs scheduling jitter on fast feeds.
	staleGrace = 2 * time.Minute
	// quietAfterPolls: empty polls in a row before a source is "quiet".
	quietAfterPolls = 3
)

// HealthOf derives the health of a snapshot for a source polled every
// interval. A zero interval means the source is on demand.
func HealthOf(s Snapshot, interval time.Duration, now time.Time) Health {
	if interval <= 0 {
		return HealthOnDemand
	}
	everSucceeded := !s.UpdatedAt.IsZero()
	switch {
	case !everSucceeded && s.Err == "":
		return HealthWarming
	case !everSucceeded || (s.Err != "" && s.LastData.IsZero()):
		return HealthDown
	}
	if now.Sub(s.UpdatedAt) > staleAfterIntervals*interval+staleGrace {
		return HealthStale
	}
	if s.Err != "" {
		return HealthDegraded
	}
	if s.Count == 0 && s.EmptyPolls >= quietAfterPolls {
		return HealthQuiet
	}
	return HealthOK
}
