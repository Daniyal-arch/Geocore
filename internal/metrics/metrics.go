// Package metrics exposes the service's state in Prometheus format at
// /metrics.
//
// WHAT IS MEASURED, AND WHY THESE
//   - Polls: duration and outcome per source. The upstreams are the system's
//     real dependencies; a source getting slower or throttled shows here long
//     before its layer goes empty.
//   - Feed state: points, seconds since the last success, health per source.
//     "Is the data on the map still true?" as numbers an alert can test.
//   - HTTP: requests and latency per ROUTE PATTERN (/feeds/{source}, never the
//     raw path), so label cardinality stays bounded whatever clients send.
//   - Serving efficiency: encode-cache hits and misses, open event streams,
//     streams dropped for lagging, upstream requests in flight.
//
// Feed state is read from the store at scrape time by a collector rather
// than pushed on every poll: one source of truth, and no gauge left behind for
// a source that has gone.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"geocore/internal/store"
)

const ns = "geocore"

// Metrics owns a private registry (not the global default), so tests and
// multiple instances never collide.
type Metrics struct {
	reg *prometheus.Registry

	pollDuration *prometheus.HistogramVec
	polls        *prometheus.CounterVec
	inflight     prometheus.Gauge
	httpDuration *prometheus.HistogramVec
	httpRequests *prometheus.CounterVec
}

// New builds the registry with Go runtime and process collectors.
func New() *Metrics {
	m := &Metrics{reg: prometheus.NewRegistry()}
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m.pollDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "poll_duration_seconds",
		Help:    "Duration of one poll of an upstream source, retries included.",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120},
	}, []string{"source", "outcome"})
	m.polls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "polls_total",
		Help: "Polls by source and outcome (ok, error, throttled).",
	}, []string{"source", "outcome"})
	m.inflight = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: ns, Name: "upstream_inflight",
		Help: "Upstream requests running now (bounded by the poller).",
	})
	m.httpDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "http_request_duration_seconds",
		Help:    "HTTP request latency by route pattern.",
		Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1, 5},
	}, []string{"route"})
	m.httpRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "http_requests_total",
		Help: "HTTP requests by route pattern and status code.",
	}, []string{"route", "code"})

	m.reg.MustRegister(m.pollDuration, m.polls, m.inflight, m.httpDuration, m.httpRequests)
	return m
}

// Registry is exposed for tests and for registering extra collectors.
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// Handler serves the exposition format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// ObservePoll implements feed.PollObserver.
func (m *Metrics) ObservePoll(source string, took time.Duration, _ int, err error, throttled bool) {
	outcome := "ok"
	switch {
	case throttled:
		outcome = "throttled"
	case err != nil:
		outcome = "error"
	}
	m.pollDuration.WithLabelValues(source, outcome).Observe(took.Seconds())
	m.polls.WithLabelValues(source, outcome).Inc()
}

// InFlight implements feed.PollObserver.
func (m *Metrics) InFlight(delta int) { m.inflight.Add(float64(delta)) }

// Middleware records latency and status per chi route pattern. The pattern
// is read AFTER the request is served, when chi has matched it.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		start := time.Now()
		next.ServeHTTP(ww, r)

		route := "unmatched"
		if rc := chi.RouteContext(r.Context()); rc != nil {
			if p := rc.RoutePattern(); p != "" {
				route = p
			}
		}
		if route == "/events" {
			// A stream's duration is its lifetime, not a latency.
			m.httpRequests.WithLabelValues(route, strconv.Itoa(ww.Status())).Inc()
			return
		}
		m.httpDuration.WithLabelValues(route).Observe(time.Since(start).Seconds())
		m.httpRequests.WithLabelValues(route, strconv.Itoa(ww.Status())).Inc()
	})
}

// GaugeFunc registers a gauge read at scrape time.
func (m *Metrics) GaugeFunc(name, help string, f func() float64) {
	m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: ns, Name: name, Help: help}, f))
}

// CounterFunc registers a counter read at scrape time.
func (m *Metrics) CounterFunc(name, help string, f func() float64) {
	m.reg.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
		Namespace: ns, Name: name, Help: help}, f))
}

// WatchStore registers the feed-state collector.
func (m *Metrics) WatchStore(st *store.Store, intervals map[string]time.Duration) {
	m.reg.MustRegister(&storeCollector{st: st, intervals: intervals})
	m.CounterFunc("event_streams_lagged_total",
		"Change subscribers dropped for falling behind.",
		func() float64 { return float64(st.Changes().LaggedTotal()) })
}

// storeCollector reports feed state straight from the store at scrape time.
type storeCollector struct {
	st        *store.Store
	intervals map[string]time.Duration
}

var (
	descPoints = prometheus.NewDesc(ns+"_feed_points", "Points in the current snapshot.",
		[]string{"source"}, nil)
	descAge = prometheus.NewDesc(ns+"_feed_seconds_since_success",
		"Seconds since the last successful poll (absent before the first).",
		[]string{"source"}, nil)
	descHealth = prometheus.NewDesc(ns+"_feed_health",
		"1 for the source's current health state.", []string{"source", "state"}, nil)
	descByHealth = prometheus.NewDesc(ns+"_feeds",
		"Number of sources in each health state.", []string{"state"}, nil)
)

func (c *storeCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- descPoints
	ch <- descAge
	ch <- descHealth
	ch <- descByHealth
}

func (c *storeCollector) Collect(ch chan<- prometheus.Metric) {
	now := time.Now()
	counts := map[store.Health]int{}
	for src, snap := range c.st.All() {
		ch <- prometheus.MustNewConstMetric(descPoints, prometheus.GaugeValue, float64(snap.Count), src)
		if !snap.UpdatedAt.IsZero() {
			ch <- prometheus.MustNewConstMetric(descAge, prometheus.GaugeValue,
				now.Sub(snap.UpdatedAt).Seconds(), src)
		}
		h := store.HealthOf(snap, c.intervals[src], now)
		counts[h]++
		ch <- prometheus.MustNewConstMetric(descHealth, prometheus.GaugeValue, 1, src, string(h))
	}
	// A registered source that has not reported yet is not in the store at
	// all; it is warming, and it counts.
	snaps := c.st.All()
	for src := range c.intervals {
		if _, ok := snaps[src]; !ok {
			counts[store.HealthOf(store.Snapshot{}, c.intervals[src], now)]++
		}
	}
	for _, h := range store.AllHealth {
		ch <- prometheus.MustNewConstMetric(descByHealth, prometheus.GaugeValue, float64(counts[h]), string(h))
	}
}
