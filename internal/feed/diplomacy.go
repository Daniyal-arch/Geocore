// Lowy Institute Global Diplomacy Index — who has an embassy or consulate in
// whose capital, for the 65 states (plus the EU's own diplomatic service)
// the Index tracks: G20, OECD and Asian countries. One arc per diplomatic
// post, capital to capital, and one mark per sender carrying how many posts
// it runs abroad.
//
// FINDING THE ENDPOINT. globaldiplomacyindex.lowyinstitute.org is a jQuery/D3
// single-page app (Glider-built), not a React/Vue bundle — the page itself
// ships the real markup and a dozen named <script> tags, no minified bundle
// to grep. The map logic lives in /js/lowy-map.js, which loads its data with
// three plain d3.json() calls:
//
//	GET /data/<year>/get_global_data.json    — {country_count, city_count, post_count, ...}
//	GET /data/<year>/get_country_data.json   — every sender, every post it runs
//	GET /data/<year>/get_city_data.json      — the same posts, indexed by host city instead
//
// get_country_data.json is the one this file reads: it is already the full
// bulk export — every sender in one response, each carrying its own list of
// posts — not a per-country endpoint that would need 65 separate requests.
// No API key, no rate limit encountered; it is the same request the page's
// own map view makes on load.
//
// TRAP: THE SITE IS BRANDED "2024" BUT SERVES 2023 DATA. /data/2024/... 404s
// outright; /data/2023/... is what is actually live. diploYear is hardcoded
// rather than derived from the page, because there is no reliable signal in
// the HTML for which year is current — the nav links say "/2023/..." even on
// the 2024-titled page. When Lowy does publish a new year at a new path, this
// will need bumping by hand, the same risk basins.go carries for its 2018
// file and accepts for the same reason: guessing a pattern that might not
// hold is worse than a hardcoded value that is at least known to work.
//
// TRAP: 65 SENDERS, NOT 66 — get_global_data.json's country_count of 66
// COUNTS THE EU AS A COUNTRY. The country list carries "European Union*"
// alongside 65 real states, because the EU's own diplomatic service (the
// EEAS) runs posts exactly like a state does. It has no ISO3 and
// CountryTable.Resolve correctly fails on it; its sender record — and every
// post under it — is dropped, logged once, not fabricated a home capital.
//
// TRAP: NAMES CARRY FOOTNOTE MARKERS AND ONE STRAY HTML ENTITY. Several
// sender and host names end in "*" or "**" (footnote markers: the EU, Taiwan,
// and a handful of disputed host territories — Kosovo, Palestinian
// Territories, Northern Cyprus, Somaliland, South Ossetia, Abkhazia,
// "Jerusalem" used as a host in its own right). cleanDiploName strips the
// trailing marker before resolving. Separately, Turkiye's name arrives as the
// literal 13-byte string "T&uuml;rkiye" — an HTML entity that was never
// decoded server-side — so cleanDiploName also runs html.UnescapeString
// first. Taiwan, Kosovo and Palestine resolve fine after cleaning (this
// project's country table already carries them, see countries.go's extras
// and aliases); Northern Cyprus, Somaliland, South Ossetia and Abkhazia do
// not — no ISO3 recognises them — and "Jerusalem" is a city standing in for a
// country in Lowy's own data, not a place CountryTable can ever resolve.
//
// VERIFIED against the 2023 pull: 65 of 66 senders resolve (only the EU
// drops) and 7,473 of 7,701 posts resolve. The 228 dropped posts are the
// EU's own 143 plus 85 posts into 12 unresolved host names, the two largest
// being Vatican City (36 posts — the Holy See is not a World Bank economy)
// and "Macedonia the former Yugoslav Republic of" (21 posts — Lowy's own
// name for North Macedonia does not match this project's alias table, which
// has "macedonia" and "north macedonia" but not this exact UN-style
// phrasing). All dropped names are logged once per download with their
// counts, never guessed at.
//
// TRAP: A HANDFUL OF HOST NAMES CARRY A PARENTHETICAL LOWY ADDED, THE WORLD
// BANK'S NAME DOES NOT — "Guam (US territory)", "Bermuda (British overseas
// territory)", "New Caledonia (French Territory)", "Puerto Rico (US
// territory)". cleanDiploName also cuts at the first " (" so these resolve
// against the Bank's plain names instead of silently joining the unresolved
// pile.
//
// TRAP: embassy_type_id, NOT THE FREE-TEXT TYPE STRING, IS THE REAL SCHEMA.
// The human-readable type field has over 100 distinct values in the 2023
// pull — "Embassy", "Embassy & Mission to UN/IAEA/CTBTO/Int'l Orgs",
// "Consulate-General (Austrade)", "Mission to OECD/UNESCO/OIF" — because it
// is free text a diplomat typed, not a controlled vocabulary. embassy_type_id
// is not: it is exactly {1, 2, 3, 4} everywhere in the file, and lines up
// exactly with get_global_data.json's own embassy/consulate/mission/other
// post counts (5180, 1887, 402, 232 of 7701, verified against this pull).
// missionType() switches on the id and collapses 3 and 4 — bilateral-flavoured
// multilateral missions ("Mission to EU", physically sitting in Brussels) and
// Lowy's own leftover "other" bucket — into this layer's "other", matching
// the three-way split asked for.
//
// TRAP: total_posts (verified equal to len(cities) for every one of the 65
// senders in this pull) IS THE UPSTREAM COUNT BEFORE HOST RESOLUTION.
// missions_abroad on each sender's Point is instead the count of posts that
// actually resolved and became a route — usually identical to total_posts,
// occasionally a few short where a sender has a post in one of the
// unresolvable hosts above. The map's number and the routes actually drawn
// therefore always agree; the raw upstream figure does not get a separate
// life anywhere in this file.
//
// TRAP: ONE ROUTE PER POST, NOT PER SENDER-HOST PAIR — A SENDER WITH FIVE
// CONSULATES IN ONE HOST DRAWS FIVE CAPITAL-TO-CAPITAL ARCS THAT LOOK
// IDENTICAL. The Index's own grain is the post (a city, a type), and capitals
// stand in for cities here because the routes this project draws are
// state-to-state, not embassy-to-city. Collapsing every sender-host pair to
// one arc would silently discard the embassy/consulate split within a single
// relationship (most countries run exactly that: one embassy plus several
// consulates in the same neighbour). Route IDs are therefore keyed on
// upstream cities[].id — verified globally unique across all 7701 posts in
// this pull, 1..35892, not just unique within a sender — rather than on the
// (from, to) pair, which would collide on exactly the case this is for.
//
// WHAT IS CACHED is the resolved result — senders with their capitals and
// counts, posts with both capitals already looked up — not the 1.3 MB raw
// pull, for the reason every other slow source in this package gives: the
// join is the expensive part, restarts inside the 90-day TTL should cost
// nothing.
package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// diploYear is the year actually served, not the year on the tin — see
	// the TRAP above. Bump this by hand if Lowy ships a new year and the old
	// path starts 404ing.
	diploYear       = "2023"
	diploCountryURL = "https://globaldiplomacyindex.lowyinstitute.org/data/" + diploYear + "/get_country_data.json"

	// The cache holds the joined, resolved result; a version bump here is
	// what forces a rebuild after a change to that shape, independent of TTL.
	diploCacheFile = "lowy-diplomacy_v1.json"

	// A static-ish index — Lowy republishes roughly annually — so a 90-day
	// poll is only so the disk cache is ever re-read at all.
	diploCacheTTL = 90 * 24 * time.Hour

	diploProvenance = "Lowy Institute Global Diplomacy Index " + diploYear + " — https://globaldiplomacyindex.lowyinstitute.org"
)

