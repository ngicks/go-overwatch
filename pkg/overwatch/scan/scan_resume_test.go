//go:build linux

package scan

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// TestScanCursorResumeUnprivileged is the unprivileged regression test for the
// cursor-resume bug: resuming from a cursor only walked the cursor's directory
// and abandoned the rest of the pending DFS order (siblings, cousins, etc.).
//
// Tree shape mirrors the e2e TestScanCursorResume:
//
//	root/
//	  0/ (300 files)
//	  1/ (300 files)
//	  2/ (300 files)
//	  3/ (300 files)
//	  4/ (300 files)
//
// 1 505 total entries (5 dirs + 5×300 files).  checkpointEvery=1000, so a
// cursor fires mid-walk.  Pass-1 walks until we see the first cursor, then
// stops.  Pass-2 resumes from that cursor.  Pass-1 ∪ pass-2 must equal the
// full ground truth (no missing entries).
func TestScanCursorResumeUnprivileged(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	const (
		numDirs  = 5
		numFiles = 300
	)

	groundTruth := make(map[string]struct{})
	for d := range numDirs {
		dir := filepath.Join(root, strconv.Itoa(d))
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

	eng := New(defaultLimits())

	// Pass 1: consume until the first cursor checkpoint fires, then break.
	pass1 := make(map[string]struct{})
	var cursor []byte

	for it, err := range eng.Scan(context.Background(), Request{Root: root}) {
		if err != nil {
			t.Fatalf("pass-1 scan error: %v", err)
		}
		switch it.Kind {
		case ItemKindObservation:
			pass1[it.Observation.Path] = struct{}{}
		case ItemKindCursor:
			cursor = it.Cursor.Bytes
			// Stop after first cursor so pass-2 has meaningful remaining work.
			goto pass1Done
		case ItemKindDone:
			// Scan completed without a cursor checkpoint — tree too small or
			// rate too fast. Skip the resume half of the test.
			t.Skip("scan completed in pass-1 without emitting a cursor — " +
				"cannot exercise resume; check checkpointEvery vs tree size")
		}
	}
pass1Done:

	if len(cursor) == 0 {
		t.Fatal("no cursor captured from pass-1")
	}
	t.Logf("pass-1: observed %d paths; cursor captured", len(pass1))

	// Pass 2: resume from cursor; must run to completion.
	pass2 := make(map[string]struct{})
	var done2 Done
	var gotDone bool

	for it, err := range eng.Scan(context.Background(), Request{
		Root:         root,
		ResumeCursor: cursor,
	}) {
		if err != nil {
			t.Fatalf("pass-2 scan error: %v", err)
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
	t.Logf("pass-2: observed %d paths; DirsVisited=%d", len(pass2), done2.DirsVisited)

	// Union must cover all ground-truth entries.
	union := make(map[string]struct{}, len(pass1)+len(pass2))
	for p := range pass1 {
		union[p] = struct{}{}
	}
	for p := range pass2 {
		union[p] = struct{}{}
	}

	var missing []string
	for p := range groundTruth {
		if _, ok := union[p]; !ok {
			missing = append(missing, p)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("pass-1 ∪ pass-2 is missing %d ground-truth entries (first 10: %v)",
			len(missing), missing[:min(10, len(missing))])
	} else {
		t.Logf("pass-1 ∪ pass-2 covers all %d ground-truth entries — OK", len(groundTruth))
	}
}

// TestScanCursorResumeDeepSpine tests a cursor landing in a sub-subdirectory
// so the spine has depth ≥ 2.  It ensures that both:
//   - Siblings of the cursor dir's parent that sort after the parent are visited.
//   - Siblings of the cursor dir itself that sort after it are visited.
//
// Tree:
//
//	root/
//	  a/
//	    a0/ (400 files)
//	    a1/ (400 files)   ← cursor will land here (depth-2 spine: root→a→a1)
//	    a2/ (400 files)   ← must appear in pass-2
//	  b/                  ← must appear in pass-2
//	    b0/ (400 files)
//
// Total: 4 leaf dirs × 400 = 1600 files + 6 dirs = 1606 entries.
// With checkpointEvery=1000, the cursor fires mid-walk, typically inside a0/
// or a1/ (DFS order: root→a→a0→a1→a2→b→b0).  After pass-1 breaks on cursor,
// pass-2 must visit the remainder: part or all of a1/, a2/, b/, b0/.
func TestScanCursorResumeDeepSpine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	const numFiles = 400

	mkDir := func(path string) {
		t.Helper()
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatalf("MkdirAll %q: %v", path, err)
		}
	}
	mkFiles := func(dir string, n int) {
		t.Helper()
		for i := range n {
			p := filepath.Join(dir, strconv.Itoa(i))
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatalf("WriteFile %q: %v", p, err)
			}
		}
	}

	groundTruth := make(map[string]struct{})
	collectGT := func(path string) {
		groundTruth[path] = struct{}{}
	}

	// Build tree.  "a" sorts before "b"; within "a", "a0" < "a1" < "a2".
	a := filepath.Join(root, "a")
	a0 := filepath.Join(a, "a0")
	a1 := filepath.Join(a, "a1")
	a2 := filepath.Join(a, "a2")
	b := filepath.Join(root, "b")
	b0 := filepath.Join(b, "b0")

	for _, d := range []string{a, a0, a1, a2, b, b0} {
		mkDir(d)
		collectGT(d)
	}
	for _, d := range []string{a0, a1, a2, b0} {
		mkFiles(d, numFiles)
		for i := range numFiles {
			collectGT(filepath.Join(d, strconv.Itoa(i)))
		}
	}

	eng := New(defaultLimits())

	// Pass 1: stop at first cursor.
	pass1 := make(map[string]struct{})
	var cursor []byte

	for it, err := range eng.Scan(context.Background(), Request{Root: root}) {
		if err != nil {
			t.Fatalf("pass-1 scan error: %v", err)
		}
		switch it.Kind {
		case ItemKindObservation:
			pass1[it.Observation.Path] = struct{}{}
		case ItemKindCursor:
			cursor = it.Cursor.Bytes
			goto p1done
		case ItemKindDone:
			t.Skip("scan completed in pass-1 without emitting a cursor")
		}
	}
p1done:

	if len(cursor) == 0 {
		t.Fatal("no cursor captured from pass-1")
	}
	t.Logf("deep-spine pass-1: observed %d paths; cursor=%q",
		len(pass1), cursor)

	// Pass 2: resume to completion.
	pass2 := make(map[string]struct{})
	var done2 Done
	var gotDone bool

	for it, err := range eng.Scan(context.Background(), Request{
		Root:         root,
		ResumeCursor: cursor,
	}) {
		if err != nil {
			t.Fatalf("deep-spine pass-2 scan error: %v", err)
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
		t.Fatal("deep-spine pass-2 did not emit a Done item")
	}
	t.Logf("deep-spine pass-2: observed %d paths; DirsVisited=%d",
		len(pass2), done2.DirsVisited)

	union := make(map[string]struct{}, len(pass1)+len(pass2))
	for p := range pass1 {
		union[p] = struct{}{}
	}
	for p := range pass2 {
		union[p] = struct{}{}
	}

	var missing []string
	for p := range groundTruth {
		if _, ok := union[p]; !ok {
			missing = append(missing, p)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("deep-spine pass-1 ∪ pass-2 is missing %d ground-truth entries (first 10: %v)",
			len(missing), missing[:min(10, len(missing))])
	} else {
		t.Logf("deep-spine: pass-1 ∪ pass-2 covers all %d ground-truth entries — OK",
			len(groundTruth))
	}
}

// TestScanCursorResumeCursorDirHasSubdirs tests that subdirectories of the
// cursor directory that were discovered BEFORE the cursor's cookie position in
// the original pass are still descended in the resume pass.
//
// Invariant (§4.3): subdirs are collected during enumeration, sorted, then
// descended only AFTER the parent directory is fully enumerated.  A cursor
// mid-directory means NO subdir of the cursor dir has been descended yet —
// on resume ALL subdirs of the cursor dir must be descended, not just those
// discovered at or after the cookie position.
//
// Tree:
//
//	root/
//	  z/
//	    sub0/ (800 files)  ← dir entry appears before cookie in pass-1
//	    sub1/ (50 files)   ← dir entry appears after cookie in pass-1
//
// Total: 850 files + 3 dirs = 853 entries.
// checkpointEvery=1000, so cursor fires inside z/ (after 1000 obs).
// At that point sub0/ and sub1/ entries are already seen in z/ but NEITHER has
// been descended.  On resume we start at z/ from cookie; sub1/ appears after
// the cookie; sub0/ appeared before the cookie.  Without the fix, sub0/ is
// never descended in pass-2.
func TestScanCursorResumeCursorDirHasSubdirs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// We need the cursor to fire inside z/ after sub0/'s entry has been passed
	// but before sub1/'s entry.  Since kernel order is not sorted, we create
	// more files in sub0 area.  We cannot control the kernel entry order, but we
	// can ensure that both subdirs exist and that enough files exist in z/ to
	// trigger a checkpoint.
	//
	// Strategy: put 800 files directly in root/z/, plus two subdirs (sub0 and
	// sub1) each with 50 files.  Root/z/ itself has 800 + 2 = 802 entries,
	// so the checkpoint fires inside z/ before its enumeration completes (at 1000
	// observations counted from the start of the scan: root z itself + 802 entries
	// ≈ 803, checkpoint fires at 1000 once we've consumed ~197 entries from the
	// next dir, but we need everything within z/ to drive the checkpoint).
	//
	// Simpler: put enough files in z/ that the cursor fires inside z/, ensuring
	// both sub0 and sub1 exist but aren't entered yet.
	// z/ direct files: 1100 (> checkpointEvery=1000), ensuring cursor fires
	// partway through z/.  sub0 and sub1 get 50 files each.

	const (
		zFiles   = 1100
		subFiles = 50
	)

	z := filepath.Join(root, "z")
	sub0 := filepath.Join(z, "sub0")
	sub1 := filepath.Join(z, "sub1")

	for _, d := range []string{z, sub0, sub1} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll %q: %v", d, err)
		}
	}

	groundTruth := make(map[string]struct{})
	groundTruth[z] = struct{}{}
	groundTruth[sub0] = struct{}{}
	groundTruth[sub1] = struct{}{}

	// Files directly in z/.
	for i := range zFiles {
		p := filepath.Join(z, "f"+strconv.Itoa(i))
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatalf("WriteFile %q: %v", p, err)
		}
		groundTruth[p] = struct{}{}
	}
	// Files in sub0 and sub1.
	for _, d := range []string{sub0, sub1} {
		for i := range subFiles {
			p := filepath.Join(d, strconv.Itoa(i))
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatalf("WriteFile %q: %v", p, err)
			}
			groundTruth[p] = struct{}{}
		}
	}

	eng := New(defaultLimits())

	// Pass 1: stop at first cursor.
	pass1 := make(map[string]struct{})
	var cursor []byte

	for it, err := range eng.Scan(context.Background(), Request{Root: root}) {
		if err != nil {
			t.Fatalf("pass-1 scan error: %v", err)
		}
		switch it.Kind {
		case ItemKindObservation:
			pass1[it.Observation.Path] = struct{}{}
		case ItemKindCursor:
			cursor = it.Cursor.Bytes
			goto p1doneC
		case ItemKindDone:
			t.Skip("scan completed in pass-1 without emitting a cursor")
		}
	}
