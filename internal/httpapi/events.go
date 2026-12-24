package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"geocore/internal/store"
)

// GET /events: a Server-Sent Events stream of store changes.
//
// WHY PUSH, AND WHY ONLY VERSIONS
// Clients used to poll every feed on its own cadence, which is up to ~95
// requests per refresh cycle per browser, most of them answering "nothing
// changed". The stream tells a client WHICH part of WHICH source changed and
// its new version. The client fetches only what it shows and what moved, and
// that fetch is a conditional GET, so even that is often a 304.
//
// WHY SSE AND NOT WEBSOCKETS
// The traffic is one-way, server to browser. SSE is plain HTTP: it passes
// proxies, works with HTTP/2 multiplexing, and EventSource reconnects on its
// own and sends Last-Event-ID, which is all the resume logic needed.
//
// RESUME BY STATE, NOT BY LOG
// Every event id is a store version, and versions only increase. On connect
// the server sends one "sync" event listing the current version of every part
// newer than Last-Event-ID (or all of them). Only the latest state of a feed
// matters, so there is no event log to keep, and a client that was away for an
// hour receives one event, not an hour of history.
//
// SLOW CLIENTS ARE DROPPED, NOT WAITED FOR
// Each stream has a bounded buffer. A client that cannot keep up gets a
// "resync" event and is disconnected; it reconnects and the sync event above
// brings it up to date. A slow browser therefore costs only its own buffer.

const (
	streamBuffer    = 256
	streamHeartbeat = 15 * time.Second
	streamRetryMS   = 3000
)

type eventsHandler struct {
	store   *store.Store
	slots   chan struct{} // capacity = maximum concurrent streams
	clients atomic.Int64
}

func newEventsHandler(s *store.Store, maxClients int) *eventsHandler {
	if maxClients <= 0 {
		maxClients = 1000
	}
	return &eventsHandler{store: s, slots: make(chan struct{}, maxClients)}
}

// syncEvent is the first event of every stream.
type syncEvent struct {
	Changes []store.Change `json:"changes"`
}

func (h *eventsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Bound the number of open streams. Each holds a goroutine and a buffer;
	// without a limit, a reconnect storm could exhaust memory.
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many open event streams", http.StatusServiceUnavailable)
		return
	}
	h.clients.Add(1)
	defer h.clients.Add(-1)

	rc := http.NewResponseController(w)
	// The server's WriteTimeout protects ordinary requests from slow clients.
	// A stream is meant to stay open, so its deadline is cleared here, for this
	// connection only. Heartbeats still detect a dead peer: a write to a closed
	// connection fails and the handler returns.
	_ = rc.SetWriteDeadline(time.Time{})

	hdr := w.Header()
	hdr.Set("Content-Type", "text/event-stream")
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("Connection", "keep-alive")
	hdr.Set("X-Accel-Buffering", "no") // nginx: do not buffer the stream

	only := sourceFilter(r.URL.Query().Get("sources"))
	var after uint64
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		after, _ = strconv.ParseUint(id, 10, 64)
	}

	// SUBSCRIBE FIRST, THEN READ THE CURRENT STATE. In the other order a
	// change landing between the two would be in neither.
	sub := h.store.Changes().Subscribe(streamBuffer)
	defer sub.Unsubscribe()

	var sent uint64
	changes := make([]store.Change, 0, 128)
	for _, c := range h.store.Versions() {
		if c.Version > after && only.has(c.Source) {
			changes = append(changes, c)
		}
		if c.Version > sent {
			sent = c.Version
		}
	}
	if sent < after {
		// The client knows a version this server has not reached: this
		// replica restarted, or the client was talking to another one.
		// Versions are not comparable then, so send everything.
		changes = changes[:0]
		for _, c := range h.store.Versions() {
			if only.has(c.Source) {
				changes = append(changes, c)
			}
		}
	}

	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprintf(w, "retry: %d\n\n", streamRetryMS); err != nil {
		return
	}
	if err := writeEvent(w, "sync", sent, syncEvent{Changes: changes}); err != nil {
		return
	}
	_ = rc.Flush()

	heartbeat := time.NewTicker(streamHeartbeat)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.Lagged:
			_ = writeEvent(w, "resync", sent, struct{}{})
			_ = rc.Flush()
			return
		case c := <-sub.C:
			// The sync event already covered everything up to `sent`.
			if c.Version <= sent || !only.has(c.Source) {
				continue
			}
			sent = c.Version
			if err := writeEvent(w, "change", c.Version, c); err != nil {
				return
			}
			_ = rc.Flush()
		case <-heartbeat.C:
			// A comment line: ignored by EventSource, keeps proxies from
			// closing an idle connection, and detects a dead client.
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}

// Clients reports the number of open streams (for /metrics).
func (h *eventsHandler) Clients() int64 { return h.clients.Load() }

func writeEvent(w http.ResponseWriter, name string, id uint64, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\nid: %d\ndata: %s\n\n", name, id, data)
	return err
}

// filter is the optional ?sources= list. Empty means every source.
type filter map[string]bool

func sourceFilter(q string) filter {
	if strings.TrimSpace(q) == "" {
		return nil
	}
	f := filter{}
	for _, s := range splitList(q) {
		f[s] = true
	}
	return f
}

func (f filter) has(source string) bool { return f == nil || f[source] }
