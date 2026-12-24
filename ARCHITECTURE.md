# geocore: Architecture

geocore is a real-time intelligence globe. A Go service polls ~95 public upstreams
(aircraft, vessels, satellites, earthquakes, fires, storms, conflict, outages, emissions,
markets, news, and relationship layers such as trade, arms transfers and alliances). It keeps
the latest state of each one in memory, serves it to a CesiumJS globe, and pushes changes to
open browsers. The same binary runs as one process, or scaled out as one leader-elected poller
and any number of API replicas behind a load balancer.

```
Go 1.23 · chi + huma (generated OpenAPI 3.1) · Server-Sent Events · Prometheus
Redis (only when scaled out) · CesiumJS · Vite + TypeScript · Docker, nginx, GitHub Actions
~95 registered sources · ~150,000 live points · no database
```

This document explains how it is built and why. The [README](README.md) covers running it,
[FEEDS.md](FEEDS.md) covers every source and its quirks, and [docs/adr/](docs/adr/) records the
main design decisions one by one.

| Measured on a live run | |
|---|---|
| Conditional GET of an unchanged feed | `304`, 0 bytes of body |
| `usgs_quakes` snapshot, plain vs gzip (encoded once per version) | 58 KB vs 11 KB |
| Leader failover (lease TTL 3 s, leader killed with no release) | standby leading about 1 s after the lease expired; API replicas kept serving |

---

## 1. The core idea

**A user request never calls a polled upstream.**

Every upstream is slow or rate-limited: OpenSky refreshes every ~60 s, FIRMS every ~3 h, and
PeeringDB answers HTTP 429 to a client that asks too often. The user-facing latency therefore
cannot depend on them. Background pollers write to an in-memory store on each source's own
schedule. HTTP handlers only read memory and answer in microseconds. Two endpoints are the
deliberate exception (place search and live traffic boxes), and section 9 describes how they
are protected.

Three further rules shape version 2 of the design:

1. **Everything that changes has a version.** One store-wide sequence numbers every change.
   The version is the ETag, the SSE event id and the replication watermark, so caching,
   pushing and replicating all speak the same language.
2. **Bytes are produced once per version.** A snapshot is JSON-encoded and gzipped on its
   first read after a change, then served from memory to every client until the next change.
3. **State, not logs.** Clients, streams and replicas resynchronise by comparing versions with
   the current state. There is no event log to keep, replay or lose.

```mermaid
flowchart LR
    subgraph Upstreams["~95 upstreams"]
        U1["REST JSON / CSV<br/>USGS, GDELT, WHO, ..."]
        U3["AISStream<br/>WebSocket firehose"]
        U5["PeeringDB, Wikidata<br/>heavy, rate-limited"]
    end

    subgraph Process["geocore (one Go binary)"]
        direction LR
        POLL["Poller<br/>goroutine per source,<br/>global in-flight bound,<br/>retry, backoff, Retry-After"]
        DC[("Disk cache<br/>decode before write")]
        ST[("Store<br/>versioned snapshots,<br/>routes, elements, trails")]
        BR["Change broker<br/>non-blocking fan-out"]
        ENC["Encode cache<br/>JSON + gzip per version"]
        API["HTTP API<br/>chi + huma<br/>ETag / 304"]
        SSE["/events<br/>Server-Sent Events"]
        MET["/metrics, /readyz"]
    end

    WEB["Browser<br/>CesiumJS globe"]

    U1 --> POLL
    U3 -->|socket kept open| POLL
    U5 --> DC --> POLL
    POLL -->|"Set, SetErr, SetRoutes, SetElements"| ST
    ST --> BR --> SSE
    ST --> ENC --> API
    ST --> MET
    API -->|"conditional GET"| WEB
    SSE -->|"change: source, kind, version"| WEB
```

With this design the choice of language matters in three places only, and they are the
reasons the backend is Go:

1. **Cold start** in milliseconds, which matters on scale-to-zero hosting.
2. **Concurrent fan-out**: ~95 pollers and thousands of open event streams are goroutines at
   ~2 KB of stack each.
