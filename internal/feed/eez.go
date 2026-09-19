package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Exclusive Economic Zones — whose waters a ship is actually in.
//
// # WHY THIS LAYER EXISTS
//
// The AIS and sanctions layers put a tanker at a latitude and longitude, and
// that is not yet a fact anybody can act on. The fact is "a sanctioned tanker
// in Malaysian waters", or "a trawler on the Chinese side of a line Vietnam
// does not recognise". Maritime jurisdiction is the frame that makes a
// position legible, and this source draws it.
//
// # THE BOUNDARY IS THE CLAIM
//
// Two shapes are published, for two different jobs:
//
//   - Every BOUNDARY LINE as a Route (via the optional Router interface): the
//     200 NM outer limits, the median lines between neighbours, the treaty
//     lines, the lines that are NOT settled, and the edges of joint regimes.
//     The line between two zones is the information. Where it runs, and
//     whether anybody agrees that it runs there, is what a reader needs.
//   - One POINT per zone at its centre, so there is something to hover that
//     names the zone, its sovereign and its area. The mark is a handle, not a
//     location — its `precision` prop says so in words.
//
// The polygons themselves are NOT downloaded. Full-resolution EEZ polygons
// run to hundreds of megabytes (the WFS could not deliver FIVE of them inside
// sixty seconds), and every polygon edge is already a line in the boundaries
// layer, so the outlines cost nothing extra. The zone layer is queried for its
// ATTRIBUTES ONLY — Marine Regions precomputes each zone's centroid (x_1, y_1)
// and area, which is exactly what the point needs and arrives in 15 KB.
//
// # DISPUTED, OVERLAPPING AND JOINT ZONES ARE THE INTELLIGENCE
//
// Marine Regions does not draw one line where two states draw two. Where
// claims overlap it publishes the OVERLAP as its own zone (`pol_type`
// "Overlapping claim": Kuril Islands, Senkaku, the South China Sea, the
// Falklands, Western Sahara, Halaib, Abu Musa...), and where two states have
// agreed to share it publishes a "Joint regime" zone (Torres Strait, the
// Faeroes–UK area, Norway–Russia). Boundary lines likewise carry
// "Unsettled median line", "Unsettled (maritime)" and "Joint regime" types.
// All of that is carried verbatim in `pol_type`, plus a `disputed` flag for
// anyone who wants the short answer.
//
// # THE VERTEX BUDGET, AND WHY IT IS EASY TO MEET
//
// The globe can carry about 50,000 line vertices for this layer. Upstream
// publishes 880,986 for 2,349 lines — because the 200 NM arcs are sampled at
// absurd density (Bermuda's outer limit: 50,662 vertices along 2,415 km, one
// every 48 metres). Douglas–Peucker at 0.002° (roughly 220 m) keeps 34,562 of
// them, measured, with no visible change at any zoom the globe offers. Nothing
// is dropped by type: baselines, connection lines and 12 NM limits all fit.
// A guard doubles the tolerance until the count is under budget, so an
// upstream that grows cannot push the layer over.
//
// # THE UPSTREAM IS SLOW, AND THAT SHAPES EVERYTHING BELOW
//
// geo.vliz.be delivers GeoJSON at roughly 40 KB/s regardless of compression,
// and the full boundary set is 16.6 MB raw (5 MB gzipped). Measured: 7.5
// minutes for the whole thing, and a request for 300 features at a time
// came back TRUNCATED MID-RECORD AS HTTP 200 once in eight pages. So:
//
//   - The download is PAGED (WFS 2.0 count/startIndex, 100 features a page,
//     sorted by line_id so pages are stable), three pages in flight at once.
//   - Every page must decode before it counts; a truncated one is retried.
//   - What is CACHED is not the raw 16 MB but the simplified result, under a
//     versioned filename, for seven days. A fresh cache skips the network
//     entirely; a stale one beats an empty layer (diskcache.go's rules).
//
// Boundaries change when treaties are signed, i.e. rarely; the interval is a
// week and the cache TTL matches it.
//
// # RIGHTS
//
// CC BY 4.0. The provider's disclaimer is explicit and rides on every feature
// as `source`: no legal or navigational authority, and depicting a boundary
// is not recognising it.
const (
	eezWFS = "https://geo.vliz.be/geoserver/MarineRegions/wfs"

	eezProvenance = "Flanders Marine Institute (2023). Maritime Boundaries Geodatabase v12, marineregions.org, doi:10.14284/632, CC BY 4.0 — no legal or navigational authority; depiction is not recognition"

	eezZonePrecision = "centre of the zone; the boundary is the claim"

	// The layer is refreshed weekly and the cache lives as long. Boundaries
	// change by treaty or court ruling; a week's staleness is nothing.
	eezCacheTTL = 7 * 24 * time.Hour

	eezZonesCache = "eez_zones.json"

	// THE CACHE HOLDS THE SIMPLIFIED LINES, NOT THE UPSTREAM PAYLOAD, so its
	// name carries a version. Change the tolerance, the budget, the eezLine
	// shape or what is dropped, and bump this — otherwise the old answer is
	// served for up to seven days while the new code looks like it did
	// nothing.
	eezLinesCache = "eez_lines_v1.json"

	// eezVertexBudget is the ceiling on line vertices published by this
	// source, all lines together.
	eezVertexBudget = 50000

	// eezTolerance is the Douglas–Peucker tolerance in degrees to start from:
	// about 220 m at the equator, tighter east–west toward the poles. Measured
	// against v12: 34,562 vertices. Doubled as many times as it takes if that
	// ever exceeds the budget.
	eezTolerance = 0.002

	// eezPageSize is features per WFS page. 300 truncated once in eight
	// pages; 100 has not been seen to.
	eezPageSize = 100

	// eezPageWorkers is how many pages are in flight at once. Three is polite
	// to an academic institute's GeoServer and still cuts the wall time.
	eezPageWorkers = 3
)

