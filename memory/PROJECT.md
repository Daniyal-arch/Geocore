---
name: geocore-project
description: geocore — geo data service in Go; project 3, separate from the private geo repo and the trend scanner; decisions, constraints and build order
metadata:
  type: project
---

Third project, started 2026-09-02. Deliberately separate from the other two.

## The three projects, and why they are separate

| Project | Location | Status |
|---|---|---|
| **Geospatial-Data-API** | `repo/` — GitHub private | Reference only. 2,111 datasets, 9,032 lines of Python handlers. Not the base for this. |
| **trend_analysis_bot** | `trendscan/` — GitHub public | Shipped 2026-09-01. Weekly scan, Mondays 06:00 UTC. Second run due ~2026-09-08. |
| **geocore** (this) | `geocore/` | Geo data service. Go backend. Live feeds now, archive later. |

## What this is

A real-time globe in the shape of `gods-eye-view` (15,487★), `Shadowbroker` (11,026★),
`Third-Eye`, `IRONSIGHT` and `world-intel-mcp` (132 MCP tools) — but built to carry an
analytical layer those five lack.

**Explicit decision: start from the feeds those repos use, NOT from the private repo's
2,111 datasets.** The archive comes later, as a separate service. Do not re-litigate this.

## Build order (decided)

1. **Live feeds** — the viewer. This phase.
2. **More feeds** — breadth, once the viewer works.
3. **Historical / archive** — where the private repo's handlers get reused.
4. **AI agent** — last, so it launches with something to query.

## Backend: Go

Chosen for latency. The reasoning, so it is not revisited:

- Every feed is **upstream-bound** — OpenSky ~60 s, FIRMS ~3 h. Language does not change
  that. Latency comes from **never calling upstream on a user request**: background pollers
  write to memory, the API serves from memory.
- Given that architecture, language matters in exactly three places, and Go wins all three:
  **cold start** (ms vs seconds — decisive on scale-to-zero free hosting), **concurrent
  fan-out** (goroutines across 30 pollers), and **memory** (Shadowbroker ships a 4 GB cap
  and documents layers going empty on OOM restart; Go does this in tens of MB).
- This layer moves points and JSON, not rasters — so no GDAL, no GEE, no loss from
  leaving Python.

**Python stays for the archive service in phase 3** — that is where `earthengine-api`
(Python-only) and the 9,032 lines of handlers live, and latency is irrelevant there.

Framework: **stdlib `net/http` + `chi` router + `huma` for auto OpenAPI**. Not Gin, not
Fiber — see README. huma gives the FastAPI experience: docs generated from Go types at
`/docs`, so they cannot drift from the code.

**Folder renamed from `livefeeds` to `geocore` on 2026-09-02** — the archive and analysis
layers land in this same service, so a live-only name was wrong.

### Two hidden deadlines that have now both bitten. Check for a third.

Both were the same shape: an inner timeout nobody chose silently beating the
outer one that was measured.

1. **The poller's `context.WithTimeout` overrode every client timeout.** A source
   with a 60 s client budget still died at the poller's hardcoded 30 s, because
   context always wins. Fixed with the optional `Timeouter` interface — a source
   that needs longer says so, everything else keeps the default.
2. **`http.DefaultTransport` caps TLS handshakes at 10 s** regardless of the
   `http.Client.Timeout` you set. On 2026-09-04 one congested minute blanked
   EONET, GDACS and Launch Library with "net/http: TLS handshake timeout" at
   ~14 s despite budgets of 25-90 s. Those three poll every 15-60 min, so a
   single unlucky handshake empties a layer for the best part of an hour. Fixed
   with a shared `feedTransport` and `feed.NewClient(timeout)` in `feed.go` —
   every source now goes through it. All 8 feeds came up first-try afterwards.

## Feeds live as of 2026-09-02 (all keyless, all verified with a real request)

| Feed | Interval | Verified |
|---|---|---|
| `usgs_quakes` | 5 min | 200, 154 KB |
| `adsb_military` (adsb.lol) | 15 s | 200, 309 aircraft |
| `gdacs_disasters` | 15 min | 200, 100 events |
| `nasa_eonet` | 30 min | 200, 47 KB |

## Phase 1 feeds — 18 chosen

