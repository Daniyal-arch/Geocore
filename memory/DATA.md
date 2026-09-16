---
name: geocore-data-progress
description: geocore data corpus progress — which feeds are live, which are verified but unbuilt, which are blocked and why; the running ledger so no endpoint is ever re-verified twice
metadata:
  type: project
---

# Data progress ledger

The point of this file: **never verify the same endpoint twice, and never
re-litigate a deferral.** [FEEDS.md](../FEEDS.md) is the full 96-source registry;
this is the running state of the work against it.

Started 2026-09-02. Last updated **2026-09-05**.

## Live now — 15 sources

**Events** (transient, timestamped)

| Feed | Interval | Notes |
|---|---|---|
| `usgs_quakes` | 5 min | Global M2.5+, all US events |
| `emsc_quakes` | 5 min | Euro-Med coverage USGS misses |
| `nifc_wildfires` | 10 min | US incidents, acreage + containment |
| `usgs_volcano_alerts` | 15 min | **No coordinates of its own** — joins GVP by `vnum` |
| `adsb_military` | 15 s | adsb.lol, volunteer-funded — do not poll faster |
| `satellites` | 10 s | TLE cached 6 h, propagated locally |
| `nasa_eonet` | 30 min | Mixed Point/Polygon geometries in one array |
| `gdacs_disasters` | 15 min | Needs 60 s timeout (`Timeouter`) |
| `nws_alerts` | 5 min | US only; rejects a `limit` param |
| `tropical_cyclones` | 30 min | NHC — Atlantic/E-Pacific only, often legitimately 0 |
| `rocket_launches` | 1 h | Launch Library 2.2.0 |

**Standing** (catalogues, fetched daily)

| Feed | Count | Notes |
|---|---|---|
| `submarine_cables` | 1,925 pts + 728 routes | 1,940 segments, 14,205 vertices |
| `gvp_volcanoes` | 1,214 | Also builds the `vnum` → position index |
| `power_plants` | ~3,300 | **Filtered ≥500 MW + all nuclear** from 34,936 |
| `airports` | 1,173 | **large_airport only** from 86,042 |

## Line geometry — done 2026-09-05

`Route` + the optional `Router` interface now carry shapes that `Point` cannot.
**306 of the 728 cables arrive as more than one segment** — TeleGeography
pre-splits at the antimeridian — so segments are stored and drawn separately.
Joining them would draw a line across the planet 306 times. Served at
`GET /feeds/{source}/routes` (638 KB), fetched once by the client.

## Verified endpoints, not yet built

Confirmed with a real request on the date shown. **Do not re-verify — go
straight to code.**

| Source | Status | Size | Why not built |
|---|---|---|---|
| GBFS bikeshare index | 200 | 219 KB | Two-stage crawl over hundreds of city endpoints; needs a concurrency budget first |
| NOAA SWPC Kp | 200 | 4.6 KB | Global scalar, no location. Needs a non-map model |
| GVP weekly activity | 200 | 36 KB | RSS; would need name→`vnum` matching, which is exactly the fragile join `usgs_volcano_alerts` avoids |
| OurAirports medium tier | 200 | — | A further 4,108. Wants bbox loading, not a bigger blob |
| WRI plants <500 MW | 200 | — | A further ~31,700. Same |

**Dead / changed since the registry was written:**
- TeleGeography GitHub raw paths → **404**. Live `submarinecablemap.com/api/v3/` works.
- Launch Library **`2.3.0` does not exist** — 404. `2.2.0` is current.
- GVP WFS `Smithsonian_VOTW_Eruptions1960` typeName → 400.
- Meteoalarm legacy feed → 404 (EU alerts still uncovered; NWS is US only).
- ReliefWeb `v1` → **410 Gone**, `v2` → 403 without a registered appname.
- OpenAQ v3 → **401**, now requires an API key. Moved to KEYS.md.
- Cloudflare Radar → requires auth. In KEYS.md.

**Deliberately skipped** (asked for directly, 2026-09-05): USGS Water and OpenAQ
— bare sensor readings with no event semantics. A gauge height is a number at a
point, not something happening.

## Hard-won operational lessons