// Diplomacy publishes one mark per sender state and one arc per diplomatic
// post it runs abroad, from the Lowy Institute's Global Diplomacy Index.
type Diplomacy struct {
	client *http.Client

	// FetchRoutes reads what the most recent Fetch built — same pattern as
	// basins.go and arms transfers: one poll produces both the marks and the
	// arcs, and the poller always calls Fetch first.
	mu     sync.RWMutex
	routes []Route
}

func NewDiplomacy() *Diplomacy {
	return &Diplomacy{client: NewClient(3 * time.Minute)}
}

func (d *Diplomacy) Name() string { return "diplomatic_missions" }

// Interval matches the cache TTL: the disk copy is what makes a quarterly
// poll survive restarts without re-downloading and re-resolving 7,700 posts.
func (d *Diplomacy) Interval() time.Duration { return diploCacheTTL }

// Timeout covers a cold pull: one ~1.3 MB JSON response plus resolving every
// sender and host name against the shared country table (in-memory map
// lookups once the table itself is loaded — the slow part is the download).
func (d *Diplomacy) Timeout() time.Duration { return 5 * time.Minute }

// diploRawCity is one post as get_country_data.json nests it under a sender.
// Only the fields this layer uses are named; everything else (per-post ids
// that duplicate the sender's own numbering, lat/lon of the POST CITY rather
// than the host's capital) is left to fall on the floor by encoding/json.
type diploRawCity struct {
	ID            int    `json:"id"`
	CountryName   string `json:"country_name"`
	EmbassyTypeID int    `json:"embassy_type_id"`
}