Movement: OpenSky + adsb.lol aircraft · AISStream vessels · CelesTrak satellites (SGP4) · GBFS
Events: USGS quakes · NASA FIRMS · GDACS · NHC/JTWC cyclones · NWS/Meteoalarm · Smithsonian volcanoes
Context: submarine cables · power plants · datacenters · OpenInfraMap · Protomaps basemap · NASA GIBS
Environment: OpenAQ · Open-Meteo

Full 96-source registry with auth/cadence/status is in the artifact "Live Feed Source Registry".

## Frontend: CesiumJS. Decided 2026-09-04 after deck.gl failed.

**Do not re-litigate this and do not go back to deck.gl for the globe.**

deck.gl was the first choice and it does not work for this. `_GlobeView` is
experimental, and `IconLayer` does not render on it at all — deck.gl issue #9554, open
against v9.1.0. Six separate attempts at an icon atlas produced nothing visible
(hand-written paths, runtime Path2D, SVG URL, canvas, PNG data URL, blob URL); the
atlas was independently verified correct at 512x384 with 16% ink and still drew
nothing. The `TextLayer` emoji fallback failed too. Only geometry layers draw on that
projection, which is why every marker stayed a circle no matter what was asked for.

Cesium solves it directly: `BillboardCollection` takes an image per marker and draws
the collection with WebGL instancing. Same repo choice as `gods-eye-view`.

Things that are easy to get wrong here and cost real time:

- **`billboard.setImage(id, canvas)`, never `add({image: canvas})`.** Cesium keys its
  internal texture atlas on the image id, and mints a fresh GUID for an image passed
  with no id — so the same twelve icons would upload once per marker.
- **`globe.depthTestAgainstTerrain = true`** or markers on the far side of the planet
  draw straight through it.
- **No `manualChunks: {cesium: [...]}`.** vite-plugin-cesium marks the package external
  in a production build and loads the prebuilt library from a script tag; naming it in
  manualChunks makes Rollup fail outright. Our own bundle stays ~17 kB as a result.
- **No Cesium Ion token.** Imagery is CARTO dark (keyless), terrain is the plain
  ellipsoid, stars ship with the package. `Ion.defaultAccessToken = ""` is set on
  purpose so an accidental Ion dependency fails loudly.
- **Sizes in pixels, not metres.** Metre-sized markers are invisible at world zoom and
  fill the screen at city zoom.
- Icons are Lucide (ISC), vendored in `web/src/icons/`, rasterised to canvas at 96 px.
  Lucide's plane is drawn nose-up-right, so aircraft headings carry a 45 deg offset.

Every icon is rasterised at startup and its opaque pixels counted; a blank one is named
in the status bar. That check exists because every failure in this saga was silent — a
blank texture and a feed with no data look identical on screen.

## Hard constraints

- **Ethics line, in writing from day one** — copy gods-eye-view's: models events, assets and
  infrastructure. **No named-person search, no face recognition, no tracking individuals.**
  Becomes non-optional the moment CCTV is ingested.
- **Telegram is deferred** — IRONSIGHT admits it relies on "unofficial or undocumented public
  endpoints that may break without notice." Most brittle thing in the registry.
- **Google Photorealistic 3D Tiles is paid** and scales per user. It is why gods-eye-view
  looks the way it does. Not in phase 1.
- **ADS-B has real coverage holes** over Africa, Asia, Latin America. Show the gap rather than
  implying global coverage.
- OpenSky now **requires OAuth2**; TomTom has a request cap.

## What none of the five competitors do

They are all viewers — toggle layers, watch. Not one lets you draw a polygon and get numbers
back. None carry an earth-observation archive, so none can answer "what did this look like in
2010". Windy, Zoom Earth and NASA Worldview cannot either.

`world-intel-mcp` comes closest with AOI geofences + Qdrant vector search, **but its briefs
aggregate events and news inside an area — they do not compute values from raster archives.**
That distinction is the whole differentiator. Guard it.

## Where data progress is tracked

**[DATA.md](DATA.md) is the running ledger** — what is live, what is verified but
unbuilt, what is blocked and why, and every schema trap found so far. Read it before
touching feeds so no endpoint gets verified twice.

Related: [[repo-memory-pointer]] · [[geocore-data-progress]]
