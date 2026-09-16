# API keys and credentials

Which sources need credentials, where to get them, and what each unlocks.

**Nothing currently running needs a key.** All four live feeds — `usgs_quakes`,
`adsb_military`, `gdacs_disasters`, `nasa_eonet` — are keyless. That is deliberate: it
keeps the project runnable by anyone who clones it.

> **Never commit a key.** Read them from the environment only. The private geo repo shipped
> six live credentials as *default values* in code — they had to be purged from all 509
> commits with `git filter-repo`. Do not repeat that here. `.env` is gitignored.

---

## Status — what is held, what is still needed

Updated 2026-09-06.

**Held and wired in** (`.env`, gitignored):

| Key | Powers | State |
|---|---|---|
| `FIRMS_MAP_KEY` | `firms_fires` — global active fires | **live**, 11,433 detections |
| `GFW_API_KEY` | **Global Fishing Watch** — AIS gaps, encounters, loitering | **live** |
| `AISSTREAM_API_KEY` | Live vessel positions | **live**, ~9,000 tracked |
| `TOMTOM_API_KEY` | Street traffic | held, not yet wired |
| `ACLED_USERNAME`/`_PASSWORD` | Armed conflict events | **blocked upstream** — see below |
| `CLOUDFLARE_API_TOKEN` | `internet_outages` — shutdowns, cable cuts, traffic drops, with each country's 7-day traffic curve | **live**. Token template *Read Cloudflare Radar data*, nothing more |
| `SPACETRACK_USER` / `_PASS` | `reentries` — predicted re-entries with impact point and window (TIP) | **live**. Login, not a key; 3 requests per half hour against a 300/h limit. Bulk catalogue is NOT redistributed, per their agreement |
| `THREATFOX_AUTH_KEY` | `malware_c2` — botnet C2 servers, geolocated, with malware families | **live**. Same key serves URLhaus and MalwareBazaar, not yet wired |
| `RANSOMWARE_LIVE_API_KEY` | `ransomware` — victims by country, 7 days, with groups and sectors | **live** (PRO tier, free) |
| `FRED_API_KEY` | `macro` — five US series on the desk: DGS10, T10Y2Y, FEDFUNDS, DCOILWTICO, DTWEXBGS | **live**. Exactly the series named in the key request |
| `N2YO_API_KEY` | satellite passes and metadata | **held, not wired** — everything it serves already comes from CelesTrak and Space-Track; no reason to spend its quota duplicating a layer |
| `APRS_FI_API_KEY` | APRS positions | **held, not wired** — their API answers one callsign at a time and forbids bulk pulls; a global APRS layer needs the raw APRS-IS network instead |
| `REDDIT_*` | r/worldnews for the headlines strip | **declined by Reddit, 2026-09-15** — form refusal citing the Responsible Builder Policy, no specifics. See KEYS_TODO.md; not re-applying, and nothing depends on it |

> **All three arrived through a chat transcript and should be rotated.** The
> Global Fishing Watch token's payload also names the `Taiyo` application — the same one whose
> credentials were purged from this repository's history — and it does not expire
> until 2036.

**Optional — the feed works without it:**

| Key | Powers | Without it |
|---|---|---|
| `PEERINGDB_API_KEY` | `datacenters` — 5,256 facilities | Runs anonymously. PeeringDB quotas anonymous bulk reads hard: their own 429 reads *"Request was throttled. Expected available in 56 minutes. Authenticate for less restrictions."* One pass a day fits inside the anonymous quota; several in an hour do not. Free — log in at peeringdb.com, Profile → API Keys. |

**Free with registration — one form each:**

| Key | Unlocks |
|---|---|
| `RANSOMWARE_LIVE_API_KEY` | ransomware.live **PRO** (free, 500k calls/month) — victims by country, groups, recent attacks. The public v2 API is documented but every path now returns the site's 404 page. Register at [my.ransomware.live](https://my.ransomware.live). |
| `THREATFOX_AUTH_KEY` | abuse.ch ThreatFox / URLhaus / MalwareBazaar IOCs — now require a free Auth-Key |
| `ALERTS_IN_UA_TOKEN` | alerts.in.ua — Ukraine sirens, the official API (Neptun mirrors the same data keyless) |

**Still needed, in the order they would pay off:**

| Key | Unlocks | Effort once held |
|---|---|---|
| `OPENSKY_CLIENT_ID` / `_SECRET` | **All** civil aircraft, not just the ~150 military ones `adsb_military` sees | Small — one REST source, but OAuth2 token refresh is new plumbing |
| `EARTHDATA_*` | Sentinel-1 SAR, OPERA flood/deformation products | Archive phase; heavy processing |
| `CDSE_*` | Sentinel-2 optical imagery | Archive phase |
| `CLOUDFLARE_API_TOKEN` | Internet outage detection by country | Small; the registry wrongly listed this as keyless |
| `TOMTOM_API_KEY` | Street-level traffic | Small, but the free daily cap makes a global poll impractical |

