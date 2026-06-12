package overwatch

import (
	"context"
	"sync"
	"testing"
	"time"
)

// collectN drains exactly n items from sub.Events() and returns them.
// It fails the test if the channel closes before n items are collected.
func collectN(t *testing.T, ctx context.Context, sub *Subscription, n int) []Item {
	t.Helper()
	var items []Item
	for item, err := range sub.Events() {
		if err != nil {
			t.Fatalf("Events() error after %d items: %v", len(items), err)
		}
		items = append(items, item)
		if len(items) == n {
			return items
		}
	}
	t.Fatalf("Events() closed after %d items, want %d", len(items), n)
	return nil
}

// newTestBroadcaster builds a Broadcaster backed by a fresh ring.
func newTestBroadcaster(ringCap, subBuf int) (*Broadcaster, *Ring) {
	r := NewRing(ringCap)
	b := NewBroadcaster(r, subBuf)
	return b, r
}

// TestBroadcasterLiveFanOut verifies that items published after Subscribe are
// delivered to all current subscribers.
func TestBroadcasterLiveFanOut(t *testing.T) {
	const numSubs = 4
	const numPubs = 8

	b, _ := newTestBroadcaster(64, 32)
	defer b.Close()

	ctx := t.Context()

	subs := make([]*Subscription, numSubs)
	for i := range subs {
		sub, err := b.Subscribe(ctx, 0)
		if err != nil {
			t.Fatalf("Subscribe %d: %v", i, err)
		}
		subs[i] = sub
	}

	if got := b.Count(); got != numSubs {
		t.Fatalf("Count() = %d, want %d", got, numSubs)
	}

	// Publish numPubs items.
	for range numPubs {
		b.Publish(makeFileItem("file"))
	}

	// Each subscriber must receive exactly numPubs items in order.
	for i, sub := range subs {
		items := collectN(t, ctx, sub, numPubs)
		for j, it := range items {
			wantSeq := uint64(j + 1)
			if it.Seq() != wantSeq {
				t.Errorf("sub %d item %d: seq=%d, want %d", i, j, it.Seq(), wantSeq)
			}
		}
	}
}

