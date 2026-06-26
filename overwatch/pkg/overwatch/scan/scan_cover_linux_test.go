//go:build linux

package scan

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
)

// ---------------------------------------------------------------------------
// unixModeToFileMode — exercise every S_IFMT branch + special bits
// ---------------------------------------------------------------------------

func TestUnixModeToFileMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		mode uint32
		want fs.FileMode
	}{
		{
			name: "regular file keeps perm bits",
			mode: unix.S_IFREG | 0o644,
			want: fs.FileMode(0o644),
		},
		{
			name: "directory",
			mode: unix.S_IFDIR | 0o755,
			want: fs.FileMode(0o755) | fs.ModeDir,
		},
		{
			name: "symlink",
			mode: unix.S_IFLNK | 0o777,
			want: fs.FileMode(0o777) | fs.ModeSymlink,
		},
		{
			name: "char device",
			mode: unix.S_IFCHR | 0o600,
			want: fs.FileMode(0o600) | fs.ModeDevice | fs.ModeCharDevice,
		},
		{
			name: "block device",
			mode: unix.S_IFBLK | 0o660,
			want: fs.FileMode(0o660) | fs.ModeDevice,
		},
		{
			name: "fifo / named pipe",
			mode: unix.S_IFIFO | 0o644,
			want: fs.FileMode(0o644) | fs.ModeNamedPipe,
		},
		{
			name: "socket",
			mode: unix.S_IFSOCK | 0o755,
			want: fs.FileMode(0o755) | fs.ModeSocket,
		},
		{
			name: "setuid regular file",
			mode: unix.S_IFREG | unix.S_ISUID | 0o755,
			want: fs.FileMode(0o755) | fs.ModeSetuid,
		},
		{
			name: "setgid regular file",
			mode: unix.S_IFREG | unix.S_ISGID | 0o755,
			want: fs.FileMode(0o755) | fs.ModeSetgid,
		},
		{
			name: "sticky dir",
			mode: unix.S_IFDIR | unix.S_ISVTX | 0o1777,
			want: fs.FileMode(0o777) | fs.ModeDir | fs.ModeSticky,
		},
		{
			name: "setuid+setgid+sticky together",
			mode: unix.S_IFREG | unix.S_ISUID | unix.S_ISGID | unix.S_ISVTX | 0o700,
			want: fs.FileMode(0o700) | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := unixModeToFileMode(tt.mode)
			if got != tt.want {
				t.Errorf("unixModeToFileMode(%#o) = %v (%#o), want %v (%#o)",
					tt.mode, got, uint32(got), tt.want, uint32(tt.want))
			}
		})
	}
}

// ---------------------------------------------------------------------------
// decodeCursor — valid round-trip + all malformed-input branches
// ---------------------------------------------------------------------------

func TestDecodeCursorRoundTrip(t *testing.T) {
	t.Parallel()
	for _, c := range []resumeCursor{
		{dirPath: "/r/a/b", cookie: 12345},
		{dirPath: "/", cookie: 0},
		{dirPath: "", cookie: -1},
		{dirPath: "/some/very/long/nested/dir/path/here", cookie: 9223372036854775807},
	} {
		blob := encodeCursor(c)
		got, err := decodeCursor(blob)
		if err != nil {
			t.Fatalf("decodeCursor(encodeCursor(%+v)): %v", c, err)
		}
		if got != c {
			t.Errorf("round-trip mismatch: got %+v, want %+v", got, c)
		}
	}
}

