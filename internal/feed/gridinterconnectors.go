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
	"strconv"
	"strings"
	"sync"
	"time"
)

// Grid interconnectors — the cross-border high-voltage lines and HVDC links
// that physically tie one country's electricity grid to another's, many of
// them undersea or underground cables nobody can see from a map of pylons:
// NordLink (Norway-Germany, under the North Sea), IFA1/IFA2 (France-UK,
// under the Channel), BritNed, NordBalt, and the rest.
//
// THE SOURCE. The PyPSA-Eur project's prebuilt European high-voltage grid,
// built from OpenStreetMap by Overpass query plus a cleaning pass, published
// on Zenodo and described in Xiong, Fioriti, Neumann, Riepin & Brown,
// "Modelling the high-voltage grid using open data for Europe and beyond",
// Scientific Data 12, 277 (2025) (https://doi.org/10.1038/s41597-025-04550-7).
// Zenodo has since moved past the version the paper describes — v0.7 as of
// this writing carries a reshaped schema (renamed columns, an added Kosovo
// bus, a bundled interactive map). THIS FILE IS PINNED TO v0.3
// (10.5281/zenodo.13358976, record id 13358976), the release the paper's
// own headline numbers match exactly: 5,848 buses, 7,320 AC lines/cables,
// 1,059 transformers (verified by hand: 5,849/7,321/1,060 CSV rows minus one
// header row apiece). The one number that does NOT match is DC links: the
// paper says 36, the v0.3 file ships 37 rows in links.csv — an off-by-one
// between the paper's prose and its own cited data release, left
// undocumented upstream. Pinning to a specific record id (rather than the
// record's own /versions/latest) is deliberate: a future schema change
// upstream must not silently break this parser's column-name assumptions.
//
// THE FILES ARE NOT VALID RFC4180 CSV. Every row's last column is a WKT
// geometry string wrapped in a stray SINGLE quote (not the CSV double-quote
// that would make it one escaped field) containing UNESCAPED commas between
// coordinate pairs, e.g. bare in the file:
//
//	relation/16213216,6041,869,525.0,1400.0,623000.5,t,f,'LINESTRING (10.51 55.37, 10.52 55.36, ...)'
//
// A standard fixed-width CSV read misaligns every column from `length`
// onward for any row with more than one vertex — which is every row. The fix
// here: find the geometry column BY NAME, assert it is the LAST column (a
// loud error if a future release moves it), and rejoin every field from
// there onward with commas before WKT-parsing the reconstituted string. This
// is the single most important trap in this file — get it wrong and every
// numeric column silently reads as garbage rather than failing to parse.
//
// bus0/bus1 IN lines.csv/links.csv ARE PyPSA-Eur's OWN INTEGER bus_id, not
// the "way/12345" OpenStreetMap-style id that IS the record's own line_id/
// link_id. The join is bus_id -> bus_id against buses.csv, never against the
// OSM reference carried in the id string.
//
// COUNTRY RESOLUTION. buses.csv carries an explicit ISO 3166-1 alpha-2
// `country` column already (AL, DE, NO, GB, ...) — no point-in-polygon or
// nearest-capital guess needed, unlike sources that only have coordinates.
// A line/link is CROSS-BORDER when its two endpoint buses resolve to
// different countries. Resolution through SharedCountries(nil).Resolve runs
// on EVERY Fetch, not baked into the 30-day disk cache — the shared table
// loads in the background and can still be empty the first time this source
// polls; freezing an unresolved record into a month-long cache would be
// wrong for the reason alliances.go gives for the identical pattern.
//
// NO NAME FIELD ANYWHERE. Neither buses.csv (just a bare "Substation" symbol)
// nor lines.csv/links.csv carries a cable or substation name — only the OSM
// way/relation id. Every well-known interconnector (NordLink, IFA2, BritNed)
// has a name in the real world that simply is not in this file. The label
// published here is synthesized from country pair + kind + voltage; the OSM
// id is carried through as `osm_id`/`osm_url` so a reader can look the real
// name up. Checked by hand for the live test: matching each cross-border DC
// link's (country pair, voltage_kv, p_nom) against public interconnector
// specs identifies nearly all 29 as a specific named cable — NordLink
// (DE-NO, 525 kV, 1400 MW), North Sea Link (GB-NO, 515 kV, 1400 MW), Viking
// Link (GB-DK, 525 kV, 1400 MW), IFA1 (GB-FR, 270 kV, 2000 MW), BritNed
// (GB-NL, 450 kV, 1000 MW), NorNed (NO-NL, 450 kV, 700 MW), ALEGrO, Nemo
// Link, COBRAcable, Baltic Cable, Kontek, Konti-Skan, EstLink 1/2,
// Fenno-Skan, NordBalt, SwePol Link, GRITA, the Italy-Montenegro link — but
// that lookup is NOT baked into production code, because two GB-FR links
// (relation/10377412 and relation/15772117) share an identical fingerprint
// of 320 kV / 1000 MW — IFA2 and ElecLink are electrically indistinguishable
// from rating alone, and guessing which is which would be a fabrication.
//
// AC LINES CARRY NO POWER RATING. lines.csv has voltage and a circuit count,
// never a MW figure (that would need an assumed per-circuit thermal limit
// the dataset does not supply). Only links.csv (DC) carries p_nom. The
// `capacity_mw` prop therefore only ever appears on kind="DC" records.
//
// THE BUDGET. Of 7,320 AC lines, 200 cross a border — comfortably under the
// ~1,000 ceiling that would otherwise force a top-by-voltage cut, so every
// one is published, capped only defensively by gridACCeiling. Of 37 DC
// links, 29 cross a border; the other 8 are real HVDC assets that begin and
// end in the same country (the Great Belt link inside Denmark, Western Link
// inside Great Britain, and similar) and are correctly excluded from a layer
// scoped to cross-border interconnectors — meaning this layer's DC count is
// not the paper's "36", by construction, not by parsing error.
//
// RICHER GEOMETRY EXISTS AND IS USED. Both lines.csv and links.csv carry a
// full LINESTRING per row — the actual digitized OSM way/relation, not a
// synthetic bus-to-bus chord — so a genuinely undersea DC route (relation/
// 10377412, IFA2, GB-FR: 4,313 vertices) draws as the real cable path.
// Combined cross-border vertex count runs to roughly 36,500 at full
// resolution, comfortably under the same 60,000-vertex display budget
// basins.go and road_corridors.go use; Douglas-Peucker simplification (see
// simplifyLine in eez.go) is wired up the same doubling-tolerance way those
// sources use it, as insurance against a future upstream version adding
// enough countries/links to matter, even though it does nothing today.
const (
	gridBusesURL = "https://zenodo.org/api/records/13358976/files/buses.csv/content"
	gridLinesURL = "https://zenodo.org/api/records/13358976/files/lines.csv/content"
	gridLinksURL = "https://zenodo.org/api/records/13358976/files/links.csv/content"

	// A static, versioned Zenodo release; a monthly poll is only so the disk
	// cache is re-read at all after a process restart.
	gridCacheTTL  = 30 * 24 * time.Hour
	gridCacheFile = "grid_interconnectors_v1.json"

	// gridACCeiling is a defensive cap, not the number actually hit: 200 of
	// 7,320 AC lines cross a border today. If a future upstream version adds
	// enough countries to push that past this ceiling, the top-voltage lines
	// are kept rather than an unbounded route count reaching the client.
	gridACCeiling = 1000

	gridVertexBudget = 60000
	gridTolerance    = 0.0005

	gridPrecision = "digitized OpenStreetMap way/relation geometry, PyPSA-Eur cleaned; " +
		"straight bus-to-bus chord only if the source geometry failed to parse"

	gridProvenance = "PyPSA-Eur open high-voltage grid dataset v0.3 (Zenodo 10.5281/zenodo.13358976), " +
		"Xiong, Neumann & Brown; described in Xiong et al., \"Modelling the high-voltage grid using open " +
		"data for Europe and beyond\", Scientific Data 12, 277 (2025) — Open Data Commons Open Database " +
		"License (ODbL) 1.0, (c) OpenStreetMap contributors"
)

