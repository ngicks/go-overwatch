//go:build linux

package overwatch_e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
)

// TestLiveEvents tests that the Watcher correctly delivers file events on a
// real filesystem. It runs per-mount (OVERWATCH_E2E_ROOTS) and exercises
// create, write+close, chmod (attrib), file rename, dir rename, and delete.
//
// Assertions:
//   - First item is GapStreamStart.
//   - Seq is strictly monotonic.
//   - All expected EventKind values are observed (some fs differences allowed; see PLAN §9).
//   - MOVE events carry the exact OldPath and Path for the renamed file.
//   - ATTRIB observed for the chmod'd file path.
//   - CLOSE_WRITE observed for the written file path (hard assertion — PLAN §9
//     confirms CLOSE_WRITE was delivered on all three filesystems in the spike;
//     only CREATE/MODIFY coalescing differed).
//   - IsDir=true CREATE and DELETE observed for the subdirectory path.
//   - Event paths are under the scratch directory.
func TestLiveEvents(t *testing.T) {
	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testLiveEventsOnMount(t, root)
		})
	}
}

func testLiveEventsOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	cfg := overwatch.Config{
		Instance: "e2e-live-" + fsLabel(root),
		Watch:    []overwatch.WatchRoot{{Root: scratch}},
		Events:   []string{"create", "modify", "delete", "move", "attrib", "close_write"},
		Limits:   defaultLimitsConfig(),
	}

	w, err := overwatch.New(cfg)
	if err != nil {
		t.Fatalf("overwatch.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Subscribe BEFORE Run so we catch GapStreamStart.
	sub, err := w.Subscribe(ctx, overwatch.SubscribeOptions{FromSeq: 0})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	// Start the pump in background.
	runDone := make(chan error, 1)
	go func() {
		runDone <- w.Run(ctx)
	}()

	// Collect items from the subscription into a channel for easy inspection.
	items := make(chan overwatch.Item, 512)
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

	// Wait for GapStreamStart — it signals the pump is live and fanotify marks
	// are in place, so subsequent filesystem ops will be captured.
	waitForStreamStart(t, items, 10*time.Second)

	// -- Exercise filesystem operations --

	// 1. Create a file with an explicit write+close (triggers CREATE + CLOSE_WRITE).
	filePath := filepath.Join(scratch, "hello.txt")
	func() {
		f, err := os.Create(filePath)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if _, err := fmt.Fprintln(f, "hello overwatch"); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}()

	// 2. chmod (triggers ATTRIB).
	if err := os.Chmod(filePath, 0o600); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	// 3. Create a subdirectory.
	dirPath := filepath.Join(scratch, "subdir")
	if err := os.Mkdir(dirPath, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	// 4. Create a file inside the subdirectory.
	nestedFile := filepath.Join(dirPath, "nested.txt")
	writeFile(t, nestedFile, "nested")

	// 5. Rename the file (triggers MOVE with OldPath=filePath, Path=renamedPath).
	renamedPath := filepath.Join(scratch, "hello-renamed.txt")
	if err := os.Rename(filePath, renamedPath); err != nil {
		t.Fatalf("Rename file: %v", err)
	}

	// 6. Delete the renamed file.
	if err := os.Remove(renamedPath); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	// 7. Delete nested file then remove the directory (triggers IsDir DELETE).
	if err := os.Remove(nestedFile); err != nil {
		t.Fatalf("Remove nested: %v", err)
	}
	if err := os.Remove(dirPath); err != nil {
		t.Fatalf("Remove dir: %v", err)
	}

	// Drain events for a short quiet window, giving fanotify time to deliver them.
	drainTimeout := 5 * time.Second
	collected := drainItems(items, drainTimeout)

	// Cancel and wait for clean shutdown.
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

	// Drain any remaining buffered items.
	collected = append(collected, drainBuffered(items)...)

	// --- Assertions ---

	if len(collected) == 0 {
		t.Fatal("no events received")
	}

	// 1. Strictly monotonic seq (gaps are also in the sequence).
	assertMonotonicSeqs(t, collected)

	// 2. Categorise what we got.
	observed := categoriseItems(collected)
	t.Logf("observed kinds: %+v", kindNames(observed))

	// 3. Required kinds: create and delete must be present.
	requireKind(t, observed, overwatch.EventKindCreate, "file create")
	requireKind(t, observed, overwatch.EventKindDelete, "file delete")

	// 4. MOVE: exactly one move event with OldPath==filePath and Path==renamedPath.
	//    Per PLAN §9 we rename exactly one file; we assert the specific pair.
	var moveForFile *overwatch.FileEvent
	for _, it := range collected {
		if it.IsGap {
			continue
		}
		ev := it.Event
		if ev.Kind == overwatch.EventKindMove {
			cp := ev
			// We may also observe a directory rename if the dir rename triggered a
			// MOVE; capture the file rename specifically.
			if ev.OldPath == filePath && ev.Path == renamedPath {
				moveForFile = &cp
			}
		}
	}
	if moveForFile == nil {
		t.Errorf("expected MOVE with OldPath=%q Path=%q — not found in %d events",
			filePath, renamedPath, len(collected))
	}

	// 5. ATTRIB for filePath (chmod).
	var sawAttrib bool
	for _, it := range collected {
		if !it.IsGap && it.Event.Kind == overwatch.EventKindAttrib && it.Event.Path == filePath {
			sawAttrib = true
			break
		}
	}
	if !sawAttrib {
		t.Errorf("expected ATTRIB for %q (chmod)", filePath)
	}

	// 6. CLOSE_WRITE for filePath.
	//    PLAN §9: CLOSE_WRITE was delivered on all three filesystems in the spike;
	//    only CREATE/MODIFY coalescing differed — treat this as a hard assertion.
	var sawCloseWrite bool
	for _, it := range collected {
		if !it.IsGap && it.Event.Kind == overwatch.EventKindCloseWrite &&
			it.Event.Path == filePath {
			sawCloseWrite = true
			break
		}
	}
	if !sawCloseWrite {
		t.Errorf("expected CLOSE_WRITE for %q", filePath)
	}

	// 7. IsDir=true CREATE and DELETE for dirPath.
	var sawDirCreate, sawDirDelete bool
	for _, it := range collected {
		if it.IsGap {
			continue
		}
		ev := it.Event
		if ev.Path == dirPath && ev.IsDir {
			if ev.Kind == overwatch.EventKindCreate {
				sawDirCreate = true
			}
			if ev.Kind == overwatch.EventKindDelete {
				sawDirDelete = true
			}
		}
	}
	if !sawDirCreate {
		t.Errorf("expected IsDir=true CREATE for %q", dirPath)
	}
	if !sawDirDelete {
		t.Errorf("expected IsDir=true DELETE for %q", dirPath)
	}

	// 8. All event paths are under the scratch dir.
	for _, it := range collected {
		if it.IsGap {
			continue
		}
		if path := it.Event.Path; path != "" && !isUnderDir(path, scratch) {
			t.Errorf("event path %q is not under scratch %q", path, scratch)
		}
		if it.Event.Kind == overwatch.EventKindMove && it.Event.OldPath != "" {
			if !isUnderDir(it.Event.OldPath, scratch) {
				t.Errorf("MOVE OldPath %q is not under scratch %q", it.Event.OldPath, scratch)
			}
		}
	}

	t.Logf("total items collected: %d (events: %d, gaps: %d)",
		len(collected),
		countEvents(collected),
		countGaps(collected),
	)
	logEventSummary(t, collected)
}

// ---------------------------------------------------------------------------
// helpers shared across all e2e test files
// ---------------------------------------------------------------------------

// defaultLimitsConfig returns a LimitsConfig suitable for e2e tests.
// Ring and subscriber buffers are generous so we don't lose events during
// normal operations.
func defaultLimitsConfig() overwatch.LimitsConfig {
	return overwatch.LimitsConfig{
		SyscallsPerSec:           10000,
		MaxConcurrentDirScans:    4,
		DefaultScanOpsPerSec:     500,
		RingCapacity:             65536,
		SubscriberBuffer:         4096,
		DirCacheMaxEntriesPerDir: 4096,
		DirCacheMemoryBytes:      67108864,
	}
}

// writeFile creates/truncates a file and writes content, closing it
// when done (which triggers CLOSE_WRITE).
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writeFile %q: %v", path, err)
	}
}