// EEZ publishes maritime boundary lines and one centre mark per zone.
type EEZ struct {
	client *http.Client

	// FetchRoutes is called by the poller straight after Fetch. The routes
	// are built during Fetch and parked here for it — same pattern, same
	// reason as Sigmets and DeepState: one poll, one download.
	mu     sync.RWMutex
	routes []Route
}

func NewEEZ() *EEZ {
	// Per-request budget. The slowest single page measured 148 s; this is
	// twice that with slack. The whole-poll budget is Timeout below.
	return &EEZ{client: NewClient(6 * time.Minute)}
}

func (e *EEZ) Name() string { return "eez" }

// Interval matches the cache TTL: the disk copy is what makes a weekly poll
// survive restarts without re-downloading 16 MB.
func (e *EEZ) Interval() time.Duration { return eezCacheTTL }

// Timeout covers a cold download. Sequentially the pages take about ten
// minutes; three in flight brings it down, but a retried page or a slow
// evening at VLIZ must not turn a one-off cost into a failed poll. Once the
// cache exists a poll is a few seconds and this budget is never touched.
func (e *EEZ) Timeout() time.Duration { return 25 * time.Minute }

// eezZoneFC is the attributes-only answer from the eez polygon layer.
type eezZoneFC struct {
	Features []struct {
		Props eezZoneProps `json:"properties"`
	} `json:"features"`
}

type eezZoneProps struct {
	MRGID      int    `json:"mrgid"`
	Name       string `json:"geoname"`
	PolType    string `json:"pol_type"`
	Territory1 string `json:"territory1"`
	Sovereign1 string `json:"sovereign1"`
	Territory2 string `json:"territory2"`
	Sovereign2 string `json:"sovereign2"`
	Territory3 string `json:"territory3"`
	Sovereign3 string `json:"sovereign3"`
	ISOSov1    string `json:"iso_sov1"`
	ISOSov2    string `json:"iso_sov2"`
	ISOSov3    string `json:"iso_sov3"`
	ISOTer1    string `json:"iso_ter1"`
	// The precomputed centroid. Pointers because a missing coordinate must
	// not silently become 0,0 in the Gulf of Guinea.
	X       *float64 `json:"x_1"`
	Y       *float64 `json:"y_1"`
	AreaKM2 *float64 `json:"area_km2"`
}

