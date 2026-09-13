package feed

import (
	"context"
	"encoding/json"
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
//   - NOTHING IS CACHED UNTIL IT DECODES. Both of these upstreams truncate a
//     response mid-record and return it as HTTP 200 — measured on PeeringDB at
//     201 KB and 654 KB into two different pages. A truncated body written to
//     disk would then be served for its entire TTL, failing to decode every
//     single time, and the layer would stay empty for a day while the cache
//     looked healthy.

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

// cachedJSON fetches through the cache and decodes into v: a copy younger than
// ttl is used without touching the network, a successful download replaces it,
// and a failed download falls back to whatever is on disk however old it is.
//
// Decoding lives HERE rather than in the caller because the cache write has to
// happen on the far side of it — see the third rule above.
//
// source names the feed in log lines; name is the cache filename.
func cachedJSON(source, name string, ttl time.Duration,
	download func() ([]byte, error), v any) error {

	if b, age, ok := loadCache(name); ok && age < ttl {
		if json.Unmarshal(b, v) == nil {
			return nil
		}
		// A cached copy that no longer decodes is worse than no cache: left
		// alone it would serve the same failure until the TTL expired. Fall
		// through to the network and let a good download replace it.
		slog.Warn("cached copy did not decode, refetching",
			"source", source, "cache", name)
	}

	b, err := download()
	if err == nil {
		if derr := json.Unmarshal(b, v); derr != nil {
			err = fmt.Errorf("decode %d bytes: %w", len(b), derr)
		} else {
			saveCache(name, b) // only now
			return nil
		}
	}

	// Stale beats empty — but only if the stale copy is itself usable.
	if cached, age, ok := loadCache(name); ok {
		if json.Unmarshal(cached, v) == nil {
			slog.Warn("upstream failed, serving cached copy",
				"source", source, "age", age.Round(time.Minute), "err", err)
			return nil
		}
	}
	return err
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