3. **Memory**: the whole live state fits in tens of MB. A comparable Python project documents
   a 4 GB cap and layers that go empty after an OOM restart.

---

## 2. Deployment topologies

One image, three roles, chosen with `ROLE`:

```mermaid
flowchart TB
    subgraph Single["ROLE=all (default): one process, no Redis"]
        A1["poll + store + API + SSE"]
    end

    subgraph Scaled["Scaled out: ROLE=poller x N, ROLE=api x M"]
        direction TB
        LB["nginx<br/>least_conn, SSE unbuffered"]
        API1["api-1<br/>follower store<br/>API + SSE"]
        API2["api-2<br/>follower store<br/>API + SSE"]
        R[("Redis<br/>part keys, version hash,<br/>changes channel, lease, epoch")]
        P1["poller-1<br/>LEADER: polls + publishes"]
        P2["poller-2<br/>standby: retries the lease"]
        LB --> API1 & API2
        P1 -->|"compare-and-set publish"| R
        R -->|"pub/sub notice + GET part"| API1 & API2
        P2 -.->|"SET NX PX"| R
    end
```

| Role | Polls upstreams | Serves the API | Needs Redis |
|---|---|---|---|
| `all` | yes | yes | no |
| `poller` | only while holding the lease | no (only `/health`, `/readyz`, `/metrics`) | yes |
| `api` | no | yes | yes |

**Why split at all:** reads scale with traffic, but every upstream must be polled **once**
whatever the number of servers. Two copies of the single-process design would double the load
on volunteer-run APIs and get the service rate-limited. The split keeps writes single and reads
horizontal. Section 10 describes the replication.

`deploy/docker-compose.yml` runs the scaled-out topology on one machine.

---

## 3. Package layout and dependency direction

```
cmd/server/            roles (all, poller, api), wiring, static frontend, healthcheck subcommand
  registry.go          every source, one reg.Add line each
internal/feed/         source contract, poller, shared transport, disk cache, geocoders, sources
internal/store/        versioned snapshots, change broker, health, trails, replication methods
internal/httpapi/      chi + huma routes, encode cache, SSE stream, rate limits, coalescing
internal/graph/        relationship graph and country profiles
internal/metrics/      Prometheus registry, poll observer, route-pattern middleware
internal/replica/      leader lease, epochs, Redis publisher and follower
web/src/               Cesium scene, symbols, panels, orbit propagation, change subscription
deploy/                docker-compose cluster, nginx config
docs/adr/              architecture decision records
```

```mermaid
flowchart TB
    MAIN["cmd/server"] --> HTTPAPI & FEED & STORE & METRICS & REPLICA
    HTTPAPI["internal/httpapi"] --> STORE & GRAPHPKG & FEED & METRICS
    REPLICA["internal/replica"] --> STORE & FEED
    METRICS["internal/metrics"] --> STORE
    GRAPHPKG["internal/graph"] --> STORE & FEED
    STORE["internal/store"] --> FEED["internal/feed"]
```

`feed` imports nothing from the project. The poller needs to write to a store, but `store`
already imports `feed` (for `feed.Point`), so a direct import would create a cycle. `feed`
therefore declares the small interfaces it needs, and `*store.Store` and `*metrics.Metrics`
satisfy them implicitly:

```go
// internal/feed/poller.go
type Store interface {
    Set(source string, points []Point)
    SetErr(source string, err error)
    SetRoutes(source string, routes []Route)
    SetElements(source string, raw json.RawMessage)
}

type PollObserver interface { // metrics, tests
    ObservePoll(source string, took time.Duration, points int, err error, throttled bool)
    InFlight(delta int)
}
```

This is "accept interfaces, return structs": dependencies point one way, the feed package
never imports a metrics library, and the poller is tested with a fake store and a counting
observer.

---

## 4. The source contract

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

## 5. The poller: reliability per source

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
- **A global bound on upstream concurrency** (`MAX_UPSTREAM_INFLIGHT`, default 16). The
  stagger spreads the first polls, but intervals can still line up later. A buffered channel
  used as a semaphore caps upstream requests across all sources. The fetch deadline starts
  only once a slot is held, so time spent queueing never counts against an upstream's budget.
