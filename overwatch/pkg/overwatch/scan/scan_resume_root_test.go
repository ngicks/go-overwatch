//go:build linux

package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestScanCursorResumeRootCheckpoint is the regression test for the
// scan-root checkpoint resume bug.
//
// The bug: emitCheckpoint (scan_linux.go) emits a cursor whose dirPath is the
// scan ROOT itself when the root directory has more than checkpointEvery (1000)
// direct entries — the checkpoint fires mid-enumeration of root, before any
// subdirectory has been descended (descent happens only after a directory is
// fully enumerated, per §4.3).
//
// Previously buildResumeStack (resume_linux.go) treated rel == "." (cursor dir
// IS root) as an invalid/degenerate case and restarted the walk from root with
// resumeSubdirsPreloaded == false.  That fresh restart re-collected root's
// subdirs during the cookie-offset enumeration — but the cookie-offset
// enumeration only yields entries AT OR AFTER the cookie.  Every root
// subdirectory whose dirent sorted BEFORE the cookie was therefore never
// rediscovered and its entire subtree was silently dropped (lost observations).
//
// The fix: rel == "." now flows into the normal cursor-dir logic with an empty
// spine.  buildResumeStack lists root's subdirs from offset 0 (listSubdirNames),
// pushes ALL of them onto the stack, and resumes root itself from the stored
// cookie with resumeSubdirsPreloaded == true.  No subtree is lost regardless of
// where the subdir's dirent fell relative to the cookie.
//
// Tree shape:
//
//	root/
//	  f0000 .. f1199   (1200 direct files  → forces a root-level checkpoint)
//	  d000_a/ (5 files)
//	  d001_b/ (5 files)
//	  ...
//	  d007_h/ (5 files)  (8 subdirs, each with a few known files)
//
// Because root has > checkpointEvery direct entries, the FIRST cursor fires
// while root is still being enumerated, so its dirPath == root (verified below).
// At that moment NO subdir has been descended yet.  The kernel getdents order is
// unspecified, so some subdir dirents sort before the checkpoint cookie and some
// after — exactly the condition the old code mishandled.  After the fix every
// subdir subtree must still be observed across pass-1-before-cursor ∪ pass-2.
func TestScanCursorResumeRootCheckpoint(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	const (
		numRootFiles = 1200 // > checkpointEvery (1000) → root-level checkpoint
		numSubdirs   = 8
		filesPerSub  = 5
	)

	// Ground truth: every file we expect to observe across the two passes.
	// We track subtree files separately so we can assert per-subdir that no
	// subtree is lost (the core regression).
	rootFiles := make(map[string]struct{}, numRootFiles)
	subdirFiles := make(map[string]map[string]struct{}, numSubdirs)

	for i := range numRootFiles {
		p := filepath.Join(root, fmt.Sprintf("f%05d", i))
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatalf("WriteFile %q: %v", p, err)
		}
		rootFiles[p] = struct{}{}
	}

	// Subdir names interleave alphabetically so that, whatever the kernel
	// getdents order, the sorted set spans a range that brackets a typical
	// checkpoint cookie position.  Names: d000_a, d001_b, ... d007_h.
	subdirNames := make([]string, 0, numSubdirs)
	for i := range numSubdirs {
		name := fmt.Sprintf("d%03d_%c", i, 'a'+byte(i))
		subdirNames = append(subdirNames, name)
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll %q: %v", dir, err)
		}
		files := make(map[string]struct{}, filesPerSub)
		for f := range filesPerSub {
			p := filepath.Join(dir, "s"+strconv.Itoa(f))
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatalf("WriteFile %q: %v", p, err)
			}
			files[p] = struct{}{}
		}
		subdirFiles[dir] = files
	}

	// Use a deliberately low per-request rate so the checkpoint reliably fires
	// before the (small, fast) scan would otherwise complete.  Even though root
	// has 1208 entries (> checkpointEvery) and a checkpoint is structurally
	// guaranteed, capping the rate removes any timing flakiness around early
	// completion / early-break interplay.
	eng := New(defaultLimits())

	// ---------------------------------------------------------------------
	// Pass 1: walk until the first cursor checkpoint, then stop.  Capture the
	// cursor and verify its dirPath is the root.
	// ---------------------------------------------------------------------
	pass1 := make(map[string]struct{})
	var cursor []byte

	for it, err := range eng.Scan(context.Background(), Request{
		Root:         root,
		MaxOpsPerSec: 2000,
	}) {
		if err != nil {
			t.Fatalf("pass-1 scan error: %v", err)
		}
		switch it.Kind {
		case ItemKindObservation:
			pass1[it.Observation.Path] = struct{}{}
		case ItemKindCursor:
			cursor = it.Cursor.Bytes
			goto pass1Done
		case ItemKindDone:
			// Root has > checkpointEvery direct entries, so a root-level
			// checkpoint is structurally guaranteed before Done.  Reaching
			// Done first means the invariant this test relies on no longer
			// holds — fail loudly rather than skip the regression.
			t.Fatal("scan reached Done before emitting a cursor — " +
				"root has >checkpointEvery entries; a root checkpoint must fire")
		}
	}
