package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Baseline water stress — the river basins where withdrawals already eat
// most of the renewable supply.
//
// # WHY THIS LAYER EXISTS
//
// Drought is weather; water stress is structure. A basin whose users draw 80%
// of what the rain and snowmelt replace every year has no buffer: one dry
// season becomes a rationing order, a crop failure, a shut-down power plant,
// a border argument over a dam. WRI's Aqueduct scores every HydroBASINS
// level-6 catchment on that ratio (total withdrawals / available renewable
// supply) and bins it into five categories. This source draws the top two —
// High (40–80%) and Extremely High (>80%) — as outlines, so a heat wave, a
// reservoir, a conflict or a food-security mark on the globe can be read
// against whether the ground under it has any water to spare.
//
// # WHAT IS PUBLISHED
//
//   - One ROUTE per polygon ring (holes included) via the Router interface,
//     so the outline drawn is the basin as Aqueduct scored it. Basins are
//     MultiPolygons: coastal ones have islands, and a few are split by a
//     lake or a border artefact. Every ring is drawn.
//   - One POINT per basin at the centre of its LARGEST ring, so there is a
//     handle to hover that names the basin and its score. The mark is not a
//     location and its `precision` prop says so in words.
//
// The bottom three categories (Low, Low–Medium, Medium–High), the arid
// "no significant use" class and the 89 "No Data" basins are not fetched at
// all: they are the negative space. Anything not outlined is under 40%.
//
// # THE VERTEX BUDGET, AND HOW IT IS MET
//
// The globe can carry about 60,000 line vertices for this layer. The full
// table is 16,396 basins at HydroBASINS resolution — far too many vertices
// even for the top two categories on their own. The reduction is done
// SERVER-SIDE, in the SQL, so the download is a fraction of a megabyte and
// takes four seconds instead of minutes:
//
//   - `WHERE bws_cat >= 3` drops 14,140 of the 16,396 basins.
//   - `ST_Simplify(the_geom, 0.05)` (Douglas–Peucker, ~5.5 km at the equator)
//     brings the remaining 2,256 basins to 46,736 vertices, measured. The
//     topology-preserving variant would be 60,348 at the same tolerance —
//     over budget — and the plain one draws no worse at globe zoom.
//   - A guard: if the download ever exceeds the budget (a re-published table
//     at finer resolution, say), it is re-requested at double the tolerance,
//     up to three times. The layer degrades; it does not stall the globe.
//
// # ST_SIMPLIFY RETURNS NULL, NOT EMPTY, WHEN A POLYGON COLLAPSES
//
// Four of the 2,256 basins are under 100 km² — a Cayman Islands fragment, a
// Sahara wadi, a sliver of Souss–Massa, a "Delta" outside Ahmedabad — and at
// 0.05° Douglas–Peucker reduces every ring below three distinct points. Then
// PostGIS returns NULL for the whole geometry, which `ST_IsEmpty` does NOT
// catch (NULL in, NULL out), and `ST_AsGeoJSON` hands back a JSON null. The
// query wraps the simplification in COALESCE(..., the_geom) so those four
// come through at their raw resolution — 27 to 97 points each, 235 in all —
// rather than vanishing. A small basin under extreme stress is still a
// basin under extreme stress.
//
// # WHICH AQUEDUCT
//
// The Carto table `wat_050_aqueduct_baseline_water_stress` is Resource
// Watch's, created 2019-07-24, the month Aqueduct 3.0 shipped, and its
// primary metadata record cites Hofste et al. 2019 (Aqueduct 3.0, 1960–2014
// hydrology). A second Resource Watch record (Earth HQ's `wat.050.ehq`)
// points at the same table and cites Aqueduct 4.0 (Kuzma et al. 2023,
// 1979–2019); the table carries no version column and no timestamp, so
// whether it was reloaded for 4.0 cannot be checked from here. Both versions
// score HydroBASINS level 6 (16,396 basins) into the same five categories
// with the same labels, so the layer reads identically either way. The
// provenance string names 3.0, the version the table's own record cites.
//
// # RIGHTS
//
// CC BY 4.0 (WRI Aqueduct, via Resource Watch). The Carto SQL API is the
// public one Resource Watch's own map tiles use; no key is needed.
const (
	waterStressSQL = "https://wri-rw.carto.com/api/v2/sql"

	waterStressTable = "wat_050_aqueduct_baseline_water_stress"

	waterStressProvenance = "WRI Aqueduct 3.0 baseline water stress (Hofste et al. 2019), HydroBASINS level 6, via Resource Watch wat.050, CC BY 4.0"

	waterStressPrecision = "centre of the basin; the outline is the claim"

	// Scores are revised when WRI ships a new Aqueduct, which is years apart.
	// A week is generous; the disk cache lives as long, and a poll with a
	// fresh cache never touches the network.
	waterStressCacheTTL = 7 * 24 * time.Hour

	// THE CACHE HOLDS THE PARSED, REDUCED RESULT, NOT THE CARTO PAYLOAD, so
	// its name carries a version. Change the query, the tolerance, the
	// category cut-off or the waterStressBasin shape, and bump this —
	// otherwise the old answer is served for up to a week while the new
	// code looks like it did nothing.
	waterStressCache = "water_stress_v1.json"

	// waterStressMinCat is the lowest bws_cat fetched: 3 = High (40–80%).
	// 4 alone (Extremely High) would be 896 basins and ~18,400 vertices.
	waterStressMinCat = 3

	// waterStressVertexBudget is the ceiling on line vertices published by
	// this source, all rings together, closing points included.
	waterStressVertexBudget = 60000

	// waterStressTolerance is the ST_Simplify tolerance in degrees to start
	// from. Measured against the table as of 2026-09: 46,971 vertices
	// (46,736 simplified plus the 235 raw ones from the COALESCE). Doubled
	// and re-requested if that ever exceeds the budget.
	waterStressTolerance = 0.05
)

