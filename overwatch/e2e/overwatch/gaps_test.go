//go:build linux

package overwatch_e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"golang.org/x/sync/errgroup"
)

// TestRestartSemantics verifies that starting a new Watcher on the same
// scratch directory after a prior one has stopped produces a GapStreamStart as
// the first item in the new subscription.  A GapStreamStart signals "daemon
// (re)started; everything before this marker is unknown" — subscribers must
// treat any from_seq they held as stale.
func TestRestartSemantics(t *testing.T) {
	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testRestartSemanticsOnMount(t, root)
		})
	}
}

func testRestartSemanticsOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	// --- Watcher #1: start, generate a few events, stop. ---

	cfg1 := overwatch.Config{
		Instance: "e2e-restart-1-" + fsLabel(root),
		Watch:    []overwatch.WatchRoot{{Root: scratch}},
		Limits:   defaultLimitsConfig(),
	}
	w1, err := overwatch.New(cfg1)
	if err != nil {
		t.Fatalf("watcher1 New: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())

	sub1, err := w1.Subscribe(ctx1, overwatch.SubscribeOptions{})
	if err != nil {
		t.Fatalf("watcher1 Subscribe: %v", err)
	}

	run1Done := make(chan error, 1)
	go func() { run1Done <- w1.Run(ctx1) }()

	// Collect watcher1 items, including GapStreamStart.
	items1 := make(chan overwatch.Item, 256)
	go func() {
		for item, err := range sub1.Events() {
			if err != nil {
				return
			}
			items1 <- item
		}
	}()

	// Wait until watcher1 is live.
	waitForStreamStart(t, items1, 10*time.Second)

	// Generate a few filesystem events.
	for i := range 5 {
		p := filepath.Join(scratch, fmt.Sprintf("file%d.txt", i))
		writeFile(t, p, "data")
	}

	// Give events a moment to flow through, then stop watcher1.
	time.Sleep(200 * time.Millisecond)
	cancel1()

	select {
	case <-run1Done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher1 Run did not return after context cancel")
	}

	// --- Watcher #2: fresh instance on the same scratch dir. ---

	cfg2 := overwatch.Config{
		Instance: "e2e-restart-2-" + fsLabel(root),
		Watch:    []overwatch.WatchRoot{{Root: scratch}},
		Limits:   defaultLimitsConfig(),
	}
	w2, err := overwatch.New(cfg2)
	if err != nil {
		t.Fatalf("watcher2 New: %v", err)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	// Subscribe BEFORE Run to guarantee we receive GapStreamStart.
	sub2, err := w2.Subscribe(ctx2, overwatch.SubscribeOptions{})
	if err != nil {
		t.Fatalf("watcher2 Subscribe: %v", err)
	}

	run2Done := make(chan error, 1)
	go func() { run2Done <- w2.Run(ctx2) }()

	items2 := make(chan overwatch.Item, 256)
	go func() {
		for item, err := range sub2.Events() {
			if err != nil {
				return
			}
			items2 <- item
		}
	}()

	// The very first item from a fresh watcher must be GapStreamStart.
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	select {
	case <-deadline.C:
		t.Fatal("timed out waiting for first item from watcher2")
	case it, ok := <-items2:
		if !ok {
			t.Fatal("watcher2 items channel closed before receiving first item")
		}
		if !it.IsGap || it.Gap.Kind != overwatch.GapStreamStart {
			t.Errorf("watcher2 first item: want GapStreamStart, got IsGap=%v kind=%v",
				it.IsGap, it.Gap.Kind)
		}
	}

	cancel2()
	select {
	case <-run2Done:
	case <-time.After(5 * time.Second):
		t.Error("watcher2 Run did not return after context cancel")
	}
}

// TestRingEvicted verifies that subscribing with a from_seq older than the
// ring's tail (because the ring has overflowed and evicted that seq) yields a
// GapRingEvicted marker before the earliest retained items.
//
// The broadcaster.Subscribe implementation (broadcaster.go) injects
// GapRingEvicted in the snapshot pre-load path when Ring.SnapshotFrom reports
// eviction.  We exercise this by:
//
//  1. Configuring a tiny RingCapacity (16).
//  2. Publishing enough events (via Watcher.Publish) to fill the ring and
//     advance the tail past seq=1.
//  3. Subscribing with FromSeq=1 — that seq is now evicted.
//  4. Asserting the first item received is GapRingEvicted.
func TestRingEvicted(t *testing.T) {
	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testRingEvictedOnMount(t, root)
		})
	}
}

func testRingEvictedOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	const ringCap = 16

	cfg := overwatch.Config{
		Instance: "e2e-evicted-" + fsLabel(root),
		Watch:    []overwatch.WatchRoot{{Root: scratch}},
		Limits: overwatch.LimitsConfig{
			SyscallsPerSec:           10000,
			MaxConcurrentDirScans:    4,
			DefaultScanOpsPerSec:     500,
			RingCapacity:             ringCap,
			SubscriberBuffer:         512,
			DirCacheMaxEntriesPerDir: 4096,
			DirCacheMemoryBytes:      67108864,
		},
	}

	w, err := overwatch.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// We do NOT use Run (fanotify) here — we drive the ring directly via
	// Watcher.Publish so the test is deterministic and unprivileged-compatible
	// (the test still runs because OVERWATCH_E2E=1 and we're root, but the ring
	// path itself does not require fanotify).

	// Publish ringCap+5 items so that seq 1 is definitely evicted.
	for i := range ringCap + 5 {
		w.Publish(overwatch.NewFileEventItem(overwatch.FileEvent{
			Kind: overwatch.EventKindCreate,
			Path: filepath.Join(scratch, fmt.Sprintf("file%d.txt", i)),
		}))
	}

	// Verify ring head advanced past seq 1.
	status := w.Status()
	if status.RingTailSeq <= 1 {
		t.Fatalf("ring tail seq = %d, expected > 1 (ring must have evicted seq 1)",
			status.RingTailSeq)
	}

	// FIX 2: create the subscription context with a generous timeout so the
	// Events iterator always terminates — the snapshot is finite and the early
	// len check exits as soon as enough items are collected; if the snapshot
	// delivers fewer than ringCap+1 items the timeout prevents a hang.
	subCtx, subCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer subCancel()

	// Subscribe from seq=1 which is now evicted.
	sub, err := w.Subscribe(subCtx, overwatch.SubscribeOptions{FromSeq: 1})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	// Collect up to ringCap+2 items (snapshot + possible live items).
	// The subscription context timeout ensures this goroutine always exits.
	var collected []overwatch.Item
	eg, _ := errgroup.WithContext(subCtx)
	eg.Go(func() error {
		for item, err := range sub.Events() {
			if err != nil {
				return nil
			}
			collected = append(collected, item)
			// Snapshot has at most ringCap items + the eviction gap marker.
			if len(collected) >= ringCap+1 {
				return nil
			}
		}
		return nil
	})
	_ = eg.Wait()

	if len(collected) == 0 {
		t.Fatal("no items received from subscription with from_seq=1")
	}

	// The first item MUST be GapRingEvicted.
	first := collected[0]
	if !first.IsGap || first.Gap.Kind != overwatch.GapRingEvicted {
		t.Errorf("first item: want GapRingEvicted, got IsGap=%v kind=%v (item=%+v)",
			first.IsGap, first.Gap.Kind, first)
	}

	// Items after the gap should be the retained ring contents in seq order.
	for i, it := range collected[1:] {
		if it.IsGap {
			t.Errorf("items[%d]: want FileEvent, got gap kind=%v", i+1, it.Gap.Kind)
			continue
		}
		if it.Seq() < status.RingTailSeq {
			t.Errorf("items[%d]: seq=%d is below ring tail %d (should have been evicted)",
				i+1, it.Seq(), status.RingTailSeq)
		}
	}

	t.Logf("RingEvicted: tail=%d head=%d, collected %d items (first=%v)",
		status.RingTailSeq, status.RingHeadSeq, len(collected), first.Gap.Kind)
}