- **Observed, not only logged**: every poll reports duration, outcome and point count to a
  `PollObserver` (Prometheus in production), and slot changes feed an in-flight gauge.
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

## 6. The store

`internal/store` is a set of maps behind one `sync.RWMutex`. The workload is read-heavy (many
HTTP readers, one writer per source), so readers never block each other. Go maps are not safe
for concurrent use, so the mutex is required, not an optimisation.

| Map | Content |
|---|---|
| `data` | `Snapshot` per source: points, count, `updated_at`, last error |
| `trails` | recent position history per moving object |
| `routes` | line geometry per source, kept apart from points |
| `elements` | an opaque model per source (orbital elements); the store does not know what a satellite is |

### Versions

Every mutation (`Set`, `SetErr`, `SetRoutes`, `SetElements`) takes the next number from one
`atomic.Uint64` sequence. A snapshot carries its version; routes and elements have their own
version maps. Three things follow:

- `Version(source, kind)` answers "is the client's copy current?" with one map lookup under a
  read lock, without copying a single point.
- `Versions()` lists the current version of every part. It is the basis of every
  resynchronisation (event streams, replicas).
- Versions only grow, so "newer" is a comparison of two integers everywhere in the system.

### The change broker

Every mutation is announced as a `Change{source, kind, version, count, error}`: a version,
never data. Subscribers (event streams, the Redis publisher) get a bounded channel.

- **Publish never blocks.** A subscriber whose buffer is full is marked `Lagged` and dropped,
  instead of making the poller wait for the slowest browser on the slowest network. That is
  safe because a dropped subscriber resynchronises from `Versions()` and loses only
  intermediate states.
- **Published while the store lock is held**, so subscribers see changes in exact version
  order. (Publishing after `Unlock` lets two writers take versions 5 and 6 and announce them as
  6, 5; a test caught exactly that.) The lock order is always store, then broker, and the
  broker never calls back into the store, so this cannot deadlock.
- **The data channel is never closed**; unsubscribing removes the subscriber under the
  broker's lock. Closing a channel another goroutine may still send on would panic.

### Health

`store.HealthOf(snapshot, interval, now)` derives one state per source from facts the
snapshot already records. It is computed, not stored, so it can never disagree with them:

| State | Rule |
|---|---|
| `warming` | no poll has finished yet |
| `ok` | the last poll succeeded recently, with data |
| `degraded` | the last poll failed; data from a recent success is still served |
| `stale` | no success for more than 2 x interval + 2 min |
| `quiet` | polls succeed but returned nothing 3 times in a row |
| `down` | polls fail and the source never had data |
| `on_demand` | no cadence (answers per request) |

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

## 7. The serving path: encode once, revalidate cheaply

```mermaid
sequenceDiagram
    participant B as Browser
    participant H as Handler
    participant S as Store
    participant C as Encode cache

    B->>H: GET /feeds/usgs_quakes, If-None-Match "points:usgs_quakes-41"
    H->>S: Version(usgs_quakes), read lock, no copy
    alt version is still 41
        H-->>B: 304 Not Modified, no body
    else new version 42
        H->>C: get(points:usgs_quakes, 42)
        alt cached at 42
            C-->>H: JSON + gzip bytes
        else first request for 42
            C->>S: Get snapshot (singleflight: one encode for N concurrent requests)
            C->>C: json.Marshal once, gzip once
            C-->>H: bytes
        end
        H-->>B: 200, ETag "points:usgs_quakes-42", Content-Encoding gzip
    end
```

- **Encode once per version.** A snapshot changes when its poller runs (every 15 s for
  aircraft, once a day for the volcano catalogue) but is read by every browser. Marshalling and
  gzipping 20,000 points per request spends CPU on the same bytes again and again. The cache
  holds one entry per part, valid for exactly one version. A source nobody asks for is never
  encoded.
