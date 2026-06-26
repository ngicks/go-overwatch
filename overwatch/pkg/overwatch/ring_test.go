package overwatch

import (
	"sync"
	"testing"
)

// makeFileItem is a test helper that builds a plain FileEvent Item.
func makeFileItem(path string) Item {
	return NewFileEventItem(FileEvent{Kind: EventKindCreate, Path: path})
}

func TestRingEmpty(t *testing.T) {
	r := NewRing(4)

	if got := r.HeadSeq(); got != 0 {
		t.Errorf("HeadSeq on empty ring = %d, want 0", got)
	}
	if got := r.TailSeq(); got != 0 {
		t.Errorf("TailSeq on empty ring = %d, want 0", got)
	}

	items, evicted := r.SnapshotFrom(0)
	if len(items) != 0 || evicted {
		t.Errorf(
			"SnapshotFrom(0) on empty ring: items=%v evicted=%v, want [],false",
			items,
			evicted,
		)
	}

	items, evicted = r.SnapshotFrom(1)
	if len(items) != 0 || evicted {
		t.Errorf(
			"SnapshotFrom(1) on empty ring: items=%v evicted=%v, want [],false",
			items,
			evicted,
		)
	}
}

func TestRingAppendAndSnapshot(t *testing.T) {
	r := NewRing(8)

	for i := 1; i <= 5; i++ {
		seq := r.Append(makeFileItem("file"))
		if uint64(i) != seq {
			t.Fatalf("Append #%d returned seq %d, want %d", i, seq, i)
		}
	}

	if got := r.HeadSeq(); got != 5 {
		t.Errorf("HeadSeq = %d, want 5", got)
	}
	if got := r.TailSeq(); got != 1 {
		t.Errorf("TailSeq = %d, want 1", got)
	}

	// SnapshotFrom(0) should return nothing.
	items, evicted := r.SnapshotFrom(0)
	if len(items) != 0 || evicted {
		t.Errorf("SnapshotFrom(0) = %v, %v; want [],false", items, evicted)
	}

	// SnapshotFrom(1) should return all 5 items.
	items, evicted = r.SnapshotFrom(1)
	if evicted {
		t.Error("SnapshotFrom(1): unexpected evicted=true")
	}
	if len(items) != 5 {
		t.Fatalf("SnapshotFrom(1): len=%d, want 5", len(items))
	}
	for i, it := range items {
		wantSeq := uint64(i + 1)
		if it.Seq() != wantSeq {
			t.Errorf("items[%d].Seq() = %d, want %d", i, it.Seq(), wantSeq)
		}
	}

	// SnapshotFrom(3) should return items 3–5.
	items, evicted = r.SnapshotFrom(3)
	if evicted {
		t.Error("SnapshotFrom(3): unexpected evicted=true")
	}
	if len(items) != 3 {
		t.Fatalf("SnapshotFrom(3): len=%d, want 3", len(items))
	}
	for i, it := range items {
		wantSeq := uint64(i + 3)
		if it.Seq() != wantSeq {
			t.Errorf("items[%d].Seq() = %d, want %d", i, it.Seq(), wantSeq)
		}
	}

	// SnapshotFrom(6) is beyond head — should return empty, not evicted.
	items, evicted = r.SnapshotFrom(6)
	if len(items) != 0 || evicted {
		t.Errorf("SnapshotFrom(6) = %v,%v; want [],false", items, evicted)
	}
}

func TestRingWraparound(t *testing.T) {
	const cap = 4
	r := NewRing(cap)

	// Fill past capacity to force wraparound.
	// After appending 6 items into a cap-4 ring, only seqs 3–6 are retained.
	for i := 1; i <= 6; i++ {
		r.Append(makeFileItem("file"))
	}

	if got := r.HeadSeq(); got != 6 {
		t.Errorf("HeadSeq = %d, want 6", got)
	}
	if got := r.TailSeq(); got != 3 {
		t.Errorf("TailSeq = %d, want 3", got)
	}

	// fromSeq=1 (evicted) should return all retained items + evicted=true.
	items, evicted := r.SnapshotFrom(1)
	if !evicted {
		t.Error("SnapshotFrom(1): expected evicted=true")
	}
	if len(items) != cap {
		t.Fatalf("SnapshotFrom(1): len=%d, want %d", len(items), cap)
	}
	for i, it := range items {
		wantSeq := uint64(i + 3)
		if it.Seq() != wantSeq {
			t.Errorf("items[%d].Seq() = %d, want %d", i, it.Seq(), wantSeq)
		}
	}

	// fromSeq=3 (exactly tail) should return all retained, no eviction.
	items, evicted = r.SnapshotFrom(3)
	if evicted {
		t.Error("SnapshotFrom(3): unexpected evicted=true (fromSeq == tail)")
	}
	if len(items) != cap {
		t.Fatalf("SnapshotFrom(3): len=%d, want %d", len(items), cap)
	}
}