pass1Done:

	if len(cursor) == 0 {
		t.Fatal("no cursor captured from pass-1")
	}

	rc, err := decodeCursor(cursor)
	if err != nil {
		t.Fatalf("decodeCursor: %v", err)
	}
	t.Logf("pass-1: observed %d paths; cursor dir=%q cookie=%d",
		len(pass1), rc.dirPath, rc.cookie)

	// The whole point of this test: the first checkpoint cursor must point AT
	// the root directory (this is what drives buildResumeStack's rel == "."
	// path).  Root has >checkpointEvery direct entries, so the checkpoint
	// fires before any descent.
	if rc.dirPath != root {
		t.Fatalf("expected first cursor dirPath to be the root %q, got %q "+
			"(test tree no longer forces a root-level checkpoint)", root, rc.dirPath)
	}

	// Sanity: no subdir subtree file should have been descended yet in pass-1,
	// because root isn't fully enumerated at the checkpoint.  (We do not assert
	// this strictly — the cache/ordering could in theory differ — but we record
	// it for diagnostics.)
	descendedInPass1 := 0
	for _, files := range subdirFiles {
		for p := range files {
			if _, ok := pass1[p]; ok {
				descendedInPass1++
			}
		}
	}
	t.Logf("pass-1: %d subtree files already observed before the root cursor",
		descendedInPass1)

	// ---------------------------------------------------------------------
	// Pass 2: resume from the root cursor; must run to completion.
	// ---------------------------------------------------------------------
	pass2 := make(map[string]struct{})
	var done2 Done
	var gotDone bool

	for it, err2 := range eng.Scan(context.Background(), Request{
		Root:         root,
		ResumeCursor: cursor,
	}) {
		if err2 != nil {
			t.Fatalf("pass-2 scan error: %v", err2)
		}
		switch it.Kind {
		case ItemKindObservation:
			pass2[it.Observation.Path] = struct{}{}
		case ItemKindDone:
			done2 = it.Done
			gotDone = true
		}
	}

	if !gotDone {
		t.Fatal("pass-2 did not emit a Done item")
	}
	t.Logf("pass-2: observed %d paths; DirsVisited=%d EntriesObserved=%d",
		len(pass2), done2.DirsVisited, done2.EntriesObserved)

	// Union of pass-1 and pass-2 observations.
	union := make(map[string]struct{}, len(pass1)+len(pass2))
	for p := range pass1 {
		union[p] = struct{}{}
	}
	for p := range pass2 {
		union[p] = struct{}{}
	}

	// ---------------------------------------------------------------------
	// Core regression assertion: EVERY subdir subtree must be fully observed
	// across pass-1 ∪ pass-2.  Before the fix, subdirs whose dirent sorted
	// before the checkpoint cookie were dropped entirely.  We assert per-subdir
	// so a regression report names exactly which subtree was lost.
	// ---------------------------------------------------------------------
	subdirsSorted := slices.Clone(subdirNames)
	slices.Sort(subdirsSorted)

	var lostSubtrees []string
	for _, name := range subdirsSorted {
		dir := filepath.Join(root, name)
		var missing []string
		for p := range subdirFiles[dir] {
			if _, ok := union[p]; !ok {
				missing = append(missing, p)
			}
		}
		if len(missing) > 0 {
			slices.Sort(missing)
			lostSubtrees = append(lostSubtrees,
				fmt.Sprintf("%s (missing %d/%d, e.g. %v)",
					name, len(missing), filesPerSub, missing[:min(3, len(missing))]))
		}
	}
	if len(lostSubtrees) > 0 {
		t.Errorf("resume from root cursor LOST %d subtree(s) — the scan-root "+
			"checkpoint resume bug has regressed:\n  %s",
			len(lostSubtrees), strings.Join(lostSubtrees, "\n  "))
	} else {
		t.Logf("all %d subdir subtrees fully observed across pass-1 ∪ pass-2 — OK",
			numSubdirs)
	}

	// Also confirm the root's own direct files are all covered (the cursor
	// resumes root from its cookie, so root files split across the two passes).
	var missingRoot []string
	for p := range rootFiles {
		if _, ok := union[p]; !ok {
			missingRoot = append(missingRoot, p)
		}
	}
	slices.Sort(missingRoot)
	if len(missingRoot) > 0 {
		t.Errorf("pass-1 ∪ pass-2 is missing %d/%d root direct files (first 5: %v)",
			len(missingRoot), numRootFiles, missingRoot[:min(5, len(missingRoot))])
	}

	// Sanity check against gross over-emission: a wholesale restart of root in
	// pass-2 (the old fresh-fallback behaviour) would re-emit a large fraction
	// of root's already-seen direct files.  Resuming from the cookie should
	// re-emit only a bounded prefix overlap, not the whole root.  We allow some
	// overlap but flag a near-complete re-scan of root in pass-2.
	rootFilesReEmittedInPass2 := 0
	for p := range rootFiles {
		if _, ok := pass1[p]; ok {
			if _, ok := pass2[p]; ok {
				rootFilesReEmittedInPass2++
			}
		}
	}
	t.Logf("root direct files re-emitted in pass-2 (overlap): %d/%d",
		rootFilesReEmittedInPass2, numRootFiles)
	if rootFilesReEmittedInPass2 > numRootFiles*3/4 {
		t.Errorf("pass-2 re-emitted %d/%d root direct files already seen in "+
			"pass-1 — looks like a wholesale root restart, not a cookie resume",
			rootFilesReEmittedInPass2, numRootFiles)
	}
}