func TestDecodeCursorErrors(t *testing.T) {
	t.Parallel()

	t.Run("empty blob", func(t *testing.T) {
		t.Parallel()
		if _, err := decodeCursor(nil); err == nil {
			t.Fatal("expected error for empty blob")
		}
		if _, err := decodeCursor([]byte{}); err == nil {
			t.Fatal("expected error for zero-length blob")
		}
	})

	t.Run("unsupported version", func(t *testing.T) {
		t.Parallel()
		// version byte 0xFF, plus enough bytes to pass length checks (shouldn't
		// matter — version check comes first).
		blob := []byte{0xFF, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
		_, err := decodeCursor(blob)
		if err == nil {
			t.Fatal("expected error for unsupported version")
		}
	})

	t.Run("truncated missing path length", func(t *testing.T) {
		t.Parallel()
		// Only the version byte present → len < 5.
		blob := []byte{cursorVersion, 0x00}
		_, err := decodeCursor(blob)
		if err == nil {
			t.Fatal("expected error for truncated path-length")
		}
	})

	t.Run("truncated missing cookie", func(t *testing.T) {
		t.Parallel()
		// version + length(=4) but no path bytes / cookie following.
		blob := make([]byte, 5)
		blob[0] = cursorVersion
		// path length = 4, but we don't provide 4 path bytes + 8 cookie bytes.
		blob[1], blob[2], blob[3], blob[4] = 0, 0, 0, 4
		_, err := decodeCursor(blob)
		if err == nil {
			t.Fatal("expected error for truncated cookie")
		}
	})

	t.Run("huge declared length truncated", func(t *testing.T) {
		t.Parallel()
		// declared path length is enormous but the blob is tiny.
		blob := []byte{cursorVersion, 0xFF, 0xFF, 0xFF, 0xFF, 0x00}
		_, err := decodeCursor(blob)
		if err == nil {
			t.Fatal("expected error for absurd declared length")
		}
	})
}

// ---------------------------------------------------------------------------
// splitPathComponents
// ---------------------------------------------------------------------------

func TestSplitPathComponents(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want []string
	}{
		{".", nil},
		{"", nil},
		{"a", []string{"a"}},
		{"a/b/c", []string{"a", "b", "c"}},
		{"foo/bar", []string{"foo", "bar"}},
	}
	for _, tt := range tests {
		got := splitPathComponents(tt.in)
		if !slices.Equal(got, tt.want) {
			t.Errorf("splitPathComponents(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// listSubdirNames — over a temp tree; nonexistent dir error; mix of files+dirs
// ---------------------------------------------------------------------------

func newTestWalker(t *testing.T, ctx context.Context) *walker {
	t.Helper()
	e := New(defaultLimits())
	root := "/"
	filter, err := overwatch.NewFilter(root, nil, nil)
	if err != nil {
		t.Fatalf("NewFilter: %v", err)
	}
	return &walker{
		engine:   e,
		ctx:      ctx,
		filter:   filter,
		globalRL: e.globalRL,
		reqRL:    e.globalRL, // any non-nil limiter; per-request not exercised here
	}
}

func TestListSubdirNames(t *testing.T) {
	t.Parallel()

	t.Run("mix of files and subdirs", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		// Two subdirs, two files. listSubdirNames must return only subdir names.
		for _, d := range []string{"sub1", "sub2"} {
			if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range []string{"f1.txt", "f2.txt"} {
			if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		w := newTestWalker(t, t.Context())
		names, ok := w.listSubdirNames(dir)
		if !ok {
			t.Fatal("listSubdirNames returned ok=false for a readable dir")
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"sub1", "sub2"}) {
			t.Errorf("got subdir names %v, want [sub1 sub2]", names)
		}
	})

	t.Run("empty dir returns no names", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		w := newTestWalker(t, t.Context())
		names, ok := w.listSubdirNames(dir)
		if !ok {
			t.Fatal("listSubdirNames returned ok=false for an empty dir")
		}
		if len(names) != 0 {
			t.Errorf("expected no subdir names for empty dir, got %v", names)
		}
	})

	t.Run("nonexistent dir returns ok=false", func(t *testing.T) {
		t.Parallel()
		w := newTestWalker(t, t.Context())
		names, ok := w.listSubdirNames("/nonexistent/path/does/not/exist")
		if ok {
			t.Errorf("expected ok=false for nonexistent dir, got names=%v", names)
		}
	})

	t.Run("cancelled context returns ok=false", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // pre-cancelled: the first waitLimiters call must fail.
		w := newTestWalker(t, ctx)
		_, ok := w.listSubdirNames(dir)
		if ok {
			t.Error("expected ok=false when context is cancelled")
		}
	})
}

// ---------------------------------------------------------------------------
// enumerateDir — empty dir, nonexistent dir error, large dir (many entries)
// ---------------------------------------------------------------------------

func TestEnumerateDir(t *testing.T) {
	t.Parallel()

	t.Run("empty dir returns no entries", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		w := newTestWalker(t, t.Context())
		entries, err := w.enumerateDir(dir, 0)
		if err != nil {
			t.Fatalf("enumerateDir: %v", err)
		}
		if len(entries) != 0 {
			t.Errorf("expected 0 entries for empty dir, got %d", len(entries))
		}
	})

	t.Run("nonexistent dir returns open error", func(t *testing.T) {
		t.Parallel()
		w := newTestWalker(t, t.Context())
		_, err := w.enumerateDir("/no/such/dir/here", 0)
		if err == nil {
			t.Fatal("expected error for nonexistent dir")
		}
	})

	t.Run("large dir spanning multiple getdents reads", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		// Create many files so getdents loops more than once (and exercises the
		// inner lstat/append path heavily).
		const n = 2000
		for i := range n {
			p := filepath.Join(dir, "file_"+strconv.Itoa(i))
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		w := newTestWalker(t, t.Context())
		entries, err := w.enumerateDir(dir, 0)
		if err != nil {
			t.Fatalf("enumerateDir: %v", err)
		}
		if len(entries) != n {
			t.Errorf("expected %d entries, got %d", n, len(entries))
		}
		// Every entry should have a non-nil Stat and an absolute path under dir.
		for _, e := range entries {
			if e.obs.Stat == nil {
				t.Errorf("entry %q has nil Stat", e.obs.Path)
			}
			if filepath.Dir(e.obs.Path) != dir {
				t.Errorf("entry path %q not under %q", e.obs.Path, dir)
			}
		}
	})

	t.Run("seek to nonzero cookie on regular dir", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		for i := range 10 {
			if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		w := newTestWalker(t, t.Context())
		// First, get a real cookie from a normal enumeration.
		entries, err := w.enumerateDir(dir, 0)
		if err != nil {
			t.Fatalf("enumerateDir: %v", err)
		}
		if len(entries) == 0 {
			t.Fatal("no entries to derive a cookie from")
		}
		cookie := entries[0].lastCookie
		// Re-enumerate from that cookie; this exercises the seek branch.
		resumed, err := w.enumerateDir(dir, cookie)
		if err != nil {
			t.Fatalf("enumerateDir with cookie: %v", err)
		}
		if len(resumed) >= len(entries) {
			t.Errorf("resumed enumeration (%d) should yield fewer entries than full (%d)",
				len(resumed), len(entries))
		}
	})

	t.Run("cancelled context returns error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		w := newTestWalker(t, ctx)
		_, err := w.enumerateDir(dir, 0)
		if err == nil {
			t.Error("expected error when context is cancelled before open")
		}
	})
}