// WaterStress publishes basin outlines and one centre mark per basin.
type WaterStress struct {
	client *http.Client

	// FetchRoutes is called by the poller straight after Fetch. The routes
	// are built during Fetch and parked here for it — same pattern, same
	// reason as EEZ and DeepState: one poll, one download.
	mu     sync.RWMutex
	routes []Route
}

func NewWaterStress() *WaterStress {
	// The measured download is 4 s for 426 KB; Carto's own statement limit
	// is 60 s. A minute with slack.
	return &WaterStress{client: NewClient(90 * time.Second)}
}

func (w *WaterStress) Name() string { return "water_stress" }

// Interval matches the cache TTL: the disk copy is what makes a weekly poll
// survive restarts without re-querying Carto.
func (w *WaterStress) Interval() time.Duration { return waterStressCacheTTL }

// Timeout covers a cold poll that has to re-request at a coarser tolerance
// up to three times. Once the cache exists a poll is milliseconds.
func (w *WaterStress) Timeout() time.Duration { return 6 * time.Minute }

// waterStressRow is one row of the Carto SQL answer. `geom` is the string
// ST_AsGeoJSON produces — a JSON document INSIDE a JSON string — so it is
// decoded in a second step. It is a JSON null for a basin whose geometry
// vanished (see the COALESCE note above; should no longer happen, but the
// decode must survive it).
type waterStressRow struct {
	PfafID   int      `json:"pfaf_id"`
	SubName  string   `json:"sub_name"`
	MajName  string   `json:"maj_name"`
	Cat      *float64 `json:"bws_cat"` // float8 upstream; pointer so null ≠ 0
	Label    string   `json:"bws_label"`
	Score    *float64 `json:"bws_score"`
	GeomJSON *string  `json:"geom"`
}

type waterStressAnswer struct {
	Rows  []waterStressRow `json:"rows"`
	Error []string         `json:"error"`
}

// waterStressBasin is one basin in the shape the cache stores: decoded
// rings, closing point included, ready to hand to closedRing.
type waterStressBasin struct {
	PfafID     int       `json:"pfaf_id"`
	Name       string    `json:"name"`
	MajorBasin string    `json:"major_basin"`
	Cat        int       `json:"bws_cat"`
	Label      string    `json:"bws_label"`
	Score      float64   `json:"bws_score"`
	Rings      [][]Coord `json:"rings"`
}

// waterStressCacheFile is what water_stress_v*.json holds: the basins and
// the numbers that describe how they were reduced, so a reader of the file
// can tell what it is looking at.
type waterStressCacheFile struct {
	Tolerance float64            `json:"tolerance_deg"`
	Vertices  int                `json:"vertices"`
	Basins    []waterStressBasin `json:"basins"`
}

// waterStressURL builds the SQL request. The reduction happens HERE, in the
// WHERE and the ST_Simplify: change either and the vertex count changes.
func waterStressURL(tol float64) string {
	sql := fmt.Sprintf(
		"SELECT pfaf_id, sub_name, maj_name, bws_cat, bws_label, bws_score, "+
			"ST_AsGeoJSON(COALESCE(ST_Simplify(the_geom, %g), the_geom), 5) AS geom "+
			"FROM %s WHERE bws_cat >= %d ORDER BY pfaf_id",
		tol, waterStressTable, waterStressMinCat)
	q := url.Values{}
	q.Set("format", "json")
	q.Set("q", sql)
	return waterStressSQL + "?" + q.Encode()
}

