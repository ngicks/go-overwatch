package overwatch

import "sync"

// Ring is a fixed-capacity in-memory circular buffer of Items with
// monotonically increasing sequence numbers.
//
// # Writer contract
//
// Append must be called from a single goroutine only. All Ring methods are
// safe for concurrent calls by any number of readers alongside that single
// writer, but two concurrent calls to Append produce a data race. The ring
// does not enforce this restriction at runtime; the caller (the engine's event
// pump) is responsible for serialising writes.
//
// # Sequence numbering
//
// The first Append call assigns seq = 1. Seq 0 is reserved as the sentinel
// meaning "start of live tail" (fromSeq = 0 in SnapshotFrom).
type Ring struct {
	mu       sync.RWMutex
	buf      []Item // pre-allocated, length == capacity
	capacity uint64
	count    uint64 // total items ever appended (monotonically increasing)
	// head is the index of the slot that will be written next.
	head uint64
}

// NewRing returns a Ring with the given capacity. capacity must be > 0.
func NewRing(capacity int) *Ring {
	if capacity <= 0 {
		panic("ring: capacity must be positive")
	}
	return &Ring{
		buf:      make([]Item, capacity),
		capacity: uint64(capacity),
	}
}

// Append assigns the next sequence number to item, stores it in the ring, and
// returns the assigned seq. Must be called from a single goroutine.
func (r *Ring) Append(item Item) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.count++
	seq := r.count
	// Stamp the seq into the appropriate field of the item.
	if item.IsGap {
		item.Gap.Seq = seq
	} else {
		item.Event.Seq = seq
	}

	slot := (r.head) % r.capacity
	r.buf[slot] = item
	r.head = (r.head + 1) % r.capacity

	return seq
}

// HeadSeq returns the sequence number of the most-recently appended item, or 0
// if the ring is empty. "Head" here refers to the logical head of the sequence
// (most recent), consistent with the StatusResponse proto field ring_head_seq.
func (r *Ring) HeadSeq() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.count
}

// TailSeq returns the sequence number of the oldest item still retained in the
// ring, or 0 if the ring is empty. If fewer items than capacity have been
// appended the tail is 1.
func (r *Ring) TailSeq() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.tailSeqLocked()
}

// tailSeqLocked computes TailSeq without acquiring the lock (caller holds it).
func (r *Ring) tailSeqLocked() uint64 {
	if r.count == 0 {
		return 0
	}
	if r.count <= r.capacity {
		return 1
	}
	return r.count - r.capacity + 1
}

// SnapshotFrom returns all items with seq >= fromSeq that are still present in
// the ring.
//
//   - fromSeq == 0: live-tail mode. Returns an empty slice and evicted=false.
//     The caller should register for live items without replaying history.
//   - fromSeq > 0, fromSeq >= TailSeq: returns items with seq in
//     [fromSeq, HeadSeq], evicted=false.
//   - fromSeq > 0, fromSeq < TailSeq: returns ALL currently retained items
//     (from TailSeq onward) and sets evicted=true to signal that
//     [fromSeq, TailSeq-1] were lost. The caller should prepend a
//     GapRingEvicted marker.
//   - Ring is empty: returns nil, false regardless of fromSeq (except 0
//     which always returns nil, false).
func (r *Ring) SnapshotFrom(fromSeq uint64) (items []Item, evicted bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if fromSeq == 0 {
		return nil, false
	}

	if r.count == 0 {
		return nil, false
	}

	tail := r.tailSeqLocked()
	if fromSeq < tail {
		// fromSeq is older than what we hold; return everything we have and
		// signal eviction.
		evicted = true
		fromSeq = tail
	}

	if fromSeq > r.count {
		// fromSeq is newer than anything we have yet (shouldn't happen
		// in practice, but be safe).
		return nil, false
	}

	n := r.count - fromSeq + 1
	items = make([]Item, 0, n)

	for seq := fromSeq; seq <= r.count; seq++ {
		// Map global seq to slot index.
		// seq was placed in slot (seq-1) % capacity (since count==seq at
		// write time and slot = (r.head before increment) which equals
		// (count-1) % capacity).
		slot := (seq - 1) % r.capacity
		items = append(items, r.buf[slot])
	}

	return items, evicted
}