// GridInterconnectors publishes one route (and one midpoint mark) per
// cross-border AC line or DC link in the PyPSA-Eur grid.
type GridInterconnectors struct {
	client *http.Client

	// routes is built during Fetch and parked here for FetchRoutes straight
	// after — one poll, one download, the same shape basins.go and EEZ use.
	mu     sync.RWMutex
	routes []Route
}

func NewGridInterconnectors() *GridInterconnectors {
	// lines.csv alone is ~16-20 MB; buses.csv and links.csv are small. Five
	// minutes per request covers a slow Zenodo evening.
	return &GridInterconnectors{client: NewClient(5 * time.Minute)}
}

func (g *GridInterconnectors) Name() string { return "grid_interconnectors" }

// Interval matches the cache TTL: a versioned static release only needs
// re-reading often enough to survive a process restart without a cold
// 16 MB download every time.
func (g *GridInterconnectors) Interval() time.Duration { return gridCacheTTL }

// Timeout covers a cold download of all three CSVs plus the join and
// simplification. Once the disk cache exists a poll is milliseconds.
func (g *GridInterconnectors) Timeout() time.Duration { return 10 * time.Minute }

// gridRecord is one cross-border line or link, cached in the shape it will
// be published in EXCEPT for country: FromCC/ToCC are the source's own
// ISO alpha-2 codes, resolved to ISO3 fresh on every Fetch rather than
// baked into the on-disk cache — see the country-resolution note above.
type gridRecord struct {
	ID          string  `json:"id"`   // OSM-derived: "way/194537934" style ids are bare, DC links are "relation/..."
	Kind        string  `json:"kind"` // "AC" or "DC"
	FromCC      string  `json:"from_cc"`
	ToCC        string  `json:"to_cc"`
	VoltageKV   float64 `json:"voltage_kv"`
	Circuits    float64 `json:"circuits,omitempty"`    // AC only
	CapacityMW  float64 `json:"capacity_mw,omitempty"` // DC only (p_nom)
	LengthKm    float64 `json:"length_km"`
	Underground bool    `json:"underground"`
	Coords      []Coord `json:"coords"`
}