func (w *WaterStress) Fetch(ctx context.Context) ([]Point, error) {
	now := time.Now().UTC()

	var cache waterStressCacheFile
	if err := cachedJSON("water_stress", waterStressCache, waterStressCacheTTL, func() ([]byte, error) {
		return w.download(ctx)
	}, &cache); err != nil {
		return nil, fmt.Errorf("water_stress: %w", err)
	}

	points := make([]Point, 0, len(cache.Basins))
	routes := make([]Route, 0, len(cache.Basins))
	for _, b := range cache.Basins {
		// The centre comes from the LARGEST ring alone. A coastal basin is
		// one mainland polygon and a scatter of islets; averaging every
		// ring's vertices would let the islets drag the mark out to sea.
		// Holes are excluded for the same reason, in the other direction.
		var largest []Coord
		for _, r := range b.Rings {
			if len(r) > len(largest) {
				largest = r
			}
		}
		if len(largest) < 3 {
			continue
		}
		lat, lon := ringCentre(largest)

		props := map[string]any{
			"pfaf_id":   b.PfafID,
			"bws_score": b.Score,
			"bws_cat":   b.Cat,
			"bws_label": b.Label,
			"precision": waterStressPrecision,
			"source":    waterStressProvenance,
		}
		if b.MajorBasin != "" {
			props["major_basin"] = b.MajorBasin
		}
		id := fmt.Sprintf("bws-%d", b.PfafID)
		points = append(points, Point{
			ID:    id,
			Lat:   lat,
			Lon:   lon,
			Label: b.Name,
			Time:  now,
			Props: props,
		})

		// Every ring, holes included, so the drawn outline matches the area
		// Aqueduct scored. closedRing closes each loop and splits it at the
		// antimeridian; no basin in the top two categories touches 180°
		// today, but Fiji and Chukotka are in the table and a future score
		// could put them here.
		var segs []Segment
		for _, r := range b.Rings {
			if len(r) < 3 {
				continue
			}
			segs = append(segs, closedRing(r)...)
		}
		if len(segs) == 0 {
			continue
		}
		rprops := make(map[string]any, len(props)+1)
		for k, v := range props {
			rprops[k] = v
		}
		rprops["precision"] = fmt.Sprintf("basin outline simplified to %g° for display", cache.Tolerance)
		routes = append(routes, Route{
			ID:       id,
			Label:    b.Name,
			Segments: segs,
			Props:    rprops,
		})
	}

	w.mu.Lock()
	w.routes = routes
	w.mu.Unlock()

	slog.Info("water_stress: built", "basins", len(points), "routes", len(routes),
		"vertices", cache.Vertices, "tolerance_deg", cache.Tolerance)
	return points, nil
}

// FetchRoutes hands back the outlines built by the most recent Fetch.
func (w *WaterStress) FetchRoutes(ctx context.Context) ([]Route, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.routes, nil
}

// download queries Carto, decodes the geometry and returns the compact cache
// form. It is the `download` half of cachedJSON, so its bytes are decoded —
// and only then written — by the caller.
//
// The vertex guard lives here rather than in a local simplification pass
// because the reduction is server-side: a re-request at double the tolerance
// costs four seconds and keeps the download small, where pulling full
// resolution to simplify locally would cost the megabytes the SQL exists to
// avoid.
func (w *WaterStress) download(ctx context.Context) ([]byte, error) {
	tol := waterStressTolerance
	for pass := 0; ; pass++ {
		basins, verts, err := w.query(ctx, tol)
		if err != nil {
			return nil, err
		}
		if verts <= waterStressVertexBudget {
			slog.Info("water_stress: reduced", "basins", len(basins), "vertices", verts,
				"tolerance_deg", tol, "passes", pass+1)
			return json.Marshal(waterStressCacheFile{Tolerance: tol, Vertices: verts, Basins: basins})
		}
		if pass >= 3 {
			return nil, fmt.Errorf("still %d vertices at %g°; budget is %d", verts, tol, waterStressVertexBudget)
		}
		slog.Warn("water_stress: over vertex budget, coarsening", "vertices", verts, "tolerance_deg", tol)
		tol *= 2
	}
}

