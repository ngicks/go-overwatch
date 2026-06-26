//go:build linux

package overwatch

import (
	"context"
	"errors"
	"iter"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ngicks/go-overwatch/overwatch/internal/fanotify"
)

// ---------------------------------------------------------------------------
// Shared fake types. These implement the consumer-side interfaces defined in
// pump_linux.go (pathResolver, eventListener) and scanhook.go (DirInvalidator).
// They are OWNED by this file; the sibling pump_extra_linux_test.go must not
// redeclare them.
// ---------------------------------------------------------------------------

// tpResolveResult is a canned Resolve outcome for tpFakeResolver.byKey.
type tpResolveResult struct {
	path string
	err  error
}

// tpFakeResolver is a fake pathResolver returning canned paths per handle key.
type tpFakeResolver struct {
	// byKey maps FileHandle.Key() -> (path, err). If a handle isn't present,
	// the default path/err is returned.
	byKey         map[string]tpResolveResult
	defaultPath   string
	defaultErr    error
	invalidateAll int // count of InvalidateAll calls
}

func (r *tpFakeResolver) Resolve(fh fanotify.FileHandle) (string, error) {
	if r.byKey != nil {
		if res, ok := r.byKey[fh.Key()]; ok {
			return res.path, res.err
		}
	}
	return r.defaultPath, r.defaultErr
}

func (r *tpFakeResolver) InvalidateAll() { r.invalidateAll++ }
func (r *tpFakeResolver) Close() error   { return nil }

// tpFakeListener is a fake eventListener that yields a fixed sequence of events
// and then either yields a single error (if err is set) or blocks on ctx.Done.
type tpFakeListener struct {
	events  []fanotify.Event // emitted in order, then iterator blocks on ctx.Done
	err     error            // if non-nil, yielded once (with zero Event) after events
	marked  []string         // record MarkFilesystem call paths
	markErr error
}

func (l *tpFakeListener) Events(ctx context.Context) iter.Seq2[fanotify.Event, error] {
	return func(yield func(fanotify.Event, error) bool) {
		for _, e := range l.events {
			if !yield(e, nil) {
				return
			}
		}
		if l.err != nil {
			yield(fanotify.Event{}, l.err) // drives pumpFsid's error return
			return
		}
		<-ctx.Done() // block until cancelled (mirrors real listener)
	}
}

func (l *tpFakeListener) MarkFilesystem(path string, mask uint64) error {
	_ = mask
	l.marked = append(l.marked, path)
	return l.markErr
}

func (l *tpFakeListener) Close() error { return nil }

// tpFakeInvalidator is a fake DirInvalidator that records invalidation calls.
type tpFakeInvalidator struct {
	mu       sync.Mutex
	dirs     []string
	allCount int
}

func (d *tpFakeInvalidator) Invalidate(p string) {
	d.mu.Lock()
	d.dirs = append(d.dirs, p)
	d.mu.Unlock()
}

func (d *tpFakeInvalidator) InvalidateAll() {
	d.mu.Lock()
	d.allCount++
	d.mu.Unlock()
}

