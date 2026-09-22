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

// Road corridors — the Asian Highway network (AH1, AH2, ...) and the
// European E-road network (E1, E40, ...), the actual land-trade-corridor
// answer.
//
// Sea and air trade routes are inferred (a shipping lane is a habit, not a
// line anyone drew); these are not. The Asian Highway is a UN ESCAP treaty
// network and the E-road is a UNECE one, both with a real numbered ref
// painted on a real road, and both are digitised in OpenStreetMap as tagged
// route relations — the same idea as a bus route relation, applied to a
// highway that crosses a dozen borders.
//
// # THE TAG, MEASURED, NOT ASSUMED
//
// A live probe (Thailand and Southeast Asia for AH, Germany for E-road, then
// a global tags-only pass to size the whole thing) found network values that
// do NOT match the OSM wiki's canonical spelling cleanly:
//
//	Asian Highway:  network=AsianHighway (118 relations), Asian_Highway (4),
//	                and literally AH (32) — three spellings for one network.
//	European E-road: network=e-road, uniformly (591 relations, zero variants).
//
// The query below matches all of it: `network~"^(AsianHighway|Asian_Highway|
// AH|e-road)$"`, case-insensitive as cheap insurance against a casing variant
// the probe did not happen to catch.
//
// # SUPERROUTES: ORGANISATION, NOT GEOMETRY
//
// Both networks are tagged in two layers. A "superroute" relation (route=
// road, type=superroute) exists per through-route — AH1, E40 — and its own
// members are OTHER relations, one per country section, each of which
// carries type=route and references the actual ways. One superroute's own
// note says this outright: "This superroute is a relation containing the
// single ways, single countries AH14 relations." Both layers carry the same
// ref and network tags, so the flat query above returns both — 154 AH
// relations (141 route + 13 superroute) and 591 E-road relations (529 route
// + 62 superroute), measured. Only the type=route leaves have way members;
// superroutes contribute nothing to geometry and exist here only as a
// possible source of a better `name` tag, which the country-section leaves
// often lack entirely (many are bare ref+route+type with no name at all).
//
// # REF IS NOT CLEAN EITHER
//
// E-road refs are tagged "E 314" (a space), "E-01", "E001" and "E01" for
// what is unmistakably one route each — a live global pass found all four
// spellings. AH has the same thing the other way: "AH-1" alongside "AH1".
// roadNormalizeRef reduces any of these to one canonical form (letters,
// then digits with leading zeros stripped: "AH1", "E314"), which is what
// every relation sharing a route is grouped by.
//
// # ASSEMBLING GEOMETRY: TWO PASSES, NOT ONE RECURSIVE QUERY
//
// A single relation's own member list is the fast, cheap way to learn which
// ways belong to a route (`out body` on the relation, no recursion needed —
// membership is right there in the relation's own record). Measured against
// one real relation (AH1's Vietnam section, id 152361): 3,841 way members,
// 3,822 resolved. That is ONE country section of ONE route. Multiplied
// across ~670 leaf relations worldwide, fetching everyone's full node
// geometry in one giant recursive query risks exactly what eez.go already
// learned the hard way about its own upstream: an enormous single response
// that either the server or this process struggles to hold together, with
// no way to retry anything smaller than the whole thing if it fails partway.
//
// So this source pages, the same principle as eez.go's WFS paging applied to
// Overpass:
//
//	Phase 1 (light):  one query, every matching relation, `out body` — tags
//	                  and member way IDs, no geometry. Confirmed cheap: 85 KB
//	                  for AH worldwide, 300 KB for E-road worldwide.
//	Phase 2 (heavy):  the union of every way ID phase 1 named, batched
//	                  (roadBatchSize per request) through `way(id:...);out
//	                  skel qt;>;out skel qt;` — dump the ways, THEN recurse
//	                  to their nodes and dump those too, both in one request
//	                  (Overpass's `out` statements each APPEND to one shared
//	                  output rather than replacing it). MEASURED the hard
//	                  way that order matters: `>` on a RELATION set cascades
//	                  specially (a member way's own nodes come along for
//	                  free — confirmed on a single relation, which is where
//	                  the "one `>` is enough" idea for phase 1's shape came
//	                  from), but `>` on a bare WAY set has no such cascade —
//	                  it REPLACES the set with just the nodes, dropping the
//	                  ways. A first version recursed straight from
//	                  `way(id:...)` and got back hundreds of thousands of
//	                  nodes and, every batch, silently zero ways.
//	                  A few requests in flight at once (roadBatchWorkers),
//	                  each with its OWN shorter busy-host retry policy (see
//	                  roadBatchRetries) — a 504 "server is probably too
//	                  busy" here is the ordinary case on this shared
//	                  community server, not an exception, exactly as
//	                  bordercrossings.go's doc comment explains; a single
//	                  batch failing all of its retries is logged and
//	                  skipped rather than failing the whole fetch (see
//	                  fetchGeometry's doc comment).
//
// # WAYS ARE NOT IN ORDER, AND NOT ALL CONSISTENTLY ORIENTED
//
// A relation's member list is measured to NOT run start-to-end, and a way's
// own node order is not guaranteed to point the same direction as its
// neighbour. roadChain pools every way belonging to one route (across every
// country section that contributed to it) and links them end to end by
// SHARED NODE ID — not by comparing coordinates, which is exactly how OSM
// itself represents "these two ways touch" and sidesteps float-equality
// entirely. Where a route has a real gap — a national border the two
// countries' mappers never quite joined, an unmapped stretch — the chain
// simply cannot extend, and that piece is published as its own segment
// rather than being stitched across the gap with an invented line. This is
// the expected shape of the data, not a bug: rivers.go's basin joins have
// the same kind of gap and make the same choice.
//
// TRAP: a node touched by three or more way-endpoints (a junction a route
// passes through rather than ends at) is resolved greedily — the first
// unused match wins. For a linear highway corridor this is right almost
// everywhere; it is a known, accepted imprecision at the rare true fork.
//
// # THE VERTEX BUDGET
//
// Simplified with simplifyLine (eez.go, Douglas–Peucker in plane degrees),
// tolerance doubled until the total fits under roadVertexBudget — the same
// iterative-coarsening guard eez.go uses, for the same reason: an upstream
// that grows must not silently blow the layer's budget. Length is summed
// from the FULL-resolution chained geometry before simplification, so the
// reported length does not shrink as the drawn line is coarsened — rivers.go
// makes the same choice for the same reason.
//
// # WHY Fetch PUBLISHES A POINT PER ROUTE
//
// The route is the information here, not a separate point dataset — there
// is nothing else to plot. But a source whose Fetch always returns zero
// points looks, to the store's silent-failure tracking, indistinguishable
// from one that broke; rivers.go and eez.go both solve this the same way,
// by publishing one mark per line at a representative vertex so there is
// something to hover AND something for EmptyPolls to see. Here that mark
// sits at the midpoint of the route's longest segment and carries the exact
// same props as the route it belongs to.
//
// # RIGHTS
//
// © OpenStreetMap contributors, ODbL — carried as `source` on every route
// and point, same as bordercrossings.go and eez.go.
const (
	// roadRelationsQuery is phase 1: every matching relation, tags and
	// member list, no recursion. See the package doc comment for exactly
	// which network tag spellings this regex was built from.
	roadRelationsQuery = `[out:json][timeout:180];` +
		`relation["route"="road"]["network"~"^(AsianHighway|Asian_Highway|AH|e-road)$",i];` +
		`out body;`

	// THE CACHE HOLDS THE ASSEMBLED, CHAINED, SIMPLIFIED ROUTES — not the raw
	// Overpass payload, which is hundreds of thousands of nodes. Versioned
	// per eez.go's rule: change the chaining or simplification and bump this,
	// or a stale cache serves the old shape for up to 30 days while looking
	// like it worked.
	roadCacheFile = "road_corridors_v1.json"

	// Thirty days: Overpass fair-use on a query this heavy, and the roads
	// themselves change on the timescale of highway construction — years,
	// not days.
	roadCacheTTL = 30 * 24 * time.Hour

	// roadRetries/roadRetryBackoff govern PHASE 1 — one request, worth
	// retrying hard for, same budget bordercrossings.go uses.
	roadRetries      = 4
	roadRetryBackoff = 15 * time.Second

	// roadBatchSize is way IDs per phase-2 request. MEASURED, not guessed,
	// across three live runs: the real network is roughly 575,000 ways
	// worldwide, an order of magnitude past the back-of-envelope estimate
	// this constant started from.
	//
	//	 4,000/batch -> 141 requests -> 17 cleared in 780s  (~46s/batch pace)
	//	25,000/batch ->  23 requests -> 13 cleared in 840s  (~65s/batch pace)
	//	50,000/batch ->  12 requests ->  4 cleared in 840s (~210s/batch pace)
	//
	// Going from 4,000 to 25,000 cost only 41% more time per batch cleared —
	// consistent with FIXED PER-REQUEST OVERHEAD (retry backoff, Overpass's
	// own queueing) dominating over bytes moved. But 25,000 to 50,000 more
	// than tripled the pace instead of costing "a bit more" — the far more
	// likely read, given the query's own [timeout:N] execution budget, is
	// that some 50,000-way batches were genuinely too expensive for Overpass
	// to answer inside a single attempt and were being retried WHOLESALE —
	// paying the full execution cost again for no benefit, exactly the
	// failure mode roadRetries exists to avoid, not cause. 20,000 sits
	// solidly inside the regime that measured well.
	roadBatchSize = 20000

	// roadBatchWorkers: more in flight than phase 1's retry budget allows
	// per host, because phase 2's own retry policy below is deliberately
	// short — a slow/busy batch should be abandoned and its slot given to
	// the next batch, not held onto.
	roadBatchWorkers = 5

	// roadBatchRetries/roadBatchRetryBackoff are phase 2's OWN, shorter
	// retry policy. With one relation query, retrying hard is right. With
	// ~30 independent geometry batches on a visibly congested public
	// server, holding one worker retrying a single stubborn batch for
	// minutes is worse than letting it go — fetchGeometry tolerates a
	// bounded fraction of batch failures (see its own doc comment), so a
	// batch that is not answering quickly should be abandoned fast and the
	// worker moved on, not doggedly retried at phase 1's budget.
	roadBatchRetries      = 2
	roadBatchRetryBackoff = 10 * time.Second

	// roadVertexBudget leaves headroom under the ~60,000 target so a normal
	// pass does not sit right at the edge.
	roadVertexBudget = 55000

	// roadTolerance is the starting Douglas–Peucker tolerance in plane
	// degrees — see simplifyLine's own doc comment for why plane degrees are
	// the right call for a display layer. Doubled as many times as it takes
	// to meet the budget; the actual figure used is logged and cached
	// alongside the result, same as eez.go.
	roadTolerance = 0.01
)

