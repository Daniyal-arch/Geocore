# Feed tracker

Every source found across the five reference repos, with build status.
Update the checkbox when a feed lands. See [KEYS.md](KEYS.md) for credentials.

**Source repos mined:** `gods-eye-view` (15,487★) · `Shadowbroker` (11,026★) ·
`Third-Eye` (722★) · `IRONSIGHT` (627★) · `world-intel-mcp` (601★, 132 tools)

```
96  distinct sources found
42  done          ████████████░░░░░░░░░░░░░░░░  44%  ~78,000 live points + 3 strips
 1  genuinely remaining — listed below
 1  blocked upstream (needs a key)
 2  excluded by decision — USGS Water, OpenAQ (bare readings, no event)
50  backlog — every category is wanted; grouped in the UI, added in batches

Beyond the registry: Climate TRACE (emissions per facility, five-year series)
is the first source added because it is DECISION data rather than because a
reference repo had it. Ranking rule from here: usable data first, then looks.
```

Running progress, verified endpoints and schema traps: [memory/DATA.md](memory/DATA.md).

---

## ✅ Done — 36

Grouped in the panel under ten headings: hazards & weather, conflict & security,
health & humanitarian, air, sea, space, infrastructure, cyber, economy, news.

**Where a mark goes when the data has no coordinates** — every point states which:

| Data carries | Placement | `precision` |
|---|---|---|
| a region name | geocoded once (Nominatim, boundaries only, cached forever) | `region`, `province (approximate)` |
| a country | the country's centroid | `country` |
| an IP address | ip-api, city level, cached | `ip geolocation (city)` |
| nothing | **not on the globe** — a strip of gauges under the heading | — |

All keyless. Each endpoint was hit live and its real payload inspected *before* the
parser was written — which caught six type surprises that would otherwise have been
silent runtime failures.