func (d *tpFakeInvalidator) snapshot() (dirs []string, allCount int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	dirs = append(dirs, d.dirs...)
	return dirs, d.allCount
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// tpHandle builds a non-nil FileHandle (Dir.Bytes != nil) for DirEntry use.
func tpHandle(b ...byte) fanotify.FileHandle {
	if len(b) == 0 {
		b = []byte{1, 2, 3}
	}
	return fanotify.FileHandle{Type: 1, Bytes: b}
}

// tpKinds builds an enabledKinds map with each listed kind set true.
func tpKinds(kinds ...EventKind) map[EventKind]bool {
	m := make(map[EventKind]bool, len(kinds))
	for _, k := range kinds {
		m[k] = true
	}
	return m
}

// tpValidCfg returns a DefaultConfig with a single absolute watch root.
func tpValidCfg(root string) Config {
	cfg := DefaultConfig()
	cfg.Watch = []WatchRoot{{Root: root}}
	return cfg
}

// ---------------------------------------------------------------------------
// A) translateFanotifyEvent
// ---------------------------------------------------------------------------

func TestTranslateFanotifyEvent(t *testing.T) {
	const dirA = "/d"
	const dirB = "/e"

	hA := tpHandle(1, 1, 1)
	hB := tpHandle(2, 2, 2)
	hC := tpHandle(3, 3, 3)

	t.Run("overflow returns nil", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: "/dir"}
		items, stale := translateFanotifyEvent(
			fanotify.Event{Overflow: true}, r, tpKinds(EventKindCreate))
		if items != nil || stale != 0 {
			t.Fatalf("overflow: got items=%v stale=%d, want nil/0", items, stale)
		}
	})

	t.Run("rename both sides resolve", func(t *testing.T) {
		r := &tpFakeResolver{byKey: map[string]tpResolveResult{
			hA.Key(): {path: dirA},
			hB.Key(): {path: dirB},
		}}
		raw := fanotify.Event{
			Mask: fanotify.MaskRename,
			Old:  fanotify.DirEntry{Dir: hA, Name: "old.txt"},
			New:  fanotify.DirEntry{Dir: hB, Name: "new.txt"},
		}
		items, stale := translateFanotifyEvent(raw, r, tpKinds(EventKindMove))
		if len(items) != 1 {
			t.Fatalf("want 1 item, got %d", len(items))
		}
		it := items[0]
		if it.Event.Kind != EventKindMove {
			t.Fatalf("kind = %v, want move", it.Event.Kind)
		}
		if it.Event.OldPath != filepath.Join(dirA, "old.txt") {
			t.Errorf("OldPath = %q, want %q", it.Event.OldPath, filepath.Join(dirA, "old.txt"))
		}
		if it.Event.Path != filepath.Join(dirB, "new.txt") {
			t.Errorf("Path = %q, want %q", it.Event.Path, filepath.Join(dirB, "new.txt"))
		}
		if stale != 0 {
			t.Errorf("stale = %d, want 0", stale)
		}
		if r.invalidateAll != 0 {
			t.Errorf("invalidateAll = %d, want 0 (not a dir rename)", r.invalidateAll)
		}
	})

	t.Run("rename but move disabled", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: dirA}
		raw := fanotify.Event{
			Mask: fanotify.MaskRename,
			Old:  fanotify.DirEntry{Dir: hA, Name: "old.txt"},
			New:  fanotify.DirEntry{Dir: hB, Name: "new.txt"},
		}
		items, stale := translateFanotifyEvent(raw, r, tpKinds(EventKindCreate))
		if items != nil || stale != 0 {
			t.Fatalf("move disabled: got items=%v stale=%d, want nil/0", items, stale)
		}
	})

	t.Run("rename on dir invalidates all", func(t *testing.T) {
		r := &tpFakeResolver{byKey: map[string]tpResolveResult{
			hA.Key(): {path: dirA},
			hB.Key(): {path: dirB},
		}}
		raw := fanotify.Event{
			Mask:  fanotify.MaskRename,
			IsDir: true,
			Old:   fanotify.DirEntry{Dir: hA, Name: "old"},
			New:   fanotify.DirEntry{Dir: hB, Name: "new"},
		}
		items, _ := translateFanotifyEvent(raw, r, tpKinds(EventKindMove))
		if len(items) != 1 || !items[0].Event.IsDir {
			t.Fatalf("want 1 dir item, got %d", len(items))
		}
		if r.invalidateAll != 1 {
			t.Errorf("invalidateAll = %d, want 1", r.invalidateAll)
		}
	})

	t.Run("rename old side stale", func(t *testing.T) {
		r := &tpFakeResolver{byKey: map[string]tpResolveResult{
			hA.Key(): {err: fanotify.ErrStaleHandle},
			hB.Key(): {path: dirB},
		}}
		raw := fanotify.Event{
			Mask: fanotify.MaskRename,
			Old:  fanotify.DirEntry{Dir: hA, Name: "old.txt"},
			New:  fanotify.DirEntry{Dir: hB, Name: "new.txt"},
		}
		items, stale := translateFanotifyEvent(raw, r, tpKinds(EventKindMove))
		if len(items) != 1 {
			t.Fatalf("want 1 item, got %d", len(items))
		}
		if items[0].Event.OldPath != "" {
			t.Errorf("OldPath = %q, want empty (stale)", items[0].Event.OldPath)
		}
		if items[0].Event.Path != filepath.Join(dirB, "new.txt") {
			t.Errorf("Path = %q, want %q", items[0].Event.Path, filepath.Join(dirB, "new.txt"))
		}
		if stale < 1 {
			t.Errorf("stale = %d, want >= 1", stale)
		}
	})

	// Each non-rename kind individually.
	nonRename := []struct {
		name string
		mask uint64
		kind EventKind
	}{
		{"create", fanotify.MaskCreate, EventKindCreate},
		{"delete", fanotify.MaskDelete, EventKindDelete},
		{"modify", fanotify.MaskModify, EventKindModify},
		{"close_write", fanotify.MaskCloseWrite, EventKindCloseWrite},
		{"attrib", fanotify.MaskAttrib, EventKindAttrib},
	}
	for _, tc := range nonRename {
		t.Run("single kind "+tc.name, func(t *testing.T) {
			r := &tpFakeResolver{defaultPath: "/dir"}
			raw := fanotify.Event{
				Mask:  tc.mask,
				Entry: fanotify.DirEntry{Dir: hC, Name: "f"},
			}
			items, stale := translateFanotifyEvent(raw, r, tpKinds(tc.kind))
			if len(items) != 1 {
				t.Fatalf("want 1 item, got %d", len(items))
			}
			if items[0].Event.Kind != tc.kind {
				t.Errorf("kind = %v, want %v", items[0].Event.Kind, tc.kind)
			}
			if items[0].Event.Path != "/dir/f" {
				t.Errorf("Path = %q, want /dir/f", items[0].Event.Path)
			}
			if stale != 0 {
				t.Errorf("stale = %d, want 0", stale)
			}
		})
	}

	t.Run("ondir create invalidates all", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: "/dir"}
		raw := fanotify.Event{
			Mask:  fanotify.MaskCreate,
			IsDir: true,
			Entry: fanotify.DirEntry{Dir: hC, Name: "sub"},
		}
		_, _ = translateFanotifyEvent(raw, r, tpKinds(EventKindCreate))
		if r.invalidateAll != 1 {
			t.Errorf("invalidateAll = %d, want 1", r.invalidateAll)
		}
	})

	t.Run("ondir delete invalidates all", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: "/dir"}
		raw := fanotify.Event{
			Mask:  fanotify.MaskDelete,
			IsDir: true,
			Entry: fanotify.DirEntry{Dir: hC, Name: "sub"},
		}
		_, _ = translateFanotifyEvent(raw, r, tpKinds(EventKindDelete))
		if r.invalidateAll != 1 {
			t.Errorf("invalidateAll = %d, want 1", r.invalidateAll)
		}
	})

	t.Run("ondir modify does NOT invalidate all", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: "/dir"}
		raw := fanotify.Event{
			Mask:  fanotify.MaskModify,
			IsDir: true,
			Entry: fanotify.DirEntry{Dir: hC, Name: "sub"},
		}
		_, _ = translateFanotifyEvent(raw, r, tpKinds(EventKindModify))
		if r.invalidateAll != 0 {
			t.Errorf(
				"invalidateAll = %d, want 0 (modify on dir must not invalidate)",
				r.invalidateAll,
			)
		}
	})

	t.Run("disabled kind drop", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: "/dir"}
		raw := fanotify.Event{
			Mask:  fanotify.MaskCreate,
			Entry: fanotify.DirEntry{Dir: hC, Name: "f"},
		}
		items, stale := translateFanotifyEvent(raw, r, tpKinds(EventKindModify))
		if len(items) != 0 || stale != 0 {
			t.Fatalf("disabled kind: got items=%v stale=%d, want none", items, stale)
		}
	})

	t.Run("multiple bits one event preserves table order", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: "/dir"}
		raw := fanotify.Event{
			Mask:  fanotify.MaskCreate | fanotify.MaskModify,
			Entry: fanotify.DirEntry{Dir: hC, Name: "f"},
		}
		items, _ := translateFanotifyEvent(raw, r, tpKinds(EventKindCreate, EventKindModify))
		if len(items) != 2 {
			t.Fatalf("want 2 items, got %d", len(items))
		}
		// maskKindTable order: Create before Modify.
		if items[0].Event.Kind != EventKindCreate {
			t.Errorf("items[0] kind = %v, want create", items[0].Event.Kind)
		}
		if items[1].Event.Kind != EventKindModify {
			t.Errorf("items[1] kind = %v, want modify", items[1].Event.Kind)
		}
	})

	t.Run("stale on normal entry still appends empty-path item", func(t *testing.T) {
		r := &tpFakeResolver{defaultErr: fanotify.ErrStaleHandle}
		raw := fanotify.Event{
			Mask:  fanotify.MaskCreate,
			Entry: fanotify.DirEntry{Dir: hC, Name: "f"},
		}
		items, stale := translateFanotifyEvent(raw, r, tpKinds(EventKindCreate))
		if len(items) != 1 {
			t.Fatalf("want 1 item, got %d", len(items))
		}
		if items[0].Event.Path != "" {
			t.Errorf("Path = %q, want empty (stale)", items[0].Event.Path)
		}
		if stale != 1 {
			t.Errorf("stale = %d, want 1", stale)
		}
	})
}