// eezLinePage is one WFS 2.0 page of the boundaries layer. Geometry is held
// raw because it is LineString for some features and MultiLineString for
// others, and the two decode into different shapes.
type eezLinePage struct {
	NumberMatched  any `json:"numberMatched"` // int, or the string "unknown"
	NumberReturned int `json:"numberReturned"`
	Features       []struct {
		Geometry struct {
			Type        string          `json:"type"`
			Coordinates json.RawMessage `json:"coordinates"`
		} `json:"geometry"`
		Props eezLineProps `json:"properties"`
	} `json:"features"`
}

type eezLineProps struct {
	LineID     int      `json:"line_id"`
	Name       string   `json:"line_name"`
	Type       string   `json:"line_type"`
	Territory1 string   `json:"territory1"`
	Sovereign1 string   `json:"sovereign1"`
	Territory2 string   `json:"territory2"`
	Sovereign2 string   `json:"sovereign2"`
	MRGIDEEZ1  int      `json:"mrgid_eez1"`
	EEZ1       string   `json:"eez1"`
	MRGIDEEZ2  int      `json:"mrgid_eez2"`
	EEZ2       string   `json:"eez2"`
	Source     string   `json:"source1"`
	URL        string   `json:"url1"`
	Origin     string   `json:"origin"`
	DocDate    string   `json:"doc_date"`
	JointReg   string   `json:"joint_reg"`
	LengthKM   *float64 `json:"length_km"`
}

// eezLine is one simplified boundary, in the shape the cache stores.
type eezLine struct {
	eezLineProps
	Segments []Segment `json:"segments"`
}

// eezLineCache is what eez_lines_v*.json holds: the simplified lines and the
// numbers that describe how they were simplified, so a reader of the cache
// file can tell what it is looking at.
type eezLineCache struct {
	Tolerance float64   `json:"tolerance_deg"`
	Vertices  int       `json:"vertices"`
	Lines     []eezLine `json:"lines"`
}

func eezZonesURL() string {
	q := url.Values{}
	q.Set("service", "WFS")
	q.Set("version", "2.0.0")
	q.Set("request", "GetFeature")
	q.Set("typeName", "MarineRegions:eez")
	q.Set("outputFormat", "json")
	// Naming the properties WITHOUT the_geom is what turns a hundred-megabyte
	// answer into fifteen kilobytes. Leave the list alone.
	q.Set("propertyName", "mrgid,geoname,pol_type,territory1,sovereign1,territory2,sovereign2,"+
		"territory3,sovereign3,iso_sov1,iso_sov2,iso_sov3,iso_ter1,x_1,y_1,area_km2")
	return eezWFS + "?" + q.Encode()
}

func eezLinesURL(start int) string {
	q := url.Values{}
	q.Set("service", "WFS")
	q.Set("version", "2.0.0")
	q.Set("request", "GetFeature")
	q.Set("typeName", "MarineRegions:eez_boundaries")
	q.Set("outputFormat", "json")
	q.Set("count", strconv.Itoa(eezPageSize))
	q.Set("startIndex", strconv.Itoa(start))
	// PAGING WITHOUT A SORT IS UNDEFINED. Without sortBy the server may hand
	// the same feature out on two pages and another on none.
	q.Set("sortBy", "line_id")
	// source2/3 and url2/3 are almost always null and source1 is the longest
	// text in the record; the geometry is what costs, but there is no reason
	// to carry what nothing reads.
	q.Set("propertyName", "the_geom,line_id,line_name,line_type,sovereign1,sovereign2,territory1,"+
		"territory2,mrgid_eez1,mrgid_eez2,eez1,eez2,origin,doc_date,length_km,joint_reg,source1,url1")
	return eezWFS + "?" + q.Encode()
}

