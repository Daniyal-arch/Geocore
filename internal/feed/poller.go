package feed

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Store is what the poller needs from a store — nothing more.
//
// GO CONCEPT: accept interfaces, return structs
// Defining this HERE rather than importing the store package breaks an import
// cycle: store already imports feed (for Point), so feed importing store would
// be circular and Go refuses to compile it.
//
// Because Go interfaces are implicit, *store.Store satisfies this automatically
// without knowing it exists. The dependency now points one way only:
//
//	store -> feed        (store uses feed.Point)
//	feed  -> (nothing)   (feed defines what it needs)
//
// This is the standard Go answer to a cycle, and it also makes the poller
// trivially testable with a fake store.
type Store interface {
	Set(source string, points []Point)
	SetErr(source string, err error)
	SetRoutes(source string, routes []Route)
	SetElements(source string, raw json.RawMessage)
}

// Poller runs every source on its own schedule, forever, in the background.
//
// GO CONCEPT: goroutines
// `go f()` runs f concurrently. A goroutine costs ~2 KB of stack and is scheduled
// by the Go runtime across OS threads. Running 30 pollers is completely routine —
// this is the concurrency model that makes Go a good fit for fan-out polling.
type Poller struct {
	registry *Registry
	store    Store
	log      *slog.Logger

	// inflight bounds how many upstream requests run at once across ALL
	// sources. The start-up stagger spreads the first polls; this bounds
	// every poll after it too, so ~95 sources whose intervals happen to line
	// up can never saturate the uplink and time each other out.
	inflight chan struct{}
	observer PollObserver
	stagger  time.Duration // gap between first polls; initialStagger outside tests
}

// PollObserver receives the outcome of every poll (metrics, tests). It lives
// here as an interface so this package never imports a metrics library.
type PollObserver interface {
	ObservePoll(source string, took time.Duration, points int, err error, throttled bool)
	// InFlight reports a change in the number of upstream requests running.
	InFlight(delta int)
}

// DefaultMaxInFlight is the upstream concurrency bound when none is set.
const DefaultMaxInFlight = 16

func NewPoller(r *Registry, s Store, log *slog.Logger) *Poller {
	return &Poller{registry: r, store: s, log: log,
		inflight: make(chan struct{}, DefaultMaxInFlight), stagger: initialStagger}
}

// WithMaxInFlight sets the upstream concurrency bound (n < 1 keeps the default).
func (p *Poller) WithMaxInFlight(n int) *Poller {
	if n >= 1 {
		p.inflight = make(chan struct{}, n)
	}
	return p
}

// WithObserver attaches a PollObserver.
func (p *Poller) WithObserver(o PollObserver) *Poller {
	p.observer = o
	return p
}

// acquire takes an upstream slot, or gives up when ctx ends.
func (p *Poller) acquire(ctx context.Context) bool {
	select {
	case p.inflight <- struct{}{}:
		if p.observer != nil {
			p.observer.InFlight(1)
		}
		return true
	case <-ctx.Done():
		return false
	}
}

func (p *Poller) release() {
	<-p.inflight
	if p.observer != nil {
		p.observer.InFlight(-1)
	}
}

// Run starts one goroutine per source and blocks until ctx is cancelled.
//
// GO CONCEPT: WaitGroup
// A counter for "work still in flight". Add(1) before starting, Done() when
// finished, Wait() blocks until the count hits zero. It is how you shut down
// cleanly instead of killing goroutines mid-request.
func (p *Poller) Run(ctx context.Context) {
	var wg sync.WaitGroup

	// STREAMING SOURCES START FIRST, and with the ROOT context.
	//
	// A source implementing Starter owns a long-lived connection — a WebSocket,
	// typically — which cannot live inside Fetch, where the context dies after
	// thirty seconds. Starting them here also means their state is already
	// filling by the time the first snapshot poll runs.
	for _, src := range p.registry.All() {
		if st, ok := src.(Starter); ok {
			p.log.Info("starting stream", "source", src.Name())
			st.Start(ctx)
		}
	}

	for i, src := range p.registry.All() {
		wg.Add(1)

		// GO CONCEPT: the loop variable trap (and why it is gone)
		// Before Go 1.22, `src` was ONE variable reused each iteration, so every
		// goroutine saw the last source. The classic fix was `src := src`.
		// Go 1.22+ gives each iteration its own variable, so this is now safe.
		// You will still see `src := src` in older code and tutorials.
		go func() {
			defer wg.Done()
			p.runOne(ctx, src, i)
		}()
	}

	wg.Wait()
}

