// Package replica scales geocore out: one poller, many API replicas, Redis
// between them.
//
// THE PROBLEM
// Every upstream must be polled ONCE, whatever the number of servers. Running
// two copies of the single-process design doubles the load on volunteer-run
// APIs and gets the service rate-limited. Reads, on the other hand, should
// scale with traffic.
//
// THE SHAPE
//
//		pollers (1 leader + standbys) --writes--> Redis <--reads-- API replicas
//		                                   |                         ^
//		                                   +-------- pub/sub --------+
//
//	  - Leader election by lease: SET NX PX on one key, renewed on a timer.
//	    Standbys keep trying; one takes over within one lease TTL of a crash.
//	  - Every election increments an EPOCH. The leader's versions carry the
//	    epoch in their high bits, so they are greater than every version of
//	    every earlier leader. A deposed leader that has not noticed yet writes
//	    LOWER versions, which Redis (compare-and-set script) and the replicas
//	    (Store.Replicate) both reject. The epoch is a fencing token.
//	  - Data travels as state, not as a log: the latest version of each part
//	    sits in one key, a hash holds all current versions, and pub/sub only
//	    says "this part has a new version". A replica that missed messages (a
//	    reconnect, a restart) reconciles from the hash. Pub/sub is a latency
//	    optimisation, never the source of truth.
//
// All keys share the hash tag {geocore}, so on Redis Cluster they live in one
// slot and the compare-and-set script can touch them atomically.
package replica

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	keyPrefix   = "geocore:{geocore}:v1:"
	keyLeader   = keyPrefix + "leader"
	keyEpoch    = keyPrefix + "epoch"
	keyVersions = keyPrefix + "versions"
	keyPart     = keyPrefix + "part:" // + kind + ":" + source
	chanChanges = keyPrefix + "changes"

	// EpochShift places the epoch above 32 bits of per-term sequence. The
	// result stays below 2^53 for two million elections, which matters: Lua
	// in Redis and JavaScript in the browser both hold numbers as doubles.
	EpochShift = 32
)

// Lease is a leader lock with an owner id and a TTL.
type Lease struct {
	rdb redis.UniversalClient
	id  string
	ttl time.Duration
}

// NewLease returns a lease identified by a random owner id.
func NewLease(rdb redis.UniversalClient, ttl time.Duration) *Lease {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return &Lease{rdb: rdb, id: hex.EncodeToString(b), ttl: ttl}
}

// ID is this lease holder's owner id.
func (l *Lease) ID() string { return l.id }

// TryAcquire takes the lease if nobody holds it.
func (l *Lease) TryAcquire(ctx context.Context) (bool, error) {
	return l.rdb.SetNX(ctx, keyLeader, l.id, l.ttl).Result()
}

// Renewal and release must check ownership and act in ONE step. A plain
// GET followed by PEXPIRE could extend a lease that expired and was taken by
// another process in between.
var (
	renewScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0`)
	releaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0`)
)

// Renew extends the lease if this process still holds it.
func (l *Lease) Renew(ctx context.Context) (bool, error) {
	n, err := renewScript.Run(ctx, l.rdb, []string{keyLeader}, l.id, l.ttl.Milliseconds()).Int()
	return n == 1, err
}

// Release gives the lease up if this process holds it, so a standby can
// take over at once instead of waiting for the TTL.
func (l *Lease) Release(ctx context.Context) error {
	return releaseScript.Run(ctx, l.rdb, []string{keyLeader}, l.id).Err()
}

// NextEpoch returns a new, strictly increasing election epoch.
func NextEpoch(ctx context.Context, rdb redis.UniversalClient) (uint64, error) {
	n, err := rdb.Incr(ctx, keyEpoch).Uint64()
	if err != nil {
		return 0, err
	}
	return n, nil
}

// RunElection competes for leadership until ctx ends. While this process
// leads, lead runs with a context that is cancelled the moment leadership is
// lost or cannot be confirmed. lead must return when its context ends.
//
// STEP DOWN BEFORE THE LEASE CAN EXPIRE. If renewals fail (Redis unreachable,
// a long GC pause), the leader stops working once the last confirmed renewal
// is older than the TTL minus a margin, which is before any standby can
// acquire the lease. The epoch fencing covers whatever slips through anyway.
func RunElection(ctx context.Context, lease *Lease, log *slog.Logger,
	lead func(ctx context.Context, epoch uint64)) error {

	every := lease.ttl / 3
	margin := lease.ttl / 4
	for {
		if ctx.Err() != nil {
			return nil
		}
		ok, err := lease.TryAcquire(ctx)
		if err != nil || !ok {
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Warn("election: acquire failed", "err", err)
			}
			if !sleep(ctx, every) {
				return nil
			}
			continue
		}

		epoch, err := NextEpoch(ctx, lease.rdb)
		if err != nil {
			log.Warn("election: epoch failed, releasing", "err", err)
			_ = lease.Release(context.WithoutCancel(ctx))
			if !sleep(ctx, every) {
				return nil
			}
			continue
		}
		log.Info("election: leading", "epoch", epoch, "owner", lease.ID())

		lctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			lead(lctx, epoch)
		}()

		lastRenew := time.Now()
		ticker := time.NewTicker(every)
	leading:
		for {
			select {
			case <-ctx.Done():
				break leading
			case <-done:
				break leading
			case <-ticker.C:
				ok, err := lease.Renew(ctx)
				switch {
				case err == nil && ok:
					lastRenew = time.Now()
				case err == nil && !ok:
					log.Warn("election: lease lost to another owner", "epoch", epoch)
					break leading
				default:
					log.Warn("election: renew failed", "err", err)
					if time.Since(lastRenew) > lease.ttl-margin {
						log.Warn("election: cannot confirm lease, stepping down", "epoch", epoch)
						break leading
					}
				}
			}
		}
		ticker.Stop()
		cancel()
		<-done
		_ = lease.Release(context.WithoutCancel(ctx))
		log.Info("election: stopped leading", "epoch", epoch)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
