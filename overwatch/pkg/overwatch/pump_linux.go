//go:build linux

package overwatch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/ngicks/go-common/contextkey"
	"github.com/ngicks/go-overwatch/overwatch/internal/fanotify"
)

// eventListener is the Watcher's consumer-side view of a fanotify listener.
// *fanotify.Listener satisfies it; tests substitute a pipe- or channel-backed
// fake so the pump can be exercised without CAP_SYS_ADMIN (see the package
// design rule "small interfaces at the consumer").
type eventListener interface {
	Events(ctx context.Context) iter.Seq2[fanotify.Event, error]
	MarkFilesystem(path string, mask uint64) error
	Close() error
}

// pathResolver is the Watcher's consumer-side view of a fanotify path resolver.
// *fanotify.Resolver satisfies it; tests substitute a fake that returns canned
// paths so translation can be exercised without open_by_handle_at.
type pathResolver interface {
	Resolve(fh fanotify.FileHandle) (string, error)
	InvalidateAll()
	Close() error
}

// Run owns the fanotify file descriptor(s) and event pump. It blocks until ctx
// is cancelled (or a fatal startup error occurs), then tears down all file
// descriptors and returns.
//
// Startup sequence:
//  1. Probe kernel feature support ([fanotify.ProbeSupport]).
//  2. statfs each configured root; deduplicate by fsid into one Listener +
//     one Resolver per unique filesystem.
//  3. MarkFilesystem on each Listener with [fanotify.DefaultMask].
//  4. Publish a [GapStreamStart] marker so subscribers know the daemon just
//     started.
//  5. Pump events: one errgroup goroutine per Listener, running until ctx done.
//
// Run returns ctx.Err() on clean cancellation, the first fatal error from any
// pump goroutine, or an error if not a single configured root could be marked
// (so a misconfigured watch fails loudly instead of blocking forever silently).
// Per-root setup failures and child filesystems mounted under a root are logged
// via the slog logger carried on ctx.
func (w *Watcher) Run(ctx context.Context) error {
	// 1. Probe kernel support using the first configured root (or "/" fallback).
	probeRoot := "/"
	if len(w.cfg.Watch) > 0 {
		probeRoot = w.cfg.Watch[0].Root
	}
	if err := fanotify.ProbeSupport(probeRoot); err != nil {
		return fmt.Errorf("overwatch.Run: kernel probe: %w", err)
	}

	// 2. statfs-dedup configured roots into unique fsids.
	fsStates, rootStatuses := w.buildFsStates()

	// 3. Mark filesystems; record per-root success/failure. rootStatuses is
	// published to rootStatusStore only after this loop: Status() readers must
	// never observe a slice the pump is still mutating.
	for i := range fsStates {
		fss := &fsStates[i]
		if err := fss.listener.MarkFilesystem(fss.mountRoot, fanotify.DefaultMask); err != nil {
			for j := range rootStatuses {
				if rootStatuses[j].Fsid == fss.fsidStr {
					rootStatuses[j].Error = err.Error()
				}
			}
		} else {
			fss.marked = true
			for j := range rootStatuses {
				if rootStatuses[j].Fsid == fss.fsidStr {
					rootStatuses[j].Marked = true
				}
			}
		}
	}
	w.rootStatusStore.Store(&rootStatuses)

	// 3b. Surface setup problems. buildFsStates / MarkFilesystem only recorded
	// them into rootStatuses (visible via Status()), so a watch that marked
	// nothing was indistinguishable from a watch that is merely idle. Log each
	// failed root, and fail loudly if not a single root could be marked —
	// otherwise Run would block forever delivering no events.
	logger := contextkey.ValueSlogLoggerDefault(ctx)
	marked := 0
	for i := range rootStatuses {
		rs := &rootStatuses[i]
		if rs.Marked {
			marked++
		}
		if rs.Error != "" {
			logger.WarnContext(ctx, "overwatch: watch root is not active",
				"root", rs.Root, "fsType", rs.FsType, "error", rs.Error)
		}
	}
	if marked == 0 {
		return fmt.Errorf(
			"overwatch.Run: no watch root could be marked (configured %d); "+
				"see per-root errors via Status() or the warnings above",
			len(w.cfg.Watch),
		)
	}

	// 3c. Warn about child filesystems mounted under a watched root (e.g. nested
	// ZFS datasets, a very common TrueNAS layout). FAN_MARK_FILESYSTEM covers
	// only the root's own filesystem (superblock), so activity inside a child
	// mount is silently invisible. Each child must be added as its own root.
	for _, wr := range w.cfg.Watch {
		for _, child := range nestedMountsUnder(wr.Root) {
			logger.WarnContext(
				ctx,
				"overwatch: a child filesystem is mounted under the watch root and "+
					"will NOT be watched; add it as its own watch root",
				"root",
				wr.Root,
				"child",
				child,
			)
		}
	}

	// 4. Publish GapStreamStart before the first real event.
	w.bc.Publish(NewGapItem(GapMarker{
		Time: time.Now(),
		Kind: GapStreamStart,
	}))

	// 5. Pump: one goroutine per unique fsid.
	eg, gctx := errgroup.WithContext(ctx)
	for i := range fsStates {
		fss := &fsStates[i]
		eg.Go(func() error {
			defer fss.listener.Close() //nolint:errcheck
			defer fss.resolver.Close() //nolint:errcheck
			return w.pumpFsid(gctx, fss)
		})
	}

	if err := eg.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("overwatch.Run: pump: %w", err)
	}
	return ctx.Err()
}

