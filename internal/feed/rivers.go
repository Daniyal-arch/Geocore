package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Major rivers, with the countries each one runs through.
//
// The globe already carries dams. A dam is a decision about water made in one
// country and felt in every country downstream, and a river is the line that
// connects the two — which is why this is an infrastructure layer and not a
// physical-geography one. The intelligence is the rivers that touch three or
// more states: the Danube, the Nile, the Mekong, the Niger. Those are the
// basins where a reservoir filling upstream is a foreign-policy event.
//
// SOURCE: Natural Earth, public domain. Two files:
//
//   - ne_10m_rivers_lake_centerlines — 1,455 features, of which the 264 with
//     scalerank 0-5 are the rivers a 1:10m map would name first. The rest are
//     tributaries that add vertices faster than they add information.
//   - ne_110m_admin_0_countries — 177 countries at the coarsest resolution,
//     which is all that is needed to decide which country a vertex is in.
//
// RIPARIAN COUNTRIES ARE DERIVED FROM GEOMETRY, NOT FROM A TREATY DATABASE.
// Every vertex of every river is tested against every country outline by ray
// casting, and a country that contains enough of them is a riparian. That is a
// geometric fact about two public-domain datasets, not a legal claim: the TFDD
// register of shared basins counts by DRAINAGE BASIN, so Ethiopia is a Nile
// state there through the Blue Nile while here it is a riparian of the Blue
// Nile and NOT of the Nile, whose channel it never touches. The number answers
// "how many countries does the mapped channel itself pass through", which is
// the question a dam layer actually raises.
//
// TRAPS, all measured against the live files:
//
//   - rivernum IS A REACH ID, NOT A RIVER ID. The Mississippi is rivernum 3
//     below the Missouri confluence and 156 above it; the Congo is 41 and 45.
//     Meanwhile "Colorado" is rivernum 163 in the United States and 192 in
//     Argentina, two rivers with one name. So neither field alone identifies a
//     river. Reaches are grouped by name and then by whether their bounding
//     boxes touch, which joins the Mississippi and keeps the Colorados apart.
//   - REACHES CARRY THEIR LOCAL NAME. The Danube is "Donau" until Bratislava,
//     the Mekong is "Lancang" in China, the Congo is "Lualaba" above Kisangani
//     and the Nile main stem is five names between Lake Victoria and Khartoum.
//     Grouped by raw name, "Danube" has six riparians and "Nile" has two.
//     name_en gives the international name for most of these but not all
//     (one Lualaba reach has it, the other does not), so riverCanonical
//     applies name_en and then a short alias table, and the local names a
//     river was folded from are kept in local_names. The Nile fold is a
//     judgement and is documented on the table: the main stem from Lake
//     Victoria to the sea is one river, and the Blue Nile is a tributary.
//   - THE CACHE HOLDS THE GROUPING. A change to riverCanonical or the alias
//     table does nothing until cache/ne-river-basins.json expires or is
//     deleted, because the reduced records are what is cached.
//   - THE RAW VERTEX COUNT IS OVER BUDGET. scalerank <= 5 carries 77,004
//     vertices at a median spacing of 1.9 km, against a budget of 60,000 for
//     the layer. Vertices closer than riverThinKm to the last one kept are
//     dropped, which brings it to roughly 38,000 with no visible change at any
//     zoom the globe offers. Length and riparians are computed from the full
//     set BEFORE thinning, so the numbers do not depend on the drawing budget.
//   - "Lake Centerline" features are how Natural Earth continues a river
//     across a lake it flows through — the Nile across Lake Nasser, the
//     Mississippi out of Lake Itasca. They are kept, under the river's name,
//     because dropping them leaves a gap in the line and shortens the river.
//   - ISO_A3 IS "-99" FOR FRANCE AND NORWAY in the 110m file (and Kosovo,
//     Somaliland, Northern Cyprus). ADM0_A3 has the real code; fall back to it.
//   - South Africa's outline has a hole where Lesotho is. A point-in-polygon
//     test that ignores holes puts the Orange river's Lesotho headwaters in
//     South Africa twice and Lesotho never. Holes are honoured.
//   - The naciscdn.org mirror named in the brief serves a ZIPPED SHAPEFILE,
//     not GeoJSON, so it is no use as a fallback without a .shp reader. The
//     fallback is jsDelivr's mirror of the same GitHub repository, which is
//     byte-identical to the primary.
const (
	riverURL       = "https://raw.githubusercontent.com/nvkelso/natural-earth-vector/master/geojson/ne_10m_rivers_lake_centerlines.geojson"
	riverMirrorURL = "https://cdn.jsdelivr.net/gh/nvkelso/natural-earth-vector@master/geojson/ne_10m_rivers_lake_centerlines.geojson"

	riverCountriesURL       = "https://raw.githubusercontent.com/nvkelso/natural-earth-vector/master/geojson/ne_110m_admin_0_countries.geojson"
	riverCountriesMirrorURL = "https://cdn.jsdelivr.net/gh/nvkelso/natural-earth-vector@master/geojson/ne_110m_admin_0_countries.geojson"

	// What is cached is the REDUCED result — grouped, thinned, riparians
	// derived — not the 7 MB upstream file. A restart then costs a small
	// file read and no arithmetic, and the upstream is fetched once a week.
	riverCacheFile = "ne-river-basins.json"
	riverCacheTTL  = 7 * 24 * time.Hour

	// Natural Earth's own "would a 1:10m map label this" rank; 0 is the
	// Irrawaddy delta, 1 is the Amazon and the Nile, 5 is the Loire.
	riverMaxScalerank = 5

	// Radial thinning tolerance for the DRAWN line. See the trap above.
	riverThinKm = 3.0

	// A country needs this many full-resolution vertices (about 4 km of
	// channel) inside it to count as a riparian. One vertex is what a 110m
	// border wobbling across a 10m river produces, and that is not a
	// riparian, it is a digitising artefact.
	riverMinHits = 2
)

