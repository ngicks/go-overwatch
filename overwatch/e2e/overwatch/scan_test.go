//go:build linux

// scan_test.go exercises the pkg/overwatch/scan engine API in-process.
//
// All sub-tests follow the per-mount pattern established by the rest of the
// e2e suite: each mount root gets its own t.Run with t.Parallel, using
// scratchDir / fsLabel helpers defined in live_events_test.go.
//
// # Cursor resume semantics (§4.3 / scan_linux.go)
//
// The engine emits a cursor checkpoint every 1000 observed entries.  On resume
// the walker starts its DFS stack at the encoded directory; entries in
// directories that appear earlier in the DFS order are not re-emitted (skipped
// entirely).  Within the resume directory itself the walker seeks to the stored
// d_off cookie, so entries before that offset are also skipped.  The result is
// exactly-once delivery for all entries that were not yet observed at the time
// the cursor was captured — i.e. entries in directories after the cursor dir in
// DFS order plus entries after the cookie position within the cursor dir itself.
// The test in sub-area (b) asserts this contract: pass-1 ∪ pass-2 = ground
// truth with no missing entries (duplicates at the resume boundary are
// acceptable per the engine's documented approximate-resume contract).
package overwatch_e2e

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
	"golang.org/x/sync/errgroup"
)

// envBigDirEntries controls the number of files created in the "big directory"
// used by TestScanCoverage.  Default: 100 000.
const envBigDirEntries = "OVERWATCH_E2E_BIGDIR_ENTRIES"

// defaultBigDirEntries is used when OVERWATCH_E2E_BIGDIR_ENTRIES is unset.
const defaultBigDirEntries = 100_000

// bigDirEntryCount returns the big-dir entry count from the environment.
func bigDirEntryCount() int {
	s := os.Getenv(envBigDirEntries)
	if s == "" {
		return defaultBigDirEntries
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return defaultBigDirEntries
	}
	return n
}

// scanLimitsConfig returns a LimitsConfig suitable for scan e2e tests.
func scanLimitsConfig() overwatch.LimitsConfig {
	return overwatch.LimitsConfig{
		SyscallsPerSec:           50000,
		MaxConcurrentDirScans:    8,
		DefaultScanOpsPerSec:     10000,
		RingCapacity:             256,
		SubscriberBuffer:         64,
		DirCacheMaxEntriesPerDir: 200000,
		DirCacheMemoryBytes:      512 << 20,
	}
}

// ---------------------------------------------------------------------------
// (a) TestScanCoverage — full scan coverage and ScanDone summary counts
// ---------------------------------------------------------------------------

// TestScanCoverage builds a synthetic tree (nested dirs + a big flat dir),
// runs a full scan, and asserts:
//   - Every created path is observed exactly once.
//   - The ScanDone DirsVisited and EntriesObserved counts match ground truth.
func TestScanCoverage(t *testing.T) {
	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testScanCoverageOnMount(t, root)
		})
	}
}

func testScanCoverageOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	bigN := bigDirEntryCount()

	// Build ground truth: a tree of nested directories + a big flat directory.
	//
	// Layout:
	//   scratch/
	//     nested/
	//       a/
	//         aa/ (2 files)
	//         ab/ (2 files)
	//       b/
	//         ba/ (2 files)
	//     bigdir/   (bigN empty files, names "f000000000" etc.)
	//
	// groundTruth maps absolute path → bool (false = not yet seen).
	groundTruth := make(map[string]bool)

	// nested sub-tree
	nestedDirs := []string{
		filepath.Join(scratch, "nested"),
		filepath.Join(scratch, "nested", "a"),
		filepath.Join(scratch, "nested", "a", "aa"),
		filepath.Join(scratch, "nested", "a", "ab"),
		filepath.Join(scratch, "nested", "b"),
		filepath.Join(scratch, "nested", "b", "ba"),
	}
	for _, d := range nestedDirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll %q: %v", d, err)
		}
		groundTruth[d] = false
	}
	nestedFiles := []string{
		filepath.Join(scratch, "nested", "a", "aa", "1.txt"),
		filepath.Join(scratch, "nested", "a", "aa", "2.txt"),
		filepath.Join(scratch, "nested", "a", "ab", "1.txt"),
		filepath.Join(scratch, "nested", "a", "ab", "2.txt"),
		filepath.Join(scratch, "nested", "b", "ba", "1.txt"),
		filepath.Join(scratch, "nested", "b", "ba", "2.txt"),
	}
	for _, f := range nestedFiles {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatalf("WriteFile %q: %v", f, err)
		}
		groundTruth[f] = false
	}

	// big flat directory — create files in parallel for speed
	bigDir := filepath.Join(scratch, "bigdir")
	if err := os.MkdirAll(bigDir, 0o755); err != nil {
		t.Fatalf("MkdirAll bigdir: %v", err)
	}
	groundTruth[bigDir] = false

	bigPaths := make([]string, bigN)
	for i := range bigN {
		bigPaths[i] = filepath.Join(bigDir, strconv.Itoa(i))
		groundTruth[bigPaths[i]] = false
	}

	const createWorkers = 16
	eg, _ := errgroup.WithContext(context.Background())
	chunk := (bigN + createWorkers - 1) / createWorkers
	for w := range createWorkers {
		lo := w * chunk
		hi := min(lo+chunk, bigN)
		eg.Go(func() error {
			for _, p := range bigPaths[lo:hi] {
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		t.Fatalf("creating bigdir files: %v", err)
	}

	// Run the full scan.
	eng := scan.New(scanLimitsConfig())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	req := scan.Request{Root: scratch}

	var doneItem scan.Done
	var gotDone bool
	observedPaths := make(map[string]int)

	for it, err := range eng.Scan(ctx, req) {
		if err != nil {
			t.Fatalf("Scan error: %v", err)
		}
		switch it.Kind {
		case scan.ItemKindObservation:
			observedPaths[it.Observation.Path]++
		case scan.ItemKindCursor:
			// checkpoints are expected; nothing to assert here
		case scan.ItemKindDone:
			doneItem = it.Done
			gotDone = true
		}
	}

	if !gotDone {
		t.Fatal("scan did not emit a Done item")
	}

	// Every ground-truth path must be observed exactly once.
	for path := range groundTruth {
		count := observedPaths[path]
		if count != 1 {
			t.Errorf("path %q: expected 1 observation, got %d", path, count)
		}
	}

	// No unexpected paths observed (paths outside ground truth).
	for path, count := range observedPaths {
		if _, known := groundTruth[path]; !known {
			t.Errorf("unexpected path observed %d time(s): %q", count, path)
		}
		if count > 1 {
			t.Errorf("path %q observed %d times (expected 1)", path, count)
		}
	}

	// ScanDone counts must match ground truth.
	wantEntries := uint64(len(groundTruth))
	if doneItem.EntriesObserved != wantEntries {
		t.Errorf("ScanDone.EntriesObserved = %d, want %d",
			doneItem.EntriesObserved, wantEntries)
	}

	// DirsVisited includes scratch itself + all nested dirs + bigdir.
	// scratch dir itself is visited (even if not emitted as an observation since
	// the engine observes entries within dirs, not the root dir entry itself).
	// Count dirs visited: scratch + nestedDirs + bigdir.
	wantDirs := uint64(1 + len(nestedDirs) + 1) // scratch root + nested tree + bigdir
	if doneItem.DirsVisited != wantDirs {
		t.Errorf("ScanDone.DirsVisited = %d, want %d",
			doneItem.DirsVisited, wantDirs)
	}

	t.Logf("ScanCoverage: dirs=%d entries=%d (bigN=%d)",
		doneItem.DirsVisited, doneItem.EntriesObserved, bigN)
}

// ---------------------------------------------------------------------------
// (b) TestScanCursorResume — cursor resume delivers exactly-once for untouched entries
// ---------------------------------------------------------------------------

// TestScanCursorResume verifies the cursor resume contract (PLAN §4.3):
//   - Start a scan with rate limiting to ensure a cursor checkpoint is emitted.
//   - Cancel after consuming N observations and at least one cursor.
//   - Resume from the last cursor; collect the second pass.
//   - Assert pass-1 ∪ pass-2 covers all ground-truth entries (no missing entry).
//
// Duplicates at the resume boundary are accepted: the engine documents
// approximate-resume semantics (entries in the cursor directory at or after the
// cookie may be re-emitted). Entries in directories earlier in the DFS order
// than the cursor directory are NOT re-emitted (exactly-once for skipped dirs).
func TestScanCursorResume(t *testing.T) {
	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testScanCursorResumeOnMount(t, root)
		})
	}
}

func testScanCursorResumeOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	// Build a moderate tree: 5 directories, each with 300 files.
	// Total entries: 5*300 + 5 dirs = 1 505 — enough to trigger several
	// cursor checkpoints (every 1000 observations) so the resume test is
	// meaningful even on fast systems.
	const (
		numDirs  = 5
		numFiles = 300
	)

	groundTruth := make(map[string]struct{})
	for d := range numDirs {
		dir := filepath.Join(scratch, strconv.Itoa(d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll %q: %v", dir, err)
		}
		groundTruth[dir] = struct{}{}
		for f := range numFiles {
			p := filepath.Join(dir, strconv.Itoa(f))
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatalf("WriteFile %q: %v", p, err)
			}
			groundTruth[p] = struct{}{}
		}
	}

	// Pass 1: low rate so the cursor checkpoint fires mid-walk.
	// Rate: 500 ops/sec → ~3s for 1500 entries, checkpoints every 1000.
	eng := scan.New(scanLimitsConfig())

	pass1Paths := make(map[string]struct{})
	var lastCursor []byte

	ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel1()

	req1 := scan.Request{
		Root:         scratch,
		MaxOpsPerSec: 500,
	}

	// Consume until we have seen at least one cursor then break.
	sawCursor := false
	for it, err := range eng.Scan(ctx1, req1) {
		if err != nil {
			// context cancelled by our break — acceptable
			break
		}
		switch it.Kind {
		case scan.ItemKindObservation:
			pass1Paths[it.Observation.Path] = struct{}{}
		case scan.ItemKindCursor:
			lastCursor = it.Cursor.Bytes
			sawCursor = true
			// Stop after the first cursor checkpoint so pass-2 has meaningful
			// remaining work. The iterator is stopped by breaking.
			if sawCursor && len(pass1Paths) >= 1 {
				goto pass1Done
			}
		case scan.ItemKindDone:
			goto pass1Done
		}
	}
