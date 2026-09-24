// Package graph turns the relationship layers into a country profile.
//
// Every relationship layer on the globe — arms transfers, trade partners,
// Chinese projects, alliances, migrant corridors — publishes its edges as
// two-point Routes so the map can draw them. This package reads those same
// routes back out of the store and answers a different question: for ONE
// country, what does it depend on, who is it tied to, and what changes if a
// tie is cut.
//
// # THE WHAT-IF IS ARITHMETIC, NOT A MODEL
//
// `exclude=CHN` removes every edge whose other end is China and recomputes
// each layer's summary from the edges that remain. For a share-based layer
// (trade, arms, migrants) the remaining shares are re-normalised against
// what is left; for a count-based layer (projects, alliances) it is a
// recount. That answers the first-order question — "which economies flip
// from diversified to captive if one partner disappears" — honestly, and
// says nothing about second-order effects (a closed strait re-routing
// cargo), which need chokepoint and shipping-lane data this project does
// not yet hold.
//
// KNOWN APPROXIMATION, STATED ON EVERY ANSWER: most layers publish a
// country's TOP-N partners, not all of them. Re-normalising over the top-N
// overstates the remaining partners' shares by whatever the long tail
// held. The `coverage_pct` field on each layer says how much of the total
// the published edges account for, so a reader can weigh it.
package graph

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"geocore/internal/feed"
	"geocore/internal/store"
)

// Edge is one relationship between two countries, normalised across layers.
type Edge struct {
	Source   string  `json:"source"`
	RouteID  string  `json:"route_id"`
	From     string  `json:"from"`
	FromISO3 string  `json:"from_iso3"`
	To       string  `json:"to"`
	ToISO3   string  `json:"to_iso3"`
	Label    string  `json:"label,omitempty"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit,omitempty"`
	// Share is this edge's share of the FROM country's total for the layer,
	// in percent, where the layer publishes one. Zero means "not a share
	// layer", not "zero percent".
	Share float64 `json:"share_pct,omitempty"`
	// ShareAfter is the share re-normalised after exclusions; equal to
	// Share when nothing was excluded.
	ShareAfter float64        `json:"share_after_pct,omitempty"`
	Year       string         `json:"year,omitempty"`
	Removed    bool           `json:"removed,omitempty"`
	Props      map[string]any `json:"props,omitempty"`
}

// LayerProfile is one relationship layer's view of the country.
type LayerProfile struct {
	Source string `json:"source"`
	Label  string `json:"label"`
	// Outbound edges have this country as FROM (its suppliers, its projects
	// abroad, where its people went); Inbound have it as TO.
	Outbound []Edge `json:"outbound"`
	Inbound  []Edge `json:"inbound"`
	// Summary is the country's own point on this layer — the band and the
	// figures the source computed over the full data, not just the top-N.
	Summary map[string]any `json:"summary,omitempty"`
	// Band is the layer's category before and after exclusions, recomputed
	// here from the edges. BandKey names the prop it corresponds to.
	BandKey   string `json:"band_key,omitempty"`
	Band      string `json:"band,omitempty"`
	BandAfter string `json:"band_after,omitempty"`
	// Coverage is how much of the country's total the published edges
	// account for, in percent, where the layer lets us know.
	CoveragePct float64 `json:"coverage_pct,omitempty"`
	Removed     int     `json:"removed_edges"`
	Note        string  `json:"note,omitempty"`
}

// Profile is the answer to /graph/{iso3}.
type Profile struct {
	Country  feed.Country   `json:"country"`
	Layers   []LayerProfile `json:"layers"`
	Excluded []string       `json:"excluded,omitempty"`
	Closed   []string       `json:"closed,omitempty"`
	Edges    int            `json:"edges"`
	Note     string         `json:"note"`
}

// Options steer the what-if.
type Options struct {
	// Exclude is a set of ISO3 codes: every edge touching one is removed.
	Exclude []string
	// Close is a set of "<source>:<route_id>" — single edges removed.
	Close []string
}