func (e *EEZ) Fetch(ctx context.Context) ([]Point, error) {
	now := time.Now().UTC()

	// Zones first: they are fast and fail fast. If they fail there is no
	// point spending ten minutes on lines only to report an error, and once
	// the lines ARE cached the poller's early retry costs one small request.
	var zones eezZoneFC
	if err := cachedJSON("eez", eezZonesCache, eezCacheTTL, func() ([]byte, error) {
		return getBody(ctx, e.client, eezZonesURL(), nil)
	}, &zones); err != nil {
		return nil, fmt.Errorf("eez: zones: %w", err)
	}

	var lines eezLineCache
	if err := cachedJSON("eez", eezLinesCache, eezCacheTTL, func() ([]byte, error) {
		return e.downloadLines(ctx)
	}, &lines); err != nil {
		return nil, fmt.Errorf("eez: boundaries: %w", err)
	}

	points := make([]Point, 0, len(zones.Features))
	for _, f := range zones.Features {
		z := f.Props
		if z.X == nil || z.Y == nil || z.MRGID == 0 {
			continue
		}
		if *z.Y < -90 || *z.Y > 90 || *z.X < -180 || *z.X > 180 {
			slog.Warn("eez: zone centroid out of range", "mrgid", z.MRGID, "x", *z.X, "y", *z.Y)
			continue
		}
		props := map[string]any{
			"kind":      "zone",
			"pol_type":  z.PolType,
			"sovereign": eezJoin(z.Sovereign1, z.Sovereign2, z.Sovereign3),
			"territory": eezJoin(z.Territory1, z.Territory2, z.Territory3),
			"mrgid":     z.MRGID,
			"disputed":  z.PolType == "Overlapping claim",
			"precision": eezZonePrecision,
			"source":    eezProvenance,
		}
		if iso := eezJoin(z.ISOSov1, z.ISOSov2, z.ISOSov3); iso != "" {
			props["iso_sov"] = iso
		}
		if z.ISOTer1 != "" {
			props["iso_ter"] = z.ISOTer1
		}
		if z.AreaKM2 != nil {
			props["area_km2"] = *z.AreaKM2
		}
		points = append(points, Point{
			ID:    fmt.Sprintf("eez-%d", z.MRGID),
			Lat:   *z.Y,
			Lon:   *z.X,
			Label: z.Name,
			Time:  now,
			Props: props,
		})
	}
	sort.Slice(points, func(i, j int) bool { return points[i].ID < points[j].ID })

	routes := make([]Route, 0, len(lines.Lines))
	for _, l := range lines.Lines {
		if len(l.Segments) == 0 {
			continue
		}
		props := map[string]any{
			"kind":      "boundary",
			"pol_type":  l.Type,
			"sovereign": eezJoin(l.Sovereign1, l.Sovereign2),
			"territory": eezJoin(l.Territory1, l.Territory2),
			"mrgid":     l.LineID,
			"disputed":  strings.HasPrefix(l.Type, "Unsettled"),
			"precision": fmt.Sprintf("boundary simplified to %g° for display; not for navigation", lines.Tolerance),
			"source":    eezProvenance,
		}
		// The two zones the line separates — this is what turns "a line in
		// the sea" into "the edge of Malaysian waters".
		if l.EEZ1 != "" {
			props["eez1"] = l.EEZ1
			props["mrgid_eez1"] = l.MRGIDEEZ1
		}
		if l.EEZ2 != "" {
			props["eez2"] = l.EEZ2
			props["mrgid_eez2"] = l.MRGIDEEZ2
		}
		// origin says HOW the line was derived: "Database" (from a treaty
		// text), "Median" (computed equidistance where there is no treaty),
		// "Buffer" (a 200 NM arc), "Link", "External".
		if l.Origin != "" {
			props["origin"] = l.Origin
		}
		if l.DocDate != "" {
			props["doc_date"] = strings.TrimSuffix(l.DocDate, "Z")
		}
		if l.JointReg != "" {
			props["joint_regime"] = l.JointReg
		}
		if l.LengthKM != nil {
			props["length_km"] = *l.LengthKM
		}
		if s := squash(l.Source); s != "" {
			props["citation"] = s
		}
		if l.URL != "" {
			props["citation_url"] = l.URL
		}
		routes = append(routes, Route{
			ID:       fmt.Sprintf("eez-line-%d", l.LineID),
			Label:    l.Name,
			Segments: l.Segments,
			Props:    props,
		})
	}

	e.mu.Lock()
	e.routes = routes
	e.mu.Unlock()

	slog.Info("eez: built", "zones", len(points), "lines", len(routes),
		"vertices", lines.Vertices, "tolerance_deg", lines.Tolerance)
	return points, nil
}

// FetchRoutes hands back the lines built by the most recent Fetch.
func (e *EEZ) FetchRoutes(ctx context.Context) ([]Route, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.routes, nil
}