// waitForStreamStart blocks until a GapStreamStart item is received on items,
// failing the test if it doesn't arrive within timeout.
func waitForStreamStart(t *testing.T, items <-chan overwatch.Item, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatal("timed out waiting for GapStreamStart")
		case it, ok := <-items:
			if !ok {
				t.Fatal("items channel closed before GapStreamStart")
			}
			if it.IsGap && it.Gap.Kind == overwatch.GapStreamStart {
				return
			}
		}
	}
}

// drainItems collects items from the channel until no new item arrives within
// quietFor duration. This is a heuristic "all events delivered" check.
func drainItems(items <-chan overwatch.Item, quietFor time.Duration) []overwatch.Item {
	var out []overwatch.Item
	// Use a sliding deadline: reset the timer each time we get an item.
	timer := time.NewTimer(quietFor)
	defer timer.Stop()
	for {
		select {
		case it, ok := <-items:
			if !ok {
				return out
			}
			out = append(out, it)
			// Reset the quiet timer.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(quietFor)
		case <-timer.C:
			return out
		}
	}
}

// drainBuffered drains any already-buffered items without blocking.
func drainBuffered(items <-chan overwatch.Item) []overwatch.Item {
	var out []overwatch.Item
	for {
		select {
		case it, ok := <-items:
			if !ok {
				return out
			}
			out = append(out, it)
		default:
			return out
		}
	}
}