| Feed id | Source | Interval | Live count | Notes |
|---|---|---|---|---|
| `gps_interference` | derived from ADS-B integrity | 5–10 min | grid cells | cruising aircraft only, ≥30 reports per 1° cell; **the first grid put its worst cell on Frankfurt airport** — taxiing, not jamming |
| `ukraine_air_alerts` | Neptun | 2 min | ~45 districts | Ukrainian names geocoded via OSM's native names; threat read from the siren's reason |
| `disease_outbreaks` | WHO DON | 1 h | 3 | disease + country from the title; "Global"/"Multi-locations" skipped |
| `displacement` | UNHCR | 1 h (API cached 20 h) | 90 countries | **five-year series** — Sudan 4.2 M → 12.4 M → 10 M; UNHCR's labels rewritten before geocoding |
| `buoys` | NOAA NDBC | 30 min | 759 | Douglas sea state; **48 h wave series** for stations ≥ 2.5 m; ~500 are wind-only coastal stations |
| `tor_exits` | Tor Project | 1 h | 241 places / 1,500 exits | one mark per city, sized by count, hosting network named |
| `rogue_netblocks` | Spamhaus DROP | 6 h | 898 places | each entry is a whole network; SBL ids carried |
| `bgp_hijacks` | Cloudflare Radar | 15 min | ~70 / 24 h | confidence ≥ 4; placed on the hijacking network's country |
| `news_events` | GDELT 2.0 export | 15 min | ~500 / 6 h | **city precision only**, conflict classes, ≥ 3 mentions; every point says machine-coded. The GEO API is dead (404 on its own example), the DOC API throttles below its stated limit |
| `ports` | NGA World Port Index, embedded | static | 2,951 | 135 large / 282 medium / 744 small / 1,784 very small; draft, max vessel, shelter, what is ashore |
| `traffic_cameras` | LTA Singapore, Vegagerðin | 5 min | 508 | official road cameras; the tooltip shows the current still. Infrastructure, not people |
| `markets` ⧉ | Yahoo chart, CoinGecko | 15 min | 7 gauges | **a strip, not marks** — S&P, VIX, Brent, gold, DXY, 10-yr, BTC with 7-day bars |
| `prediction_markets` ⧉ | Polymarket, geopolitics tag | 15 min | 12 gauges | odds with a week of history; change shown in points, not percent |
| `headlines` ⧉ | BBC, Guardian, France 24, DW, UN News, ReliefWeb, + Reuters/AP/Al Jazeera/CNN via Google News | 10 min | 60 | round-robin across ten desks; duplicates and " - Source" suffixes stripped |
| `emissions` | Climate TRACE | 24 h | 1,800 | top 300 per point-like sector; **five-year series per facility**; land-use sectors excluded — their centroid is the middle of a country |
| `eu_weather_alerts` | Meteoalarm CAP, 38 countries | 15 min | ~60–200 | yellow+ only; **no coordinates upstream** — regions geocoded by name once, ~75% placeable, the rest counted |
| `dams` | Wikidata (SPARQL) | weekly | 6,701 | height read **with its unit** — 156 record feet; one row per *statement*, so deduped |
| `datacenters` | PeeringDB | 24 h | 5,256 | of 5,861 — `latitude` is nullable, ~600 were never geocoded |
| `power_plants` | WRI Global Power Plant DB | 24 h | 3,245 | 12 MB CSV; filtered ≥500 MW **+ all nuclear** from 34,936 |
| `aurora` | NOAA SWPC OVATION | 5 min | 2,831 | 65,160-cell grid cut at ≥10%; longitude is **0–359 and comes first** |
| `submarine_cables` | TeleGeography | 24 h | 1,925 + 728 routes | 14,205 route vertices; 306 cables pre-split at the antimeridian |
| `gvp_volcanoes` | **Wikidata** (was Smithsonian GVP) | 24 h | 1,599 | GVP's own service now answers **503 behind a bot wall** — a browser agent does not get through either. Wikidata carries the same GVP volcano number (P1886), so the `usgs_volcano_alerts` join still works |
| `airports` | OurAirports | 24 h | 1,173 | `large_airport` only, from 86,042 |
| `nifc_wildfires` | NIFC / WFIGS | 10 min | 416 | acreage + containment; separates wildfire from prescribed burn |
| `usgs_volcano_alerts` | USGS HANS | 15 min | 5 | **no coordinates** — joined to GVP by `vnum` |
| `emsc_quakes` | EMSC seismicportal | 5 min | 500 | depth is **already negative** in `coordinates[2]`, unlike USGS |
| `nasa_eonet` | NASA EONET v3 | 30 min | 200 | mixes Point and Polygon geometries |
| `usgs_quakes` | USGS all-day GeoJSON | 5 min | 196 | |
| `sigmets` | NOAA AWC `isigmet` + `airsigmet` | 10 min | 139 | aviation hazard **areas** — publishes a mark at the centre and the outline as a route. `geom: "AREAS"` (plural) hands back a list OF rings instead of a ring; decoding straight into a vertex slice drops the whole international endpoint on the one message that uses it |
| `storm_reports` | NOAA SPC `today.csv` | 10 min | 56 | **three CSVs concatenated** — tornado, wind, hail — each with its own header row. Hail is in **hundredths of an inch**; times are bare HHMM against a **12Z-to-12Z convective day**, so anything before 12Z is the next calendar date |
| `tsunami` | NTWC (PAAQ) + PTWC (PHEB) Atom | 2 min | 2 | **W3C basic geo, not GeoRSS**. Level comes from the summary's `Category:` field — every message's glossary names all four levels, so reading the prose reports a routine no-danger statement as a warning. Each centre keeps exactly one message up until the next, which can be weeks |
| `satellites` | CelesTrak, **11 groups** | 10 s | ~12,000 | ships orbital *elements*, not positions — propagated in the browser; every object carries a constellation |
| `ukraine_frontline` | DeepStateMap | 30 min | 513 + 116 outlines | **volunteer OSINT, labelled as such.** Trilingual names `UA /// EN /// key` — classify on the key, never the text. An editorial layer (Karelia, Kaliningrad, Estonian districts as "occupied") shares the namespace and is dropped by key |
| `space_weather` | NOAA SWPC | 5 min | desk gauges | Kp with 48 h series, solar wind, storm-grade alerts. The Kp endpoint **no longer serves CSV-in-JSON**; both shapes handled |
| `censorship` | OONI aggregation | 1 h | 43 countries | `openvpn` is **100% anomalous worldwide** and `torsf` 71% — broken tests, not censorship; a live baseline guard drops any test that fails that way. Countries with zero confirmed blocks (PK, BY, AZ) enter on app-unreachability |
| `felt_reports` | EMSC testimonies | 5 min | 88 | ranked by who **felt** it, not magnitude. Depth is **positive** here (mirror of `emsc.go`). Max intensity is mis-clicks; median only |
| `botnet_c2` | URLhaus + Feodo | 1 h | 168 | **Feodo Tracker is dormant** — "datasets are currently empty", 11 rows in a year. URLhaus online payloads carry the layer; tag denylist (`elf`, `ua-wget` are not families) |
| `faa_tfr` | FAA TFR list + detail XML | 15 min | 98 + 121 rings | real filed geometry from `download/detail_*.xml` (the `save_pages/` path is the old site, 404). **codeTimeZone is not the timestamp zone**; values are already UTC. `FL` is a flight level, not feet |
| `water_levels` | NOAA CO-OPS | 20 min | 60 gauges | observed − predicted = surge. **212 requests in 44 s earned a client-wide 403** with no Retry-After; paced at 1.5/s. Predictions are astronomy — cached 6 h |
| `food_dependence` | FAOSTAT bulk | 24 h | 166 countries | cereal import dependency ratio, ten windows. **The FAOSTAT API is dead** (521 / 401); the S3 bulk zip is keyless. "Micronesia" is both a country and a region aggregate |
| `sovereign_debt` | World Bank IDS | 24 h | 118 countries | debt service % exports + creditor shares. Creditor codes answer **HTTP 200 with an error envelope** on the 2-D endpoint; the 4-D `/sources/6/` endpoint is required |
| `governance` | World Bank WGI | 24 h | 214 countries | political stability + 5-year change. Codes renamed to `GOV_WGI_<XX>.EST`; old ones return **200 with an empty array**. Blank ISO here = territory, not aggregate (would have lost Taiwan) |
| `mineral_concentration` | World Mining Data XLSX | 7 d | 39 marks | per-country share ≥ 5% + market HHI. China 98.6% gallium, DR Congo 74.5% cobalt. XLSX parsed with `archive/zip` + `encoding/xml`, no dependency |
| `eez` | Marine Regions v12 WFS | 7 d | 285 zones + 2,349 lines | 21 joint regimes, 35 overlapping claims, 80 unsettled lines. Simplified to 0.002° (34,562 vertices). "No legal or navigational authority; depiction is not recognition" on every mark |
| `river_basins` | Natural Earth 10m | 7 d | 168 rivers | riparian states **derived from geometry**. Reaches carry local names — Danube/Donau, Mekong/Lancang, the Nile is five names — so canonical names come from an alias table |
| `electricity_mix` | Ember yearly CSV | 24 h | 196 countries | fossil share + net import share of demand. Preliminary-year "Other fossil" goes **negative** as a residual; such years fall back |
| `ioda_outages` | IODA (Georgia Tech) | 10 min | ~23 | country AND region. `from`/`until` must be absolute unix or it hangs; server hangs on **TLS 1.3** (capped to 1.2 for this host); default `limit=500` on an ascending stream drops the **newest** alerts |
| *(join)* screening list | US Consolidated Screening List | 20 h | 26,152 entities | joined onto `ais_vessels` (IMO, then MMSI) and both ADS-B layers (registration). **572 non-vessel entries carry IMO *company* numbers** — only `type == "Vessel"` feeds the index. Names never matched |
| *(overlays)* | NASA GIBS | daily | 5 rasters | VIIRS nightlights, Black Marble, sea ice, true colour, GPW population. GIBS is `{z}/{y}/{x}`; the common nightlights layer (`_ENCC`) **stopped in July 2023** |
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

