//go:build linux

package scan

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"time"

	"golang.org/x/time/rate"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
)

// ---------------------------------------------------------------------------
// Engine.Scan — linux implementation
// (cursor wire codec lives in cursor.go; it is portable)
// ---------------------------------------------------------------------------

// Scan starts a depth-first walk of req.Root and streams results via an
// [iter.Seq2][Item, error] iterator. The caller pulls items by ranging over
// the returned iterator; cancelling ctx stops the walk.
//
// The walk honours both the per-request rate cap (req.MaxOpsPerSec) and the
// global budget set at construction time. Every syscall (getdents batch,
// lstat, open) acquires both limiters before executing.
//
// If req.ResumeCursor is non-nil the walk resumes from the encoded cursor
// position; entries before the cursor in DFS order are not re-emitted.
// Note that entries created between the original walk and the resume may
// appear or not appear — acceptable per the PLAN §3.1 spec.
func (e *Engine) Scan(ctx context.Context, req Request) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		e.activeScans.Add(1)
		defer e.activeScans.Add(-1)

		// Build per-request rate limiter.
		opsPerSec := req.MaxOpsPerSec
		if opsPerSec <= 0 {
			opsPerSec = float64(e.limits.DefaultScanOpsPerSec)
		}
		burst := max(int(opsPerSec), 1)
		reqRL := rate.NewLimiter(rate.Limit(opsPerSec), burst)

		// Build filter.
		filter, err := overwatch.NewFilter(req.Root, req.Include, req.Exclude)
		if err != nil {
			yield(Item{}, fmt.Errorf("%w: invalid filter: %w", ErrInvalidRequest, err))
			return
		}

		// Decode resume cursor (may be nil = start from beginning).
		var resume *resumeCursor
		if len(req.ResumeCursor) > 0 {
			rc, err := decodeCursor(req.ResumeCursor)
			if err != nil {
				yield(Item{}, fmt.Errorf("%w: bad resume cursor: %w", ErrInvalidRequest, err))
				return
			}
			resume = &rc
		}

		w := &walker{
			engine:   e,
			ctx:      ctx,
			filter:   filter,
			globalRL: e.globalRL,
			reqRL:    reqRL,
			resume:   resume,
		}
		w.run(yield)
	}
}

// ---------------------------------------------------------------------------
// walker — per-request DFS state
// ---------------------------------------------------------------------------

// checkpointEvery controls how often cursor checkpoints are emitted.
// A checkpoint is emitted after this many entries are observed.
const checkpointEvery = 1000

type walker struct {
	engine *Engine
	//nolint:containedctx // per-request state struct; ctx lifetime == walk lifetime
	ctx      context.Context
	filter   *overwatch.Filter
	globalRL *rate.Limiter
	reqRL    *rate.Limiter
	resume   *resumeCursor

	// resumeSubdirsPreloaded is set when buildResumeStack has already pushed all
	// subdirectories of the resume (cursor) directory onto the DFS stack.
	// When true, scanDir skips subdir collection for the resume directory so
	// they are not duplicated on the stack.
	resumeSubdirsPreloaded bool

	dirsVisited     uint64
	entriesObserved uint64
	sinceCheckpoint uint64
	lastCursor      []byte
}

// waitLimiters acquires one token from both the global and per-request rate
// limiters. It honours ctx cancellation. This must be called before every
// syscall that touches the filesystem.
func (w *walker) waitLimiters() error {
	if err := w.globalRL.Wait(w.ctx); err != nil {
		return err
	}
	return w.reqRL.Wait(w.ctx)
}

// run executes the depth-first walk, feeding items into yield.
// It returns when the walk is complete, ctx is cancelled, or yield returns false.
func (w *walker) run(yield func(Item, error) bool) {
	root := w.filter.Root()

	// Build the initial DFS stack.
	//
	// Fresh scan: stack = [root].
	//
	// Resume scan: re-derive the full pending DFS state from the cursor path
	// (PLAN §4.3).  Because subdirectory recursion is in SORTED order, the
	// pending state is fully recoverable.  See buildResumeStack for details.
	var stack []string
	if w.resume != nil {
		stack = w.buildResumeStack(root)
	} else {
		stack = []string{root}
	}

	for len(stack) > 0 {
		// Pop from front (DFS order: process current dir before siblings).
		dir := stack[0]
		stack = stack[1:]

		// Determine if this is the resume dir.
		var cookie int64
		isResumeDir := false
		if w.resume != nil && w.resume.dirPath == dir {
			cookie = w.resume.cookie
			isResumeDir = true
		}

		subdirs, cont := w.scanDir(dir, cookie, isResumeDir, yield)
		if !cont {
			return
		}

		if isResumeDir && w.resumeSubdirsPreloaded {
			// Subdirs of the cursor dir were pre-loaded onto the stack by
			// buildResumeStack; scanDir returned none for it.  Nothing to prepend.
		} else {
			// Sort subdirs and prepend to stack (DFS: process children next).
			slices.Sort(subdirs)
			stack = append(subdirs, stack...)
		}
	}

	// Emit final done item.
	yield(Item{ //nolint:errcheck // yield return ignored after done
		Kind: ItemKindDone,
		Time: time.Now(),
		Done: Done{
			DirsVisited:     w.dirsVisited,
			EntriesObserved: w.entriesObserved,
		},
	}, nil)
}

