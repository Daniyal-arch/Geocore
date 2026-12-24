// Package httpapi serves the store over HTTP, with auto-generated OpenAPI docs.
//
// WHY HUMA
// You asked for the FastAPI experience — interactive docs generated from the
// code, never hand-written and never stale. huma does exactly that: you declare
// input and output as Go structs, and it derives the OpenAPI 3.1 schema,
// request validation, and a docs UI from the type system.
//
// It sits ON TOP of chi rather than replacing it, so the router is still a plain
// http.Handler and the whole standard-library ecosystem still applies.
//
//	FastAPI                      huma
//	─────────────────────────    ───────────────────────────────
//	Pydantic BaseModel           a Go struct with tags
//	@app.get("/x")               huma.Register(api, huma.Operation{...})
//	/docs (Swagger UI)           /docs (Stoplight Elements)
//	/openapi.json                /openapi.json
//	automatic validation         automatic validation from struct tags
package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"golang.org/x/sync/singleflight"

	"geocore/internal/feed"
	"geocore/internal/graph"
	"geocore/internal/metrics"
	"geocore/internal/store"
)

// ---------------------------------------------------------------------------
// Response types. These ARE the API documentation — huma reads the struct tags
// and generates the schema, so the docs cannot drift from the implementation.
//
// `doc:` becomes the field description. `example:` populates the sample payload.
// ---------------------------------------------------------------------------

// FeedSummary describes one feed without its points.
type FeedSummary struct {
	Source    string    `json:"source"     doc:"Stable feed identifier"      example:"usgs_quakes"`
	Count     int       `json:"count"      doc:"Points in the last snapshot" example:"128"`
	UpdatedAt time.Time `json:"updated_at" doc:"When this feed last refreshed successfully"`
	Error     string    `json:"error,omitempty" doc:"Last poll error, if the most recent refresh failed. Points may still be present but stale."`
	// IntervalSeconds lets a client decide how often a feed is worth re-reading,
	// instead of every client guessing. A catalogue on a 24 h cycle and aircraft
	// on a 15 s cycle should obviously not be polled the same way, and only the
	// server knows which is which.
	IntervalSeconds int `json:"interval_seconds" doc:"How often this feed refreshes upstream. Clients should not re-fetch faster than this." example:"300"`
	// See store.Snapshot: a source answering 200 with nothing is the
	// failure mode that hides. Published so a client can say so.
	LastData   string `json:"last_data,omitempty" doc:"When this feed last returned any data"`
	EmptyPolls int    `json:"empty_polls,omitempty" doc:"Consecutive polls that returned nothing"`
	// Health is derived from the fields above and the cadence; see
	// store.HealthOf for the rules.
	Health  store.Health `json:"health" doc:"warming, ok, degraded, stale, quiet, down or on_demand" example:"ok"`
	Version uint64       `json:"version" doc:"Current version of the points; equals the ETag number and the SSE event id"`
}

type listFeedsOutput struct {
	Body struct {
		Feeds []FeedSummary `json:"feeds" doc:"Every registered feed"`
		Total int           `json:"total" doc:"Number of registered feeds"`
	}
}

type getFeedInput struct {
	// `path:` binds the URL parameter. huma validates and documents it.
	Source string `path:"source" doc:"Feed identifier from GET /feeds" example:"usgs_quakes"`
	// Browsers send this on their own when a response carried an ETag and
	// Cache-Control: no-cache.
	IfNoneMatch string `header:"If-None-Match" doc:"ETag of the copy the client holds; 304 if it is current"`
}

type getFeedOutput struct {
	Body store.Snapshot
}

type listOverlaysOutput struct {
	Body struct {
		Overlays []feed.Overlay `json:"overlays"`
		Total    int            `json:"total"`
	}
}

type getElementsInput struct {
	Source      string `path:"source" doc:"Feed identifier. Only sources that publish a model have elements — currently satellites." example:"satellites"`
	IfNoneMatch string `header:"If-None-Match" doc:"ETag of the copy the client holds; 304 if it is current"`
}