## 📋 Backlog — by category

**Nothing here is ruled out.** An earlier revision of this file called these
"out of scope"; that was the author's framing, not a product decision, and it
was wrong — the product is real-time intelligence across every category, with
the layer panel grouped so breadth does not become clutter. The only exclusions
on record are **USGS Water** and **OpenAQ** (bare sensor readings with no event
semantics). Everything below is to be verified with a real request and added.

The notes are what each one needs, not why it is skipped.

| Source | What it needs |
|---|---|
| **AISStream vessels** | WebSocket, not polling. Genuinely different pattern — deserves its own session. Handler exists in the private repo. |
| **Telegram channels** | Unofficial endpoints (`t.me/s/<channel>` HTML) that IRONSIGHT admits "may break without notice" — build with that expectation, and a loud failure mode. |
| **Google Photorealistic 3D Tiles** | **Paid**, per user. Needs a billing decision first. |
| **CCTV** | Singapore LTA and Iceland are built. Taiwan (TDX), Ireland (TII) and Austria (ASFINAG) need free keys — see KEYS_TODO.md. |
| **KiwiSDR · OpenMHZ · Meshtastic · APRS** | Receiver and system locations are points; APRS needs a key. |
| **Shodan** | The search API is paid; **InternetDB** is keyless per-IP and enough to enrich the cyber layers. |
| **Sentinel-1 SAR / OPERA / EGMS** | Needs NASA Earthdata auth and heavy processing. Belongs to the archive phase. |
| **Sentinel-2 imagery** | Belongs to the archive phase — reading COGs client-side, not polling. |
| **Tor exits · Spamhaus DROP · abuse.ch · ransomware.live · CISA KEV · NVD** | IP-keyed feeds need geolocation (ip-api, 45/min) and a **Cyber** group in the panel. KEV/NVD carry no location — vendor-level, a HUD list rather than marks. |
| **Yahoo Finance · CoinGecko · Polymarket · FRED · World Bank** | Not map points — an **Economy** strip/HUD with time series. Polymarket's geopolitical odds are the most intelligence-shaped. FRED needs a key. |
| **ACLED · UNHCR · WHO DON** | UCDP is built. ACLED is blocked by its EULA and a 403, not by us. UNHCR and WHO are country-level → the geocoder places them. |
| **News RSS · GDELT GEO · Reddit · Telegram** | A **News** group. GDELT GEO gives geojson points per hour; RSS needs a place-name extraction step to reach the globe. |
| **DeepState Map · Neptun · Tzeva Adom · alerts.in.ua** | Single-conflict feeds, high value while those conflicts run. alerts.in.ua needs a token; Tzeva Adom may be geo-blocked. |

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

