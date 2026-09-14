# Feed tracker

Every source found across the five reference repos, with build status.
Update the checkbox when a feed lands. See [KEYS.md](KEYS.md) for credentials.

**Source repos mined:** `gods-eye-view` (15,487★) · `Shadowbroker` (11,026★) ·
`Third-Eye` (722★) · `IRONSIGHT` (627★) · `world-intel-mcp` (601★, 132 tools)

```
96  distinct sources found
27  done          ████████░░░░░░░░░░░░░░░░░░░░  28%  ~80,000 live points
 1  genuinely remaining — listed below
 1  blocked upstream (needs a key)
67  out of scope — every one with a reason below

Beyond the registry: Climate TRACE (emissions per facility, five-year series)
is the first source added because it is DECISION data rather than because a
reference repo had it. Ranking rule from here: usable data first, then looks.
```

Running progress, verified endpoints and schema traps: [memory/DATA.md](memory/DATA.md).

---

## ✅ Done — 20

All keyless. Each endpoint was hit live and its real payload inspected *before* the
parser was written — which caught six type surprises that would otherwise have been
silent runtime failures.

| Feed id | Source | Interval | Live count | Notes |
|---|---|---|---|---|
| `emissions` | Climate TRACE | 24 h | 1,800 | top 300 per point-like sector; **five-year series per facility**; land-use sectors excluded — their centroid is the middle of a country |
| `eu_weather_alerts` | Meteoalarm CAP, 38 countries | 15 min | ~60–200 | yellow+ only; **no coordinates upstream** — regions geocoded by name once, ~75% placeable, the rest counted |
| `dams` | Wikidata (SPARQL) | weekly | 6,701 | height read **with its unit** — 156 record feet; one row per *statement*, so deduped |
| `datacenters` | PeeringDB | 24 h | 5,256 | of 5,861 — `latitude` is nullable, ~600 were never geocoded |
| `power_plants` | WRI Global Power Plant DB | 24 h | 3,245 | 12 MB CSV; filtered ≥500 MW **+ all nuclear** from 34,936 |
| `aurora` | NOAA SWPC OVATION | 5 min | 2,831 | 65,160-cell grid cut at ≥10%; longitude is **0–359 and comes first** |
| `submarine_cables` | TeleGeography | 24 h | 1,925 + 728 routes | 14,205 route vertices; 306 cables pre-split at the antimeridian |
| `gvp_volcanoes` | Smithsonian GVP (WFS) | 24 h | 1,214 | catalogue, not a live feed; `Last_Eruption_Year` is negative for BC |
| `airports` | OurAirports | 24 h | 1,173 | `large_airport` only, from 86,042 |
| `nifc_wildfires` | NIFC / WFIGS | 10 min | 416 | acreage + containment; separates wildfire from prescribed burn |
| `usgs_volcano_alerts` | USGS HANS | 15 min | 5 | **no coordinates** — joined to GVP by `vnum` |
| `emsc_quakes` | EMSC seismicportal | 5 min | 500 | depth is **already negative** in `coordinates[2]`, unlike USGS |
| `nasa_eonet` | NASA EONET v3 | 30 min | 200 | mixes Point and Polygon geometries |
| `usgs_quakes` | USGS all-day GeoJSON | 5 min | 196 | |
| `satellites` | CelesTrak, **11 groups** | 10 s | ~12,000 | ships orbital *elements*, not positions — propagated in the browser; every object carries a constellation |
| `adsb_military` | adsb.lol `/v2/mil` | 15 s | 153 | `alt_baro` is int **or** `"ground"` |
| `gdacs_disasters` | GDACS event list | 15 min | 100 | needs a 90 s timeout — measured 38 s |
| `rocket_launches` | Launch Library 2 | 1 h | 50 | **not** `mode=list` — no coords there |
| `nws_alerts` | NWS active alerts | 5 min | 16 | US only; rejects a `limit` param |
| `tropical_cyclones` | NOAA NHC | 30 min | 4 | Atlantic + E/C Pacific only |

**Verified sane, not just non-empty:** ISS reports 423 km altitude and a 93-minute
period (both correct); every cyclone sits in the right hemisphere; launch pads land on
the right continents.

---

## 🔜 Genuinely remaining — 1