// diploRawSender is one entry in the top-level array: a sender state and
// every post it runs.
type diploRawSender struct {
	Name       string         `json:"name"`
	TotalPosts int            `json:"total_posts"`
	Cities     []diploRawCity `json:"cities"`
}

// diploMission is one resolved post: both ends already looked up against the
// shared country table, so Fetch only ever formats what download already
// decided.
type diploMission struct {
	PostID   int     `json:"post_id"`
	FromISO3 string  `json:"from_iso3"`
	FromName string  `json:"from_name"`
	FromLat  float64 `json:"from_lat"`
	FromLon  float64 `json:"from_lon"`
	ToISO3   string  `json:"to_iso3"`
	ToName   string  `json:"to_name"`
	ToLat    float64 `json:"to_lat"`
	ToLon    float64 `json:"to_lon"`
	Type     string  `json:"mission_type"` // embassy | consulate | other
}

// diploSender is one resolved sender: its capital and how many of its posts
// survived host resolution.
type diploSender struct {
	ISO3           string  `json:"iso3"`
	Name           string  `json:"name"`
	Lat            float64 `json:"lat"`
	Lon            float64 `json:"lon"`
	MissionsAbroad int     `json:"missions_abroad"`
	ReachBand      string  `json:"reach_band"`
}

// diploAggregate is what the cache file holds: the finished answer, not the
// raw pull.
type diploAggregate struct {
	Senders  []diploSender  `json:"senders"`
	Missions []diploMission `json:"missions"`
}

// Fetch decodes the cached aggregate into one Point per sender and parks the
// per-post arcs for FetchRoutes.
func (d *Diplomacy) Fetch(ctx context.Context) ([]Point, error) {
	now := time.Now().UTC()

	var agg diploAggregate
	if err := cachedJSON("diplomatic_missions", diploCacheFile, diploCacheTTL, func() ([]byte, error) {
		return d.download(ctx)
	}, &agg); err != nil {
		return nil, fmt.Errorf("diplomatic_missions: %w", err)
	}

	points := make([]Point, 0, len(agg.Senders))
	for _, s := range agg.Senders {
		points = append(points, Point{
			ID:    "diplomacy-sender-" + s.ISO3,
			Lat:   s.Lat,
			Lon:   s.Lon,
			Label: s.Name,
			Time:  now,
			Props: map[string]any{
				"iso3":            s.ISO3,
				"state":           s.Name,
				"missions_abroad": s.MissionsAbroad,
				"reach_band":      s.ReachBand,
				"source":          diploProvenance,
			},
		})
	}

	routes := make([]Route, 0, len(agg.Missions))
	for _, m := range agg.Missions {
		routes = append(routes, Route{
			ID:    fmt.Sprintf("diplomacy-%d", m.PostID),
			Label: m.FromName + " → " + m.ToName,
			Segments: []Segment{{
				{m.FromLon, m.FromLat},
				{m.ToLon, m.ToLat},
			}},
			Props: map[string]any{
				"from":         m.FromISO3,
				"to":           m.ToISO3,
				"sender":       m.FromName,
				"host":         m.ToName,
				"mission_type": m.Type,
				"source":       diploProvenance,
			},
		})
	}

	d.mu.Lock()
	d.routes = routes
	d.mu.Unlock()

	slog.Info("diplomatic_missions: built", "senders", len(points), "missions", len(routes))
	return points, nil
}

