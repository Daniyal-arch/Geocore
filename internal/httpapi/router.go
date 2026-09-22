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
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"geocore/internal/feed"
	"geocore/internal/graph"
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
	Source string `path:"source" doc:"Feed identifier. Only sources that publish a model have elements — currently satellites." example:"satellites"`
}

type getRoutesInput struct {
	Source string `path:"source" doc:"Feed identifier. Only feeds with line geometry have routes — currently submarine_cables." example:"submarine_cables"`
}

type getRoutesOutput struct {
	Body struct {
		Source string       `json:"source"`
		Count  int          `json:"count" doc:"Routes returned"`
		Routes []feed.Route `json:"routes"`
	}
}

type getTrailsInput struct {
	Source string `path:"source" doc:"Feed identifier. Only moving feeds have trails — currently adsb_military and satellites." example:"adsb_military"`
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

type bboxInput struct {
	Source string  `path:"source"  doc:"Feed identifier"`
	MinLon float64 `query:"min_lon" doc:"Western edge"  example:"-10"`
	MinLat float64 `query:"min_lat" doc:"Southern edge" example:"35"`
	MaxLon float64 `query:"max_lon" doc:"Eastern edge"  example:"30"`
	MaxLat float64 `query:"max_lat" doc:"Northern edge" example:"60"`
}

// ---------------------------------------------------------------------------

// New builds the router with docs mounted at /docs.
// intervals maps a source name to its poll cadence, so the API can tell clients
// how often a feed is actually worth re-reading.
// New builds the API.
//
// bboxLive holds sources that answer a REGION live rather than being filtered
// from the store — traffic, currently. They are passed in rather than looked up
// because the API layer deliberately knows nothing about the source registry.
func New(s *store.Store, intervals map[string]time.Duration,
	bboxLive map[string]feed.BboxFetcher, places *feed.PlaceSearch) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer) // a panic becomes a 500, not a dead process
	r.Use(middleware.Timeout(15 * time.Second))
	r.Use(cors)

	cfg := huma.DefaultConfig("geocore", "0.1.0")
	cfg.Info.Description = "Real-time geospatial feed service. Background pollers " +
		"keep an in-memory store fresh; these endpoints read that store and never " +
		"call upstream on your request."
	// Stoplight Elements is huma's default docs UI, served at /docs.
	cfg.DocsPath = "/docs"

	api := humachi.New(r, cfg)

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
			"and cached on disk.",
		Tags: []string{"System"},
	}, func(ctx context.Context, in *searchInput) (*searchOutput, error) {
		out := &searchOutput{}
		out.Body.Query = in.Q
		out.Body.Results = []feed.Place{}
		if places == nil || strings.TrimSpace(in.Q) == "" {
			return out, nil
		}
		// A search waits behind the shared rate limit, so it needs longer than
		// the router's own 15 s if several arrive together.
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		found, err := places.Lookup(ctx, in.Q)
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
		Tags: []string{"Graph"},
	}, func(ctx context.Context, _ *struct{}) (*allBoundariesOutput, error) {
		out := &allBoundariesOutput{}
		out.Body.Countries = feed.SharedBoundaries(nil).All()
		return out, nil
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
		Tags: []string{"Feeds"},
	}, func(ctx context.Context, in *getElementsInput) (*huma.StreamResponse, error) {
		raw := s.Elements(in.Source)
		if len(raw) == 0 {
			return nil, huma.Error404NotFound("no model published for feed: " + in.Source)
		}
		return &huma.StreamResponse{
			Body: func(hctx huma.Context) {
				hctx.SetHeader("Content-Type", "application/json")
				_, _ = hctx.BodyWriter().Write(raw)
			},
		}, nil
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
		Tags: []string{"Feeds"},
	}, func(ctx context.Context, in *getRoutesInput) (*getRoutesOutput, error) {
		if _, ok := s.Get(in.Source); !ok {
			return nil, huma.Error404NotFound("unknown feed: " + in.Source)
		}
		routes := s.Routes(in.Source)
		out := &getRoutesOutput{}
		out.Body.Source = in.Source
		out.Body.Routes = routes
		out.Body.Count = len(routes)
		return out, nil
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
		Tags: []string{"Feeds"},
	}, func(ctx context.Context, in *getTrailsInput) (*getTrailsOutput, error) {
		if _, ok := s.Get(in.Source); !ok {
			return nil, huma.Error404NotFound("unknown feed: " + in.Source)
		}
		trails := s.Trails(in.Source)
		out := &getTrailsOutput{}
		out.Body.Source = in.Source
		out.Body.Trails = trails
		out.Body.Count = len(trails)
		return out, nil
	})

	// -- one feed ------------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "get-feed",
		Method:      http.MethodGet,
		Path:        "/feeds/{source}",
		Summary:     "Get one feed's points",
		Description: "Latest snapshot. If `error` is set the points may be stale — " +
			"a failed poll keeps the last good data rather than blanking the map.",
		Tags: []string{"Feeds"},
	}, func(ctx context.Context, in *getFeedInput) (*getFeedOutput, error) {
		snap, ok := s.Get(in.Source)
		if !ok {
			// huma turns this into a documented 404 with a proper problem body.
			return nil, huma.Error404NotFound("unknown feed: " + in.Source)
		}
		return &getFeedOutput{Body: snap}, nil
	})

	// -- bbox filter ---------------------------------------------------------
	huma.Register(api, huma.Operation{
		OperationID: "get-feed-bbox",
		Method:      http.MethodGet,
		Path:        "/feeds/{source}/bbox",
		Summary:     "Get one feed's points inside a bounding box",
		Description: "Server-side filter so a client rendering one region does not " +
			"download the globe. Filtering happens in memory; it costs microseconds.",
		Tags: []string{"Feeds"},
	}, func(ctx context.Context, in *bboxInput) (*getFeedOutput, error) {
		if in.MinLat >= in.MaxLat || in.MinLon >= in.MaxLon {
			return nil, huma.Error422UnprocessableEntity(
				"min_lat must be < max_lat and min_lon < max_lon")
		}

		// A live region source is asked directly. It holds nothing in the store
		// because there is nothing sensible to hold: the answer only exists once
		// somebody names a place.
		if live, ok := bboxLive[in.Source]; ok {
			pts, err := live.FetchBbox(ctx, in.MinLon, in.MinLat, in.MaxLon, in.MaxLat)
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