// RoadCorridors is the source. Routes built during Fetch are parked for the
// poller's FetchRoutes call that follows it, the same one-poll-one-download
// pattern eez.go and rivers.go use.
type RoadCorridors struct {
	client *http.Client

	mu     sync.RWMutex
	routes []Route
}

func NewRoadCorridors() *RoadCorridors {
	// Per-request budget: room for one 20,000-way batch's transfer plus the
	// query's own [timeout:250] server-side execution budget (fetchBatch),
	// with margin. Batching itself, not any single request, is where the
	// real time goes — bounded instead by Timeout below.
	return &RoadCorridors{client: NewClient(5 * time.Minute)}
}

func (r *RoadCorridors) Name() string { return "road_corridors" }

// Interval matches roadCacheTTL: this is one of the heaviest queries in the
// program, on a shared community server, and the roads it draws do not move.
func (r *RoadCorridors) Interval() time.Duration { return roadCacheTTL }

// Timeout covers phase 1 (one light relation query) plus phase 2's batched
// way fetches, each with its own busy-host retry budget across both
// Overpass mirrors. Generous because a cold cache pays for all of it at
// once; a warm cache (roadCacheFile, 30 days) answers from disk in
// milliseconds and never touches this budget.
func (r *RoadCorridors) Timeout() time.Duration { return 25 * time.Minute }