// spec is how one layer's route props map onto an Edge. Kept as data so a
// new relationship layer is one more entry, not one more function.
type spec struct {
	Source  string
	Label   string
	FromKey string // prop holding the FROM country name (or ISO3)
	ToKey   string
	Value   string // prop holding the magnitude
	Unit    string
	Share   string // prop holding share of FROM's total, in percent; "" if none
	Year    string
	// bandKey is the point prop this layer categorises on; band recomputes
	// it from the country's edges (outbound or inbound per `bandOn`).
	bandKey string
	bandOn  string // "out" | "in"
	band    func(edges []Edge) string
	// Which end the country's own summary point sits on: shares are of the
	// FROM total for trade/arms/migrants, so an edge's share is meaningful
	// when grouped by FROM.
}

// specs is the registry. Source names match Name() in internal/feed. Every
// relationship route carries `from` and `to` as ISO3 by contract (see the
// plan and each source's header); the value/share keys are per source.
var specs = []spec{
	{
		Source: "trade_partners", Label: "Trade partners",
		FromKey: "from", ToKey: "to", Value: "usd", Unit: "USD", Share: "share_pct", Year: "year",
		bandKey: "concentration_band", bandOn: "out",
		band: func(e []Edge) string {
			top := topShare(e, func(x Edge) bool { return prop(x, "direction") != "import" })
			switch {
			case top >= 50:
				return "captive"
			case top >= 30:
				return "concentrated"
			}
			return "diversified"
		},
	},
	{
		Source: "arms_transfers", Label: "Arms transfers",
		FromKey: "from", ToKey: "to", Value: "tiv_musd", Unit: "TIV m", Share: "share_of_recipient_imports", Year: "years",
		bandKey: "dependence_band", bandOn: "in",
		band: func(e []Edge) string {
			shares := sortedShares(e)
			switch {
			case len(shares) > 0 && shares[0] >= 70:
				return "single"
			case len(shares) > 1 && shares[0]+shares[1] >= 90:
				return "dual"
			case len(shares) == 0:
				return "none"
			}
			return "diversified"
		},
	},
	{
		Source: "china_projects", Label: "Chinese overseas projects",
		FromKey: "from", ToKey: "to", Value: "amount_usd", Unit: "USD", Year: "year",
		bandKey: "status", bandOn: "in",
		band: func(e []Edge) string {
			n := 0
			for _, x := range e {
				if !x.Removed {
					n++
				}
			}
			switch {
			case n == 0:
				return "none"
			case n >= 20:
				return "major"
			case n >= 5:
				return "several"
			}
			return "few"
		},
	},
	{
		Source: "alliances", Label: "Military alliances",
		FromKey: "from", ToKey: "to", Year: "year",
		bandKey: "alliance_band", bandOn: "out",
		band: func(e []Edge) string {
			n := 0
			for _, x := range e {
				if !x.Removed && (prop(x, "defense") == "true" || prop(x, "alliance_type") == "defense") {
					n++
				}
			}
			switch {
			case n >= 4:
				return "networked"
			case n >= 1:
				return "few"
			}
			return "isolated"
		},
	},
	{
		Source: "migrant_stock", Label: "Migrant corridors",
		FromKey: "from", ToKey: "to", Value: "stock", Unit: "people", Share: "share_of_destination_immigrants_pct", Year: "year",
		bandKey: "migration_role", bandOn: "in",
		band: func(e []Edge) string {
			in, out := 0.0, 0.0
			for _, x := range e {
				if x.Removed {
					continue
				}
				if prop(x, "_side") == "in" {
					in += x.Value
				} else {
					out += x.Value
				}
			}
			switch {
			case in >= 1e6 && out >= 1e6:
				return "corridor"
			case in >= 1e6:
				return "destination"
			case out >= 1e6:
				return "origin"
			}
			return "minor"
		},
	},
	{
		Source: "donor_projects", Label: "Foreign development finance (OECD CRS)",
		FromKey: "from", ToKey: "to", Value: "amount_usd", Unit: "USD", Year: "year",
		bandKey: "status", bandOn: "in",
		band: func(e []Edge) string {
			// Same presence-count shape as china_projects, so the two read
			// alike: how many live donors, not one figure that hides them.
			n := 0
			for _, x := range e {
				if !x.Removed {
					n++
				}
			}
			switch {
			case n == 0:
				return "none"
			case n >= 5:
				return "major"
			case n >= 2:
				return "several"
			}
			return "few"
		},
	},
	{
		Source: "conflict_dyads", Label: "Conflict dyads (UCDP)",
		FromKey: "from", ToKey: "to", Value: "intensity", Unit: "intensity", Year: "year",
		bandKey: "conflict_band", bandOn: "in",
		band: func(e []Edge) string {
			// Undirected in the source data (side_a/side_b, not a payer and
			// a payee), so both sides of the dyad count — mirrors
			// migrant_stock's combined-sides shape rather than picking one.
			war, active := false, false
			for _, x := range e {
				if x.Removed {
					continue
				}
				if x.Value >= 2 {
					war = true
				}
				if prop(x, "active") == "true" {
					active = true
				}
			}
			switch {
			case war:
				return "war"
			case active:
				return "active"
			}
			return "historical"
		},
	},
	{
		Source: "diplomatic_missions", Label: "Diplomatic missions (Lowy)",
		FromKey: "from", ToKey: "to", Year: "",
		bandKey: "reach_band", bandOn: "out",
		band: func(e []Edge) string {
			n := 0
			for _, x := range e {
				if !x.Removed {
					n++
				}
			}
			switch {
			case n >= 150:
				return "global"
			case n >= 50:
				return "regional"
			}
			return "limited"
		},
	},
	{
		Source: "fdi_positions", Label: "FDI positions (IMF DIP)",
		FromKey: "from", ToKey: "to", Value: "usd", Unit: "USD", Share: "share_pct", Year: "year",
		bandKey: "dependence_band", bandOn: "in",
		band: func(e []Edge) string {
			top := topShare(e, func(x Edge) bool { return prop(x, "direction") != "outward" })
			switch {
			case top >= 50:
				return "captive"
			case top >= 30:
				return "concentrated"
			}
			return "diversified"
		},
	},
	{
		Source: "remittance_corridors", Label: "Remittance corridors (World Bank)",
		FromKey: "from", ToKey: "to", Value: "usd_millions", Unit: "USD m", Year: "year",
		bandKey: "dependence_band", bandOn: "in",
		band: func(e []Edge) string {
			total, top := 0.0, 0.0
			for _, x := range e {
				if x.Removed {
					continue
				}
				total += x.Value
				if x.Value > top {
					top = x.Value
				}
			}
			if total == 0 {
				return "diversified"
			}
			switch pct := top / total * 100; {
			case pct >= 50:
				return "captive"
			case pct >= 30:
				return "concentrated"
			}
			return "diversified"
		},
	},
	{
		Source: "un_votes", Label: "UN vote alignment",
		FromKey: "from", ToKey: "to", Value: "agreement_pct", Unit: "%", Year: "year",
		bandKey: "bloc_alignment", bandOn: "out",
		band: func(e []Edge) string {
			top := 0.0
			for _, x := range e {
				if !x.Removed && x.Value > top {
					top = x.Value
				}
			}
			if top >= 90 {
				return "aligned"
			}
			return "independent"
		},
	},
	// The four infrastructure layers below are relations too — a country's
	// energy links and shipping lanes are as much "who is it tied to" as a
	// trade or aid arc is. They carry from/to like every other layer here;
	// none needed a band function to be worth a card in the profile, so
	// none has one — an absent Band is not an error, graph.go's own
	// LayerProfile leaves it blank and the frontend renders the edge list
	// with no "before/after" chip.
	{
		Source: "gas_pipelines", Label: "Gas pipelines",
		FromKey: "from", ToKey: "to", Value: "capacity_mcm_per_day", Unit: "million m³/day",
	},
	{
		Source: "grid_interconnectors", Label: "Electricity interconnectors",
		FromKey: "from", ToKey: "to", Value: "capacity_mw", Unit: "MW",
	},
	{
		Source: "shipping_lanes", Label: "Shipping lanes",
		FromKey: "from", ToKey: "to", Value: "trade_usd", Unit: "USD",
	},
	{
		Source: "trade_by_mode", Label: "Air trade (US Census)",
		FromKey: "from", ToKey: "to", Value: "air_value_usd", Unit: "USD",
	},
}