// runOne polls a single source until the context is cancelled.
//
// index is the source's position in the registry, used only to stagger the very
// first poll.
func (p *Poller) runOne(ctx context.Context, src Source, index int) {
	log := p.log.With("source", src.Name())

	// STAGGER THE FIRST POLL.
	//
	// Every source used to fetch the instant the process started. That was fine
	// with eight small JSON feeds and fell over the moment the registry included
	// two 12 MB CSV downloads: the whole set contended for the same connection
	// and half of them — USGS, EMSC, EONET, the wildfire service — blew their
	// deadlines and reported upstream failures that were entirely self-inflicted.
	//
	// Spreading the first poll a couple of seconds apart per source costs a few
	// seconds of cold start and removes the thundering herd completely. Later
	// polls spread themselves out naturally, because the intervals differ.
	select {
	case <-ctx.Done():
		return
	case <-time.After(time.Duration(index) * p.stagger):
	}

	// A TIMER, NOT A TICKER, because the wait after a failure is not the wait
	// after a success — see retryDelay. It also measures the next poll from the
	// END of the last one, so a fetch that runs longer than its own interval
	// cannot queue up behind itself.
	failures := 0

	for {
		// Poll before waiting, so the first one happens immediately rather than an
		// interval after boot — otherwise the map is empty for the first five
		// minutes, and for a full day on the 24-hour feeds.
		ok, askedFor := p.pollOnce(ctx, src, log)
		if ok {
			failures = 0
		} else {
			failures++
		}

		wait := src.Interval()
		switch {
		case askedFor > 0:
			// THE UPSTREAM SAID WHEN TO COME BACK. Obey it, and do not let the
			// backoff talk us into knocking sooner: every early attempt fails
			// for a reason we already knew and counts against the very quota we
			// are waiting on. Padded a little because their clock is not ours.
			wait = askedFor + throttlePad
			// Not a blind failure any more — it is a scheduled appointment — so
			// the backoff ladder resets rather than compounding on top of it.
			failures = 0
			log.Warn("throttled, waiting as instructed", "wait", wait.Round(time.Second))
		case failures > 0:
			wait = retryDelay(src.Interval(), failures)
			log.Debug("retrying early", "failures", failures, "wait", wait)
		}

		// GO CONCEPT: select
		// Waits on several channel operations and proceeds with whichever is
		// ready first. This is the idiomatic shutdown pattern: race the work
		// against ctx.Done() so cancellation is never ignored.
		select {
		case <-ctx.Done():
			log.Info("poller stopped")
			return
		case <-time.After(wait):
		}
	}
}

// retryDelay says how long to wait after a poll that failed.
//
// WHY THE THREE IN-POLL ATTEMPTS ARE NOT ENOUGH
// Those three tries span about nine seconds, which is the right shape for what
// they were written against: a dropped connection that succeeds on the next
// try. They do nothing for the failures that actually keep a layer dark — a
// rate limit, a short outage, a certificate renewal — because those last
// minutes, and the next attempt is then a whole interval away.
//
// THE COST IS THE INTERVAL, so this is invisible on a fast feed and severe on a
// slow one. PeeringDB answered 429 to the datacenter feed's first fetch after a
// restart — self-inflicted, three restarts in nine minutes each pulling the
// full 5,861-record file — and with a 24-hour interval that single 429 left the
// layer empty until the following afternoon. Dams poll weekly.
//
// So back off from a minute and double, and never exceed the source's own
// interval: a ten-second feed must not be SLOWED by a hiccup it would have
// healed from on the next tick anyway.
func retryDelay(interval time.Duration, failures int) time.Duration {
	// Past this the source is not blipping, it is down. Fall back to the normal
	// interval rather than asking a dead endpoint every fifteen minutes forever.
	if failures > retryGiveUp {
		return interval
	}
	d := retryFloor * time.Duration(1<<(failures-1))
	if d > retryCeiling {
		d = retryCeiling
	}
	if d > interval {
		d = interval
	}
	return d
}

// How hard one poll tries before recording a failure.
//
// WHY RETRY, AND WHY IT MATTERS MOST FOR THE SLOWEST FEEDS
// Upstreams blip. We have logged "unexpected EOF" and "TLS handshake timeout"
// from hosts that answer curl fine seconds later — a dropped connection, not a
// bad request. What that blip COSTS depends entirely on the poll interval: a
// 10-second feed heals itself on the next tick and nobody notices, but the
// launch schedule polls hourly, so one dropped connection left it empty for a
// full hour. It presented as a permanently dead layer, and it was really a
// single lost TCP connection with nothing to catch it.
//
// Three attempts over ~9 s turns that hour of emptiness into a hiccup, and costs
// nothing on the feeds that already work.
const (
	fetchAttempts = 3
	retryBackoff  = 3 * time.Second

	// Gap between each source's first fetch at startup. See runOne.
	initialStagger = 2 * time.Second

	// Backoff after a failed poll. See retryDelay. Six failures is roughly
	// forty-five minutes of trying before a source is left to its own interval.
	retryFloor   = 1 * time.Minute
	retryCeiling = 15 * time.Minute
	retryGiveUp  = 6

	// Added to a Retry-After before returning. Their clock is not ours, and
	// arriving one second early wastes the whole wait.
	throttlePad = 10 * time.Second
)