// gridCache is what grid_interconnectors_v1.json holds.
type gridCache struct {
	Tolerance   float64      `json:"tolerance_deg"`
	Vertices    int          `json:"vertices"`
	ACTotalRows int          `json:"ac_total_rows"` // all AC lines examined, not just cross-border
	DCTotalRows int          `json:"dc_total_rows"` // all DC links examined, not just cross-border
	Records     []gridRecord `json:"records"`
}

func (g *GridInterconnectors) Fetch(ctx context.Context) ([]Point, error) {
	var cache gridCache
	if err := cachedJSON("grid_interconnectors", gridCacheFile, gridCacheTTL, func() ([]byte, error) {
		return g.download(ctx)
	}, &cache); err != nil {
		return nil, fmt.Errorf("grid_interconnectors: %w", err)
	}

	countries := SharedCountries(nil)
	if !countries.Loaded() {
		if err := countries.Refresh(ctx); err != nil {
			slog.Warn("grid_interconnectors: country table unavailable, records will not resolve this poll", "err", err)
		}
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(cache.Records))
	routes := make([]Route, 0, len(cache.Records))
	unresolved := map[string]bool{}

	for _, r := range cache.Records {
		if len(r.Coords) < 2 {
			continue
		}
		from, ok0 := countries.Resolve(r.FromCC)
		to, ok1 := countries.Resolve(r.ToCC)
		if !ok0 || !ok1 {
			unresolved[r.FromCC+"-"+r.ToCC] = true
			continue
		}

		id := "gridic-" + strings.ToLower(r.Kind) + "-" + sanitizeGridID(r.ID)
		label := fmt.Sprintf("%s ↔ %s %s interconnector (%.0f kV)", from.ISO3, to.ISO3, r.Kind, r.VoltageKV)

		props := map[string]any{
			"from":        from.ISO3,
			"to":          to.ISO3,
			"kind":        r.Kind,
			"voltage_kv":  r.VoltageKV,
			"length_km":   math.Round(r.LengthKm*10) / 10,
			"underground": r.Underground,
			"osm_id":      r.ID,
			"osm_url":     gridOSMURL(r.ID),
			"precision":   gridPrecision,
			"source":      gridProvenance,
		}
		if r.Kind == "DC" {
			props["capacity_mw"] = r.CapacityMW
		} else {
			props["circuits"] = r.Circuits
		}

		segs := []Segment{Segment(r.Coords)}
		routes = append(routes, Route{ID: id, Label: label, Segments: segs, Props: props})

		mid := roadMidpoint(segs)
		points = append(points, Point{
			ID: id, Lat: mid[1], Lon: mid[0], Label: label, Time: now, Props: props,
		})
	}

	for pair := range unresolved {
		slog.Warn("grid_interconnectors: unresolved country pair", "pair", pair)
	}

	sort.Slice(routes, func(i, j int) bool { return routes[i].ID < routes[j].ID })
	sort.Slice(points, func(i, j int) bool { return points[i].ID < points[j].ID })

	g.mu.Lock()
	g.routes = routes
	g.mu.Unlock()

	slog.Info("grid_interconnectors: built", "records", len(points),
		"ac_rows_examined", cache.ACTotalRows, "dc_rows_examined", cache.DCTotalRows,
		"vertices", cache.Vertices, "tolerance_deg", cache.Tolerance)
	return points, nil
}

