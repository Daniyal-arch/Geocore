// Command server runs the live-feed API.
//
// GO CONCEPT: cmd/ layout
// package main with func main() is an executable. Convention puts each binary
// under cmd/<name>/. Everything under internal/ can ONLY be imported by this
// module — the compiler enforces it, which keeps your API surface deliberate.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"geocore/internal/feed"
	"geocore/internal/httpapi"
	"geocore/internal/store"
)

func main() {
	// slog is the standard structured logger (Go 1.21+). JSON output so logs are
	// queryable once deployed; swap for TextHandler while developing locally.
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	addr := envOr("ADDR", ":8080")

	// --- wiring -------------------------------------------------------------
	// Dependencies are constructed here and passed down. No globals, no DI
	// framework, no magic — this explicitness is very deliberate in Go.
	st := store.New()

	// Every source registered here gets its own poller goroutine automatically.
	// All four below are keyless and were verified live on 2026-09-02.
	reg := feed.NewRegistry()
	reg.Add(feed.NewUSGS())  // earthquakes, 5 min
	reg.Add(feed.NewADSB())  // military aircraft, 15 s
	reg.Add(feed.NewGDACS()) // disaster alerts, 15 min
	reg.Add(feed.NewEONET()) // natural events, 30 min

	// Round 2 — all keyless, all endpoint-verified 2026-09-03 before coding.
	reg.Add(feed.NewLaunches())   // rocket launches, 1 h
	reg.Add(feed.NewCyclones())   // tropical cyclones, 30 min  (Atlantic/E-Pacific only)
	reg.Add(feed.NewNWSAlerts())  // US severe weather, 5 min   (US only)
	reg.Add(feed.NewSatellites()) // satellites, 10 s           (TLE cached 6 h, propagated locally)
	reg.Add(feed.NewEMSC())       // earthquakes, 5 min        (Euro-Med; complements USGS)
	reg.Add(feed.NewVolcanoes())  // volcano catalogue, 24 h   (Smithsonian GVP, 1,214)

	// Round 3 — keyless, verified 2026-09-05.
	reg.Add(feed.NewWildfires())     // US wildfire incidents, 10 min (NIFC/WFIGS)
	reg.Add(feed.NewVolcanoAlerts()) // elevated volcanoes, 15 min    (joins GVP by vnum)
	reg.Add(feed.NewCableLandings()) // cable landing points, 24 h    (TeleGeography)
	reg.Add(feed.NewPowerPlants())   // power plants, 24 h            (WRI, >=500 MW + all nuclear)
	reg.Add(feed.NewAirports())      // large airports, 24 h          (OurAirports)

	// The API advertises each feed's cadence so clients can stop re-fetching a
	// 24-hour catalogue every ten seconds.
	intervals := make(map[string]time.Duration, len(reg.All()))
	for _, src := range reg.All() {
		intervals[src.Name()] = src.Interval()
	}

	poller := feed.NewPoller(reg, st, log)

	// --- shutdown plumbing ---------------------------------------------------
	// GO CONCEPT: context cancellation
	// One root context. Cancelling it propagates to every goroutine holding it —
	// pollers stop, in-flight HTTP calls abort. Ctrl-C triggers it.
	ctx, stop := signal.NotifyContext(context.Background(),
		os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Pollers run in the background; main continues to serving.
	go poller.Run(ctx)

	srv := &http.Server{
		Addr:    addr,
		Handler: httpapi.New(st, intervals),
		// These timeouts are not optional in production. Without them a slow or
		// malicious client can hold connections open until the server runs out.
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
		if err := srv.ListenAndServe(); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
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

// envOr reads an environment variable with a fallback.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
