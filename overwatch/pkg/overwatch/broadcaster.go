package overwatch

import (
	"context"
	"errors"
	"iter"
	"sync"
	"time"
)

// ErrBroadcasterClosed is returned by Subscribe when the Broadcaster has
// already been closed.
var ErrBroadcasterClosed = errors.New("broadcaster: closed")

// Broadcaster fans out published Items to an arbitrary number of concurrent
// Subscriptions with per-subscriber bounded buffering and lag isolation.
//
// # Publisher contract
//
// Publish must be called from a single goroutine (same as Ring.Append). It
// appends to the ring and then offers the item to every live subscriber. A
// subscriber whose buffer is full receives a GapSubscriberLagged marker
// instead of the dropped items; consecutive drops are coalesced into a single
// pending lag marker (never duplicated back-to-back).
//
// # Subscribe atomicity
//
// Subscribe atomically snapshots the ring for [fromSeq, head] and registers
// for subsequent live items under the same lock. This guarantees that no item
// published concurrently with Subscribe is either missed or duplicated: the
// subscriber receives the snapshot items first and then exactly the live items
// that were published after the snapshot was taken.
type Broadcaster struct {
	ring   *Ring
	subBuf int

	mu     sync.Mutex
	closed bool
	subs   map[uint64]*subscription
	nextID uint64
}

// NewBroadcaster creates a Broadcaster backed by ring. subscriberBuffer is the
// capacity of each per-subscriber channel; it is used for all subsequent
// Subscribe calls.
func NewBroadcaster(ring *Ring, subscriberBuffer int) *Broadcaster {
	if subscriberBuffer <= 0 {
		panic("broadcaster: subscriberBuffer must be positive")
	}
	return &Broadcaster{
		ring:   ring,
		subBuf: subscriberBuffer,
		subs:   make(map[uint64]*subscription),
	}
}

// Publish appends item to the ring and offers it to every live subscriber.
// Must be called from a single goroutine.
func (b *Broadcaster) Publish(item Item) {
	// Append to ring; the ring stamps the canonical seq into the stored copy.
	seq := b.ring.Append(item)
	// Re-read the stamped item from the ring to forward the canonical copy.
	// SnapshotFrom(seq) returns exactly one item while seq is still retained.
	stamped, _ := b.ring.SnapshotFrom(seq)
	var fwd Item
	if len(stamped) == 1 {
		fwd = stamped[0]
	} else {
		// Fallback: ring capacity is so small the item was already evicted.
		// Stamp the seq manually and forward anyway.
		if item.IsGap {
			item.Gap.Seq = seq
		} else {
			item.Event.Seq = seq
		}
		fwd = item
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.subs {
		s.offer(fwd)
	}
}

// Count returns the number of currently active subscriptions.
func (b *Broadcaster) Count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// Close terminates all active subscriptions and prevents new ones. Subsequent
// calls to Publish are no-ops on the subscriber side (the ring still accepts
// appends). Subsequent calls to Subscribe return ErrBroadcasterClosed.
func (b *Broadcaster) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for id, s := range b.subs {
		s.stop() // closes ch and signals the watcher goroutine
		delete(b.subs, id)
	}
}

// Subscribe creates a new Subscription. fromSeq behaves as in Ring.SnapshotFrom:
//   - 0: live-tail only; no historical replay.
//   - > 0: replay items with seq >= fromSeq that are still in the ring, then
//     continue with live items. If fromSeq is older than the ring tail a
//     GapRingEvicted marker is prepended.
//
// Atomicity guarantee: the ring snapshot and the live registration happen
// while holding b.mu. Publish acquires b.mu only after ring.Append, so:
//   - Any Publish that completes ring.Append before we lock has already
//     incremented ring.count, so SnapshotFrom captures it.
//   - Any Publish that calls ring.Append after we unlock sees this subscriber
//     in b.subs and forwards to it.
//
// This eliminates the missed-event and duplicate-event windows at the
// snapshot/live handoff.
func (b *Broadcaster) Subscribe(
	ctx context.Context, fromSeq uint64,
) (*Subscription, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return nil, ErrBroadcasterClosed
	}

	snapshot, evicted := b.ring.SnapshotFrom(fromSeq)

	id := b.nextID
	b.nextID++

	// Pre-size the channel to hold the snapshot plus the live buffer so that
	// pre-loading the snapshot never blocks. One extra slot beyond itemCap is
	// reserved for a GapSubscriberLagged marker: normal items are refused once
	// itemCap is reached, so the marker enqueue in offer can never fail and a
	// lagging subscriber is guaranteed to learn about its gap.
	itemCap := len(snapshot) + 1 + b.subBuf // +1 for possible eviction gap
	s := &subscription{
		id:      id,
		b:       b,
		ch:      make(chan Item, itemCap+1),
		itemCap: itemCap,
		ctx:     ctx,
		stopped: make(chan struct{}),
	}

	// Pre-load the snapshot into the channel.
	if evicted {
		// Prepend a GapRingEvicted marker before the first retained item.
		var gapSeq uint64
		if len(snapshot) > 0 {
			firstSeq := snapshot[0].Seq()
			if firstSeq > 0 {
				gapSeq = firstSeq - 1
			}
		}
		gap := Item{IsGap: true, Gap: GapMarker{
			Seq:  gapSeq,
			Time: time.Now(),
			Kind: GapRingEvicted,
		}}
		s.ch <- gap
	}
	for _, it := range snapshot {
		s.ch <- it
	}

	b.subs[id] = s

	// Watcher goroutine: deregisters the subscription when ctx is cancelled.
	go func() {
		select {
		case <-ctx.Done():
			b.unsubscribe(id)
		case <-s.stopped:
			// Already stopped (via Close or explicit unsubscribe).
		}
	}()

	return &Subscription{sub: s}, nil
}

