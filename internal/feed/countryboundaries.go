package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// CountryBoundaries — the outline a country profile highlights.
//
// Every relationship layer draws arcs between capitals; none of them draw
// the country ITSELF. This is the one geometry the profile view needs that
// nothing else in the package produces: "this is Kenya" as a line on the
// globe, not a dot.
//
// # SOURCE
//
// Natural Earth's ne_110m_admin_0_countries — the same 1:110,000,000 file
// rivers.go already reads for point-in-polygon riparian tests, fetched
// independently here (a small, deliberate duplication) so this file has no
// dependency on rivers.go's own schedule or shape. 177 countries at the
// coarsest Natural Earth resolution, which is the right resolution for a
// highlight seen from orbit — a profile is not a cadastral survey.
//
// # OUTLINE ONLY, NOT FILL
//
// Every ring (outer and any holes — Lesotho inside South Africa, for
// instance) is kept and simplified, but nothing here says which ring is
// a hole. That is fine for what this draws: a bright line loop around
// each ring. A filled polygon would need the winding sorted out; an
// outline does not care, and "highlight the boundary" is a line, not a
// wash.
//
// Simplified with the same Douglas-Peucker eez.go already uses, at a
// tolerance chosen for a legible line at globe range rather than for
// area accuracy.
const (
	boundariesURL       = "https://raw.githubusercontent.com/nvkelso/natural-earth-vector/master/geojson/ne_110m_admin_0_countries.geojson"
	boundariesMirrorURL = "https://cdn.jsdelivr.net/gh/nvkelso/natural-earth-vector@master/geojson/ne_110m_admin_0_countries.geojson"

	boundariesCacheFile = "country_boundaries_v1.json"
	boundariesCacheTTL  = 30 * 24 * time.Hour
	boundariesTolerance = 0.03
	boundariesMinRows   = 150
)

// CountryBoundary is one country's simplified outline: every ring, as
// [lon, lat] pairs, already closed (first point repeats as last).
type CountryBoundary struct {
	ISO3  string    `json:"iso3"`
	Rings [][]Coord `json:"rings"`
}

type BoundaryIndex struct {
	client *http.Client

	mu     sync.RWMutex
	byISO3 map[string]CountryBoundary
	loaded bool
}

func NewBoundaryIndex() *BoundaryIndex {
	return &BoundaryIndex{client: NewClient(45 * time.Second), byISO3: map[string]CountryBoundary{}}
}

func (b *BoundaryIndex) Loaded() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.loaded
}

func (b *BoundaryIndex) Count() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.byISO3)
}

// ByISO3 answers from the index only; ok is false when unloaded or unknown
// (a handful of UN members — microstates mostly — are not in ne_110m at
// all; ne_50m would carry them, at ten times the payload, not worth it for
// a highlight).
func (b *BoundaryIndex) ByISO3(iso3 string) (CountryBoundary, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	cb, ok := b.byISO3[iso3]
	return cb, ok
}

// All returns every loaded boundary, for a client that wants the whole
// political map at once — a borders basemap, or resolving a click's lat/lon
// to a country without a network round trip per click. Empty, never nil,
// before the index has loaded.
func (b *BoundaryIndex) All() []CountryBoundary {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]CountryBoundary, 0, len(b.byISO3))
	for _, cb := range b.byISO3 {
		out = append(out, cb)
	}
	return out
}

func (b *BoundaryIndex) Refresh(ctx context.Context) error {
	var rows []CountryBoundary
	err := cachedJSON("country_boundaries", boundariesCacheFile, boundariesCacheTTL, func() ([]byte, error) {
		return b.collect(ctx)
	}, &rows)
	if err != nil {
		return err
	}
	if len(rows) < boundariesMinRows {
		return fmt.Errorf("country_boundaries: only %d, want at least %d", len(rows), boundariesMinRows)
	}
	byISO3 := make(map[string]CountryBoundary, len(rows))
	for _, cb := range rows {
		byISO3[cb.ISO3] = cb
	}
	b.mu.Lock()
	b.byISO3, b.loaded = byISO3, true
	b.mu.Unlock()
	return nil
}

type neFeature struct {
	Properties struct {
		ISOA3  string `json:"ISO_A3"`
		ADM0A3 string `json:"ADM0_A3"`
	} `json:"properties"`
	Geometry struct {
		Type        string          `json:"type"`
		Coordinates json.RawMessage `json:"coordinates"`
	} `json:"geometry"`
}