// roadElement is one Overpass element, shaped to cover both passes this file
// makes: relations (phase 1 — tags and way membership) and ways/nodes
// (phase 2 — geometry). One struct for both because Overpass's JSON envelope
// is the same shape regardless of element type; fields a given type does not
// carry simply decode to zero values.
type roadElement struct {
	Type    string            `json:"type"`
	ID      int64             `json:"id"`
	Tags    map[string]string `json:"tags,omitempty"`
	Members []roadMember      `json:"members,omitempty"`
	Nodes   []int64           `json:"nodes,omitempty"`
	Lat     float64           `json:"lat,omitempty"`
	Lon     float64           `json:"lon,omitempty"`
}

type roadMember struct {
	Type string `json:"type"`
	Ref  int64  `json:"ref"`
	Role string `json:"role"`
}

type roadResponse struct {
	Elements []roadElement `json:"elements"`
}

// roadRelation is one relation after phase 1 decoding: its tags, and the IDs
// of the ways it directly references (empty for a superroute, whose members
// are other relations).
type roadRelation struct {
	ID     int64
	Tags   map[string]string
	WayIDs []int64
}

// roadGroup is one named route (e.g. "AH1", "E40") pooled across every
// relation — leaf or superroute, every country section — that shares its
// normalised ref.
type roadGroup struct {
	Ref     string
	Network string
	Name    string
	WayIDs  []int64
}