// fsidKey is a comparable representation of a kernel fsid (__kernel_fsid_t).
type fsidKey [2]int32

// fsState holds all per-filesystem pump state for one unique fsid.
type fsState struct {
	fsidKey   fsidKey
	fsidStr   string
	mountRoot string // one of the configured roots on this filesystem
	fsType    string
	listener  eventListener
	resolver  pathResolver
	marked    bool
}

// buildFsStates statfs-deduplicates the configured roots and creates one
// Listener + Resolver per unique fsid. Individual root errors are recorded in
// rootStatuses but do not abort the function; a partial set of watched roots is
// better than none.
func (w *Watcher) buildFsStates() ([]fsState, []WatchRootStatus) {
	rootStatuses := make([]WatchRootStatus, len(w.cfg.Watch))
	for i, wr := range w.cfg.Watch {
		rootStatuses[i] = WatchRootStatus{Root: wr.Root}
	}

	seen := make(map[fsidKey]struct{})
	var states []fsState

	for i, wr := range w.cfg.Watch {
		var sfs unix.Statfs_t
		if err := unix.Statfs(wr.Root, &sfs); err != nil {
			rootStatuses[i].Error = fmt.Sprintf("statfs: %v", err)
			continue
		}

		key := fsidKey{sfs.Fsid.Val[0], sfs.Fsid.Val[1]}
		fsidStr := fmt.Sprintf("%d:%d", key[0], key[1])
		fsTypeStr := fsTypeString(sfs.Type)

		rootStatuses[i].Fsid = fsidStr
		rootStatuses[i].FsType = fsTypeStr

		if _, already := seen[key]; already {
			// Another root on the same filesystem; one listener covers all.
			continue
		}

		l, err := fanotify.New()
		if err != nil {
			rootStatuses[i].Error = fmt.Sprintf("fanotify_init: %v", err)
			continue
		}

		r, err := fanotify.NewResolver(wr.Root)
		if err != nil {
			_ = l.Close()
			rootStatuses[i].Error = fmt.Sprintf("resolver: %v", err)
			continue
		}

		// Mark the filesystem covered only after listener+resolver succeed.
		// Marking before would strand a later, usable root on the same
		// filesystem if setup failed for the first root we tried.
		seen[key] = struct{}{}

		states = append(states, fsState{
			fsidKey:   key,
			fsidStr:   fsidStr,
			mountRoot: wr.Root,
			fsType:    fsTypeStr,
			listener:  l,
			resolver:  r,
		})
	}

	return states, rootStatuses
}

// pumpFsid reads events from fss.listener until ctx is done. It resolves paths,
// applies global filters, and publishes domain Items to the broadcaster.
func (w *Watcher) pumpFsid(ctx context.Context, fss *fsState) error {
	for rawEvt, err := range fss.listener.Events(ctx) {
		if err != nil {
			return fmt.Errorf("fsid %s: %w", fss.fsidStr, err)
		}

		if rawEvt.Overflow {
			w.bc.Publish(NewGapItem(GapMarker{
				Time: time.Now(),
				Kind: GapOverflow,
			}))
			continue
		}

		items, stale := translateFanotifyEvent(rawEvt, fss.resolver, w.enabledKinds)
		if stale > 0 {
			w.staleCount.Add(uint64(stale))
		}

		inv := w.loadDirInvalidator()
		for _, item := range items {
			// Scan-cache invalidation (plan decision 10): any event on a path
			// changes its parent directory's listing or entry stats. Done
			// before filtering — an excluded file's create still stales the
			// cached listing of its (possibly scannable) parent dir.
			if inv != nil && !item.IsGap {
				if p := item.Event.Path; p != "" {
					inv.Invalidate(filepath.Dir(p))
				}
				if op := item.Event.OldPath; op != "" {
					inv.Invalidate(filepath.Dir(op))
				}
			}

			// Stat best-effort for non-DELETE, non-GAP events with a known path.
			if !item.IsGap && item.Event.Stat == nil &&
				item.Event.Kind != EventKindDelete && item.Event.Path != "" {
				item.Event.Stat = statPath(item.Event.Path)
			}

			// Filter: drop events outside configured roots / excluded by globs.
			// Done here, before touching the ring, per PLAN §2.
			if !item.IsGap {
				path := item.Event.Path
				oldPath := item.Event.OldPath
				switch {
				case path == "" && oldPath == "":
					// Best-effort stale-handle event: no path to filter on.
				case item.Event.Kind == EventKindMove:
					// A move passes if either side is in a watched subtree —
					// a rename crossing the watch boundary is still observable
					// (downstreams need it to prune or adopt the subtree).
					newOK := path != "" && w.matchesAnyFilter(path)
					oldOK := oldPath != "" && w.matchesAnyFilter(oldPath)
					if !newOK && !oldOK {
						continue
					}
				case path != "" && !w.matchesAnyFilter(path):
					continue
				}
			}

			w.bc.Publish(item)
		}
	}
	return nil
}

