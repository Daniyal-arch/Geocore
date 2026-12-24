// Command server runs the live-feed API.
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"geocore/internal/feed"
	"geocore/internal/httpapi"
	"geocore/internal/metrics"
	"geocore/internal/store"
)

func main() {
	started := time.Now()
	// Before anything reads a key. Real environment variables still win.
	loadDotEnv(".env")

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
	reg.Add(feed.NewSatNOGS())    // amateur ground stations, 6 h (SatNOGS — who can hear a satellite, not just where one is)
	reg.Add(feed.NewVolcanoes())  // volcano catalogue, 24 h   (Smithsonian GVP, 1,214)

	// Round 3 — keyless, verified 2026-09-05.
	reg.Add(feed.NewWildfires())     // US wildfire incidents, 10 min (NIFC/WFIGS)
	reg.Add(feed.NewVolcanoAlerts()) // elevated volcanoes, 15 min    (joins GVP by vnum)
	reg.Add(feed.NewCableLandings()) // cable landing points, 24 h    (TeleGeography)
	reg.Add(feed.NewPowerPlants())   // power plants, 24 h            (WRI, >=500 MW + all nuclear)
	reg.Add(feed.NewAirports())      // large airports, 24 h          (OurAirports)
	// CIVIL AIRCRAFT: one layer, two implementations, only one registered.
	//
	// OpenSky returns ~11,500 aircraft in a SINGLE call and is plainly the right
	// shape of API for a globe — but its terms forbid operational and public use
	// without written permission, so it is opt-in via credentials rather than the
	// default. Without them, adsb.fi is tiled instead: eighty requests, ninety
	// seconds, and a licence that permits non-commercial use with attribution.
	//
	// Both answer to the name "adsb_civil", so the frontend never learns which
	// one produced the aircraft it is drawing.
	if sky := feed.NewOpenSky(os.Getenv("OPENSKY_CLIENT_ID"),
		os.Getenv("OPENSKY_CLIENT_SECRET"), log); sky != nil {
		log.Warn("using OpenSky for civil aircraft — its terms require WRITTEN " +
			"PERMISSION for operational or public use; see KEYS.md")
		reg.Add(sky)
		// OpenSky carries no navigation-integrity fields, so the interference
		// grid runs its own adsb.fi sweep — the only thing asking adsb.fi
		// when OpenSky is the civil layer.
		reg.Add(feed.NewGPSInterference(feed.NewADSBCivil())) // GPS jamming/spoofing, 10 min
	} else {
		reg.Add(feed.NewADSBCivil()) // civil aircraft, 5 min (adsb.fi, tiled)
		// Reads the grid the sweep above fills; no requests of its own.
		reg.Add(feed.NewGPSInterference(nil)) // GPS jamming/spoofing, 5 min
	}

	// --- keyed sources -------------------------------------------------------
	// Each returns nil without its credential, and Registry.Add ignores a nil
	// source. A missing key therefore removes one layer and changes nothing
	// else: the server starts, the other feeds poll, and no branch is needed
	// here to describe what is absent.
	reg.Add(feed.NewFIRMS(os.Getenv("FIRMS_MAP_KEY")))                                      // global active fires, 1 h
	reg.Add(feed.NewVessels(os.Getenv("AISSTREAM_API_KEY"), log))                           // AIS vessels, streamed
	reg.Add(feed.NewGFWGaps(os.Getenv("GFW_API_KEY")))                                      // vessels going dark, 6 h
	reg.Add(feed.NewGFWEncounters(os.Getenv("GFW_API_KEY")))                                // meetings at sea, 6 h
	reg.Add(feed.NewRadar(os.Getenv("CLOUDFLARE_API_TOKEN")))                               // internet outages, 15 min (Cloudflare Radar)
	reg.Add(feed.NewBGPHijacks(os.Getenv("CLOUDFLARE_API_TOKEN")))                          // BGP hijacks, 15 min (Cloudflare Radar)
	reg.Add(feed.NewSpaceTrack(os.Getenv("SPACETRACK_USER"), os.Getenv("SPACETRACK_PASS"))) // re-entries, 30 min
	reg.Add(feed.NewThreatFox(os.Getenv("THREATFOX_AUTH_KEY")))                             // malware C2 servers, 1 h (abuse.ch)
	reg.Add(feed.NewRansomware(os.Getenv("RANSOMWARE_LIVE_API_KEY")))                       // ransomware victims by country, 30 min
	reg.Add(feed.NewFRED(os.Getenv("FRED_API_KEY")))                                        // US macro gauges, 1 h (desk)
	reg.Add(feed.NewENTSOE(os.Getenv("ENTSOE_API_KEY")))                                    // European grid load and fuel mix, 15 min

	// --- cyber, keyless -------------------------------------------------------
	// Address lists, placed through the shared IP geocoder (ip-api, cached).
	reg.Add(feed.NewTor())      // Tor exit nodes, 1 h
	reg.Add(feed.NewSpamhaus()) // Spamhaus DROP netblocks, 6 h

	// --- economy: gauges, not points ------------------------------------------
	// Values with no place. Published as elements, drawn as a strip.
	reg.Add(feed.NewMarkets())    // indices, oil, gold, dollar, yields, BTC — 15 min
	reg.Add(feed.NewPolymarket()) // geopolitical odds, 15 min

	// --- news ------------------------------------------------------------------
	reg.Add(feed.NewGDELT())     // machine-coded conflict events from news, 15 min (six-hour window)
	reg.Add(feed.NewHeadlines()) // six world desks, as a strip — 10 min

	reg.Add(feed.NewAurora()) // aurora forecast, 5 min (NOAA SWPC OVATION)
	// The PeeringDB key is optional — without it the feed runs anonymously on a
	// tighter quota. See NewDatacenters.
	reg.Add(feed.NewDatacenters(os.Getenv("PEERINGDB_API_KEY"))) // datacenters, 24 h (PeeringDB)
	reg.Add(feed.NewDams())                                      // dams, weekly          (Wikidata, CC0)
	reg.Add(feed.NewConflict())                                  // armed conflict, 12 h (UCDP GED)
	reg.Add(feed.NewClimateTrace())                              // emissions, 24 h (Climate TRACE — per facility, five-year series)
	reg.Add(feed.NewMeteoalarm())                                // EU weather alerts, 15 min (Meteoalarm CAP, 38 countries)
	reg.Add(feed.NewNeptun())                                    // Ukraine air-raid alerts, 2 min (Neptun)
	reg.Add(feed.NewWHO())                                       // disease outbreaks, 1 h (WHO DON)
	reg.Add(feed.NewUNHCR())                                     // displaced people, 24 h (UNHCR, five-year series)
	reg.Add(feed.NewDisplacement(os.Getenv("IDMC_CLIENT_ID")))   // displacement events, 6 h (IDMC IDU, last 180 days; CC BY-NC-SA — non-commercial)
	reg.Add(feed.NewBuoys())                                     // sea conditions, 30 min (NOAA NDBC, 48 h wave series)
	reg.Add(feed.NewCameras())                                   // official traffic cameras, 5 min (LTA Singapore, Vegagerðin)
	reg.Add(feed.NewPorts())                                     // World Port Index, embedded (NGA, public domain)
	reg.Add(feed.NewTraffic(os.Getenv("TOMTOM_API_KEY")))        // traffic, on demand only

	// Round 9 — keyless, verified live 2026-09-17.
	reg.Add(feed.NewDeepState())    // Ukraine front line, 30 min (DeepStateMap — volunteer OSINT, points + outlines)
	reg.Add(feed.NewSpaceWeather()) // space weather gauges, 5 min (NOAA SWPC — Kp, solar wind, storm alerts; desk, no marks)
	reg.Add(feed.NewCensorship())   // internet censorship by country, 1 h (OONI, 7-day confirmed blocking + app reachability)
	reg.Add(feed.NewFeltReports())  // felt earthquakes, 5 min (EMSC testimonies — ranked by who felt it, not by magnitude)
	reg.Add(feed.NewBotnet())       // live botnet hosts, 1 h (URLhaus online payloads + Feodo C2)
	reg.Add(feed.NewTFR())          // US flight restrictions, 15 min (FAA; VIP rings reveal head-of-state movement)
	reg.Add(feed.NewWaterLevels())  // storm surge, 20 min (NOAA CO-OPS tide gauges — observed minus predicted)

	// Round 10 — the geopolitical expansion: dependence and state capacity.
	// Country-level, annual, off by default. Each is a distinct question.
	reg.Add(feed.NewFoodDependence())                         // cereal import dependence, 24 h (FAOSTAT bulk — the API is dead)
	reg.Add(feed.NewSovereignDebt())                          // external debt and service burden, 24 h (World Bank IDS — creditor shares)
	reg.Add(feed.NewQuarterlyDebt())                          // quarterly external debt + short-term share, 24 h (World Bank QEDS/SDDS — opt-in reporters)
	reg.Add(feed.NewStudentMobility())                        // inbound/outbound international students, 24 h (UNESCO UIS — soft power by headcount)
	reg.Add(feed.NewGovernance())                             // political stability + 5 governance indicators, 24 h (World Bank WGI)
	reg.Add(feed.NewEEZ())                                    // maritime zones and boundaries, 7 d (Marine Regions v12 — joint regimes and overlapping claims)
	reg.Add(feed.NewMineralConcentration())                   // critical-mineral production shares, 7 d (World Mining Data — who holds the cobalt)
	reg.Add(feed.NewRiverBasins())                            // major rivers with riparian states, 7 d (Natural Earth — riparians derived from geometry)
	reg.Add(feed.NewElectricityMix())                         // electricity mix + import dependence, 24 h (Ember yearly — ten-year fossil-share series)
	reg.Add(feed.NewIODA())                                   // internet outages by country AND region, 10 min (IODA / Georgia Tech — BGP, ping, telescope)
	reg.Add(feed.NewStateCapacity())                          // reserves in months of imports + inflation/remittances/military/pop growth, 24 h (World Bank WDI)
	reg.Add(feed.NewWaterStress())                            // basin water stress, 7 d (WRI Aqueduct via Resource Watch — High and Extremely High basins only)
	reg.Add(feed.NewWaterDependency())                        // freshwater withdrawal vs internal resources, 24 h (World Bank WDI — AQUASTAT's ratio was unreachable, documented on every point)
	reg.Add(feed.NewRIPEAtlas())                              // internet measurement probes, 5.5 h (RIPE Atlas — where independent visibility exists at all)
	reg.Add(feed.NewFoodInsecurity())                         // acute food insecurity by area, 6 h (FEWS NET/IPC — warms slowly; see foodinsecurity.go)
	reg.Add(feed.NewBorderCrossings())                        // land border checkpoints, 7 d (OpenStreetMap — 8,164 crossings worldwide)
	reg.Add(feed.NewChinaProjects())                          // Chinese overseas development finance, 7 d (AidData GCDF 3.0 — Beijing-to-project arcs, 52% at site)
	reg.Add(feed.NewArmsTransfers())                          // supplier→recipient arcs, 7 d (SIPRI Trade Register, last 10 delivery years — TIV, not dollars)
	reg.Add(feed.NewMigrantStock())                           // origin→destination corridors, 30 d (UN DESA migrant stock 2024 — stock, not flow)
	reg.Add(feed.NewDiplomacy())                              // diplomatic missions, 90 d (Lowy Global Diplomacy Index — capital-capital, one arc per post)
	reg.Add(feed.NewTradePartners())                          // top-5 trade partners per reporter, 7 d (IMF IMTS, ex-DOTS — export concentration)
	reg.Add(feed.NewConflictDyads())                          // state-vs-state armed conflict dyads, 24 h (UCDP Dyadic v26.1 — latest year per dyad)
	reg.Add(feed.NewFDIPositions())                           // top-5 FDI investors/destinations per reporter, 7 d (IMF DIP, formerly CDIS)
	reg.Add(feed.NewRemittances())                            // sender→receiver remittance corridors, 90 d (World Bank/KNOMAD matrix, frozen 2021 vintage)
	reg.Add(feed.NewUNVotes())                                // UNGA voting alignment, 30 d (Voeten dyad-year agreement scores — top-5/bottom-5 per state)
	reg.Add(feed.NewDonorProjects())                          // other donors' development finance, 7 d (OECD CRS — same sector legend as china_projects)
	reg.Add(feed.NewChokepoints())                            // maritime chokepoints, 6 h (IMF PortWatch — 28 straits/canals, daily transit + volume)
	reg.Add(feed.NewTradeByMode(os.Getenv("CENSUS_API_KEY"))) // US trade by air/sea mode, 30 d (Census Intl Trade API — US-only, keyed)
	reg.Add(feed.NewShippingLanes())                          // real sea shipping lanes, 7 d (Dijkstra over searoute-py's maritime network — Suez/Panama/Malacca)
	reg.Add(feed.NewRoadCorridors())                          // Asian Highway + European E-road network, 30 d (OSM route relations — the real land-trade-corridor answer)
	reg.Add(feed.NewGridInterconnectors())                    // cross-border electricity grid, 30 d (PyPSA-Eur open HV grid — 200 AC + 29 DC, real undersea/underground cables)
	reg.Add(feed.NewGasPipelines())                           // cross-border gas pipeline segments, 30 d (SciGRID_gas IGGIELGN — real digitized routes)
	reg.Add(feed.NewAlliances())                              // formal military alliances, 30 d (ATOP 5.1 dyads, 2018 — defense pacts drawn, all pacts counted)

	// The country table every relationship layer and /graph resolve through.
	// Kicked off here so the first profile request finds it loaded rather
	// than waiting a poll cycle.
	feed.SharedCountries(log)
	feed.SharedBoundaries(log)
	reg.Add(feed.NewTransboundaryBasins()) // transboundary river basins, 7 d (TFDD — riparians and treaties per basin)

	// Round 8 — keyless, verified live 2026-09-16.
	reg.Add(feed.NewTsunami())      // tsunami messages, 2 min  (NTWC + PTWC Atom, both basins)
	reg.Add(feed.NewStormReports()) // storm reports, 10 min    (NOAA SPC; US only, ground truth)
	reg.Add(feed.NewSigmets())      // aviation hazards, 10 min (AWC; US + international, areas)

	// The API advertises each feed's cadence so clients can stop re-fetching a
	// 24-hour catalogue every ten seconds.
	//
	// BUILT AFTER THE LAST Add, and that ordering is load-bearing. A source
	// registered below this loop is absent from the map, and a missing key
	// reads back as a zero Duration — which the API publishes as
	// `interval_seconds: 0`, telling clients there is no cadence to respect.
	// Dams are refreshed weekly; advertised as zero they would be re-fetched
	// continuously.
	intervals := make(map[string]time.Duration, len(reg.All()))
	for _, src := range reg.All() {
		intervals[src.Name()] = src.Interval()
	}

	// Sources that answer a REGION live rather than being filtered from the
	// store. Discovered by interface, so registering one is the only step.
	bboxLive := map[string]feed.BboxFetcher{}
	for _, src := range reg.All() {
		if bf, ok := src.(feed.BboxFetcher); ok {
			bboxLive[src.Name()] = bf
		}
	}

	m := metrics.New()
	poller := feed.NewPoller(reg, st, log).
		WithMaxInFlight(envInt("MAX_UPSTREAM_INFLIGHT", feed.DefaultMaxInFlight)).
		WithObserver(m)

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
		Addr: addr,
		Handler: httpapi.New(httpapi.Deps{
			Store:             st,
			Intervals:         intervals,
			BboxLive:          bboxLive,
			Places:            feed.NewPlaceSearch(),
			Metrics:           m,
			Registered:        len(reg.All()),
			StartedAt:         started,
			MaxStreams:        envInt("MAX_EVENT_STREAMS", 1000),
			UpstreamPerMinute: envInt("UPSTREAM_PER_MINUTE", 30),
		}),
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
