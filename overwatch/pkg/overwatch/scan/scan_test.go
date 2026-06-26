package scan

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
)

// ---------------------------------------------------------------------------
// Helpers shared between linux and non-linux tests
// ---------------------------------------------------------------------------

func defaultLimits() overwatch.LimitsConfig {
	return overwatch.LimitsConfig{
		SyscallsPerSec:           10000,
		MaxConcurrentDirScans:    8,
		DefaultScanOpsPerSec:     5000,
		RingCapacity:             256,
		SubscriberBuffer:         64,
		DirCacheMaxEntriesPerDir: 4096,
		DirCacheMemoryBytes:      64 << 20,
	}
}

// ---------------------------------------------------------------------------
// dirCache unit tests (portable)
// ---------------------------------------------------------------------------

func TestDirCacheGetPutInvalidate(t *testing.T) {
	t.Run("miss on empty cache", func(t *testing.T) {
		c := newDirCache(100, 1<<20)
		if _, ok := c.get("/some/dir"); ok {
			t.Error("expected miss on empty cache, got hit")
		}
	})

	t.Run("put and get round-trip", func(t *testing.T) {
		c := newDirCache(100, 1<<20)
		entries := []cachedEntry{
			{obs: Observation{Path: "/a/b"}, lastCookie: 42},
			{obs: Observation{Path: "/a/c"}, lastCookie: 99},
		}
		c.put("/a", entries)
		got, ok := c.get("/a")
		if !ok {
			t.Fatal("expected cache hit after put, got miss")
		}
		if len(got) != len(entries) {
			t.Fatalf("expected %d entries, got %d", len(entries), len(got))
		}
		for i, e := range entries {
			if got[i].obs.Path != e.obs.Path || got[i].lastCookie != e.lastCookie {
				t.Errorf("entry[%d]: got %+v, want %+v", i, got[i], e)
			}
		}
	})

	t.Run("invalidate removes entry", func(t *testing.T) {
		c := newDirCache(100, 1<<20)
		c.put("/a", []cachedEntry{{obs: Observation{Path: "/a/x"}, lastCookie: 1}})
		c.invalidate("/a")
		if _, ok := c.get("/a"); ok {
			t.Error("expected cache miss after invalidate, got hit")
		}
	})

	t.Run("invalidate non-existent is no-op", func(t *testing.T) {
		c := newDirCache(100, 1<<20)
		// Should not panic
		c.invalidate("/nonexistent")
	})

	t.Run("invalidateAll clears all entries", func(t *testing.T) {
		c := newDirCache(100, 1<<20)
		c.put("/a", []cachedEntry{{obs: Observation{Path: "/a/x"}}})
		c.put("/b", []cachedEntry{{obs: Observation{Path: "/b/y"}}})
		c.invalidateAll()
		if _, ok := c.get("/a"); ok {
			t.Error("expected miss for /a after invalidateAll")
		}
		if _, ok := c.get("/b"); ok {
			t.Error("expected miss for /b after invalidateAll")
		}
		if c.usedBytes != 0 {
			t.Errorf("usedBytes not zero after invalidateAll: %d", c.usedBytes)
		}
	})

	t.Run("oversize dir bypasses cache", func(t *testing.T) {
		// maxEntriesPerDir = 2; put 3 entries → should be silently dropped
		c := newDirCache(2, 1<<20)
		entries := make([]cachedEntry, 3)
		for i := range entries {
			entries[i] = cachedEntry{obs: Observation{Path: "/big/x"}}
		}
		c.put("/big", entries)
		if _, ok := c.get("/big"); ok {
			t.Error("expected cache miss for oversized directory")
		}
	})

	t.Run("byte budget LRU eviction", func(t *testing.T) {
		// Set a tiny byte budget so the second put evicts the first.
		// One entry costs approxSize() = 16 + len(path) + 8 + 80 + 8 ≈ 112 + pathLen.
		// We'll use a path of 4 bytes → approxSize = 116.
		// Budget: 200 bytes → fits one entry (116 bytes) but not two (232).
		// maxEntriesPerDir = 10 so that limit doesn't interfere.
		c := newDirCache(10, 200)
		entryA := []cachedEntry{{obs: Observation{Path: "/a/f"}, lastCookie: 1}}
		entryB := []cachedEntry{{obs: Observation{Path: "/b/f"}, lastCookie: 2}}
		c.put("/a", entryA)
		// /a should be cached now.
		if _, ok := c.get("/a"); !ok {
			t.Fatal("/a should be in cache after first put")
		}
		// put /b — this should evict /a since budget is too small for both.
		c.put("/b", entryB)
		_, hitA := c.get("/a")
		_, hitB := c.get("/b")
		if hitA {
			t.Error("/a should have been evicted after /b was added with tiny budget")
		}
		if !hitB {
			t.Error("/b should be in cache after put")
		}
	})

	t.Run("re-put same dir updates and removes old size", func(t *testing.T) {
		c := newDirCache(10, 1<<20)
		e1 := []cachedEntry{{obs: Observation{Path: "/a/x"}}}
		e2 := []cachedEntry{{obs: Observation{Path: "/a/x"}}, {obs: Observation{Path: "/a/y"}}}
		c.put("/a", e1)
		sizeBefore := c.usedBytes
		c.put("/a", e2)
		sizeAfter := c.usedBytes
		if sizeAfter <= sizeBefore {
			t.Errorf(
				"expected usedBytes to grow after re-put with more entries; before=%d after=%d",
				sizeBefore,
				sizeAfter,
			)
		}
		got, ok := c.get("/a")
		if !ok {
			t.Fatal("expected cache hit after re-put")
		}
		if len(got) != 2 {
			t.Errorf("expected 2 entries after re-put, got %d", len(got))
		}
	})

	t.Run("LRU ordering: get promotes to front", func(t *testing.T) {
		// Budget fits exactly 2 entries. Put /a and /b. Access /a to promote it.
		// Put /c — /b (LRU) should be evicted, /a survives.
		// Each entry: path len 4 (/x/f) → approxSize = 116. Budget 250 → 2 fit.
		c := newDirCache(10, 250)
		eA := []cachedEntry{{obs: Observation{Path: "/a/f"}}}
		eB := []cachedEntry{{obs: Observation{Path: "/b/f"}}}
		eC := []cachedEntry{{obs: Observation{Path: "/c/f"}}}
		c.put("/a", eA)
		c.put("/b", eB)
		// promote /a to MRU
		c.get("/a")
		// adding /c should evict /b (LRU), not /a
		c.put("/c", eC)
		if _, ok := c.get("/a"); !ok {
			t.Error("/a should survive because it was promoted to MRU before /c was added")
		}
		if _, ok := c.get("/b"); ok {
			t.Error("/b should have been evicted (it was LRU when /c was added)")
		}
		if _, ok := c.get("/c"); !ok {
			t.Error("/c should be in cache after put")
		}
	})

	t.Run("usedBytes stays consistent through evictions", func(t *testing.T) {
		c := newDirCache(10, 300)
		for i := range 10 {
			dir := "/d" + string(rune('a'+i))
			c.put(dir, []cachedEntry{{obs: Observation{Path: dir + "/f"}}})
		}
		// Walk every entry in lru and sum sizes, compare with usedBytes.
		c.mu.Lock()
		var summed int64
		el := c.lru.Front()
		for el != nil {
			summed += el.Value.(*dirCacheEntry).size //nolint:forcetypeassert
			el = el.Next()
		}
		c.mu.Unlock()
		if c.usedBytes != summed {
			t.Errorf("usedBytes=%d does not match sum of lru entry sizes=%d", c.usedBytes, summed)
		}
	})
}