- **Singleflight on a miss.** When a new version lands, concurrent requests for it wait for
  one encode instead of performing N identical ones (`golang.org/x/sync/singleflight`).
- **An honest ETag.** A poll can land between the version check and the read. The builder
  returns the version it actually read, and the entry is labelled with that version, so an
  ETag never claims older content than the body carries. An older entry never replaces a newer
  one.
- **`Cache-Control: no-cache` + ETag** means "cache, but revalidate". Browsers then send
  `If-None-Match` by themselves, so the frontend gets 304s without any client code.
- **Pre-compressed bodies.** The gzip copy is made at the default level once per version,
  instead of the fastest level on every response. chi's `Compress` middleware handles the
  remaining typed responses and leaves pre-encoded ones alone.
- Applied to points, routes, trails, elements and the country boundaries. Trails share the
  points version, because they change only when points do. The OpenAPI document still
  describes these hand-written responses (`Responses` with registered schemas).

---

## 8. The change stream (Server-Sent Events)

`GET /events` tells a browser **which part of which source changed, and its new version**.
The browser fetches only what it shows and what moved, and that fetch is a conditional GET.
Before this, every browser polled each feed on its own cadence: up to ~95 requests per refresh
cycle, most of them answering "nothing changed".

```
retry: 3000

event: sync
id: 18
data: {"changes":[{"source":"usgs_quakes","kind":"points","version":1,"count":240}, ...]}

event: change
id: 19
data: {"source":"adsb_military","kind":"points","version":19,"count":32}

: ping
```

- **SSE, not WebSockets.** The traffic is one-way. SSE is plain HTTP: it passes proxies,
  multiplexes over HTTP/2, and `EventSource` reconnects by itself and sends `Last-Event-ID`.
- **Resume by state.** Each event id is a version. On connect the server sends one `sync`
  event listing every part newer than `Last-Event-ID` (or all of them). A browser that was
  away for an hour receives one event, not an hour of history. If the client knows a version
  the server has not reached (a restarted replica), versions are not comparable and the sync
  lists everything.
- **Subscribe first, then read the state.** In the other order, a change between the two
  steps would be in neither.
- **Slow clients are dropped, not waited for.** A full buffer gets a `resync` event and a
  disconnect; the reconnect's `sync` brings the client up to date.
- **Long-lived by design.** The route sits outside the 15 s request timeout and the
  compressor (which would buffer events). The server's `WriteTimeout` protects ordinary
  requests, so the handler clears the write deadline for its own connection
  (`http.ResponseController`). Heartbeat comments every 15 s keep proxies from closing idle
  connections and detect dead peers.
- **Bounded.** At most `MAX_EVENT_STREAMS` concurrent streams (default 1000); beyond that,
  `503` with `Retry-After`. `?sources=a,b` limits a stream to the layers a client shows.
- **Client side** (`web/src/main.ts`): while the stream is open, a source is pulled because it
  changed, not because its interval elapsed. Bursts are coalesced (400 ms). A slow safety pull
  (10 min) guards against a missed event. When the stream is down, the interval cadence takes
  over again.

---

## 9. Protecting upstreams on request paths

Two endpoints do call upstream per request: `/search` (Nominatim) and `/feeds/{source}/bbox`
for live region sources (TomTom traffic). They are the only places where a client's request
rate becomes an upstream's request rate.

| Protection | How |
|---|---|
| Per-client token bucket | `x/time/rate` per IP (30/min, burst 10, `UPSTREAM_PER_MINUTE`); `429` + `Retry-After`; a refused request does not consume a token; idle buckets are swept |
| Request coalescing | `singleflight` per normalised query or box; the shared call is detached from any one caller's cancellation, because others share its result |
| Short-TTL reuse | live boxes snapped **outward** to a 0.01 degree (~1 km) grid, so nearby views share a key and the answer still covers the box; reused for 30 s; filtered back to the exact box |
| Only where needed | the limiter is a per-operation huma middleware; for bbox it applies only when the source is live, because filtering the store costs nothing upstream |

---

## 10. Scale-out: one writer, many readers