// RiverBasins is the source. Routes built during Fetch are kept for the
// poller's FetchRoutes call that follows it, exactly as Sigmets does, so the
// upstream is not read twice for one layer.
type RiverBasins struct {
	client *http.Client

	mu     sync.RWMutex
	routes []Route
}

func NewRiverBasins() *RiverBasins {
	return &RiverBasins{client: NewClient(120 * time.Second)}
}

func (r *RiverBasins) Name() string { return "river_basins" }

// Rivers do not move. A week is a courtesy to a public-domain host, not a
// data-freshness decision.
func (r *RiverBasins) Interval() time.Duration { return 7 * 24 * time.Hour }

// Two downloads (measured at 22 s for the 7 MB one from GitHub raw), a
// possible mirror retry, and 77,000 point-in-polygon tests. After the first
// run the cache makes a poll a file read.
func (r *RiverBasins) Timeout() time.Duration { return 5 * time.Minute }

// riverRecord is one river as cached: everything the publish step needs and
// nothing it has to compute.
type riverRecord struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Scalerank int       `json:"scalerank"`
	Reaches   int       `json:"reaches"`
	Lines     [][]Coord `json:"lines"` // thinned, longest first, NOT split
	Riparians []string  `json:"riparians"`
	ISO       []string  `json:"iso"`
	// LocalNames lists the Natural Earth names this river was folded from
	// when they differ from Name: ["Donau"] on the Danube.
	LocalNames []string `json:"local_names,omitempty"`
	LengthKm   float64  `json:"length_km"`
	Mid        Coord    `json:"mid"`
	// Ambiguous is set when another river shares the name, so the label can
	// say which one this is.
	Ambiguous bool `json:"ambiguous,omitempty"`
}

