// Command server runs geocore in one of three roles.
//
//	ROLE=all     (default) poll and serve in one process, no Redis. The
//	             original design, and still the right one for one machine.
//	ROLE=poller  compete for leadership through Redis; while leading, poll
//	             every upstream and publish the store to Redis. Standbys wait.
//	ROLE=api     mirror the store from Redis and serve the API. Scale these
//	             with traffic; they never call a polled upstream.
//
// GO CONCEPT: cmd/ layout
// package main with func main() is an executable. Convention puts each binary
// under cmd/<name>/. Everything under internal/ can ONLY be imported by this
// module — the compiler enforces it, which keeps your API surface deliberate.
package main

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"geocore/internal/feed"
	"geocore/internal/httpapi"
	"geocore/internal/metrics"
	"geocore/internal/replica"
	"geocore/internal/store"
)

func main() {
	// `server healthcheck [ready]` probes /health (or /readyz) and exits 0
	// or 1. Images built on distroless have no curl, so the binary checks
	// itself. Docker's HEALTHCHECK is a liveness probe: readiness belongs to
	// the load balancer, which /readyz serves.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		path := "/health"
		if len(os.Args) > 2 && os.Args[2] == "ready" {
			path = "/readyz"
		}
		os.Exit(healthcheck(envOr("ADDR", ":8080"), path))
	}
	started := time.Now()
	// Before anything reads a key. Real environment variables still win.
	loadDotEnv(".env")

	// slog is the standard structured logger (Go 1.21+). JSON output so logs are
	// queryable once deployed; swap for TextHandler while developing locally.
	role := envOr("ROLE", "all")
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})).With("role", role)

	// --- shutdown plumbing ---------------------------------------------------
	// GO CONCEPT: context cancellation
	// One root context. Cancelling it propagates to every goroutine holding it —
	// pollers stop, in-flight HTTP calls abort. Ctrl-C triggers it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// --- wiring -------------------------------------------------------------
	// Dependencies are constructed here and passed down. No globals, no DI
	// framework, no magic — this explicitness is very deliberate in Go.
	st := store.New()
	reg := buildRegistry(log)
	m := metrics.New()

	// The API advertises each feed's cadence so clients can stop re-fetching a
	// 24-hour catalogue every ten seconds. Built after every Add: a source
	// registered later would read back as interval 0, "no cadence".
	intervals := make(map[string]time.Duration, len(reg.All()))
	// Sources that answer a REGION live rather than being filtered from the
	// store. Discovered by interface, so registering one is the only step.
	bboxLive := map[string]feed.BboxFetcher{}
	for _, src := range reg.All() {
		intervals[src.Name()] = src.Interval()
		if bf, ok := src.(feed.BboxFetcher); ok {
			bboxLive[src.Name()] = bf
		}
	}

	poller := func() *feed.Poller {
		return feed.NewPoller(reg, st, log).
			WithMaxInFlight(envInt("MAX_UPSTREAM_INFLIGHT", feed.DefaultMaxInFlight)).
			WithObserver(m)
	}
	apiDeps := httpapi.Deps{
		Store:             st,
		Intervals:         intervals,
		BboxLive:          bboxLive,
		Places:            feed.NewPlaceSearch(),
		Metrics:           m,
		Registered:        len(reg.All()),
		StartedAt:         started,
		MaxStreams:        envInt("MAX_EVENT_STREAMS", 1000),
		UpstreamPerMinute: envInt("UPSTREAM_PER_MINUTE", 30),
	}

	var handler http.Handler
	switch role {
	case "all":
		// Pollers run in the background; main continues to serving.
		go poller().Run(ctx)
		handler = withWeb(httpapi.New(apiDeps), os.Getenv("WEB_DIR"))

	case "poller":
		rdb := mustRedis(ctx, log)
		pub := replica.NewPublisher(rdb, st, log)
		lease := replica.NewLease(rdb, envDuration("LEADER_TTL", 15*time.Second))
		var leading atomicBool
		m.GaugeFunc("leader", "1 while this process holds the poller lease.",
			func() float64 { return leading.float() })
		m.CounterFunc("replica_published_total", "Parts written to Redis.",
			func() float64 { p, _ := pub.Stats(); return float64(p) })
		m.CounterFunc("replica_rejected_total", "Writes Redis refused as not newer (fencing).",
			func() float64 { _, r := pub.Stats(); return float64(r) })
		go func() {
			_ = replica.RunElection(ctx, lease, log, func(lctx context.Context, epoch uint64) {
				leading.set(true)
				defer leading.set(false)
				// Every version this term issues is above every earlier term's.
				st.SeedVersions(epoch << replica.EpochShift)
				done := make(chan struct{})
				go func() { poller().Run(lctx); close(done) }()
				pub.Run(lctx)
				<-done
			})
		}()
		handler = pollerMux(m, &leading)

	case "api":
		rdb := mustRedis(ctx, log)
		fol := replica.NewFollower(rdb, st, log, envDuration("RECONCILE_EVERY", 30*time.Second))
		go fol.Run(ctx)
		m.CounterFunc("replica_applied_total", "Parts applied from Redis.",
			func() float64 { n, _ := fol.Stats(); return float64(n) })
		m.GaugeFunc("replica_seconds_since_apply", "Seconds since a part was last applied from Redis.",
			func() float64 {
				_, last := fol.Stats()
				if last.IsZero() {
					return -1
				}
				return time.Since(last).Seconds()
			})
		apiDeps.ReadyCheck = fol.Synced
		handler = withWeb(httpapi.New(apiDeps), os.Getenv("WEB_DIR"))

	default:
		log.Error("unknown ROLE; use all, poller or api", "role", role)
		os.Exit(2)
	}

	serve(ctx, envOr("ADDR", ":8080"), handler, log)
}