// roadWay is one member way after phase 2 decoding: its node IDs (for
// chaining, by shared endpoint) and their resolved coordinates (for the
// geometry itself).
type roadWay struct {
	id      int64
	nodeIDs []int64
	coords  []Coord
}

// roadCorridor is one route as the cache stores it: chained and simplified,
// ready to publish with no further work.
type roadCorridor struct {
	Ref      string    `json:"ref"`
	Network  string    `json:"network"`
	Name     string    `json:"name,omitempty"`
	LengthKm float64   `json:"length_km"`
	Segments []Segment `json:"segments"`
}

// roadCache is what road_corridors_v1.json holds.
type roadCache struct {
	Tolerance float64        `json:"tolerance_deg"`
	Vertices  int            `json:"vertices"`
	Routes    []roadCorridor `json:"routes"`
}

func (r *RoadCorridors) Fetch(ctx context.Context) ([]Point, error) {
	var cache roadCache
	if err := cachedJSON("road_corridors", roadCacheFile, roadCacheTTL, func() ([]byte, error) {
		return r.download(ctx)
	}, &cache); err != nil {
		return nil, fmt.Errorf("road_corridors: %w", err)
	}
	if len(cache.Routes) == 0 {
		return nil, fmt.Errorf("road_corridors: cache decoded to zero routes")
	}

	now := time.Now().UTC()
	points := make([]Point, 0, len(cache.Routes))
	routes := make([]Route, 0, len(cache.Routes))
	for _, c := range cache.Routes {
		if len(c.Segments) == 0 {
			continue
		}
		label := c.Ref
		if c.Name != "" {
			label = c.Ref + " — " + c.Name
		}
		props := map[string]any{
			"ref":       c.Ref,
			"network":   c.Network,
			"length_km": math.Round(c.LengthKm),
			"segments":  len(c.Segments),
			"precision": "OSM route relation geometry, simplified",
			"source":    "OpenStreetMap contributors, ODbL",
		}
		if c.Name != "" {
			props["name"] = c.Name
		}

		id := "road-corridor-" + c.Ref
		routes = append(routes, Route{ID: id, Label: label, Segments: c.Segments, Props: props})

		// One handle per route — see the package doc comment for why Fetch
		// publishes a point at all when the route is the real information.
		mid := roadMidpoint(c.Segments)
		points = append(points, Point{
			ID: id, Lat: mid[1], Lon: mid[0], Label: label, Time: now, Props: props,
		})
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].ID < routes[j].ID })
	sort.Slice(points, func(i, j int) bool { return points[i].ID < points[j].ID })

	r.mu.Lock()
	r.routes = routes
	r.mu.Unlock()

	slog.Info("road_corridors: built", "routes", len(routes),
		"vertices", cache.Vertices, "tolerance_deg", cache.Tolerance)
	return points, nil
}

// FetchRoutes hands back the lines built by the most recent Fetch.
func (r *RoadCorridors) FetchRoutes(ctx context.Context) ([]Route, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.routes, nil
}