type getRoutesInput struct {
	Source      string `path:"source" doc:"Feed identifier. Only feeds with line geometry have routes — currently submarine_cables." example:"submarine_cables"`
	IfNoneMatch string `header:"If-None-Match" doc:"ETag of the copy the client holds; 304 if it is current"`
}

type getRoutesOutput struct {
	Body struct {
		Source string       `json:"source"`
		Count  int          `json:"count" doc:"Routes returned"`
		Routes []feed.Route `json:"routes"`
	}
}

type getTrailsInput struct {
	Source      string `path:"source" doc:"Feed identifier. Only moving feeds have trails — currently adsb_military and satellites." example:"adsb_military"`
	IfNoneMatch string `header:"If-None-Match" doc:"ETag of the copy the client holds; 304 if it is current"`
}

type boundariesInput struct {
	IfNoneMatch string `header:"If-None-Match" doc:"ETag of the copy the client holds; 304 if it is current"`
}

type getTrailsOutput struct {
	Body struct {
		Source string        `json:"source"`
		Count  int           `json:"count"  doc:"Objects with a usable path (2+ positions)"`
		Trails []store.Trail `json:"trails"`
	}
}

type searchInput struct {
	Q string `query:"q" doc:"Place name to look up" example:"Strait of Hormuz"`
}

type searchOutput struct {
	Body struct {
		Query   string       `json:"query"`
		Results []feed.Place `json:"results" doc:"Candidates, best first"`
	}
}

type graphInput struct {
	ISO3    string `path:"iso3" doc:"ISO 3166-1 alpha-3, alpha-2, or a country name" example:"KEN"`
	Exclude string `query:"exclude" doc:"Comma-separated countries to remove from every layer (what-if)" example:"CHN"`
	Close   string `query:"close" doc:"Comma-separated <source>:<route_id> edges to remove" example:"china_projects:aiddata-12345"`
}

type graphOutput struct {
	Body graph.Profile
}

type boundaryInput struct {
	ISO3 string `path:"iso3" doc:"ISO 3166-1 alpha-3" example:"KEN"`
}

type boundaryOutput struct {
	Body struct {
		ISO3  string         `json:"iso3"`
		Rings [][]feed.Coord `json:"rings" doc:"Closed rings, [lon,lat] pairs — outline only, not a fill"`
	}
}

type countriesOutput struct {
	Body struct {
		Countries []feed.Country `json:"countries" doc:"Every country the graph can resolve, with capital coordinates"`
	}
}

type allBoundariesOutput struct {
	Body struct {
		Countries []feed.CountryBoundary `json:"countries" doc:"Every loaded country's outline"`
	}
}

type graphSourcesOutput struct {
	Body struct {
		Sources []string `json:"sources" doc:"Relationship layers a profile draws on"`
	}
}

type healthOutput struct {
	Body struct {
		Status string `json:"status" example:"ok"`
		Feeds  int    `json:"feeds"  doc:"Feeds currently registered"`
	}
}

type readyOutput struct {
	Status int `json:"-"`
	Body   struct {
		Ready         bool                 `json:"ready"`
		Polled        int                  `json:"polled" doc:"Sources that have finished at least one poll"`
		Registered    int                  `json:"registered" doc:"Sources registered"`
		UptimeSeconds int                  `json:"uptime_seconds"`
		Health        map[store.Health]int `json:"health" doc:"Sources per health state"`
	}
}

type bboxInput struct {
	Source string  `path:"source"  doc:"Feed identifier"`
	MinLon float64 `query:"min_lon" doc:"Western edge"  example:"-10"`
	MinLat float64 `query:"min_lat" doc:"Southern edge" example:"35"`
	MaxLon float64 `query:"max_lon" doc:"Eastern edge"  example:"30"`
	MaxLat float64 `query:"max_lat" doc:"Northern edge" example:"60"`
}

// ---------------------------------------------------------------------------