### Leader election with a lease

Pollers compete for one key: `SET geocore:{geocore}:v1:leader <owner> NX PX <ttl>`. The holder
renews every TTL/3 with a Lua script that extends the key **only if it still holds the owner
id**. Release uses the same check. A plain GET followed by PEXPIRE could extend a lease that
had already expired and been taken by another process in between.

```mermaid
stateDiagram-v2
    [*] --> Standby
    Standby --> Leading: SET NX PX succeeds, INCR epoch
    Leading --> Leading: owner-checked renew every TTL/3
    Leading --> Standby: lease lost to another owner
    Leading --> Standby: no confirmed renew within TTL minus margin
    Standby --> Standby: lease held elsewhere, retry every TTL/3
```

The leader **steps down before its lease can expire**: if renewals fail (Redis unreachable, a
long pause), it stops polling once its last confirmed renewal is older than the TTL minus a
margin, before any standby could acquire the lease.

### Epochs as fencing tokens

Leases alone cannot stop a deposed leader that has not noticed yet from writing. Every
election therefore runs `INCR epoch`, and the new leader seeds its version sequence with
`epoch << 32`. Every version of a later term is greater than every version of every earlier
term, so a late write from an old leader is **older by construction** and is rejected twice:

1. by the publish script in Redis, which writes only if the version is newer than the one
   stored;
2. by `Store.Replicate` on every API replica.

The shift is 32 bits, not more, on purpose: versions stay below 2^53 for two million
elections, and both Lua in Redis and JavaScript in the browser hold numbers as doubles.

### State-based replication

```mermaid
sequenceDiagram
    participant L as Leader store
    participant P as Publisher
    participant R as Redis
    participant F as Follower (API replica)
    participant S as Replica store

    F->>R: SUBSCRIBE changes, wait for confirmation
    F->>R: HGETALL versions (initial reconcile)
    R-->>F: field to version
    F->>R: GET part:points:ships
    F->>S: Replicate(snapshot, leader version)
    Note over F: synced, so /readyz may report ready
    L->>P: change from the broker
    P->>R: EVAL publish: if newer, SET part, HSET version, PUBLISH notice
    R-->>F: notice kind, source, version
    F->>R: GET part, only if newer than applied
    F->>S: Replicate
    loop every 30 s
        F->>R: HGETALL versions (heals missed notices)
    end
```

- **One key per part** holds its latest state; a hash holds the current version of every
  part; pub/sub only says "this part has a new version". Pub/sub delivers at most once, and
  nothing while disconnected, so it is a latency optimisation, never the source of truth. The
  periodic reconcile heals whatever it misses.
- **Atomic publish**: one Lua script compares, writes the part, records the version and
  publishes the notice, so the hash, the key and the notice can never disagree.
- **Replicas adopt the leader's versions** instead of minting their own. The same data has the
  same version, ETag and SSE event id on every replica, so the load balancer can send a browser
  to any replica (no sticky sessions) and its cached copies and `Last-Event-ID` stay valid.
- **Idempotent and order-safe**: a version not newer than the one held is ignored, so a
  duplicate or late delivery can never move a replica backwards.
- **Trails are rebuilt locally** from replicated positions, so replicas draw movement too.
- **The publisher reads current state, not the event**: several queued changes for one part
  write its latest state once, and the duplicates are rejected as not newer. If the publisher
  lags, it republishes everything from current state.
- **Hash tag `{geocore}`** in every key keeps them in one slot on Redis Cluster, so the script
  may touch several keys atomically.
- **Readiness**: an API replica reports ready only after its first full sync, so a load
  balancer never routes a browser to an empty globe.

### Failover, measured

With `LEADER_TTL=3s`, the leader process was killed with no chance to release its lease. The
standby acquired the lease about a second after it expired and began polling under epoch 2.
The API replica kept serving the epoch-1 data throughout and moved to epoch-2 versions source
by source as the new leader re-polled them.

---

## 11. Disk cache for heavy sources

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

## 12. The precision contract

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

## 13. Relationship graph and what-if analysis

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

