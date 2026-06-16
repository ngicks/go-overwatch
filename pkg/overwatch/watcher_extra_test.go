package overwatch

import (
	"context"
	"testing"
	"time"
)

// wxValidCfg returns a known-valid Config built from DefaultConfig (already
// valid). The variadic roots are assigned to Watch when provided.
func wxValidCfg(roots ...WatchRoot) Config {
	cfg := DefaultConfig()
	if len(roots) > 0 {
		cfg.Watch = roots
	}
	return cfg
}

// wxAssertPanics fails the test unless fn panics.
func wxAssertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Error("expected panic")
		}
	}()
	fn()
}

// --- watcher.go New ---------------------------------------------------------

func TestWatcherNewValidNoWatch(t *testing.T) {
	w, err := New(wxValidCfg())
	if err != nil {
		t.Fatalf("New: unexpected error: %v", err)
	}
	if w == nil {
		t.Fatal("New returned nil Watcher")
	}
}

func TestWatcherNewValidWithRoots(t *testing.T) {
	cfg := wxValidCfg(
		WatchRoot{Root: "/tmp/a"},
		WatchRoot{Root: "/tmp/b", Exclude: []string{"*.tmp"}},
	)
	w, err := New(cfg)
	if err != nil {
		t.Fatalf("New: unexpected error: %v", err)
	}
	st := w.Status()
	if len(st.Roots) != 2 {
		t.Fatalf("Status.Roots len = %d, want 2", len(st.Roots))
	}
	if st.Roots[0].Root != "/tmp/a" {
		t.Errorf("Roots[0].Root = %q, want /tmp/a", st.Roots[0].Root)
	}
	if st.Roots[1].Root != "/tmp/b" {
		t.Errorf("Roots[1].Root = %q, want /tmp/b", st.Roots[1].Root)
	}
	for i, r := range st.Roots {
		if r.Marked {
			t.Errorf("Roots[%d].Marked = true, want false before Run", i)
		}
	}
}

func TestWatcherNewInvalidInstance(t *testing.T) {
	cfg := wxValidCfg()
	cfg.Instance = "bad name"
	w, err := New(cfg)
	if err == nil {
		t.Fatal("New: expected error for invalid instance name, got nil")
	}
	if w != nil {
		t.Errorf("New: expected nil Watcher on error, got %v", w)
	}
}

func TestWatcherNewBadWatchFilter(t *testing.T) {
	// "[" is an unterminated char class: invalid doublestar pattern.
	// Root is absolute so it passes Validate and reaches NewFilter.
	cfg := wxValidCfg(WatchRoot{Root: "/tmp/x", Exclude: []string{"["}})
	w, err := New(cfg)
	if err == nil {
		t.Fatal("New: expected error for invalid watch filter pattern, got nil")
	}
	if w != nil {
		t.Errorf("New: expected nil Watcher on error, got %v", w)
	}
	if !contains(err.Error(), "watch[") {
		t.Errorf("New error = %q, want it to contain %q", err.Error(), "watch[")
	}
}

func TestWatcherNewBadEvents(t *testing.T) {
	cfg := wxValidCfg()
	cfg.Events = []string{"boguskind"}
	w, err := New(cfg)
	if err == nil {
		t.Fatal("New: expected error for unknown event kind, got nil")
	}
	if w != nil {
		t.Errorf("New: expected nil Watcher on error, got %v", w)
	}
}

// contains is a tiny substring helper to avoid importing strings just for this.
func contains(s, sub string) bool {
	if len(sub) == 0 {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// --- watcher.go parseEnabledKinds ------------------------------------------

func TestParseEnabledKindsEmpty(t *testing.T) {
	m, err := parseEnabledKinds(nil)
	if err != nil {
		t.Fatalf("parseEnabledKinds(nil): unexpected error: %v", err)
	}
	if len(m) != 6 {
		t.Fatalf("len(map) = %d, want 6", len(m))
	}
	for _, k := range []EventKind{
		EventKindCreate, EventKindModify, EventKindDelete,
		EventKindMove, EventKindAttrib, EventKindCloseWrite,
	} {
		if !m[k] {
			t.Errorf("kind %v not enabled in all-kinds map", k)
		}
	}
}

func TestParseEnabledKindsSingle(t *testing.T) {
	cases := []struct {
		name string
		want EventKind
	}{
		{"create", EventKindCreate},
		{"modify", EventKindModify},
		{"delete", EventKindDelete},
		{"move", EventKindMove},
		{"attrib", EventKindAttrib},
		{"close_write", EventKindCloseWrite},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := parseEnabledKinds([]string{tc.name})
			if err != nil {
				t.Fatalf("parseEnabledKinds(%q): unexpected error: %v", tc.name, err)
			}
			if len(m) != 1 {
				t.Fatalf("len(map) = %d, want 1", len(m))
			}
			if !m[tc.want] {
				t.Errorf("kind %v not enabled for %q", tc.want, tc.name)
			}
		})
	}
}

