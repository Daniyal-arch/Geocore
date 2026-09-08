// Package feed defines what a data source IS, so that every source — aircraft,
// ships, earthquakes, fires — looks identical to the rest of the program.
//
// GO CONCEPT: packages
// A directory is a package. Files in it share a namespace. Anything starting with
// a Capital letter is exported (visible to other packages); lowercase is private.
// That is the whole visibility system — no public/private keywords.
package feed

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
)

// Point is one thing on the map. Every feed converts whatever shape its upstream
// API returns into a slice of these, so the frontend only ever learns one format.
//
// GO CONCEPT: structs and tags
// A struct is a plain group of fields — no inheritance, no constructors.
// The `json:"..."` backtick string is a *struct tag*: metadata the encoding/json
// package reads to decide key names. `omitempty` drops the field when it is zero.
type Point struct {
	ID    string  `json:"id"`
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
	Label string  `json:"label,omitempty"`
	// Alt is metres. A pointer (*float64) so that "no altitude" and "altitude 0"
	// are different — a plain float64 cannot express "missing".
	Alt  *float64  `json:"alt,omitempty"`
	Time time.Time `json:"time"`
	// Props carries whatever else the source has — magnitude, callsign, vessel
	// type. `any` is Go 1.18+ shorthand for interface{}: a value of any type.
	Props map[string]any `json:"props,omitempty"`
}

// Coord is a single [longitude, latitude] pair — GeoJSON order, longitude FIRST.
type Coord [2]float64

// Segment is one continuous run of coordinates.
type Segment []Coord

// Route is line geometry: a cable, a border, a shipping lane. Anything whose
// shape is the information, which Point by definition cannot carry.
//
// WHY Segments AND NOT ONE FLAT PATH
// A route is a LIST of separate runs, not one polyline, and joining them is a
// real bug rather than a simplification. Submarine cables arrive as
// MultiLineString precisely because they are pre-split where they cross the
// antimeridian; concatenating the pieces draws a straight line back across the
// entire planet. Anything Pacific-crossing shows this immediately.
type Route struct {
	ID       string         `json:"id"`
	Label    string         `json:"label,omitempty"`
	Segments []Segment      `json:"segments"`
	Props    map[string]any `json:"props,omitempty"`
}

// Elementer is an OPTIONAL interface for a source whose data is better sent to
// the client as a MODEL than as an answer.
//
// Satellites are the case this exists for. Serving positions means 12,000 points
// — 3.2 MB — every ten seconds, because everything has moved. Serving the
// orbital elements instead is 12,000 records ONCE PER REFRESH, from which the
// client computes positions locally at whatever rate it likes.
//
// The distinction is worth naming: most feeds report observations, which only
// the server can know. An orbit is a rule, and a rule travels far better than
// the values it generates.
type Elementer interface {
	Elements() json.RawMessage
}

// BboxFetcher is an OPTIONAL interface for a source that can only sensibly
// answer about a REGION, never about the whole world.
//
// Traffic is the case this exists for. TomTom returns every incident inside a
// bounding box — 642 KB for London alone — and its free tier is capped per day.
// Polling it globally is not merely expensive, it is impossible: there is no
// global endpoint and there could not be a useful one.
//
// A source implementing this is served live by /feeds/{source}/bbox rather than
// filtered from the store, so it costs nothing until somebody looks at a place.
// Its ordinary Fetch may legitimately return nothing.
type BboxFetcher interface {
	FetchBbox(ctx context.Context, minLon, minLat, maxLon, maxLat float64) ([]Point, error)
}

// Router is an OPTIONAL interface, in the same style as Timeouter: a Source
// implements it only if it also produces line geometry. The poller checks for it
// with a type assertion, so no existing source changes and nothing else needs to
// know it exists.
// Starter is an OPTIONAL interface for a source that needs a long-lived
// background task — a WebSocket, typically. The poller calls it once with the
// PROCESS-LIFETIME context, not a per-poll deadline, and never calls it again.
//
// Without this, a streaming source would have to open its socket inside Fetch,
// where the context dies after thirty seconds.
type Starter interface {
	Start(ctx context.Context)
}

type Router interface {
	FetchRoutes(ctx context.Context) ([]Route, error)
}

// Source is the contract every feed implements.
//
// GO CONCEPT: interfaces are implicit
// Unlike Java or C#, you never write "implements Source". If a type has these
// three methods, it *is* a Source. That is why adding a new feed later requires
// touching no existing code — the compiler works it out.
type Source interface {
	// Name is the stable id used in URLs and the registry: "usgs_quakes".
	Name() string

	// Interval is how often the poller should call Fetch. Respect the upstream:
	// USGS updates every ~5 min, FIRMS every ~3 h. Polling faster wastes both
	// your quota and theirs, and gets you blocked.
	Interval() time.Duration

	// Fetch does one round-trip and returns the current points.
	//
	// GO CONCEPT: context.Context
	// Always the first parameter, by convention. It carries cancellation and
	// deadlines down a call chain. When the server shuts down, the context is
	// cancelled and every in-flight HTTP request aborts instead of hanging.
	//
	// GO CONCEPT: multiple return values
	// Go has no exceptions. Functions that can fail return (result, error) and
	// the caller MUST deal with it. This is the single biggest habit shift.
	Fetch(ctx context.Context) ([]Point, error)
}