// scanDir enumerates a single directory. It returns (subdirNames, continueWalk).
// If continueWalk is false the caller must stop the walk immediately.
//
// When isResumeDir is true AND w.resumeSubdirsPreloaded is true, scanDir does
// NOT return any subdirectory paths (they were already pushed onto the stack by
// buildResumeStack). The cookie-offset enumeration may still encounter subdir
// entries; they are observed as normal observations but not returned as subdirs.
func (w *walker) scanDir(
	dir string,
	cookie int64,
	isResumeDir bool,
	yield func(Item, error) bool,
) (subdirs []string, cont bool) {
	// Acquire global semaphore slot for this in-flight directory scan.
	if err := w.engine.globalSem.Acquire(w.ctx, 1); err != nil {
		yield(Item{}, err)
		return nil, false
	}
	defer w.engine.globalSem.Release(1)

	// Check cache (only for non-resume, non-filtered dirs starting from offset 0).
	if !isResumeDir && cookie == 0 {
		if cached, ok := w.engine.cache.get(dir); ok {
			// Feed cached entries through the filter and yield them.
			for _, ce := range cached {
				if ce.obs.Stat != nil && ce.obs.Stat.Mode.IsDir() {
					subdirs = append(subdirs, ce.obs.Path)
				}
				if !w.filter.Match(ce.obs.Path) {
					continue
				}
				w.entriesObserved++
				w.sinceCheckpoint++
				if !yield(Item{
					Kind:        ItemKindObservation,
					Time:        time.Now(),
					Observation: ce.obs,
				}, nil) {
					return nil, false
				}
				if w.sinceCheckpoint >= checkpointEvery {
					if !w.emitCheckpoint(dir, ce.lastCookie, yield) {
						return nil, false
					}
				}
			}
			w.dirsVisited++
			return subdirs, true
		}
	}

	// Use singleflight to collapse duplicate concurrent enumerations of the
	// same directory. The key includes the cookie so resumes don't collide
	// with fresh scans.
	sfKey := fmt.Sprintf("%s\x00%d", dir, cookie)

	// We can't use singleflight for streaming (it returns a single value),
	// so we use it only when cookie==0 (fresh scan that could be cached).
	// Resume scans bypass singleflight to avoid incorrect sharing.
	var allEntries []cachedEntry

	if !isResumeDir && cookie == 0 {
		v, err, _ := w.engine.sf.Do(sfKey, func() (any, error) {
			return w.enumerateDir(dir, 0)
		})
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				yield(Item{}, err)
				return nil, false
			}
			// Non-fatal: log by emitting nothing for this dir and continue.
			return nil, true
		}
		allEntries = v.([]cachedEntry) //nolint:forcetypeassert // known type from closure
	} else {
		var err error
		allEntries, err = w.enumerateDir(dir, cookie)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				yield(Item{}, err)
				return nil, false
			}
			return nil, true
		}
	}

	// Cache the result if the directory is small enough and this was a fresh scan.
	if !isResumeDir && cookie == 0 && len(allEntries) <= w.engine.limits.DirCacheMaxEntriesPerDir {
		w.engine.cache.put(dir, allEntries)
	}

	// Yield entries and collect subdirs.
	// For the resume dir with pre-loaded subdirs: still yield all observations
	// from the cookie-offset enumeration, but do NOT add dirs to the returned
	// subdirs slice (buildResumeStack already put them on the stack).
	collectSubdirs := !isResumeDir || !w.resumeSubdirsPreloaded
	for _, e := range allEntries {
		if collectSubdirs && e.obs.Stat != nil && e.obs.Stat.Mode.IsDir() {
			subdirs = append(subdirs, e.obs.Path)
		}
		if !w.filter.Match(e.obs.Path) {
			continue
		}
		w.entriesObserved++
		w.sinceCheckpoint++
		if !yield(Item{
			Kind:        ItemKindObservation,
			Time:        time.Now(),
			Observation: e.obs,
		}, nil) {
			return nil, false
		}
		if w.sinceCheckpoint >= checkpointEvery {
			if !w.emitCheckpoint(dir, e.lastCookie, yield) {
				return nil, false
			}
		}
	}

	w.dirsVisited++
	return subdirs, true
}

// emitCheckpoint emits a cursor checkpoint item.
func (w *walker) emitCheckpoint(dir string, cookie int64, yield func(Item, error) bool) bool {
	w.sinceCheckpoint = 0
	cursorBytes := encodeCursor(resumeCursor{dirPath: dir, cookie: cookie})
	w.lastCursor = cursorBytes
	return yield(Item{
		Kind:   ItemKindCursor,
		Time:   time.Now(),
		Cursor: Cursor{Bytes: cursorBytes},
	}, nil)
}
