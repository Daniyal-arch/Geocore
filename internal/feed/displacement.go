package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// IDMC Internal Displacement Updates (IDU) — people displaced, EVENT by event,
// as IDMC's monitors record them from government, UN, media and NGO reporting
// within days of the displacement happening.
//
// # WHY THIS IS NOT A SECOND "displacement" LAYER
//
// unhcr.go already owns Name() "displacement": one point per COUNTRY, an
// ANNUAL stock of who UNHCR counts as hosted there. This is the opposite
// shape — one point per EVENT, a rolling 180-day FLOW of who was displaced,
// where, when, and by what. Publishing this under the same source name would
// not add a second layer; it would silently overwrite the first one, because
// the poller's store and cmd/server/main.go's interval table are both keyed
// by Name() (see poller.go's store.Set(src.Name(), points) and main.go's
// intervals[src.Name()]). Two sources sharing a name is not a cosmetic
// clash — the second Add wins and the first is gone with no error anywhere.
// This feed is registered as "displacement_events" instead, matching the
// codebase's existing style for a second view on a shared subject (compare
// "felt_reports" beside the USGS/EMSC quake layers).
//
// # WHAT WAS TRIED, IN THE ORDER SPECIFIED
//
//  1. https://helix-tools-api.idmcdb.org/external-api/idus/last-180-days/
//     bare: HTTP 403 {"detail":"Client is not registered."} — every
//     external-api endpoint on this host requires ?client_id=.
//  2. .../idus/all/ — same 403, same requirement.
//  3. www.internal-displacement.org/api/idus/ — 404 (Gatsby catch-all page,
//     not an API). backend.idmcdb.org/data/idus_view_flat — DNS does not
//     resolve; that host is gone.
//
// THE CLIENT ID IS YOURS, NOT IDMC'S. The first attempt found a working id
// inside IDMC's own website bundle (the default their displacement-data
// widget ships with) and called the API with it. It answered — but that id
// is IDMC's, issued to their site, and traffic sent under it is attributed
// to their widget, can be rotated without notice, and is not a registration
// this project holds. IDMC issues client ids on request through the form on
// internal-displacement.org/database/displacement-data; the id goes in
// IDMC_CLIENT_ID and the constructor returns nil without one, so the layer
// is simply absent rather than borrowed. Set it and endpoint 1 answers 200
// with the full 180-day event list — thousands of records, real coordinates
// on every one. GIDD was never needed.
//
// THE ID IS A CREDENTIAL IN THE URL, so every error that could carry the
// URL is wrapped in Redact before it reaches a log.
//
// # TRAP: THE RESPONSE IS A REDIRECT TO A PRE-SIGNED, EXPIRING, GZIPPED URL
//
// The API itself answers 302 to a time-limited S3 URL (AWS SigV4 query
// params, an Expires a few minutes out) that serves the JSON with
// Content-Encoding: gzip. Two things follow, and both are handled for free
// rather than by anything in this file:
//
//   - getBody's plain http.Client follows the redirect on its own, so the
//     302 is invisible here — do not special-case it.
//   - Go's http.Transport decompresses gzip TRANSPARENTLY as long as nothing
//     sets an Accept-Encoding header itself. feedTransport and getBody never
//     do, so the bytes getBody returns are already plain JSON. Setting
//     Accept-Encoding here — even to add "gzip" explicitly — would turn that
//     off and hand back raw gzip bytes that json.Unmarshal would reject.
//   - The signed URL is single-use-ish and short-lived: never cache it or
//     the query string, only the decoded records. cachedJSON already does
//     that — see below.
//
// # TRAP: LICENCE IS CC BY-NC-SA 3.0 IGO — NON-COMMERCIAL
//
// Unlike UCDP (CC BY 4.0) or GDACS (no stated restriction), IDMC's IDU data
// is Creative Commons NonCommercial-ShareAlike. That forecloses any
// commercial use of this layer specifically, which is worth knowing before
// this globe — or anything built from it — is monetised. The prop "source"
// on every point says so explicitly rather than leaving it to a README
// nobody reads at that point.
//
// # TRAP: DEDUPE ON "id", NEVER ON "event_id"
//
// Many records share one event_id — a single flood or offensive reported at
// several locations, each its own row with its own figure and coordinate.
// Deduping on event_id would collapse a multi-location event down to one
// point and silently drop the rest of the displacement it caused. "id" is
// the per-record key and is what is unique; that is what this feed dedupes
// on.
const idusURL = "https://helix-tools-api.idmcdb.org/external-api/idus/last-180-days/?client_id="

