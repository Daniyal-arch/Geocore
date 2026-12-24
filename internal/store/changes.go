package store

import (
	"sync"
	"sync/atomic"
	"time"
)

// Kind names which part of a source changed. A source can publish points,
// line geometry and a model independently, and a client only refetches the
// part that moved.
type Kind string

const (
	KindPoints   Kind = "points"
	KindRoutes   Kind = "routes"
	KindElements Kind = "elements"
)

// Change is one mutation of the store, as announced to subscribers.
//
// It carries the VERSION, not the data. A subscriber that wants the data asks
// for it with a conditional request; one that is not showing the layer ignores
// the event. Shipping 150,000 points to every open browser on every poll is
// what this design exists to avoid.
type Change struct {
	Source  string    `json:"source"`
	Kind    Kind      `json:"kind"`
	Version uint64    `json:"version"`
	Count   int       `json:"count"`
	Err     string    `json:"error,omitempty"`
	At      time.Time `json:"at"`
}

// Broker fans store changes out to subscribers (the SSE handler, the
// replication publisher, metrics).
//
// PUBLISH NEVER BLOCKS. The poller that calls Set must not wait for the
// slowest browser on the slowest network. Each subscriber has a bounded
// buffer; a subscriber that falls behind is marked as lagged and dropped
// instead of slowing everyone down. That is safe because a change carries
// only a version: a dropped subscriber reconnects and resynchronises from the
// current versions, so nothing is lost except intermediate states nobody needs.
type Broker struct {
	mu     sync.Mutex
	subs   map[*Subscription]struct{}
	lagged atomic.Uint64
}

// Subscription is one subscriber's view of the broker.
type Subscription struct {
	// C delivers changes in publish order.
	C <-chan Change
	// Lagged is closed when the subscriber fell behind and was dropped. The
	// owner should resynchronise (or tell its client to) and unsubscribe.
	Lagged <-chan struct{}

	ch       chan Change
	lagged   chan struct{}
	lagOnce  sync.Once
	broker   *Broker
	closeOne sync.Once
}

// NewBroker returns an empty broker.
func NewBroker() *Broker {
	return &Broker{subs: make(map[*Subscription]struct{})}
}

// Subscribe registers a subscriber with a buffer of buf changes.
func (b *Broker) Subscribe(buf int) *Subscription {
	if buf < 1 {
		buf = 1
	}
	s := &Subscription{
		ch:     make(chan Change, buf),
		lagged: make(chan struct{}),
		broker: b,
	}
	s.C = s.ch
	s.Lagged = s.lagged

	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s
}

// Unsubscribe removes the subscriber. Safe to call more than once.
//
// The data channel is never closed: closing a channel another goroutine may
// still send on panics the process. Removing the subscriber from the map under
// the lock is enough, because Publish only sends while holding that lock.
func (s *Subscription) Unsubscribe() {
	s.closeOne.Do(func() {
		s.broker.mu.Lock()
		delete(s.broker.subs, s)
		s.broker.mu.Unlock()
	})
}

// Publish delivers c to every subscriber without blocking.
func (b *Broker) Publish(c Change) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.subs {
		select {
		case s.ch <- c:
		default:
			// Full buffer: this subscriber is too slow. Mark it once and stop
			// sending to it; its owner resynchronises from versions.
			s.lagOnce.Do(func() {
				close(s.lagged)
				b.lagged.Add(1)
			})
			delete(b.subs, s)
		}
	}
}

// Subscribers reports how many subscribers are attached.
func (b *Broker) Subscribers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// LaggedTotal reports how many subscribers have been dropped for lagging.
func (b *Broker) LaggedTotal() uint64 { return b.lagged.Load() }