// Timeouter is an OPTIONAL interface a Source may implement when the default
// poll timeout is too short for it.
//
// GO CONCEPT: optional interfaces
// Go has no optional methods, but you get the same effect by declaring a second
// tiny interface and testing for it at the call site:
//
//	if t, ok := src.(Timeouter); ok { timeout = t.Timeout() }
//
// Sources that say nothing keep the default. Sources that need more just add a
// Timeout() method — no existing code changes, no config, no base class. This
// is how the standard library does it too (io.WriterTo, http.Flusher).
//
// GDACS is why this exists: it genuinely takes 35-38 s to respond, and the
// poller's fixed 30 s deadline cancelled it on every single poll.
type Timeouter interface {
	Timeout() time.Duration
}

// Registry holds every source the program knows about.
//
// GO CONCEPT: slices
// []Source is a slice — a growable view over an array. `append` returns a new
// slice header, so you must assign the result back: s = append(s, x).
type Registry struct {
	sources []Source
}

// NewRegistry builds an empty registry.
//
// GO CONCEPT: constructors are just functions
// There is no `new` keyword ceremony. By convention a constructor is named
// NewX and returns *X (a pointer), so callers share one instance.
func NewRegistry() *Registry {
	return &Registry{}
}

// Add registers a source.
//
// GO CONCEPT: pointer receivers
// `(r *Registry)` means this method is attached to Registry and receives a
// pointer, so it can mutate r. A value receiver `(r Registry)` would mutate a
// copy and silently do nothing — a classic beginner bug.
// Add registers a source. A nil source is skipped, which is how a feed that
// needs an absent API key removes itself.
//
// GO TRAP: THIS ONLY WORKS IF THE CONSTRUCTOR RETURNS THE INTERFACE TYPE.
// A constructor declared as `func NewX() *X` returning nil, passed here, arrives
// as a NON-NIL interface holding a nil pointer — `s == nil` is false, the source
// is registered, and it panics later inside Fetch. Constructors for keyed
// sources therefore return Source, not *X, so `return nil` is a true nil
// interface. This is the single most common way Go code gets nil wrong.
func (r *Registry) Add(s Source) {
	if s == nil {
		return
	}
	r.sources = append(r.sources, s)
}

// All returns every registered source.
func (r *Registry) All() []Source {
	return r.sources
}

// userAgent identifies this client to every upstream. Several providers block
// unidentified or generic clients outright — Reddit returns 403 to anything it
// does not recognise. Set it once, use it everywhere.
const userAgent = "geocore/0.1 (+https://github.com/Daniyal-arch)"

// feedTransport is shared by every source's http.Client.
//
// WHY THIS EXISTS: http.DefaultTransport CAPS TLS HANDSHAKES AT 10 SECONDS,
// and that cap wins over the timeout you set on the Client. A source configured
// with a 90 s budget still dies at 10 s with "net/http: TLS handshake timeout"
// if the handshake is slow — which is exactly what blanked EONET, GDACS and
// Launch Library during one congested minute. Because those three poll every
// 15-60 minutes, a single unlucky handshake empties their layer for the best
// part of an hour.
//
// This is the same shape of bug as the poller's context deadline overriding the
// client timeout: an inner deadline nobody set silently beating the outer one
// that was measured and chosen. Set it explicitly, once.
//
// One shared Transport rather than one each, so connections and DNS results
// pool across sources instead of every feed reopening its own.
var feedTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          100,
	MaxIdleConnsPerHost:   4,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   30 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

// NewClient returns the HTTP client every source should use.
//
// The timeout is the whole request budget — connect, TLS, headers and body. Pick
// it from what the upstream actually does: GDACS has been measured at 35-44 s,
// most others answer in under 5 s.
func NewClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: feedTransport}
}

// Redact removes a secret from an error message.
//
// WHY THIS IS NEEDED AT ALL: http.Client.Do returns a *url.Error, and that type
// embeds THE FULL REQUEST URL in its Error() string. For any API that carries
// its credential in the path — FIRMS puts the map key in a path segment — every
// transport failure therefore writes the key into the log, forever, at WARN.
//
// Guarding the status-code branch is not enough and looks like it is. The
// leak comes from the branch that never mentions the URL in our own code.
//
// An empty secret is a no-op, so callers with no credential need no branch.
func Redact(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	msg := strings.ReplaceAll(err.Error(), secret, "***REDACTED***")
	return errors.New(msg)
}
