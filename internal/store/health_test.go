package store

import (
	"testing"
	"time"
)

func TestHealthOf(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	iv := 5 * time.Minute
	recent := now.Add(-1 * time.Minute)
	old := now.Add(-30 * time.Minute)

	cases := []struct {
		name     string
		snap     Snapshot
		interval time.Duration
		want     Health
	}{
		{"no cadence", Snapshot{}, 0, HealthOnDemand},
		{"nothing yet", Snapshot{}, iv, HealthWarming},
		{"failing from the start", Snapshot{Err: "503"}, iv, HealthDown},
		{"healthy", Snapshot{UpdatedAt: recent, LastData: recent, Count: 4}, iv, HealthOK},
		{"last poll failed, data kept", Snapshot{UpdatedAt: recent, LastData: recent, Count: 4, Err: "timeout"}, iv, HealthDegraded},
		{"no success for six intervals", Snapshot{UpdatedAt: old, LastData: old, Count: 4}, iv, HealthStale},
		{"stale beats degraded", Snapshot{UpdatedAt: old, LastData: old, Count: 4, Err: "x"}, iv, HealthStale},
		{"answers with nothing", Snapshot{UpdatedAt: recent, EmptyPolls: 3}, iv, HealthQuiet},
		{"one empty poll is not quiet", Snapshot{UpdatedAt: recent, EmptyPolls: 1}, iv, HealthOK},
		{"slow feed within its cadence", Snapshot{UpdatedAt: old, LastData: old, Count: 1}, 24 * time.Hour, HealthOK},
	}
	for _, c := range cases {
		if got := HealthOf(c.snap, c.interval, now); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}
