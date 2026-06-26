package overwatch

import (
	"context"
	"fmt"
	"sync/atomic"
)

// Watcher is the core engine of go-overwatch. It wires together the fanotify
// listener(s), path resolver(s), event filter(s), ring buffer, and broadcaster
// into a single type that programmatic callers consume.
//
// # Lifecycle
//
//  1. Call [New] to validate configuration and allocate in-memory structures.
//     No file descriptors or syscalls are opened at this stage.
//  2. Call [Run] to start the event pump. Run blocks until the context is
//     cancelled (or a fatal error occurs) and tears down all file descriptors
//     before returning.
//  3. Call [Subscribe] at any time after [New] to register a live stream.
//     Subscriptions created before [Run] will receive events once the pump
//     starts.
//
// # Thread safety
//
// [Subscribe] and [Status] are safe to call from any goroutine at any time
// after [New] returns. [Run] must be called from exactly one goroutine.
type Watcher struct {
	cfg  Config
	ring *Ring
	bc   *Broadcaster

	// staleCount is incremented atomically whenever a fanotify dir handle
	// cannot be resolved to a path (ErrStaleHandle). Exposed via Status.
	staleCount atomic.Uint64

	// filters holds one per configured watch root (in cfg.Watch order).
	// Built by New from the config; immutable thereafter.
	filters []*Filter

	// enabledKinds is the set of EventKind values the config's events list
	// permits. Built by New; immutable thereafter.
	enabledKinds map[EventKind]bool

	// dirInvalidator, when set via SetDirInvalidator, receives cache
	// invalidations from the pump (plan decision 10). See scanhook.go.
	dirInvalidator atomic.Pointer[DirInvalidator]

	// rootStatuses is updated by the pump goroutine and read by Status.
	// Protected by the atomic pattern: the pump writes the whole slice once
	// (after setup), Status reads it. A mutex would be cleaner for dynamic
	// updates; we use an atomic pointer to avoid a lock on the hot Status path.
	//
	// Populated by the platform-specific Run implementation before the first
	// event is published. Until then Status returns one entry per configured
	// root with Marked=false.
	rootStatusStore atomic.Pointer[[]WatchRootStatus]
}

// New validates cfg and returns a Watcher ready to run. No fanotify file
// descriptors are opened; the kernel is not touched. New may be called on any
// platform; it returns an error only for invalid configuration values.
//
// On non-Linux platforms New always succeeds — the unsupported platform error
// is deferred to [Watcher.Run], which allows Config validation and status
// queries to work everywhere.
func New(cfg Config) (*Watcher, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("overwatch.New: %w", err)
	}

	ring := NewRing(cfg.Limits.RingCapacity)
	bc := NewBroadcaster(ring, cfg.Limits.SubscriberBuffer)

	// Build per-root filters.
	filters := make([]*Filter, len(cfg.Watch))
	for i, wr := range cfg.Watch {
		f, err := NewFilter(wr.Root, nil, wr.Exclude)
		if err != nil {
			return nil, fmt.Errorf("overwatch.New: watch[%d]: %w", i, err)
		}
		filters[i] = f
	}

	// Build the enabled-kinds set from the config's events list.
	enabledKinds, err := parseEnabledKinds(cfg.Events)
	if err != nil {
		return nil, fmt.Errorf("overwatch.New: %w", err)
	}

	// Pre-populate root statuses with the unconfigured (Marked=false) state so
	// Status() returns a sensible result before Run has been called.
	initial := make([]WatchRootStatus, len(cfg.Watch))
	for i, wr := range cfg.Watch {
		initial[i] = WatchRootStatus{Root: wr.Root}
	}

	w := &Watcher{
		cfg:          cfg,
		ring:         ring,
		bc:           bc,
		filters:      filters,
		enabledKinds: enabledKinds,
	}
	w.rootStatusStore.Store(&initial)
	return w, nil
}

// parseEnabledKinds converts the config events string list to a set. An empty
// list enables all kinds (mirrors the default-all semantics in config.go).
func parseEnabledKinds(events []string) (map[EventKind]bool, error) {
	if len(events) == 0 {
		// Treat empty as "all".
		return map[EventKind]bool{
			EventKindCreate:     true,
			EventKindModify:     true,
			EventKindDelete:     true,
			EventKindMove:       true,
			EventKindAttrib:     true,
			EventKindCloseWrite: true,
		}, nil
	}
	m := make(map[EventKind]bool, len(events))
	for _, s := range events {
		k, ok := eventKindByName(s)
		if !ok {
			return nil, fmt.Errorf(
				"unknown event kind %q (valid: create modify delete move attrib close_write)",
				s,
			)
		}
		m[k] = true
	}
	return m, nil
}