// Deps is everything the API reads. Passed in, never looked up: the API
// layer knows nothing about the source registry or how the store is filled.
type Deps struct {
	Store *store.Store
	// Intervals maps a source to its poll cadence, so the API can tell
	// clients how often a feed is worth re-reading.
	Intervals map[string]time.Duration
	// BboxLive holds sources that answer a REGION live rather than being
	// filtered from the store (traffic, currently).
	BboxLive map[string]feed.BboxFetcher
	Places   *feed.PlaceSearch
	// MaxStreams bounds concurrent /events streams (default 1000).
	MaxStreams int

	// Metrics, when set, instruments every route and serves /metrics.
	Metrics *metrics.Metrics
	// Registered is the number of registered sources (for /readyz).
	Registered int
	// StartedAt is when the process started (for /readyz).
	StartedAt time.Time
	// UpstreamPerMinute limits requests per client IP to the endpoints that
	// call upstream (/search, live bbox). Default 30, burst 10.
	UpstreamPerMinute int
	// LiveTTL is how long a live bbox answer is reused (default 30 s).
	LiveTTL time.Duration
	// ReadyCheck, when set, must also pass for /readyz to report ready
	// (an API replica: its first sync from Redis has completed).
	ReadyCheck func() bool
}

// readiness: ready once half the sources have reported, or after warm-up
// regardless, so one dead upstream can never keep a replica out of rotation.
const (
	readyFraction  = 0.5
	readyWarmupMax = 3 * time.Minute
)