// ---------------------------------------------------------------------------
// parseDirents — empty buffer + buffer too short to hold a record
// ---------------------------------------------------------------------------

func TestParseDirentsEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("empty buffer", func(t *testing.T) {
		t.Parallel()
		if got := parseDirents(nil); got != nil {
			t.Errorf("expected nil for empty buffer, got %v", got)
		}
	})

	t.Run("buffer shorter than header", func(t *testing.T) {
		t.Parallel()
		// 18 bytes < 19, so the loop body never runs.
		if got := parseDirents(make([]byte, 18)); got != nil {
			t.Errorf("expected nil for sub-header buffer, got %v", got)
		}
	})

	t.Run("zero reclen breaks loop", func(t *testing.T) {
		t.Parallel()
		// reclen at offset 16 is 0 → break immediately.
		buf := make([]byte, 32) // all zeros
		if got := parseDirents(buf); got != nil {
			t.Errorf("expected nil when reclen==0, got %v", got)
		}
	})
}

// ---------------------------------------------------------------------------
// waitLimiters — cancelled context (both global and request paths)
// ---------------------------------------------------------------------------

func TestWaitLimitersCancelled(t *testing.T) {
	t.Parallel()

	t.Run("global limiter cancellation", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		w := newTestWalker(t, ctx)
		if err := w.waitLimiters(); err == nil {
			t.Error("expected error from cancelled global limiter wait")
		}
	})

	t.Run("success on live context", func(t *testing.T) {
		t.Parallel()
		w := newTestWalker(t, t.Context())
		if err := w.waitLimiters(); err != nil {
			t.Errorf("unexpected error on live context: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// Scan — error paths and option coverage
// ---------------------------------------------------------------------------

func collectScan(t *testing.T, e *Engine, ctx context.Context, req Request) ([]Item, error) {
	t.Helper()
	var items []Item
	for it, err := range e.Scan(ctx, req) {
		if err != nil {
			return items, err
		}
		items = append(items, it)
	}
	return items, nil
}

func TestScanInvalidFilter(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	// A relative root makes overwatch.NewFilter fail → ErrInvalidRequest.
	_, err := collectScan(t, e, t.Context(), Request{Root: "relative/path"})
	if err == nil {
		t.Fatal("expected error for non-absolute root")
	}
	if !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("expected ErrInvalidRequest, got %v", err)
	}
}

func TestScanInvalidIncludePattern(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	dir := t.TempDir()
	// "[" is an invalid doublestar pattern.
	_, err := collectScan(t, e, t.Context(), Request{Root: dir, Include: []string{"["}})
	if err == nil {
		t.Fatal("expected error for invalid include pattern")
	}
	if !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("expected ErrInvalidRequest, got %v", err)
	}
}

func TestScanBadResumeCursor(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	dir := t.TempDir()
	// Non-empty but malformed cursor (bad version) → ErrInvalidRequest.
	_, err := collectScan(t, e, t.Context(), Request{
		Root:         dir,
		ResumeCursor: []byte{0xFF, 0x00, 0x00, 0x00, 0x00},
	})
	if err == nil {
		t.Fatal("expected error for bad resume cursor")
	}
	if !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("expected ErrInvalidRequest, got %v", err)
	}
}

func TestScanEmptyDir(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	dir := t.TempDir()
	items, err := collectScan(t, e, t.Context(), Request{Root: dir})
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	// Should emit exactly one Done item (no observations).
	if len(items) != 1 {
		t.Fatalf("expected 1 item (Done) for empty dir, got %d", len(items))
	}
	if items[0].Kind != ItemKindDone {
		t.Errorf("expected Done item, got kind %d", items[0].Kind)
	}
	if items[0].Done.DirsVisited != 1 {
		t.Errorf("expected DirsVisited=1 for the root dir, got %d", items[0].Done.DirsVisited)
	}
}

func TestScanNestedTree(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	root := t.TempDir()
	// root/a/aa, root/b with some files in each.
	dirs := []string{
		filepath.Join(root, "a"),
		filepath.Join(root, "a", "aa"),
		filepath.Join(root, "b"),
	}
	want := map[string]struct{}{}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		want[d] = struct{}{}
	}
	for _, d := range append([]string{root}, dirs...) {
		for i := range 3 {
			p := filepath.Join(d, "f"+strconv.Itoa(i))
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			want[p] = struct{}{}
		}
	}

	items, err := collectScan(t, e, t.Context(), Request{Root: root})
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}

	got := map[string]struct{}{}
	var doneCount int
	for _, it := range items {
		switch it.Kind {
		case ItemKindObservation:
			got[it.Observation.Path] = struct{}{}
		case ItemKindDone:
			doneCount++
		case ItemKindCursor:
			// no cursor expected for this tiny tree
		}
	}
	if doneCount != 1 {
		t.Errorf("expected exactly one Done item, got %d", doneCount)
	}
	for p := range want {
		if _, ok := got[p]; !ok {
			t.Errorf("missing observation for %q", p)
		}
	}
}

