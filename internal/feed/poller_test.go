package feed

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeStore struct {
	mu   sync.Mutex
	sets map[string]int
	errs map[string]int
}

func (f *fakeStore) Set(source string, _ []Point) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets[source]++
}
func (f *fakeStore) SetErr(source string, _ error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[source]++
}
func (f *fakeStore) SetRoutes(string, []Route)           {}
func (f *fakeStore) SetElements(string, json.RawMessage) {}

// slowSource holds an upstream slot for a while and records how many of its
// kind run at once.
type slowSource struct {
	name    string
	running *atomic.Int64
	peak    *atomic.Int64
	fail    bool
}

func (s *slowSource) Name() string            { return s.name }
func (s *slowSource) Interval() time.Duration { return time.Hour }
func (s *slowSource) Fetch(ctx context.Context) ([]Point, error) {
	n := s.running.Add(1)
	defer s.running.Add(-1)
	for {
		p := s.peak.Load()
		if n <= p || s.peak.CompareAndSwap(p, n) {
			break
		}
	}
	select {
	case <-time.After(40 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if s.fail {
		return nil, &Throttled{RetryAfter: time.Minute}
	}
	return []Point{{ID: "x"}}, nil
}

type countingObserver struct {
	polls, throttled atomic.Int64
	inflight         atomic.Int64
	maxInflight      atomic.Int64
}

func (o *countingObserver) ObservePoll(_ string, _ time.Duration, _ int, err error, throttled bool) {
	o.polls.Add(1)
	if throttled {
		o.throttled.Add(1)
	}
}
func (o *countingObserver) InFlight(d int) {
	n := o.inflight.Add(int64(d))
	if n > o.maxInflight.Load() {
		o.maxInflight.Store(n)
	}
}

func TestPollerBoundsUpstreamConcurrency(t *testing.T) {
	var running, peak atomic.Int64
	reg := NewRegistry()
	for i := 0; i < 12; i++ {
		reg.Add(&slowSource{name: string(rune('a' + i)), running: &running, peak: &peak, fail: i == 0})
	}
	st := &fakeStore{sets: map[string]int{}, errs: map[string]int{}}
	obs := &countingObserver{}
	p := NewPoller(reg, st, slog.New(slog.NewTextHandler(io.Discard, nil))).
		WithMaxInFlight(3).WithObserver(obs)
	p.stagger = 0 // every source wants a slot at the same instant

	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	p.Run(ctx)

	if got := peak.Load(); got > 3 {
		t.Fatalf("%d upstream requests ran at once, bound is 3", got)
	}
	if got := peak.Load(); got < 2 {
		t.Fatalf("peak concurrency %d: the bound should still allow parallelism", got)
	}
	if obs.polls.Load() != 12 || obs.throttled.Load() != 1 {
		t.Fatalf("observer saw %d polls (%d throttled), want 12 (1)", obs.polls.Load(), obs.throttled.Load())
	}
	if obs.inflight.Load() != 0 || obs.maxInflight.Load() > 3 {
		t.Fatalf("in-flight gauge: now %d, max %d", obs.inflight.Load(), obs.maxInflight.Load())
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.sets) != 11 || st.errs["a"] != 1 {
		t.Fatalf("sets=%v errs=%v", st.sets, st.errs)
	}
}

func TestRetryDelay(t *testing.T) {
	iv := time.Hour
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute, iv}
	for i, w := range want {
		if got := retryDelay(iv, i+1); got != w {
			t.Errorf("failure %d: %s, want %s", i+1, got, w)
		}
	}
	// A fast feed is never slowed by its backoff.
	if got := retryDelay(15*time.Second, 3); got != 15*time.Second {
		t.Errorf("fast feed backoff %s, want its interval", got)
	}
}