// TestBroadcasterFromSeqReplayThenTail verifies that a subscriber joining with
// a fromSeq > 0 receives the historical snapshot followed by live items, with
// no duplicates and no gaps in seq, even under concurrent publishes.
// Run with -race.
func TestBroadcasterFromSeqReplayThenTail(t *testing.T) {
	const ringCap = 128
	const prePub = 10  // items published before Subscribe
	const postPub = 10 // items published after Subscribe (concurrently)

	b, _ := newTestBroadcaster(ringCap, 64)
	defer b.Close()

	// Publish prePub items before any subscriber exists.
	for range prePub {
		b.Publish(makeFileItem("pre"))
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Subscribe from seq 1 — should see all prePub items plus postPub live ones.
	sub, err := b.Subscribe(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	// Publish postPub more items concurrently with the consumer goroutine.
	var wg sync.WaitGroup
	wg.Go(func() {
		for range postPub {
			b.Publish(makeFileItem("post"))
		}
	})

	total := prePub + postPub
	items := collectN(t, ctx, sub, total)

	wg.Wait()

	// Verify no duplicates or missing seqs in [1..total].
	for i, it := range items {
		wantSeq := uint64(i + 1)
		if it.Seq() != wantSeq {
			t.Errorf("item[%d]: seq=%d, want %d (no dup/gap)", i, it.Seq(), wantSeq)
		}
	}
}

// TestBroadcasterRingEvictedGap verifies that subscribing with a fromSeq older
// than the ring tail prepends a GapRingEvicted marker followed by the retained items.
func TestBroadcasterRingEvictedGap(t *testing.T) {
	const ringCap = 4

	b, _ := newTestBroadcaster(ringCap, 32)
	defer b.Close()

	// Publish ringCap+2 items so that seqs 1 and 2 are evicted; tail = 3.
	for range ringCap + 2 {
		b.Publish(makeFileItem("file"))
	}

	ctx := t.Context()

	// fromSeq=1 is older than tail (3) → evicted.
	sub, err := b.Subscribe(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	// Expect: [GapRingEvicted, item@3, item@4, item@5, item@6]
	items := collectN(t, ctx, sub, 1+ringCap)

	first := items[0]
	if !first.IsGap || first.Gap.Kind != GapRingEvicted {
		t.Errorf("items[0]: want GapRingEvicted, got IsGap=%v Kind=%v", first.IsGap, first.Gap.Kind)
	}
	// Remaining items should be the retained seqs 3..6 in order.
	for i, it := range items[1:] {
		wantSeq := uint64(3 + i) // tail starts at 3
		if it.IsGap {
			t.Errorf("items[%d]: want FileEvent, got gap", i+1)
			continue
		}
		if it.Seq() != wantSeq {
			t.Errorf("items[%d]: seq=%d, want %d", i+1, it.Seq(), wantSeq)
		}
	}
}

// TestBroadcasterSubscriberLagged verifies that a slow subscriber receives a
// GapSubscriberLagged marker when its buffer overflows, while a concurrently
// draining (fast) subscriber on the same broadcaster receives all items with no
// lag.
//
// Design (deterministic, no sleeps, -race safe):
//
//   - subBuf=4, numPubs=8 (twice the buffer).
//   - The fast subscriber drains via a goroutine that signals fastAck after each
//     item it pulls from the channel.  The publish loop sends one item, waits
//     for fastAck, then sends the next.  This guarantees the fast subscriber's
//     buffer is always drained before the next item arrives, preventing it from
//     ever lagging regardless of scheduler ordering.
//   - The slow subscriber is never drained while publishing; its buffer fills
//     after the first subBuf items, forcing subsequent items to be dropped and a
//     GapSubscriberLagged marker to be injected.
//   - After the publish loop the slow subscriber is cancelled and drained.
//
// Assertions:
//
//   - fast subscriber: exactly numPubs non-gap items (seqs 1..numPubs), no lag.
//   - slow subscriber: at least one GapSubscriberLagged; fewer than numPubs
//     total items (some were dropped).
func TestBroadcasterSubscriberLagged(t *testing.T) {
	const subBuf = 4           // intentionally tiny per-subscriber buffer
	const numPubs = subBuf + 4 // publish more than the slow sub can buffer

	b, _ := newTestBroadcaster(256, subBuf)
	defer b.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// slowSub: we hold it open but do NOT drain it while publishing.
	slowCtx, slowCancel := context.WithCancel(ctx)
	slowSub, err := b.Subscribe(slowCtx, 0)
	if err != nil {
		t.Fatal(err)
	}

	// fastSub: drained one item at a time; goroutine sends on fastAck after
	// each receive so the publish loop can gate the next publish on delivery.
	fastCtx, fastCancel := context.WithCancel(ctx)
	defer fastCancel()
	fastSub, err := b.Subscribe(fastCtx, 0)
	if err != nil {
		t.Fatal(err)
	}

	fastAck := make(chan Item, 1) // capacity 1 to avoid blocking the drain goroutine
	fastDone := make(chan struct{})
	fastItems := make([]Item, 0, numPubs)
	go func() {
		defer close(fastDone)
		received := 0 // goroutine-local: fastItems belongs to the main goroutine
		for item, err := range fastSub.Events() {
			if err != nil {
				return
			}
			fastAck <- item
			received++
			if received == numPubs {
				// Received everything; cancel the subscription so Events() exits.
				fastCancel()
			}
		}
	}()

	// Lock-step publish: send one item, wait for the fast subscriber to pull it
	// from its channel (via fastAck), then send the next. This makes it
	// impossible for the fast subscriber to lag regardless of scheduling.
	// The slow subscriber is never drained, so it will fill and receive a lag
	// marker.
	for range numPubs {
		b.Publish(makeFileItem("file"))
		// Wait for fast drain before next publish.
		select {
		case it := <-fastAck:
			fastItems = append(fastItems, it)
		case <-ctx.Done():
			t.Fatal("timeout waiting for fast subscriber ack")
		}
	}

	// Wait for the fast goroutine to finish (it exits after fastCancel).
	select {
	case <-fastDone:
	case <-ctx.Done():
		t.Fatal("timeout waiting for fast subscriber goroutine to finish")
	}

	// Cancel the slow subscriber and drain whatever landed in its channel.
	slowCancel()
	slowItems := make([]Item, 0, numPubs*2)
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		for item, err := range slowSub.Events() {
			if err != nil {
				return
			}
			slowItems = append(slowItems, item)
		}
	}()
	select {
	case <-slowDone:
	case <-time.After(2 * time.Second):
		t.Fatal("slow subscriber did not terminate after ctx cancel")
	}

	// Fast subscriber: all numPubs items, no lag gaps.
	if len(fastItems) != numPubs {
		t.Errorf("fast subscriber: got %d items, want %d", len(fastItems), numPubs)
	}
	for i, it := range fastItems {
		wantSeq := uint64(i + 1)
		if it.Seq() != wantSeq {
			t.Errorf("fast subscriber item[%d]: seq=%d, want %d", i, it.Seq(), wantSeq)
		}
		if it.IsGap && it.Gap.Kind == GapSubscriberLagged {
			t.Error("fast subscriber received unexpected GapSubscriberLagged")
		}
	}

	// Slow subscriber: must have at least one GapSubscriberLagged and fewer
	// than numPubs items (demonstrating that events were dropped).
	hasLag := false
	for _, it := range slowItems {
		if it.IsGap && it.Gap.Kind == GapSubscriberLagged {
			hasLag = true
			break
		}
	}
	if !hasLag {
		t.Errorf(
			"slow subscriber: expected GapSubscriberLagged, got %d items (kinds: %v)",
			len(slowItems), gapKinds(slowItems),
		)
	}
	if len(slowItems) >= numPubs {
		t.Errorf(
			"slow subscriber: got %d items (want < %d); no events appear to have been dropped",
			len(slowItems), numPubs,
		)
	}
}

// gapKinds extracts GapKind values from a slice of items for error messages.
func gapKinds(items []Item) []GapKind {
	var kinds []GapKind
	for _, it := range items {
		if it.IsGap {
			kinds = append(kinds, it.Gap.Kind)
		}
	}
	return kinds
}

// TestBroadcasterCtxCancellationTerminates verifies that cancelling the
// context passed to Subscribe causes Events() to terminate and yield a non-nil
// terminal error (context.Canceled).
func TestBroadcasterCtxCancellationTerminates(t *testing.T) {
	b, _ := newTestBroadcaster(16, 8)
	defer b.Close()

	ctx, cancel := context.WithCancel(t.Context())

	sub, err := b.Subscribe(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Publish one item so the subscriber is definitely active.
	b.Publish(makeFileItem("a"))

	done := make(chan struct{})
	var termErr error
	go func() {
		defer close(done)
		for item, err := range sub.Events() {
			if err != nil {
				termErr = err
				return
			}
			_ = item
		}
	}()

	// Cancel the context and wait for the goroutine to finish.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events() did not terminate after ctx cancellation")
	}

	// The terminal error should be context.Canceled.
	if termErr == nil {
		t.Error("expected terminal error from Events() after ctx cancel, got nil")
	}
}

// TestBroadcasterClosePreventsNewSubscribes verifies that Close() marks the
// broadcaster closed and subsequent Subscribe calls return ErrBroadcasterClosed.
func TestBroadcasterClosePreventsNewSubscribes(t *testing.T) {
	b, _ := newTestBroadcaster(8, 4)
	b.Close()

	_, err := b.Subscribe(t.Context(), 0)
	if err != ErrBroadcasterClosed {
		t.Errorf("Subscribe after Close: err=%v, want ErrBroadcasterClosed", err)
	}
}

// TestBroadcasterCloseTerminatesExistingSubs verifies that Close() closes the
// channels of all active subscriptions, causing Events() to terminate.
func TestBroadcasterCloseTerminatesExistingSubs(t *testing.T) {
	b, _ := newTestBroadcaster(16, 8)

	sub, err := b.Subscribe(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, err := range sub.Events() {
			if err != nil {
				return
			}
		}
	}()

	b.Close()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events() did not terminate after Broadcaster.Close()")
	}
}

// TestBroadcasterFromSeqZeroLiveTailOnly verifies that fromSeq=0 subscribes to
// live items only — items published before Subscribe are NOT replayed.
func TestBroadcasterFromSeqZeroLiveTailOnly(t *testing.T) {
	b, _ := newTestBroadcaster(32, 16)
	defer b.Close()

	// Publish 5 items before subscribing.
	for range 5 {
		b.Publish(makeFileItem("pre"))
	}

	ctx := t.Context()

	sub, err := b.Subscribe(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Publish 3 more items after subscribing.
	for range 3 {
		b.Publish(makeFileItem("post"))
	}

	// Collect the 3 live items.
	items := collectN(t, ctx, sub, 3)

	// The seqs should be 6, 7, 8 (the live ones).
	for i, it := range items {
		wantSeq := uint64(6 + i)
		if it.Seq() != wantSeq {
			t.Errorf("item[%d]: seq=%d, want %d", i, it.Seq(), wantSeq)
		}
	}
}

// TestBroadcasterConcurrentPublishNoRace exercises concurrent publishes while
// multiple subscribers drain concurrently, to be run with -race to detect data
// races in the broadcaster / ring path.
//
// Subscriber buffers are sized to hold every published item so no subscriber
// can lag: lag-drop semantics are deliberately out of scope here (covered by
// TestBroadcasterSubscriberLagged); this test must be deterministic.
func TestBroadcasterConcurrentPublishNoRace(t *testing.T) {
	const numSubs = 4
	const numPubs = 256

	b, _ := newTestBroadcaster(numPubs*2, numPubs)
	defer b.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// All subscribers join from seq 0 (live tail).
	subs := make([]*Subscription, numSubs)
	for i := range subs {
		sub, err := b.Subscribe(ctx, 0)
		if err != nil {
			t.Fatalf("Subscribe %d: %v", i, err)
		}
		subs[i] = sub
	}

	// Publish single-goroutine (contract), drain from multiple goroutines.
	// Drain goroutines must not call t.Fatal; they record and the main
	// goroutine asserts after wg.Wait.
	var wg sync.WaitGroup
	seqSets := make([][]uint64, numSubs)
	drainErrs := make([]error, numSubs)
	for i, sub := range subs {
		wg.Go(func() {
			var seqs []uint64
			for item, err := range sub.Events() {
				if err != nil {
					drainErrs[i] = err
					return
				}
				seqs = append(seqs, item.Seq())
				if len(seqs) == numPubs {
					break
				}
			}
			seqSets[i] = seqs
		})
	}

	// Single writer.
	for range numPubs {
		b.Publish(makeFileItem("file"))
	}

	wg.Wait()

	// Every subscriber must have received the same monotonically-increasing seqs.
	for i, seqs := range seqSets {
		if drainErrs[i] != nil {
			t.Errorf("sub %d: drain error after %d items: %v", i, len(seqs), drainErrs[i])
			continue
		}
		if len(seqs) != numPubs {
			t.Errorf("sub %d: got %d items, want %d", i, len(seqs), numPubs)
			continue
		}
		for j, seq := range seqs {
			if seq != uint64(j+1) {
				t.Errorf("sub %d item %d: seq=%d, want %d", i, j, seq, j+1)
			}
		}
	}
}
