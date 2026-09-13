package feed

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// A disk cache for the heavy, slow-changing sources.
//
// WHY THIS IS NECESSARY AND NOT AN OPTIMISATION
// A source that polls every 24 hours still re-downloads its entire file every
// time the PROCESS restarts, because the interval lives in memory and memory
// does not survive a restart. During development that is a restart every few
// minutes, and the upstream sees a client pulling a multi-megabyte file on a
// loop — which is indistinguishable from abuse, because it is abuse.
//
// PeeringDB answered exactly that way: HTTP 429 to the datacenter feed, then
// 429 again on the next two restarts. The layer served zero points while the
// data itself had not changed all day. Wikidata throttles the dam query the
// same way, and it is expensive enough on their side (~40 s of query time) to
// deserve the courtesy regardless.
//
// Satellites already solved this for CelesTrak, whose 403 "GP data has not
// updated since your last successful download" makes the problem explicit
// rather than merely rude. This is the same pattern, generalised to raw
// payloads so any source can use it — see satellites.go for the typed version
// that predates it.
//
// TWO RULES, both learned the hard way:
//
//   - A FRESH CACHE SKIPS THE NETWORK ENTIRELY. Not "try the network, fall back
//     to cache" — that still makes the request that gets us throttled.
//   - A STALE CACHE BEATS AN EMPTY LAYER. If the upstream is down, a day-old
//     list of datacenters is still true; zero datacenters is a lie.

const cacheDir = "cache"

func cachePath(name string) string { return filepath.Join(cacheDir, name) }

// loadCache returns the cached payload and how old it is.
//
// Age is reported rather than compared here because the two callers want it for
// different things: one decides whether to skip the network, the other logs how
// stale the thing it is about to serve really is.
func loadCache(name string) (data []byte, age time.Duration, ok bool) {
	fi, err := os.Stat(cachePath(name))
	if err != nil {
		return nil, 0, false
	}
	b, err := os.ReadFile(cachePath(name))
	if err != nil || len(b) == 0 {
		return nil, 0, false
	}
	return b, time.Since(fi.ModTime()), true
}

// saveCache writes the payload, atomically.
func saveCache(name string, b []byte) {
	if len(b) == 0 {
		return
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return
	}
	// Temp-then-rename: a partial write must never become the cache. A
	// truncated JSON file would fail to decode on every restart afterwards,
	// which is worse than no cache at all.
	tmp := cachePath(name) + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, cachePath(name))
	}
}

// cachedBody fetches through the cache: a copy younger than ttl is returned
// without touching the network, a successful download replaces it, and a failed
// download falls back to whatever is on disk however old it is.
//
// source names the feed in log lines; name is the cache filename.
func cachedBody(source, name string, ttl time.Duration,
	download func() ([]byte, error)) ([]byte, error) {

	if b, age, ok := loadCache(name); ok && age < ttl {
		return b, nil
	}

	b, err := download()
	if err == nil {
		saveCache(name, b)
		return b, nil
	}

	if cached, age, ok := loadCache(name); ok {
		slog.Warn("upstream failed, serving cached copy",
			"source", source, "age", age.Round(time.Minute), "err", err)
		return cached, nil
	}
	return nil, err
}

// getBody performs a plain GET and reads the whole response.
//
// Reading into memory rather than streaming into a decoder is what makes the
// cache possible — the bytes have to exist before they can be written — and it
// also improves the error on a truncated response: a streaming decode reports
// "unexpected EOF" with no indication of how much arrived.
func getBody(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body after %d bytes: %w", len(b), err)
	}
	return b, nil
}