// ---------------------------------------------------------------------------
// B) resolveEntry
// ---------------------------------------------------------------------------

func TestResolveEntry(t *testing.T) {
	h := tpHandle()

	t.Run("nil handle", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: "/x"}
		path, stale := resolveEntry(fanotify.DirEntry{}, r)
		if path != "" || stale {
			t.Fatalf("nil handle: got (%q,%v), want (\"\",false)", path, stale)
		}
	})

	t.Run("stale handle", func(t *testing.T) {
		r := &tpFakeResolver{defaultErr: fanotify.ErrStaleHandle}
		path, stale := resolveEntry(fanotify.DirEntry{Dir: h, Name: "f"}, r)
		if path != "" || !stale {
			t.Fatalf("stale: got (%q,%v), want (\"\",true)", path, stale)
		}
	})

	t.Run("unexpected error treated as stale", func(t *testing.T) {
		r := &tpFakeResolver{defaultErr: errors.New("boom")}
		path, stale := resolveEntry(fanotify.DirEntry{Dir: h, Name: "f"}, r)
		if path != "" || !stale {
			t.Fatalf("unexpected err: got (%q,%v), want (\"\",true)", path, stale)
		}
	})

	t.Run("empty name returns dir path", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: "/some/dir"}
		path, stale := resolveEntry(fanotify.DirEntry{Dir: h, Name: ""}, r)
		if path != "/some/dir" || stale {
			t.Fatalf("empty name: got (%q,%v), want (\"/some/dir\",false)", path, stale)
		}
	})

	t.Run("name joins dir path", func(t *testing.T) {
		r := &tpFakeResolver{defaultPath: "/some/dir"}
		path, stale := resolveEntry(fanotify.DirEntry{Dir: h, Name: "file"}, r)
		if path != "/some/dir/file" || stale {
			t.Fatalf("name join: got (%q,%v), want (\"/some/dir/file\",false)", path, stale)
		}
	})
}

