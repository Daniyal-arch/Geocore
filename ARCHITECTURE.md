# geocore: Architecture

geocore is a real-time intelligence globe. A Go service polls ~95 public upstreams
(aircraft, vessels, satellites, earthquakes, fires, storms, conflict, outages, emissions,
markets, news, and relationship layers such as trade, arms transfers and alliances). It keeps
the latest state of each one in memory and serves it to a CesiumJS globe.

```
Go 1.23 · chi + huma (generated OpenAPI 3.1) · CesiumJS · Vite + TypeScript
~95 registered sources · ~150,000 live points · no database · one binary
```

This document explains how it is built and why. The [README](README.md) covers running it,
and [FEEDS.md](FEEDS.md) covers every source and its quirks.

---

## 1. The core idea

**A user request never calls an upstream API.**

Every upstream is slow or rate-limited: OpenSky refreshes every ~60 s, FIRMS every ~3 h, and
PeeringDB answers HTTP 429 to a client that asks too often. The user-facing latency therefore
cannot depend on them. Background pollers write to an in-memory store on each source's own
schedule. HTTP handlers only read memory and answer in microseconds.

```mermaid
flowchart LR
    subgraph Upstreams["~95 upstreams"]
        U1["USGS, EMSC<br/>REST JSON"]
        U2["OpenSky, adsb.lol<br/>REST, OAuth2"]
        U3["AISStream<br/>WebSocket firehose"]
        U4["CelesTrak<br/>orbital elements"]
        U5["PeeringDB, Wikidata<br/>heavy, rate-limited"]
        U6["GDELT, UCDP, WHO,<br/>Cloudflare Radar, ..."]
    end

    subgraph Process["geocore process (one Go binary)"]
        direction LR
        subgraph Pollers["Poller: one goroutine per source"]
            P1["poll, retry, backoff,<br/>Retry-After"]
        end
        DC[("Disk cache<br/>cache/<br/>decode-before-write")]
        GEO["Geocoder + IP geo<br/>boundaries only, cached"]
        ST[("Store<br/>RWMutex + maps<br/>snapshots, trails,<br/>routes, elements")]
        GR["graph package<br/>country profile + what-if"]
        API["HTTP API<br/>chi + huma"]
    end

    WEB["Browser<br/>CesiumJS globe"]

    U1 & U2 & U6 --> P1
    U3 -->|socket kept open| P1
    U4 --> P1
    U5 --> DC --> P1
    P1 <--> GEO
    P1 -->|Set / SetErr / SetRoutes / SetElements| ST
    ST --> GR
    ST --> API
    GR --> API
    API -->|JSON, /openapi.json, /docs| WEB
```

With this design the choice of language matters in three places only, and they are the
reasons the backend is Go:

1. **Cold start** in milliseconds, which matters on scale-to-zero hosting.
2. **Concurrent fan-out**: ~95 pollers are ~95 goroutines at ~2 KB of stack each.
3. **Memory**: the whole live state fits in tens of MB. A comparable Python project documents
   a 4 GB cap and layers that go empty after an OOM restart.

The service moves points and JSON, not rasters, so leaving Python costs nothing here (no GDAL,
no Earth Engine). Python is kept for a planned archive service, where latency does not matter.

---

## 2. Package layout and dependency direction

```
cmd/server/main.go          wiring: config, registry (one reg.Add line per source), server, shutdown
internal/feed/              the source contract, poller, transport, disk cache, geocoders, sources
internal/store/             in-memory snapshots, trails, routes, elements
internal/graph/             relationship graph and country profiles
internal/httpapi/           chi router, huma operations, middleware
web/src/                    Cesium scene, symbols, panels, client-side orbit propagation
```

```mermaid
flowchart TB
    MAIN["cmd/server"] --> HTTPAPI["internal/httpapi"]
    MAIN --> FEED["internal/feed"]
    MAIN --> STORE["internal/store"]
    HTTPAPI --> STORE
    HTTPAPI --> GRAPHPKG["internal/graph"]
    HTTPAPI --> FEED
    GRAPHPKG --> STORE
    GRAPHPKG --> FEED
    STORE --> FEED
```

`feed` imports nothing from the project. The poller needs to write to a store, but `store`
already imports `feed` (for `feed.Point`), so a direct import would create a cycle. `feed`
therefore declares the small interface it needs:

```go
// internal/feed/poller.go
type Store interface {
    Set(source string, points []Point)
    SetErr(source string, err error)
    SetRoutes(source string, routes []Route)
    SetElements(source string, raw json.RawMessage)
}
```