func (r *RiverBasins) Fetch(ctx context.Context) ([]Point, error) {
	var records []riverRecord
	if err := cachedJSON("river_basins", riverCacheFile, riverCacheTTL, func() ([]byte, error) {
		recs, err := r.collect(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(recs)
	}, &records); err != nil {
		return nil, fmt.Errorf("river_basins: %w", err)
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("river_basins: cache decoded to zero rivers")
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(records))
	routes := make([]Route, 0, len(records))
	for _, rec := range records {
		label := rec.Name
		if rec.Ambiguous && len(rec.Riparians) > 0 {
			label = rec.Name + " — " + rec.Riparians[0]
		}
		props := map[string]any{
			"river":              rec.Name,
			"riparian_countries": rec.Riparians,
			"riparian_iso":       rec.ISO,
			"n_countries":        len(rec.Riparians),
			"length_km":          math.Round(rec.LengthKm),
			"scalerank":          rec.Scalerank,
			"reaches":            rec.Reaches,
			"precision":          "midpoint of the mapped centreline",
			"source":             "Natural Earth (public domain); riparian countries derived from geometry",
		}
		if len(rec.LocalNames) > 0 {
			props["local_names"] = rec.LocalNames
		}
		points = append(points, Point{
			ID:    rec.ID,
			Lat:   rec.Mid[1],
			Lon:   rec.Mid[0],
			Label: label,
			Time:  now,
			Props: props,
		})
		var segs []Segment
		for _, line := range rec.Lines {
			segs = append(segs, openPath(line)...)
		}
		routes = append(routes, Route{
			ID:    rec.ID,
			Label: label,
			// THE LINE CARRIES WHAT THE MARK CARRIES — the sigmets lesson. On
			// a globe the river is the thing a cursor lands on; the mark at
			// its midpoint is a dot.
			Segments: segs,
			Props:    props,
		})
	}

	r.mu.Lock()
	r.routes = routes
	r.mu.Unlock()
	return points, nil
}

// FetchRoutes satisfies the optional Router interface, handing back the lines
// built by the most recent Fetch rather than reading the cache again.
func (r *RiverBasins) FetchRoutes(ctx context.Context) ([]Route, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.routes, nil
}

// --- upstream shapes ------------------------------------------------------

type riverFeatureCollection struct {
	Features []riverFeature `json:"features"`
}

type riverFeature struct {
	Properties json.RawMessage `json:"properties"`
	Geometry   struct {
		Type        string          `json:"type"`
		Coordinates json.RawMessage `json:"coordinates"`
	} `json:"geometry"`
}

// riverProps is the subset of the 10m river attributes used. scalerank is a
// FLOAT in the GeoJSON ("scalerank": 1.0), which an int field rejects.
type riverProps struct {
	Name       string  `json:"name"`
	NameEn     string  `json:"name_en"`
	Scalerank  float64 `json:"scalerank"`
	Featurecla string  `json:"featurecla"`
	Rivernum   int     `json:"rivernum"`
}

type countryProps struct {
	Name  string `json:"NAME"`
	Admin string `json:"ADMIN"`
	ISO   string `json:"ISO_A3"`
	ADM0  string `json:"ADM0_A3"`
}

// riverPolygon is one outer ring with its holes, plus the outer bbox that
// lets nearly every vertex skip the ring test entirely.
type riverPolygon struct {
	outer                  []Coord
	holes                  [][]Coord
	minX, minY, maxX, maxY float64
}

type riverCountry struct {
	name  string
	iso   string
	polys []riverPolygon
}

// riverReach is one upstream feature after decoding: its lines, its country
// hits over the full-resolution vertices, and its bbox for grouping.
type riverReach struct {
	name                   string // canonical; see riverCanonical
	local                  string // as Natural Earth spelt it
	rivernum               int
	scalerank              int
	lines                  [][]Coord
	lengthKm               float64
	hits                   map[int]int // index into countries -> vertices inside
	minX, minY, maxX, maxY float64
}

// --- collection -----------------------------------------------------------

// collect downloads both files, derives riparians, groups reaches into rivers
// and returns the reduced records the cache holds.
func (r *RiverBasins) collect(ctx context.Context) ([]riverRecord, error) {
	type dl struct {
		which string
		body  []byte
		err   error
	}
	out := make(chan dl, 2)
	fetch := func(which, primary, mirror string) {
		b, err := getBody(ctx, r.client, primary, nil)
		if err != nil {
			slog.Warn("river_basins: primary failed, trying mirror",
				"file", which, "err", err)
			b, err = getBody(ctx, r.client, mirror, nil)
		}
		out <- dl{which, b, err}
	}
	go fetch("rivers", riverURL, riverMirrorURL)
	go fetch("countries", riverCountriesURL, riverCountriesMirrorURL)

	var riversRaw, countriesRaw []byte
	for i := 0; i < 2; i++ {
		d := <-out
		if d.err != nil {
			return nil, fmt.Errorf("download %s: %w", d.which, d.err)
		}
		if d.which == "rivers" {
			riversRaw = d.body
		} else {
			countriesRaw = d.body
		}
	}

	countries, err := riverCountries(countriesRaw)
	if err != nil {
		return nil, fmt.Errorf("countries: %w", err)
	}
	reaches, err := riverReaches(riversRaw, countries)
	if err != nil {
		return nil, fmt.Errorf("rivers: %w", err)
	}
	records := riverGroup(reaches, countries)
	if len(records) == 0 {
		return nil, fmt.Errorf("no rivers at scalerank <= %d from %d bytes", riverMaxScalerank, len(riversRaw))
	}
	slog.Info("river_basins: built", "rivers", len(records), "reaches", len(reaches), "countries", len(countries))
	return records, nil
}

// riverCountries decodes the 110m outlines into testable polygons.
func riverCountries(raw []byte) ([]riverCountry, error) {
	var fc riverFeatureCollection
	if err := json.Unmarshal(raw, &fc); err != nil {
		return nil, err
	}
	var out []riverCountry
	for _, f := range fc.Features {
		var p countryProps
		if err := json.Unmarshal(f.Properties, &p); err != nil {
			continue
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = strings.TrimSpace(p.Admin)
		}
		iso := strings.TrimSpace(p.ISO)
		if iso == "" || iso == "-99" {
			iso = strings.TrimSpace(p.ADM0)
		}
		var polys [][][]Coord
		switch f.Geometry.Type {
		case "Polygon":
			var pg [][]Coord
			if err := json.Unmarshal(f.Geometry.Coordinates, &pg); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			polys = [][][]Coord{pg}
		case "MultiPolygon":
			if err := json.Unmarshal(f.Geometry.Coordinates, &polys); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		default:
			continue
		}
		c := riverCountry{name: name, iso: iso}
		for _, pg := range polys {
			if len(pg) == 0 || len(pg[0]) < 3 {
				continue
			}
			rp := riverPolygon{outer: pg[0], holes: pg[1:]}
			rp.minX, rp.minY, rp.maxX, rp.maxY = riverBbox(pg[0])
			c.polys = append(c.polys, rp)
		}
		if len(c.polys) > 0 {
			out = append(out, c)
		}
	}
	if len(out) < 100 {
		return nil, fmt.Errorf("only %d countries decoded; file changed shape?", len(out))
	}
	return out, nil
}

// riverReaches decodes the river features that make the cut and scores each
// vertex against the countries.
func riverReaches(raw []byte, countries []riverCountry) ([]riverReach, error) {
	var fc riverFeatureCollection
	if err := json.Unmarshal(raw, &fc); err != nil {
		return nil, err
	}
	var out []riverReach
	for _, f := range fc.Features {
		var p riverProps
		if err := json.Unmarshal(f.Properties, &p); err != nil {
			continue
		}
		if int(p.Scalerank) > riverMaxScalerank {
			continue
		}
		local := strings.Join(strings.Fields(p.Name), " ") // "São  Francisco" has two spaces
		name := riverCanonical(local, strings.Join(strings.Fields(p.NameEn), " "))
		if name == "" {
			// Four unnamed reaches at this rank. A line with no name has
			// nothing to say in a tooltip and nothing to group with.
			continue
		}
		lines, err := eezGeometry(f.Geometry.Type, f.Geometry.Coordinates)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		reach := riverReach{
			name:      name,
			local:     local,
			rivernum:  p.Rivernum,
			scalerank: int(p.Scalerank),
			hits:      map[int]int{},
			minX:      math.Inf(1),
			minY:      math.Inf(1),
			maxX:      math.Inf(-1),
			maxY:      math.Inf(-1),
		}
		for _, line := range lines {
			if len(line) < 2 {
				continue
			}
			reach.lines = append(reach.lines, line)
			for i, c := range line {
				if i > 0 {
					reach.lengthKm += feltHaversineKm(line[i-1][1], line[i-1][0], c[1], c[0])
				}
				reach.minX, reach.maxX = math.Min(reach.minX, c[0]), math.Max(reach.maxX, c[0])
				reach.minY, reach.maxY = math.Min(reach.minY, c[1]), math.Max(reach.maxY, c[1])
				if ci := riverCountryAt(countries, c[0], c[1]); ci >= 0 {
					reach.hits[ci]++
				}
			}
		}
		if len(reach.lines) > 0 {
			out = append(out, reach)
		}
	}
	return out, nil
}

// riverGroup joins reaches into rivers. Same name AND touching bounding boxes
// (padded a degree) is the rule — see the rivernum trap above for why neither
// name nor rivernum alone will do.
func riverGroup(reaches []riverReach, countries []riverCountry) []riverRecord {
	byName := map[string][]int{}
	for i, r := range reaches {
		byName[r.name] = append(byName[r.name], i)
	}

	var records []riverRecord
	for name, idx := range byName {
		// Union-find over the handful of reaches sharing this name.
		parent := make([]int, len(idx))
		for i := range parent {
			parent[i] = i
		}
		var find func(int) int
		find = func(i int) int {
			for parent[i] != i {
				parent[i] = parent[parent[i]]
				i = parent[i]
			}
			return i
		}
		for a := 0; a < len(idx); a++ {
			for b := a + 1; b < len(idx); b++ {
				if riverTouch(reaches[idx[a]], reaches[idx[b]], 1.0) {
					parent[find(a)] = find(b)
				}
			}
		}
		clusters := map[int][]int{}
		for i := range idx {
			root := find(i)
			clusters[root] = append(clusters[root], idx[i])
		}
		ambiguous := len(clusters) > 1
		for _, members := range clusters {
			rec := riverBuild(name, members, reaches, countries)
			rec.Ambiguous = ambiguous
			records = append(records, rec)
		}
	}
	// Stable order so the layer does not reshuffle between polls, and so the
	// cache file diffs cleanly.
	sort.Slice(records, func(i, j int) bool { return records[i].ID < records[j].ID })
	return records
}

// riverTouch reports whether two reaches' bounding boxes overlap once padded.
func riverTouch(a, b riverReach, pad float64) bool {
	return a.minX-pad <= b.maxX && b.minX-pad <= a.maxX &&
		a.minY-pad <= b.maxY && b.minY-pad <= a.maxY
}

// riverBuild reduces one cluster of reaches to a record.
func riverBuild(name string, members []int, reaches []riverReach, countries []riverCountry) riverRecord {
	rec := riverRecord{Name: name, Reaches: len(members), Scalerank: 99}
	hits := map[int]int{}
	minNum := math.MaxInt
	type scored struct {
		line []Coord
		km   float64
	}
	var lines []scored
	locals := map[string]bool{}
	for _, m := range members {
		r := reaches[m]
		if r.local != name && r.local != "" {
			locals[r.local] = true
		}
		rec.LengthKm += r.lengthKm
		rec.Scalerank = min(rec.Scalerank, r.scalerank)
		minNum = min(minNum, r.rivernum)
		for ci, n := range r.hits {
			hits[ci] += n
		}
		for _, l := range r.lines {
			km := 0.0
			for i := 1; i < len(l); i++ {
				km += feltHaversineKm(l[i-1][1], l[i-1][0], l[i][1], l[i][0])
			}
			lines = append(lines, scored{l, km})
		}
	}
	// Longest line first: it is where the midpoint mark goes, and it is the
	// one a reader means by "the river".
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].km > lines[j].km })
	for _, l := range lines {
		rec.Lines = append(rec.Lines, thinLine(l.line, riverThinKm))
	}
	if len(lines) > 0 {
		rec.Mid = riverMidpoint(lines[0].line, lines[0].km)
	}

	// Riparians ordered by how much of the channel each one holds, so the
	// first name is the country most of the river is in.
	type rip struct {
		ci, n int
	}
	var rips []rip
	for ci, n := range hits {
		if n >= riverMinHits {
			rips = append(rips, rip{ci, n})
		}
	}
	sort.Slice(rips, func(i, j int) bool {
		if rips[i].n != rips[j].n {
			return rips[i].n > rips[j].n
		}
		return countries[rips[i].ci].name < countries[rips[j].ci].name
	})
	rec.Riparians = make([]string, 0, len(rips))
	rec.ISO = make([]string, 0, len(rips))
	for _, x := range rips {
		rec.Riparians = append(rec.Riparians, countries[x.ci].name)
		rec.ISO = append(rec.ISO, countries[x.ci].iso)
	}

	for l := range locals {
		rec.LocalNames = append(rec.LocalNames, l)
	}
	sort.Strings(rec.LocalNames)

	rec.ID = "river-" + riverSlug(name)
	if minNum != math.MaxInt {
		// The reach number keeps the two Colorados apart AND keeps the id
		// stable if a same-named river is added at a lower rank later.
		rec.ID = fmt.Sprintf("%s-%d", rec.ID, minNum)
	}
	return rec
}