// Sources lists the layers a profile draws on, for the frontend to turn on.
func Sources() []string {
	out := make([]string, 0, len(specs))
	for _, s := range specs {
		out = append(out, s.Source)
	}
	return out
}

// Build assembles the profile for one country from the store's routes.
// Build's own scan is the expensive part: every one of the ~15 relationship
// sources is walked in full (st.Routes(s.Source), every route) regardless of
// which country was asked for, because nothing indexes routes by country —
// a request for a small, rarely-touched country pays the same scan cost as
// one for China. For a hub country whose result set is itself thousands of
// edges (China lends to nearly everyone in china_projects), that scan plus
// renormalising and sorting that many edges measured 350-500ms locally —
// clearly perceptible as lag in a click-driven demo, since every click did
// this from scratch. A short TTL cache turns every click on a country
// already seen recently (extremely likely in a demo, or just normal
// back-and-forth browsing) into a map lookup instead of a full rebuild,
// without touching the scan itself.
const buildCacheTTL = 45 * time.Second

type buildCacheEntry struct {
	profile *Profile
	at      time.Time
}

var (
	buildCacheMu sync.Mutex
	buildCache   = map[string]buildCacheEntry{}
)

func buildCacheKey(iso3 string, opt Options) string {
	return iso3 + "|" + strings.Join(opt.Exclude, ",") + "|" + strings.Join(opt.Close, ",")
}