## 14. HTTP API

`chi` provides the router. `huma` sits on top and generates the OpenAPI 3.1 schema, request
validation and the `/docs` UI from Go struct tags. The docs cannot drift from the code because
they are the code. The router stays a plain `http.Handler`, so the standard library still
applies.

| Endpoint | Purpose |
|---|---|
| `GET /health` | liveness: the process is up |
| `GET /readyz` | readiness: half the sources reported (or the warm-up is over), and on a replica the first sync is done |
| `GET /metrics` | Prometheus exposition |
| `GET /events` | Server-Sent Events change stream (`?sources=`) |
| `GET /feeds` | every source: count, cadence, last error, `last_data`, `empty_polls`, `health`, `version` |
| `GET /feeds/{source}` | latest snapshot (ETag, 304, pre-gzipped) |
| `GET /feeds/{source}/bbox` | viewport-filtered snapshot, or a coalesced live `BboxFetcher` call |
| `GET /feeds/{source}/routes`, `/trails`, `/elements` | line geometry, recent paths, model data (all with ETags) |
| `GET /graph`, `GET /graph/{iso3}` | relationship sources; country profile with `exclude` / `close` |
| `GET /countries`, `/countries/boundaries`, `/countries/{iso3}/boundary` | country table and outlines |
| `GET /search` | place search (Nominatim; rate-limited per IP, coalesced) |
| `GET /overlays` | raster tile layers (addresses, not data) |

Middleware layout:

```
RequestID -> RealIP -> Metrics (route pattern) -> Recoverer -> CORS
  |-- GET /events, GET /metrics           (no timeout, no compression)
  `-- huma group: Timeout(15s) -> Compress -> operations
                                  `-- per operation: rate limiter (/search, live bbox)
```

The `http.Server` sets `ReadHeaderTimeout` (slowloris protection), `ReadTimeout`,
`WriteTimeout` and `IdleTimeout`. `signal.NotifyContext` drives graceful shutdown: the server
drains, and pollers, streams and replication stop through the same context. With `WEB_DIR`
set, the same binary serves the built frontend (hashed assets cached for a year, `index.html`
revalidated, SPA fallback, no path traversal) and the API under `/api`; probes and metrics stay
at the root.

---

## 15. Frontend

Vite + TypeScript + **CesiumJS** (no Cesium Ion token, so nothing depends on a paid service).