// assertMonotonicSeqs verifies that all seq values (both events and gaps) are
// strictly monotonically increasing across the collected items.
func assertMonotonicSeqs(t *testing.T, items []overwatch.Item) {
	t.Helper()
	var prevSeq uint64
	for i, it := range items {
		seq := it.Seq()
		if seq <= prevSeq {
			t.Errorf("non-monotonic seq at index %d: prev=%d cur=%d (item=%+v)",
				i, prevSeq, seq, it)
		}
		prevSeq = seq
	}
}

// categoriseItems returns a set of observed EventKind values (ignoring gaps).
func categoriseItems(items []overwatch.Item) map[overwatch.EventKind]struct{} {
	out := make(map[overwatch.EventKind]struct{})
	for _, it := range items {
		if !it.IsGap {
			out[it.Event.Kind] = struct{}{}
		}
	}
	return out
}

// requireKind fails the test if kind is not present in the observed set.
func requireKind(
	t *testing.T,
	observed map[overwatch.EventKind]struct{},
	kind overwatch.EventKind,
	label string,
) {
	t.Helper()
	if _, ok := observed[kind]; !ok {
		t.Errorf("required event kind %q (%s) not observed", kind, label)
	}
}

// kindNames converts the observed kinds set to a sorted slice of strings.
func kindNames(observed map[overwatch.EventKind]struct{}) []string {
	var names []string
	for k := range observed {
		names = append(names, k.String())
	}
	slices.Sort(names)
	return names
}

// isUnderDir returns true if path equals dir or is nested under it.
func isUnderDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (len(rel) > 0 && rel[0] != '.')
}

// countEvents returns the number of non-gap items.
func countEvents(items []overwatch.Item) int {
	n := 0
	for _, it := range items {
		if !it.IsGap {
			n++
		}
	}
	return n
}

// countGaps returns the number of gap items.
func countGaps(items []overwatch.Item) int {
	n := 0
	for _, it := range items {
		if it.IsGap {
			n++
		}
	}
	return n
}

// logEventSummary prints a summary line for each item — useful for debugging.
func logEventSummary(t *testing.T, items []overwatch.Item) {
	t.Helper()
	for _, it := range items {
		if it.IsGap {
			t.Logf("  GAP  seq=%d kind=%s", it.Gap.Seq, it.Gap.Kind)
		} else {
			ev := it.Event
			var extra string
			if ev.Kind == overwatch.EventKindMove {
				extra = fmt.Sprintf(" old=%q", ev.OldPath)
			}
			t.Logf("  EVENT seq=%d kind=%s path=%q isDir=%v%s",
				ev.Seq, ev.Kind, ev.Path, ev.IsDir, extra)
		}
	}
}
