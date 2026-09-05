# Feed tracker

Every source found across the five reference repos, with build status.
Update the checkbox when a feed lands. See [KEYS.md](KEYS.md) for credentials.

**Source repos mined:** `gods-eye-view` (15,487★) · `Shadowbroker` (11,026★) ·
`Third-Eye` (722★) · `IRONSIGHT` (627★) · `world-intel-mcp` (601★, 132 tools)

```
96  distinct sources found
15  done          ███████████████░░░░░░░░░░░░░  16%  9,174 live points
 6  verified, ready to code
75  blocked or out of scope — every one with a reason below
```

Running progress, verified endpoints and schema traps: [memory/DATA.md](memory/DATA.md).

---

## ✅ Done — 15

All keyless. Each endpoint was hit live and its real payload inspected *before* the
parser was written — which caught six type surprises that would otherwise have been
silent runtime failures.

| Feed id | Source | Interval | Live count | Notes |
|---|---|---|---|---|
| `power_plants` | WRI Global Power Plant DB | 24 h | 3,245 | 12 MB CSV; filtered ≥500 MW **+ all nuclear** from 34,936 |
| `cable_landings` | TeleGeography | 24 h | 1,925 | routes are LineStrings and are not included |
| `gvp_volcanoes` | Smithsonian GVP (WFS) | 24 h | 1,214 | catalogue, not a live feed; `Last_Eruption_Year` is negative for BC |
| `airports` | OurAirports | 24 h | 1,173 | `large_airport` only, from 86,042 |
| `nifc_wildfires` | NIFC / WFIGS | 10 min | 416 | acreage + containment; separates wildfire from prescribed burn |
| `usgs_volcano_alerts` | USGS HANS | 15 min | 5 | **no coordinates** — joined to GVP by `vnum` |
| `emsc_quakes` | EMSC seismicportal | 5 min | 500 | depth is **already negative** in `coordinates[2]`, unlike USGS |
| `nasa_eonet` | NASA EONET v3 | 30 min | 200 | mixes Point and Polygon geometries |
| `usgs_quakes` | USGS all-day GeoJSON | 5 min | 196 | |
| `satellites` | CelesTrak `GROUP=visual` | 10 s | 157 | TLE cached 6 h, propagated locally |
| `adsb_military` | adsb.lol `/v2/mil` | 15 s | 153 | `alt_baro` is int **or** `"ground"` |
| `gdacs_disasters` | GDACS event list | 15 min | 100 | needs a 90 s timeout — measured 38 s |
| `rocket_launches` | Launch Library 2 | 1 h | 50 | **not** `mode=list` — no coords there |
| `nws_alerts` | NWS active alerts | 5 min | 16 | US only; rejects a `limit` param |
| `tropical_cyclones` | NOAA NHC | 30 min | 4 | Atlantic + E/C Pacific only |

**Verified sane, not just non-empty:** ISS reports 423 km altitude and a 93-minute
period (both correct); every cyclone sits in the right hemisphere; launch pads land on
the right continents.

---

## 🔜 Phase 1 remaining — 10

### Keyless — build these next (3)

> **Endpoints below were re-verified 2026-09-05** — status, size and field names are
> recorded in [memory/DATA.md](memory/DATA.md). Go straight to code; do not re-check.
>
> **Gate:** anything over ~5,000 points needs the payload fix first — the frontend
> currently pulls every point of every source every 10 s. That blocks power plants
> (35k), datacenters, dams, cables and GBFS.

- [ ] **GBFS bikeshare** — *verified: systems.csv 200, 219 KB.* Two-stage crawl: read the
  index, then fetch each city's `station_information` + `station_status`. Thousands of
  points, visually dense. The only multi-endpoint feed so far.
- [ ] **Protomaps basemap** — frontend asset, not a poller. Needed before the globe renders.
- [ ] **NOAA SWPC** — *verified 200, 4.5 KB.* **Does not fit `Point`.** Kp is a single global
  scalar with no location. Needs either a separate `Scalar` concept or rendering as a
  chrome element rather than a map layer. Decide the model before writing it.

### Blocked / changed since the registry was written

- [ ] ~~**Meteoalarm** (EU weather alerts)~~ — **legacy feed now returns 404.** Needs a
  replacement endpoint before EU alert coverage is possible. NWS covers US only.
- [ ] ~~**Cloudflare Radar**~~ — **requires authentication** (`X-Auth-Key` / Bearer), returns
  400 without it. Moved to [KEYS.md](KEYS.md); it is no longer a keyless source.

### Static bundles — ship as files, do not poll (4)

- [ ] **Submarine cables** — 712 routes + landing points. *Handler already exists in the private repo.*
      **The GitHub raw paths now 404**; use `https://www.submarinecablemap.com/api/v3/...`
      (verified 2026-09-05: cables 744 KB, landing points 361 KB). Routes are LineStrings,
      which `Point` cannot represent — needs a `Path` concept before the cables land.
- [ ] **Power plants** — 35,000+ global.
- [ ] **Datacenters** — 2,000–4,351 depending on source.
- [ ] **Dams** — 704.

### Needs a free key (2)

- [ ] **OpenSky Network** — civil + military aircraft. **OAuth2 now mandatory.** Handler exists in the private repo but predates the OAuth2 change.
- [ ] **NASA FIRMS** — active fire detections. Handler exists in the private repo.

---

## ⏸ Deferred — with reasons

Not "later maybe" — each has a specific reason.

