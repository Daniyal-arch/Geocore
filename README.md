# geocore

**A real-time intelligence globe.** Sixty-seven sources — aircraft, ships, satellites,
earthquakes, tsunami warnings, fires, storms, aviation hazards, conflict, outages,
emissions, markets, news — plus the dependence layers behind them: sovereign debt,
food and electricity imports, mineral chokepoints, maritime claims, shared rivers,
governance — on one CesiumJS globe, served by a Go backend that polls upstream in the background and
answers every request from memory.

Built for decisions, not decoration: every layer is a signal someone acts on, every
mark states how precisely it is placed, and anything with a time series shows it.

```
Go 1.23+  ·  CesiumJS  ·  Vite/TypeScript  ·  ~95 sources  ·  ~150,000 live points  ·  SSE  ·  no database
```

---

## Run it

Needs Go 1.23 or newer and Node 18 or newer.

```bash
cp .env.example .env         # add keys as you obtain them; a missing key just removes its layer
go run ./cmd/server          # API on :8080, docs at /docs
cd web && npm install && npm run dev    # globe on :5173, proxies /api to :8080
```

Feeds poll once at start, staggered a couple of seconds apart; the globe fills over the
first minute. Layers that need geocoding (EU weather alerts, Ukraine alerts) fill over
the first hour and are then instant — the tables persist in `cache/`.

```bash
curl localhost:8080/health
curl localhost:8080/feeds                          # every source, count, cadence, last error
curl localhost:8080/feeds/usgs_quakes
curl localhost:8080/feeds/markets/elements         # a strip's gauges
curl 'localhost:8080/feeds/emissions/bbox?min_lon=-10&min_lat=35&max_lon=30&max_lat=60'
curl -N localhost:8080/events                      # live change stream (Server-Sent Events)
curl localhost:8080/readyz                         # readiness; /metrics for Prometheus
```

### Scaled out

The same binary runs as one leader-elected poller and any number of API replicas, with Redis
between them (`ROLE=poller`, `ROLE=api`). To run the whole topology on one machine (Redis, two
pollers, two API replicas, nginx):

```bash
docker compose -f deploy/docker-compose.yml up --build    # globe on :8080
```

Kill the leading poller and the standby takes over within the lease TTL while the API replicas
keep serving. See [ARCHITECTURE.md](ARCHITECTURE.md) sections 2 and 10.

---

## What is on the globe

Layers sit under ten headings in the panel. Each heading folds, and has an all/none
switch. Defaults show what is *happening*; standing infrastructure is a click away.