// FetchRoutes hands back the lines built by the most recent Fetch.
func (g *GridInterconnectors) FetchRoutes(ctx context.Context) ([]Route, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.routes, nil
}

// download fetches the three CSVs, joins lines/links against buses by
// bus_id for country, keeps only cross-border rows, simplifies to budget and
// returns the bytes cachedJSON will write to disk.
func (g *GridInterconnectors) download(ctx context.Context) ([]byte, error) {
	busRaw, err := getBody(ctx, g.client, gridBusesURL, nil)
	if err != nil {
		return nil, fmt.Errorf("buses: %w", err)
	}
	busCountry, err := parseGridBuses(busRaw)
	if err != nil {
		return nil, fmt.Errorf("buses: %w", err)
	}
	// buses.csv has 5,848 rows in v0.3; a join table under a thousand means
	// the header names this parser looks for have moved.
	if len(busCountry) < 1000 {
		return nil, fmt.Errorf("buses: only %d bus_id->country rows, want thousands", len(busCountry))
	}

	linesRaw, err := getBody(ctx, g.client, gridLinesURL, nil)
	if err != nil {
		return nil, fmt.Errorf("lines: %w", err)
	}
	acRecords, acTotal, err := parseGridRows(linesRaw, "AC", busCountry)
	if err != nil {
		return nil, fmt.Errorf("lines: %w", err)
	}

	linksRaw, err := getBody(ctx, g.client, gridLinksURL, nil)
	if err != nil {
		return nil, fmt.Errorf("links: %w", err)
	}
	dcRecords, dcTotal, err := parseGridRows(linksRaw, "DC", busCountry)
	if err != nil {
		return nil, fmt.Errorf("links: %w", err)
	}

	// AC is capped defensively (see gridACCeiling); DC never is — the paper's
	// own count (36-37 total) is small enough that "all of them" is the
	// right answer regardless of how many are cross-border.
	sort.Slice(acRecords, func(i, j int) bool { return acRecords[i].VoltageKV > acRecords[j].VoltageKV })
	if len(acRecords) > gridACCeiling {
		acRecords = acRecords[:gridACCeiling]
	}

	all := append(acRecords, dcRecords...)
	if len(all) == 0 {
		return nil, fmt.Errorf("0 cross-border records from %d AC + %d DC candidate rows — the country join has failed", acTotal, dcTotal)
	}

	// Simplify to budget, same doubling-tolerance loop as basins.go and
	// road_corridors.go, working from each record's ORIGINAL coordinates on
	// every pass so simplification never compounds.
	orig := make([][]Coord, len(all))
	for i := range all {
		orig[i] = all[i].Coords
	}
	tol := gridTolerance
	var vertices int
	for {
		vertices = 0
		for i := range all {
			s := simplifyLine(orig[i], tol)
			if len(s) < 2 {
				s = []Coord{orig[i][0], orig[i][len(orig[i])-1]}
			}
			all[i].Coords = s
			vertices += len(s)
		}
		if vertices <= gridVertexBudget || tol > 1 {
			break
		}
		tol *= 2
	}

	sort.Slice(all, func(i, j int) bool {
		if all[i].Kind != all[j].Kind {
			return all[i].Kind < all[j].Kind // "AC" before "DC"
		}
		return all[i].ID < all[j].ID
	})

	slog.Info("grid_interconnectors: parsed", "ac_crossborder", len(acRecords), "ac_rows", acTotal,
		"dc_crossborder", len(dcRecords), "dc_rows", dcTotal, "vertices", vertices, "tolerance_deg", tol)

	return json.Marshal(gridCache{
		Tolerance: tol, Vertices: vertices,
		ACTotalRows: acTotal, DCTotalRows: dcTotal, Records: all,
	})
}