// TestSubscriberLagged verifies slow-subscriber isolation: when a subscriber's
// per-subscriber buffer fills up, the broadcaster injects a GapSubscriberLagged
// marker (guaranteed via the reserved extra channel slot — see broadcaster.go
// and PLAN §9 M2 notes) and continues delivering events afterwards.
//
// Design:
//   - Tiny SubscriberBuffer (8).
//   - Subscribe but do NOT consume.
//   - Generate an event storm (200+ operations) via Watcher.Publish.
//   - Start consuming: assert at least one GapSubscriberLagged in the stream.
//   - Once the marker is seen, publish a second batch ("afterlag" events) and
//     assert they are delivered — proving the stream continues after a lag
//     transition (slow consumers harm only themselves; the broadcaster must
//     not deadlock).  Note the first-batch events dropped during the lag are
//     gone by design; only NEW events can demonstrate continued delivery.
func TestSubscriberLagged(t *testing.T) {
	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testSubscriberLaggedOnMount(t, root)
		})
	}
}

func testSubscriberLaggedOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	const subBuf = 8
	const numPublish = 200 // >> subBuf

	cfg := overwatch.Config{
		Instance: "e2e-lagged-" + fsLabel(root),
		Watch:    []overwatch.WatchRoot{{Root: scratch}},
		Limits: overwatch.LimitsConfig{
			SyscallsPerSec:           10000,
			MaxConcurrentDirScans:    4,
			DefaultScanOpsPerSec:     500,
			RingCapacity:             65536,
			SubscriberBuffer:         subBuf,
			DirCacheMaxEntriesPerDir: 4096,
			DirCacheMemoryBytes:      67108864,
		},
	}

	w, err := overwatch.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// FIX 1: give the subscription its own context with a generous timeout,
	// created BEFORE Subscribe. The drain goroutine exits early via the existing
	// lag+len check; the timeout ensures Events() always terminates even if the
	// check is never satisfied. No outer cancel() is called prematurely.
	subCtx, subCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer subCancel()

	// Subscribe but do NOT drain — let the buffer fill.
	sub, err := w.Subscribe(subCtx, overwatch.SubscribeOptions{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	// Flood the broadcaster via Publish.  Since we are not consuming, the
	// subscriber buffer will fill after subBuf items and subsequent items are
	// dropped; a GapSubscriberLagged marker is injected.
	for i := range numPublish {
		w.Publish(overwatch.NewFileEventItem(overwatch.FileEvent{
			Kind: overwatch.EventKindCreate,
			Path: filepath.Join(scratch, fmt.Sprintf("flood%d.txt", i)),
		}))
	}

	// Drain in the background.  The goroutine signals when the lag marker is
	// seen, then keeps consuming until an "afterlag" event (published below,
	// only after the signal) arrives.  The subscription context timeout
	// guarantees it always returns.
	const numAfterLag = 5

	var received []overwatch.Item
	lagSeen := make(chan struct{})
	eg, _ := errgroup.WithContext(subCtx)
	eg.Go(func() error {
		sawLag := false
		for item, err := range sub.Events() {
			if err != nil {
				return nil
			}
			received = append(received, item)
			if !sawLag && item.IsGap && item.Gap.Kind == overwatch.GapSubscriberLagged {
				sawLag = true
				close(lagSeen)
			}
			if sawLag && !item.IsGap && strings.Contains(item.Event.Path, "afterlag") {
				return nil
			}
		}
		return nil
	})

	// Wait for the lag transition, then publish the second batch that proves
	// delivery continues.
	select {
	case <-lagSeen:
		for i := range numAfterLag {
			w.Publish(overwatch.NewFileEventItem(overwatch.FileEvent{
				Kind: overwatch.EventKindCreate,
				Path: filepath.Join(scratch, fmt.Sprintf("afterlag%d.txt", i)),
			}))
		}
	case <-subCtx.Done():
		// No lag marker at all — the assertions below will report it.
	}
	_ = eg.Wait()

	// Must have received at least one GapSubscriberLagged.
	hasLag := false
	lagIdx := -1
	for i, it := range received {
		if it.IsGap && it.Gap.Kind == overwatch.GapSubscriberLagged {
			hasLag = true
			lagIdx = i
			break
		}
	}
	if !hasLag {
		var kinds []string
		for _, it := range received {
			if it.IsGap {
				kinds = append(kinds, it.Gap.Kind.String())
			}
		}
		t.Errorf(
			"expected GapSubscriberLagged; got %d items with gap kinds %v",
			len(received),
			kinds,
		)
	}

	// An event from the post-lag batch must follow the lag marker — the only
	// proof that delivery continues (first-batch events dropped during the lag
	// are gone by design).
	if hasLag {
		var sawAfterLagEvent bool
		for _, it := range received[lagIdx+1:] {
			if !it.IsGap && strings.Contains(it.Event.Path, "afterlag") {
				sawAfterLagEvent = true
				break
			}
		}
		if !sawAfterLagEvent {
			t.Error(
				"no post-lag event after GapSubscriberLagged; stream must continue delivering events",
			)
		}
	}

	// Received fewer items than published — confirms events were dropped.
	if len(received) >= numPublish {
		t.Errorf("received %d items (>= %d published); expected drops due to lag",
			len(received), numPublish)
	}

	t.Logf("SubscriberLagged: published=%d received=%d lagIdx=%d",
		numPublish, len(received), lagIdx)
}

// procFanotifyMaxQueued is the sysctl path for the fanotify kernel queue depth.
const procFanotifyMaxQueued = "/proc/sys/fs/fanotify/max_queued_events"

// lowerFanotifyQueueDepth attempts to read and lower the kernel fanotify queue
// depth to queueDepth, registering a t.Cleanup that restores the original
// value. It returns (true, original) on success, (false, "") if the proc file
// is missing or unwritable.
//
// The cleanup is registered on the parent test (t) so it runs after all
// parallel subtests finish (Go runs parent cleanups after all sub-tests,
// including parallel ones, complete). This ensures the lowered value is
// restored before the next top-level test function starts.
func lowerFanotifyQueueDepth(t *testing.T, queueDepth int) (ok bool, original string) {
	t.Helper()
	raw, err := os.ReadFile(procFanotifyMaxQueued)
	if err != nil {
		t.Logf("lowerFanotifyQueueDepth: read %s: %v — falling back to skip-prone path",
			procFanotifyMaxQueued, err)
		return false, ""
	}
	original = strings.TrimSpace(string(raw))
	if _, err := strconv.Atoi(original); err != nil {
		t.Logf("lowerFanotifyQueueDepth: unexpected content %q in %s: %v",
			original, procFanotifyMaxQueued, err)
		return false, ""
	}
	if err := os.WriteFile(procFanotifyMaxQueued,
		[]byte(strconv.Itoa(queueDepth)), 0o644); err != nil {
		t.Logf("lowerFanotifyQueueDepth: write %s: %v — falling back to skip-prone path",
			procFanotifyMaxQueued, err)
		return false, ""
	}
	t.Cleanup(func() {
		if err := os.WriteFile(procFanotifyMaxQueued, []byte(original), 0o644); err != nil {
			t.Logf("lowerFanotifyQueueDepth cleanup: restore %s to %q: %v",
				procFanotifyMaxQueued, original, err)
		}
	})
	return true, original
}

// TestOverflow tests that a FAN_Q_OVERFLOW kernel queue overflow produces a
// GapOverflow marker in the event stream.
//
// FIX 3: Before spawning parallel per-mount subtests, the test lowers
// /proc/sys/fs/fanotify/max_queued_events to 128 so the burst always overflows
// the queue deterministically. A parent-level t.Cleanup restores the original
// value after all parallel subtests complete (Go guarantees parent cleanups run
// after all subtests). If the proc file is missing or unwritable the test falls
// back to the original skip-prone behaviour.
//
// The test requires Watcher.Run (fanotify) because GapOverflow is only injected
// by the pump when the kernel reports FAN_Q_OVERFLOW.
func TestOverflow(t *testing.T) {
	// Lower the fanotify queue depth before launching parallel subtests.
	// Parent cleanup restores it after all subtests finish.
	const lowQueueDepth = 128
	deterministic, _ := lowerFanotifyQueueDepth(t, lowQueueDepth)

	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testOverflowOnMount(t, root, deterministic)
		})
	}
}