// eventKindByName maps the canonical config string to the EventKind.
func eventKindByName(s string) (EventKind, bool) {
	switch s {
	case "create":
		return EventKindCreate, true
	case "modify":
		return EventKindModify, true
	case "delete":
		return EventKindDelete, true
	case "move":
		return EventKindMove, true
	case "attrib":
		return EventKindAttrib, true
	case "close_write":
		return EventKindCloseWrite, true
	default:
		return 0, false
	}
}

// SubscribeOptions controls what a subscription receives.
type SubscribeOptions struct {
	// FromSeq is the sequence number to resume from.
	//   - 0 (default): live-tail only; no historical replay.
	//   - > 0: replay from this seq (oldest retained if evicted) then live.
	FromSeq uint64

	// Include and Exclude are per-subscription doublestar glob patterns
	// relative to the matching watch root. They narrow the global filter
	// further: only events that first pass the Watcher's root filters AND
	// then match these sub-filters are yielded.
	//
	// Rules mirror Filter: empty Include means "accept all", Exclude wins
	// over Include.
	Include []string
	Exclude []string
}

// Subscribe creates a new live event stream. It is safe to call before, during,
// or after Run. Events are delivered asynchronously; Subscribe itself is
// non-blocking.
//
// The returned [Subscription] is bounded by ctx: when ctx is cancelled the
// stream is torn down automatically. Call [Subscription.Events] to iterate.
func (w *Watcher) Subscribe(ctx context.Context, opts SubscribeOptions) (*Subscription, error) {
	sub, err := w.bc.Subscribe(ctx, opts.FromSeq)
	if err != nil {
		return nil, fmt.Errorf("overwatch.Subscribe: %w", err)
	}

	// Attach per-subscription filters when the caller narrowed with
	// include/exclude. We build one Filter per watch root so relative-to-root
	// semantics are preserved (same anchor as the global root filters).
	if len(opts.Include) > 0 || len(opts.Exclude) > 0 {
		subFilters := make([]*Filter, len(w.filters))
		for i, f := range w.filters {
			sf, err := NewFilter(f.Root(), opts.Include, opts.Exclude)
			if err != nil {
				// Deregister the broadcaster subscription we just created.
				w.bc.unsubscribe(sub.sub.id)
				return nil, fmt.Errorf("overwatch.Subscribe: %w", err)
			}
			subFilters[i] = sf
		}
		sub = sub.withSubFilters(subFilters)
	}

	return sub, nil
}

// WatchRootStatus is the per-root status reported by [Watcher.Status].
type WatchRootStatus struct {
	// Root is the configured watch root path.
	Root string
	// FsType is the filesystem type string (e.g. "ext4", "xfs", "zfs").
	// Empty until Run has successfully identified the filesystem.
	FsType string
	// Fsid is the hex-encoded filesystem ID (two int32 values, colon-separated).
	// Empty until Run has successfully identified the filesystem.
	Fsid string
	// Marked is true when the fanotify mark has been successfully applied.
	Marked bool
	// Error holds the last error associated with this root (e.g. mark
	// failure). Empty when healthy.
	Error string
}

// Status is a point-in-time snapshot of the Watcher's internal state.
type Status struct {
	// Version is the overwatch version string.
	Version string
	// Roots is the per-root status, one entry per configured watch root.
	Roots []WatchRootStatus
	// RingHeadSeq is the seq of the most-recently appended ring item.
	RingHeadSeq uint64
	// RingTailSeq is the seq of the oldest item still retained in the ring.
	RingTailSeq uint64
	// SubscriberCount is the number of currently active subscriptions.
	SubscriberCount int
	// ActiveScans is the number of in-flight scan requests (M3; always 0 now).
	ActiveScans int
	// StaleResolveCount is the cumulative count of directory file handles that
	// could not be resolved to a path (the directory was deleted or renamed
	// before resolution). These events are emitted with an empty path.
	StaleResolveCount uint64
}

// Status returns a point-in-time snapshot of the Watcher's state. It is safe
// to call from any goroutine and does not block the pump.
func (w *Watcher) Status() Status {
	var roots []WatchRootStatus
	if p := w.rootStatusStore.Load(); p != nil {
		roots = *p
	}
	return Status{
		Version:           Version,
		Roots:             roots,
		RingHeadSeq:       w.ring.HeadSeq(),
		RingTailSeq:       w.ring.TailSeq(),
		SubscriberCount:   w.bc.Count(),
		ActiveScans:       0, // M3
		StaleResolveCount: w.staleCount.Load(),
	}
}