// downloadLines pages through the boundaries layer, simplifies to budget and
// returns the compact cache form. It is the `download` half of cachedJSON,
// so its bytes are decoded — and only then written — by the caller.
func (e *EEZ) downloadLines(ctx context.Context) ([]byte, error) {
	// Page 0 alone first: it tells us how many there are, which is what lets
	// the rest be planned and fanned out.
	first, err := e.fetchPage(ctx, 0)
	if err != nil {
		return nil, err
	}
	total, ok := eezNumber(first.NumberMatched)
	if !ok || total <= 0 {
		return nil, fmt.Errorf("upstream reports numberMatched=%v; cannot plan pages", first.NumberMatched)
	}
	if total > 20000 {
		// Two thousand lines today. Ten times that means a different layer
		// is answering, and paging it would take hours.
		return nil, fmt.Errorf("upstream reports %d boundary lines, far above the 2,349 expected", total)
	}

	pages := []*eezLinePage{first}
	var starts []int
	for s := eezPageSize; s < total; s += eezPageSize {
		starts = append(starts, s)
	}

	if len(starts) > 0 {
		results := make([]*eezLinePage, len(starts))
		errs := make([]error, len(starts))
		fetchCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		jobs := make(chan int)
		var wg sync.WaitGroup
		for w := 0; w < eezPageWorkers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					p, err := e.fetchPage(fetchCtx, starts[i])
					results[i], errs[i] = p, err
					if err != nil {
						cancel() // no point finishing the others
					}
				}
			}()
		}
		for i := range starts {
			select {
			case jobs <- i:
			case <-fetchCtx.Done():
			}
		}
		close(jobs)
		wg.Wait()
		// The REAL error first. One failed page cancels its siblings, which
		// then show up as never fetched; reporting the first of those would
		// hide the page that actually broke.
		for i, err := range errs {
			if err != nil {
				return nil, fmt.Errorf("page at %d: %w", starts[i], err)
			}
		}
		for i, p := range results {
			if p == nil {
				return nil, fmt.Errorf("page at %d: not fetched (%v)", starts[i], ctx.Err())
			}
		}
		pages = append(pages, results...)
	}

	// Decode geometry, dropping nothing yet: simplification wants the
	// originals in hand so it can re-run at a coarser tolerance if needed.
	type raw struct {
		props eezLineProps
		lines [][]Coord
	}
	var (
		all  []raw
		seen = map[int]bool{}
		got  int
	)
	for _, p := range pages {
		got += len(p.Features)
		for _, f := range p.Features {
			if seen[f.Props.LineID] {
				// A feature on two pages means the sort was not stable. Keep
				// the first; do not double-draw.
				continue
			}
			seen[f.Props.LineID] = true
			ls, err := eezGeometry(f.Geometry.Type, f.Geometry.Coordinates)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", f.Props.LineID, err)
			}
			all = append(all, raw{props: f.Props, lines: ls})
		}
	}
	if got < total {
		return nil, fmt.Errorf("pages delivered %d of %d features", got, total)
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("no boundary lines decoded")
	}

	// Simplify to budget. The tolerance is doubled until the total fits;
	// each pass is cheap next to the download it follows.
	tol := eezTolerance
	var (
		out   []eezLine
		verts int
	)
	for pass := 0; ; pass++ {
		out = out[:0]
		verts = 0
		for _, r := range all {
			l := eezLine{eezLineProps: r.props}
			for _, ln := range r.lines {
				for _, seg := range eezSplitDateline(simplifyLine(ln, tol)) {
					l.Segments = append(l.Segments, seg)
					verts += len(seg)
				}
			}
			if len(l.Segments) > 0 {
				out = append(out, l)
			}
		}
		if verts <= eezVertexBudget {
			break
		}
		if pass >= 12 {
			return nil, fmt.Errorf("could not simplify %d lines under %d vertices", len(all), eezVertexBudget)
		}
		slog.Warn("eez: over vertex budget, coarsening", "vertices", verts, "tolerance_deg", tol)
		tol *= 2
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LineID < out[j].LineID })

	slog.Info("eez: simplified", "lines", len(out), "vertices", verts,
		"tolerance_deg", tol, "pages", len(pages))
	return json.Marshal(eezLineCache{Tolerance: tol, Vertices: verts, Lines: out})
}