// query runs the SQL once at the given tolerance and decodes every ring.
func (w *WaterStress) query(ctx context.Context, tol float64) ([]waterStressBasin, int, error) {
	b, err := getBody(ctx, w.client, waterStressURL(tol), nil)
	if err != nil {
		return nil, 0, err
	}
	var ans waterStressAnswer
	if err := json.Unmarshal(b, &ans); err != nil {
		return nil, 0, fmt.Errorf("decode %d bytes: %w", len(b), err)
	}
	// Carto reports a bad statement as HTTP 400 with {"error":[...]}, which
	// getBody already rejects — but a 200 with an error array has been seen
	// from other Carto endpoints, so the body is checked too.
	if len(ans.Error) > 0 {
		return nil, 0, fmt.Errorf("carto: %s", strings.Join(ans.Error, "; "))
	}
	if len(ans.Rows) == 0 {
		return nil, 0, fmt.Errorf("carto returned no rows for bws_cat >= %d", waterStressMinCat)
	}

	var (
		out     []waterStressBasin
		verts   int
		nullGeo int
		seen    = map[int]bool{}
	)
	for _, r := range ans.Rows {
		if r.PfafID == 0 || seen[r.PfafID] {
			continue
		}
		seen[r.PfafID] = true
		if r.Cat == nil || r.Score == nil {
			continue
		}
		if r.GeomJSON == nil {
			nullGeo++
			continue
		}
		rings, err := waterStressRings(*r.GeomJSON)
		if err != nil {
			return nil, 0, fmt.Errorf("basin %d: %w", r.PfafID, err)
		}
		if len(rings) == 0 {
			nullGeo++
			continue
		}
		for _, ring := range rings {
			verts += len(ring)
		}
		out = append(out, waterStressBasin{
			PfafID:     r.PfafID,
			Name:       waterStressName(r.SubName),
			MajorBasin: waterStressName(r.MajName),
			Cat:        int(*r.Cat),
			Label:      r.Label,
			Score:      *r.Score,
			Rings:      rings,
		})
	}
	if nullGeo > 0 {
		// Not fatal: the COALESCE should make this zero, and if it does not
		// the layer is thinner by a few sub-100 km² basins, not wrong.
		slog.Warn("water_stress: basins with no geometry after simplification", "count", nullGeo, "tolerance_deg", tol)
	}
	if len(out) == 0 {
		return nil, 0, fmt.Errorf("no basin geometry decoded from %d rows", len(ans.Rows))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PfafID < out[j].PfafID })
	return out, verts, nil
}

// waterStressRings decodes the GeoJSON string ST_AsGeoJSON produced into a
// flat list of rings, outer and holes alike. Every basin in the table is a
// MultiPolygon, but a Polygon is accepted too — Carto has been known to
// return whichever is cheaper after a simplification.
func waterStressRings(geom string) ([][]Coord, error) {
	var g struct {
		Type   string          `json:"type"`
		Coords json.RawMessage `json:"coordinates"`
	}
	if err := json.Unmarshal([]byte(geom), &g); err != nil {
		return nil, fmt.Errorf("geometry: %w", err)
	}
	var rings [][]Coord
	switch g.Type {
	case "Polygon":
		var p [][]Coord
		if err := json.Unmarshal(g.Coords, &p); err != nil {
			return nil, err
		}
		rings = p
	case "MultiPolygon":
		var mp [][][]Coord
		if err := json.Unmarshal(g.Coords, &mp); err != nil {
			return nil, err
		}
		for _, p := range mp {
			rings = append(rings, p...)
		}
	case "":
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected geometry %q", g.Type)
	}
	out := rings[:0]
	for _, r := range rings {
		if len(r) >= 3 {
			out = append(out, r)
		}
	}
	return out, nil
}

// waterStressName strips the Python-list wrapper the table carries around
// its names: sub_name is literally "['Souss - Massa']", an artefact of how
// the HydroBASINS join was written to CSV. The elements can THEMSELVES hold
// commas — maj_name "['Africa, Red Sea - Gulf of Aden Coast']" is one name —
// so the split is on the quote boundary between elements, never on the
// comma. Two elements are joined with " / " like eezJoin does for parties.
func waterStressName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	// Python quotes an element with " instead of ' when the name itself has
	// an apostrophe ("Côte d'Ivoire"), so both separators are normalised.
	for _, sep := range []string{"\", \"", "\", '", "', \""} {
		s = strings.ReplaceAll(s, sep, "', '")
	}
	var out []string
	for _, p := range strings.Split(s, "', '") {
		p = strings.Trim(strings.TrimSpace(p), "'\"")
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " / ")
}