// pollOnce does one fetch and records the outcome.
//
// It reports whether the source's points were refreshed, and — when the
// upstream answered 429 with a Retry-After — how long it asked us to wait.
// runOne uses the pair to decide when to ask again.
func (p *Poller) pollOnce(ctx context.Context, src Source, log *slog.Logger) (bool, time.Duration) {
	// Give each fetch its own deadline. Without this, one slow upstream stalls
	// that feed's loop indefinitely — the ticker keeps firing but the goroutine
	// is stuck inside Fetch.
	// A per-source deadline. The CONTEXT deadline is what actually governs —
	// it overrides any timeout set on the http.Client, so a client configured
	// for 60 s still dies at 30 s if the context says so. That mismatch is
	// exactly what made GDACS look permanently broken.
	timeout := 30 * time.Second
	if t, ok := src.(Timeouter); ok {
		timeout = t.Timeout()
	}
	start := time.Now()

	var points []Point
	var err error

	// The REAL number, not the ceiling. A throttle breaks out after one, and a
	// log line claiming three sends the next reader looking for two failures
	// that never happened.
	tries := 0

	for attempt := 1; attempt <= fetchAttempts; attempt++ {
		tries = attempt
		if attempt > 1 {
			// Back off between tries, but never sleep through a shutdown.
			select {
			case <-ctx.Done():
				return false, 0
			case <-time.After(time.Duration(attempt-1) * retryBackoff):
			}
		}

		// A FRESH CONTEXT PER ATTEMPT. Reusing one would give the second try
		// whatever was left of the first try's deadline, which after a timeout
		// is nothing — the retry would fail instantly and look like a real
		// upstream failure.
		// The deadline starts once a slot is held, so time spent queueing for
		// the uplink never counts against the upstream's own budget.
		if !p.acquire(ctx) {
			return false, 0
		}
		fetchCtx, cancel := context.WithTimeout(ctx, timeout)
		points, err = src.Fetch(fetchCtx)
		cancel() // called here, NOT deferred: a defer inside a loop leaks timers
		p.release()

		if err == nil {
			break
		}
		// Shutting down is not an upstream failure; leave quietly.
		if ctx.Err() != nil {
			return false, 0
		}
		// A THROTTLE IS NOT A BLIP. The other two attempts are three and six
		// seconds away and the upstream has just said it will not answer for
		// the next hour; spending them is pure waste, and worse than waste if
		// the quota counts rejected requests.
		var t *Throttled
		if errors.As(err, &t) {
			break
		}
		log.Debug("fetch attempt failed", "attempt", attempt, "err", err)
	}

	elapsed := time.Since(start)

	if err != nil {
		// One feed failing must never take down the others. Record and carry on.
		log.Warn("fetch failed", "err", err, "took", elapsed, "attempts", tries)
		p.store.SetErr(src.Name(), err)

		var t *Throttled
		throttled := errors.As(err, &t)
		if p.observer != nil {
			p.observer.ObservePoll(src.Name(), elapsed, 0, err, throttled)
		}
		if throttled {
			return false, t.RetryAfter
		}
		return false, 0
	}
	if p.observer != nil {
		p.observer.ObservePoll(src.Name(), elapsed, len(points), nil, false)
	}

	p.store.Set(src.Name(), points)

	// A source that publishes a model as well as positions hands it over on the
	// same poll. Cheap: the source has already built it.
	if e, ok := src.(Elementer); ok {
		if raw := e.Elements(); len(raw) > 0 {
			p.store.SetElements(src.Name(), raw)
		}
	}

	// A source that also produces line geometry gets a second call, on the same
	// schedule. Its failure is logged but does NOT discard the points that just
	// succeeded — a cable map with landing points and no routes is degraded; one
	// with neither is broken.
	if r, ok := src.(Router); ok {
		if !p.acquire(ctx) {
			return false, 0
		}
		routeCtx, cancel := context.WithTimeout(ctx, timeout)
		routes, rerr := r.FetchRoutes(routeCtx)
		cancel()
		p.release()
		if rerr != nil {
			log.Warn("route fetch failed", "err", rerr)
		} else {
			p.store.SetRoutes(src.Name(), routes)
			log.Info("fetched", "points", len(points), "routes", len(routes), "took", elapsed)
			return true, 0
		}
	}

	log.Info("fetched", "points", len(points), "took", elapsed)
	return true, 0
}