// ---------------------------------------------------------------------------
// C) btoi
// ---------------------------------------------------------------------------

func TestBtoi(t *testing.T) {
	if got := btoi(true); got != 1 {
		t.Errorf("btoi(true) = %d, want 1", got)
	}
	if got := btoi(false); got != 0 {
		t.Errorf("btoi(false) = %d, want 0", got)
	}
}

// ---------------------------------------------------------------------------
// D) pumpFsid
// ---------------------------------------------------------------------------

func TestPumpFsidPublishesEvents(t *testing.T) {
	const root = "/tmp/owroot"

	w, err := New(tpValidCfg(root))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sub, err := w.Subscribe(ctx, SubscribeOptions{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	h := tpHandle(9, 9, 9)
	hOld := tpHandle(7, 7, 7)
	hNew := tpHandle(8, 8, 8)

	events := []fanotify.Event{
		{Mask: fanotify.MaskCreate, Entry: fanotify.DirEntry{Dir: h, Name: "a"}},
		{Mask: fanotify.MaskModify, Entry: fanotify.DirEntry{Dir: h, Name: "b"}},
		{Mask: fanotify.MaskDelete, Entry: fanotify.DirEntry{Dir: h, Name: "c"}},
		{
			Mask: fanotify.MaskRename,
			Old:  fanotify.DirEntry{Dir: hOld, Name: "old"},
			New:  fanotify.DirEntry{Dir: hNew, Name: "new"},
		},
		{Overflow: true},
	}

	fss := &fsState{
		fsidStr:  "1:2",
		resolver: &tpFakeResolver{defaultPath: root}, // dir resolves to root
		listener: &tpFakeListener{events: events},
	}

	var pumpErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		pumpErr = w.pumpFsid(ctx, fss)
	}()

	// Expect 5 items: create, modify, delete, move, overflow-gap.
	items := collectN(t, ctx, sub, 5)

	// Classify what we received.
	var (
		gotOverflow bool
		byPath      = map[string]EventKind{}
		gotMove     bool
	)
	for _, it := range items {
		if it.IsGap {
			if it.Gap.Kind == GapOverflow {
				gotOverflow = true
			}
			continue
		}
		switch it.Event.Kind {
		case EventKindMove:
			gotMove = true
			if it.Event.OldPath != filepath.Join(root, "old") {
				t.Errorf("move OldPath = %q, want %q", it.Event.OldPath, filepath.Join(root, "old"))
			}
			if it.Event.Path != filepath.Join(root, "new") {
				t.Errorf("move Path = %q, want %q", it.Event.Path, filepath.Join(root, "new"))
			}
		default:
			byPath[it.Event.Path] = it.Event.Kind
		}
	}

	if !gotOverflow {
		t.Errorf("did not receive GapOverflow")
	}
	if !gotMove {
		t.Errorf("did not receive move item")
	}
	if byPath[filepath.Join(root, "a")] != EventKindCreate {
		t.Errorf("create item missing/incorrect: %v", byPath)
	}
	if byPath[filepath.Join(root, "b")] != EventKindModify {
		t.Errorf("modify item missing/incorrect: %v", byPath)
	}
	if byPath[filepath.Join(root, "c")] != EventKindDelete {
		t.Errorf("delete item missing/incorrect: %v", byPath)
	}

	// Unblock the pump (it is parked on <-ctx.Done after exhausting events),
	// then wait for the goroutine to finish before reading pumpErr.
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("pumpFsid did not return after cancel")
	}
	if pumpErr != nil {
		t.Errorf("pumpFsid returned %v, want nil (clean ctx-cancel exit)", pumpErr)
	}
}

