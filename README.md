# geocore

Real-time feed service in Go. Background pollers keep an in-memory store fresh; the
HTTP API serves from memory and never calls upstream on a user request.

Named for what it is: the **core geo data service**. Live feeds now; the historical archive
and analysis layer land in the same service later, which is why it is not called "livefeeds".

---

## Run it

Needs Go 1.22 or newer ([go.dev/dl](https://go.dev/dl/)); `go version` to check.

```bash
go mod tidy
go run ./cmd/server
```

Then open **http://localhost:8080/docs** — interactive API docs, generated from the code.

```bash
curl localhost:8080/health
curl localhost:8080/feeds
curl localhost:8080/feeds/adsb_military
curl 'localhost:8080/feeds/usgs_quakes/bbox?min_lon=-10&min_lat=35&max_lon=30&max_lat=60'
```

Feeds poll once at startup, staggered a couple of seconds apart, so the map fills in
over roughly the first half-minute. The stagger is deliberate — firing every source at
once made the large downloads starve the small ones into timeouts.

### The globe

```bash
cd web
npm install
npm run dev          # http://localhost:5173, proxies /api to :8080
```

Run the Go server first, or the globe loads with no layers.

---

## Docs — the FastAPI experience

`huma` generates OpenAPI 3.1 from the Go types. Nothing is hand-written, so the docs
cannot drift from the code.

| FastAPI | geocore |
|---|---|
| Pydantic `BaseModel` | a Go struct with `json:` / `doc:` tags |
| `@app.get("/x")` | `huma.Register(api, huma.Operation{...})` |
| `/docs` Swagger UI | `/docs` Stoplight Elements |
| `/openapi.json` | `/openapi.json` |
| automatic validation | automatic, from struct tags |

huma runs **on top of** chi rather than replacing it — the router is still a plain
`http.Handler`, so the standard-library ecosystem still applies.

---

## Why this framework choice

**stdlib `net/http` + `chi`** — not Gin, not Fiber, not Echo.

| Option | Verdict |
|---|---|
| **chi** ✅ | ~1,000 lines. Its router satisfies `http.Handler`, so every stdlib tutorial, middleware and library works unchanged. You learn Go, not a framework. |
| Gin | Most popular, but wraps everything in its own `*gin.Context`. You end up learning Gin idioms instead of Go ones, and stdlib middleware needs adapters. |
| Fiber | Fastest in benchmarks — because it uses `fasthttp`, **not** `net/http`. That breaks compatibility with the entire standard ecosystem. The benchmark win is irrelevant here anyway: this service is upstream-bound, not router-bound. |
| stdlib only | Genuinely viable in Go 1.22+ (`GET /feeds/{source}` now works). chi adds middleware chaining and sub-routers for very little weight. |

The router is never the bottleneck. Every one of these feeds takes 100 ms–3 s upstream;
no router costs more than microseconds. Choose for clarity, not benchmarks.

---

## Architecture

```
   ┌── poller goroutine (USGS, 5 min) ──┐
   ├── poller goroutine (FIRMS, 3 h)  ──┤──▶  Store (RWMutex + map)
   └── poller goroutine (…30 feeds)   ──┘          │
                                                   ▼
                                     HTTP handlers read memory
                                          (microseconds)
```

**This is the whole latency strategy.** A user request never triggers an upstream call.
OpenSky taking 60 s to refresh is invisible to response time.

It also means: one feed failing never affects another, and a failed poll keeps the last
good data rather than blanking the map — `SetErr` records the error alongside stale
points instead of discarding them.

---

## Layout

```
cmd/server/main.go        wiring, signals, graceful shutdown
internal/
  feed/
    feed.go               Point, Source interface, Registry
    usgs.go               first source — copy this to add more
    poller.go             one goroutine per source, ticker + select
  store/store.go          concurrent-safe in-memory snapshots
  httpapi/router.go       chi routes, CORS, JSON
```

`internal/` is enforced by the compiler: nothing outside this module can import it.

---

## Adding a feed

1. Copy `internal/feed/usgs.go`.
2. Implement three methods: `Name()`, `Interval()`, `Fetch(ctx)`.
3. Register it in `main.go`: `reg.Add(feed.NewYourSource())`.

Nothing else changes. Because `Source` is an interface and Go interfaces are implicit,
the poller and API pick it up automatically.

**Respect the upstream interval.** USGS is ~5 min, FIRMS ~3 h. Polling faster wastes
their capacity and your quota, and gets you blocked.

---

## Phase 1 feeds

**Live now — all keyless, all verified 2026-09-02:**

| Feed | Source | Interval | Verified |
|---|---|---|---|
| `usgs_quakes` | USGS all-day GeoJSON | 5 min | 200, 154 KB |
| `adsb_military` | adsb.lol `/v2/mil` | 15 s | 200, 309 aircraft |
| `gdacs_disasters` | GDACS event list | 15 min | 200, 100 events |
| `nasa_eonet` | EONET v3 open events | 30 min | 200, 47 KB |

**Next, still keyless:** CelesTrak satellites (needs SGP4 propagation; the JSON is 4 MB
so cache the TLE set and propagate locally) · Launch Library 2 · NOAA SWPC · NHC/JTWC
cyclones · Smithsonian GVP volcanoes.

**Needs a free key:** OpenSky (OAuth2 now mandatory) · NASA FIRMS · AISStream (WebSocket,
a different pattern from polling) · TomTom traffic.

---

## Ethics

Adopted from `gods-eye-view`, deliberately, before any camera feed is added:

> This project models **events, assets, infrastructure and systems**.
> It does **not** support named-person search, face recognition, or tracking individuals.

---

## Not yet done

- SSE or WebSocket push (currently poll `/feeds/{source}`)
- Persistence — restart loses the store; fine for now, needed before history
- Rate-limit handling and backoff per source
- Tests
