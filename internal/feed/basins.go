package feed

import (
	"bytes"
	"context"
	"encoding/csv"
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

// Transboundary basins — the 310 international river basins of the
// Transboundary Freshwater Diplomacy Database (TFDD), Oregon State University:
// the outline of each basin, the countries that share it, and how many
// treaties are on record for it.
//
// THE BASIN, NOT THE RIVER, IS THE UNIT OF WATER DIPLOMACY. The rivers layer
// counts the countries a mapped channel passes through; this one counts the
// countries whose territory DRAINS into the basin, which is how treaties,
// commissions and disputes are actually framed. Ethiopia is a Nile state
// here (through the Blue Nile) and not a riparian of the Nile channel there.
// Both are right; they answer different questions.
//
// WHERE THE DATA COMES FROM. The OSU pages link to shapefile zips; the
// GeoJSON copies live on the project's GitHub Pages explorer
// (tfddmgmt.github.io/tfdd), which loads them client-side. Three files:
//
//   - Basin310_Master_20180511.geojson — 310 basins, 342 rings, 1.4 MB.
//   - BCU310_Master_20180511.geojson — 812 basin-country units, 4.7 MB. Only
//     its properties are read; the geometry is parsed and thrown away.
//   - WorkingMasterTreatiesDB_20180428.csv — 2,111 rows, one per treaty per
//     basin-country pair, so a treaty shared by five countries is five rows
//     and treaties per basin means DISTINCT treaty ids per basin code.
//
// THE 2018 RELEASE IS THE ONE PUBLISHED AS GEOJSON. The site describes a 2024
// spatial update with 313 basins, but it ships as a shapefile only and the
// explorer still serves 2018. When the explorer moves on the filenames will
// change, which is a 404 here and a loud one.
//
// THE OUTLINES ARE ALREADY GENERALISED. The whole file is 27,221 vertices,
// under the 60,000 budget, so Douglas–Peucker at the starting tolerance
// barely touches it (a couple of hundred vertices). The doubling loop is
// insurance for a future file at full shapefile resolution, and the cache
// version tag is what stops a stale answer hiding a change to it.
//
// WHAT IS CACHED is the simplified, joined result — one record per basin —
// not the three upstream payloads, for the reason eez.go gives: the join and
// the simplification are the expensive part and the cache should hold the
// answer.
//
// TERMS. The TFDD data-use note: "The data, coverages, and findings are not
// copyrighted, although due credit is appreciated." The requested credit is
// the source string below; a hot link to the project address "would be
// appreciated" for web use. The repo's own rights register flags "verify
// component lineage" — the BCU country outlines derive from a country
// dataset OSU does not name.
const (
	basinsBase     = "https://tfddmgmt.github.io/tfdd/assets/"
	basinsURL      = basinsBase + "Basin310_Master_20180511.geojson"
	basinsBCUURL   = basinsBase + "BCU310_Master_20180511.geojson"
	basinsTreatURL = basinsBase + "WorkingMasterTreatiesDB_20180428.csv"

	// A static 2018 release; a weekly poll is only so a fixed file is
	// re-read at all. The cache lives as long.
	basinsCacheTTL = 7 * 24 * time.Hour

	// THE CACHE HOLDS THE JOINED, SIMPLIFIED RESULT. Change the tolerance,
	// the budget, the record shape or a join, and bump this — otherwise the
	// old answer is served for up to a week while the new code looks like
	// it did nothing.
	basinsCache = "transboundary_basins_v1.json"

	// basinsVertexBudget is the ceiling on outline vertices published by
	// this source, all basins together.
	basinsVertexBudget = 60000

	// basinsTolerance is the Douglas–Peucker tolerance in degrees to start
	// from, doubled as many times as it takes to get under budget. Measured
	// against the 2018 file: about 27,000 vertices at this tolerance, so no
	// doubling happens today.
	basinsTolerance = 0.002

	basinsPrecision = "centre of the basin; the outline is the claim"

	basinsProvenance = "Product of the Transboundary Freshwater Diplomacy Database, " +
		"College of Earth, Ocean, and Atmospheric Sciences, Oregon State University " +
		"(Basin310/BCU310 2018-05-11, treaties 2018-04-28; not copyrighted, credit requested) — " +
		"https://transboundarywaters.science.oregonstate.edu"
)

// TransboundaryBasins publishes one centre mark and one outline per
// international river basin.
type TransboundaryBasins struct {
	client *http.Client

	// FetchRoutes is called by the poller straight after Fetch. The routes
	// are built during Fetch and parked here for it — same pattern, same
	// reason as EEZ: one poll, one download.
	mu     sync.RWMutex
	routes []Route
}

func NewTransboundaryBasins() *TransboundaryBasins {
	// Per-request budget. GitHub Pages delivers the 4.7 MB BCU file in a
	// few seconds; three minutes is for a bad evening, not a normal one.
	return &TransboundaryBasins{client: NewClient(3 * time.Minute)}
}

func (b *TransboundaryBasins) Name() string { return "transboundary_basins" }

// Interval matches the cache TTL: the disk copy is what makes a weekly poll
// survive restarts without re-downloading and re-joining 8 MB.
func (b *TransboundaryBasins) Interval() time.Duration { return basinsCacheTTL }

// Timeout covers a cold download of all three files plus the join. Once the
// cache exists a poll is milliseconds and this budget is never touched.
func (b *TransboundaryBasins) Timeout() time.Duration { return 10 * time.Minute }

// basinFC is the shape of Basin310_Master. Geometry is left raw so the
// Polygon/MultiPolygon split can be decoded by hand.
type basinFC struct {
	Features []struct {
		Props struct {
			Code      string  `json:"BCODE"`
			Name      string  `json:"Basin_Name"`
			Continent string  `json:"Continent_"`
			AreaKm2   float64 `json:"Area_km2"`
			Pop2020   float64 `json:"Pop_2020"`
			Dams      float64 `json:"Dams_Exist"`
		} `json:"properties"`
		Geometry struct {
			Type   string          `json:"type"`
			Coords json.RawMessage `json:"coordinates"`
		} `json:"geometry"`
	} `json:"features"`
}

// bcuFC is the shape of BCU310_Master, properties only. Not naming a
// geometry field is what makes the decoder skip 4.7 MB of outlines.
type bcuFC struct {
	Features []struct {
		Props struct {
			Code    string `json:"BCODE"`
			Country string `json:"adm0_name"`
		} `json:"properties"`
	} `json:"features"`
}

// basinRecord is one basin in the shape the cache stores.
type basinRecord struct {
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Continent string    `json:"continent,omitempty"`
	AreaKm2   float64   `json:"area_km2"`
	Pop2020   float64   `json:"pop_2020,omitempty"`
	Dams      float64   `json:"dams,omitempty"`
	Countries []string  `json:"countries"`
	Treaties  int       `json:"treaties"`
	Lat       float64   `json:"lat"`
	Lon       float64   `json:"lon"`
	Rings     [][]Coord `json:"rings"`
}

// basinCache is what transboundary_basins_v*.json holds: the joined records
// and the numbers that describe how they were simplified, so a reader of the
// cache can tell what it is looking at.
type basinCache struct {
	Tolerance float64       `json:"tolerance_deg"`
	Vertices  int           `json:"vertices"`
	Basins    []basinRecord `json:"basins"`
}

// Fetch returns one centre mark per basin and parks the outlines for
// FetchRoutes.
func (b *TransboundaryBasins) Fetch(ctx context.Context) ([]Point, error) {
	now := time.Now().UTC()

	var cache basinCache
	if err := cachedJSON("transboundary_basins", basinsCache, basinsCacheTTL, func() ([]byte, error) {
		return b.download(ctx)
	}, &cache); err != nil {
		return nil, fmt.Errorf("transboundary_basins: %w", err)
	}

	points := make([]Point, 0, len(cache.Basins))
	routes := make([]Route, 0, len(cache.Basins))
	for _, r := range cache.Basins {
		props := map[string]any{
			"basin":              r.Name,
			"code":               r.Code,
			"riparian_countries": strings.Join(r.Countries, ", "),
			"n_countries":        len(r.Countries),
			"area_km2":           r.AreaKm2,
			"treaties":           r.Treaties,
			"precision":          basinsPrecision,
			"source":             basinsProvenance,
		}
		if r.Continent != "" {
			props["continent"] = r.Continent
		}
		if r.Pop2020 > 0 {
			props["pop_2020"] = r.Pop2020
		}
		if r.Dams > 0 {
			props["dams"] = r.Dams
		}
		points = append(points, Point{
			ID:    "basin-" + r.Code,
			Lat:   r.Lat,
			Lon:   r.Lon,
			Label: r.Name,
			Time:  now,
			Props: props,
		})

		var segs []Segment
		for _, ring := range r.Rings {
			segs = append(segs, closedRing(ring)...)
		}
		if len(segs) == 0 {
			continue
		}
		routes = append(routes, Route{
			ID:       "basin-outline-" + r.Code,
			Label:    r.Name,
			Segments: segs,
			Props: map[string]any{
				"basin":              r.Name,
				"code":               r.Code,
				"riparian_countries": strings.Join(r.Countries, ", "),
				"n_countries":        len(r.Countries),
				"treaties":           r.Treaties,
				"precision":          fmt.Sprintf("outline simplified to %g° for display", cache.Tolerance),
				"source":             basinsProvenance,
			},
		})
	}

	b.mu.Lock()
	b.routes = routes
	b.mu.Unlock()

	slog.Info("transboundary_basins: built", "basins", len(points), "outlines", len(routes),
		"vertices", cache.Vertices, "tolerance_deg", cache.Tolerance)
	return points, nil
}

// FetchRoutes hands back the outlines built by the most recent Fetch.
func (b *TransboundaryBasins) FetchRoutes(ctx context.Context) ([]Route, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.routes, nil
}

// download fetches the three files, joins them and simplifies to budget. It
// is the `download` half of cachedJSON, so what it returns is what is
// written to disk.
func (b *TransboundaryBasins) download(ctx context.Context) ([]byte, error) {
	raw, err := getBody(ctx, b.client, basinsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("basins: %w", err)
	}
	var basins basinFC
	if err := json.Unmarshal(raw, &basins); err != nil {
		return nil, fmt.Errorf("basins: decode %d bytes: %w", len(raw), err)
	}
	if len(basins.Features) == 0 {
		return nil, fmt.Errorf("basins: no features in %d bytes", len(raw))
	}

	raw, err = getBody(ctx, b.client, basinsBCUURL, nil)
	if err != nil {
		return nil, fmt.Errorf("bcu: %w", err)
	}
	var bcu bcuFC
	if err := json.Unmarshal(raw, &bcu); err != nil {
		return nil, fmt.Errorf("bcu: decode %d bytes: %w", len(raw), err)
	}
	countries := map[string]map[string]bool{}
	for _, f := range bcu.Features {
		p := f.Props
		if p.Code == "" || p.Country == "" {
			continue
		}
		if countries[p.Code] == nil {
			countries[p.Code] = map[string]bool{}
		}
		countries[p.Code][p.Country] = true
	}
	if len(countries) == 0 {
		return nil, fmt.Errorf("bcu: no basin-country units in %d bytes", len(raw))
	}

	// Treaties are a bonus: a bad CSV costs the count, not the layer.
	raw, err = getBody(ctx, b.client, basinsTreatURL, nil)
	var treaties map[string]int
	if err == nil {
		treaties, err = basinTreaties(raw)
	}
	if err != nil {
		slog.Warn("transboundary_basins: treaties unavailable, counts will be zero", "err", err)
		treaties = map[string]int{}
	}

	// Decode every ring, then simplify all of them at one tolerance and
	// double until the total is under budget. Each basin's centre is the
	// vertex average of its largest outer ring, from the ORIGINAL vertices:
	// simplification must not move the mark.
	type shape struct {
		rec   basinRecord
		rings [][]Coord
	}
	shapes := make([]shape, 0, len(basins.Features))
	for _, f := range basins.Features {
		p := f.Props
		if p.Code == "" {
			continue
		}
		rings, outer, err := basinRings(f.Geometry.Type, f.Geometry.Coords)
		if err != nil {
			slog.Warn("transboundary_basins: bad geometry", "basin", p.Name, "err", err)
			continue
		}
		var names []string
		for c := range countries[p.Code] {
			names = append(names, c)
		}
		sort.Strings(names)
		lat, lon := ringCentre(outer)
		shapes = append(shapes, shape{
			rec: basinRecord{
				Code: p.Code, Name: p.Name, Continent: p.Continent,
				AreaKm2: p.AreaKm2, Pop2020: p.Pop2020, Dams: p.Dams,
				Countries: names, Treaties: treaties[p.Code], Lat: lat, Lon: lon,
			},
			rings: rings,
		})
	}

	tol := basinsTolerance
	var out basinCache
	for {
		out = basinCache{Tolerance: tol, Basins: make([]basinRecord, 0, len(shapes))}
		for _, s := range shapes {
			rec := s.rec
			rec.Rings = nil
			for _, ring := range s.rings {
				sr := simplifyLine(ring, tol)
				// A closed triangle is four vertices; anything smaller is
				// a hole that simplified to a line and would draw as one.
				if len(sr) < 4 {
					continue
				}
				out.Vertices += len(sr)
				rec.Rings = append(rec.Rings, sr)
			}
			out.Basins = append(out.Basins, rec)
		}
		if out.Vertices <= basinsVertexBudget {
			break
		}
		tol *= 2
		if tol > 1 {
			return nil, fmt.Errorf("could not simplify %d basins under %d vertices", len(shapes), basinsVertexBudget)
		}
	}
	sort.Slice(out.Basins, func(i, j int) bool { return out.Basins[i].Code < out.Basins[j].Code })

	slog.Info("transboundary_basins: simplified", "basins", len(out.Basins),
		"vertices", out.Vertices, "tolerance_deg", tol, "with_treaties", len(treaties))
	return json.Marshal(out)
}

// basinRings decodes a Polygon or MultiPolygon into its rings, outer and
// holes alike, and picks the outer ring with the largest plane area to be
// the one the centre mark is computed from. For the seven MultiPolygon
// basins that is the mainland, not an outlying fragment.
func basinRings(typ string, coords json.RawMessage) (rings [][]Coord, outer []Coord, err error) {
	var polys [][][]Coord
	switch typ {
	case "Polygon":
		var p [][]Coord
		if err := json.Unmarshal(coords, &p); err != nil {
			return nil, nil, err
		}
		polys = [][][]Coord{p}
	case "MultiPolygon":
		if err := json.Unmarshal(coords, &polys); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, fmt.Errorf("unexpected geometry %q", typ)
	}
	var best float64
	for _, p := range polys {
		for i, ring := range p {
			if len(ring) < 4 {
				continue
			}
			rings = append(rings, ring)
			if i == 0 {
				if a := ringArea(ring); a > best {
					best, outer = a, ring
				}
			}
		}
	}
	if outer == nil {
		return nil, nil, fmt.Errorf("no ring with four vertices")
	}
	return rings, outer, nil
}

// ringArea is the shoelace formula in plane degrees squared — only ever
// compared against itself, never reported.
func ringArea(ring []Coord) float64 {
	var s float64
	for i := 1; i < len(ring); i++ {
		s += ring[i-1][0]*ring[i][1] - ring[i][0]*ring[i-1][1]
	}
	return math.Abs(s) / 2
}

// basinTreaties counts distinct treaty ids per basin code from the working
// master CSV.
//
// THE CSV IS ONE ROW PER TREATY PER BASIN-COUNTRY PAIR, so the same treaty
// appears once for each signatory on each basin it names; counting rows
// would multiply the Danube's 46 treaties by its riparians. The 2016Update ID
// column is the treaty's identity (never empty in the 2018 file; DocumentName
// is the fallback if it ever is). Rows under the basin code UNKN — 84 of
// them — are treaties TFDD could not place in a basin, and go nowhere.
//
// The file starts with a UTF-8 byte-order mark and its free-text columns hold
// embedded newlines and stray quotes, hence the BOM strip and LazyQuotes.
func basinTreaties(raw []byte) (map[string]int, error) {
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	r.LazyQuotes = true
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 {
		return nil, fmt.Errorf("%d rows", len(rows))
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[strings.TrimSpace(h)] = i
	}
	codeCol, ok := col["BCODE"]
	if !ok {
		return nil, fmt.Errorf("no BCODE column in header %q", rows[0])
	}
	// A missing column must read as "absent", not as column 0 — Entry ID,
	// which is unique per row and would count every row as its own treaty.
	idCol, nameCol := -1, -1
	if i, ok := col["2016Update ID"]; ok {
		idCol = i
	}
	if i, ok := col["DocumentName"]; ok {
		nameCol = i
	}
	if idCol < 0 && nameCol < 0 {
		return nil, fmt.Errorf("neither 2016Update ID nor DocumentName in header %q", rows[0])
	}
	seen := map[string]map[string]bool{}
	for _, row := range rows[1:] {
		if len(row) <= codeCol {
			continue
		}
		code := strings.TrimSpace(row[codeCol])
		if code == "" || code == "UNKN" {
			continue
		}
		id := ""
		if idCol >= 0 && idCol < len(row) {
			id = strings.TrimSpace(row[idCol])
		}
		if (id == "" || id == "0") && nameCol >= 0 && nameCol < len(row) {
			id = squash(row[nameCol])
		}
		if id == "" {
			continue
		}
		if seen[code] == nil {
			seen[code] = map[string]bool{}
		}
		seen[code][id] = true
	}
	out := make(map[string]int, len(seen))
	for code, ids := range seen {
		out[code] = len(ids)
	}
	return out, nil
}