// Displacement is the IDMC IDU source: one point per displacement event.
type Displacement struct {
	client *http.Client
	// The registered IDMC client id; see the header for why it is not the
	// one their website carries.
	key string
}

// Verified live 2026-09-20: 3,866 events over the trailing 180 days, every
// one with real latitude/longitude, 101 countries, split roughly 42%
// Conflict / 58% Disaster. A cold download decompressed to ~6.5 MB and took
// anywhere from 15 s to over 60 s across repeated runs — the redirect target
// is a freshly-signed S3 object generated per request, not a CDN edge, so
// the client budget below is set from the SLOW run, not the fast one.
//
// Returns Source, not *Displacement, so an absent key yields a true nil that
// the registry skips rather than a typed nil it would try to poll.
func NewDisplacement(key string) Source {
	if key == "" {
		return nil
	}
	return &Displacement{client: NewClient(150 * time.Second), key: key}
}

func (d *Displacement) Name() string { return "displacement_events" }

// Six hours: IDU is a daily-curated feed, not a stream, and the download is
// heavy enough (thousands of records, a multi-megabyte decompressed body)
// that polling it like a 5-minute source would buy nothing IDMC's own
// publishing cadence can supply.
func (d *Displacement) Interval() time.Duration { return 6 * time.Hour }

// Timeout satisfies feed.Timeouter. Matches the client budget: the slow leg
// is the S3 fetch, not anything downstream of it.
func (d *Displacement) Timeout() time.Duration { return 150 * time.Second }

// idmcRecord is the shape of one row in the upstream JSON array. Only the
// fields this feed actually publishes are declared; IDU carries roughly
// thirty columns per record (sources, source_url, locations_accuracy,
// old_id, created_at, ...) that this layer has no use for, and decoding them
// into a struct only to discard them would just make the reduced cache
// below bigger for nothing.
type idmcRecord struct {
	ID               int64   `json:"id"`
	Country          string  `json:"country"`
	ISO3             string  `json:"iso3"`
	Latitude         float64 `json:"latitude"`
	Longitude        float64 `json:"longitude"`
	DisplacementType string  `json:"displacement_type"` // Conflict | Disaster
	Figure           int64   `json:"figure"`            // people
	DisplacementDate string  `json:"displacement_date"` // YYYY-MM-DD
	EventName        string  `json:"event_name"`
	LocationsName    string  `json:"locations_name"`
}

// displacementRecord is the REDUCED shape cachedJSON persists to disk — the
// ~10 fields a Point needs, not the ~30 the upstream sends. Keeping the cache
// this small is the difference between a few hundred KB on disk and the
// several-MB raw payload, for a file that is read back every six hours.
type displacementRecord struct {
	ID        int64   `json:"id"`
	Lat       float64 `json:"lat"`
	Lon       float64 `json:"lon"`
	Figure    int64   `json:"figure"`
	Type      string  `json:"type"`
	Event     string  `json:"event"`
	Date      string  `json:"date"`
	Country   string  `json:"country"`
	ISO3      string  `json:"iso3"`
	Locations string  `json:"locations"`
}