func TestPumpFsidEventsError(t *testing.T) {
	w, err := New(tpValidCfg("/tmp/owroot"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	fss := &fsState{
		fsidStr:  "1:2",
		resolver: &tpFakeResolver{defaultPath: "/tmp/owroot"},
		listener: &tpFakeListener{err: errors.New("read fail")},
	}

	gotErr := w.pumpFsid(t.Context(), fss)
	if gotErr == nil {
		t.Fatalf("pumpFsid returned nil, want error")
	}
	if !strings.Contains(gotErr.Error(), "fsid 1:2") {
		t.Errorf("error %q does not contain \"fsid 1:2\"", gotErr.Error())
	}
	if !strings.Contains(gotErr.Error(), "read fail") {
		t.Errorf("error %q does not contain inner message", gotErr.Error())
	}
}

// TestPumpFsidDropsAndStale exercises pumpFsid's negative branches: stale-handle
// accumulation, the empty-path "no path to filter on" case, a non-move event
// dropped because it is outside the watch root, and a move dropped because
// neither side is under the root. A final in-root create is appended so the
// drained item proves the earlier drop-events were processed.
func TestPumpFsidDropsAndStale(t *testing.T) {
	const root = "/tmp/owroot"

	w, err := New(tpValidCfg(root))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sub, err := w.Subscribe(ctx, SubscribeOptions{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	hStale := tpHandle(10, 10, 10)
	hOut := tpHandle(11, 11, 11)
	hMoveOldOut := tpHandle(12, 12, 12)
	hMoveNewOut := tpHandle(13, 13, 13)
	hIn := tpHandle(14, 14, 14)

	// Per-handle resolution: stale handle errors (empty path, stale counted);
	// out-of-root handles resolve to /elsewhere; in-root handle resolves to root.
	res := &tpFakeResolver{byKey: map[string]tpResolveResult{
		hStale.Key():      {err: fanotify.ErrStaleHandle},
		hOut.Key():        {path: "/elsewhere"},
		hMoveOldOut.Key(): {path: "/elsewhere"},
		hMoveNewOut.Key(): {path: "/elsewhere"},
		hIn.Key():         {path: root},
	}}

	events := []fanotify.Event{
		// Stale create: stale>0 (staleCount.Add) and empty path → filter case
		// "path == \"\" && oldPath == \"\"" (no path to filter on, item dropped
		// only by the empty-path subscriber filter, but still published).
		{Mask: fanotify.MaskCreate, Entry: fanotify.DirEntry{Dir: hStale, Name: "gone"}},
		// Create outside the root → dropped by "path != \"\" && !matchesAnyFilter".
		{Mask: fanotify.MaskCreate, Entry: fanotify.DirEntry{Dir: hOut, Name: "x"}},
		// Move with neither side under root → dropped by the move-filter branch.
		{
			Mask: fanotify.MaskRename,
			Old:  fanotify.DirEntry{Dir: hMoveOldOut, Name: "a"},
			New:  fanotify.DirEntry{Dir: hMoveNewOut, Name: "b"},
		},
		// Final in-root create → published, drained below.
		{Mask: fanotify.MaskCreate, Entry: fanotify.DirEntry{Dir: hIn, Name: "ok"}},
	}

	fss := &fsState{
		fsidStr:  "1:2",
		resolver: res,
		listener: &tpFakeListener{events: events},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.pumpFsid(ctx, fss)
	}()

	// The stale-handle event publishes an empty-path item too (passesSubFilter
	// lets empty-path items through), so expect 2 published items: the stale
	// empty-path create and the final in-root create. The out-of-root create
	// and out-of-root move are filtered out by the pump before Publish.
	items := collectN(t, ctx, sub, 2)

	var sawEmpty, sawInRoot bool
	for _, it := range items {
		if it.IsGap {
			continue
		}
		switch it.Event.Path {
		case "":
			sawEmpty = true
		case filepath.Join(root, "ok"):
			sawInRoot = true
		default:
			t.Errorf("unexpected published path %q (should have been filtered)", it.Event.Path)
		}
	}
	if !sawEmpty {
		t.Errorf("did not receive the stale empty-path item")
	}
	if !sawInRoot {
		t.Errorf("did not receive the final in-root create")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("pumpFsid did not return after cancel")
	}

	if got := w.Status().StaleResolveCount; got < 1 {
		t.Errorf("StaleResolveCount = %d, want >= 1 (stale create accumulated)", got)
	}
}

// ---------------------------------------------------------------------------
// E) scanhook: SetDirInvalidator / loadDirInvalidator + pump invalidation
// ---------------------------------------------------------------------------

func TestScanHookSetAndLoad(t *testing.T) {
	w, err := New(tpValidCfg("/tmp/owroot"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if got := w.loadDirInvalidator(); got != nil {
		t.Fatalf("fresh Watcher loadDirInvalidator() = %v, want nil", got)
	}

	inv := &tpFakeInvalidator{}
	w.SetDirInvalidator(inv)
	got := w.loadDirInvalidator()
	if got != DirInvalidator(inv) {
		t.Fatalf("loadDirInvalidator() = %v, want the set invalidator", got)
	}
}

func TestScanHookInvalidate(t *testing.T) {
	const root = "/tmp/owroot"

	w, err := New(tpValidCfg(root))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	inv := &tpFakeInvalidator{}
	w.SetDirInvalidator(inv)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sub, err := w.Subscribe(ctx, SubscribeOptions{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	h := tpHandle(5, 5, 5)
	hOld := tpHandle(6, 6, 6)
	hNew := tpHandle(4, 4, 4)

	// CREATE under /tmp/owroot/sub -> parent dir invalidated.
	// RENAME with both sides -> both parent dirs invalidated.
	events := []fanotify.Event{
		{Mask: fanotify.MaskCreate, Entry: fanotify.DirEntry{Dir: h, Name: "file"}},
		{
			Mask: fanotify.MaskRename,
			Old:  fanotify.DirEntry{Dir: hOld, Name: "from"},
			New:  fanotify.DirEntry{Dir: hNew, Name: "to"},
		},
	}

	// All three handles resolve to /tmp/owroot/sub (the parent dir).
	fss := &fsState{
		fsidStr:  "1:2",
		resolver: &tpFakeResolver{defaultPath: filepath.Join(root, "sub")},
		listener: &tpFakeListener{events: events},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.pumpFsid(ctx, fss)
	}()

	// CREATE -> 1 item; RENAME(move) -> 1 item. Drain both.
	_ = collectN(t, ctx, sub, 2)

	// Stop the pump and join before reading invalidator state (avoids -race).
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("pumpFsid did not return after cancel")
	}

	dirs, _ := inv.snapshot()
	parent := filepath.Dir(filepath.Join(root, "sub", "file")) // /tmp/owroot/sub
	if !slices.Contains(dirs, parent) {
		t.Errorf("invalidated dirs %v do not contain %q", dirs, parent)
	}
	// The move invalidates both old and new parents; here both are /tmp/owroot/sub.
	moveParent := filepath.Dir(filepath.Join(root, "sub", "to"))
	if !slices.Contains(dirs, moveParent) {
		t.Errorf("invalidated dirs %v do not contain move parent %q", dirs, moveParent)
	}
}