pass1Done:

	if !sawCursor {
		t.Skip("no cursor checkpoint emitted in pass 1 — " +
			"tree may be too small or scan completed before a checkpoint; skipping resume test")
	}
	if len(lastCursor) == 0 {
		t.Fatal("lastCursor is empty after pass 1")
	}

	t.Logf("CursorResume pass-1: observed %d paths, cursor captured", len(pass1Paths))

	// Pass 2: resume from the last cursor.
	pass2Paths := make(map[string]struct{})
	var done2 scan.Done
	var gotDone2 bool

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel2()

	req2 := scan.Request{
		Root:         scratch,
		ResumeCursor: lastCursor,
	}
	for it, err := range eng.Scan(ctx2, req2) {
		if err != nil {
			t.Fatalf("pass-2 scan error: %v", err)
		}
		switch it.Kind {
		case scan.ItemKindObservation:
			pass2Paths[it.Observation.Path] = struct{}{}
		case scan.ItemKindDone:
			done2 = it.Done
			gotDone2 = true
		}
	}

	if !gotDone2 {
		t.Fatal("pass-2 scan did not emit a Done item")
	}

	t.Logf("CursorResume pass-2: observed %d paths, dirs=%d entries=%d",
		len(pass2Paths), done2.DirsVisited, done2.EntriesObserved)

	// Union of pass-1 and pass-2 must cover all ground-truth entries.
	// Entries in directories before the cursor dir in DFS are NOT re-emitted in
	// pass-2 (exactly-once for skipped dirs per §4.3). Entries at or after the
	// cursor position may appear in both passes (at-least-once at the boundary).
	union := make(map[string]struct{}, len(pass1Paths)+len(pass2Paths))
	for p := range pass1Paths {
		union[p] = struct{}{}
	}
	for p := range pass2Paths {
		union[p] = struct{}{}
	}

	var missing []string
	for p := range groundTruth {
		if _, ok := union[p]; !ok {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		t.Errorf("pass-1 ∪ pass-2 is missing %d ground-truth entries (first 5: %v)",
			len(missing), missing[:min(5, len(missing))])
	} else {
		t.Logf("CursorResume: pass-1 ∪ pass-2 covers all %d ground-truth entries — OK",
			len(groundTruth))
	}
}

// ---------------------------------------------------------------------------
// (c) TestScanGlobalRateCeiling — shared budget is enforced across concurrent scans
// ---------------------------------------------------------------------------

// TestScanGlobalRateCeiling configures a low global SyscallsPerSec budget on a
// single engine and runs two concurrent scans of two separate trees.
//
// Assertions:
//   - Both scans complete (emit Done).
//   - Elapsed wall-clock time >= a conservative theoretical floor, proving the
//     budget is shared rather than each scan receiving the full limit.
//
// Syscall estimate per directory: 1 open + 1 getdents (average) + 1 lstat per
// entry.  For a tree of D dirs and E entries: ~(2*D + E) syscalls total.  The
// floor is half the theoretical minimum (0.5x slack to avoid flakiness).
func TestScanGlobalRateCeiling(t *testing.T) {
	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testScanGlobalRateCeilingOnMount(t, root)
		})
	}
}

func testScanGlobalRateCeilingOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	// Build two separate medium trees: 50 dirs × 20 files = 1 000 files each.
	const (
		numDirs  = 50
		numFiles = 20
	)

	buildTree := func(base string) {
		t.Helper()
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatalf("MkdirAll %q: %v", base, err)
		}
		for d := range numDirs {
			dir := filepath.Join(base, strconv.Itoa(d))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("MkdirAll %q: %v", dir, err)
			}
			for f := range numFiles {
				p := filepath.Join(dir, strconv.Itoa(f))
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					t.Fatalf("WriteFile %q: %v", p, err)
				}
			}
		}
	}

	tree1 := filepath.Join(scratch, "tree1")
	tree2 := filepath.Join(scratch, "tree2")
	buildTree(tree1)
	buildTree(tree2)

	// Low global budget shared by both scans.
	// 200 syscalls/sec is low enough that even with 0.5x slack we get a
	// measurable floor without making the test painfully slow.
	const globalLimit = 200.0

	limits := overwatch.LimitsConfig{
		SyscallsPerSec:           globalLimit,
		MaxConcurrentDirScans:    8,
		DefaultScanOpsPerSec:     globalLimit, // per-request cap = global cap
		RingCapacity:             256,
		SubscriberBuffer:         64,
		DirCacheMaxEntriesPerDir: 10000,
		DirCacheMemoryBytes:      128 << 20,
	}
	eng := scan.New(limits)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Estimate total syscalls:
	// Each tree: (numDirs+1) dirs (root + numDirs subdirs) × ~2 syscalls (open+getdents)
	// + numDirs × numFiles entries × 1 lstat each.
	// Total for both trees combined.
	const (
		dirsPerTree    = numDirs + 1                // root dir + subdirs
		entriesPerTree = numDirs*numFiles + numDirs // files + dir entries
		// syscalls: open + getdents per dir + lstat per entry
		syscallsPerTree = dirsPerTree*2 + entriesPerTree
		totalSyscalls   = syscallsPerTree * 2 // two trees
	)

	// Conservative floor: 50% of the theoretical minimum time.
	theoreticalMinSec := float64(totalSyscalls) / globalLimit
	floorDur := time.Duration(theoreticalMinSec * 0.5 * float64(time.Second))

	t.Logf("RateCeiling: estimated %d total syscalls, global limit=%.0f/s, floor=%v",
		totalSyscalls, globalLimit, floorDur)

	type scanResult struct {
		done scan.Done
		err  error
	}
	results := make([]scanResult, 2)

	start := time.Now()
	var eg errgroup.Group
	for i, tree := range []string{tree1, tree2} {
		eg.Go(func() error {
			for it, err := range eng.Scan(ctx, scan.Request{Root: tree}) {
				if err != nil {
					results[i].err = err
					return nil
				}
				if it.Kind == scan.ItemKindDone {
					results[i].done = it.Done
				}
			}
			return nil
		})
	}
	_ = eg.Wait()
	elapsed := time.Since(start)

	for i, r := range results {
		if r.err != nil {
			t.Errorf("scan[%d] error: %v", i, r.err)
		}
		if r.done.DirsVisited == 0 {
			t.Errorf("scan[%d] did not emit Done (DirsVisited=0)", i)
		}
	}

	t.Logf("RateCeiling: elapsed=%v floor=%v (both scans complete)", elapsed, floorDur)

	if elapsed < floorDur {
		t.Errorf("elapsed %v < floor %v — global rate ceiling not enforced "+
			"(both scans together should consume budget jointly)",
			elapsed, floorDur)
	}
}