// unsubscribe removes a subscription from the map and stops it. Safe to call
// multiple times (idempotent via the stopped channel).
func (b *Broadcaster) unsubscribe(id uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.subs[id]
	if !ok {
		return
	}
	delete(b.subs, id)
	s.stop()
}

// subscription is the internal per-subscriber state.
type subscription struct {
	id  uint64
	b   *Broadcaster
	ch  chan Item
	ctx context.Context

	// itemCap is the number of channel slots normal items may occupy. The
	// channel's real capacity is itemCap+1; the extra slot is reserved for a
	// GapSubscriberLagged marker so its enqueue can never fail (see offer).
	itemCap int

	// stopped is closed exactly once when the subscription is torn down.
	// It signals the watcher goroutine launched in Subscribe to exit.
	stopped chan struct{}
	once    sync.Once

	// offerMu serialises offer calls. Publish holds b.mu while calling
	// offer; concurrent Publish calls do not happen (single-writer contract).
	// The mutex here guards lagPending against a potential future where
	// multiple goroutines call offer (e.g. a test helper).
	offerMu    sync.Mutex
	lagPending bool
}

// stop closes ch and stopped exactly once.
func (s *subscription) stop() {
	s.once.Do(func() {
		close(s.stopped)
		close(s.ch)
	})
}

// offer tries to send item to the subscriber's channel. Normal items may only
// occupy itemCap slots; once that watermark is reached the item is dropped
// and, if no lag marker is already pending, a single GapSubscriberLagged
// marker is enqueued into the reserved extra slot. Because items are refused
// at itemCap and at most one marker is outstanding per lag episode, the marker
// enqueue cannot fail — a lagging subscriber always learns about its gap.
// Consecutive drops are coalesced: lagPending prevents duplicate markers.
//
// lagPending is reset to false on the next successful normal-item delivery,
// meaning the subscriber has drained enough to receive events again.
func (s *subscription) offer(item Item) {
	s.offerMu.Lock()
	defer s.offerMu.Unlock()

	// len(s.ch) only decreases concurrently (the consumer drains; offer is the
	// sole producer, serialised by offerMu), so this check cannot race into an
	// over-full send.
	if len(s.ch) < s.itemCap {
		select {
		case s.ch <- item:
			// Successful delivery. If we were lagging, the subscriber has now
			// drained enough to receive events — reset lag state so future
			// drops inject a fresh marker.
			s.lagPending = false
			return
		default:
			// Unreachable while the single-producer contract holds; fall
			// through to the drop path defensively.
		}
	}

	// Watermark reached: drop item.
	if !s.lagPending {
		s.lagPending = true
		lag := Item{IsGap: true, Gap: GapMarker{
			Seq:  item.Seq(),
			Time: time.Now(),
			Kind: GapSubscriberLagged,
		}}
		select {
		case s.ch <- lag:
		default:
			// Unreachable: the reserved slot guarantees room (see itemCap).
		}
	}
}

// Subscription is a handle to a live event stream created by
// Broadcaster.Subscribe. Its lifetime is bounded by the context passed at
// creation time or by Broadcaster.Close.
//
// subFilters is optionally set by [Watcher.Subscribe] to apply per-subscription
// include/exclude path filtering on top of the global root filters. nil means
// no extra filtering (all items pass). Gap markers always pass regardless.
type Subscription struct {
	sub        *subscription
	subFilters []*Filter // nil = no per-subscription filter
}

// withSubFilters returns a shallow copy of s with the given filters attached.
// It is called by [Watcher.Subscribe] when the caller provides Include/Exclude
// options. The original s returned by [Broadcaster.Subscribe] is discarded.
func (s *Subscription) withSubFilters(filters []*Filter) *Subscription {
	cp := *s
	cp.subFilters = filters
	return &cp
}

// passesSubFilter reports whether item should be forwarded to the subscriber.
// Gap markers always pass. Non-gap items are checked against subFilters if set.
// An empty path (best-effort stale-handle event) passes through unconditionally.
func (s *Subscription) passesSubFilter(item Item) bool {
	if item.IsGap {
		return true
	}
	if len(s.subFilters) == 0 {
		return true
	}
	path := item.Event.Path
	if path == "" {
		return true // best-effort: no path to filter on
	}
	for _, f := range s.subFilters {
		if f.Match(path) {
			return true
		}
	}
	return false
}

// Events returns an iterator over the Items in this subscription's stream.
//
// The iterator yields Items until the channel is closed (context cancelled or
// broadcaster closed). After the channel is drained it yields one final
// (zero-Item, error) pair where error == ctx.Err() (nil on normal close).
//
// If per-subscription filters are set (via [Watcher.Subscribe] options), only
// items that pass those filters are yielded; gap markers always pass through.
//
// If the caller returns false from yield the subscription is deregistered and
// the iterator returns immediately.
func (s *Subscription) Events() iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		for item := range s.sub.ch {
			if !s.passesSubFilter(item) {
				continue
			}
			if !yield(item, nil) {
				s.sub.b.unsubscribe(s.sub.id)
				return
			}
		}
		// Channel is closed; deliver terminal error (nil on normal close).
		yield(Item{}, s.sub.ctx.Err()) //nolint:errcheck
	}
}