func Build(st *store.Store, countries *feed.CountryTable, iso3 string, opt Options) (*Profile, error) {
	c, ok := countries.ByISO3(iso3)
	if !ok {
		if c, ok = countries.Resolve(iso3); !ok {
			return nil, fmt.Errorf("unknown country %q", iso3)
		}
	}
	// Keyed on the RESOLVED iso3, not the raw input: "Germany", "DE" and
	// "DEU" all resolved above to the same country and must share one
	// cache entry, or the cache would never hit for anything but the exact
	// spelling first requested.
	key := buildCacheKey(c.ISO3, opt)
	buildCacheMu.Lock()
	if e, ok := buildCache[key]; ok && time.Since(e.at) < buildCacheTTL {
		buildCacheMu.Unlock()
		return e.profile, nil
	}
	buildCacheMu.Unlock()

	p, err := buildProfile(st, countries, c, opt)
	if err != nil {
		return nil, err
	}
	buildCacheMu.Lock()
	buildCache[key] = buildCacheEntry{profile: p, at: time.Now()}
	// Crude eviction rather than per-entry LRU: this cache holds a handful
	// of countries actually clicked in one sitting, never the full ~190 —
	// 500 is already generous headroom before it is worth the bookkeeping
	// a real LRU costs.
	if len(buildCache) > 500 {
		buildCache = map[string]buildCacheEntry{key: buildCache[key]}
	}
	buildCacheMu.Unlock()
	return p, nil
}

// The biggest response payload any current consumer needs: profile.ts's
// panel shows 12 per side, its map filter keeps 30 per layer total. 50
// per side is generous headroom above both without coming near the
// thousands a hub country's own layer can otherwise hold.
const maxEdgesPerSide = 50