// serve runs the HTTP server until ctx ends, then drains it.
func serve(ctx context.Context, addr string, h http.Handler, log *slog.Logger) {
	srv := &http.Server{
		Addr:    addr,
		Handler: h,
		// These timeouts are not optional in production. Without them a slow or
		// malicious client can hold connections open until the server runs out.
		// (The event stream clears its own write deadline; see httpapi/events.go.)
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Serve in its own goroutine so main can wait on the shutdown signal.
	go func() {
		log.Info("listening", "addr", addr)
		// ListenAndServe always returns a non-nil error. ErrServerClosed is the
		// normal, expected one after Shutdown — anything else is real.
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server failed", "err", err)
			os.Exit(1)
		}
	}()

	// Block here until Ctrl-C or SIGTERM.
	<-ctx.Done()
	log.Info("shutting down")

	// Graceful shutdown: stop accepting new connections, let in-flight requests
	// finish, give up after 10s. A fresh context is needed because ctx is already
	// cancelled — using it would abort immediately.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("forced shutdown", "err", err)
	}
	log.Info("stopped")
}

// mustRedis connects to REDIS_URL or exits: the poller and api roles have no
// meaning without it.
func mustRedis(ctx context.Context, log *slog.Logger) redis.UniversalClient {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		log.Error("REDIS_URL is required for this role")
		os.Exit(2)
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		log.Error("bad REDIS_URL", "err", err)
		os.Exit(2)
	}
	rdb := redis.NewClient(opt)
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rdb.Ping(pctx).Err(); err != nil {
		log.Error("redis unreachable", "err", err)
		os.Exit(1)
	}
	return rdb
}

// pollerMux is the poller role's small HTTP surface: liveness, readiness and
// metrics. It serves no feed data; the API replicas do.
func pollerMux(m *metrics.Metrics, leading *atomicBool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	// A standby is as ready as a leader: it is doing its job by waiting.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ready":true,"leader":` + strconv.FormatBool(leading.get()) + `}`))
	})
	mux.Handle("GET /metrics", m.Handler())
	return mux
}

// withWeb serves the built frontend from dir, with the API under /api. The
// browser then sees one origin, as it does behind the Vite dev proxy. Without
// a dir, the API is served at the root as before.
func withWeb(api http.Handler, dir string) http.Handler {
	if dir == "" {
		return api
	}
	files := http.FileServer(http.Dir(dir))
	mux := http.NewServeMux()
	mux.Handle("/api/", http.StripPrefix("/api", api))
	// Probes, metrics and the API docs stay at the root as well, so health
	// checks, scrapers and the docs page (which loads /openapi.* and
	// /schemas/ by absolute path) work whether or not a frontend is mounted.
	for _, p := range []string{"/health", "/readyz", "/metrics", "/docs",
		"/openapi.json", "/openapi.yaml", "/openapi-3.0.json", "/openapi-3.0.yaml", "/schemas/"} {
		mux.Handle(p, api)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Hashed assets can be cached for a year; index.html must not be,
		// or a deploy would leave browsers on the old asset names.
		// path.Clean on a rooted path drops any "..", so a request can never
		// leave dir.
		p := filepath.Join(dir, filepath.FromSlash(path.Clean("/"+r.URL.Path)))
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			if strings.HasPrefix(r.URL.Path, "/assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			files.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, filepath.Join(dir, "index.html"))
	})
	return mux
}

// healthcheck returns 0 when the local endpoint answers 200.
func healthcheck(addr, path string) int {
	host, port, ok := strings.Cut(addr, ":")
	if !ok {
		return 1
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + host + ":" + port + path)
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// envDuration reads a duration such as "15s" with a fallback.
func envDuration(key string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(key)); err == nil && d > 0 {
		return d
	}
	return def
}

// envInt reads an integer environment variable with a fallback.
func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

// envOr reads an environment variable with a fallback.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// loadDotEnv reads KEY=VALUE lines from a .env file into the process environment.
//
// Deliberately hand-rolled rather than pulling in a dependency: it is twenty
// lines, and a public repo should not acquire a module to parse an ini file.
//
// REAL ENVIRONMENT WINS OVER THE FILE. A value already exported — by a
// container runtime, a CI secret store, a systemd unit — is never overwritten by
// a stray .env left in the working directory. Getting this precedence backwards
// is how a developer laptop's key ends up used in production.
//
// A missing file is not an error. Deployments set real environment variables and
// have no .env at all.
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k == "" || os.Getenv(k) != "" {
			continue
		}
		_ = os.Setenv(k, v)
	}
}