// riverMidpoint walks the line to half its length and returns that vertex.
// A vertex rather than an interpolated position, so the mark is always on a
// point Natural Earth actually drew.
func riverMidpoint(line []Coord, totalKm float64) Coord {
	if len(line) == 0 {
		return Coord{}
	}
	half := totalKm / 2
	walked := 0.0
	for i := 1; i < len(line); i++ {
		walked += feltHaversineKm(line[i-1][1], line[i-1][0], line[i][1], line[i][0])
		if walked >= half {
			return line[i]
		}
	}
	return line[len(line)/2]
}

// riverAliases folds reach names that Natural Earth leaves in the local
// language onto the name the rest of the world uses. Only SAME-CHANNEL names
// belong here — a river renamed at a border, not a tributary. Two entries are
// judgement calls and say so.
var riverAliases = map[string]string{
	"Donau":         "Danube",
	"Lancang":       "Mekong",
	"Lualaba":       "Congo",
	"Nu":            "Salween",
	"Rhein":         "Rhine",
	"Rhin":          "Rhine",
	"Tajo":          "Tagus",
	"Tejo":          "Tagus",
	"Firat":         "Euphrates",
	"Al Furat":      "Euphrates",
	"Dicle":         "Tigris",
	"Dnepre":        "Dnieper",
	"Dnipro":        "Dnieper",
	"Ertis":         "Irtysh",
	"Ertix":         "Irtysh",
	"Huang":         "Yellow",
	"Dihang":        "Brahmaputra",
	"Yarlung":       "Brahmaputra",
	"Jinsha":        "Yangtze",
	"Chang Jiang":   "Yangtze",
	"Heilong Jiang": "Amur",
	"Amazonas":      "Amazon",
	"Ayeyarwady":    "Irrawaddy",
	"Abay":          "Blue Nile",
	// JUDGEMENT: the Nile main stem. Natural Earth names it Victoria Nile,
	// Albert Nile, Bahr el Jebel (Mountain Nile), White Nile and Nile from
	// Lake Victoria to the sea. For a layer about who is downstream of whom,
	// that is one river with four riparians, not five with one or two each.
	// The Blue Nile is a tributary and stays separate.
	"Victoria Nile":    "Nile",
	"Albert Nile":      "Nile",
	"Bahr el Jebel":    "Nile",
	"Mountain Nile":    "Nile",
	"El Bahr el Abyad": "Nile",
	"White Nile":       "Nile",
}

