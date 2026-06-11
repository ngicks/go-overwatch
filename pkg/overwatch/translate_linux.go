//go:build linux

package overwatch

import (
	"errors"
	"path/filepath"
	"time"

	"github.com/ngicks/go-overwatch/internal/fanotify"
)

// translateFanotifyEvent converts one raw [fanotify.Event] into zero or more
// domain [Item] values and a count of stale-handle resolution failures.
//
// This is a pure function (no global state, no side effects beyond reading the
// resolver cache) so it can be driven in unit tests with synthetic events
// without requiring CAP_SYS_ADMIN.
//
// Rules:
//   - Overflow events must be handled by the caller before calling this
//     function; they are ignored here and produce no output.
//   - FAN_RENAME → single EventKindMove with OldPath + Path from the OLD/NEW
//     DFID_NAME records. A stale handle on either side leaves that field empty.
//   - All other mask bits → one EventKind each (see maskToKind).
//   - Events whose kind is not in enabledKinds are dropped.
//   - IsDir is propagated from the fanotify FAN_ONDIR flag.
//   - Directory-touching events (CREATE/DELETE/RENAME on a directory) call
//     resolver.InvalidateAll so cached paths stay coherent.
//
// The stale return value counts how many handle resolutions returned
// [fanotify.ErrStaleHandle]. The caller accumulates this into w.staleCount.
func translateFanotifyEvent(
	raw fanotify.Event,
	r *fanotify.Resolver,
	enabledKinds map[EventKind]bool,
) (items []Item, stale int) {
	if raw.Overflow {
		return nil, 0
	}

	now := time.Now()

	// FAN_RENAME is paired old/new; translate to a single EventKindMove.
	if raw.Mask&fanotify.MaskRename != 0 {
		if !enabledKinds[EventKindMove] {
			return nil, 0
		}

		oldPath, oldStale := resolveEntry(raw.Old, r)
		newPath, newStale := resolveEntry(raw.New, r)
		stale += btoi(oldStale) + btoi(newStale)

		// Directory renames invalidate cached dir-handle → path mappings.
		if raw.IsDir {
			r.InvalidateAll()
		}

		item := NewFileEventItem(FileEvent{
			Time:    now,
			Kind:    EventKindMove,
			Origin:  OriginFanotify,
			OldPath: oldPath,
			Path:    newPath,
			IsDir:   raw.IsDir,
		})
		return []Item{item}, stale
	}

	// All other event types: each set mask bit maps to one domain item.
	// A single fanotify event can have multiple bits set (e.g. CREATE|ONDIR).
	for _, mapping := range maskKindTable {
		if raw.Mask&mapping.mask == 0 {
			continue
		}
		if !enabledKinds[mapping.kind] {
			continue
		}

		path, pathStale := resolveEntry(raw.Entry, r)
		stale += btoi(pathStale)

		// Directory create/delete invalidates resolver cache.
		if raw.IsDir && (mapping.kind == EventKindCreate || mapping.kind == EventKindDelete) {
			r.InvalidateAll()
		}

		item := NewFileEventItem(FileEvent{
			Time:   now,
			Kind:   mapping.kind,
			Origin: OriginFanotify,
			Path:   path,
			IsDir:  raw.IsDir,
		})
		items = append(items, item)
	}

	return items, stale
}

// maskKindTable defines the ordered mapping from fanotify mask bits to domain
// EventKind values. Order is stable; multiple bits in one event produce items
// in this order.
var maskKindTable = []struct {
	mask uint64
	kind EventKind
}{
	{fanotify.MaskCreate, EventKindCreate},
	{fanotify.MaskDelete, EventKindDelete},
	{fanotify.MaskModify, EventKindModify},
	{fanotify.MaskCloseWrite, EventKindCloseWrite},
	{fanotify.MaskAttrib, EventKindAttrib},
}

// resolveEntry resolves a [fanotify.DirEntry] to an absolute path by looking
// up the directory handle and joining the entry name. Returns ("", true) when
// the handle is stale (directory gone). Returns ("", false) for a zero-value
// DirEntry (no handle available).
func resolveEntry(entry fanotify.DirEntry, r *fanotify.Resolver) (path string, stale bool) {
	if entry.Dir.Bytes == nil {
		return "", false
	}
	dirPath, err := r.Resolve(entry.Dir)
	if err != nil {
		if errors.Is(err, fanotify.ErrStaleHandle) {
			return "", true
		}
		// Unexpected resolution error; treat as stale.
		return "", true
	}
	if entry.Name == "" {
		return dirPath, false
	}
	return filepath.Join(dirPath, entry.Name), false
}

// btoi converts a bool to an int (1 if true, 0 if false).
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