| Heading | Layers |
|---|---|
| **Hazards & weather** | USGS + EMSC earthquakes · volcanoes and USGS alerts · tropical cyclones · US weather alerts · **EU weather alerts** (38 met services) · NIFC wildfires · NASA FIRMS fires · GDACS · EONET · **aurora forecast** |
| **Conflict & security** | UCDP armed conflict · **GPS interference** (derived from ADS-B integrity) · **Ukraine air-raid alerts** |
| **Health & humanitarian** | **WHO disease outbreaks** · **UNHCR displacement** (five-year series) |
| **Air** | civil aircraft (OpenSky or adsb.fi) · military aircraft |
| **Sea** | AIS vessels · vessels gone dark · encounters at sea (Global Fishing Watch) · **buoys** with 48 h wave series · **ports** (World Port Index) |
| **Space** | 12,000 satellites propagated in the browser from orbital elements, with orbit paths · launch pads |
| **Infrastructure** | submarine cables and landings · datacenters (PeeringDB) · power plants · dams · airports · **emissions** (Climate TRACE, five-year series) · **internet outages** (Cloudflare Radar, with each country's traffic curve) · **official traffic cameras** · traffic (TomTom, on demand) |
| **Cyber** | **Tor exit nodes** · **Spamhaus DROP netblocks** · **BGP hijacks** |
| **Economy** | **markets strip** (S&P, VIX, Brent, gold, DXY, 10-yr, BTC) · **geopolitical odds** (Polymarket) |
| **News & social** | **GDELT events** at city precision · **headlines** from ten desks |

Bold entries were verified, built and pushed in the last two days; the tracker
([FEEDS.md](FEEDS.md)) records every source, its cadence, its live count and the trap
each one set. [KEYS_TODO.md](KEYS_TODO.md) lists what a free key would add.

---

## Three rules the layers follow

**1. A coordinate is never invented.** Data arrives with a place, a name, a country, an
IP, or nothing — and each is handled differently, and says so on the point:

| The data carries | Where the mark goes | `precision` on the point |
|---|---|---|
| coordinates | there | — |
| a region name (*Abruzzo*, *Бахмутський район*) | geocoded once against administrative boundaries only, cached forever | `region` / `province (approximate)` |
| a country | the country's centroid | `country` |
| an IP address | its network's city | `ip geolocation (city)` |
| nothing (an index, odds, a headline) | **not on the globe** — a strip under the heading | — |

The geocoder rejects anything that is not a boundary or an administrative place; its first
hit for a coastal storm zone was a holiday apartment, which would otherwise have become a
weather warning on a guesthouse.

**2. A time series is a contract, not a feature.** Any point carrying `series` gets a
period selector in its panel — pick 2022 on emissions and the globe redraws *as* 2022 —
and the whole series as bars in the tooltip. Any gauge with one shows a week of bars in
the strip. A point with no value for the chosen period draws small rather than borrowing
another year's.

**3. Machine-coded means labelled.** GDELT events and GPS-interference cells are
inferred, not observed. Both say so on every point, and both are filtered hard before
drawing: GDELT to city precision and conflict classes with several sources; GPS
interference to cruising aircraft only, with thirty reports per cell — the first grid put
its worst cell on Frankfurt airport, which was taxiing, not jamming.

---

## Architecture

The full design is in [ARCHITECTURE.md](ARCHITECTURE.md): the poller and store, versioned
snapshots with ETags, the SSE change stream, upstream protection, scale-out with a Redis
lease and epoch fencing, operations and trade-offs. Individual decisions are recorded in
[docs/adr/](docs/adr/).

```
   ┌── poller goroutine (USGS, 5 min) ─────┐
   ├── poller goroutine (GDELT, 15 min) ───┤──▶  Store (RWMutex + map)  ──▶  HTTP handlers
   ├── poller goroutine (AIS, streamed) ───┤          in memory              read memory
   └── poller goroutine (…67 sources) ─────┘                                (microseconds)
```

A user request never triggers an upstream call. One feed failing never affects another;
a failed poll keeps the last good data. A source that fails backs off from a minute and
doubles, never beyond its own interval; a source whose upstream sends `Retry-After` waits
exactly that long. Heavy, slow-changing downloads are cached on disk across restarts and
nothing is cached until it decodes — two upstreams truncate responses mid-record and call
it 200.

The API is generated from the Go types by `huma` on top of `chi`: `/docs` is Stoplight
Elements, `/openapi.json` is real, neither is hand-written. The router is a plain
`http.Handler`, so the standard library still applies everywhere.

**Satellites are the exception to "positions from the server".** 12,000 objects moving
at 7.5 km/s would be 3.2 MB every ten seconds. Instead the server publishes orbital
elements every six hours and the browser propagates positions itself, advancing them in
place four times a second. Gauges use the same path: a model, not positions.

### Layout

```
cmd/server/main.go        wiring — every source is one reg.Add line
internal/feed/
  feed.go                 Point, Source, the optional interfaces (Router, Elementer, BboxFetcher…)
  poller.go               one goroutine per source; backoff; Retry-After
  diskcache.go            cache-through with decode-before-write; Throttled errors
  geocoder.go             names → coordinates, boundaries only, on disk
  ipgeo.go                IPs → cities, batched, on disk
  gauges.go               values with no place
  <source>.go             one file per upstream, ~36 of them
  data/                   embedded static data (World Port Index, public domain)
internal/store            versioned in-memory snapshots, change broker, health, replication
internal/httpapi          chi + huma routes, encode cache (ETag/304), SSE stream, rate limits
internal/metrics          Prometheus metrics
internal/replica          Redis lease, epochs, publisher and follower (scaled-out roles)
web/src/
  main.ts                 panel, groups, strips, tooltip, refresh loop
  scene.ts                Cesium: billboards, points, polylines, orbits, occlusion
  symbols.ts              icon, colour, group, range tier and size rule per layer
  orbits.ts               Keplerian propagation, a port of the Go version
  billboards.ts           Lucide icons rasterised once per icon+colour
```

---

## Adding a source

1. Hit the endpoint with a real request first. Look at the actual field names — every
   source here has set at least one trap (a nullable coordinate, a number as a string,
   longitude first, a unit in another field).
2. Copy the closest `internal/feed/<source>.go`. Implement `Name()`, `Interval()`,
   `Fetch(ctx)`. Return `Source`, not `*T`, if the constructor can return nil.
3. Register it: one line in `cmd/server/main.go`.
4. Give it a symbol in `web/src/symbols.ts`: group, icon, colour, and a `rangeFor` tier
   so it thins sensibly at globe view.
5. State the precision on every point.

Respect the upstream's cadence. Several of these are volunteer-run.

---

## Credentials

Nothing is bundled and nothing can be, in a public repo. `.env` is gitignored; read
[KEYS.md](KEYS.md) for what is held and [KEYS_TODO.md](KEYS_TODO.md) for what to obtain,
one key at a time. A missing key removes exactly one layer and changes nothing else.

---

## Contributors

- **Daniyal** — [Daniyal-arch](https://github.com/Daniyal-arch) — author and maintainer
- **Claude** (Anthropic) — pair-built the backend, the Cesium renderer, the feed
  sources and the tracker, in [Claude Code](https://claude.com/claude-code)

Data credits belong to the upstreams named on every layer, and are listed per source in
[FEEDS.md](FEEDS.md). Icons are [Lucide](https://lucide.dev), ISC.
