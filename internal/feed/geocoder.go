package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A name-to-coordinates table for sources that name places without locating
// them, backed by Nominatim and kept on disk permanently.
//
// THE RULES THAT MAKE THIS SAFE TO USE FOR WARNINGS
//
//   - ONLY ADMINISTRATIVE RESULTS ARE ACCEPTED. Asked for "Kreis Nordfriesland
//   - Küste", Nominatim's top hit was a holiday apartment called "Küste" —
//     a hotel, with coordinates, returned with complete confidence. Plotted,
//     that would have put a coastal storm warning on a guesthouse. A result
//     that is not a boundary or an administrative place is treated as no
//     result at all.
//   - THE NAME IS REDUCED FIRST. Warning regions carry qualifiers — "Kreis",
//     "Provincia di", a " - Küste" suffix meaning "coastal part of" — that the
//     gazetteer does not know. The core name is tried first, the full name
//     second, and nothing beyond that.
//   - A MISS IS REMEMBERED. Nominatim allows one request a second and asks
//     that results be cached; a region that could not be placed is recorded
//     with the time, so it is not retried on every poll — only after a week.
//   - ONE REQUEST A SECOND, enforced here, whatever the callers do.
//
// Coordinates are the region's representative point as Nominatim gives it —
// the centre of a polygon for a boundary. For a weather warning over a whole
// region, that is the right place for one mark.
const nominatimURL = "https://nominatim.openstreetmap.org/search"

const (
	nominatimGap = 1100 * time.Millisecond
	geocodeRetry = 7 * 24 * time.Hour
)

type geoEntry struct {
	Lat       float64 `json:"lat"`
	Lon       float64 `json:"lon"`
	Name      string  `json:"name"`
	MatchedAs string  `json:"matched_as,omitempty"`
	// Approx is set when the place found is COARSER than the name asked for —
	// a forecast zone placed at its province. Carried through to the point so
	// a viewer can tell "this zone" from "somewhere in this province".
	Approx  bool      `json:"approx,omitempty"`
	TriedAt time.Time `json:"tried_at"`
	Miss    bool      `json:"miss,omitempty"`
}

type geoLoc struct {
	Lat, Lon float64
	Approx   bool
}

type geocoder struct {
	file   string
	client *http.Client

	mu      sync.Mutex
	table   map[string]geoEntry
	dirty   bool
	pending int // resolves since the last save
}

// ONE GEOCODER PER FILE, FOR THE WHOLE PROCESS.
//
// Seven sources call newGeocoder, and FOUR of them ask for the same file —
// radar, ransomware, unhcr and who all want radar-countries.json, because a
// country table is a country table. Handing each of them its own object meant
// each loaded its own copy of the table, resolved the same names separately,
// and then called save(), which marshals THAT object's table over the whole
// file. Last writer wins: every country the WHO feed had learned was erased
// the next time the Radar feed saved, and then learned again from scratch,
// forever.
//
// Sharing the instance fixes the clobbering and the duplicated lookups in one
// step — a name resolved for one source is immediately known to the others.
var (
	geocodersMu sync.Mutex
	geocoders   = map[string]*geocoder{}
)

func newGeocoder(file string) *geocoder {
	geocodersMu.Lock()
	defer geocodersMu.Unlock()
	if g, ok := geocoders[file]; ok {
		return g
	}
	g := &geocoder{
		file:   file,
		client: NewClient(30 * time.Second),
		table:  map[string]geoEntry{},
	}
	if b, _, ok := loadCache(file); ok {
		_ = json.Unmarshal(b, &g.table)
	}
	geocoders[file] = g
	return g
}

// lookup answers from the table only. A recorded miss is a miss.
func (g *geocoder) lookup(id string) (geoLoc, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.table[id]
	if !ok || e.Miss {
		return geoLoc{}, false
	}
	return geoLoc{e.Lat, e.Lon, e.Approx}, true
}