`*store.Store` satisfies it implicitly. This is "accept interfaces, return structs": the
dependency points one way, and the poller can be tested with a fake store.

---

## 3. The source contract

Every upstream is one file in `internal/feed/` that implements a three-method interface:

```go
type Source interface {
    Name() string                                   // stable id, e.g. "usgs_quakes"
    Interval() time.Duration                        // how often upstream is worth asking
    Fetch(ctx context.Context) ([]Point, error)     // one snapshot
}
```

Extra capabilities are **optional interfaces**. The poller detects them with a type
assertion at run time, so a simple source carries no boilerplate:

| Interface | Method | Used for |
|---|---|---|
| `Timeouter` | `Timeout() time.Duration` | sources that need more than the default 30 s deadline |
| `Router` | `FetchRoutes(ctx)` | line geometry (submarine cables, shipping lanes, relationship arcs) |
| `Elementer` | `Elements() json.RawMessage` | a model instead of positions (orbital elements, gauges) |
| `Starter` | `Start(ctx)` | long-lived connections (WebSocket streams) |
| `BboxFetcher` | `FetchBbox(ctx, ...)` | on-demand sources bounded by the viewport (TomTom traffic) |

Adding a source is three steps: write `Fetch`, add one `reg.Add(...)` line in `main.go`, and
give it a symbol in `web/src/symbols.ts`. A missing API key makes the constructor return
`nil`, and the registry skips it, so a missing key removes exactly one layer and nothing else.
Keyed constructors return `Source`, not `*T`. A nil `*T` stored in an interface is a non-nil
interface, which would pass the check and panic later inside `Fetch`.

### Adapting a stream to a poll contract

AIS vessel positions arrive as a WebSocket firehose (hundreds of reports per minute). There
is nothing to poll. Rather than add stream support to the poller, the stream is **adapted to
the poller's contract** (`internal/feed/vessels.go`):

- `Start(ctx)` runs a goroutine that owns the socket for the life of the process and keeps a
  map of the latest position per vessel (MMSI).
- `Fetch` returns a snapshot of that map instantly.

To the poller, AIS is an ordinary source that happens to answer immediately. No polling code
changed. Streams are started first, with the root context, so the map is already filling when
the first poll runs.

---

## 4. The poller: reliability per source

`internal/feed/poller.go` runs one goroutine per source until the context is cancelled. Each
loop is built so that **one source failing never affects another**, and a failure costs as
little time with data missing as possible.

```mermaid
flowchart TB
    START(["process start"]) --> STAG["wait index x 2 s<br/>(no thundering herd)"]
    STAG --> TRY["attempt: fresh context.WithTimeout<br/>(30 s default, Timeouter overrides)"]
    TRY -->|data| OK["store.Set<br/>failures = 0"]
    TRY -->|"error, attempts < 3"| RETRY["sleep 3 s x attempt"] --> TRY
    TRY -->|"429 + Retry-After"| THR["store.SetErr<br/>failures = 0"]
    TRY -->|"3 attempts failed"| FAIL["store.SetErr<br/>keep last good points"]
    OK --> W1["wait Interval()"]
    THR --> W2["wait Retry-After + 10 s"]
    FAIL --> W3["wait 1 min x 2^(n-1)<br/>max 15 min, never above Interval()"]
    W1 & W2 & W3 --> TRY
```

Each detail has a reason, and most came from a real incident:

- **Staggered first poll** (2 s per source). Starting ~95 fetches at once, two of them 12 MB
  CSVs, made half the small feeds time out. Those failures were self-inflicted.
- **Poll first, then wait.** Otherwise a 24-hour feed is empty for a day after a restart.
- **A timer, not a ticker.** The next wait is measured from the end of the last poll, so a slow
  fetch cannot queue up behind itself. The wait also differs after a failure.
- **Three attempts per poll, each with a fresh `context.WithTimeout`.** If the context were
  reused, a retry after a timeout would inherit an expired deadline and fail instantly.
  `cancel()` is called in the loop, not deferred, because a defer in a loop leaks timers.
- **Throttles are not blips.** On HTTP 429 with `Retry-After`, the remaining attempts are
  skipped (they would count against the quota) and the loop waits exactly as told, plus 10 s
  for clock skew.
- **Exponential backoff between polls**: 1 min, doubling, capped at 15 min, and never longer
  than the source's own interval. A fast feed is never slowed by a hiccup. Without this, one
  failed poll of a daily feed meant an empty layer for 24 hours. After 6 failures the source
  goes back to its normal interval, so a dead endpoint is not hammered.