// ---------------------------------------------------------------------------
// Engine.Invalidate / InvalidateAll (portable wrappers around dirCache)
// ---------------------------------------------------------------------------

func TestEngineInvalidate(t *testing.T) {
	e := New(defaultLimits())
	e.cache.put("/foo", []cachedEntry{{obs: Observation{Path: "/foo/bar"}}})
	if _, ok := e.cache.get("/foo"); !ok {
		t.Fatal("expected cache hit before Invalidate")
	}
	e.Invalidate("/foo")
	if _, ok := e.cache.get("/foo"); ok {
		t.Error("expected cache miss after Invalidate")
	}
}

func TestEngineInvalidateAll(t *testing.T) {
	e := New(defaultLimits())
	e.cache.put("/a", []cachedEntry{{obs: Observation{Path: "/a/x"}}})
	e.cache.put("/b", []cachedEntry{{obs: Observation{Path: "/b/y"}}})
	e.InvalidateAll()
	if _, ok := e.cache.get("/a"); ok {
		t.Error("expected cache miss for /a after InvalidateAll")
	}
	if _, ok := e.cache.get("/b"); ok {
		t.Error("expected cache miss for /b after InvalidateAll")
	}
}

// ---------------------------------------------------------------------------
// approxSize sanity
// ---------------------------------------------------------------------------

func TestCachedEntryApproxSize(t *testing.T) {
	e := cachedEntry{obs: Observation{Path: "/a/b/c"}, lastCookie: 1}
	sz := e.approxSize()
	if sz <= 0 {
		t.Errorf("approxSize must be positive, got %d", sz)
	}
	// Path is 6 bytes; overhead is 112. Total should be 118.
	const want = int64(6 + 16 + 8 + 80 + 8)
	if sz != want {
		t.Errorf("approxSize = %d, want %d", sz, want)
	}
}

// ---------------------------------------------------------------------------
// New engine construction sanity
// ---------------------------------------------------------------------------

func TestNewEngine(t *testing.T) {
	limits := defaultLimits()
	e := New(limits)
	if e == nil {
		t.Fatal("New returned nil")
	}
	if e.globalRL == nil {
		t.Error("globalRL is nil")
	}
	if e.globalSem == nil {
		t.Error("globalSem is nil")
	}
	if e.cache == nil {
		t.Error("cache is nil")
	}
}