func TestScanWithIncludeFilter(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "keep.go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "drop.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	items, err := collectScan(t, e, t.Context(), Request{Root: root, Include: []string{"*.go"}})
	if err != nil {
		t.Fatalf("scan error: %v", err)
	}
	var sawKeep, sawDrop bool
	for _, it := range items {
		if it.Kind != ItemKindObservation {
			continue
		}
		switch filepath.Base(it.Observation.Path) {
		case "keep.go":
			sawKeep = true
		case "drop.txt":
			sawDrop = true
		}
	}
	if !sawKeep {
		t.Error("expected keep.go to pass the include filter")
	}
	if sawDrop {
		t.Error("drop.txt should have been filtered out")
	}
}

// TestScanCacheHitPath populates the dir cache via a first scan and then runs a
// second scan to exercise the cache-hit branch of scanDir.
func TestScanCacheHitPath(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(root, "f"+strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "g"+strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// First scan: populates the cache.
	first, err := collectScan(t, e, t.Context(), Request{Root: root})
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	// Second scan: should hit the cache for both root and sub.
	second, err := collectScan(t, e, t.Context(), Request{Root: root})
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}

	countObs := func(items []Item) int {
		n := 0
		for _, it := range items {
			if it.Kind == ItemKindObservation {
				n++
			}
		}
		return n
	}
	if countObs(first) != countObs(second) {
		t.Errorf("cache-hit scan observed different count: first=%d second=%d",
			countObs(first), countObs(second))
	}
}

