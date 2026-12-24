package httpapi

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/sync/singleflight"
)

// ENCODE ONCE, SERVE MANY.
//
// A snapshot changes when its poller runs: every 15 seconds for aircraft,
// once a day for the volcano catalogue. It is READ on every request from every
// open browser. Marshalling 20,000 points to JSON and gzipping them per request
// spends CPU on the same bytes again and again, so the bytes are produced once
// per version and kept:
//
//   - the cache key is the part (points, routes, elements, trails) and source;
//   - the entry is valid for exactly one store version;
//   - the first request for a new version encodes it, concurrent requests for
//     the same version wait for that one encode (singleflight) instead of
//     encoding it N times;
//   - a source nobody asks for is never encoded at all.
//
// The version also becomes the ETag, so a client that already holds the
// current version gets 304 Not Modified without the store copying a single
// point.

// gzipMinBytes is the size below which gzip costs more than it saves.
const gzipMinBytes = 1024

type encoded struct {
	version uint64
	etag    string
	raw     []byte
	gz      []byte // nil when the body is too small to be worth compressing
}

type encodeCache struct {
	mu      sync.RWMutex
	entries map[string]*encoded
	flight  singleflight.Group

	hits, misses atomic.Uint64
}

func newEncodeCache() *encodeCache {
	return &encodeCache{entries: make(map[string]*encoded)}
}

// get returns the encoded body for key at version, building it on a miss.
//
// build returns the body AND the version it actually read. A poll can land
// between the version check and the read; the entry is then labelled with
// the newer version it really holds, so an ETag never claims older content
// than the body carries.
func (c *encodeCache) get(key string, version uint64, build func() (any, uint64, error)) (*encoded, error) {
	c.mu.RLock()
	e := c.entries[key]
	c.mu.RUnlock()
	if e != nil && e.version == version {
		c.hits.Add(1)
		return e, nil
	}

	flightKey := fmt.Sprintf("%s@%d", key, version)
	v, err, _ := c.flight.Do(flightKey, func() (any, error) {
		c.misses.Add(1)
		body, actual, err := build()
		if err != nil {
			return nil, err
		}
		if actual > version {
			version = actual
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		e := &encoded{version: version, etag: etagFor(key, version), raw: raw}
		if len(raw) >= gzipMinBytes {
			var buf bytes.Buffer
			// Default level, not BestSpeed: the cost is paid once per version
			// and the saving on every response.
			zw := gzip.NewWriter(&buf)
			if _, err := zw.Write(raw); err == nil && zw.Close() == nil {
				e.gz = buf.Bytes()
			}
		}
		c.mu.Lock()
		// Never replace a newer entry with an older one: two versions can be
		// in flight at once when a poll lands during an encode.
		if cur := c.entries[key]; cur == nil || cur.version < version {
			c.entries[key] = e
		}
		c.mu.Unlock()
		return e, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*encoded), nil
}

// stats reports cache hits and misses (for /metrics).
func (c *encodeCache) stats() (hits, misses uint64) {
	return c.hits.Load(), c.misses.Load()
}

// etagFor builds a strong ETag. The key is included so two parts of one
// source with the same version number can never be confused.
func etagFor(key string, version uint64) string {
	return fmt.Sprintf(`"%s-%d"`, strings.ReplaceAll(key, `"`, ""), version)
}

// etagMatches implements the If-None-Match comparison of RFC 9110 for the
// strong ETags this server issues: a list of tags, or "*".
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		tag := strings.TrimSpace(part)
		tag = strings.TrimPrefix(tag, "W/")
		if tag == "*" || tag == etag {
			return true
		}
	}
	return false
}

// acceptsGzip reports whether Accept-Encoding allows gzip. "gzip;q=0" is an
// explicit refusal; any other weight is acceptance.
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		enc, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			continue
		}
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if ok && strings.EqualFold(k, "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

// encodedResponse writes a cached body with validators and content coding.
//
// Cache-Control: no-cache does NOT mean "do not cache". It means "cache, but
// revalidate before use". Browsers then send If-None-Match on their own, so the
// frontend gets 304s without a line of client code.
func encodedResponse(e *encoded) *huma.StreamResponse {
	return &huma.StreamResponse{
		Body: func(hctx huma.Context) {
			hctx.SetHeader("ETag", e.etag)
			hctx.SetHeader("Cache-Control", "no-cache")
			hctx.SetHeader("Vary", "Accept-Encoding")
			if etagMatches(hctx.Header("If-None-Match"), e.etag) {
				hctx.SetStatus(http.StatusNotModified)
				return
			}
			hctx.SetHeader("Content-Type", "application/json")
			body := e.raw
			if e.gz != nil && acceptsGzip(hctx.Header("Accept-Encoding")) {
				hctx.SetHeader("Content-Encoding", "gzip")
				body = e.gz
			}
			hctx.SetHeader("Content-Length", fmt.Sprint(len(body)))
			hctx.SetStatus(http.StatusOK)
			_, _ = hctx.BodyWriter().Write(body)
		},
	}
}

// notModified answers a conditional request before any encoding happens,
// using only the version. It returns nil when the client's copy is stale.
func notModified(ifNoneMatch, key string, version uint64) *huma.StreamResponse {
	etag := etagFor(key, version)
	if !etagMatches(ifNoneMatch, etag) {
		return nil
	}
	return &huma.StreamResponse{
		Body: func(hctx huma.Context) {
			hctx.SetHeader("ETag", etag)
			hctx.SetHeader("Cache-Control", "no-cache")
			hctx.SetHeader("Vary", "Accept-Encoding")
			hctx.SetStatus(http.StatusNotModified)
		},
	}
}