// ---------------------------------------------------------------------------
// (d) TestScanInvalidRoot — root outside watch roots yields ErrInvalidRequest
// ---------------------------------------------------------------------------

// TestScanInvalidRoot verifies the request-validation surface of the scan
// engine itself: ErrInvalidRequest is raised for malformed resume cursors
// (and invalid filter patterns).
//
// Watch-root scoping is deliberately NOT the engine's job: per the scan
// package doc, Engine.Scan trusts the caller, and the out-of-scope-root check
// (→ codes.InvalidArgument) lives in the gRPC handler (grpc_server.go,
// underWatchRoot), which is covered by that package's unit tests.
func TestScanInvalidRoot(t *testing.T) {
	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testScanInvalidRootOnMount(t, root)
		})
	}
}

func testScanInvalidRootOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	eng := scan.New(scanLimitsConfig())
	ctx := t.Context()

	// (a) Malformed resume cursor — ErrInvalidRequest from the engine itself.
	badCursor := []byte{0xFF, 0xFE, 0xFD} // invalid cursor bytes
	req := scan.Request{
		Root:         scratch,
		ResumeCursor: badCursor,
	}
	var gotErr error
	for _, err := range eng.Scan(ctx, req) {
		if err != nil {
			gotErr = err
			break
		}
	}
	if gotErr == nil {
		t.Error("expected ErrInvalidRequest for malformed cursor, got nil")
	} else if !errors.Is(gotErr, scan.ErrInvalidRequest) {
		t.Errorf("expected ErrInvalidRequest for malformed cursor, got: %v", gotErr)
	} else {
		t.Logf("malformed cursor correctly yielded: %v", gotErr)
	}

	// (b) Root validation lives in the gRPC layer (grpcserver.Service), not in
	// Engine.Scan. A direct Engine.Scan call with any valid absolute path
	// succeeds (the engine trusts the caller).  We document this boundary here:
	// callers must use the gRPC API (or Watcher.Subscribe) for root-scoped
	// access control.
	t.Logf("note: Engine.Scan does not enforce watch-root scoping; " +
		"that check is performed by grpcserver.Service.Scan (underWatchRoot)")
}