// resolve places a region by name, asking Nominatim if the table cannot answer.
// cc is the ISO 3166-1 alpha-2 country code that restricts the search.
func (g *geocoder) resolve(ctx context.Context, id, name, cc string) (geoLoc, bool) {
	g.mu.Lock()
	if e, ok := g.table[id]; ok {
		if !e.Miss {
			g.mu.Unlock()
			return geoLoc{e.Lat, e.Lon, e.Approx}, true
		}
		if time.Since(e.TriedAt) < geocodeRetry {
			g.mu.Unlock()
			return geoLoc{}, false
		}
	}
	g.mu.Unlock()

	// In order of fidelity. The first two name the region itself; the third
	// names the province the region belongs to, which is COARSER — see
	// parentName — and is recorded as such.
	exact := []string{coreName(name)}
	if full := strings.TrimSpace(name); full != "" && !strings.EqualFold(full, exact[0]) {
		exact = append(exact, full)
	}
	coarse := []string{}
	if parent := parentName(name); parent != "" && !containsFold(exact, parent) {
		coarse = append(coarse, parent)
	}

	// A COUNTRY NAME MUST RESOLVE TO A COUNTRY. The country-level feeds share
	// a key convention, and for them the admin-place rule below is wrong in a
	// specific and embarrassing way: "Georgia" is also a US state, "Congo" is
	// also a point inside the other Congo, and the gazetteer's first admin hit
	// is whichever it ranks higher that day. Both were sitting in the shared
	// table, so the displacement, outbreak and food layers drew Georgia in
	// Atlanta. Found by the debt feed, which checked.
	wantCountry := strings.HasPrefix(id, "country-name:")
	// THE ONE NAME THE STRICT RULE CANNOT SETTLE. Both Congos are countries,
	// so demanding a country does not choose between them, and the gazetteer
	// puts Kinshasa first for a bare "Congo". In every statistical source this
	// project reads — World Bank, FAO, UNHCR, WHO — a bare "Congo" means
	// Brazzaville; the other one is always spelled out as "Democratic Republic"
	// or "Dem. Rep.". So the bare name is asked for by its full one.
	if wantCountry && strings.EqualFold(strings.TrimSpace(name), "Congo") {
		name = "Republic of the Congo"
	}

	try := func(qs []string, approx bool) (geoLoc, bool, bool) {
		for _, q := range qs {
			loc, ok, err := g.query(ctx, q, cc, wantCountry)
			if err != nil {
				return geoLoc{}, false, true // network trouble
			}
			if ok {
				loc.Approx = approx
				g.remember(id, geoEntry{Lat: loc.Lat, Lon: loc.Lon, Name: name, MatchedAs: q,
					Approx: approx, TriedAt: time.Now().UTC()})
				return loc, true, false
			}
		}
		return geoLoc{}, false, false
	}

	if loc, ok, netErr := try(exact, false); ok || netErr {
		// Network trouble is not a miss; leave the entry absent so the next
		// poll tries again rather than waiting a week.
		return loc, ok
	}
	if loc, ok, netErr := try(coarse, true); ok || netErr {
		return loc, ok
	}
	g.remember(id, geoEntry{Name: name, TriedAt: time.Now().UTC(), Miss: true})
	return geoLoc{}, false
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func (g *geocoder) remember(id string, e geoEntry) {
	g.mu.Lock()
	g.table[id] = e
	g.dirty = true
	g.pending++
	flush := g.pending >= 25
	g.mu.Unlock()
	if flush {
		g.save()
	}
}

// save persists the table if anything changed.
func (g *geocoder) save() {
	g.mu.Lock()
	if !g.dirty {
		g.mu.Unlock()
		return
	}
	b, err := json.Marshal(g.table)
	g.dirty = false
	g.pending = 0
	g.mu.Unlock()
	if err == nil {
		saveCache(g.file, b)
	}
}

// count reports how many regions are placed and how many are recorded misses.
func (g *geocoder) count() (placed, missed int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, e := range g.table {
		if e.Miss {
			missed++
		} else {
			placed++
		}
	}
	return
}

type nominatimHit struct {
	Lat string `json:"lat"`
	Lon string `json:"lon"`
	// jsonv2 calls the OSM key "category"; the older json format called it
	// "class". Reading only the latter matched nothing, silently, and the
	// address-type list below was doing all the work — which is how three
	// Canary Islands, boundary=political, came back as misses.
	Category    string `json:"category"`
	Class       string `json:"class"`
	Type        string `json:"type"`
	AddressType string `json:"addresstype"`
	DisplayName string `json:"display_name"`
}

// Place types that can stand for a warning region. Anything else — a hotel,
// a street, a shop that happens to share the name — is rejected.
var adminPlaceTypes = map[string]bool{
	"state": true, "region": true, "county": true, "province": true,
	"district": true, "state_district": true, "municipality": true,
	"city": true, "town": true, "island": true, "archipelago": true,
	"sea": true, "bay": true, "peninsula": true, // marine warning areas
}

func (g *geocoder) query(ctx context.Context, name, cc string, wantCountry bool) (geoLoc, bool, error) {
	g.throttle(ctx)

	q := url.Values{}
	q.Set("q", name)
	q.Set("format", "jsonv2")
	q.Set("limit", "3")
	if cc != "" {
		q.Set("countrycodes", cc)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nominatimURL+"?"+q.Encode(), nil)
	if err != nil {
		return geoLoc{}, false, err
	}
	// Nominatim refuses generic agents; the project URL is the contact they ask for.
	req.Header.Set("User-Agent", userAgent)

	resp, err := g.client.Do(req)
	if err != nil {
		return geoLoc{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return geoLoc{}, false, fmt.Errorf("nominatim: status %d", resp.StatusCode)
	}

	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return geoLoc{}, false, err
	}
	var hits []nominatimHit
	if err := json.Unmarshal(b, &hits); err != nil {
		return geoLoc{}, false, err
	}

	for _, h := range hits {
		cat := h.Category
		if cat == "" {
			cat = h.Class
		}
		// Any BOUNDARY is an area — administrative, political, ceremonial,
		// statistical — and none of them is a guesthouse. Places are admitted
		// by type.
		admin := cat == "boundary" ||
			(cat == "place" && adminPlaceTypes[h.Type]) ||
			adminPlaceTypes[h.AddressType]
		if !admin {
			continue
		}
		// For a country lookup nothing short of a country will do — not the
		// state, county or city that happens to share its name.
		if wantCountry && h.AddressType != "country" {
			continue
		}
		lat, e1 := strconv.ParseFloat(h.Lat, 64)
		lon, e2 := strconv.ParseFloat(h.Lon, 64)
		if e1 != nil || e2 != nil {
			continue
		}
		return geoLoc{Lat: lat, Lon: lon}, true, nil
	}
	return geoLoc{}, false, nil
}

// throttle enforces the one-request-per-second rule across every caller.
// THE RATE LIMIT IS PER APPLICATION, NOT PER COMPONENT.
//
// Nominatim's usage policy allows one request per second from an application,
// and it means the application — they see one IP and one user agent, and they
// do not care how many goroutines it has. This timestamp used to live on the
// geocoder struct, so each instance politely waited 1.1 s since ITS OWN last
// request while knowing nothing about the other six. Seven components
// resolving at once could put six or seven requests a second on a service that
// permits one, which is how an application gets blocked rather than throttled.
//
// Process-wide, so the gap is the gap.
var (
	nominatimMu   sync.Mutex
	nominatimLast time.Time
)

func (g *geocoder) throttle(ctx context.Context) { nominatimWait(ctx) }

// nominatimWait is the gap itself, free-standing so that everything speaking to
// Nominatim — the region geocoder here and the place search next door — waits
// in the same queue.
func nominatimWait(ctx context.Context) {
	nominatimMu.Lock()
	wait := nominatimGap - time.Since(nominatimLast)
	if wait < 0 {
		wait = 0
	}
	nominatimLast = time.Now().Add(wait)
	nominatimMu.Unlock()
	if wait > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// Qualifiers that gazetteers do not index, in the languages Meteoalarm's
// English blocks actually use.
var (
	nameSplit  = regexp.MustCompile(`(\s+[-–/(]|\s*:)\s*.*$`)
	namePrefix = regexp.MustCompile(`(?i)^(kreis|landkreis|stadtkreis|provincia di|provincia de|province of|province|comarca de|département|departement|region|regione|región|district of|county|okres|kraj|județul|judetul|obwód|powiat|voivodeship)\s+`)
)

// coreName strips the parts of a region name that name a subdivision or a
// qualifier rather than the place: "Kreis Nordfriesland - Küste" becomes
// "Nordfriesland".
func coreName(name string) string {
	s := strings.TrimSpace(name)
	s = nameSplit.ReplaceAllString(s, "")
	s = namePrefix.ReplaceAllString(s, "")
	s = nameSuffix.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// "Sur de Huesca", "Litoral de Barcelona", "Vegas del Guadiana", "East of
// Peloponnisos": the last "de / del / of" phrase names what the zone is part
// of. A forecast ZONE is not in any gazetteer, but its province is.
var parentSplit = regexp.MustCompile(`(?i)\b(?:de la|de les|de los|de las|del|de|of|di|d')\s+(.+)$`)

// Suffixes that name a kind of area, not a place.
var nameSuffix = regexp.MustCompile(`(?i)\s+(region|area|zone|district|coast|coastal)$`)

// parentName returns the parent place a zone name refers to, or "" when the
// name has no such phrase. Its result is a COARSER placement than the zone
// and is recorded as approximate wherever it is used.
func parentName(name string) string {
	s := coreName(name)
	m := parentSplit.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	parent := strings.TrimSpace(m[1])
	// "Este, sur y oeste de Tenerife" -> Tenerife; but "Vegas del Guadiana"
	// -> Guadiana, a river, which the admin filter will reject. Fine: better a
	// miss than a mark on a river.
	if parent == "" || strings.EqualFold(parent, s) {
		return ""
	}
	return parent
}