```mermaid
flowchart LR
    EV["/events"] -->|"change: source, version"| LOOP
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
- **Push first, cadence as fallback**: with `/events` open, a layer is pulled when the stream
  says it changed (bursts coalesced, a 10-minute safety pull). Without the stream, the client
  reads `interval_seconds` and re-fetches each layer no faster than its source changes.
  `refresh()` is single-flight, so overlapping timers share one request, and the browser
  revalidates every fetch with its ETag.
- **Silent failures made visible**: at start-up every icon is rasterised and its opaque
  pixels are counted. A blank icon is named in the status bar, because a blank texture and an
  empty feed look the same on screen.

---

## 16. Operations

### Configuration

| Variable | Default | Meaning |
|---|---|---|
| `ROLE` | `all` | `all`, `poller` or `api` |
| `ADDR` | `:8080` | listen address |
| `REDIS_URL` | | required for `poller` and `api` |
| `LEADER_TTL` | `15s` | poller lease TTL (renewed every TTL/3) |
| `RECONCILE_EVERY` | `30s` | replica reconcile interval |
| `MAX_UPSTREAM_INFLIGHT` | `16` | upstream requests in flight across all sources |
| `MAX_EVENT_STREAMS` | `1000` | concurrent `/events` streams |
| `UPSTREAM_PER_MINUTE` | `30` | per-IP limit on `/search` and live bbox |
| `WEB_DIR` | | serve the built frontend, API under `/api` |
| source keys | | see [KEYS.md](KEYS.md); a missing key removes one layer |

### Metrics (`/metrics`)

| Metric | Type | Use |
|---|---|---|
| `geocore_poll_duration_seconds{source,outcome}` | histogram | upstream latency and its trend |
| `geocore_polls_total{source,outcome}` | counter | error and throttle rates per source |
| `geocore_upstream_inflight` | gauge | saturation of the upstream bound |
| `geocore_feed_points{source}` | gauge | layer size |
| `geocore_feed_seconds_since_success{source}` | gauge | freshness; alert when above 2 x interval |
| `geocore_feed_health{source,state}`, `geocore_feeds{state}` | gauge | dashboards and alerts by state |
| `geocore_http_requests_total{route,code}`, `geocore_http_request_duration_seconds{route}` | counter, histogram | per route **pattern**, so cardinality stays bounded |
| `geocore_event_streams`, `geocore_event_streams_lagged_total` | gauge, counter | push fan-out and slow clients |
| `geocore_encode_cache_hits_total`, `geocore_encode_cache_misses_total` | counter | serving efficiency |
| `geocore_leader`, `geocore_replica_published_total`, `geocore_replica_rejected_total` | gauge, counter | poller role: who leads, fenced writes |
| `geocore_replica_applied_total`, `geocore_replica_seconds_since_apply` | counter, gauge | API role: replication lag |

Feed state is read from the store **at scrape time** by a custom collector, not pushed on every
poll: one source of truth, and no gauge left behind for a source that has gone. The registry is
private, not the global default, so tests and instances never collide.

### Image and cluster

- `Dockerfile`: frontend build, static Go build (`CGO_ENABLED=0`, `-trimpath`), then
  `distroless/static:nonroot`. No shell, no package manager, non-root. The binary probes itself
  (`server healthcheck` for liveness, `server healthcheck ready` for readiness), because there
  is no curl.
- `deploy/docker-compose.yml`: Redis, two pollers, two API replicas and nginx. nginx uses
  `least_conn` (long-lived streams make round-robin uneven), disables buffering and extends the
  read timeout for `/api/events`, and retries another replica on 502 and 503.
- **CI** (`.github/workflows/ci.yml`): gofmt, `go vet`, `go test -race`, a static build; the
  frontend typecheck and build; the image build and compose validation.

---

## 17. Testing

- **About 155 Go tests.** About 100 are offline unit tests. About 55 are live contract tests
  against the real upstreams, skipped unless `GEOCORE_LIVE=1`, so the default `go test ./...`
  is fast and deterministic.
- **Store**: versions on every mutation, ordered delivery under concurrent writers, slow
  subscribers dropped without blocking the publisher, health rules, replication adopting
  versions and rejecting older ones.
- **Poller**: the global in-flight bound holds with 12 sources competing for 3 slots; observer
  counts; the backoff ladder.
- **HTTP**: ETag and 304, gzip negotiation including `q=0`, one encode per version under 20
  concurrent requests, SSE sync then change, resume from `Last-Event-ID`, the stream cap,
  rate-limit refusal and refill, 15 concurrent live requests coalesced into one upstream call,
  readiness, `/feeds` health, and the `/metrics` exposition.
- **Replication** (against miniredis): leader to replica end to end, a live change through
  pub/sub, a never-announced write healed by reconcile, a stale write from an older epoch
  fenced in Redis, lease ownership and expiry, and failover between two elections.
- **CI runs everything with the race detector.**
- **Browser smoke tests** (`web/tests/*_smoke.py`, Playwright) load the globe and the
  workspace.

---

## 18. Failure modes and how each is handled

| Failure | Handling |
|---|---|
| Upstream down | last good snapshot kept; health `degraded`, then `stale`; backoff 1 to 15 min |
| Upstream 429 with `Retry-After` | wait exactly as told + 10 s; no wasted retries |
| HTTP 200 with an empty body | `empty_polls`, `last_data`, health `quiet` |
| Truncated HTTP 200 | decode before caching; bad bodies never reach disk |
| Many polls due at once | global in-flight bound; deadlines start after a slot is taken |
| Slow browser on the event stream | dropped with `resync`; the reconnect resyncs from versions |
| Reconnect storm | stream cap with `503` + `Retry-After`; EventSource waits `retry: 3000` |
| Client hammering `/search` | per-IP token bucket, `429` + `Retry-After` |
| Same city requested by many browsers | one coalesced upstream call, reused for 30 s |
| Leader crash | a standby takes the lease within one TTL; replicas keep serving |
| Deposed leader keeps writing | lower epoch, rejected by Redis and by replicas |
| Missed pub/sub notice | periodic reconcile from the version hash |
| New replica with an empty store | not ready until its first sync |
| Process restart (single role) | disk cache for heavy sources and geocodes; staggered start |
| Panic in a handler | `Recoverer` returns 500; the process lives |
| Missing API key | that one layer is absent; nothing else changes |
| Slow client | `ReadHeaderTimeout`, `WriteTimeout`, 15 s handler timeout |

---

## 19. Design decisions and trade-offs

| Decision | Alternative | Why | Cost accepted |
|---|---|---|---|
| Background polling into memory | proxy upstream per request | latency independent of upstreams; upstream load independent of users | data as fresh as the poll interval |
| No database | PostgreSQL | the state is "latest snapshot", which fits in RAM | no history beyond trails |
| One version sequence for everything | per-feed counters, timestamps | one concept for ETags, SSE ids and replication; integer comparison | versions belong to one writer (solved by adoption) |
| Encode once per version + singleflight | encode per request | CPU scales with changes, not with readers | memory for one encoded copy per part |
| SSE carrying versions only | WebSockets, pushing data | plain HTTP, auto-reconnect; clients fetch only what they show | one fetch after each relevant change |
| Resync by state | an event log with replay | nothing to retain, nothing to lose | intermediate states are skipped (they do not matter here) |
| Non-blocking broker that drops laggards | blocking fan-out | the poller never waits for a browser | dropped clients pay a resync |
| Redis between roles | Kafka, a database, gossip | the standard tool for a lease, pub/sub and key-value | one more component |
| Lease + epoch fencing | consensus (etcd, Raft) | one key and one counter; fencing makes stale writes harmless | leadership depends on Redis availability |
| State-based replication + reconcile | trusting pub/sub | correct under message loss | full part payload per change |
| Replicas adopt leader versions | replicas mint versions | no sticky sessions; caches valid across replicas | replicas cannot write |
| Go | Python (FastAPI) | cold start, goroutine fan-out, memory | Python stays for the future archive service |
| chi + huma | Gin, Fiber | stdlib `http.Handler`; generated OpenAPI | hand-documented cached responses |
| Client-side orbit propagation | server positions | 19 MB/min down to one small file every 6 h | two propagator implementations |
| Cesium | deck.gl globe | icons render; instanced billboards | heavier library (loaded as an external script) |
| Bounded ring-buffer trails | full history | hard memory ceiling | 10 minutes of history only |

---

## 20. Limits and next steps

- **Per-replica upstream limits.** Nominatim's 1 request/s and the `/search` and live-bbox
  limiters are enforced per process. With M API replicas they multiply by M. Next: a shared
  token bucket in Redis (Lua), or routing those requests to the poller role.
- **Full payload per change.** A changed part is replicated whole. For the largest layers
  (~11,000 aircraft every few seconds), delta encoding (added, moved and removed ids) would cut
  Redis traffic and replica CPU.
- **Redis availability.** A single Redis instance is a dependency of leadership. Replicas keep
  serving their last state if it goes away, and no new data arrives until it is back. Next:
  Redis Sentinel or a managed Redis with failover.
- **Fan-out limits per replica.** Each event stream is a goroutine and a 256-entry buffer.
  Beyond tens of thousands of clients, a shared ring buffer per replica would replace
  per-client channels, and a CDN could front the conditional GETs.
- **History.** The store keeps the latest state and 10 minutes of trails. The planned archive
  service (Python, Earth Engine) adds historical and raster questions ("what did this area look
  like in 2010?"), then an AI agent over both.
- **Auth.** CORS is `*` because everything is public and read-only. An explicit origin
  allow-list is needed as soon as auth or cookies appear.