// New builds the API, with docs at /docs.
func New(d Deps) http.Handler {
	s := d.Store
	intervals := d.Intervals
	bboxLive := d.BboxLive
	places := d.Places

	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	if d.Metrics != nil {
		r.Use(d.Metrics.Middleware)
	}
	r.Use(middleware.Recoverer) // a panic becomes a 500, not a dead process
	r.Use(cors)

	// The change stream lives OUTSIDE the request timeout and the compressor:
	// it is meant to stay open, and a compressor would buffer its events.
	events := newEventsHandler(s, d.MaxStreams)
	r.Method(http.MethodGet, "/events", events)

	cache := newEncodeCache()
	limiter := newIPLimiter(d.UpstreamPerMinute, 10)
	liveTTL := d.LiveTTL
	if liveTTL <= 0 {
		liveTTL = 30 * time.Second
	}
	live := newLiveCache(liveTTL)
	var searches singleflight.Group
	started := d.StartedAt
	if started.IsZero() {
		started = time.Now()
	}

	if d.Metrics != nil {
		r.Method(http.MethodGet, "/metrics", d.Metrics.Handler())
		d.Metrics.WatchStore(s, intervals)
		d.Metrics.GaugeFunc("event_streams", "Open /events streams.",
			func() float64 { return float64(events.Clients()) })
		d.Metrics.CounterFunc("encode_cache_hits_total", "Responses served from an already-encoded body.",
			func() float64 { h, _ := cache.stats(); return float64(h) })
		d.Metrics.CounterFunc("encode_cache_misses_total", "Bodies encoded (once per version).",
			func() float64 { _, m := cache.stats(); return float64(m) })
	}

	var api huma.API
	r.Group(func(g chi.Router) {
		g.Use(middleware.Timeout(15 * time.Second))
		// Compresses the typed JSON responses. Bodies that are already
		// gzipped by the encode cache set Content-Encoding first, and the
		// compressor leaves those alone.
		g.Use(middleware.Compress(5, "application/json"))

		cfg := huma.DefaultConfig("geocore", "0.2.0")
		cfg.Info.Description = "Real-time geospatial feed service. Background pollers " +
			"keep an in-memory store fresh; these endpoints read that store and never " +
			"call upstream on your request (except /search and live bbox sources). " +
			"Feed bodies carry an ETag and answer If-None-Match with 304. " +
			"GET /events is a Server-Sent Events stream of changes: one `sync` event " +
			"with the current version of every part, then a `change` event " +
			"{source, kind, version, count} whenever a part changes."
		// Stoplight Elements is huma's default docs UI, served at /docs.
		cfg.DocsPath = "/docs"
		api = humachi.New(g, cfg)
	})

	// jsonDoc documents a hand-written (cached) response in the OpenAPI
	// schema, so moving a handler to the encode cache keeps its docs.
	jsonDoc := func(desc, name string, body any) map[string]*huma.Response {
		// Named explicitly: several bodies are anonymous structs, and the
		// registry would otherwise give them all the same name.
		schema := api.OpenAPI().Components.Schemas.Schema(reflect.TypeOf(body), true, name)
		return map[string]*huma.Response{
			"200": {Description: desc, Content: map[string]*huma.MediaType{
				"application/json": {Schema: schema},
			}},
			"304": {Description: "The copy named in If-None-Match is current"},
			"404": {Description: "Unknown feed"},
		}
	}

	// -- health --------------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "health",
		Method:      http.MethodGet,
		Path:        "/health",
		Summary:     "Liveness check",
		Description: "Reports whether the process is up. Deliberately does NOT " +
			"report upstream health — conflating the two makes deploys flap.",
		Tags: []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*healthOutput, error) {
		out := &healthOutput{}
		out.Body.Status = "ok"
		out.Body.Feeds = len(s.All())
		return out, nil
	})

	// -- readiness -----------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "ready",
		Method:      http.MethodGet,
		Path:        "/readyz",
		Summary:     "Readiness check",
		Description: "200 once enough sources have reported to serve a useful " +
			"globe (half of them, or after a three-minute warm-up whatever " +
			"happened), 503 before. A load balancer routes to a replica only " +
			"when it is ready; /health says only that the process is alive.",
		Tags: []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*readyOutput, error) {
		now := time.Now()
		out := &readyOutput{}
		out.Body.Health = map[store.Health]int{}
		for src, snap := range s.All() {
			if !snap.UpdatedAt.IsZero() || snap.Err != "" {
				out.Body.Polled++
			}
			out.Body.Health[store.HealthOf(snap, intervals[src], now)]++
		}
		snaps := s.All()
		for src, iv := range intervals {
			if _, ok := snaps[src]; !ok {
				out.Body.Health[store.HealthOf(store.Snapshot{}, iv, now)]++
			}
		}
		out.Body.Registered = d.Registered
		if out.Body.Registered == 0 {
			out.Body.Registered = len(intervals)
		}
		uptime := now.Sub(started)
		out.Body.UptimeSeconds = int(uptime.Seconds())
		out.Body.Ready = uptime >= readyWarmupMax ||
			float64(out.Body.Polled) >= readyFraction*float64(out.Body.Registered)
		if d.ReadyCheck != nil && !d.ReadyCheck() {
			out.Body.Ready = false
		}
		out.Status = http.StatusOK
		if !out.Body.Ready {
			out.Status = http.StatusServiceUnavailable
		}
		return out, nil
	})

	// -- list feeds ----------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "list-feeds",
		Method:      http.MethodGet,
		Path:        "/feeds",
		Summary:     "List all feeds",
		Description: "Counts and freshness for every feed, without the points, " +
			"so a client can decide what to load.",
		Tags: []string{"Feeds"},
	}, func(ctx context.Context, _ *struct{}) (*listFeedsOutput, error) {
		all := s.All()
		out := &listFeedsOutput{}
		out.Body.Feeds = make([]FeedSummary, 0, len(all))
		for _, snap := range all {
			out.Body.Feeds = append(out.Body.Feeds, FeedSummary{
				Source:          snap.Source,
				Count:           snap.Count,
				UpdatedAt:       snap.UpdatedAt,
				Error:           snap.Err,
				IntervalSeconds: int(intervals[snap.Source].Seconds()),
				LastData:        nonZeroTime(snap.LastData),
				EmptyPolls:      snap.EmptyPolls,
				Health:          store.HealthOf(snap, intervals[snap.Source], time.Now()),
				Version:         snap.Version,
			})
		}
		out.Body.Total = len(out.Body.Feeds)
		return out, nil
	})

	// -- place search --------------------------------------------------------
	//
	// THE ONE ENDPOINT THAT DOES CALL UPSTREAM ON YOUR REQUEST, and the API
	// description above says the opposite for everything else. That is
	// deliberate rather than an oversight: a search cannot be answered from a
	// store of things that are happening, because the whole point is to ask
	// about somewhere nothing is happening. It is cached and it waits in the
	// same one-request-per-second queue as every other Nominatim caller here,
	// so a burst of searches slows down rather than piling up on the gazetteer.
	huma.Register(api, huma.Operation{
		OperationID: "search-places",
		Method:      http.MethodGet,
		Path:        "/search",
		Summary:     "Find a place by name",
		Description: "Resolves a name to coordinates and a bounding box, for " +
			"flying the camera somewhere. Backed by Nominatim, rate-limited " +
			"and cached on disk. Limited per client IP (429 with Retry-After).",
		Tags:        []string{"System"},
		Middlewares: huma.Middlewares{limitMiddleware(api, limiter, nil)},
	}, func(ctx context.Context, in *searchInput) (*searchOutput, error) {
		out := &searchOutput{}
		out.Body.Query = in.Q
		out.Body.Results = []feed.Place{}
		if places == nil || strings.TrimSpace(in.Q) == "" {
			return out, nil
		}
		// A search waits behind the shared rate limit, so it needs longer than
		// the router's own 15 s if several arrive together.
		// Identical searches in flight share one lookup. Detached from this
		// caller's cancellation, because other callers share the result.
		v, err, _ := searches.Do(normaliseQuery(in.Q), func() (any, error) {
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
			defer cancel()
			return places.Lookup(lctx, in.Q)
		})
		found, _ := v.([]feed.Place)
		if err != nil {
			// A gazetteer that is down is not a broken request. Answer with
			// nothing and let the client say so.
			return out, nil
		}
		out.Body.Results = found
		return out, nil
	})

	// -- country graph -------------------------------------------------------
	//
	// The relationship layers publish arcs so the map can draw them; this
	// reads the same arcs back per country and recomputes each layer's
	// dependency band with a partner removed. See internal/graph for what
	// the what-if does and does not claim.
	huma.Register(api, huma.Operation{
		OperationID: "graph-sources",
		Method:      http.MethodGet,
		Path:        "/graph",
		Summary:     "Relationship layers",
		Description: "The sources a country profile is built from.",
		Tags:        []string{"Graph"},
	}, func(ctx context.Context, _ *struct{}) (*graphSourcesOutput, error) {
		out := &graphSourcesOutput{}
		out.Body.Sources = graph.Sources()
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "list-countries",
		Method:      http.MethodGet,
		Path:        "/countries",
		Summary:     "Country table",
		Description: "ISO3, name and capital for every country a profile can be " +
			"built for. Small and static; the client keeps it for search.",
		Tags: []string{"Graph"},
	}, func(ctx context.Context, _ *struct{}) (*countriesOutput, error) {
		out := &countriesOutput{}
		out.Body.Countries = feed.SharedCountries(nil).All()
		sort.Slice(out.Body.Countries, func(i, j int) bool {
			return out.Body.Countries[i].Name < out.Body.Countries[j].Name
		})
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "country-boundaries",
		Method:      http.MethodGet,
		Path:        "/countries/boundaries",
		Summary:     "Every country outline",
		Description: "Simplified boundary rings (Natural Earth 1:110m) for " +
			"every loaded country in one response — a political basemap layer, " +
			"and enough to resolve a map click to a country client-side " +
			"without a request per click.",
		Tags:      []string{"Graph"},
		Responses: jsonDoc("Every loaded country outline", "CountryBoundaries", allBoundariesOutput{}.Body),
	}, func(ctx context.Context, in *boundariesInput) (*huma.StreamResponse, error) {
		// The table loads once, in the background. Its size is its version:
		// it changes exactly once, from partial to complete.
		all := feed.SharedBoundaries(nil).All()
		version := uint64(len(all))
		if nm := notModified(in.IfNoneMatch, "boundaries", version); nm != nil {
			return nm, nil
		}
		e, err := cache.get("boundaries", version, func() (any, uint64, error) {
			out := allBoundariesOutput{}
			out.Body.Countries = all
			return out.Body, version, nil
		})
		if err != nil {
			return nil, huma.Error500InternalServerError("encode: " + err.Error())
		}
		return encodedResponse(e), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "country-boundary",
		Method:      http.MethodGet,
		Path:        "/countries/{iso3}/boundary",
		Summary:     "Country outline",
		Description: "Simplified boundary rings for one country (Natural " +
			"Earth 1:110m) — for highlighting the country a profile is open " +
			"on, not for area analysis.",
		Tags: []string{"Graph"},
	}, func(ctx context.Context, in *boundaryInput) (*boundaryOutput, error) {
		cb, ok := feed.SharedBoundaries(nil).ByISO3(strings.ToUpper(in.ISO3))
		if !ok {
			return nil, huma.Error404NotFound("no boundary for " + in.ISO3)
		}
		out := &boundaryOutput{}
		out.Body.ISO3 = cb.ISO3
		out.Body.Rings = cb.Rings
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "graph-country",
		Method:      http.MethodGet,
		Path:        "/graph/{iso3}",
		Summary:     "One country's relationships",
		Description: "Every arc touching the country across the relationship " +
			"layers, grouped by layer, with the country's dependency band " +
			"before and after any exclusions. `exclude` removes a partner " +
			"country from every layer; `close` removes single edges.",
		Tags: []string{"Graph"},
	}, func(ctx context.Context, in *graphInput) (*graphOutput, error) {
		opt := graph.Options{Exclude: splitList(in.Exclude), Close: splitList(in.Close)}
		p, err := graph.Build(s, feed.SharedCountries(nil), in.ISO3, opt)
		if err != nil {
			return nil, huma.Error404NotFound(err.Error())
		}
		return &graphOutput{Body: *p}, nil
	})

	// -- overlays ------------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "list-overlays",
		Method:      http.MethodGet,
		Path:        "/overlays",
		Summary:     "Raster tile layers",
		Description: "Layers that are imagery rather than features. Deforestation " +
			"alerts cover the whole planet at 10 m resolution — as points that is " +
			"tens of millions of records a day, but it is already tiled by the " +
			"publisher, so what is carried here is the ADDRESS of the data, not " +
			"the data. Each entry is a {z}/{x}/{y} template the client hands " +
			"directly to its imagery layer; nothing is proxied or stored.",
		Tags: []string{"Catalogue"},
	}, func(ctx context.Context, _ *struct{}) (*listOverlaysOutput, error) {
		// The geopolitical rasters live in their own file so the base catalogue
		// stays readable; the API answers with both as one list.
		ov := append(feed.Overlays(), feed.GeopoliticalOverlays()...)
		out := &listOverlaysOutput{}
		out.Body.Overlays = ov
		out.Body.Total = len(ov)
		return out, nil
	})

	// -- elements ------------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "get-elements",
		Method:      http.MethodGet,
		Path:        "/feeds/{source}/elements",
		Summary:     "The model behind a feed, instead of its positions",
		Description: "Some feeds are better described by a rule than by an " +
			"answer. Satellites publish orbital elements: 12,000 orbits that " +
			"change every few hours, from which a client computes positions " +
			"locally at any rate it likes. Fetching positions instead means " +
			"3.2 MB every ten seconds, because everything has moved. Feeds with " +
			"no model return 404.",
		Tags:      []string{"Feeds"},
		Responses: jsonDoc("The published model (shape depends on the feed)", "FeedElements", json.RawMessage{}),
	}, func(ctx context.Context, in *getElementsInput) (*huma.StreamResponse, error) {
		key := "elements:" + in.Source
		version, ok := s.Version(in.Source, store.KindElements)
		if !ok {
			return nil, huma.Error404NotFound("no model published for feed: " + in.Source)
		}
		if nm := notModified(in.IfNoneMatch, key, version); nm != nil {
			return nm, nil
		}
		e, err := cache.get(key, version, func() (any, uint64, error) {
			v, _ := s.Version(in.Source, store.KindElements)
			return s.Elements(in.Source), v, nil
		})
		if err != nil {
			return nil, huma.Error500InternalServerError("encode: " + err.Error())
		}
		return encodedResponse(e), nil
	})

	// -- routes --------------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "get-routes",
		Method:      http.MethodGet,
		Path:        "/feeds/{source}/routes",
		Summary:     "Line geometry for a feed",
		Description: "Routes are things whose SHAPE is the information — a " +
			"submarine cable, a border, a shipping lane — which a point cannot " +
			"carry. Each route holds a list of separate segments rather than one " +
			"path: a cable crossing the antimeridian arrives pre-split, and " +
			"joining the pieces would draw a line back across the planet. " +
			"Feeds with no line geometry return an empty list.",
		Tags:      []string{"Feeds"},
		Responses: jsonDoc("Line geometry", "FeedRoutes", getRoutesOutput{}.Body),
	}, func(ctx context.Context, in *getRoutesInput) (*huma.StreamResponse, error) {
		if _, ok := s.Version(in.Source, store.KindPoints); !ok {
			return nil, huma.Error404NotFound("unknown feed: " + in.Source)
		}
		// A feed without line geometry has version 0: an empty list that is
		// encoded once and then answered with 304.
		key := "routes:" + in.Source
		version, _ := s.Version(in.Source, store.KindRoutes)
		if nm := notModified(in.IfNoneMatch, key, version); nm != nil {
			return nm, nil
		}
		e, err := cache.get(key, version, func() (any, uint64, error) {
			v, _ := s.Version(in.Source, store.KindRoutes)
			out := getRoutesOutput{}
			out.Body.Source = in.Source
			out.Body.Routes = s.Routes(in.Source)
			if out.Body.Routes == nil {
				out.Body.Routes = []feed.Route{}
			}
			out.Body.Count = len(out.Body.Routes)
			return out.Body, v, nil
		})
		if err != nil {
			return nil, huma.Error500InternalServerError("encode: " + err.Error())
		}
		return encodedResponse(e), nil
	})

	// -- trails --------------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "get-trails",
		Method:      http.MethodGet,
		Path:        "/feeds/{source}/trails",
		Summary:     "Recent movement paths",
		Description: "Position history for objects that move, built up from " +
			"successive polls and held in memory only. Up to 40 positions per " +
			"object, 600 objects per feed, dropped after 15 minutes of silence. " +
			"Nothing is persisted — a restart clears all history. Feeds whose " +
			"objects do not move (earthquakes, launch pads) return an empty list.",
		Tags:      []string{"Feeds"},
		Responses: jsonDoc("Recent paths", "FeedTrails", getTrailsOutput{}.Body),
	}, func(ctx context.Context, in *getTrailsInput) (*huma.StreamResponse, error) {
		// Trails change only when the points do (they are appended in Set),
		// so they share the points version.
		version, ok := s.Version(in.Source, store.KindPoints)
		if !ok {
			return nil, huma.Error404NotFound("unknown feed: " + in.Source)
		}
		key := "trails:" + in.Source
		if nm := notModified(in.IfNoneMatch, key, version); nm != nil {
			return nm, nil
		}
		e, err := cache.get(key, version, func() (any, uint64, error) {
			v, _ := s.Version(in.Source, store.KindPoints)
			out := getTrailsOutput{}
			out.Body.Source = in.Source
			out.Body.Trails = s.Trails(in.Source)
			if out.Body.Trails == nil {
				out.Body.Trails = []store.Trail{}
			}
			out.Body.Count = len(out.Body.Trails)
			return out.Body, v, nil
		})
		if err != nil {
			return nil, huma.Error500InternalServerError("encode: " + err.Error())
		}
		return encodedResponse(e), nil
	})

	// -- one feed ------------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "get-feed",
		Method:      http.MethodGet,
		Path:        "/feeds/{source}",
		Summary:     "Get one feed's points",
		Description: "Latest snapshot. If `error` is set the points may be stale — " +
			"a failed poll keeps the last good data rather than blanking the map. " +
			"Encoded once per version; send If-None-Match to get 304 when unchanged.",
		Tags:      []string{"Feeds"},
		Responses: jsonDoc("Latest snapshot", "Snapshot", store.Snapshot{}),
	}, func(ctx context.Context, in *getFeedInput) (*huma.StreamResponse, error) {
		// The version answers the cheap question first: is the client's copy
		// current? Only on a miss are points read and encoded, once per version.
		version, ok := s.Version(in.Source, store.KindPoints)
		if !ok {
			// huma turns this into a documented 404 with a proper problem body.
			return nil, huma.Error404NotFound("unknown feed: " + in.Source)
		}
		key := "points:" + in.Source
		if nm := notModified(in.IfNoneMatch, key, version); nm != nil {
			return nm, nil
		}
		e, err := cache.get(key, version, func() (any, uint64, error) {
			snap, _ := s.Get(in.Source)
			if snap.Points == nil {
				snap.Points = []feed.Point{}
			}
			return snap, snap.Version, nil
		})
		if err != nil {
			return nil, huma.Error500InternalServerError("encode: " + err.Error())
		}
		return encodedResponse(e), nil
	})

	// -- bbox filter ---------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "get-feed-bbox",
		Method:      http.MethodGet,
		Path:        "/feeds/{source}/bbox",
		Summary:     "Get one feed's points inside a bounding box",
		Description: "Server-side filter so a client rendering one region does not " +
			"download the globe. Filtering happens in memory; it costs microseconds. " +
			"Live region sources (traffic) are asked upstream: those requests are " +
			"coalesced, reused for a short TTL and limited per client IP.",
		Tags: []string{"Feeds"},
		Middlewares: huma.Middlewares{limitMiddleware(api, limiter, func(hctx huma.Context) bool {
			_, isLive := bboxLive[hctx.Param("source")]
			return isLive
		})},
	}, func(ctx context.Context, in *bboxInput) (*getFeedOutput, error) {
		if in.MinLat >= in.MaxLat || in.MinLon >= in.MaxLon {
			return nil, huma.Error422UnprocessableEntity(
				"min_lat must be < max_lat and min_lon < max_lon")
		}

		// A live region source is asked directly. It holds nothing in the store
		// because there is nothing sensible to hold: the answer only exists once
		// somebody names a place.
		if src, ok := bboxLive[in.Source]; ok {
			pts, err := live.fetch(ctx, in.Source, src, in.MinLon, in.MinLat, in.MaxLon, in.MaxLat)
			if err != nil {
				return nil, huma.Error502BadGateway("upstream: " + err.Error())
			}
			out := &getFeedOutput{}
			out.Body.Source = in.Source
			out.Body.Points = pts
			out.Body.Count = len(pts)
			out.Body.UpdatedAt = time.Now().UTC()
			return out, nil
		}

		snap, ok := s.Get(in.Source)
		if !ok {
			return nil, huma.Error404NotFound("unknown feed: " + in.Source)
		}

		kept := make([]feed.Point, 0, len(snap.Points))
		for _, p := range snap.Points {
			if p.Lat >= in.MinLat && p.Lat <= in.MaxLat &&
				p.Lon >= in.MinLon && p.Lon <= in.MaxLon {
				kept = append(kept, p)
			}
		}
		snap.Points = kept
		snap.Count = len(kept)
		return &getFeedOutput{Body: snap}, nil
	})

	_ = events // exposed for metrics in a later step
	return r
}

// cors allows a browser on any origin to call this API.
//
// "*" is correct while everything served is public and unauthenticated. Add an
// explicit allowlist the moment auth or cookies appear — browsers reject "*"
// combined with credentials anyway.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// nonZeroTime formats a time, or returns "" for the zero value — so a feed
// that has never had data omits the field rather than reporting year 1.
func nonZeroTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// splitList turns a comma-separated query value into trimmed, non-empty parts.
func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