// parseGridBuses reads buses.csv into bus_id -> ISO alpha-2 country. The
// geometry column here is a bare "POINT (x y)" with no internal comma, so
// (unlike lines.csv/links.csv) this file IS valid CSV and needs none of the
// reconstruction below.
func parseGridBuses(raw []byte) (map[string]string, error) {
	r := csv.NewReader(bytes.NewReader(raw))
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
	idCol, ok := col["bus_id"]
	if !ok {
		return nil, fmt.Errorf("no bus_id column in header %v", rows[0])
	}
	ccCol, ok := col["country"]
	if !ok {
		return nil, fmt.Errorf("no country column in header %v", rows[0])
	}
	out := make(map[string]string, len(rows)-1)
	for _, row := range rows[1:] {
		if len(row) <= idCol || len(row) <= ccCol {
			continue
		}
		id := strings.TrimSpace(row[idCol])
		cc := strings.TrimSpace(row[ccCol])
		if id == "" || cc == "" {
			continue
		}
		out[id] = cc
	}
	return out, nil
}

// parseGridRows reads lines.csv (kind "AC") or links.csv (kind "DC") and
// returns the cross-border rows plus the total row count examined.
//
// THE RECONSTRUCTION. encoding/csv, given FieldsPerRecord=-1, splits every
// unescaped comma it sees — including the ones inside the trailing WKT
// string, which is wrapped in a bare single quote rather than the CSV
// double-quote that would have protected it. The geometry column is located
// by name and its index is asserted to be the LAST header column; every
// field from there onward in a data row is then rejoined with "," to
// recover the original WKT text before parseGridGeometry parses it. Any
// column before geometry is safe as plain fields — none of bus0, bus1,
// voltage, circuits/p_nom, length, underground or under_construction ever
// contains a comma.
func parseGridRows(raw []byte, kind string, busCountry map[string]string) ([]gridRecord, int, error) {
	r := csv.NewReader(bytes.NewReader(raw))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	rows, err := r.ReadAll()
	if err != nil {
		return nil, 0, err
	}
	if len(rows) < 2 {
		return nil, 0, fmt.Errorf("%d rows", len(rows))
	}
	header := rows[0]
	col := map[string]int{}
	for i, h := range header {
		col[strings.TrimSpace(h)] = i
	}

	idColName, rateColName := "line_id", "circuits"
	if kind == "DC" {
		idColName, rateColName = "link_id", "p_nom"
	}
	need := map[string]int{}
	for _, name := range []string{idColName, "bus0", "bus1", "voltage", rateColName, "length", "underground", "under_construction", "geometry"} {
		i, ok := col[name]
		if !ok {
			return nil, 0, fmt.Errorf("no %q column in %s header %v", name, kind, header)
		}
		need[name] = i
	}
	geomCol := need["geometry"]
	if geomCol != len(header)-1 {
		return nil, 0, fmt.Errorf("%s: geometry is column %d of %d, not last — "+
			"the comma-reconstruction below assumes it is", kind, geomCol, len(header))
	}

	var out []gridRecord
	total := 0
	for _, row := range rows[1:] {
		if len(row) <= geomCol {
			continue // short/malformed row
		}
		total++

		if strings.TrimSpace(row[need["under_construction"]]) == "t" {
			continue // planned, not built — not a real interconnector yet
		}

		b0, b1 := strings.TrimSpace(row[need["bus0"]]), strings.TrimSpace(row[need["bus1"]])
		cc0, ok0 := busCountry[b0]
		cc1, ok1 := busCountry[b1]
		if !ok0 || !ok1 || cc0 == cc1 {
			continue // not cross-border, or an endpoint bus the join could not place
		}

		voltage, _ := strconv.ParseFloat(strings.TrimSpace(row[need["voltage"]]), 64)
		lengthM, _ := strconv.ParseFloat(strings.TrimSpace(row[need["length"]]), 64)
		rate, _ := strconv.ParseFloat(strings.TrimSpace(row[need[rateColName]]), 64)
		underground := strings.TrimSpace(row[need["underground"]]) == "t"

		geomText := strings.Join(row[geomCol:], ",")
		coords, err := parseGridGeometry(geomText)
		if err != nil {
			slog.Warn("grid_interconnectors: bad geometry, dropping row",
				"kind", kind, "id", row[need[idColName]], "err", err)
			continue
		}

		rec := gridRecord{
			ID: row[need[idColName]], Kind: kind,
			FromCC: cc0, ToCC: cc1,
			VoltageKV: voltage, LengthKm: lengthM / 1000,
			Underground: underground, Coords: coords,
		}
		if kind == "DC" {
			rec.CapacityMW = rate
		} else {
			rec.Circuits = rate
		}
		out = append(out, rec)
	}
	return out, total, nil
}

