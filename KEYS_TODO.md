# Keys to obtain — one at a time

Every source below is built or ready to build and is waiting only on a credential.
All are **free**. Work down the list; put each key in `.env` under the name shown and
restart the server — nothing else changes, the layer appears.

Tick the box when the key is in `.env`. Never commit `.env`; it is gitignored.

## In the order they pay off

- [ ] **`PEERINGDB_API_KEY`** — datacenters run anonymously today on a quota that a
  few restarts an hour exhausts. One key removes the throttle permanently.
  → [peeringdb.com](https://www.peeringdb.com) → log in → *Profile* → *API Keys*.

- [x] **`RANSOMWARE_LIVE_API_KEY`** — ransomware victims by country and group, recent
  attacks. Their free public API is documented but every path now returns the site's
  404 page; the PRO tier is free (500k calls/month) with registration.
  → [my.ransomware.live](https://my.ransomware.live) → sign up → API key.

- [x] **`THREATFOX_AUTH_KEY`** — abuse.ch ThreatFox, URLhaus and MalwareBazaar: live
  malware and C2 indicators with IPs to geolocate. One key serves all three.
  → [auth.abuse.ch](https://auth.abuse.ch) → sign up → *Auth-Key*.

- [ ] **`TDX_CLIENT_ID` / `TDX_CLIENT_SECRET`** — Taiwan's Transport Data eXchange:
  freeway and highway cameras across the island (the freeway bureau's own server times
  out from outside Taiwan; TDX is the official API and works).
  → [tdx.transportdata.tw](https://tdx.transportdata.tw) → register → *API keys*.

- [ ] **`TII_API_KEY`** — Ireland's road cameras and travel times (Transport
  Infrastructure Ireland). The open-data bucket answers 403 without a key.
  → [data.tii.ie](https://data.tii.ie) → register → key.

- [ ] **`ASFINAG_API_KEY`** — Austria's motorway cameras and traffic events.
  → [data.gv.at](https://www.data.gv.at) → ASFINAG datasets → request key.

- [ ] **`ALERTS_IN_UA_TOKEN`** — Ukraine's official siren API. Neptun already mirrors
  the same data keyless (the `ukraine_air_alerts` layer); this is the primary source.
  → [alerts.in.ua](https://alerts.in.ua) → *Get API token*.

- [ ] **`ENTSOE_API_KEY`** — European grid: load and generation per bidding zone,
  hourly, with time series. Registration then an email asking for API access.
  → [transparency.entsoe.eu](https://transparency.entsoe.eu) → register → email
  `transparency@entsoe.eu` with subject *Restful API access*.

- [x] **`FRED_API_KEY`** — US macro series (rates, spreads, oil inventories) for the
  Economy strip.
  → [fred.stlouisfed.org/docs/api/api_key.html](https://fred.stlouisfed.org/docs/api/api_key.html).

- [x] **`N2YO_API_KEY`** *(held; not wired — CelesTrak and Space-Track already cover it)* — satellite pass predictions and radio-frequency metadata,
  to enrich the satellites layer.
  → [n2yo.com/login](https://www.n2yo.com/login/) → *API* → generate.

- [x] **`SPACETRACK_USER` / `SPACETRACK_PASS`** — the authoritative catalogue behind
  CelesTrak, including decay and conjunction data.
  → [space-track.org](https://www.space-track.org) → create account.

- [x] **`APRS_FI_API_KEY`** *(held; not wired — the API is per-callsign only, no global layer)* — amateur-radio position reports worldwide (APRS).
  → [aprs.fi](https://aprs.fi) → *My account* → API key.

- [x] ~~**`REDDIT_CLIENT_ID` / `REDDIT_CLIENT_SECRET`**~~ — **declined, 2026-09-15**, and
  not worth re-applying now. Reddit's Data Team sent the form decline: "not in
  compliance with Reddit's Responsible Builder Policy and/or lacks necessary
  details", with no specifics. Two likely reasons: the account was a day old with
  no history, and "read post titles into a news strip" offers Reddit nothing a
  plain RSS feed does not.

  **Not a loss.** The headlines strip already carries ten desks — BBC, Guardian,
  France 24, DW, UN News, ReliefWeb, Reuters, AP, Al Jazeera, CNN — and r/worldnews
  would mostly link to those same stories one hop removed. Nothing depends on it.

  If revisited: let the account age, then reapply with a live public URL for the
  globe and the honest benefit — it sends readers back to Reddit threads — which is
  only persuasive once there is a running site to point at. Re-submitting the same
  application from the same account gets the same letter.

## Needs an email, not a key

- [ ] **airplanes.live** — a second ADS-B aggregator. Their API answers 403 with
  *"Your email MUST be sent to contact@airplanes.live"*. One email, stating
  non-commercial use and this repo's URL.

- [ ] **OpenSky** — you hold credentials, but their terms require **written
  permission** for operational or public use. Email `contact@opensky-network.org`
  before the civil-aircraft layer faces the public.

- [ ] **adsb.fi** — asks for non-commercial use and attribution with a link. Already
  attributed in the layer; an email is a courtesy.

## Already held (see `KEYS.md`)

`FIRMS_MAP_KEY` · `GFW_API_KEY` · `AISSTREAM_API_KEY` · `TOMTOM_API_KEY` ·
`OPENSKY_CLIENT_ID/_SECRET` · `CLOUDFLARE_API_TOKEN` · `ACLED_USERNAME/_PASSWORD`
(blocked by ACLED's own terms, not by us).

**Rotate the first five** — they passed through a chat transcript.