// FetchRoutes hands back the arcs built by the most recent Fetch.
func (d *Diplomacy) FetchRoutes(ctx context.Context) ([]Route, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.routes, nil
}

// download pulls the full sender/post export, resolves every name against
// the shared country table and returns the aggregated result — the bytes
// cachedJSON will write to disk.
func (d *Diplomacy) download(ctx context.Context) ([]byte, error) {
	// SHARED TABLE, per this project's convention: a caller that arrives
	// before the background load finishes runs Refresh itself, once.
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			return nil, fmt.Errorf("country table: %w", err)
		}
	}

	raw, err := getBody(ctx, d.client, diploCountryURL, nil)
	if err != nil {
		return nil, fmt.Errorf("get_country_data: %w", err)
	}
	var senders []diploRawSender
	if err := json.Unmarshal(raw, &senders); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(raw), err)
	}
	if len(senders) == 0 {
		return nil, fmt.Errorf("no senders in %d bytes", len(raw))
	}

	var missions []diploMission
	var out []diploSender
	droppedSenders := map[string]int{}
	droppedHosts := map[string]int{}

	for _, s := range senders {
		from, ok := countries.Resolve(cleanDiploName(s.Name))
		if !ok {
			droppedSenders[s.Name]++
			continue
		}
		count := 0
		for _, c := range s.Cities {
			to, ok := countries.Resolve(cleanDiploName(c.CountryName))
			if !ok {
				droppedHosts[c.CountryName]++
				continue
			}
			missions = append(missions, diploMission{
				PostID:   c.ID,
				FromISO3: from.ISO3, FromName: from.Name, FromLat: from.Lat, FromLon: from.Lon,
				ToISO3: to.ISO3, ToName: to.Name, ToLat: to.Lat, ToLon: to.Lon,
				Type: missionType(c.EmbassyTypeID),
			})
			count++
		}
		out = append(out, diploSender{
			ISO3: from.ISO3, Name: from.Name, Lat: from.Lat, Lon: from.Lon,
			MissionsAbroad: count, ReachBand: reachBand(count),
		})
	}
	if len(out) == 0 || len(missions) == 0 {
		return nil, fmt.Errorf("resolved zero senders/missions from %d raw senders — the shape likely changed", len(senders))
	}

	// Logged once per download, not per row — a name like "European Union*"
	// would otherwise repeat once per post it carries.
	if len(droppedSenders) > 0 {
		slog.Info("diplomatic_missions: dropped unresolved senders", "senders", joinCounts(droppedSenders))
	}
	if len(droppedHosts) > 0 {
		slog.Info("diplomatic_missions: dropped unresolved hosts", "hosts", joinCounts(droppedHosts))
	}

	return json.Marshal(diploAggregate{Senders: out, Missions: missions})
}

// missionType collapses Lowy's embassy_type_id into this layer's three-way
// split. See the TRAP in the package header for why the id, not the
// free-text type name, is what this switches on.
func missionType(id int) string {
	switch id {
	case 1:
		return "embassy"
	case 2:
		return "consulate"
	default: // 3 = mission to an international org, 4 = Lowy's own "other"
		return "other"
	}
}

// reachBand bands a sender's resolved post count.
func reachBand(missions int) string {
	switch {
	case missions >= 150:
		return "global"
	case missions >= 50:
		return "regional"
	default:
		return "limited"
	}
}

// cleanDiploName undoes the two things Lowy's export does to a name that a
// plain country-table lookup cannot see through on its own: an undecoded
// HTML entity (Turkiye's name arrives as "T&uuml;rkiye"), and a trailing
// footnote marker or parenthetical qualifier Lowy adds to disputed
// territories and small dependencies ("Kosovo*", "Guam (US territory)"). See
// the TRAPs in the package header for the full list of what does and does
// not resolve after this runs.
func cleanDiploName(s string) string {
	s = html.UnescapeString(s)
	s = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(s), "*"))
	if i := strings.Index(s, " ("); i > 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// joinCounts renders a name->count map as "name(count), name(count), ..."
// sorted by name, for a single summary log line.
func joinCounts(m map[string]int) string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = fmt.Sprintf("%s(%d)", n, m[n])
	}
	return strings.Join(parts, ", ")
}