// nestedMountsUnder returns the mount points of filesystems mounted strictly
// under root (i.e. child mounts such as nested ZFS datasets). These are NOT
// covered by a FAN_MARK_FILESYSTEM mark on root, since each is its own
// superblock. Returns nil on any error reading mountinfo (best-effort warning).
func nestedMountsUnder(root string) []string {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	defer f.Close() //nolint:errcheck
	return parseNestedMounts(f, root)
}

// parseNestedMounts extracts, from mountinfo-formatted content, the mount points
// that sit strictly under root. Split out from nestedMountsUnder so it can be
// tested without /proc.
func parseNestedMounts(r io.Reader, root string) []string {
	prefix := filepath.Clean(root) + "/"
	seen := make(map[string]struct{})
	var children []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		// mountinfo: field 5 (1-based) is the mount point, octal-escaped.
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 {
			continue
		}
		mp := unescapeMountField(fields[4])
		if !strings.HasPrefix(mp, prefix) {
			continue
		}
		if _, ok := seen[mp]; ok {
			continue
		}
		seen[mp] = struct{}{}
		children = append(children, mp)
	}
	if sc.Err() != nil {
		// Best-effort warning: return whatever we parsed before the read error.
		return children
	}
	sort.Strings(children)
	return children
}

// unescapeMountField decodes the octal escapes the kernel uses for mountinfo
// path fields (space, tab, newline, backslash).
func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	return strings.NewReplacer(
		`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`,
	).Replace(s)
}

// matchesAnyFilter returns true when absPath passes at least one of the
// Watcher's per-root filters (full include/exclude pattern evaluation).
func (w *Watcher) matchesAnyFilter(absPath string) bool {
	for _, f := range w.filters {
		if f.Match(absPath) {
			return true
		}
	}
	return false
}

// statPath calls lstat on path and returns a *StatInfo. Returns nil on any
// error (best-effort; callers tolerate absent stat, e.g. for DELETE events).
func statPath(path string) *StatInfo {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return nil
	}
	return &StatInfo{
		Size:  uint64(st.Size),
		Mode:  syscallModeToFileMode(st.Mode),
		Mtime: time.Unix(st.Mtim.Sec, st.Mtim.Nsec),
		Ctime: time.Unix(st.Ctim.Sec, st.Ctim.Nsec),
		Ino:   st.Ino,
		Dev:   st.Dev,
		Nlink: uint32(st.Nlink),
		Uid:   st.Uid,
		Gid:   st.Gid,
	}
}

// syscallModeToFileMode converts a raw unix st_mode value to fs.FileMode,
// mapping S_IFMT type bits and setuid/setgid/sticky to their fs.FileMode
// equivalents.
func syscallModeToFileMode(mode uint32) fs.FileMode {
	fm := fs.FileMode(mode & 0o777)
	switch mode & syscall.S_IFMT {
	case syscall.S_IFBLK:
		fm |= fs.ModeDevice
	case syscall.S_IFCHR:
		fm |= fs.ModeDevice | fs.ModeCharDevice
	case syscall.S_IFDIR:
		fm |= fs.ModeDir
	case syscall.S_IFIFO:
		fm |= fs.ModeNamedPipe
	case syscall.S_IFLNK:
		fm |= fs.ModeSymlink
	case syscall.S_IFSOCK:
		fm |= fs.ModeSocket
	}
	if mode&syscall.S_ISUID != 0 {
		fm |= fs.ModeSetuid
	}
	if mode&syscall.S_ISGID != 0 {
		fm |= fs.ModeSetgid
	}
	if mode&syscall.S_ISVTX != 0 {
		fm |= fs.ModeSticky
	}
	return fm
}

// fsTypeString converts a statfs f_type magic number to a human-readable name.
// Only filesystem types in scope for go-overwatch are listed; unknown types
// fall back to a hex literal.
func fsTypeString(magic int64) string {
	// Magic constants from linux/magic.h.
	switch uint64(magic) {
	case 0xEF53:
		return "ext4"
	case 0x58465342:
		return "xfs"
	case 0x2FC12FC1:
		return "zfs"
	case 0x9123683E:
		return "btrfs"
	case 0x65735546:
		return "fuse"
	case 0x6969:
		return "nfs"
	default:
		return fmt.Sprintf("0x%X", uint64(magic))
	}
}