// download runs both phases and returns the compact cache form. It is the
// `download` half of cachedJSON, so its bytes are decoded — and only then
// written to disk — by the caller.
func (r *RoadCorridors) download(ctx context.Context) ([]byte, error) {
	rels, err := r.fetchRelations(ctx)
	if err != nil {
		return nil, err
	}

	groups := roadBuildGroups(rels)
	if len(groups) == 0 {
		return nil, fmt.Errorf("road_corridors: zero named routes from %d relations", len(rels))
	}

	// Pool every way ID any group needs, globally deduped — a way at a
	// national boundary is occasionally claimed by both neighbours' sections,
	// and fetching it twice would be wasted work for no benefit.
	wayset := map[int64]bool{}
	for _, g := range groups {
		for _, w := range g.WayIDs {
			wayset[w] = true
		}
	}
	wayIDs := make([]int64, 0, len(wayset))
	for id := range wayset {
		wayIDs = append(wayIDs, id)
	}
	sort.Slice(wayIDs, func(i, j int) bool { return wayIDs[i] < wayIDs[j] })
	if len(wayIDs) == 0 {
		return nil, fmt.Errorf("road_corridors: zero way references across %d groups", len(groups))
	}

	nodes, ways, err := r.fetchGeometry(ctx, wayIDs)
	if err != nil {
		return nil, err
	}

	// Resolve, chain and measure each route at full resolution first —
	// length is computed here, before any simplification, same reasoning as
	// rivers.go: the reported length must not shrink as the drawn line is
	// coarsened.
	type built struct {
		ref, network, name string
		rawSegments        []Segment
		lengthKm           float64
	}
	var all []built
	missingWays := 0
	refs := make([]string, 0, len(groups))
	for ref := range groups {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	for _, ref := range refs {
		g := groups[ref]
		rw := make([]roadWay, 0, len(g.WayIDs))
		for _, id := range g.WayIDs {
			nids, ok := ways[id]
			if !ok || len(nids) < 2 {
				missingWays++
				continue
			}
			coords := make([]Coord, 0, len(nids))
			complete := true
			for _, nid := range nids {
				c, ok := nodes[nid]
				if !ok {
					complete = false
					break
				}
				coords = append(coords, c)
			}
			if !complete {
				missingWays++
				continue
			}
			rw = append(rw, roadWay{id: id, nodeIDs: nids, coords: coords})
		}
		segs := roadChain(rw)
		if len(segs) == 0 {
			continue
		}
		var km float64
		for _, seg := range segs {
			for i := 1; i < len(seg); i++ {
				km += feltHaversineKm(seg[i-1][1], seg[i-1][0], seg[i][1], seg[i][0])
			}
		}
		all = append(all, built{ref: g.Ref, network: g.Network, name: g.Name, rawSegments: segs, lengthKm: km})
	}
	if missingWays > 0 {
		slog.Warn("road_corridors: some ways could not be resolved to full geometry", "missing", missingWays)
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("road_corridors: assembled zero routes with usable geometry")
	}

	// Simplify to budget — eez.go's exact iterative-doubling guard.
	tol := roadTolerance
	var (
		routes []roadCorridor
		total  int
	)
	for pass := 0; ; pass++ {
		routes = routes[:0]
		total = 0
		for _, b := range all {
			var segs []Segment
			for _, raw := range b.rawSegments {
				for _, s := range openPath(simplifyLine(raw, tol)) {
					segs = append(segs, s)
					total += len(s)
				}
			}
			if len(segs) == 0 {
				continue
			}
			routes = append(routes, roadCorridor{
				Ref: b.ref, Network: b.network, Name: b.name,
				LengthKm: b.lengthKm, Segments: segs,
			})
		}
		if total <= roadVertexBudget || pass >= 12 {
			break
		}
		slog.Warn("road_corridors: over vertex budget, coarsening", "vertices", total, "tolerance_deg", tol)
		tol *= 2
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].Ref < routes[j].Ref })

	slog.Info("road_corridors: simplified", "routes", len(routes), "vertices", total,
		"tolerance_deg", tol, "way_ids", len(wayIDs), "ways_resolved", len(ways), "nodes", len(nodes))
	return json.Marshal(roadCache{Tolerance: tol, Vertices: total, Routes: routes})
}

// fetchRelations is phase 1: every matching relation, tags and member way
// IDs, no geometry.
func (r *RoadCorridors) fetchRelations(ctx context.Context) ([]roadRelation, error) {
	body, err := roadOverpassFetch(ctx, r.client, roadRelationsQuery, roadRetries, roadRetryBackoff)
	if err != nil {
		return nil, fmt.Errorf("relations: %w", err)
	}
	var resp roadResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("relations: decode %d bytes: %w", len(body), err)
	}
	out := make([]roadRelation, 0, len(resp.Elements))
	for _, e := range resp.Elements {
		if e.Type != "relation" {
			continue
		}
		rel := roadRelation{ID: e.ID, Tags: e.Tags}
		for _, m := range e.Members {
			if m.Type == "way" {
				rel.WayIDs = append(rel.WayIDs, m.Ref)
			}
		}
		out = append(out, rel)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("relations: zero AH/e-road relations — the query or the tags have changed shape")
	}
	return out, nil
}