func TestParseEnabledKindsUnknown(t *testing.T) {
	m, err := parseEnabledKinds([]string{"nope"})
	if err == nil {
		t.Fatal("parseEnabledKinds(nope): expected error, got nil")
	}
	if m != nil {
		t.Errorf("parseEnabledKinds(nope): expected nil map, got %v", m)
	}
}

// --- watcher.go eventKindByName --------------------------------------------

func TestEventKindByNameTable(t *testing.T) {
	cases := []struct {
		name string
		want EventKind
	}{
		{"create", EventKindCreate},
		{"modify", EventKindModify},
		{"delete", EventKindDelete},
		{"move", EventKindMove},
		{"attrib", EventKindAttrib},
		{"close_write", EventKindCloseWrite},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := eventKindByName(tc.name)
			if !ok {
				t.Fatalf("eventKindByName(%q): ok = false, want true", tc.name)
			}
			if got != tc.want {
				t.Errorf("eventKindByName(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestEventKindByNameUnknown(t *testing.T) {
	got, ok := eventKindByName("xyz")
	if ok {
		t.Error("eventKindByName(xyz): ok = true, want false")
	}
	if got != 0 {
		t.Errorf("eventKindByName(xyz) = %v, want 0", got)
	}
}

// --- watcher.go Subscribe / SubscribeOptions -------------------------------

func TestWatcherSubscribePlain(t *testing.T) {
	w, err := New(wxValidCfg())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sub, err := w.Subscribe(ctx, SubscribeOptions{})
	if err != nil {
		t.Fatalf("Subscribe: unexpected error: %v", err)
	}
	if sub == nil {
		t.Fatal("Subscribe returned nil subscription")
	}
}

func TestWatcherSubscribeInclude(t *testing.T) {
	w, err := New(wxValidCfg(WatchRoot{Root: "/tmp/root"}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sub, err := w.Subscribe(ctx, SubscribeOptions{Include: []string{"**/*.go"}})
	if err != nil {
		t.Fatalf("Subscribe with include: unexpected error: %v", err)
	}
	if sub == nil {
		t.Fatal("Subscribe returned nil subscription")
	}
}

func TestWatcherSubscribeExclude(t *testing.T) {
	w, err := New(wxValidCfg(WatchRoot{Root: "/tmp/root"}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sub, err := w.Subscribe(ctx, SubscribeOptions{Exclude: []string{"*.tmp"}})
	if err != nil {
		t.Fatalf("Subscribe with exclude: unexpected error: %v", err)
	}
	if sub == nil {
		t.Fatal("Subscribe returned nil subscription")
	}
}

func TestWatcherSubscribeBadSubFilter(t *testing.T) {
	w, err := New(wxValidCfg(WatchRoot{Root: "/tmp/root"}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sub, err := w.Subscribe(ctx, SubscribeOptions{Include: []string{"["}})
	if err == nil {
		t.Fatal("Subscribe with bad pattern: expected error, got nil")
	}
	if sub != nil {
		t.Errorf("Subscribe with bad pattern: expected nil sub, got %v", sub)
	}
	// The failed Subscribe must deregister the broadcaster subscription.
	if got := w.Status().SubscriberCount; got != 0 {
		t.Errorf("SubscriberCount after failed Subscribe = %d, want 0", got)
	}
}

// --- watcher.go Status (before Run) ----------------------------------------

func TestWatcherStatusInitial(t *testing.T) {
	cfg := wxValidCfg(
		WatchRoot{Root: "/tmp/a"},
		WatchRoot{Root: "/tmp/b"},
	)
	w, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	st := w.Status()
	if st.Version != Version {
		t.Errorf("Status.Version = %q, want %q", st.Version, Version)
	}
	if len(st.Roots) != 2 {
		t.Fatalf("Status.Roots len = %d, want 2", len(st.Roots))
	}
	want := []string{"/tmp/a", "/tmp/b"}
	for i, r := range st.Roots {
		if r.Root != want[i] {
			t.Errorf("Roots[%d].Root = %q, want %q", i, r.Root, want[i])
		}
		if r.Marked {
			t.Errorf("Roots[%d].Marked = true, want false", i)
		}
	}
	if st.SubscriberCount != 0 {
		t.Errorf("SubscriberCount = %d, want 0", st.SubscriberCount)
	}
	if st.StaleResolveCount != 0 {
		t.Errorf("StaleResolveCount = %d, want 0", st.StaleResolveCount)
	}
	if st.RingHeadSeq != 0 {
		t.Errorf("RingHeadSeq = %d, want 0", st.RingHeadSeq)
	}
	if st.RingTailSeq != 0 {
		t.Errorf("RingTailSeq = %d, want 0", st.RingTailSeq)
	}
	if st.ActiveScans != 0 {
		t.Errorf("ActiveScans = %d, want 0", st.ActiveScans)
	}
}

// --- publish.go Publish -----------------------------------------------------

func TestPublishDeliversToSubscriber(t *testing.T) {
	w, err := New(wxValidCfg())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	sub, err := w.Subscribe(ctx, SubscribeOptions{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	w.Publish(makeFileItem("/x"))

	items := collectN(t, ctx, sub, 1)
	if len(items) != 1 {
		t.Fatalf("collected %d items, want 1", len(items))
	}
	if got := items[0].Event.Path; got != "/x" {
		t.Errorf("delivered path = %q, want /x", got)
	}
}

// --- broadcaster.go passesSubFilter via Watcher.Subscribe+Publish ----------

func TestSubFilterIncludeMatching(t *testing.T) {
	w, err := New(wxValidCfg(WatchRoot{Root: "/tmp/root"}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	sub, err := w.Subscribe(ctx, SubscribeOptions{Include: []string{"**/*.keep"}})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	// Drain Events into a slice in a goroutine; stop on the sentinel.
	const sentinel = "/tmp/root/zzz.keep"
	got := make(chan []Item, 1)
	go func() {
		var collected []Item
		for item, err := range sub.Events() {
			if err != nil {
				break
			}
			collected = append(collected, item)
			if !item.IsGap && item.Event.Path == sentinel {
				break
			}
		}
		got <- collected
	}()

	// Publish in order. .keep passes, .drop filtered out, gap passes, empty
	// path passes, then the sentinel (passes) terminates collection.
	w.Publish(NewFileEventItem(FileEvent{Kind: EventKindCreate, Path: "/tmp/root/a.keep"}))
	w.Publish(NewFileEventItem(FileEvent{Kind: EventKindCreate, Path: "/tmp/root/a.drop"}))
	w.Publish(NewGapItem(GapMarker{Kind: GapStreamStart}))
	w.Publish(NewFileEventItem(FileEvent{Kind: EventKindCreate, Path: ""}))
	w.Publish(NewFileEventItem(FileEvent{Kind: EventKindCreate, Path: sentinel}))

	var collected []Item
	select {
	case collected = <-got:
	case <-ctx.Done():
		t.Fatal("timed out waiting for filtered stream")
	}

	var sawKeep, sawDrop, sawGap, sawEmpty, sawSentinel bool
	for _, it := range collected {
		if it.IsGap {
			sawGap = true
			continue
		}
		switch it.Event.Path {
		case "/tmp/root/a.keep":
			sawKeep = true
		case "/tmp/root/a.drop":
			sawDrop = true
		case "":
			sawEmpty = true
		case sentinel:
			sawSentinel = true
		}
	}
	if !sawKeep {
		t.Error("expected /tmp/root/a.keep to pass the include filter")
	}
	if sawDrop {
		t.Error("expected /tmp/root/a.drop to be filtered OUT")
	}
	if !sawGap {
		t.Error("expected gap item to always pass")
	}
	if !sawEmpty {
		t.Error("expected empty-path item to pass (best-effort)")
	}
	if !sawSentinel {
		t.Error("expected sentinel item to pass and terminate collection")
	}
}

// --- ring.go / broadcaster.go panic branches -------------------------------

func TestRingNewPanicsOnNonPositive(t *testing.T) {
	wxAssertPanics(t, func() { NewRing(0) })
	wxAssertPanics(t, func() { NewRing(-1) })
}

func TestRingNewBroadcasterPanicsOnNonPositiveBuffer(t *testing.T) {
	wxAssertPanics(t, func() { NewBroadcaster(NewRing(4), 0) })
	wxAssertPanics(t, func() { NewBroadcaster(NewRing(4), -1) })
}