| Source | Why deferred |
|---|---|
| **AISStream vessels** | WebSocket, not polling. Genuinely different pattern — deserves its own session. Handler exists in the private repo. |
| **Telegram channels** | Most brittle thing in the registry. IRONSIGHT admits it uses "unofficial or undocumented public endpoints that may break without notice." |
| **Google Photorealistic 3D Tiles** | **Paid**, and cost scales per user. It is why gods-eye-view looks the way it does. |
| **CCTV networks** (22k cameras) | Ethics review first — see the boundary in README before any camera lands. |
| **KiwiSDR · OpenMHZ · Meshtastic · APRS** | Niche; audio/radio rather than map points. |
| **Shodan** | Paid per query. |
| **Sentinel-1 SAR / OPERA / EGMS** | Needs NASA Earthdata auth and heavy processing. Belongs to the archive phase. |
| **Sentinel-2 imagery** | Belongs to the archive phase — reading COGs client-side, not polling. |
| **RIPEstat · abuse.ch · CISA KEV · NVD · OpenSanctions · Wikidata** | Cyber/entity domain. Not geospatial-first; adds surface without adding to the globe. |
| **Yahoo Finance · CoinGecko · Polymarket · FRED · SEC EDGAR** | Markets domain. `world-intel-mcp` covers it well; not what differentiates us. |
| **ACLED · UCDP · UNHCR · WHO/ProMED** | Valuable, but slow-moving (weekly to annual). Better as archive layers than live feeds. |
| **News RSS · GDELT · Google News** | 119 feeds is a content-aggregation product of its own. Decide if we are in that business first. |
| **DeepState Map · Neptun · Tzeva Adom · alerts.com.ua** | Single-conflict regional feeds. IRONSIGHT owns this niche. |

---

## Ours, in no competitor repo

The differentiator. Phase 3, from the private repo's 9,032 lines of Python handlers.

Google Earth Engine (620 + 1,009 community datasets) · Resource Watch (3,264 layers) ·
GIBS full catalogue (1,142 layers) · Terrascope · Climate TRACE · ENTSO-E · HIFLD ·
OpenInfraMap · OpenTopoData · World Bank LPI · Overture · OpenAQ · Open-Meteo ·
USGS Water · USGS Volcano

---

## Adding a feed

1. **Verify the endpoint with a real request first.** Check status, size and the actual
   field names. Two of the four done feeds had surprises: `adsb.lol`'s `alt_baro` is an int
   *or* the string `"ground"`, and EONET mixes Point and Polygon geometries in one array.
2. Copy `internal/feed/usgs.go`.
3. Implement `Name()`, `Interval()`, `Fetch(ctx)`.
4. Register in `cmd/server/main.go`: `reg.Add(feed.NewYourSource())`.

Nothing else changes — `Source` is an interface, so the poller and API pick it up.

**Respect the upstream interval.** adsb.lol is volunteer-funded; FIRMS updates every ~3 h.
Polling faster wastes their capacity and gets you blocked.


---

## Nothing unaccounted for

Every one of the 96 sources is in exactly one of the states below. Where a source
is not built, the reason is specific and checkable rather than "later".

### Verified endpoints, ready to code — 6

Hit with a real request; status, size and field names recorded in
[memory/DATA.md](memory/DATA.md). Go straight to code.

| Source | Blocker |
|---|---|
| Submarine cable **routes** | LineStrings — `Point` cannot hold a route |
| GBFS bikeshare | Two-stage crawl over hundreds of city endpoints; needs a concurrency budget |
| NOAA SWPC Kp index | A global scalar with no location; needs a non-map model |
| GVP weekly activity (RSS) | Would need name→`vnum` matching, the exact fragile join `usgs_volcano_alerts` was built to avoid |
| OurAirports medium tier (4,108) | Wants bbox loading, not a bigger global blob |
| WRI plants under 500 MW (~31,700) | Same |

### Blocked on credentials — 8

Tracked in [KEYS.md](KEYS.md). None are bundled and none can be, in a public repo.

OpenSky (OAuth2 now mandatory) · NASA FIRMS · OpenAQ v3 (**newly 401**) ·
ReliefWeb (403 without a registered appname) · Cloudflare Radar ·
AISStream vessels · ACLED · Global Fishing Watch

### Blocked on a dead or changed upstream — 3

Meteoalarm (legacy feed 404 — **EU weather alerts remain uncovered**) ·
ReliefWeb v1 (410 Gone) · GVP `Eruptions1960` WFS layer (400)

### Out of scope, with the reason — 64

Unchanged from the deferral table above, and these are decisions rather than
backlog: **paid** (Google Photorealistic 3D Tiles, Shodan) · **ethics gate**
(CCTV networks — see the boundary in README) · **different transport** (Telegram,
AISStream WebSocket) · **archive phase, not live** (Sentinel-1/-2, OPERA, EGMS,
Earth Engine, Resource Watch) · **not geospatial-first** (RIPEstat, abuse.ch,
CISA KEV, NVD, OpenSanctions, Wikidata) · **markets** (Yahoo Finance, CoinGecko,
Polymarket, FRED, SEC EDGAR) · **too slow-moving for a live feed** (ACLED, UCDP,
UNHCR, WHO/ProMED) · **a content product of its own** (119 news RSS feeds, GDELT,
Google News) · **single-conflict regional** (DeepState Map, Neptun, Tzeva Adom,
alerts.com.ua) · **niche, non-map** (KiwiSDR, OpenMHZ, Meshtastic, APRS) ·
**bare sensor readings with no event semantics** (USGS Water, OpenAQ).