// fetchGeometry is phase 2: batches wayIDs through the Overpass API and
// returns every resolved node coordinate and way node-list, merged across
// every batch.
//
// A SINGLE STUBBORN BATCH DOES NOT FAIL THE WHOLE FETCH. An earlier version
// cancelled every other in-flight batch the moment any one batch exhausted
// its retries — the right instinct for eez.go's ~24 WFS pages (a failure
// there usually means the whole upstream is down), wrong for ~30 independent
// Overpass batches on a server MEASURED to answer a meaningful fraction of
// requests with a busy 504. One batch's bad luck should cost that batch, not
// every route waiting behind it in the queue. So a failed batch is logged
// and skipped — the route(s) it would have completed keep whatever other
// batches contributed and simply end up with a small extra gap, no worse
// than a real mapping gap roadChain already has to expect — and only a
// large FRACTION of batches failing (a fair sign of a systemic problem, not
// bad luck on one request) fails the whole fetch.
func (r *RoadCorridors) fetchGeometry(ctx context.Context, wayIDs []int64) (nodes map[int64]Coord, ways map[int64][]int64, err error) {
	nodes = make(map[int64]Coord, len(wayIDs)*6) // ~6 nodes/way, measured
	ways = make(map[int64][]int64, len(wayIDs))
	var mu sync.Mutex

	var batches [][]int64
	for i := 0; i < len(wayIDs); i += roadBatchSize {
		batches = append(batches, wayIDs[i:min(i+roadBatchSize, len(wayIDs))])
	}

	jobs := make(chan int)
	failed := make([]bool, len(batches))
	var wg sync.WaitGroup
	for w := 0; w < roadBatchWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				start := time.Now()
				n, wy, berr := r.fetchBatch(ctx, batches[i])
				elapsed := time.Since(start).Round(time.Second)
				if berr != nil {
					failed[i] = true
					slog.Warn("road_corridors: geometry batch failed, skipping",
						"batch", i+1, "of", len(batches), "way_ids", len(batches[i]),
						"elapsed", elapsed, "err", berr)
					continue
				}
				slog.Info("road_corridors: geometry batch ok",
					"batch", i+1, "of", len(batches), "way_ids", len(batches[i]),
					"elapsed", elapsed, "ways", len(wy), "nodes", len(n))
				mu.Lock()
				for id, c := range n {
					nodes[id] = c
				}
				for id, nds := range wy {
					ways[id] = nds
				}
				mu.Unlock()
			}
		}()
	}
	for i := range batches {
		select {
		case jobs <- i:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()

	failedCount := 0
	for _, f := range failed {
		if f {
			failedCount++
		}
	}
	if failedCount > 0 {
		slog.Warn("road_corridors: some geometry batches did not resolve",
			"failed", failedCount, "of", len(batches))
	}
	// More than a quarter of batches failing is not "a shared server was
	// briefly busy", it is "something is systemically wrong" (the query
	// shape changed, the host is down, the run ran out of context) — that
	// case should fail loudly rather than quietly publish a network missing
	// most of its roads.
	if len(batches) > 0 && failedCount*4 > len(batches) {
		return nil, nil, fmt.Errorf("geometry: %d/%d batches failed — too incomplete to publish",
			failedCount, len(batches))
	}
	if len(ways) == 0 {
		return nil, nil, fmt.Errorf("geometry: zero ways resolved from %d requested", len(wayIDs))
	}
	slog.Info("road_corridors: geometry fetched", "way_ids", len(wayIDs),
		"batches", len(batches), "failed_batches", failedCount, "ways", len(ways), "nodes", len(nodes))
	return nodes, ways, nil
}

// fetchBatch resolves one batch of way IDs to their node lists and node
// coordinates. `way(id:...)` selects the ways by explicit ID list — the
// `id:` keyword is required for more than one ID, unlike the single-ID
// shorthand `relation(123)` used to probe this upstream. See the query's
// own comment below for why it dumps the ways BEFORE recursing to their
// nodes, rather than after.
func (r *RoadCorridors) fetchBatch(ctx context.Context, ids []int64) (map[int64]Coord, map[int64][]int64, error) {
	idStrs := make([]string, len(ids))
	for i, id := range ids {
		idStrs[i] = strconv.FormatInt(id, 10)
	}
	// `out skel qt;` BEFORE `>`, not just after — MEASURED to matter, the
	// hard way. `>` (recurse down) on a RELATION set has a special cascade
	// (members AND, for any member way, that way's nodes too — confirmed
	// directly against the live API on a single relation: one `>` yielded
	// both the ways and their nodes). `>` on a bare WAY set has no such
	// cascade: it REPLACES the working set with just the referenced nodes,
	// dropping the ways themselves. A first version of this query recursed
	// straight from `way(id:...)` and got back hundreds of thousands of
	// nodes and, every single batch, zero ways — silently, since the HTTP
	// call and JSON decode both succeeded; only the "zero ways resolved"
	// guard downstream caught it. Overpass's `out` statements each append to
	// ONE combined output rather than replacing it, so dumping the ways
	// first and THEN recursing to dump the nodes gets both, in one request.
	//
	// [timeout:250]: room for real server-side compute over 20,000 ways
	// without letting one abnormally expensive batch hold a worker for
	// minutes across several full-budget retries — see roadBatchRetries'
	// doc comment for why phase 2 fails a slow batch fast rather than
	// doggedly re-attempting it.
	query := fmt.Sprintf(`[out:json][timeout:250];way(id:%s);out skel qt;>;out skel qt;`, strings.Join(idStrs, ","))

	body, err := roadOverpassFetch(ctx, r.client, query, roadBatchRetries, roadBatchRetryBackoff)
	if err != nil {
		return nil, nil, err
	}
	var resp roadResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, fmt.Errorf("decode %d bytes: %w", len(body), err)
	}
	nodes := map[int64]Coord{}
	ways := map[int64][]int64{}
	for _, e := range resp.Elements {
		switch e.Type {
		case "node":
			nodes[e.ID] = Coord{e.Lon, e.Lat}
		case "way":
			ways[e.ID] = e.Nodes
		}
	}
	return nodes, ways, nil
}