func testOverflowOnMount(t *testing.T, root string, deterministic bool) {
	t.Helper()
	scratch := scratchDir(t, root)

	cfg := overwatch.Config{
		Instance: "e2e-overflow-" + fsLabel(root),
		Watch:    []overwatch.WatchRoot{{Root: scratch}},
		Limits:   defaultLimitsConfig(),
	}

	w, err := overwatch.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sub, err := w.Subscribe(ctx, overwatch.SubscribeOptions{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	runDone := make(chan error, 1)
	go func() { runDone <- w.Run(ctx) }()

	items := make(chan overwatch.Item, 4096)
	collectDone := make(chan struct{})
	go func() {
		defer close(collectDone)
		for item, err := range sub.Events() {
			if err != nil {
				return
			}
			items <- item
		}
	}()

	waitForStreamStart(t, items, 10*time.Second)

	// Generate a burst of creates+deletes across goroutines to flood the kernel
	// fanotify queue. With queue depth lowered to 128, 4 goroutines × 2000 ops
	// (8 000 total) is more than enough to overflow before the pump drains it.
	// Without the lowered queue depth (fallback path) we use more goroutines to
	// at least attempt it on slower hardware.
	goroutines := 4
	opsPerWorker := 2000
	if !deterministic {
		goroutines = 16
		opsPerWorker = 1250 // 20 000 total — best-effort on default queue depth
	}

	burstDir := filepath.Join(scratch, "overflow-burst")
	if err := os.MkdirAll(burstDir, 0o755); err != nil {
		t.Fatalf("MkdirAll burst dir: %v", err)
	}

	eg, _ := errgroup.WithContext(ctx)
	for g := range goroutines {
		eg.Go(func() error {
			for i := range opsPerWorker {
				p := filepath.Join(burstDir, fmt.Sprintf("g%d-f%d.tmp", g, i))
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					// The test is best-effort; ignore individual failures.
					continue
				}
				_ = os.Remove(p)
			}
			return nil
		})
	}
	_ = eg.Wait()

	// Collect for a short window.
	collected := drainItems(items, 3*time.Second)

	cancel()
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Error("Watcher.Run did not return after context cancel")
	}
	select {
	case <-collectDone:
	case <-time.After(2 * time.Second):
	}
	collected = append(collected, drainBuffered(items)...)

	// Look for GapOverflow.
	for _, it := range collected {
		if it.IsGap && it.Gap.Kind == overwatch.GapOverflow {
			t.Logf("GapOverflow observed after %d total items — overflow triggered",
				len(collected))
			return
		}
	}

	// No overflow observed.
	if deterministic {
		// With queue depth lowered to 128 we expect overflow to always occur.
		t.Errorf(
			"GapOverflow not triggered after %d filesystem ops (%d items received) — "+
				"expected overflow with queue depth 128",
			goroutines*opsPerWorker,
			len(collected),
		)
	} else {
		// Fallback path: skip rather than fail (original skip-prone behaviour).
		t.Skipf(
			"GapOverflow not triggered after %d filesystem ops (%d items received) — "+
				"skipping: kernel default queue depth vs continuous pump drain makes "+
				"deterministic overflow unreliable; lower /proc/sys/fs/fanotify/max_queued_events "+
				"to 128 to make this test deterministic.",
			goroutines*opsPerWorker,
			len(collected),
		)
	}
}