### The startup stampede
Every source polls once immediately at boot. That was fine with eight small JSON
feeds and **collapsed** the moment the registry included two 12 MB CSVs: the set
contended for one connection and half of them — USGS, EMSC, EONET, the wildfire
service — blew their deadlines and reported upstream failures that were entirely
self-inflicted. First polls are now staggered 2 s apart per source.

### A feed that has never completed does not appear in `/feeds`
The API lists from the store, and the store has no entry until the first poll
finishes. A slow first fetch therefore looks like a missing feed, not a pending
one. The frontend re-reads the feed list every cycle, so it appears on its own —
but do not be alarmed by a short count right after boot.

### Hourly feeds had no retry
`rocket_launches` looked permanently dead. The upstream was fine — curl returned
200 in 1.9 s. The log showed `unexpected EOF` and `TLS handshake timeout`:
transient blips with nothing to catch them. Cost scales with interval — a 10 s
feed heals on the next tick; an hourly feed stays empty for an hour. Now retries
3× with a **fresh context per attempt** (reusing it hands the retry an exhausted
deadline, so it fails instantly and looks like a real upstream failure).

### Three retries were the wrong answer to a throttle
The `datacenters` layer served zero points while the data had not changed all
day. The chain took four fixes and each one exposed the next:

1. A failed poll waited the **full interval** before trying again — 24 h here,
   a week for dams. The 3× retry above covers a dropped connection, not an
   outage. Fixed with a backoff that never exceeds the source's own interval.
2. The failure was **self-inflicted**: a 24 h feed re-downloads everything on
   every process restart, because the interval lives in memory. In development
   that is a full pull every few minutes, which is indistinguishable from abuse.
   Fixed with a disk cache — the same thing `satellites.go` already did for
   CelesTrak, whose 403 states the contract out loud.
3. That cache had a hole. **PeeringDB truncates mid-record and returns HTTP
   200** — measured at 201 KB and 654 KB into two different pages. Written to
   disk, that body is served for its whole TTL and fails to decode every time,
   which is strictly worse than no cache. Nothing is cached until it decodes.
4. The unbounded read is **refused outright**, not rate-limited in passing:
   `/api/fac?depth=0` → 429 while `&limit=1000` → 200, reproducibly, for the
   better part of an hour. Without paging the cache never gets its first
   success, so paging is not an optimisation here — it is the only way the
   layer is ever populated.

**And then the real lesson, which generalises to every feed:** the 429 body
said so all along.

```
Retry-After: 3400
{"message": "Request was throttled. Expected available in 56 minutes.
             Authenticate for less restrictions."}
```

The backoff was knocking at 1, 2, 4, 8 and 15 minutes — every one inside a
window the server had already named, each failing for a known reason and each
counting against the quota being waited on. **When an upstream says when to come
back, obey it; guess only when it does not say.** A 429 without `Retry-After` is
deliberately left on the generic backoff.

Reading the *body* and not just the status code is what found this, and also
what revealed a free API key lifts the quota — invisible behind a bare
`status 429`.

### The frontend re-fetched everything every 10 s
Fine at 1,000 points, absurd for a volcano catalogue that changes once a year.
`/feeds` now advertises `interval_seconds` and the client honours it, so standing
layers are pulled once and events keep ticking.

## Schema traps found by verifying first

Each would have been a silent wrong-data bug:

- **USGS vs EMSC depth sign.** USGS: `coordinates[2]` positive km, must be
  negated. EMSC: already negative (`-7.0` alongside `depth: 7.0`). Negating both
  puts every European quake into the sky.
- **GVP `Last_Eruption_Year` is negative for BC.** −8300 means 8300 BC.
- **367 of 1,214 volcanoes (30%) have no eruption year.** Omitting the key made
  "unknown" and "never erupted" byte-identical. Now emitted as explicit `null`.
- **GVP `Geological_Summary`** is a multi-paragraph essay per volcano — never decode it.
- **USGS volcano alerts carry no coordinates**, only `vnum`. Join on the published
  identifier; name matching would fail on the first "Mt." mismatch, silently.