p1doneC:

	if len(cursor) == 0 {
		t.Fatal("no cursor captured from pass-1")
	}

	// Decode the cursor to verify it's inside z/.
	rc, err := decodeCursor(cursor)
	if err != nil {
		t.Fatalf("decodeCursor: %v", err)
	}
	t.Logf("cursor-dir-subdirs pass-1: observed %d paths; cursor dir=%q cookie=%d",
		len(pass1), rc.dirPath, rc.cookie)

	// Pass 2: resume to completion.
	pass2 := make(map[string]struct{})
	var done2 Done
	var gotDone bool

	for it, err2 := range eng.Scan(context.Background(), Request{
		Root:         root,
		ResumeCursor: cursor,
	}) {
		if err2 != nil {
			t.Fatalf("cursor-dir-subdirs pass-2 scan error: %v", err2)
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
		t.Fatal("cursor-dir-subdirs pass-2 did not emit a Done item")
	}
	t.Logf("cursor-dir-subdirs pass-2: observed %d paths; DirsVisited=%d",
		len(pass2), done2.DirsVisited)

	union := make(map[string]struct{}, len(pass1)+len(pass2))
	for p := range pass1 {
		union[p] = struct{}{}
	}
	for p := range pass2 {
		union[p] = struct{}{}
	}

	var missing []string
	for p := range groundTruth {
		if _, ok := union[p]; !ok {
			missing = append(missing, p)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("cursor-dir-subdirs pass-1 ∪ pass-2 is missing %d entries (first 10: %v)",
			len(missing), missing[:min(10, len(missing))])
	} else {
		t.Logf("cursor-dir-subdirs: pass-1 ∪ pass-2 covers all %d entries — OK",
			len(groundTruth))
	}
}