// fetchPage gets one page and insists that it decodes. The upstream has been
// seen to end a chunked response mid-record and call it 200; the decode is
// the only thing that notices, so a page that fails it is fetched again once.
func (e *EEZ) fetchPage(ctx context.Context, start int) (*eezLinePage, error) {
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
		b, err := getBody(ctx, e.client, eezLinesURL(start), nil)
		if err != nil {
			last = err
			if ctx.Err() != nil {
				return nil, err
			}
			continue
		}
		var p eezLinePage
		if err := json.Unmarshal(b, &p); err != nil {
			last = fmt.Errorf("decode %d bytes: %w", len(b), err)
			slog.Warn("eez: page did not decode, retrying", "start", start, "bytes", len(b), "err", err)
			continue
		}
		return &p, nil
	}
	return nil, last
}

// eezNumber reads numberMatched, which GeoServer emits as a JSON number but
// the spec allows to be the string "unknown".
func eezNumber(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case string:
		i, err := strconv.Atoi(n)
		return i, err == nil
	}
	return 0, false
}

// eezGeometry decodes a LineString or MultiLineString into a list of lines.
func eezGeometry(typ string, coords json.RawMessage) ([][]Coord, error) {
	switch typ {
	case "LineString":
		var l []Coord
		if err := json.Unmarshal(coords, &l); err != nil {
			return nil, err
		}
		return [][]Coord{l}, nil
	case "MultiLineString":
		var ls [][]Coord
		if err := json.Unmarshal(coords, &ls); err != nil {
			return nil, err
		}
		return ls, nil
	case "":
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected geometry %q", typ)
}

// eezJoin names the parties to a zone or a line: "Japan / Russia".
func eezJoin(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " / ")
}

// simplifyLine is Douglas–Peucker in plane degrees, iterative so a
// fifty-thousand-vertex arc cannot recurse its way to trouble.
//
// PLANE DEGREES, KNOWINGLY. A degree of longitude is 111 km at the equator
// and 39 km at 70°, so the same tolerance keeps more east–west detail near
// the poles than it does in the tropics. For a display layer that errs on the
// side of detail exactly where the Arctic median lines are, which is fine;
// it would not be fine for a distance.
func simplifyLine(pts []Coord, tol float64) []Coord {
	if len(pts) < 3 {
		return pts
	}
	keep := make([]bool, len(pts))
	keep[0], keep[len(pts)-1] = true, true

	type span struct{ a, b int }
	stack := []span{{0, len(pts) - 1}}
	for len(stack) > 0 {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if s.b-s.a < 2 {
			continue
		}
		a, b := pts[s.a], pts[s.b]
		dx, dy := b[0]-a[0], b[1]-a[1]
		length := math.Hypot(dx, dy)
		var (
			far  int
			dist float64
		)
		for i := s.a + 1; i < s.b; i++ {
			p := pts[i]
			var d float64
			if length == 0 {
				d = math.Hypot(p[0]-a[0], p[1]-a[1])
			} else {
				d = math.Abs(dy*p[0]-dx*p[1]+b[0]*a[1]-b[1]*a[0]) / length
			}
			if d > dist {
				dist, far = d, i
			}
		}
		if dist > tol {
			keep[far] = true
			stack = append(stack, span{s.a, far}, span{far, s.b})
		}
	}

	out := make([]Coord, 0, 16)
	for i, k := range keep {
		if k {
			out = append(out, pts[i])
		}
	}
	return out
}

// eezSplitDateline breaks an OPEN line where it jumps across the antimeridian,
// for the reason the Route type's doc comment gives. closedRing does the same
// job for polygons but also closes the loop, which a boundary line must never
// have done to it. Marine Regions pre-splits at 180° today (zero jumps in
// v12, measured); this is insurance against a version that does not.
func eezSplitDateline(pts []Coord) []Segment {
	if len(pts) < 2 {
		return nil
	}
	var (
		out []Segment
		cur = Segment{pts[0]}
	)
	for i := 1; i < len(pts); i++ {
		if math.Abs(pts[i][0]-pts[i-1][0]) > 180 {
			if len(cur) > 1 {
				out = append(out, cur)
			}
			cur = Segment{pts[i]}
			continue
		}
		cur = append(cur, pts[i])
	}
	if len(cur) > 1 {
		out = append(out, cur)
	}
	return out
}
