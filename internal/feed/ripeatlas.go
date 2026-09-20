package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// RIPE Atlas — where the internet is being MEASURED FROM.
//
// Every network layer on this globe answers "what happened" — an outage, a
// botnet, a censorship block. This one answers a quieter but structural
// question: where is there an independent probe at all. RIPE Atlas is a
// global mesh of ~15,000 volunteer-hosted hardware and software probes that
// run active measurements (ping, traceroute, DNS, HTTP) on request; a
// country with a dozen probes has real, independent visibility into its own
// network reachability, and a country with one or none is dark to anyone
// outside its own ISPs. That absence is itself the finding — see
// probes_in_country below.
//
// Keyless, read-only, and the probe metadata (an approximate location, an
// ASN, a status) is published by RIPE NCC as public information about the
// network, not about the probe's host; nothing here is a person's address.
//
// # PAGINATION
//
// `GET /api/v2/probes/?status=1&page_size=500` answers the standard DRF
// envelope — {count, next, previous, results} — and honours page_size up to
// 500, confirmed by probe. status=1 is "Connected": the ~15,000 probes
// actually online right now, not the larger historical roster of probes
// that were plugged in once and never again.
//
// # THE COORDINATE IS DELIBERATELY COARSENED
//
// RIPE truncates every probe's geometry to roughly 1 km before publishing
// it, a stated privacy measure for a probe that is very often somebody's
// home router. This layer draws that coarsened point and says so on every
// mark — it is a real place to city-block precision, not a proxy or a
// guess, but never treated as a street address.
//
// # RIGHTS
//
// RIPE Atlas probe metadata, RIPE NCC. Public measurement infrastructure —
// see https://atlas.ripe.net/docs/.
const (
	ripeProbesURL  = "https://atlas.ripe.net/api/v2/probes/?status=1&page_size=500&fields=id,geometry,country_code,asn_v4,is_anchor,is_public,tags"
	ripeMaxPages   = 40 // ~15,000 probes / 500 per page ≈ 31; headroom for growth
	ripeCacheFile  = "ripe_atlas_probes.json"
	ripeCacheTTL   = 5 * time.Hour
	ripeProvenance = "RIPE Atlas, RIPE NCC — probe metadata is public"
)

type ripeGeometry struct {
	Coordinates [2]float64 `json:"coordinates"` // [lon, lat]
}

type ripeTag struct {
	Name string `json:"name"`
}

type ripeProbeRaw struct {
	ID          int          `json:"id"`
	Geometry    ripeGeometry `json:"geometry"`
	CountryCode string       `json:"country_code"`
	ASNv4       int          `json:"asn_v4"`
	IsAnchor    bool         `json:"is_anchor"`
	IsPublic    bool         `json:"is_public"`
	Tags        []ripeTag    `json:"tags"`
}

type ripeProbesPage struct {
	Next    string         `json:"next"`
	Results []ripeProbeRaw `json:"results"`
}

// ripeProbe is the REDUCED, cached shape — one flat record per probe rather
// than the DRF envelope, so a cache hit skips straight to building points.
type ripeProbe struct {
	ID          int      `json:"id"`
	Lat         float64  `json:"lat"`
	Lon         float64  `json:"lon"`
	CountryCode string   `json:"cc"`
	ASN         int      `json:"asn"`
	IsAnchor    bool     `json:"anchor"`
	Tags        []string `json:"tags"`
}

type RIPEAtlas struct {
	client *http.Client
}

// Verified live 2026-09-20: 31 pages, 15,053 connected public probes.
func NewRIPEAtlas() *RIPEAtlas {
	return &RIPEAtlas{client: NewClient(60 * time.Second)}
}

func (r *RIPEAtlas) Name() string { return "ripe_atlas" }

// Five hours: the connected-probe roster shifts slowly — a probe going
// offline or a new one being plugged in is a matter of days, not minutes.
func (r *RIPEAtlas) Interval() time.Duration { return ripeCacheTTL + 30*time.Minute }

// Timeout covers roughly 30 sequential page fetches at a few hundred
// milliseconds each, plus real headroom for a slow day.
func (r *RIPEAtlas) Timeout() time.Duration { return 3 * time.Minute }

