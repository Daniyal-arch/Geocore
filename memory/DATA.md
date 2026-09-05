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

## Live now — 10 sources

| Feed | Interval | Notes |
|---|---|---|
| `usgs_quakes` | 5 min | Global M2.5+, all US events |
| `emsc_quakes` | 5 min | **Added 2026-09-05.** Euro-Med coverage USGS misses |
| `gvp_volcanoes` | 24 h | **Added 2026-09-05.** Smithsonian GVP, 1,214 Holocene |
| `adsb_military` | 15 s | adsb.lol, volunteer-funded — do not poll faster |
| `satellites` | 10 s | TLE cached 6 h, propagated locally |
| `nasa_eonet` | 30 min | Mixed Point/Polygon geometries in one array |
| `gdacs_disasters` | 15 min | Needs 60 s timeout (`Timeouter`) |
| `nws_alerts` | 5 min | US only; rejects a `limit` param |
| `tropical_cyclones` | 30 min | NHC — Atlantic/E-Pacific only, often legitimately 0 |
| `rocket_launches` | 1 h | Launch Library 2.2.0 |

## Verified 2026-09-05, not yet built

Endpoints confirmed with a real request on the date shown. **Do not re-verify —
go straight to code.**

| Source | Status | Size | Why not built yet |
|---|---|---|---|
| Submarine cables | 200 | 744 KB | LineStrings. `Point` cannot hold a route — needs a `Path` concept in the store |
| Cable landing points | 200 | 361 KB | Points, ready to build. Pairs poorly with cables absent |
| WRI power plants | 200 | **12 MB** CSV, ~35k | Blocked on the payload problem below |
| USGS volcano alerts | 200 | 3.3 KB | Elevated US volcanoes + colour codes. Small, high signal — good next pick |
| NOAA SWPC Kp | 200 | 4.6 KB | Global scalar, no location. Needs a non-map model |
| GBFS index | 200 | 219 KB | Two-stage crawl: index, then per-city station endpoints |

**Dead / changed since the registry was written:**
- TeleGeography GitHub raw paths → **404**. The live `submarinecablemap.com/api/v3/`
  paths work; use those.
- Launch Library **`2.3.0` does not exist** — 404. `2.2.0` is current.
- GVP WFS `Smithsonian_VOTW_Eruptions1960` typeName → 400. Only the Holocene
  volcano layer was confirmed working.
- Meteoalarm legacy feed → 404 (EU alerts still uncovered; NWS is US only).
- Cloudflare Radar → now requires auth. Moved to [KEYS.md](../KEYS.md).

## The blocker for large static layers

**The frontend fetches every point of every source every 10 seconds.** At ~1,000
points that is fine. Power plants alone is 35,000, and the browser would re-pull
multiple megabytes on every refresh forever.

Nothing about power plants changes minute to minute, so the poll is the wrong
shape entirely. Needs one of:

1. A `Static` marker on `Source` so the frontend fetches it **once**, or
2. Frontend use of the existing `/feeds/{source}/bbox` for heavy layers.

**Decide this before adding any source over ~5,000 points.** It is the gate on
power plants, datacenters, dams, cables and GBFS — five of the remaining items.

## Schema traps found by verifying first

Each of these would have been a silent wrong-data bug:

- **USGS vs EMSC depth sign.** USGS: `coordinates[2]` is positive km, must be
  negated. EMSC: already negative (`-7.0` alongside `depth: 7.0`). Negating both
  puts every European quake into the sky.
- **GVP `Last_Eruption_Year` is negative for BC.** −8300 means 8300 BC.
- **GVP `Geological_Summary`** is a multi-paragraph essay per volcano. Decoding
  it would turn 1,214 points into megabytes of prose the globe never shows.
- `adsb.lol` `alt_baro` is an int *or* the string `"ground"`.
- NHC `movementDir` is an int, not a string; `latitudeNumeric`/`longitudeNumeric`
  already exist, so hemisphere parsing is unnecessary.
- Launch Library `mode=list` returns `pad` as a bare string, not an object.

## Fixed 2026-09-05: hourly feeds had no retry

`rocket_launches` looked permanently dead. The upstream was **fine** — curl
returned 200 in 1.9 s. The log showed `unexpected EOF` and `TLS handshake
timeout`: transient transport blips, with nothing to catch them.

The cost of a blip scales with the interval. A 10-second feed heals on the next
tick; an **hourly** feed stays empty for an hour off one dropped connection. The
poller now retries 3× with a 3 s backoff and a **fresh context per attempt** —
reusing the context gives the retry the exhausted deadline of the first try, so
it fails instantly and looks like a real upstream failure.

Related: the frontend used to read the feed list **once** at startup and drop any
feed still cold-starting, permanently. It now re-reads every cycle and lists all
feeds, with an "upstream down" badge separating *down* from *legitimately empty*.

## Ordering rule

Prefer a **new category** over more of an existing one. Volcanoes beat a third
quake feed because the globe had a volcano icon and no volcano data. Judge the
next pick by what the map cannot currently show.

Related: [[geocore-project]]
