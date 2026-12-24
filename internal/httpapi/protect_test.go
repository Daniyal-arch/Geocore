package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"geocore/internal/feed"
	"geocore/internal/metrics"
	"geocore/internal/store"
)

func TestIPLimiterRefusesBeyondBurstAndRecovers(t *testing.T) {
	l := newIPLimiter(60, 3) // one per second, burst of three
	now := time.Now()
	for i := 0; i < 3; i++ {
		if ok, _ := l.allow("1.2.3.4", now); !ok {
			t.Fatalf("request %d inside the burst was refused", i+1)
		}
	}
	ok, wait := l.allow("1.2.3.4", now)
	if ok || wait <= 0 || wait > time.Second {
		t.Fatalf("fourth request: ok=%v wait=%s", ok, wait)
	}
	if ok, _ := l.allow("5.6.7.8", now); !ok {
		t.Fatal("another client must have its own bucket")
	}
	if ok, _ := l.allow("1.2.3.4", now.Add(1100*time.Millisecond)); !ok {
		t.Fatal("bucket did not refill")
	}
}

type countingLive struct {
	calls atomic.Int64
	delay time.Duration
}

func (c *countingLive) FetchBbox(ctx context.Context, minLon, minLat, maxLon, maxLat float64) ([]feed.Point, error) {
	c.calls.Add(1)
	time.Sleep(c.delay)
	return []feed.Point{
		{ID: "in", Lat: (minLat + maxLat) / 2, Lon: (minLon + maxLon) / 2},
		{ID: "edge", Lat: minLat, Lon: minLon}, // inside the quantised box only
	}, nil
}

func TestLiveRequestsAreCoalescedAndReused(t *testing.T) {
	src := &countingLive{delay: 30 * time.Millisecond}
	c := newLiveCache(time.Minute)

	var wg sync.WaitGroup
	for i := 0; i < 15; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Slightly different boxes in the same ~1 km cell share a key.
			if _, err := c.fetch(context.Background(), "traffic", src, 8.401, 49.001, 8.459, 49.049); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	pts, err := c.fetch(context.Background(), "traffic", src, 8.4012, 49.0013, 8.4588, 49.0487)
	if err != nil {
		t.Fatal(err)
	}
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("upstream called %d times, want 1", n)
	}
	for _, p := range pts {
		if p.ID == "edge" {
			t.Fatal("points outside the requested box must be filtered back out")
		}
	}
}

func TestReadyz(t *testing.T) {
	st := store.New()
	h := New(Deps{
		Store:      st,
		Intervals:  map[string]time.Duration{"a": time.Minute, "b": time.Minute, "c": time.Minute, "d": time.Minute},
		Registered: 4,
		StartedAt:  time.Now(),
	})
	if rec := do(h, "/readyz", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no source has reported: %d", rec.Code)
	}
	st.Set("a", points(1))
	st.SetErr("b", context.DeadlineExceeded) // a failure still counts as reported
	rec := do(h, "/readyz", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("half the sources reported: %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Ready  bool                 `json:"ready"`
		Polled int                  `json:"polled"`
		Health map[store.Health]int `json:"health"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if !body.Ready || body.Polled != 2 || body.Health[store.HealthOK] != 1 || body.Health[store.HealthDown] != 1 {
		t.Fatalf("unexpected readiness body: %s", rec.Body)
	}

	// After the warm-up a replica is ready whatever its upstreams do.
	late := New(Deps{Store: store.New(), Intervals: map[string]time.Duration{"a": time.Minute},
		Registered: 1, StartedAt: time.Now().Add(-10 * time.Minute)})
	if rec := do(late, "/readyz", nil); rec.Code != http.StatusOK {
		t.Fatalf("after warm-up: %d", rec.Code)
	}
}

func TestFeedsListCarriesHealthAndVersion(t *testing.T) {
	st, h := newTestAPI(t)
	st.Set("quakes", points(2))
	rec := do(h, "/feeds", nil)
	var body struct {
		Feeds []FeedSummary `json:"feeds"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if len(body.Feeds) != 1 || body.Feeds[0].Health != store.HealthOK || body.Feeds[0].Version == 0 {
		t.Fatalf("unexpected /feeds: %s", rec.Body)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	st := store.New()
	m := metrics.New()
	h := New(Deps{Store: st, Intervals: map[string]time.Duration{"quakes": time.Minute}, Metrics: m})
	st.Set("quakes", points(3))
	m.ObservePoll("quakes", 120*time.Millisecond, 3, nil, false)

	_ = do(h, "/feeds/quakes", nil)
	_ = do(h, "/feeds/quakes", nil)

	body := do(h, "/metrics", nil).Body.String()
	for _, want := range []string{
		`geocore_feed_points{source="quakes"} 3`,
		`geocore_feed_health{source="quakes",state="ok"} 1`,
		`geocore_feeds{state="ok"} 1`,
		`geocore_polls_total{outcome="ok",source="quakes"} 1`,
		`geocore_http_requests_total{code="200",route="/feeds/{source}"} 2`,
		`geocore_encode_cache_misses_total 1`,
		`geocore_encode_cache_hits_total 1`,
		`geocore_event_streams 0`,
		`go_goroutines`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics is missing %q", want)
		}
	}
}