type neFeatureCollection struct {
	Features []neFeature `json:"features"`
}

func (b *BoundaryIndex) collect(ctx context.Context) ([]byte, error) {
	raw, err := getBody(ctx, b.client, boundariesURL, nil)
	if err != nil {
		raw, err = getBody(ctx, b.client, boundariesMirrorURL, nil)
	}
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	var fc neFeatureCollection
	if err := json.Unmarshal(raw, &fc); err != nil {
		return nil, fmt.Errorf("decode %d bytes: %w", len(raw), err)
	}

	out := make([]CountryBoundary, 0, len(fc.Features))
	for _, f := range fc.Features {
		iso3 := f.Properties.ISOA3
		// Natural Earth uses "-99" for a handful of disputed/unassigned
		// entries; ADM0_A3 is the fallback code those rows still carry.
		if iso3 == "" || iso3 == "-99" {
			iso3 = f.Properties.ADM0A3
		}
		if iso3 == "" || iso3 == "-99" {
			continue
		}
		rings, err := boundaryRings(f.Geometry.Type, f.Geometry.Coordinates)
		if err != nil || len(rings) == 0 {
			continue
		}
		out = append(out, CountryBoundary{ISO3: iso3, Rings: rings})
	}
	if len(out) < boundariesMinRows {
		return nil, fmt.Errorf("only %d countries decoded — the file's shape changed", len(out))
	}
	return json.Marshal(out)
}

// boundaryRings flattens Polygon or MultiPolygon GeoJSON coordinates into a
// flat list of closed, simplified rings — outer boundaries and holes alike.
func boundaryRings(kind string, coords json.RawMessage) ([][]Coord, error) {
	var polys [][][][2]float64 // MultiPolygon shape: [polygon][ring][point][lon,lat]
	switch kind {
	case "Polygon":
		var one [][][2]float64
		if err := json.Unmarshal(coords, &one); err != nil {
			return nil, err
		}
		polys = [][][][2]float64{one}
	case "MultiPolygon":
		if err := json.Unmarshal(coords, &polys); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported geometry %q", kind)
	}

	var rings [][]Coord
	for _, poly := range polys {
		for _, ring := range poly {
			if len(ring) < 4 {
				continue
			}
			pts := make([]Coord, len(ring))
			for i, p := range ring {
				pts[i] = Coord{p[0], p[1]}
			}
			simplified := simplifyLine(pts, boundariesTolerance)
			if len(simplified) < 3 {
				continue
			}
			// simplifyLine can drop the closing vertex; re-close explicitly
			// so the frontend never has to guess whether a ring is closed.
			if simplified[0] != simplified[len(simplified)-1] {
				simplified = append(simplified, simplified[0])
			}
			rings = append(rings, simplified)
		}
	}
	return rings, nil
}

// --- shared process-wide instance, the SharedGCAT / SharedCountries shape --

var (
	sharedBoundaries     *BoundaryIndex
	sharedBoundariesOnce sync.Once
	sharedBoundariesMu   sync.Mutex
	sharedBoundariesBusy bool
	sharedBoundariesTry  time.Time
)

const boundariesRetryAfter = 10 * time.Minute

// SharedBoundaries returns the process-wide index, kicking off a background
// load if none is loaded, running, or recently failed. Never blocks: the
// first click on a country before the index loads gets no outline, not a
// wait, and the next click (a few seconds later, in practice) gets one.
func SharedBoundaries(log *slog.Logger) *BoundaryIndex {
	sharedBoundariesOnce.Do(func() { sharedBoundaries = NewBoundaryIndex() })
	idx := sharedBoundaries

	sharedBoundariesMu.Lock()
	if idx.Loaded() || sharedBoundariesBusy || time.Since(sharedBoundariesTry) < boundariesRetryAfter {
		sharedBoundariesMu.Unlock()
		return idx
	}
	sharedBoundariesBusy = true
	sharedBoundariesTry = time.Now()
	sharedBoundariesMu.Unlock()

	go func() {
		defer func() {
			sharedBoundariesMu.Lock()
			sharedBoundariesBusy = false
			sharedBoundariesMu.Unlock()
		}()
		if err := idx.Refresh(context.Background()); err != nil {
			if log != nil {
				log.Warn("country boundaries unavailable; profile highlight absent until the next try",
					"err", err, "retry_in", boundariesRetryAfter)
			}
			return
		}
		if log != nil {
			log.Info("country boundaries loaded", "countries", idx.Count())
		}
	}()
	return idx
}
