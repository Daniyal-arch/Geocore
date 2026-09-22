package feed

import (
	"archive/zip"
	"bytes"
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

// Gas pipelines — the physical, often underground or undersea, European
// natural gas transmission network: the lines that make one country's supply
// another's problem. Nord Stream, TAP, the Ukraine transit corridor, the
// interconnection points where a German TSO's pipe becomes a Czech one.
//
// # THE SOURCE, AND THE RECORD THAT LOOKS RIGHT BUT ISN'T
//
// SciGRID_gas (DLR-VE) publishes several Zenodo records under the project
// name, and one of them is literally titled "SciGRID_gas Cons" — which reads
// like "the consolidated network" and is NOT: CONS.zip (record 5529710) is
// gas CONSUMPTION by NUTS region (demand nodes, no pipeline geometry
// whatsoever). The real merged network — every raw source (GIE, LKD, INET,
// EMAP, NO) joined into one graph — is published as "SciGRID_gas IGGIELGN"
// (record id 4767098, doi 10.5281/zenodo.4767098, version 1.1.2, CC BY 4.0).
// Pinned to this record id rather than its /versions/latest, the same
// defensive choice gridinterconnectors.go makes and for the same reason: a
// future schema change upstream must not silently break this parser's field
// assumptions.
//
// # THE CSV IS NOT CSV-SAFE; THE GEOJSON IS READ INSTEAD
//
// Every IGGIELGN_*.csv file carries param/uncertainty/method columns as
// PYTHON REPR TEXT — single-quoted strings, bare `None` for null, nested
// lists — not valid JSON and not something encoding/json can touch. The
// sibling .geojson file carries the EXACT SAME fields as a real JSON object
// (double quotes, `null`, proper arrays), so this source reads
// IGGIELGN_PipeSegments.geojson only and never opens the CSV.
//
// # THE GEOMETRY TRAP: THE LINESTRING IS A CHORD, NOT THE ROUTE
//
// Measured across all 6,323 features: geometry.coordinates is ALWAYS
// exactly 2 points — the two endpoint nodes, a straight line between them.
// The actual digitized pipeline path lives inside properties.param as
// path_lat/path_long, parallel arrays of 0 to 156 intermediate waypoints
// (measured), ordered from endpoint 0 toward endpoint 1. Publishing the raw
// geometry alone would draw every pipeline in Europe as a dead-straight
// line between two nodes; the real route here is built as
// [endpoint0, path point 0, path point 1, ..., endpoint1].
//
// # COUNTRY RESOLUTION: A POSITIONAL FIELD, NO POINT-IN-POLYGON NEEDED
//
// properties.country_code is a 2-element array, positionally matching
// geometry.coordinates: country_code[0] is the country of coordinates[0],
// country_code[1] of coordinates[1] — no boundary lookup required at all,
// unlike a source that only has raw coordinates. A segment is CROSS-BORDER
// when the two codes differ. Two things that difference alone does not
// catch:
//
//   - "XX" marks international waters / offshore — not a real country. It
//     appears on 1,196 of 12,646 endpoint slots (measured), almost always on
//     one end of an interconnector reaching into the sea (a Nord Stream
//     landfall segment, for instance) or a cross-border pipe whose second
//     half is a separate domestic segment. "XX" simply never resolves
//     through SharedCountries, so an "XX"-involving pair is dropped by the
//     same "both ends must resolve" rule that drops anything else this
//     table has never heard of — no special case needed for it, but see the
//     count below.
//   - "EL" (Greece, the EU's own ISO exception used in some official data)
//     appears twice; the World Bank table behind SharedCountries uses "GR",
//     so "EL" is aliased to "GR" locally before Resolve is called.
//
// Measured: 320 segments have two DIFFERING raw codes; 226 of those resolve
// to two distinct real countries (the other 94 involve "XX"). Resolution
// runs fresh on every Fetch, not baked into the 30-day disk cache — the
// shared country table loads in the background and may still be empty the
// first time this source polls, the identical reasoning alliances.go and
// gridinterconnectors.go give for the same pattern.
//
// # NO REAL PIPELINE NAMES — BORDER POINTS ARE JOINED IN AS THE NEXT BEST THING
//
// IGGIELGN's own `name` property is BYTE-IDENTICAL to `id` for all 6,323
// segments (verified by diff) — never "Nord Stream", never "TAP", always a
// bare source-system id (EntsoG_Map_*, LKD_PS_*, INET_PL_*, NSG_* for the
// North Sea grid, NO_* for Norway). What the dataset DOES carry, in a
// separate file, is IGGIELGN_BorderPoints.geojson: 109 real, named
// interconnection points (Uzhgorod, Budince, Waidhaus-style names,
// OudeStatenzijl, Jemgum...) each with a Point geometry. This file joins a
// pipe segment to a border point by EXACT coordinate match against either of
// the segment's two endpoints — about half of the 226 cross-border segments
// (measured) land exactly on a named crossing this way. `interconnection_point`
// carries the match when found; `name` falls back to the bare segment id
// when it is not, rather than fabricating a pipeline system name the source
// does not provide.
//
// # NO STATUS FIELD
//
// end_year is null on every one of the 226 cross-border segments in this
// release (measured) and nothing else in the schema marks
// operational/planned/under-construction, so `status` is simply omitted
// rather than asserted as "operational" on the strength of an absence.
//
// # THE VERTEX BUDGET IS A NON-EVENT HERE
//
// 226 cross-border segments, ~1,625 vertices at full resolution (measured) —
// nowhere near the 60,000 target, so nothing is actually simplified today.
// simplifyLine is still wired up with the same doubling-tolerance guard
// eez.go/road_corridors.go/gridinterconnectors.go use, as insurance against
// a future upstream release adding enough segments to matter.
//
// # RIGHTS
//
// CC BY 4.0. Sandoval, Diettrich, Pluta, Medjroubi (DLR-VE),
// doi:10.5281/zenodo.4767098.
const (
	gasZipURL = "https://zenodo.org/api/records/4767098/files/IGGIELGN.zip/content"

	// A pinned, versioned Zenodo release; the monthly poll only needs to
	// survive a process restart without a cold 21 MB re-download every time.
	gasCacheTTL  = 30 * 24 * time.Hour
	gasCacheFile = "gas_pipelines_v1.json"

	// gasVertexBudget/gasTolerance mirror gridinterconnectors.go's doubling
	// guard. Measured today: ~1,625 vertices across 226 segments — this
	// never fires, and that is fine; it exists for the release that changes
	// that.
	gasVertexBudget = 60000
	gasTolerance    = 0.0005

	gasPrecision = "SciGRID_gas pipeline centerline: node-to-node geometry spliced with the " +
		"source's own routed waypoints where recorded, a straight chord between nodes where not"

	gasProvenance = "SciGRID_gas IGGIELGN v1.1.2 (Sandoval, Diettrich, Pluta, Medjroubi; DLR-VE), " +
		"doi:10.5281/zenodo.4767098, CC BY 4.0"
)

// gasCountryAlias corrects the one non-ISO2 code IGGIELGN's country_code
// field is known to carry that SharedCountries' World Bank backing table
// does not recognise under that spelling. "XX" (international
// waters/offshore) is deliberately NOT aliased here — it has no real
// country to alias to, and is meant to fail resolution.
var gasCountryAlias = map[string]string{"EL": "GR"}

// GasPipelines publishes one route (and one midpoint mark) per cross-border
// SciGRID_gas pipe segment.
type GasPipelines struct {
	client *http.Client

	// routes is built during Fetch and parked here for the poller's
	// FetchRoutes call straight after — one poll, one download, the same
	// shape eez.go and gridinterconnectors.go use.
	mu     sync.RWMutex
	routes []Route
}

func NewGasPipelines() *GasPipelines {
	// One request for a 21 MB zip; three minutes covers a slow Zenodo
	// evening. The whole-poll budget is Timeout below.
	return &GasPipelines{client: NewClient(3 * time.Minute)}
}

func (g *GasPipelines) Name() string { return "gas_pipelines" }

// Interval matches the cache TTL: a static, versioned release only needs
// re-reading often enough for the disk cache to survive a restart.
func (g *GasPipelines) Interval() time.Duration { return gasCacheTTL }

// Timeout covers a cold download, unzip and parse of the full network (all
// 6,323 segments, not just the 226 cross-border ones) plus country
// resolution. Once the disk cache exists a poll is milliseconds.
func (g *GasPipelines) Timeout() time.Duration { return 5 * time.Minute }

// gasFeatureCollection is the shape of IGGIELGN_PipeSegments.geojson.
type gasFeatureCollection struct {
	Features []gasFeature `json:"features"`
}

type gasFeature struct {
	Geometry struct {
		Type        string  `json:"type"`
		Coordinates []Coord `json:"coordinates"` // always exactly 2 — see the package doc comment
	} `json:"geometry"`
	Properties gasSegmentProps `json:"properties"`
}

type gasSegmentProps struct {
	// Name is identical to ID for every feature (verified) — carried here
	// only so that stays visible to anyone re-checking the claim; never read.
	Name        string   `json:"name"`
	ID          string   `json:"id"`
	CountryCode []string `json:"country_code"`
	Param       gasParam `json:"param"`
}

// gasParam is properties.param — the part of the schema that would be an
// unparseable Python repr string in the CSV sibling and is plain JSON here.
type gasParam struct {
	DiameterMM     *float64  `json:"diameter_mm"`
	MaxCapM3PerDay *float64  `json:"max_cap_M_m3_per_d"` // million m3/day
	MaxPressureBar *float64  `json:"max_pressure_bar"`
	LengthKm       *float64  `json:"length_km"`
	IsHGas         *int      `json:"is_H_gas"` // 1 = H-gas, 0 = L-gas (e.g. Groningen-sourced)
	StartYear      *int      `json:"start_year"`
	PathLat        []float64 `json:"path_lat"` // intermediate waypoints — see the geometry-trap note above
	PathLong       []float64 `json:"path_long"`
}

// gasBorderFeatureCollection is the shape of IGGIELGN_BorderPoints.geojson —
// properties only need a name; the join is by exact coordinate match.
type gasBorderFeatureCollection struct {
	Features []gasBorderFeature `json:"features"`
}

type gasBorderFeature struct {
	Geometry struct {
		Coordinates Coord `json:"coordinates"`
	} `json:"geometry"`
	Properties struct {
		Name string `json:"name"`
	} `json:"properties"`
}

// gasSegment is one cross-border candidate as the cache stores it: raw
// ISO2 country codes (resolved to ISO3 fresh on every Fetch, not baked into
// the disk cache — see the package doc comment) and the full spliced route.
type gasSegment struct {
	ID             string   `json:"id"`
	Crossing       string   `json:"crossing,omitempty"` // named interconnection point, when matched
	FromCC         string   `json:"from_cc"`
	ToCC           string   `json:"to_cc"`
	DiameterMM     *float64 `json:"diameter_mm,omitempty"`
	CapacityMcmDay *float64 `json:"capacity_mcm_per_day,omitempty"`
	MaxPressureBar *float64 `json:"max_pressure_bar,omitempty"`
	LengthKm       *float64 `json:"length_km,omitempty"`
	IsHGas         *int     `json:"is_h_gas,omitempty"`
	StartYear      *int     `json:"start_year,omitempty"`
	Coords         []Coord  `json:"coords"`
}

// gasCache is what gas_pipelines_v1.json holds.
type gasCache struct {
	Tolerance        float64      `json:"tolerance_deg"`
	Vertices         int          `json:"vertices"`
	TotalSegments    int          `json:"total_segments"`    // every pipe segment examined, domestic included
	CrossingsMatched int          `json:"crossings_matched"` // segments joined to a named border point
	Segments         []gasSegment `json:"segments"`
}

func (g *GasPipelines) Fetch(ctx context.Context) ([]Point, error) {
	var cache gasCache
	if err := cachedJSON("gas_pipelines", gasCacheFile, gasCacheTTL, func() ([]byte, error) {
		return g.download(ctx)
	}, &cache); err != nil {
		return nil, fmt.Errorf("gas_pipelines: %w", err)
	}

	// Resolved fresh every poll — see the package doc comment on why this is
	// not baked into the cache.
	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			slog.Warn("gas_pipelines: country table unavailable, segments will not resolve this poll", "err", err)
		}
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(cache.Segments))
	routes := make([]Route, 0, len(cache.Segments))
	unresolved := map[string]bool{}

	for _, s := range cache.Segments {
		if len(s.Coords) < 2 {
			continue
		}
		from, ok0 := countries.Resolve(gasNormalizeCC(s.FromCC))
		to, ok1 := countries.Resolve(gasNormalizeCC(s.ToCC))
		if !ok0 || !ok1 || from.ISO3 == to.ISO3 {
			unresolved[s.FromCC+"-"+s.ToCC] = true
			continue
		}

		name := s.Crossing
		if name == "" {
			name = s.ID
		}
		id := "gaspipe-" + s.ID
		label := fmt.Sprintf("%s (%s ↔ %s)", name, from.ISO3, to.ISO3)

		props := map[string]any{
			"name":      name,
			"from":      from.ISO3,
			"to":        to.ISO3,
			"precision": gasPrecision,
			"source":    gasProvenance,
		}
		if s.Crossing != "" {
			props["interconnection_point"] = s.Crossing
		}
		if s.DiameterMM != nil {
			props["diameter_mm"] = *s.DiameterMM
		}
		if s.CapacityMcmDay != nil {
			props["capacity_mcm_per_day"] = *s.CapacityMcmDay
		}
		if s.MaxPressureBar != nil {
			props["max_pressure_bar"] = *s.MaxPressureBar
		}
		if s.LengthKm != nil {
			props["length_km"] = math.Round(*s.LengthKm*10) / 10
		}
		if s.IsHGas != nil {
			props["h_gas"] = *s.IsHGas == 1
		}
		if s.StartYear != nil {
			props["start_year"] = *s.StartYear
		}

		segs := []Segment{Segment(s.Coords)}
		routes = append(routes, Route{ID: id, Label: label, Segments: segs, Props: props})

		mid := roadMidpoint(segs)
		points = append(points, Point{
			ID: id, Lat: mid[1], Lon: mid[0], Label: label, Time: now, Props: props,
		})
	}

	for pair := range unresolved {
		slog.Warn("gas_pipelines: unresolved or same-country endpoint pair", "pair", pair)
	}

	sort.Slice(routes, func(i, j int) bool { return routes[i].ID < routes[j].ID })
	sort.Slice(points, func(i, j int) bool { return points[i].ID < points[j].ID })

	g.mu.Lock()
	g.routes = routes
	g.mu.Unlock()

	slog.Info("gas_pipelines: built", "segments", len(points), "total_examined", cache.TotalSegments,
		"crossings_matched", cache.CrossingsMatched, "vertices", cache.Vertices, "tolerance_deg", cache.Tolerance)
	return points, nil
}