// parseGridGeometry parses "'LINESTRING (lon lat, lon lat, ...)'" (the
// leading/trailing single quote is the source's own, not CSV syntax) into
// [lon, lat] pairs — WKT and Coord agree on longitude-first order, so no
// swap is needed.
func parseGridGeometry(raw string) ([]Coord, error) {
	s := strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), "'"))
	const prefix = "LINESTRING ("
	if !strings.HasPrefix(s, prefix) || !strings.HasSuffix(s, ")") {
		return nil, fmt.Errorf("not a LINESTRING: %.60q", s)
	}
	body := s[len(prefix) : len(s)-1]
	parts := strings.Split(body, ", ")
	coords := make([]Coord, 0, len(parts))
	for _, p := range parts {
		xy := strings.Fields(p)
		if len(xy) != 2 {
			return nil, fmt.Errorf("bad coordinate pair %q", p)
		}
		lon, err := strconv.ParseFloat(xy[0], 64)
		if err != nil {
			return nil, fmt.Errorf("longitude %q: %w", xy[0], err)
		}
		lat, err := strconv.ParseFloat(xy[1], 64)
		if err != nil {
			return nil, fmt.Errorf("latitude %q: %w", xy[1], err)
		}
		coords = append(coords, Coord{lon, lat})
	}
	if len(coords) < 2 {
		return nil, fmt.Errorf("only %d vertices", len(coords))
	}
	return coords, nil
}

// sanitizeGridID turns "relation/16213216" into "relation-16213216" — a
// slash reads as a path separator to anything downstream that is not
// expecting one in an id string.
func sanitizeGridID(id string) string {
	return strings.ReplaceAll(id, "/", "-")
}

// gridOSMURL rebuilds the OpenStreetMap link the dataset's own Zenodo
// description points to: an AC id like "83742802-1" is a way, split into
// segments by PyPSA-Eur's cleaning pass (the "-1" suffix is theirs, not
// OSM's, and is dropped); a DC id like "relation/15781671" is a relation.
func gridOSMURL(id string) string {
	if rel, ok := strings.CutPrefix(id, "relation/"); ok {
		return "https://www.openstreetmap.org/relation/" + rel
	}
	way, _, _ := strings.Cut(id, "-")
	return "https://www.openstreetmap.org/way/" + way
}