- **Partial success is kept.** If a `Router` source gets its points but its routes fail, the
  points are stored and the failure is logged.
- **Graceful shutdown**: every wait is a `select` on `ctx.Done()`, and a `sync.WaitGroup`
  waits for all pollers to stop.

### The shared HTTP transport

Two hidden deadlines have caused outages, and both had the same shape: an inner timeout that
nobody chose silently beat the outer one that was configured.

1. The poller's context deadline overrode longer `http.Client` timeouts. **Fix:** the
   `Timeouter` interface lets a source ask for more time.
2. `http.DefaultTransport` caps TLS handshakes at 10 s, whatever `Client.Timeout` says. One
   congested minute blanked three hourly layers for an hour. **Fix:** one shared
   `feedTransport` with explicit limits, and `feed.NewClient(timeout)` for every source.

All requests send an identifying `User-Agent`, and `feed.Redact` removes API keys from error
messages before they are logged or served.

---

## 5. The store

`internal/store` is a set of maps behind one `sync.RWMutex`. The workload is read-heavy (many
HTTP readers, one writer per source), so readers never block each other. Go maps are not safe
for concurrent use, so the mutex is required, not an optimisation.

| Map | Content |
|---|---|
| `data` | `Snapshot` per source: points, count, `updated_at`, last error |
| `trails` | recent position history per moving object |
| `routes` | line geometry per source, kept apart from points |
| `elements` | an opaque model per source (orbital elements); the store does not know what a satellite is |

### Silent failure detection

An error is the easy case. The dangerous case is an upstream that answers HTTP 200 with
nothing: FIRMS once served a CSV header and zero rows worldwide for days, which looks the same
as "no fires today". Every snapshot therefore records `LastData` (when the source last had
data) and `EmptyPolls` (empty polls in a row). `GET /feeds` publishes both, so the client can
tell a quiet feed from a broken one.

### Bounded trails

Trails make the globe look alive: aircraft and ships draw their last ~10 minutes of path.
Unbounded history is what makes replay expensive, so trails are a **fixed-size ring per
object** with hard limits:

| Constant | Value | Why |
|---|---|---|
| `maxTrail` | 40 positions | ~10 min at the 15 s ADS-B rate |
| `maxTracked` | 600 objects per feed | hard memory ceiling: 40 x 600 small structs |
| `trailDeadbandM` | 40 m | below this, AIS fixes are receiver noise |
| `trailTTL` | 15 min | objects that stop reporting disappear (no ghosts) |

`TrailPoint` is deliberately smaller than `feed.Point` (no labels, no properties), because it
is the struct that gets multiplied by 40. Trails do not survive a restart; that is an accepted
cost.

---

## 6. Disk cache for heavy sources

`internal/feed/diskcache.go` exists to protect upstreams, not to speed things up. Without it,
a 24-hour source downloads its whole file again on every process restart, which during
development looks like abuse. PeeringDB answered with HTTP 429 three restarts in a row.

Rules:

1. **A fresh cache skips the network entirely.** "Try the network, fall back to the cache"
   still sends the request that gets you throttled.
2. **A stale cache beats an empty layer.** A day-old list of datacenters is still true. Zero
   datacenters is false.
3. **Nothing is cached until it decodes.** Two upstreams truncate responses mid-record and
   still return HTTP 200. A truncated body on disk would fail to decode for its whole TTL
   while the cache looked healthy.
4. **Atomic writes**: write to a temp file, then `os.Rename`, so a crash never leaves a
   half-written cache file.

The geocoder and IP geolocation tables use the same disk persistence. Layers that need
geocoding fill over the first hour and are then instant across restarts.

---

## 7. The precision contract

**A coordinate is never invented.** Each point states how it was placed:

| The data carries | Where the mark goes | `precision` |
|---|---|---|
| coordinates | there | none |
| a region name | geocoded once against administrative boundaries only, cached | `region` / `province (approximate)` |
| a country | the country centroid | `country` |
| an IP address | its network's city (batched lookups) | `ip geolocation (city)` |
| nothing (an index, odds, a headline) | not on the globe; shown in a strip under its heading | none |

The geocoder rejects anything that is not a boundary or an administrative place. Its first
result for a coastal storm zone was a holiday apartment.

Machine-coded data is labelled and filtered hard. GDELT events are kept only at city
precision with several sources. GPS-interference cells (derived from ADS-B integrity fields)
count only cruising aircraft, with at least 30 reports per cell. The first grid put its worst
cell on Frankfurt airport, where aircraft were taxiing, not being jammed.