Everything here was in the original registry and is still unbuilt. Endpoints were
verified 2026-09-05; status, size and field names are in
[memory/DATA.md](memory/DATA.md). Go straight to code, do not re-check.

- [ ] **GBFS bikeshare** — *verified: systems.csv 200, 219 KB.* Two-stage crawl: read the
  index, then fetch each city's `station_information` + `station_status`. The only
  multi-endpoint feed in the registry. Thousands of points, visually dense.

### Blocked upstream, not by us — 1

- [x] ~~**Meteoalarm** (EU weather alerts)~~ — the legacy feed does 404, but the **v1 API
  works** (`feeds.meteoalarm.org/api/v1/warnings/feeds-<country>`). Built. See the
  geocoding note under "Landed" — the alerts carry region names, not coordinates.
- [ ] ~~**Cloudflare Radar**~~ — the registry listed it keyless; the live endpoint returns
  **400** without `X-Auth-Key`/Bearer. Moved to [KEYS.md](KEYS.md).

### Landed since this list was written

Submarine cables (routes *and* landing points), power plants, airports, OpenSky civil
aircraft, NASA FIRMS, AIS vessels, Global Fishing Watch gaps and encounters, UCDP armed
conflict, TomTom traffic, GVP volcanoes, USGS volcano alerts, NIFC wildfires, EMSC
earthquakes, and the deforestation raster overlay.

Then two chosen for decision value rather than registry completeness:

- **Climate TRACE** — emissions per facility per year, observed rather than
  self-reported. Keyless. The first layer with a **time series**: pick a year in the
  panel and the globe redraws as that year; the tooltip shows the trend as bars.
  The API's top emitters overall are country-scale land areas, excluded on purpose.
- **Meteoalarm** — official EU weather warnings, CAP, 38 national services. The
  catch is that alerts name regions and carry **no coordinates**, and the geometry
  API is authenticated. Regions are geocoded by name via Nominatim once, cached
  permanently; only boundaries and administrative places are accepted (the first
  hit for one coastal zone was a holiday apartment); Spain's forecast zones fall
  back to their province and are marked approximate. Unplaced regions are counted
  in the log on every poll.

Three that this list had recorded as blocked, and what actually unblocked each:

- **NOAA SWPC** was filed as *"does not fit `Point`"* because Kp is one global number.
  That is true of Kp and it is why the entry sat unbuilt — but SWPC publishes the same
  storm as a map. **OVATION** is a 65,160-cell grid of aurora probability, which is the
  geospatial expression of what Kp summarises. The scalar was never the interesting
  product; it was only the one everybody quotes.
- **Datacenters** needed *"a source of record picking"*, and the 2,000-to-4,351 spread
  was the tell: those directories disagree because nobody has to keep them true.
  **PeeringDB** is maintained by network engineers to arrange peering, so a wrong record
  costs them an interconnection. It also carries `net_count`, which turns a building
  into a measure of how much of the internet terminates there — Jakarta's APJII-Cyber
  at 724 networks — and that pairs directly with the cable landing points.
- **Dams** were expected from GOODD or GRanD, and neither is reachable: GRanD sits
  behind SEDAC registration, GOODD's figshare record 404s, and a global Overpass
  `waterway=dam` query returns **504** from both the main endpoint and the kumi mirror.
  **Wikidata** answers globally in one request and is CC0 — no attribution obligation,
  which matters for a public repo.

Three needed concepts the original registry did not anticipate, all now in place:
`Route` for line geometry (cables), `Overlay` for raster tiles (deforestation), and
`BboxFetcher` for sources that can only answer about a region (traffic).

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
| **RIPEstat · abuse.ch · CISA KEV · NVD · OpenSanctions · Wikidata** | Cyber/entity domain. Not geospatial-first; adds surface without adding to the globe. *Wikidata's **geospatial** slice is the exception and now backs the `dams` layer — the entity/cyber use of it is still out of scope.* |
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

### Verified endpoints, ready to code — 4

Hit with a real request; status, size and field names recorded in
[memory/DATA.md](memory/DATA.md). Go straight to code.

| Source | Blocker |
|---|---|
| GBFS bikeshare | Two-stage crawl over hundreds of city endpoints; needs a concurrency budget |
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