// ---------------------------------------------------------------------------
// dirCache concurrent safety (races would be caught by -race)
// ---------------------------------------------------------------------------

func TestDirCacheConcurrentAccess(t *testing.T) {
	c := newDirCache(100, 1<<20)
	done := make(chan struct{})
	const goroutines = 20

	for i := range goroutines {
		go func(id int) {
			defer func() { done <- struct{}{} }()
			dir := "/dir" + string(rune('a'+id%10))
			entries := []cachedEntry{{obs: Observation{Path: dir + "/f"}}}
			for range 50 {
				c.put(dir, entries)
				c.get(dir)
				c.invalidate(dir)
			}
		}(i)
	}
	for range goroutines {
		<-done
	}
}

// ---------------------------------------------------------------------------
// cursorVersion constant is exported-enough for tests (internal pkg access)
// ---------------------------------------------------------------------------

func TestCursorVersion(t *testing.T) {
	if cursorVersion != 1 {
		t.Errorf("cursorVersion: expected 1, got %d", cursorVersion)
	}
}

// ---------------------------------------------------------------------------
// encodeCursor / decodeCursor round-trip (linux-only types used here but
// the functions themselves are callable from any file in the package)
// ---------------------------------------------------------------------------

// The cursor codec is linux-tagged, so these tests are in scan_linux_test.go.
// This file intentionally stays portable.

// ---------------------------------------------------------------------------
// Request zero-value sanity
// ---------------------------------------------------------------------------

func TestRequestZeroValue(t *testing.T) {
	var r Request
	if r.Root != "" {
		t.Errorf("zero-value Root should be empty")
	}
	if r.MaxOpsPerSec != 0 {
		t.Errorf("zero-value MaxOpsPerSec should be 0")
	}
	if r.ResumeCursor != nil {
		t.Errorf("zero-value ResumeCursor should be nil")
	}
}

// ---------------------------------------------------------------------------
// Item zero-value + Kind discriminator
// ---------------------------------------------------------------------------

func TestItemKindConstants(t *testing.T) {
	if ItemKindObservation == 0 {
		t.Error("ItemKindObservation must not be zero")
	}
	if ItemKindCursor == 0 {
		t.Error("ItemKindCursor must not be zero")
	}
	if ItemKindDone == 0 {
		t.Error("ItemKindDone must not be zero")
	}
	if ItemKindObservation == ItemKindCursor || ItemKindObservation == ItemKindDone ||
		ItemKindCursor == ItemKindDone {
		t.Error("ItemKind constants must be distinct")
	}
}

// ---------------------------------------------------------------------------
// Cursor.Bytes identity through Item embedding
// ---------------------------------------------------------------------------

func TestCursorBytesEmbedding(t *testing.T) {
	want := []byte{0x01, 0x02, 0x03}
	item := Item{
		Kind:   ItemKindCursor,
		Cursor: Cursor{Bytes: want},
	}
	if !bytes.Equal(item.Cursor.Bytes, want) {
		t.Errorf("Cursor.Bytes: got %v, want %v", item.Cursor.Bytes, want)
	}
}

// ---------------------------------------------------------------------------
// ActiveScans counter
// ---------------------------------------------------------------------------

// TestActiveScans verifies that ActiveScans is incremented while a Scan
// iteration is in progress and returns to zero after the iterator finishes,
// including after an early break and after an error yield. Works on all
// platforms: on non-Linux the iterator immediately yields an error and returns.
func TestActiveScans(t *testing.T) {
	e := New(defaultLimits())

	// A tiny tree: scanning "/" here would walk the entire host filesystem
	// under the rate limiter and never finish within the test timeout.
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if got := e.ActiveScans(); got != 0 {
		t.Fatalf("ActiveScans before any scan: got %d, want 0", got)
	}

	// Single scan: exhaust the iterator (error or done) and confirm counter returns to 0.
	for range e.Scan(t.Context(), Request{Root: dir}) {
		// consume all items; on non-Linux this is zero iterations (the error path
		// is handled by the iterator returning without yielding)
	}
	if got := e.ActiveScans(); got != 0 {
		t.Errorf("ActiveScans after exhausted scan: got %d, want 0", got)
	}

	// Early-break path: break out of the first item and confirm counter is
	// decremented via defer even when the caller does not exhaust the iterator.
	for range e.Scan(t.Context(), Request{Root: dir}) {
		break
	}
	if got := e.ActiveScans(); got != 0 {
		t.Errorf("ActiveScans after early-break scan: got %d, want 0", got)
	}

	// Concurrent test: N goroutines each run a scan; confirm the counter returns
	// to 0 after all finish. We use channels (not WaitGroup copies) for signalling.
	const N = 5
	done := make(chan struct{}, N)
	for range N {
		go func() {
			for range e.Scan(t.Context(), Request{Root: dir}) {
				// consume
			}
			done <- struct{}{}
		}()
	}
	for range N {
		<-done
	}
	if got := e.ActiveScans(); got != 0 {
		t.Errorf("ActiveScans after %d concurrent scans: got %d, want 0", N, got)
	}
}