---

## 8. Relationship graph and what-if analysis

`internal/graph` turns relationship layers (trade partners, arms transfers, Chinese
projects, alliances, migrant corridors, ...) into a **country profile**. Those layers publish
their edges as two-point `Route`s so the globe can draw arcs. The graph package reads the same
routes back from the store, normalises them into `Edge{From, To, Value, Unit, Share}` and
answers: what does this country depend on, and what changes if one tie is cut?

```
GET /graph/DEU?exclude=CHN
```

- **The what-if is arithmetic, not a model.** Excluding a partner removes its edges. Share
  layers are re-normalised over the edges that remain, and count layers are recounted. This
  answers the first-order question ("which economies go from diversified to captive?") and
  claims nothing about second-order effects.
- **Known approximation, stated on every answer**: most layers publish a country's top-N
  partners. Re-normalising over the top N overstates the remaining shares. Each layer returns
  `coverage_pct` (how much of the total its edges cover), and the UI shows it beside every
  band that moves.
- **Performance**: a profile scans every relationship layer. A 45 s TTL cache keyed on the
  *resolved* ISO3 code plus the options ("Germany", "DE" and "DEU" share one entry) turns
  repeated clicks into a map lookup. Responses are capped at 50 edges per side, because a hub
  country can hold thousands and the heavy payload was the real cause of click lag.

---

## 9. HTTP API

`chi` provides the router. `huma` sits on top and generates the OpenAPI 3.1 schema, request
validation and the `/docs` UI from Go struct tags. The docs cannot drift from the code because
they are the code. The router stays a plain `http.Handler`, so the standard library still
applies.

| Endpoint | Purpose |
|---|---|
| `GET /health` | liveness |
| `GET /feeds` | every source: count, `interval_seconds`, last error, `last_data`, `empty_polls` |
| `GET /feeds/{source}` | latest snapshot |
| `GET /feeds/{source}/bbox` | viewport-filtered snapshot, or a live `BboxFetcher` call |
| `GET /feeds/{source}/routes` | line geometry |
| `GET /feeds/{source}/trails` | recent paths |
| `GET /feeds/{source}/elements` | model data (orbital elements, gauges) |
| `GET /graph`, `GET /graph/{iso3}` | relationship sources; country profile with `exclude` / `close` |
| `GET /countries`, `/countries/boundaries`, `/countries/{iso3}/boundary` | country table and outlines |
| `GET /search` | place search (Nominatim, behind a shared rate limit) |
| `GET /overlays` | static overlay layers |

Middleware: `RequestID`, `RealIP`, `Recoverer` (a panic becomes a 500, not a dead process),
`Timeout(15s)`, and CORS for `GET` only. The `http.Server` sets `ReadHeaderTimeout` (slowloris
protection) and `WriteTimeout`. `signal.NotifyContext` drives graceful shutdown: the server
drains, and the pollers stop through the same context.

`interval_seconds` is part of the API on purpose. Only the server knows that aircraft refresh
every 15 s and a catalogue every 24 h, so clients do not have to guess how often to poll.

---

## 10. Frontend

Vite + TypeScript + **CesiumJS** (no Cesium Ion token, so nothing depends on a paid service).

```mermaid
flowchart LR
    API["Go API"] -->|"GET /feeds: interval_seconds"| LOOP["refresh loop (main.ts)<br/>per-feed cadence,<br/>single-flight promise"]
    LOOP --> SYM["symbols.ts<br/>group, icon, colour,<br/>size, range tier"]
    SYM --> SCENE["scene.ts"]
    API -->|"elements every 6 h"| ORB["orbits.ts<br/>Keplerian propagation<br/>4 updates per second"]
    ORB --> SCENE
    SCENE --> BB["BillboardCollection<br/>icons, instanced"]
    SCENE --> PP["PointPrimitiveCollection"]
    SCENE --> PL["PolylineCollection<br/>cables, orbits, arcs"]
```

Decisions and the reasons for them:

- **Cesium over deck.gl.** deck.gl was tried first. Its `_GlobeView` is experimental and
  `IconLayer` does not render on it (deck.gl issue #9554). Six different icon-atlas approaches
  drew nothing. Cesium's `BillboardCollection` draws thousands of textured markers with WebGL
  instancing.
- **Satellites are propagated in the browser.** Positions for 12,000 satellites are 3.2 MB and
  stale ten seconds later, which is ~19 MB a minute of downloads. Orbital elements change
  only when CelesTrak revises them (every ~6 h). The server publishes elements, and
  `orbits.ts` (a port of the Go propagator) moves every object in place 4 times a second.
  The trade-off is two implementations of one model to keep in step.
- **Texture atlas keyed by image id**: `billboard.setImage(id, canvas)`, never
  `add({image: canvas})`. Without an id, Cesium creates a new atlas entry per marker, so twelve
  icons would be uploaded once per marker.
- **Level of detail**: every layer has a `rangeFor` tier applied as a
  `DistanceDisplayCondition`, so dense layers thin out at globe zoom. Sizes are in pixels, not
  metres.
- **Occlusion**: `depthTestAgainstTerrain = true`, or markers on the far side of the planet
  show through it.
- **Per-feed refresh**: the client reads `interval_seconds` and re-fetches each layer no
  faster than its source changes. `refresh()` is single-flight, so overlapping timers share
  one request.
- **Silent failures made visible**: at start-up every icon is rasterised and its opaque
  pixels are counted. A blank icon is named in the status bar, because a blank texture and an
  empty feed look the same on screen.

---

## 11. Testing

- **52 `_test.go` files, ~125 tests.** About 70 are offline unit tests (parsers, backoff,
  geometry, graph re-normalisation and coverage). About 55 are **live contract tests** that
  call the real upstream and check its schema. They are skipped unless `GEOCORE_LIVE=1`, so the
  default `go test ./...` is fast and deterministic. Live tests matter here because every
  source has set at least one trap: a nullable coordinate, a number sent as a string,
  longitude first, a unit in another field.
- **Browser smoke tests** (`web/tests/*_smoke.py`, Playwright + Chromium) load the globe and
  the workspace, check projections, and take screenshots.

---

## 12. Failure modes and how each is handled

| Failure | Handling |
|---|---|
| Upstream down | last good snapshot kept; `error` published; backoff 1 → 15 min |
| Upstream 429 with `Retry-After` | wait exactly as told + 10 s; no wasted retries |
| HTTP 200 with an empty body | `empty_polls` and `last_data` published |
| Truncated HTTP 200 | decode before caching; bad bodies never reach disk |
| Slow TLS handshake | shared transport with explicit limits |
| Process restart | disk cache for heavy sources and geocodes; staggered start |
| Panic in a handler | `Recoverer` returns 500; the process lives |
| Missing API key | that one layer is absent; nothing else changes |
| Slow client | `ReadHeaderTimeout`, `WriteTimeout`, 15 s handler timeout |

---

## 13. Design decisions and trade-offs

| Decision | Alternative | Why | Cost accepted |
|---|---|---|---|
| Background polling into memory | Proxy upstream per request | latency independent of upstreams; upstream load independent of users | data is as fresh as the poll interval |
| No database | PostgreSQL / Redis | the state is "latest snapshot", which fits in RAM | no history beyond trails; state lost on restart |
| Go | Python (FastAPI) | cold start, goroutine fan-out, memory | Python stays for the future archive service |
| chi + huma | Gin, Fiber | stdlib `http.Handler`; generated OpenAPI | slightly more ceremony per route |
| Optional interfaces | One large interface | simple sources stay three methods | type assertions in the poller |
| Stream adapted to poll contract | Stream support in the poller | zero changes to the poll machinery | snapshot granularity for AIS |
| Client-side orbit propagation | Server positions | 19 MB/min down to one small file every 6 h | two propagator implementations |
| Cesium | deck.gl globe | icons render; instanced billboards | heavier library (loaded as an external script) |
| Bounded ring-buffer trails | Full history | hard memory ceiling | 10 minutes of history only |

---

## 14. Scaling and next steps

- **Horizontal scaling.** Each replica would poll every upstream, which multiplies the load on
  volunteer-run services. The fix is to split the process into one poller (or a leader chosen
  by a lease) that writes snapshots to a shared store (Redis, or object storage with ETags),
  and stateless API replicas that read it.
- **Push to clients.** Clients poll at the feed cadence today. Server-Sent Events per layer
  would cut requests and latency for the 15 s feeds.
- **Conditional responses.** An `ETag` per snapshot (`updated_at` plus count) would let clients
  revalidate with `304 Not Modified`.
- **Auth.** CORS is `*` because everything is public and read-only. An explicit origin
  allow-list is needed as soon as auth or cookies appear.
- **Roadmap**: (3) an archive service for historical and raster questions ("what did this area
  look like in 2010?", drawn-polygon statistics), then (4) an AI agent over both.