// riverCanonical picks the name a river is grouped and labelled under: the
// alias table first (by local name, then by name_en), then name_en, then the
// local name. name_en alone is not enough — see the local-name trap above.
func riverCanonical(local, en string) string {
	if a, ok := riverAliases[local]; ok {
		return a
	}
	if en != "" {
		if a, ok := riverAliases[en]; ok {
			return a
		}
		return en
	}
	return local
}

// riverSlug makes an id-safe lowercase token. No transliteration is
// attempted — "São Francisco" keeps its ã, which JSON and URLs both carry —
// only separators become dashes.
func riverSlug(name string) string {
	var b strings.Builder
	dash := false
	for _, ch := range strings.ToLower(name) {
		switch ch {
		case ' ', '-', '/', '_', '.', '\'':
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
				dash = true
			}
		default:
			b.WriteRune(ch)
			dash = false
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// --- geometry ------------------------------------------------------------

func riverBbox(ring []Coord) (minX, minY, maxX, maxY float64) {
	minX, minY = math.Inf(1), math.Inf(1)
	maxX, maxY = math.Inf(-1), math.Inf(-1)
	for _, c := range ring {
		minX, maxX = math.Min(minX, c[0]), math.Max(maxX, c[0])
		minY, maxY = math.Min(minY, c[1]), math.Max(maxY, c[1])
	}
	return
}

// riverCountryAt returns the index of the country containing the point, or -1.
// First match wins; the 110m outlines do not overlap.
func riverCountryAt(countries []riverCountry, lon, lat float64) int {
	for ci := range countries {
		for _, pg := range countries[ci].polys {
			if lon < pg.minX || lon > pg.maxX || lat < pg.minY || lat > pg.maxY {
				continue
			}
			if !inRing(pg.outer, lon, lat) {
				continue
			}
			inHole := false
			for _, h := range pg.holes {
				if inRing(h, lon, lat) {
					inHole = true
					break
				}
			}
			if !inHole {
				return ci
			}
		}
	}
	return -1
}

// inRing is the even-odd ray cast: a ray from the point along +longitude
// crosses the ring an odd number of times if the point is inside. Plain
// planar lon/lat, which is exact for the question "which side of this edge"
// and only wrong for a ring that wraps the antimeridian or a pole — none of
// the 110m outlines does the former without being pre-split, and the one
// that does the latter (Antarctica) has no rivers.
func inRing(ring []Coord, lon, lat float64) bool {
	in := false
	j := len(ring) - 1
	for i := range ring {
		xi, yi := ring[i][0], ring[i][1]
		xj, yj := ring[j][0], ring[j][1]
		if (yi > lat) != (yj > lat) && lon < (xj-xi)*(lat-yi)/(yj-yi)+xi {
			in = !in
		}
		j = i
	}
	return in
}

// thinLine drops vertices closer than tolKm to the last one kept. The first
// and last vertices always survive, so reaches still meet end to end.
func thinLine(line []Coord, tolKm float64) []Coord {
	if len(line) < 3 {
		return line
	}
	out := make([]Coord, 0, len(line)/2+2)
	out = append(out, line[0])
	last := line[0]
	for _, c := range line[1 : len(line)-1] {
		if feltHaversineKm(last[1], last[0], c[1], c[0]) >= tolKm {
			out = append(out, c)
			last = c
		}
	}
	return append(out, line[len(line)-1])
}

// openPath splits a polyline at the antimeridian WITHOUT closing it — the
// open-ended twin of closedRing. Same rule: a jump of more than 180° of
// longitude between neighbours is a wrap, not a leg. No Natural Earth river
// crosses it today (the file's bbox stops at 177.5°E), but a route type that
// promises split segments should not depend on that.
func openPath(line []Coord) []Segment {
	if len(line) < 2 {
		return nil
	}
	var (
		seg Segment
		out []Segment
	)
	seg = append(seg, line[0])
	for i := 1; i < len(line); i++ {
		if math.Abs(line[i][0]-line[i-1][0]) > 180 {
			if len(seg) > 1 {
				out = append(out, seg)
			}
			seg = Segment{line[i]}
			continue
		}
		seg = append(seg, line[i])
	}
	if len(seg) > 1 {
		out = append(out, seg)
	}
	return out
}
