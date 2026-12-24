package httpapi

import (
	"context"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"

	"geocore/internal/feed"
)

// THE TWO DOORS TO UPSTREAM.
//
// Almost every endpoint reads memory. Two do not: /search asks Nominatim, and
// /feeds/{source}/bbox for a live source (traffic) asks TomTom. Those are the
// only places where a client's request rate becomes an upstream's request
// rate, so they get two protections the memory-backed routes do not need:
//
//  1. A token bucket per client IP. A script hammering /search gets 429 with
//     Retry-After instead of getting this server banned by Nominatim.
//  2. Request coalescing with a short TTL. Twenty browsers looking at the same
//     city ask TomTom once: concurrent identical requests share one upstream
//     call (singleflight), and repeats within the TTL are served from memory.

// ipLimiter is a token bucket per client address, with idle entries swept.
type ipLimiter struct {
	mu      sync.Mutex
	clients map[string]*limiterEntry
	every   rate.Limit
	burst   int
	idle    time.Duration
	swept   time.Time
}

type limiterEntry struct {
	lim  *rate.Limiter
	seen time.Time
}

// newIPLimiter allows perMinute requests per client, with a burst.
func newIPLimiter(perMinute, burst int) *ipLimiter {
	if perMinute <= 0 {
		perMinute = 30
	}
	if burst <= 0 {
		burst = 10
	}
	return &ipLimiter{
		clients: make(map[string]*limiterEntry),
		every:   rate.Limit(float64(perMinute) / 60),
		burst:   burst,
		idle:    10 * time.Minute,
	}
}

// allow reports whether a request from ip may proceed, and if not, how long
// until it may.
func (l *ipLimiter) allow(ip string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Sweep at most once a minute: bounded memory without a background
	// goroutine to manage.
	if now.Sub(l.swept) > time.Minute {
		for k, e := range l.clients {
			if now.Sub(e.seen) > l.idle {
				delete(l.clients, k)
			}
		}
		l.swept = now
	}

	e := l.clients[ip]
	if e == nil {
		e = &limiterEntry{lim: rate.NewLimiter(l.every, l.burst)}
		l.clients[ip] = e
	}
	e.seen = now
	r := e.lim.ReserveN(now, 1)
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now) // do not consume a token for a refused request
		return false, d
	}
	return true, 0
}

// clientIP takes the host part of RemoteAddr. chi's RealIP middleware has
// already replaced RemoteAddr with X-Forwarded-For / X-Real-IP when present.
func clientIP(remote string) string {
	if host, _, err := net.SplitHostPort(remote); err == nil {
		return host
	}
	return remote
}

// limitMiddleware is a per-operation huma middleware. applies decides per
// request whether the limit is relevant (bbox is limited only for live
// sources; filtering the store costs nothing upstream).
func limitMiddleware(api huma.API, l *ipLimiter, applies func(huma.Context) bool) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		if applies != nil && !applies(ctx) {
			next(ctx)
			return
		}
		ok, wait := l.allow(clientIP(ctx.RemoteAddr()), time.Now())
		if !ok {
			ctx.SetHeader("Retry-After", fmt.Sprint(int(math.Ceil(wait.Seconds()))))
			_ = huma.WriteErr(api, ctx, 429, "too many requests to an endpoint that calls upstream; slow down")
			return
		}
		next(ctx)
	}
}

// liveCache coalesces live region requests.
type liveCache struct {
	ttl    time.Duration
	flight singleflight.Group
	mu     sync.Mutex
	items  map[string]liveItem
}

type liveItem struct {
	points []feed.Point
	at     time.Time
}

func newLiveCache(ttl time.Duration) *liveCache {
	return &liveCache{ttl: ttl, items: make(map[string]liveItem)}
}

// quantise snaps a box OUTWARD to a 0.01° grid (about 1 km), so nearby views
// share a cache key and the answer still covers the requested box. The
// caller filters back to the exact box.
func quantise(minLon, minLat, maxLon, maxLat float64) (float64, float64, float64, float64) {
	const step = 0.01
	return math.Floor(minLon/step) * step, math.Floor(minLat/step) * step,
		math.Ceil(maxLon/step) * step, math.Ceil(maxLat/step) * step
}

// fetch returns the points for a box from cache, a shared in-flight call, or
// one new upstream call.
func (c *liveCache) fetch(ctx context.Context, source string, src feed.BboxFetcher,
	minLon, minLat, maxLon, maxLat float64) ([]feed.Point, error) {

	qMinLon, qMinLat, qMaxLon, qMaxLat := quantise(minLon, minLat, maxLon, maxLat)
	key := fmt.Sprintf("%s|%.2f|%.2f|%.2f|%.2f", source, qMinLon, qMinLat, qMaxLon, qMaxLat)

	now := time.Now()
	c.mu.Lock()
	if it, ok := c.items[key]; ok && now.Sub(it.at) < c.ttl {
		c.mu.Unlock()
		return within(it.points, minLon, minLat, maxLon, maxLat), nil
	}
	// Opportunistic sweep, bounded by the number of distinct boxes seen.
	if len(c.items) > 512 {
		for k, it := range c.items {
			if now.Sub(it.at) >= c.ttl {
				delete(c.items, k)
			}
		}
	}
	c.mu.Unlock()

	v, err, _ := c.flight.Do(key, func() (any, error) {
		// Detached from any one caller's cancellation: other callers share
		// this result, and one browser closing its tab must not fail theirs.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
		defer cancel()
		pts, err := src.FetchBbox(fctx, qMinLon, qMinLat, qMaxLon, qMaxLat)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.items[key] = liveItem{points: pts, at: time.Now()}
		c.mu.Unlock()
		return pts, nil
	})
	if err != nil {
		return nil, err
	}
	return within(v.([]feed.Point), minLon, minLat, maxLon, maxLat), nil
}

func within(pts []feed.Point, minLon, minLat, maxLon, maxLat float64) []feed.Point {
	out := make([]feed.Point, 0, len(pts))
	for _, p := range pts {
		if p.Lat >= minLat && p.Lat <= maxLat && p.Lon >= minLon && p.Lon <= maxLon {
			out = append(out, p)
		}
	}
	return out
}

// normaliseQuery folds case and spacing so "Paris", " paris " and "PARIS"
// share one coalesced search.
func normaliseQuery(q string) string {
	return strings.Join(strings.Fields(strings.ToLower(q)), " ")
}
