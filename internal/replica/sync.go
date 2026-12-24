package replica

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"geocore/internal/feed"
	"geocore/internal/store"
)

// part is what one Redis key holds: the latest version of one part of one
// source.
type part struct {
	Version  uint64          `json:"v"`
	Snapshot *store.Snapshot `json:"snap,omitempty"`
	Routes   []feed.Route    `json:"routes,omitempty"`
	Elements json.RawMessage `json:"elements,omitempty"`
}

// notice is the pub/sub message: which part has which new version.
type notice struct {
	Kind    store.Kind `json:"kind"`
	Source  string     `json:"source"`
	Version uint64     `json:"version"`
}

func field(kind store.Kind, source string) string { return string(kind) + ":" + source }

func splitField(f string) (store.Kind, string, bool) {
	k, s, ok := strings.Cut(f, ":")
	return store.Kind(k), s, ok
}

// publishScript writes a part ONLY if it is newer than the version Redis
// holds, then records the version and announces it, atomically. A deposed
// leader's late write (lower epoch, so lower version) is a no-op.
var publishScript = redis.NewScript(`
local cur = redis.call('HGET', KEYS[1], ARGV[1])
if cur and tonumber(cur) >= tonumber(ARGV[2]) then
  return 0
end
redis.call('SET', KEYS[2], ARGV[3])
redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
redis.call('PUBLISH', ARGV[4], ARGV[5])
return 1`)

// Publisher copies the leader's store into Redis.
type Publisher struct {
	rdb redis.UniversalClient
	st  *store.Store
	log *slog.Logger

	published, rejected atomic.Uint64
}

// NewPublisher returns a publisher for st.
func NewPublisher(rdb redis.UniversalClient, st *store.Store, log *slog.Logger) *Publisher {
	return &Publisher{rdb: rdb, st: st, log: log}
}

// Stats reports writes accepted and rejected as stale.
func (p *Publisher) Stats() (published, rejected uint64) {
	return p.published.Load(), p.rejected.Load()
}

// Run publishes every change until ctx ends. It starts with a full pass, so
// a new leader immediately writes what it holds.
func (p *Publisher) Run(ctx context.Context) {
	for ctx.Err() == nil {
		sub := p.st.Changes().Subscribe(4096)
		p.publishAll(ctx)
	stream:
		for {
			select {
			case <-ctx.Done():
				sub.Unsubscribe()
				return
			case <-sub.Lagged:
				// Fell behind a burst: start over from current state. Nothing
				// is lost, because the full pass reads the latest of each part.
				p.log.Warn("replica: publisher lagged, republishing all")
				break stream
			case c := <-sub.C:
				p.publish(ctx, c.Kind, c.Source)
			}
		}
		sub.Unsubscribe()
	}
}

func (p *Publisher) publishAll(ctx context.Context) {
	for _, c := range p.st.Versions() {
		p.publish(ctx, c.Kind, c.Source)
	}
}

// publish reads the CURRENT state of one part and writes it. Several queued
// changes for one part therefore write its latest state, and the duplicates
// are rejected by the script as not newer.
func (p *Publisher) publish(ctx context.Context, kind store.Kind, source string) {
	version, ok := p.st.Version(source, kind)
	if !ok {
		return
	}
	pt := part{Version: version}
	switch kind {
	case store.KindPoints:
		snap, _ := p.st.Get(source)
		pt.Version = snap.Version
		pt.Snapshot = &snap
	case store.KindRoutes:
		pt.Routes = p.st.Routes(source)
	case store.KindElements:
		pt.Elements = p.st.Elements(source)
	}
	payload, err := json.Marshal(pt)
	if err != nil {
		p.log.Warn("replica: encode failed", "source", source, "err", err)
		return
	}
	msg, _ := json.Marshal(notice{Kind: kind, Source: source, Version: pt.Version})
	f := field(kind, source)
	n, err := publishScript.Run(ctx, p.rdb, []string{keyVersions, keyPart + f},
		f, strconv.FormatUint(pt.Version, 10), payload, chanChanges, msg).Int()
	if err != nil {
		if ctx.Err() == nil {
			p.log.Warn("replica: publish failed", "part", f, "err", err)
		}
		return
	}
	if n == 1 {
		p.published.Add(1)
	} else {
		p.rejected.Add(1)
	}
}

