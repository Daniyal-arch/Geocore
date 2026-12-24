package store

import (
	"errors"
	"sync"
	"testing"
	"time"

	"geocore/internal/feed"
)

func pts(n int) []feed.Point {
	out := make([]feed.Point, n)
	for i := range out {
		out[i] = feed.Point{ID: string(rune('a' + i)), Lat: float64(i), Lon: float64(i)}
	}
	return out
}

func TestVersionsIncreaseOnEveryMutation(t *testing.T) {
	s := New()

	s.Set("quakes", pts(2))
	v1, ok := s.Version("quakes", KindPoints)
	if !ok || v1 == 0 {
		t.Fatalf("version after Set = %d, %v", v1, ok)
	}

	s.SetErr("quakes", errors.New("upstream 503"))
	v2, _ := s.Version("quakes", KindPoints)
	if v2 <= v1 {
		t.Fatalf("SetErr must bump the version: %d then %d", v1, v2)
	}
	snap, _ := s.Get("quakes")
	if snap.Count != 2 || snap.Err == "" {
		t.Fatalf("SetErr must keep the last good points and record the error: %+v", snap)
	}

	s.SetRoutes("cables", []feed.Route{{ID: "r1"}})
	s.SetElements("satellites", []byte(`[]`))
	rv, _ := s.Version("cables", KindRoutes)
	ev, _ := s.Version("satellites", KindElements)
	if !(rv > v2 && ev > rv) {
		t.Fatalf("versions must come from one increasing sequence: %d %d %d", v2, rv, ev)
	}

	if _, ok := s.Version("missing", KindPoints); ok {
		t.Fatal("unknown source must report ok=false")
	}
}

func TestVersionsListsEveryPart(t *testing.T) {
	s := New()
	s.Set("a", pts(1))
	s.SetRoutes("a", []feed.Route{{ID: "r"}})
	s.SetElements("b", []byte(`{}`))

	kinds := map[string]bool{}
	for _, c := range s.Versions() {
		kinds[c.Source+"/"+string(c.Kind)] = true
	}
	for _, want := range []string{"a/points", "a/routes", "b/elements"} {
		if !kinds[want] {
			t.Errorf("Versions() is missing %s: %v", want, kinds)
		}
	}
}

func TestChangesAreAnnounced(t *testing.T) {
	s := New()
	sub := s.Changes().Subscribe(8)
	defer sub.Unsubscribe()

	s.Set("quakes", pts(3))
	select {
	case c := <-sub.C:
		if c.Source != "quakes" || c.Kind != KindPoints || c.Count != 3 || c.Version == 0 {
			t.Fatalf("unexpected change: %+v", c)
		}
	case <-time.After(time.Second):
		t.Fatal("no change announced")
	}
}

func TestSlowSubscriberIsDroppedNotWaitedFor(t *testing.T) {
	b := NewBroker()
	slow := b.Subscribe(1)
	fast := b.Subscribe(16)
	defer fast.Unsubscribe()

	done := make(chan struct{})
	go func() {
		// Publish must never block, whatever the slow subscriber does.
		for i := 0; i < 10; i++ {
			b.Publish(Change{Source: "x", Version: uint64(i + 1)})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Publish blocked on a slow subscriber")
	}

	select {
	case <-slow.Lagged:
	default:
		t.Fatal("slow subscriber was not marked as lagged")
	}
	if got := len(fast.C); got != 10 {
		t.Fatalf("fast subscriber got %d of 10 changes", got)
	}
	if b.Subscribers() != 1 || b.LaggedTotal() != 1 {
		t.Fatalf("subscribers=%d lagged=%d", b.Subscribers(), b.LaggedTotal())
	}
	slow.Unsubscribe() // already removed: must be a no-op
}

// Run with -race: readers, writers and subscribers at once.
func TestConcurrentAccess(t *testing.T) {
	s := New()
	sub := s.Changes().Subscribe(1024)
	defer sub.Unsubscribe()

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				s.Set("feed", pts(i%5))
				if i%7 == 0 {
					s.SetErr("feed", errors.New("blip"))
				}
			}
		}()
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_, _ = s.Get("feed")
				_ = s.Versions()
				_, _ = s.Version("feed", KindPoints)
			}
		}()
	}
	wg.Wait()

	// Versions seen by a subscriber never go backwards.
	var last uint64
	for {
		select {
		case c := <-sub.C:
			if c.Version <= last {
				t.Fatalf("version went backwards: %d after %d", c.Version, last)
			}
			last = c.Version
		default:
			return
		}
	}
}

func TestReplicateAdoptsVersionsAndIgnoresOlder(t *testing.T) {
	leader, replica := New(), New()
	leader.SeedVersions(7 << 32) // epoch 7
	leader.Set("ships", pts(2))
	snap, _ := leader.Get("ships")

	if !replica.Replicate(snap) {
		t.Fatal("first copy must apply")
	}
	got, _ := replica.Get("ships")
	if got.Version != snap.Version || got.UpdatedAt != snap.UpdatedAt || got.Count != 2 {
		t.Fatalf("replica must adopt version and timestamps: %+v vs %+v", got, snap)
	}
	if replica.Replicate(snap) {
		t.Fatal("a duplicate must be ignored")
	}

	// A late write from a deposed leader (older epoch) is rejected.
	old := snap
	old.Version = 6<<32 + 99
	old.Count = 0
	if replica.Replicate(old) {
		t.Fatal("an older version must never move a replica backwards")
	}

	if !replica.ReplicateRoutes("cables", []feed.Route{{ID: "r"}}, snap.Version+1) ||
		replica.ReplicateRoutes("cables", nil, snap.Version) {
		t.Fatal("routes: newer applies, older is ignored")
	}
	if !replica.ReplicateElements("satellites", []byte(`[1]`), snap.Version+2) ||
		replica.ReplicateElements("satellites", []byte(`[]`), snap.Version+2) {
		t.Fatal("elements: newer applies, equal is ignored")
	}

	// A local write after adoption continues above the adopted versions.
	replica.Set("local", pts(1))
	v, _ := replica.Version("local", KindPoints)
	if v <= snap.Version+2 {
		t.Fatalf("local version %d must continue above adopted %d", v, snap.Version+2)
	}
}