func buildProfile(st *store.Store, countries *feed.CountryTable, c feed.Country, opt Options) (*Profile, error) {
	excluded := map[string]bool{}
	for _, e := range opt.Exclude {
		if x, ok := countries.Resolve(e); ok {
			excluded[x.ISO3] = true
		}
	}
	closed := map[string]bool{}
	for _, cl := range opt.Close {
		closed[cl] = true
	}

	p := &Profile{Country: c, Layers: []LayerProfile{}, Note: "First-order what-if: excluded edges are removed and shares re-normalised over the edges published; see coverage_pct."}
	for _, s := range specs {
		routes := st.Routes(s.Source)
		if len(routes) == 0 {
			continue
		}
		lp := LayerProfile{Source: s.Source, Label: s.Label, BandKey: s.bandKey, Outbound: []Edge{}, Inbound: []Edge{}}
		for _, r := range routes {
			e, ok := s.edge(r, countries)
			if !ok {
				continue
			}
			var other, side string
			switch c.ISO3 {
			case e.FromISO3:
				other, side = e.ToISO3, "out"
			case e.ToISO3:
				other, side = e.FromISO3, "in"
			default:
				continue
			}
			e.Props = withSide(e.Props, side)
			if excluded[other] || closed[s.Source+":"+e.RouteID] {
				e.Removed = true
				lp.Removed++
			}
			if side == "out" {
				lp.Outbound = append(lp.Outbound, e)
			} else {
				lp.Inbound = append(lp.Inbound, e)
			}
		}
		if len(lp.Outbound)+len(lp.Inbound) == 0 {
			continue
		}
		// The country's own point carries the band the source computed over
		// the full data; keep it for the reader alongside our recomputation.
		if snap, ok := st.Get(s.Source); ok {
			for _, pt := range snap.Points {
				if pointISO3(pt, countries) == c.ISO3 {
					lp.Summary = pt.Props
					break
				}
			}
		}
		// Shares are relative to the profiled country's own total on whichever
		// side it sits, so each side re-normalises independently.
		renormalise(lp.Outbound)
		renormalise(lp.Inbound)
		var edgesForBand []Edge
		switch {
		case s.Source == "migrant_stock":
			edgesForBand = append(append([]Edge{}, lp.Inbound...), lp.Outbound...)
		case s.bandOn == "in":
			edgesForBand = lp.Inbound
		default:
			edgesForBand = lp.Outbound
		}
		if s.band != nil {
			before := make([]Edge, len(edgesForBand))
			copy(before, edgesForBand)
			for i := range before {
				before[i].Removed = false
				before[i].ShareAfter = before[i].Share
			}
			lp.Band = s.band(before)
			lp.BandAfter = s.band(edgesForBand)
		}
		lp.CoveragePct = coverage(edgesForBand)
		sortEdges(lp.Outbound)
		sortEdges(lp.Inbound)
		// The TRUE total, before this trims the response itself. Band and
		// CoveragePct above are also already computed over the full set --
		// all three stay honest even though what gets sent below does not
		// hold every edge.
		p.Edges += len(lp.Outbound) + len(lp.Inbound)
		// What actually reached a browser was the real problem: China's own
		// china_projects outbound alone runs into the thousands (it is the
		// lender in nearly every one of them), and no consumer of this
		// response ever uses more than the biggest 12-30 of any layer
		// (profile.ts's panel and map caps) -- the rest was 4+ MB of JSON a
		// browser parsed and then discarded. sortEdges just put the biggest
		// first, so a slice keeps exactly the same top-N a client-side cap
		// would have kept, done once here instead of after the wire.
		if len(lp.Outbound) > maxEdgesPerSide {
			lp.Outbound = lp.Outbound[:maxEdgesPerSide]
		}
		if len(lp.Inbound) > maxEdgesPerSide {
			lp.Inbound = lp.Inbound[:maxEdgesPerSide]
		}
		p.Layers = append(p.Layers, lp)
	}
	for k := range excluded {
		p.Excluded = append(p.Excluded, k)
	}
	sort.Strings(p.Excluded)
	for k := range closed {
		p.Closed = append(p.Closed, k)
	}
	sort.Strings(p.Closed)
	return p, nil
}

// edge maps a route to an Edge under this spec, resolving both ends.
func (s spec) edge(r feed.Route, countries *feed.CountryTable) (Edge, bool) {
	from := prop2(r.Props, s.FromKey)
	to := prop2(r.Props, s.ToKey)
	if from == "" || to == "" {
		return Edge{}, false
	}
	fc, ok1 := countries.Resolve(from)
	tc, ok2 := countries.Resolve(to)
	if !ok1 || !ok2 {
		return Edge{}, false
	}
	e := Edge{
		Source: s.Source, RouteID: r.ID, Label: r.Label,
		From: fc.Name, FromISO3: fc.ISO3, To: tc.Name, ToISO3: tc.ISO3,
		Unit: s.Unit, Props: r.Props,
	}
	if s.Value != "" {
		e.Value = num(r.Props[s.Value])
	}
	if s.Share != "" {
		e.Share = num(r.Props[s.Share])
		e.ShareAfter = e.Share
	}
	if s.Year != "" {
		e.Year = prop2(r.Props, s.Year)
	}
	return e, true
}