// Follower mirrors Redis into a serving replica's store.
type Follower struct {
	rdb       redis.UniversalClient
	st        *store.Store
	log       *slog.Logger
	reconcile time.Duration

	mu      sync.Mutex
	applied map[string]uint64

	synced      atomic.Bool
	appliedN    atomic.Uint64
	lastApplyNs atomic.Int64
}

// NewFollower returns a follower that reconciles every interval.
func NewFollower(rdb redis.UniversalClient, st *store.Store, log *slog.Logger, reconcile time.Duration) *Follower {
	if reconcile <= 0 {
		reconcile = 30 * time.Second
	}
	return &Follower{rdb: rdb, st: st, log: log, reconcile: reconcile, applied: map[string]uint64{}}
}

// Synced reports whether the first full reconciliation has completed. A
// replica is not ready to serve before it: it would answer with an empty
// globe.
func (f *Follower) Synced() bool { return f.synced.Load() }

// Stats reports parts applied and the time of the last application.
func (f *Follower) Stats() (applied uint64, last time.Time) {
	ns := f.lastApplyNs.Load()
	if ns == 0 {
		return f.appliedN.Load(), time.Time{}
	}
	return f.appliedN.Load(), time.Unix(0, ns)
}

// Run follows until ctx ends.
func (f *Follower) Run(ctx context.Context) {
	// SUBSCRIBE BEFORE THE FIRST RECONCILE: a change published in between is
	// then in the subscription, the hash, or both, never in neither.
	ps := f.rdb.Subscribe(ctx, chanChanges)
	defer ps.Close()
	// Wait for the server's confirmation, so the subscription is live
	// before the reconcile reads the hash.
	if _, err := ps.Receive(ctx); err != nil {
		if ctx.Err() == nil {
			f.log.Warn("replica: subscribe failed", "err", err)
		}
	}
	ch := ps.Channel()

	f.reconcileAll(ctx)
	f.synced.Store(true)

	ticker := time.NewTicker(f.reconcile)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// The safety net for missed messages: pub/sub delivers at most
			// once, and nothing at all while the connection is down.
			f.reconcileAll(ctx)
		case m, ok := <-ch:
			if !ok {
				return
			}
			var n notice
			if err := json.Unmarshal([]byte(m.Payload), &n); err != nil {
				continue
			}
			f.fetch(ctx, field(n.Kind, n.Source), n.Version)
		}
	}
}

func (f *Follower) reconcileAll(ctx context.Context) {
	versions, err := f.rdb.HGetAll(ctx, keyVersions).Result()
	if err != nil {
		if ctx.Err() == nil {
			f.log.Warn("replica: reconcile failed", "err", err)
		}
		return
	}
	for fld, vs := range versions {
		v, err := strconv.ParseUint(vs, 10, 64)
		if err != nil {
			continue
		}
		f.fetch(ctx, fld, v)
	}
}

// fetch applies a part if Redis has a version newer than the one applied.
func (f *Follower) fetch(ctx context.Context, fld string, version uint64) {
	f.mu.Lock()
	have := f.applied[fld]
	f.mu.Unlock()
	if version <= have {
		return
	}
	raw, err := f.rdb.Get(ctx, keyPart+fld).Bytes()
	if err != nil {
		if !errors.Is(err, redis.Nil) && ctx.Err() == nil {
			f.log.Warn("replica: get failed", "part", fld, "err", err)
		}
		return
	}
	if err := f.apply(fld, raw); err != nil {
		f.log.Warn("replica: apply failed", "part", fld, "err", err)
	}
}

func (f *Follower) apply(fld string, raw []byte) error {
	kind, source, ok := splitField(fld)
	if !ok {
		return fmt.Errorf("bad field %q", fld)
	}
	var pt part
	if err := json.Unmarshal(raw, &pt); err != nil {
		return err
	}
	switch kind {
	case store.KindPoints:
		if pt.Snapshot == nil {
			return fmt.Errorf("points part without snapshot")
		}
		pt.Snapshot.Version = pt.Version
		f.st.Replicate(*pt.Snapshot)
	case store.KindRoutes:
		f.st.ReplicateRoutes(source, pt.Routes, pt.Version)
	case store.KindElements:
		f.st.ReplicateElements(source, pt.Elements, pt.Version)
	default:
		return fmt.Errorf("unknown kind %q", kind)
	}
	f.mu.Lock()
	if pt.Version > f.applied[fld] {
		f.applied[fld] = pt.Version
	}
	f.mu.Unlock()
	f.appliedN.Add(1)
	f.lastApplyNs.Store(time.Now().UnixNano())
	return nil
}