### ACLED is blocked on an account entitlement, not on code

There is **no static API key**. You POST username and password to
`https://acleddata.com/oauth/token` and receive a Bearer token that **expires in
24 hours**, plus a refresh token — so any client must manage refresh itself.

That part works: the token issues with HTTP 200. But `GET /api/acled/read` then
returns **403 `{"message":"Access denied"}`**, which means API access has not
been granted to the account. It is a separate entitlement, requested through
myACLED; organisations needing more than the base tier email ACLED directly.

**Nothing in this repo can work around it**, and the source is deliberately not
written until it can be verified against real data — the verify-first rule has
caught six schema traps on this project so far.

**Explicitly not needed:** every source now live runs keyless except FIRMS.
That is 16 of 17 feeds with no credential at all, which is the property worth
protecting as more are added.

---

## Free, worth getting

| Source | Unlocks | Where | Notes |
|---|---|---|---|
| **OpenSky Network** | All civil + military aircraft globally | [opensky-network.org](https://opensky-network.org) → register → API clients | **OAuth2 client credentials now mandatory.** Shadowbroker flags a missing credential as critical-warn. The old anonymous endpoint is gone. |
| **NASA FIRMS** | Active fire / thermal anomalies, ~3 h latency | [firms.modaps.eosdis.nasa.gov/api/area](https://firms.modaps.eosdis.nasa.gov/api/area/) → register → MAP_KEY | Free including commercial use. |
| **AISStream.io** | Live global vessel positions, 25,000+ | [aisstream.io](https://aisstream.io) → API Keys | WebSocket, not REST. Check current terms for commercial use. |
| **NASA Earthdata** | Sentinel-1 SAR, OPERA products | [urs.earthdata.nasa.gov](https://urs.earthdata.nasa.gov) | Archive phase, not live. |
| **Copernicus CDSE** | Sentinel-1/2 imagery | [dataspace.copernicus.eu](https://dataspace.copernicus.eu) | OAuth2. Archive phase. |
| **ACLED** | Armed conflict event data | [acleddata.com](https://acleddata.com/data) | Free for research; check licence for commercial. |
| **Cloudflare Radar** | Internet outage detection | [dash.cloudflare.com](https://dash.cloudflare.com) → API Tokens | **Reclassified 2026-09-03.** The registry listed it keyless; the live endpoint returns HTTP 400 `9106 Missing X-Auth-Key, X-Auth-Email or Authorization` without a token. |
| **Global Fishing Watch** | Fishing effort, vessel events | [globalfishingwatch.org/our-apis](https://globalfishingwatch.org/our-apis/) | Handler exists in the private repo. |

---

## Free tier with a hard cap — watch the limit

| Source | Limit | Consequence |
|---|---|---|
| **TomTom Traffic** | Request cap on free tier | Street-level congestion. Cap is per day — a 2-minute poll across many tiles burns it fast. |
| **Sentinel Hub** | ~100 requests/month free | Effectively unusable at any real volume. Prefer Earth Search / CDSE. |
| **N2YO** | Rate-limited | CelesTrak is keyless and better for bulk TLEs. |

---

## Paid — not in phase 1

| Source | Cost model | What you lose without it |
|---|---|---|
| **Google Photorealistic 3D Tiles** | Per-request, scales with users | The photorealistic globe. **This is why gods-eye-view looks the way it does.** MapLibre + terrain is the free alternative and looks good, just not photoreal. |
| **Shodan** | Per-query credits | Exposed-device search. Deferred anyway. |
| **Planet / Maxar / commercial imagery** | Enterprise contracts | Sub-metre imagery. Not needed. |

---

## Dead endpoints — do not waste time

| Source | Status | Checked |
|---|---|---|
| **Meteoalarm** legacy Atom feed | **404 Not Found.** European weather alerts are unavailable until a replacement endpoint is identified. NWS covers the US only, so there is currently no EU alert coverage. | 2026-09-03 |

---

## Configuration

Read from environment variables. Never hardcode, never commit.

```bash
# .env — gitignored, never committed
OPENSKY_CLIENT_ID=
OPENSKY_CLIENT_SECRET=
FIRMS_MAP_KEY=
AISSTREAM_API_KEY=
TOMTOM_API_KEY=
CLOUDFLARE_API_TOKEN=
```

In Go, read them with a fallback and let a missing key **disable that feed rather than
crash the server**:

```go
key := os.Getenv("FIRMS_MAP_KEY")
if key == "" {
    log.Warn("FIRMS_MAP_KEY not set — skipping firms feed")
    // simply do not register the source
} else {
    reg.Add(feed.NewFIRMS(key))
}
```

That pattern means a fresh clone runs with four working feeds and no configuration, and
each key added lights up one more. It is also what the private repo now does after the
credential purge.

---

## Rotation

If a key ever reaches a commit, it is compromised — rotate it at the provider. Removing it
from the working tree is not enough; `git filter-repo` is needed to purge history, and even
then GitHub may retain unreferenced objects.