// TestScanCacheHitWithFilter exercises the cache-hit branch under a filter so
// the "continue on non-match" line inside the cached loop is covered.
func TestScanCacheHitWithFilter(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Prime the cache with an unfiltered scan.
	if _, err := collectScan(t, e, t.Context(), Request{Root: root}); err != nil {
		t.Fatalf("prime scan: %v", err)
	}
	// Now scan with a filter; the cached entries are replayed through the filter.
	items, err := collectScan(t, e, t.Context(), Request{Root: root, Include: []string{"*.go"}})
	if err != nil {
		t.Fatalf("filtered cache scan: %v", err)
	}
	var sawTxt bool
	for _, it := range items {
		if it.Kind == ItemKindObservation && filepath.Base(it.Observation.Path) == "b.txt" {
			sawTxt = true
		}
	}
	if sawTxt {
		t.Error("b.txt should have been filtered out of the cached replay")
	}
}

// TestScanCancelledMidWalk cancels the context before the scan starts so the
// semaphore acquire / limiter wait inside scanDir fails and yields an error.
func TestScanCancelledContext(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	root := t.TempDir()
	for i := range 10 {
		if err := os.WriteFile(filepath.Join(root, strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := collectScan(t, e, ctx, Request{Root: root})
	if err == nil {
		t.Fatal("expected error from a pre-cancelled scan")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

// TestScanLowRateLimit drives a scan with a very low per-request rate limit
// against a small tree; it must still complete (exercising the limiter wait
// blocking path with real, short delays).
func TestScanLowRateLimit(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	root := t.TempDir()
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(root, strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 200 ops/sec is slow but completes a tiny tree well within the test deadline.
	items, err := collectScan(t, e, t.Context(), Request{Root: root, MaxOpsPerSec: 200})
	if err != nil {
		t.Fatalf("low-rate scan error: %v", err)
	}
	var done bool
	for _, it := range items {
		if it.Kind == ItemKindDone {
			done = true
		}
	}
	if !done {
		t.Error("low-rate scan did not finish with a Done item")
	}
}

// TestScanEarlyBreak breaks out of the iterator after the first observation,
// exercising the yield-returns-false path in scanDir.
func TestScanEarlyBreak(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	root := t.TempDir()
	for i := range 20 {
		if err := os.WriteFile(filepath.Join(root, strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	for it, err := range e.Scan(t.Context(), Request{Root: root}) {
		if err != nil {
			t.Fatalf("scan error: %v", err)
		}
		if it.Kind == ItemKindObservation {
			n++
			break
		}
	}
	if n != 1 {
		t.Errorf("expected exactly one observation before break, got %d", n)
	}
	if got := e.ActiveScans(); got != 0 {
		t.Errorf("ActiveScans after early break: got %d, want 0", got)
	}
}

// TestScanResumeRootMismatch resumes with a cursor whose dir is unrelated to the
// root; buildResumeStack must fall back to a fresh walk from root.
func TestScanResumeRootMismatch(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Cursor points at an unrelated directory → Rel yields "..", fallback to root.
	cursor := encodeCursor(resumeCursor{dirPath: "/totally/unrelated", cookie: 0})
	items, err := collectScan(t, e, t.Context(), Request{Root: root, ResumeCursor: cursor})
	if err != nil {
		t.Fatalf("resume scan error: %v", err)
	}
	var sawX, done bool
	for _, it := range items {
		if it.Kind == ItemKindObservation && filepath.Base(it.Observation.Path) == "x" {
			sawX = true
		}
		if it.Kind == ItemKindDone {
			done = true
		}
	}
	if !sawX {
		t.Error("fallback-to-root resume should have re-observed x")
	}
	if !done {
		t.Error("resume scan did not finish")
	}
}

// TestScanResumeCursorIsRoot resumes with a cursor whose dir equals root
// (rel == "."), another buildResumeStack fallback branch.
func TestScanResumeCursorIsRoot(t *testing.T) {
	t.Parallel()
	e := New(defaultLimits())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "y"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cursor := encodeCursor(resumeCursor{dirPath: root, cookie: 0})
	items, err := collectScan(t, e, t.Context(), Request{Root: root, ResumeCursor: cursor})
	if err != nil {
		t.Fatalf("resume scan error: %v", err)
	}
	var done bool
	for _, it := range items {
		if it.Kind == ItemKindDone {
			done = true
		}
	}
	if !done {
		t.Error("cursor-is-root resume did not finish")
	}
}

// ---------------------------------------------------------------------------
// dirCache.put — exercise the eviction-loop break (maxBytes=0 forces the loop
// to run but the freshly-added entry exceeds budget) and oversize-by-bytes path.
// ---------------------------------------------------------------------------

func TestDirCachePutEvictionEdges(t *testing.T) {
	t.Parallel()

	t.Run("zero byte budget still stores then is over budget", func(t *testing.T) {
		t.Parallel()
		// maxBytes 0: the eviction loop runs (usedBytes+size > 0) but lru is
		// empty so it breaks immediately; the entry is still inserted.
		c := newDirCache(10, 0)
		c.put("/a", []cachedEntry{{obs: Observation{Path: "/a/f"}}})
		// The entry is inserted even though it exceeds the (zero) budget.
		if _, ok := c.get("/a"); !ok {
			t.Error("entry should still be inserted even when over budget")
		}
	})

	t.Run("oversize by entry count is dropped", func(t *testing.T) {
		t.Parallel()
		c := newDirCache(1, 1<<20)
		c.put("/a", []cachedEntry{
			{obs: Observation{Path: "/a/x"}},
			{obs: Observation{Path: "/a/y"}},
		})
		if _, ok := c.get("/a"); ok {
			t.Error("dir with more entries than maxEntriesPerDir must be dropped")
		}
	})

	t.Run("eviction loop frees space for a new dir", func(t *testing.T) {
		t.Parallel()
		// Budget fits exactly one entry; adding a second evicts the first.
		c := newDirCache(10, 130)
		c.put("/a", []cachedEntry{{obs: Observation{Path: "/a/f"}}})
		c.put("/b", []cachedEntry{{obs: Observation{Path: "/b/f"}}})
		if _, ok := c.get("/a"); ok {
			t.Error("/a should have been evicted to make room for /b")
		}
		if _, ok := c.get("/b"); !ok {
			t.Error("/b should be present after eviction")
		}
	})
}