func (r *RIPEAtlas) Fetch(ctx context.Context) ([]Point, error) {
	var probes []ripeProbe
	err := cachedJSON("ripe_atlas", ripeCacheFile, ripeCacheTTL, func() ([]byte, error) {
		return r.collect(ctx)
	}, &probes)
	if err != nil {
		return nil, fmt.Errorf("ripe_atlas: %w", err)
	}
	if len(probes) == 0 {
		return nil, fmt.Errorf("ripe_atlas: decoded to 0 probes")
	}

	// probes_in_country turns an isolated dot into a comparison: "one of
	// three" reads very differently from "one of eleven hundred".
	byCountry := map[string]int{}
	for _, p := range probes {
		if p.CountryCode != "" {
			byCountry[p.CountryCode]++
		}
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(probes))
	anchors := 0
	for _, p := range probes {
		if p.Lat == 0 && p.Lon == 0 {
			continue // never seen in practice, but Null Island is not a probe
		}
		kind := "probe"
		if p.IsAnchor {
			kind = "anchor"
			anchors++
		}
		props := map[string]any{
			"probe_id":          p.ID,
			"country_code":      p.CountryCode,
			"is_anchor":         p.IsAnchor,
			"kind":              kind,
			"probes_in_country": byCountry[p.CountryCode],
			"precision":         "coarsened by RIPE to about 1 km",
			"source":            ripeProvenance,
		}
		if p.ASN > 0 {
			props["asn"] = p.ASN
		}
		if tags := ripeTagSummary(p.Tags); tags != "" {
			props["tags"] = tags
		}
		points = append(points, Point{
			ID:    fmt.Sprintf("ripe-%d", p.ID),
			Lat:   p.Lat,
			Lon:   p.Lon,
			Label: ripeLabel(p, kind),
			Time:  now,
			Props: props,
		})
	}
	if len(points) == 0 {
		return nil, fmt.Errorf("ripe_atlas: %d probes, none with usable coordinates", len(probes))
	}
	slog.Debug("ripe_atlas: fetched", "probes", len(points), "anchors", anchors, "countries", len(byCountry))
	return points, nil
}

// collect walks every page and returns the REDUCED slice as JSON bytes —
// cachedJSON caches this reduced form, not the DRF envelopes it came from.
//
// DEDUPED ACROSS PAGES, AND MEASURED, NOT ASSUMED. A live pull produced a
// handful of ids (e.g. 61106, 1010444) on two different pages. ~30
// sequential requests take tens of seconds, during which RIPE's own
// ordering can shift a probe across a page boundary it already crossed —
// the collection is not a frozen snapshot, unlike a single-request source.
// A duplicate row is harmless data, only wrong if drawn twice.
func (r *RIPEAtlas) collect(ctx context.Context) ([]byte, error) {
	var out []ripeProbe
	seen := map[int]bool{}
	url := ripeProbesURL
	for page := 0; url != "" && page < ripeMaxPages; page++ {
		b, err := getBody(ctx, r.client, url, nil)
		if err != nil {
			return nil, fmt.Errorf("page %d: %w", page, err)
		}
		var pg ripeProbesPage
		if err := json.Unmarshal(b, &pg); err != nil {
			return nil, fmt.Errorf("page %d: decode %d bytes: %w", page, len(b), err)
		}
		for _, raw := range pg.Results {
			if !raw.IsPublic || seen[raw.ID] {
				continue // withheld by the probe's own host, or already collected on an earlier page
			}
			seen[raw.ID] = true
			tags := make([]string, 0, len(raw.Tags))
			for _, t := range raw.Tags {
				tags = append(tags, t.Name)
			}
			out = append(out, ripeProbe{
				ID:          raw.ID,
				Lat:         raw.Geometry.Coordinates[1],
				Lon:         raw.Geometry.Coordinates[0],
				CountryCode: raw.CountryCode,
				ASN:         raw.ASNv4,
				IsAnchor:    raw.IsAnchor,
				Tags:        tags,
			})
		}
		url = pg.Next
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("zero probes across %d pages — the endpoint or its shape has changed", ripeMaxPages)
	}
	return json.Marshal(out)
}

func ripeLabel(p ripeProbe, kind string) string {
	name := "Probe"
	if kind == "anchor" {
		name = "Anchor"
	}
	if p.CountryCode != "" {
		return fmt.Sprintf("%s %d (%s)", name, p.ID, p.CountryCode)
	}
	return fmt.Sprintf("%s %d", name, p.ID)
}

// ripeTagSummary keeps at most five tags — a probe can carry a couple dozen
// (IPv6 capability flags, stability badges), and a tooltip needs a flavour
// of the host's setup, not the full audit list.
func ripeTagSummary(tags []string) string {
	if len(tags) == 0 {
		return ""
	}
	cap := tags
	if len(cap) > 5 {
		cap = cap[:5]
	}
	return strings.Join(cap, ", ")
}
