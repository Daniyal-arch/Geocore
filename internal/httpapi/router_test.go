package httpapi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"geocore/internal/feed"
	"geocore/internal/metrics"
	"geocore/internal/store"
)

func newTestAPI(t *testing.T) (*store.Store, http.Handler) {
	t.Helper()
	st := store.New()
	h := New(Deps{
		Store:     st,
		Intervals: map[string]time.Duration{"quakes": 5 * time.Minute},
	})
	return st, h
}

func points(n int) []feed.Point {
	out := make([]feed.Point, n)
	for i := range out {
		out[i] = feed.Point{ID: "p" + string(rune('a'+i%26)), Lat: float64(i % 90), Lon: float64(i % 180),
			Label: "a label long enough to make the body worth compressing"}
	}
	return out
}

func do(h http.Handler, path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestFeedETagAndNotModified(t *testing.T) {
	st, h := newTestAPI(t)
	st.Set("quakes", points(3))

	first := do(h, "/feeds/quakes", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("status %d: %s", first.Code, first.Body)
	}
	etag := first.Header().Get("ETag")
	if etag == "" || first.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("missing validators: %v", first.Header())
	}
	var snap store.Snapshot
	if err := json.Unmarshal(first.Body.Bytes(), &snap); err != nil || snap.Count != 3 || snap.Version == 0 {
		t.Fatalf("bad body (%v): %s", err, first.Body)
	}

	again := do(h, "/feeds/quakes", map[string]string{"If-None-Match": etag})
	if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
		t.Fatalf("want 304 with empty body, got %d (%d bytes)", again.Code, again.Body.Len())
	}

	st.Set("quakes", points(4))
	changed := do(h, "/feeds/quakes", map[string]string{"If-None-Match": etag})
	if changed.Code != http.StatusOK || changed.Header().Get("ETag") == etag {
		t.Fatalf("after a poll the old ETag must miss: %d %s", changed.Code, changed.Header().Get("ETag"))
	}

	if rec := do(h, "/feeds/nope", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown feed: %d", rec.Code)
	}
}

func TestFeedIsServedPreCompressed(t *testing.T) {
	st, h := newTestAPI(t)
	st.Set("quakes", points(200))

	plain := do(h, "/feeds/quakes", nil)
	gz := do(h, "/feeds/quakes", map[string]string{"Accept-Encoding": "gzip, deflate, br"})
	if gz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("want gzip, got %q", gz.Header().Get("Content-Encoding"))
	}
	if gz.Body.Len() >= plain.Body.Len() {
		t.Fatalf("gzip body (%d) not smaller than plain (%d)", gz.Body.Len(), plain.Body.Len())
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	unzipped, _ := io.ReadAll(zr)
	if !bytes.Equal(unzipped, plain.Body.Bytes()) {
		t.Fatal("gzip body does not decode to the plain body")
	}

}