// roadOverpassFetch POSTs an Overpass QL query, retrying a busy response
// across both hosts — the exact pattern bordercrossings.go uses and
// documents: a 504 "server is probably too busy" is the ordinary case on
// this shared community server, not an exception, and a heavier query (this
// one) is if anything more likely to meet it, not less.
func roadOverpassFetch(ctx context.Context, client *http.Client, query string, retries int, backoff time.Duration) ([]byte, error) {
	form := url.Values{"data": {query}}
	var lastErr error
	for _, host := range bordersHosts {
		for attempt := 0; attempt < retries; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(backoff):
				}
			}
			body, err := bordersPost(ctx, client, host, form)
			if err == nil {
				return body, nil
			}
			lastErr = err
		}
	}
	return nil, fmt.Errorf("all overpass hosts failed after retries: %w", lastErr)
}

// roadBuildGroups pools every relation — leaf and superroute alike — by its
// normalised ref. Superroutes contribute a possible name and nothing else;
// see the package doc comment for why.
func roadBuildGroups(rels []roadRelation) map[string]*roadGroup {
	groups := map[string]*roadGroup{}
	seenWay := map[string]map[int64]bool{}

	for _, rel := range rels {
		net := roadNetworkLabel(rel.Tags["network"])
		if net == "" {
			continue // defensive: the query already filtered on this tag
		}
		ref := roadNormalizeRef(rel.Tags["ref"], rel.Tags["int_ref"])
		if ref == "" {
			continue
		}

		g, ok := groups[ref]
		if !ok {
			g = &roadGroup{Ref: ref, Network: net}
			groups[ref] = g
			seenWay[ref] = map[int64]bool{}
		}

		// Prefer whichever tag says more — usually the superroute's
		// international name over a bare country-section relation, which
		// often carries no name tag at all.
		if name := roadBestName(rel.Tags); len(name) > len(g.Name) {
			g.Name = name
		}

		if strings.EqualFold(rel.Tags["type"], "superroute") {
			continue // organisational only — no ways of its own
		}
		for _, w := range rel.WayIDs {
			if !seenWay[ref][w] {
				seenWay[ref][w] = true
				g.WayIDs = append(g.WayIDs, w)
			}
		}
	}
	return groups
}

// roadNetworkLabel turns any tag variant this upstream is known to use into
// the one label the layer publishes. See the package doc comment for the
// measured spellings.
func roadNetworkLabel(network string) string {
	switch strings.ToLower(strings.TrimSpace(network)) {
	case "asianhighway", "asian_highway", "ah":
		return "Asian Highway"
	case "e-road":
		return "European E-road"
	}
	return ""
}