// pointISO3 finds which country a layer's summary point belongs to. Sources
// name it differently; try the obvious keys, then the label.
func pointISO3(p feed.Point, countries *feed.CountryTable) string {
	for _, k := range []string{"iso3", "country_iso3", "reporter_iso3", "recipient_iso3", "country", "reporter", "recipient", "state", "name"} {
		if v := prop2(p.Props, k); v != "" {
			if c, ok := countries.Resolve(v); ok {
				return c.ISO3
			}
		}
	}
	if i := strings.Index(p.Label, " — "); i > 0 {
		if c, ok := countries.Resolve(p.Label[:i]); ok {
			return c.ISO3
		}
	}
	return ""
}

// renormalise recomputes ShareAfter over the edges that remain. Shares are
// of the same country's total, so removing X% leaves the rest to split
// 100-X, and each survivor's share grows by 1/(1-X/100).
func renormalise(edges []Edge) {
	removed := 0.0
	any := false
	for _, e := range edges {
		if e.Share > 0 {
			any = true
		}
		if e.Removed {
			removed += e.Share
		}
	}
	if !any {
		return
	}
	scale := 1.0
	if removed > 0 && removed < 100 {
		scale = 100 / (100 - removed)
	}
	for i := range edges {
		if edges[i].Removed {
			edges[i].ShareAfter = 0
			continue
		}
		edges[i].ShareAfter = math.Round(edges[i].Share*scale*10) / 10
	}
}

// coverage sums the published shares of ONE direction: a trade layer holds
// exports and imports side by side, and adding both would report 200%.
func coverage(edges []Edge) float64 {
	sum := 0.0
	for _, e := range edges {
		if d := prop(e, "direction"); d != "" && d != "export" {
			continue
		}
		sum += e.Share
	}
	if sum == 0 {
		return 0
	}
	return math.Min(100, math.Round(sum*10)/10)
}

func topShare(edges []Edge, keep func(Edge) bool) float64 {
	top := 0.0
	for _, e := range edges {
		if e.Removed || !keep(e) {
			continue
		}
		if e.ShareAfter > top {
			top = e.ShareAfter
		}
	}
	return top
}

func sortedShares(edges []Edge) []float64 {
	var out []float64
	for _, e := range edges {
		if !e.Removed && e.ShareAfter > 0 {
			out = append(out, e.ShareAfter)
		}
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(out)))
	return out
}

func sortEdges(edges []Edge) {
	sort.SliceStable(edges, func(i, j int) bool {
		if edges[i].Share != edges[j].Share {
			return edges[i].Share > edges[j].Share
		}
		return edges[i].Value > edges[j].Value
	})
}

func withSide(props map[string]any, side string) map[string]any {
	out := make(map[string]any, len(props)+1)
	for k, v := range props {
		out[k] = v
	}
	out["_side"] = side
	return out
}

func prop(e Edge, k string) string { return prop2(e.Props, k) }

func prop2(props map[string]any, k string) string {
	if props == nil {
		return ""
	}
	switch v := props[k].(type) {
	case string:
		return strings.TrimSpace(v)
	case bool:
		if v {
			return "true"
		}
		return "false"
	case float64:
		if v == math.Trunc(v) {
			return fmt.Sprintf("%d", int64(v))
		}
		return fmt.Sprintf("%g", v)
	case int:
		return fmt.Sprintf("%d", v)
	case int64:
		return fmt.Sprintf("%d", v)
	}
	return ""
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	case string:
		var f float64
		fmt.Sscanf(x, "%f", &f)
		return f
	}
	return 0
}
