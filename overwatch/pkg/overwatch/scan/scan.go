// Package scan implements the M3 scan engine for go-overwatch.
//
// # Architecture
//
// The engine is built around three concepts:
//
//  1. A global budget that enforces resource limits across all concurrent scan
//     requests: a [rate.Limiter] for total syscalls/sec and a
//     [semaphore.Weighted] for in-flight directory scans.
//
//  2. A per-request walk driven by [Engine.Scan] that owns its own DFS stack,
//     per-request [rate.Limiter] (pace cap), and [Filter] instance. Results
//     are streamed via [iter.Seq2][Item, error].
//
//  3. A shared [dirCache] (LRU, memory-bounded) and [singleflight.Group] that
//     dedup overlapping walks of the same directory.
//
// # Root validation
//
// [Engine.Scan] does NOT validate that the requested root is under a
// configured watch root. That contract is enforced by the [Watcher] layer that
// wraps this engine. A caller that invokes Scan directly must ensure the root
// is appropriate.
//
// # Cursor encoding
//
// Resume cursors are versioned binary blobs:
//
//	byte(1)               — format version (currently 1)
//	uint32 (big-endian)   — length of the dir-path string
//	[]byte                — dir path (absolute, UTF-8)
//	int64 (big-endian)    — d_off cookie (lseek position in the directory fd)
//
// The format is intentionally small and opaque. Clients must treat it as
// []byte; the internal layout may change across daemon versions.
//
// # Linux only
//
// The walk implementation uses [unix.Getdents] and is build-tagged linux. On
// other platforms [Engine.Scan] returns a clear "unsupported platform" error.
package scan

import (
	"container/list"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
)

// ErrInvalidRequest wraps Scan failures caused by the request itself (invalid
// filter patterns, malformed resume cursor) as opposed to filesystem or
// cancellation errors. Callers (e.g. the gRPC handler) match it with
// errors.Is to map to an invalid-argument response.
var ErrInvalidRequest = errors.New("scan: invalid request")

// ---------------------------------------------------------------------------
// Public types: Item and its variants
// ---------------------------------------------------------------------------

// ItemKind discriminates the three variants that can appear in a Scan stream.
type ItemKind uint8

const (
	// ItemKindObservation is a stat-based sighting of a file or directory.
	ItemKindObservation ItemKind = iota + 1
	// ItemKindCursor is a periodic checkpoint the caller can use to resume
	// a multi-hour walk after disconnection.
	ItemKindCursor
	// ItemKindDone is the final item in a successful scan. After yielding Done
	// the iterator returns (zero, nil) on the next call.
	ItemKindDone
)

// Observation is an idempotent assertion: "this path exists with these
// attributes right now". It mirrors the proto Observation message.
type Observation struct {
	Path string
	Stat *overwatch.StatInfo
}

// Cursor is a periodic checkpoint emitted into the scan stream. The Bytes
// field is an opaque blob that can be passed back as [Request.ResumeCursor] to
// resume the walk from approximately this position.
type Cursor struct {
	Bytes []byte
}

// Done is the final item yielded by a successful scan. It signals that the
// scope was fully covered (modulo the documented mutation caveats).
type Done struct {
	DirsVisited     uint64
	EntriesObserved uint64
}

// Item is a discriminated union of the three scan output types.
// Exactly one of Observation, Cursor, or Done is valid; Kind identifies which.
type Item struct {
	Kind        ItemKind
	Time        time.Time
	Observation Observation
	Cursor      Cursor
	Done        Done
}

// ---------------------------------------------------------------------------
// Request
// ---------------------------------------------------------------------------

// Request carries the per-scan parameters.
type Request struct {
	// Root is the directory subtree to walk. Must be an absolute path.
	// The caller (Watcher layer) is responsible for validating that Root is
	// under a configured watch root before calling Engine.Scan.
	Root string

	// Include and Exclude are doublestar glob patterns relative to Root.
	// They are forwarded to [overwatch.NewFilter]. Empty Include = accept all.
	Include []string
	Exclude []string

	// MaxOpsPerSec is the per-request rate cap (syscalls/sec). Zero means
	// use the engine's default (LimitsConfig.DefaultScanOpsPerSec). The
	// effective rate is always additionally capped by the global budget.
	MaxOpsPerSec float64

	// ResumeCursor is an opaque blob previously returned as [Item.Cursor].
	// When non-nil the walk resumes from the encoded position instead of
	// starting at Root.
	ResumeCursor []byte
}

// ---------------------------------------------------------------------------
// Engine
// ---------------------------------------------------------------------------

// Engine is the scan engine. Construct one via [New] from a [LimitsConfig].
// It is safe to call [Engine.Scan] concurrently from multiple goroutines.
// The Scan method is implemented per-platform (scan_linux.go / scan_other.go).
type Engine struct {
	limits overwatch.LimitsConfig

	// activeScans counts in-flight Scan iterations. Incremented when a Scan
	// iteration starts, decremented when the iterator returns (including on
	// early break or error). Use [Engine.ActiveScans] to read the value.
	activeScans atomic.Int64

	// Global budget shared by all concurrent scans.
	globalRL  *rate.Limiter
	globalSem *semaphore.Weighted

	// sf deduplicates concurrent walks of the same directory.
	sf singleflight.Group

	// cache is the size-bounded LRU directory result cache.
	cache *dirCache
}