### Blocked by their server, not by us

- ~~**World Port Index** (NGA)~~ — their server came back; the file is embedded in the binary (`internal/feed/data/`, public domain) and the `ports` layer reads it. Refresh by hand, per the comment in `ports.go`.
- **ransomware.live** — the free v2 API is documented and every path returns the site's
  404 page. PRO is free with registration → `RANSOMWARE_LIVE_API_KEY` in KEYS.md.
- **Ireland TII, Austria ASFINAG, Taiwan THB cameras** — key-gated, not broken: all three have free registration, listed in KEYS_TODO.md. Taiwan's freeway server times out from abroad but the official TDX API works with a key.
- **Al Jazeera, Reuters, AP, CNN** — their own feeds reset, are gone, answer 403 to non-browsers, or froze in 2023. All four are in the headlines strip through Google News RSS (`site:` queries, keyless).

### Backlog — 51, all wanted

See the category table above. These are to be added, grouped in the panel as
they land: **cyber** (Tor exits, DROP, abuse.ch, ransomware.live, KEV/NVD) ·
**economy** (Polymarket, CoinGecko, Yahoo/Stooq, World Bank, FRED) · **news**
(GDELT GEO, RSS, Reddit, Telegram) · **conflict** (DeepState, Neptun, Tzeva
Adom, alerts.in.ua, UNHCR, WHO DON, sanctions) · **CCTV** (official public
traffic-camera APIs first) · **radio** (KiwiSDR, OpenMHZ, Meshtastic, APRS) ·
**archive phase** (Sentinel-1/-2, OPERA, EGMS, Earth Engine, Resource Watch) ·
**paid, pending a decision** (Google 3D Tiles, Shodan search).

### Excluded by decision — 2

**USGS Water** and **OpenAQ** — bare sensor readings with no event semantics.