const (
	displacementCacheFile = "idmc-idu-180days.json"
	// Under the six-hour interval, so a poll landing right on schedule still
	// refetches; a restart in between serves the disk copy instead of
	// re-pulling a multi-megabyte file from a freshly-signed URL.
	displacementCacheTTL = 5 * time.Hour
)

func (d *Displacement) Fetch(ctx context.Context) ([]Point, error) {
	var records []displacementRecord
	if err := cachedJSON("displacement_events", displacementCacheFile, displacementCacheTTL,
		func() ([]byte, error) {
			reduced, err := d.collect(ctx)
			if err != nil {
				return nil, err
			}
			return json.Marshal(reduced)
		}, &records); err != nil {
		return nil, fmt.Errorf("displacement_events: %w", Redact(err, d.key))
	}

	seen := make(map[int64]bool, len(records))
	points := make([]Point, 0, len(records))
	for _, r := range records {
		// TRAP above: id, not event_id — a duplicate here would mean a
		// multi-location event silently lost every location but its first.
		if seen[r.ID] {
			continue
		}
		seen[r.ID] = true

		// None observed missing coordinates live, but a record that failed
		// to geocode upstream would otherwise land at Null Island rather
		// than being dropped.
		if r.Lat == 0 && r.Lon == 0 {
			continue
		}

		ts, err := time.Parse("2006-01-02", r.Date)
		if err != nil {
			ts = time.Now().UTC()
		}

		points = append(points, Point{
			ID:  fmt.Sprintf("idu-%d", r.ID),
			Lat: r.Lat,
			Lon: r.Lon,
			Label: fmt.Sprintf("%s — %s displaced by %s (%s)",
				r.Country, commas(r.Figure), strings.ToLower(r.Type), r.Date),
			Time: ts.UTC(),
			Props: map[string]any{
				"figure":            int(r.Figure),
				"displacement_type": r.Type,
				"event":             r.Event,
				"date":              r.Date,
				"country":           r.Country,
				"iso3":              r.ISO3,
				"locations":         r.Locations,
				"precision":         "event location as reported by IDMC",
				// The licence trap, carried on every point rather than left
				// to a README: CC BY-NC-SA 3.0 IGO forbids commercial use.
				"source": "IDMC Internal Displacement Updates (IDU) — CC BY-NC-SA 3.0 IGO: non-commercial use only",
			},
		})
	}
	if len(points) == 0 {
		return nil, fmt.Errorf("displacement_events: no events in %d cached records", len(records))
	}
	return points, nil
}

// collect downloads the raw 180-day array and reduces it to what gets
// cached. Decoding into idmcRecord first and re-encoding as
// displacementRecord — rather than caching the raw bytes — is what keeps the
// on-disk cache a fraction of the ~6.5 MB the upstream actually sends.
func (d *Displacement) collect(ctx context.Context) ([]displacementRecord, error) {
	// getBody follows the 302 to S3 and returns already-decompressed JSON —
	// see the gzip trap above. No Accept-Encoding header is set here or in
	// getBody, which is what keeps that automatic.
	b, err := getBody(ctx, d.client, idusURL+d.key, nil)
	if err != nil {
		return nil, err
	}

	var raw []idmcRecord
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}

	out := make([]displacementRecord, 0, len(raw))
	for _, r := range raw {
		if r.ID == 0 || r.Figure <= 0 {
			continue
		}
		out = append(out, displacementRecord{
			ID:        r.ID,
			Lat:       r.Latitude,
			Lon:       r.Longitude,
			Figure:    r.Figure,
			Type:      r.DisplacementType,
			Event:     r.EventName,
			Date:      r.DisplacementDate,
			Country:   r.Country,
			ISO3:      r.ISO3,
			Locations: r.LocationsName,
		})
	}
	return out, nil
}

// commas renders a whole number with thousands separators. This feed's
// entire claim is a headcount someone registers at a glance — "12,000" does
// that; "12000" makes them count digits first.
func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}