- **NIFC caps at 2,000 features** and sets `exceededTransferLimit`. Truncation must
  NOT be returned as an error — the poller discards points when `Fetch` errors,
  so erroring would throw away 2,000 valid incidents to report a 2,001st exists.
- **CSV columns are looked up by name, never position.** An inserted upstream
  column would shift every index and produce plausible-looking nonsense.
- `adsb.lol` `alt_baro` is an int *or* the string `"ground"`.
- NHC `movementDir` is an int; `latitudeNumeric`/`longitudeNumeric` already exist.
- Launch Library `mode=list` returns `pad` as a bare string.
- **PeeringDB `latitude`/`longitude` are nullable** — ~600 of 5,861 facilities
  have never been geocoded. Decoded as plain `float64` they become 0,0 and put
  six hundred datacenters in the Gulf of Guinea. Pointers, and skip the nils.
- **Wikidata's short `wdt:P2048` height has no unit, and Wikidata does not
  normalise.** 156 dams record feet, one centimetres. Oroville reads as 770 m —
  it is 235 m, or 770 feet — and sorts above every genuine record on Earth. The
  unit needs the longer `p:/psv:` statement path and `wikibase:quantityUnit`.
  Sanity check for free: the tallest dam in the world is 305 m.
- **That statement path returns one row per STATEMENT, not per item.** Hoover
  Dam arrives three times at 376, 376 and 221.4 m. Dedupe by item URI, and keep
  the smallest plausible figure — the larger ones measure from a valley floor or
  foundation rather than the dam.
- **Wikidata models "unknown value" as a blank node**, so a numeric field can
  arrive as `http://www.wikidata.org/.well-known/genid/04ae4a61...`. It parses
  as neither a number nor an empty string.
- **A single-sensor feed dies quietly when that sensor does.** FIRMS' Suomi-NPP
  product answered 200 with a CSV header and NO ROWS, worldwide, while NOAA-20
  returned 9,646 detections in the same minute. Fetch every sensor, merge, and
  NAME the quiet ones in the log.
- **Smithsonian GVP's webservices are behind a bot wall**: every request, even
  GetCapabilities, returns **503** with an HTML "Smithsonian request
  verification" page after two minutes. A browser User-Agent does not help.
  Wikidata's P1886 carries the same GVP volcano number, so the catalogue and
  the `vnum` join both survive the move.
- **Wikidata P31 on a volcano is often "mountain" or "island".** Constraining
  the query with `?type wdt:P279* wd:Q8072` gives real volcano types and takes
  145 s against 7. Fetch cheaply and choose in code instead.
- **NOAA OVATION gives longitude FIRST and on 0..359**, not -180..180. Read
  naively the entire aurora appears over the Pacific.
- **Climate TRACE's `Sector` field holds the SUBSECTOR** ("oil-and-gas-production");
  the sector you filtered by is not echoed. Its top emitters overall are
  `net-forest-land` and `removals` — nations, with a centroid — not facilities.
  `limit=300` answers in 8 s; `limit=1000` timed out mid-stream at 90 s.
- **Meteoalarm alerts carry no coordinates** — an EMMA_ID and a region name per
  area, and the metadata API behind the ids is 401. Two languages per alert; the
  English block's `areaDesc` is what to geocode.
- **Nominatim jsonv2 names the OSM key `category`, not `class`.** A filter on
  `class` matches nothing, silently. And its top hit for "Kreis Nordfriesland -
  Küste" was a holiday apartment: accept only boundaries and administrative
  places, or a storm warning lands on a guesthouse.

## The remaining gate

The frontend pulls whole layers. `interval_seconds` fixed the *cadence* half of
that; the *size* half is still open, and it is why power plants ship at ≥500 MW
and airports at large-only. Both thresholds are editorial stopgaps.

**Bbox-scoped loading removes both**, and the endpoint already exists
(`/feeds/{id}/bbox`) — the frontend simply does not use it. That is the single
change that unblocks the full 34,936 plants, 86,042 airports, medium airports,
and GBFS.

## Ordering rule

Prefer a **new category** over more of an existing one. Volcanoes beat a third
quake feed because the globe had a volcano icon and no volcano data. Judge the
next pick by what the map cannot currently show.

Related: [[geocore-project]]
