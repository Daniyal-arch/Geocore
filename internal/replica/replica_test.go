package replica

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"geocore/internal/feed"
	"geocore/internal/store"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func setup(t *testing.T) (*miniredis.Miniredis, redis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, rdb
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestLeaderToReplicaEndToEnd(t *testing.T) {
	_, rdb := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	leader := store.New()
	leader.SeedVersions(3 << EpochShift)
	leader.Set("ships", []feed.Point{{ID: "a", Lat: 1, Lon: 2}})
	leader.SetRoutes("cables", []feed.Route{{ID: "r1"}})
	leader.Set("cables", []feed.Point{{ID: "landing"}})
	leader.SetElements("satellites", []byte(`[{"id":1}]`))

	pub := NewPublisher(rdb, leader, quiet)
	go pub.Run(ctx)

	replicaStore := store.New()
	fol := NewFollower(rdb, replicaStore, quiet, time.Hour)
	go fol.Run(ctx)

	eventually(t, "initial sync", func() bool {
		_, ok := replicaStore.Version("satellites", store.KindElements)
		return fol.Synced() && ok
	})
	want, _ := leader.Get("ships")
	got, _ := replicaStore.Get("ships")
	if got.Version != want.Version || got.Count != 1 || got.Version>>EpochShift != 3 {
		t.Fatalf("replica copy %+v, want version %d", got, want.Version)
	}
	if r := replicaStore.Routes("cables"); len(r) != 1 {
		t.Fatalf("routes not replicated: %v", r)
	}

	// A live change arrives through pub/sub, with the leader's version.
	leader.Set("ships", []feed.Point{{ID: "a"}, {ID: "b"}})
	newV, _ := leader.Version("ships", store.KindPoints)
	eventually(t, "live change", func() bool {
		v, _ := replicaStore.Version("ships", store.KindPoints)
		return v == newV
	})
}

func TestReconcileHealsMissedMessages(t *testing.T) {
	_, rdb := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	replicaStore := store.New()
	fol := NewFollower(rdb, replicaStore, quiet, 50*time.Millisecond)
	go fol.Run(ctx)
	eventually(t, "follower start", fol.Synced)

	// Write a part WITHOUT announcing it (the notice goes to a channel
	// nobody reads), as if the message were lost while the subscription was
	// reconnecting. Only the reconcile pass can find it.
	leader := store.New()
	leader.Set("quakes", []feed.Point{{ID: "q"}})
	snap, _ := leader.Get("quakes")
	payload, _ := json.Marshal(part{Version: snap.Version, Snapshot: &snap})
	f := field(store.KindPoints, "quakes")
	if err := publishScript.Run(ctx, rdb, []string{keyVersions, keyPart + f},
		f, snap.Version, payload, "elsewhere", "{}").Err(); err != nil {
		t.Fatal(err)
	}

	eventually(t, "reconcile", func() bool {
		_, ok := replicaStore.Version("quakes", store.KindPoints)
		return ok
	})
}

func TestStaleWritesAreFencedInRedis(t *testing.T) {
	_, rdb := setup(t)
	ctx := context.Background()

	newLeader := store.New()
	newLeader.SeedVersions(5 << EpochShift)
	newLeader.Set("ships", []feed.Point{{ID: "new"}})
	NewPublisher(rdb, newLeader, quiet).publish(ctx, store.KindPoints, "ships")

	// The deposed leader (epoch 4) wakes up and writes.
	oldLeader := store.New()
	oldLeader.SeedVersions(4 << EpochShift)
	oldLeader.Set("ships", []feed.Point{{ID: "old"}, {ID: "older"}})
	old := NewPublisher(rdb, oldLeader, quiet)
	old.publish(ctx, store.KindPoints, "ships")

	if pub, rej := old.Stats(); pub != 0 || rej != 1 {
		t.Fatalf("stale write: published=%d rejected=%d", pub, rej)
	}
	v, _ := rdb.HGet(ctx, keyVersions, field(store.KindPoints, "ships")).Uint64()
	if v>>EpochShift != 5 {
		t.Fatalf("redis holds epoch %d, want 5", v>>EpochShift)
	}
}

func TestLeaseOwnership(t *testing.T) {
	mr, rdb := setup(t)
	ctx := context.Background()
	a, b := NewLease(rdb, time.Second), NewLease(rdb, time.Second)

	if ok, _ := a.TryAcquire(ctx); !ok {
		t.Fatal("a must acquire a free lease")
	}
	if ok, _ := b.TryAcquire(ctx); ok {
		t.Fatal("b must not acquire a held lease")
	}
	if ok, _ := b.Renew(ctx); ok {
		t.Fatal("a non-owner must not renew")
	}
	_ = b.Release(ctx) // must not release a's lease
	if ok, _ := a.Renew(ctx); !ok {
		t.Fatal("owner renew failed")
	}

	mr.FastForward(2 * time.Second) // a stops renewing: the lease expires
	if ok, _ := b.TryAcquire(ctx); !ok {
		t.Fatal("b must take over an expired lease")
	}
	if ok, _ := a.Renew(ctx); ok {
		t.Fatal("the old owner must not renew a lease it lost")
	}

	e1, _ := NextEpoch(ctx, rdb)
	e2, _ := NextEpoch(ctx, rdb)
	if e2 <= e1 {
		t.Fatalf("epochs must increase: %d then %d", e1, e2)
	}
}

func TestElectionFailover(t *testing.T) {
	_, rdb := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var leaders, lastEpoch atomic.Int64
	run := func(ctx context.Context, lease *Lease) {
		_ = RunElection(ctx, lease, quiet, func(lctx context.Context, epoch uint64) {
			leaders.Add(1)
			lastEpoch.Store(int64(epoch))
			<-lctx.Done()
			leaders.Add(-1)
		})
	}

	aCtx, stopA := context.WithCancel(ctx)
	go run(aCtx, NewLease(rdb, 300*time.Millisecond))
	eventually(t, "first leader", func() bool { return leaders.Load() == 1 })
	first := lastEpoch.Load()

	go run(ctx, NewLease(rdb, 300*time.Millisecond))
	time.Sleep(400 * time.Millisecond)
	if n := leaders.Load(); n != 1 {
		t.Fatalf("%d leaders at once", n)
	}

	stopA() // the leader shuts down and releases its lease
	eventually(t, "failover", func() bool { return leaders.Load() == 1 && lastEpoch.Load() > first })
}