// roadNormalizeRef reduces any tagging variant of a route's ref to one
// canonical form: letters, then digits with leading zeros stripped. "AH-1",
// "AH1" and "AH01" all become "AH1"; "E 314", "E-314" and "E0314" all become
// "E314". Falls back to int_ref when ref is blank.
func roadNormalizeRef(ref, intRef string) string {
	s := strings.TrimSpace(ref)
	if s == "" {
		s = strings.TrimSpace(intRef)
	}
	if s == "" {
		return ""
	}
	var letters, digits strings.Builder
	for _, c := range strings.ToUpper(s) {
		switch {
		case c >= 'A' && c <= 'Z':
			if digits.Len() == 0 {
				letters.WriteRune(c)
			}
		case c >= '0' && c <= '9':
			digits.WriteRune(c)
		}
	}
	d := strings.TrimLeft(digits.String(), "0")
	if d == "" {
		d = "0"
	}
	return letters.String() + d
}

// roadBestName picks the most useful name tag present: the English name,
// then the international name, then whatever plain name there is.
func roadBestName(tags map[string]string) string {
	if n := strings.TrimSpace(tags["name:en"]); n != "" {
		return n
	}
	if n := strings.TrimSpace(tags["int_name"]); n != "" {
		return n
	}
	return strings.TrimSpace(tags["name"])
}

// roadChain pools every way belonging to one route and links them end to end
// wherever they share an OSM node, producing one or more continuous
// segments. See the package doc comment for why this is done by shared node
// ID rather than coordinate comparison, and for the accepted imprecision at
// a true junction.
func roadChain(ways []roadWay) []Segment {
	byNode := map[int64][]int{}
	used := make([]bool, len(ways))
	for i, w := range ways {
		if len(w.nodeIDs) < 2 {
			used[i] = true // degenerate — cannot be an edge
			continue
		}
		first, last := w.nodeIDs[0], w.nodeIDs[len(w.nodeIDs)-1]
		byNode[first] = append(byNode[first], i)
		if last != first {
			byNode[last] = append(byNode[last], i)
		}
	}
	next := func(nodeID int64) int {
		for _, idx := range byNode[nodeID] {
			if !used[idx] {
				return idx
			}
		}
		return -1
	}

	var segments []Segment
	for i := range ways {
		if used[i] {
			continue
		}
		used[i] = true
		coords := append([]Coord(nil), ways[i].coords...)
		head, tail := ways[i].nodeIDs[0], ways[i].nodeIDs[len(ways[i].nodeIDs)-1]

		// Extend forward from the tail.
		for {
			j := next(tail)
			if j < 0 {
				break
			}
			used[j] = true
			w := ways[j]
			if w.nodeIDs[0] == tail {
				coords = append(coords, w.coords[1:]...)
				tail = w.nodeIDs[len(w.nodeIDs)-1]
			} else {
				coords = append(coords, reverseCoords(w.coords)[1:]...)
				tail = w.nodeIDs[0]
			}
		}
		// Extend backward from the head.
		for {
			j := next(head)
			if j < 0 {
				break
			}
			used[j] = true
			w := ways[j]
			if w.nodeIDs[len(w.nodeIDs)-1] == head {
				coords = append(append([]Coord(nil), w.coords[:len(w.coords)-1]...), coords...)
				head = w.nodeIDs[0]
			} else {
				rev := reverseCoords(w.coords)
				coords = append(append([]Coord(nil), rev[:len(rev)-1]...), coords...)
				head = w.nodeIDs[len(w.nodeIDs)-1]
			}
		}
		if len(coords) >= 2 {
			segments = append(segments, Segment(coords))
		}
	}
	return segments
}

func reverseCoords(c []Coord) []Coord {
	out := make([]Coord, len(c))
	for i, v := range c {
		out[len(c)-1-i] = v
	}
	return out
}

// roadMidpoint picks the middle vertex of a route's longest segment — a
// vertex the geometry actually has, same reasoning as rivers.go's
// riverMidpoint.
func roadMidpoint(segs []Segment) Coord {
	if len(segs) == 0 {
		return Coord{}
	}
	longest := segs[0]
	for _, s := range segs[1:] {
		if len(s) > len(longest) {
			longest = s
		}
	}
	if len(longest) == 0 {
		return Coord{}
	}
	return longest[len(longest)/2]
}