func TestAcceptsGzip(t *testing.T) {
	for header, want := range map[string]bool{
		"":                  false,
		"gzip":              true,
		"br, gzip;q=0.5":    true,
		"gzip;q=0":          false,
		"gzip; q=0.0, br":   false,
		"deflate, identity": false,
	} {
		if got := acceptsGzip(header); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestRoutesAndTrailsForFeedsWithoutThem(t *testing.T) {
	st, h := newTestAPI(t)
	st.Set("quakes", points(1))
	for _, path := range []string{"/feeds/quakes/routes", "/feeds/quakes/trails"} {
		rec := do(h, path, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"count":0`) {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := do(h, "/feeds/quakes/elements", nil); rec.Code != http.StatusNotFound {
		t.Errorf("elements of a feed without a model: %d", rec.Code)
	}
}

func TestEncodeCacheEncodesEachVersionOnce(t *testing.T) {
	c := newEncodeCache()
	var builds sync.WaitGroup
	var mu sync.Mutex
	calls := 0
	build := func() (any, uint64, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		time.Sleep(20 * time.Millisecond) // hold the flight open
		return map[string]int{"v": 1}, 7, nil
	}
	for i := 0; i < 20; i++ {
		builds.Add(1)
		go func() {
			defer builds.Done()
			if _, err := c.get("points:x", 7, build); err != nil {
				t.Error(err)
			}
		}()
	}
	builds.Wait()
	if _, err := c.get("points:x", 7, build); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("version encoded %d times, want 1", calls)
	}
	if hits, misses := c.stats(); misses != 1 || hits < 1 {
		t.Fatalf("hits=%d misses=%d", hits, misses)
	}
}

func TestETagMatching(t *testing.T) {
	tag := `"points:x-5"`
	for header, want := range map[string]bool{
		``:                   false,
		`"points:x-5"`:       true,
		`W/"points:x-5"`:     true,
		`"a", "points:x-5"`:  true,
		`*`:                  true,
		`"points:x-4"`:       false,
		`"points:x-5-extra"`: false,
	} {
		if got := etagMatches(header, tag); got != want {
			t.Errorf("etagMatches(%q) = %v, want %v", header, got, want)
		}
	}
}

// sseReader reads events from a live /events response.
type sseReader struct{ sc *bufio.Scanner }

type sse struct {
	name, id string
	data     string
}

func (r *sseReader) next(t *testing.T) sse {
	t.Helper()
	var ev sse
	for r.sc.Scan() {
		line := r.sc.Text()
		switch {
		case line == "":
			if ev.name != "" {
				return ev
			}
		case strings.HasPrefix(line, "event: "):
			ev.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "id: "):
			ev.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			ev.data = strings.TrimPrefix(line, "data: ")
		}
	}
	t.Fatalf("stream ended: %v", r.sc.Err())
	return ev
}

func openStream(t *testing.T, url string, hdr map[string]string) (*sseReader, func()) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	return &sseReader{sc: bufio.NewScanner(resp.Body)}, func() { resp.Body.Close() }
}

func TestEventsSyncThenChanges(t *testing.T) {
	st, h := newTestAPI(t)
	st.Set("quakes", points(2))
	st.Set("ships", points(1))
	srv := httptest.NewServer(h)
	defer srv.Close()

	r, closeFn := openStream(t, srv.URL+"/events?sources=quakes", nil)
	defer closeFn()

	sync := r.next(t)
	if sync.name != "sync" {
		t.Fatalf("first event %q, want sync", sync.name)
	}
	var se syncEvent
	if err := json.Unmarshal([]byte(sync.data), &se); err != nil {
		t.Fatal(err)
	}
	if len(se.Changes) != 1 || se.Changes[0].Source != "quakes" {
		t.Fatalf("sync must list only the filtered source: %+v", se.Changes)
	}

	st.Set("ships", points(5)) // filtered out
	st.Set("quakes", points(9))
	ch := r.next(t)
	var c store.Change
	_ = json.Unmarshal([]byte(ch.data), &c)
	if ch.name != "change" || c.Source != "quakes" || c.Count != 9 || ch.id == "" {
		t.Fatalf("unexpected event %+v / %+v", ch, c)
	}
}

func TestEventsResumeFromLastEventID(t *testing.T) {
	st, h := newTestAPI(t)
	st.Set("quakes", points(1))
	st.Set("ships", points(1))
	v, _ := st.Version("ships", store.KindPoints)
	st.Set("quakes", points(2)) // newer than the client's last id
	srv := httptest.NewServer(h)
	defer srv.Close()

	r, closeFn := openStream(t, srv.URL+"/events", map[string]string{
		"Last-Event-ID": jsonNumber(v),
	})
	defer closeFn()

	var se syncEvent
	_ = json.Unmarshal([]byte(r.next(t).data), &se)
	if len(se.Changes) != 1 || se.Changes[0].Source != "quakes" {
		t.Fatalf("resume must send only parts newer than Last-Event-ID: %+v", se.Changes)
	}
}

func TestEventsRejectsBeyondCapacity(t *testing.T) {
	st := store.New()
	h := New(Deps{Store: st, MaxStreams: 1})
	srv := httptest.NewServer(h)
	defer srv.Close()

	_, closeFn := openStream(t, srv.URL+"/events", nil)
	defer closeFn()
	resp, err := http.Get(srv.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("second stream: %d", resp.StatusCode)
	}
}

func jsonNumber(v uint64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// The server's WriteTimeout protects ordinary requests; a stream must outlive
// it, also behind the metrics middleware that wraps the response writer.
func TestEventStreamOutlivesWriteTimeout(t *testing.T) {
	st := store.New()
	h := New(Deps{Store: st, Metrics: metrics.New()})
	srv := httptest.NewUnstartedServer(h)
	srv.Config.WriteTimeout = 200 * time.Millisecond
	srv.Start()
	defer srv.Close()

	r, closeFn := openStream(t, srv.URL+"/events", nil)
	defer closeFn()
	if ev := r.next(t); ev.name != "sync" {
		t.Fatalf("first event %q", ev.name)
	}
	time.Sleep(500 * time.Millisecond) // well past the write deadline
	st.Set("late", points(1))
	if ev := r.next(t); ev.name != "change" || !strings.Contains(ev.data, `"late"`) {
		t.Fatalf("stream died at the write deadline: %+v", ev)
	}
}