// FetchRoutes hands back the lines built by the most recent Fetch.
func (g *GasPipelines) FetchRoutes(ctx context.Context) ([]Route, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.routes, nil
}

// download fetches the IGGIELGN zip, reads the two geojson files it needs
// straight out of it (readZipFile/zipRealFile are chinaprojects.go's, shared
// package-wide), splices each segment's real route, joins named border
// crossings by exact coordinate, keeps only segments whose two endpoint
// country codes differ, simplifies to budget and returns the bytes
// cachedJSON will write to disk. Country resolution happens later, in
// Fetch — see the package doc comment.
func (g *GasPipelines) download(ctx context.Context) ([]byte, error) {
	raw, err := getBody(ctx, g.client, gasZipURL, nil)
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("open zip (%d bytes): %w", len(raw), err)
	}

	var pipeFile, borderFile *zip.File
	for _, f := range zr.File {
		if !zipRealFile(f.Name) {
			continue
		}
		switch {
		case strings.HasSuffix(f.Name, "IGGIELGN_PipeSegments.geojson"):
			pipeFile = f
		case strings.HasSuffix(f.Name, "IGGIELGN_BorderPoints.geojson"):
			borderFile = f
		}
	}
	if pipeFile == nil {
		return nil, fmt.Errorf("no IGGIELGN_PipeSegments.geojson in zip (%d entries)", len(zr.File))
	}

	pipeRaw, err := readZipFile(pipeFile)
	if err != nil {
		return nil, fmt.Errorf("read PipeSegments.geojson: %w", err)
	}
	var fc gasFeatureCollection
	if err := json.Unmarshal(pipeRaw, &fc); err != nil {
		return nil, fmt.Errorf("decode PipeSegments.geojson (%d bytes): %w", len(pipeRaw), err)
	}
	// 6,323 measured; a count in the low hundreds means the file's shape
	// changed underneath this parser.
	if len(fc.Features) < 1000 {
		return nil, fmt.Errorf("only %d pipe segments — the file's shape changed", len(fc.Features))
	}

	crossingByCoord := map[string]string{}
	if borderFile != nil {
		if bRaw, err := readZipFile(borderFile); err == nil {
			var bfc gasBorderFeatureCollection
			if err := json.Unmarshal(bRaw, &bfc); err == nil {
				for _, bf := range bfc.Features {
					if name := strings.TrimSpace(bf.Properties.Name); name != "" {
						crossingByCoord[gasCoordKey(bf.Geometry.Coordinates)] = name
					}
				}
			} else {
				slog.Warn("gas_pipelines: BorderPoints.geojson did not decode, crossings will be unnamed", "err", err)
			}
		}
	} else {
		slog.Warn("gas_pipelines: no IGGIELGN_BorderPoints.geojson in zip, crossings will be unnamed")
	}

	var segs []gasSegment
	matched := 0
	for _, f := range fc.Features {
		cc := f.Properties.CountryCode
		if len(cc) != 2 || len(f.Geometry.Coordinates) != 2 {
			continue
		}
		cc0 := strings.ToUpper(strings.TrimSpace(cc[0]))
		cc1 := strings.ToUpper(strings.TrimSpace(cc[1]))
		if cc0 == "" || cc1 == "" || cc0 == cc1 {
			continue // domestic segment — not this layer's business
		}

		p := f.Properties.Param
		n := len(p.PathLat)
		if len(p.PathLong) < n {
			n = len(p.PathLong)
		}
		coords := make([]Coord, 0, n+2)
		coords = append(coords, f.Geometry.Coordinates[0])
		for i := 0; i < n; i++ {
			coords = append(coords, Coord{p.PathLong[i], p.PathLat[i]})
		}
		coords = append(coords, f.Geometry.Coordinates[1])

		crossing := crossingByCoord[gasCoordKey(f.Geometry.Coordinates[0])]
		if crossing == "" {
			crossing = crossingByCoord[gasCoordKey(f.Geometry.Coordinates[1])]
		}
		crossing = gasCleanCrossingName(crossing)
		if crossing != "" {
			matched++
		}

		segs = append(segs, gasSegment{
			ID: f.Properties.ID, Crossing: crossing,
			FromCC: cc0, ToCC: cc1,
			DiameterMM: p.DiameterMM, CapacityMcmDay: p.MaxCapM3PerDay,
			MaxPressureBar: p.MaxPressureBar, LengthKm: p.LengthKm,
			IsHGas: p.IsHGas, StartYear: p.StartYear,
			Coords: coords,
		})
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("zero cross-border candidate segments from %d total — country_code field shape changed", len(fc.Features))
	}

	// Simplify to budget, working from each segment's ORIGINAL coordinates
	// on every pass (gridinterconnectors.go's exact pattern) so repeated
	// coarsening never compounds. A no-op today — see the package doc
	// comment — kept as insurance for a future, larger release.
	orig := make([][]Coord, len(segs))
	for i := range segs {
		orig[i] = segs[i].Coords
	}
	tol := gasTolerance
	var vertices int
	for {
		vertices = 0
		for i := range segs {
			s := simplifyLine(orig[i], tol)
			if len(s) < 2 {
				s = []Coord{orig[i][0], orig[i][len(orig[i])-1]}
			}
			segs[i].Coords = s
			vertices += len(s)
		}
		if vertices <= gasVertexBudget || tol > 1 {
			break
		}
		tol *= 2
	}

	sort.Slice(segs, func(i, j int) bool { return segs[i].ID < segs[j].ID })

	slog.Info("gas_pipelines: parsed", "cross_border_candidates", len(segs), "total_segments", len(fc.Features),
		"crossings_matched", matched, "vertices", vertices, "tolerance_deg", tol)

	return json.Marshal(gasCache{
		Tolerance: tol, Vertices: vertices,
		TotalSegments: len(fc.Features), CrossingsMatched: matched,
		Segments: segs,
	})
}

// gasNormalizeCC applies the one known non-ISO2 alias — see gasCountryAlias.
func gasNormalizeCC(cc string) string {
	if alias, ok := gasCountryAlias[cc]; ok {
		return alias
	}
	return cc
}

// gasCoordKey is the join key between a pipe segment endpoint and a border
// point: five decimal places (~1.1 m at the equator) is tight enough that an
// unrelated point never collides and loose enough that float round-tripping
// through two different upstream files still matches — measured: 109 of 226
// cross-border segments land on a border point at this precision.
func gasCoordKey(c Coord) string {
	return fmt.Sprintf("%.5f,%.5f", c[0], c[1])
}

// gasCleanCrossingName turns IGGIELGN_BorderPoints' own naming style —
// "Uzhgorod_[218]", "Beregdaroc_800_[229]" — into a readable label: the
// trailing "_[entsog id]" bracket is upstream bookkeeping, not part of the
// place name, and underscores read as spaces to a human.
func gasCleanCrossingName(s string) string {
	if s == "" {
		return ""
	}
	if i := strings.LastIndex(s, "_["); i >= 0 {
		s = s[:i]
	}
	return strings.ReplaceAll(s, "_", " ")
}