// New constructs an Engine from the limits portion of the config.
func New(limits overwatch.LimitsConfig) *Engine {
	return &Engine{
		limits:    limits,
		globalRL:  rate.NewLimiter(rate.Limit(limits.SyscallsPerSec), limits.SyscallsPerSec),
		globalSem: semaphore.NewWeighted(int64(limits.MaxConcurrentDirScans)),
		cache:     newDirCache(limits.DirCacheMaxEntriesPerDir, limits.DirCacheMemoryBytes),
	}
}

// ActiveScans returns the number of in-flight Scan iterations. The counter is
// incremented when a Scan iteration function begins executing (i.e. the first
// time the caller ranges over the returned iterator) and decremented when the
// iterator returns — including after an early break or an error yield.
func (e *Engine) ActiveScans() int {
	return int(e.activeScans.Load())
}

// Invalidate removes the cached result for dirPath so the next scan of that
// directory re-enumerates it from the filesystem. Called by the fanotify pump
// whenever an event touches a directory.
func (e *Engine) Invalidate(dirPath string) {
	e.cache.invalidate(dirPath)
}

// InvalidateAll clears the entire directory cache.
func (e *Engine) InvalidateAll() {
	e.cache.invalidateAll()
}

// ---------------------------------------------------------------------------
// cachedEntry — unit stored in dirCache
// ---------------------------------------------------------------------------

type cachedEntry struct {
	obs        Observation
	lastCookie int64 // d_off of this entry's dirent (for cursor checkpoints)
}

// approxSize returns a rough memory estimate for a single cachedEntry.
func (e cachedEntry) approxSize() int64 {
	// string header (16 bytes) + path bytes + StatInfo pointer (8) + StatInfo struct (~80 bytes) +
	// lastCookie (8)
	const overhead = 16 + 8 + 80 + 8
	return int64(len(e.obs.Path)) + overhead
}

// ---------------------------------------------------------------------------
// dirCache — size-bounded LRU cache of per-directory enumeration results
// ---------------------------------------------------------------------------

// dirCacheEntry is stored in the LRU list and indexed by the map.
type dirCacheEntry struct {
	dir     string
	entries []cachedEntry
	size    int64 // approx bytes consumed by this entry
}

// dirCache is a memory-bounded LRU cache. It is safe for concurrent use.
type dirCache struct {
	mu               sync.Mutex
	maxEntriesPerDir int
	maxBytes         int64
	usedBytes        int64
	index            map[string]*list.Element // dir → *list.Element
	lru              *list.List               // front = MRU, back = LRU
}

func newDirCache(maxEntriesPerDir int, maxBytes int64) *dirCache {
	return &dirCache{
		maxEntriesPerDir: maxEntriesPerDir,
		maxBytes:         maxBytes,
		index:            make(map[string]*list.Element),
		lru:              list.New(),
	}
}

// get returns the cached entries for dir, promoting it to MRU position.
func (c *dirCache) get(dir string) ([]cachedEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.index[dir]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*dirCacheEntry).entries, true //nolint:forcetypeassert // known type
}

// put stores entries for dir in the cache. Entries whose count exceeds
// maxEntriesPerDir are silently dropped. Evicts LRU entries until under
// maxBytes.
func (c *dirCache) put(dir string, entries []cachedEntry) {
	if len(entries) > c.maxEntriesPerDir {
		return
	}
	var size int64
	for _, e := range entries {
		size += e.approxSize()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Evict existing entry for dir if present.
	if el, ok := c.index[dir]; ok {
		old := el.Value.(*dirCacheEntry) //nolint:forcetypeassert
		c.usedBytes -= old.size
		c.lru.Remove(el)
		delete(c.index, dir)
	}

	// Evict LRU entries until there is room.
	for c.usedBytes+size > c.maxBytes && c.lru.Len() > 0 {
		tail := c.lru.Back()
		if tail == nil {
			break
		}
		victim := tail.Value.(*dirCacheEntry) //nolint:forcetypeassert
		c.usedBytes -= victim.size
		c.lru.Remove(tail)
		delete(c.index, victim.dir)
	}

	dce := &dirCacheEntry{dir: dir, entries: entries, size: size}
	el := c.lru.PushFront(dce)
	c.index[dir] = el
	c.usedBytes += size
}

// invalidate removes the cache entry for dir.
func (c *dirCache) invalidate(dir string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.index[dir]; ok {
		old := el.Value.(*dirCacheEntry) //nolint:forcetypeassert
		c.usedBytes -= old.size
		c.lru.Remove(el)
		delete(c.index, dir)
	}
}

// invalidateAll clears the entire cache.
func (c *dirCache) invalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.Init()
	c.index = make(map[string]*list.Element)
	c.usedBytes = 0
}