func TestRingEvictionBoundary(t *testing.T) {
	const cap = 4
	r := NewRing(cap)
	for range cap {
		r.Append(makeFileItem("file"))
	}
	// Exactly full: seqs 1–4, tail=1.
	if got := r.TailSeq(); got != 1 {
		t.Fatalf("TailSeq = %d, want 1 (exactly full)", got)
	}
	_, evicted := r.SnapshotFrom(1)
	if evicted {
		t.Error("SnapshotFrom(1) on exactly-full ring: unexpected evicted=true")
	}

	// One more write evicts seq 1; tail becomes 2.
	r.Append(makeFileItem("file"))
	if got := r.TailSeq(); got != 2 {
		t.Fatalf("TailSeq = %d, want 2 after +1 write", got)
	}
	_, evicted = r.SnapshotFrom(1)
	if !evicted {
		t.Error("SnapshotFrom(1) after eviction: expected evicted=true")
	}
	items, evicted := r.SnapshotFrom(2)
	if evicted {
		t.Errorf("SnapshotFrom(2) after eviction: unexpected evicted=true")
	}
	if len(items) != cap {
		t.Errorf("SnapshotFrom(2): len=%d, want %d", len(items), cap)
	}
}

func TestRingSeqsStamped(t *testing.T) {
	r := NewRing(8)
	// Append a gap and a file event; verify seq is stamped on the stored copy.
	r.Append(NewGapItem(GapMarker{Kind: GapStreamStart}))
	r.Append(makeFileItem("x"))

	items, _ := r.SnapshotFrom(1)
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if !items[0].IsGap {
		t.Error("items[0] should be a gap")
	}
	if items[0].Gap.Seq != 1 {
		t.Errorf("gap seq = %d, want 1", items[0].Gap.Seq)
	}
	if items[1].IsGap {
		t.Error("items[1] should not be a gap")
	}
	if items[1].Event.Seq != 2 {
		t.Errorf("event seq = %d, want 2", items[1].Event.Seq)
	}
}

func TestRingConcurrentReadersSmoke(t *testing.T) {
	// Single writer, many concurrent SnapshotFrom readers. Run with -race.
	const cap = 16
	const writes = 512
	const readers = 8

	r := NewRing(cap)

	var wg sync.WaitGroup

	// Launch readers before writing starts.
	for range readers {
		wg.Go(func() {
			for seq := uint64(0); seq <= writes; seq++ {
				items, _ := r.SnapshotFrom(seq)
				// Basic sanity: items must be monotonically increasing.
				prev := uint64(0)
				for _, it := range items {
					if it.Seq() <= prev {
						t.Errorf("non-monotonic seq: %d after %d", it.Seq(), prev)
					}
					prev = it.Seq()
				}
			}
		})
	}

	// Single writer.
	for range writes {
		r.Append(makeFileItem("file"))
	}

	wg.Wait()
}

func TestRingCapacityOne(t *testing.T) {
	r := NewRing(1)
	seq1 := r.Append(makeFileItem("a"))
	seq2 := r.Append(makeFileItem("b"))

	if seq1 != 1 || seq2 != 2 {
		t.Fatalf("seqs = %d, %d; want 1, 2", seq1, seq2)
	}
	// Only the latest item is retained.
	items, evicted := r.SnapshotFrom(1)
	if !evicted {
		t.Error("expected evicted=true for seq=1 with cap=1 after 2 writes")
	}
	if len(items) != 1 || items[0].Seq() != 2 {
		t.Errorf("retained item seq = %d, want 2", items[0].Seq())
	}
	if got := r.TailSeq(); got != 2 {
		t.Errorf("TailSeq = %d, want 2", got)
	}
}
