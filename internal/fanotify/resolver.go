//go:build linux

package fanotify

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrStaleHandle is returned by [Resolver.Resolve] when the file handle is no
// longer valid (ESTALE or ENOENT from open_by_handle_at). The engine should
// count these as best-effort failures and continue.
var ErrStaleHandle = errors.New("fanotify: stale file handle")

// resolverCacheSize is the maximum number of handle→path entries kept in the
// bounded in-memory cache.
const resolverCacheSize = 512

// Resolver translates directory [FileHandle] values to filesystem paths via
// open_by_handle_at + /proc/self/fd readlink.
//
// It holds an open O_RDONLY|O_DIRECTORY fd on the watched mount point, which
// open_by_handle_at requires as the mount_fd argument. An O_PATH fd is NOT
// usable here: the kernel (verified on 6.8) rejects it with EBADF — found by
// the M0 spike run on the e2e VM.
//
// A small bounded LRU-style cache (map with eviction on overflow) avoids
// repeated syscalls for hot directories. Cache invalidation is coarse:
// [Resolver.InvalidateAll] clears the entire cache; the engine calls this on
// any event that modifies directory structure. Sophisticated per-entry
// invalidation is the engine's responsibility.
//
// Resolver is safe for concurrent use.
type Resolver struct {
	mountFD int

	mu    sync.Mutex
	cache map[string]string // FileHandle.Key() → absolute dir path
}

// NewResolver opens mountPoint read-only and returns a Resolver bound to it.
// mountPoint must be a directory on the filesystem being monitored.
func NewResolver(mountPoint string) (*Resolver, error) {
	fd, err := unix.Open(mountPoint, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("fanotify resolver: open mount point %q: %w", mountPoint, err)
	}
	return &Resolver{
		mountFD: fd,
		cache:   make(map[string]string),
	}, nil
}

// Close closes the mount fd held by the resolver.
func (r *Resolver) Close() error {
	if err := unix.Close(r.mountFD); err != nil {
		return fmt.Errorf("fanotify resolver: close mount fd: %w", err)
	}
	return nil
}

// Resolve returns the absolute path of the directory identified by fh.
// The result is the directory path only; callers join the entry name themselves.
//
// Returns [ErrStaleHandle] if the handle is no longer valid (directory was
// deleted or renamed). The engine treats stale handles as best-effort failures.
func (r *Resolver) Resolve(fh FileHandle) (string, error) {
	key := fh.Key()

	r.mu.Lock()
	if p, ok := r.cache[key]; ok {
		r.mu.Unlock()
		return p, nil
	}
	r.mu.Unlock()

	path, err := r.resolveUncached(fh)
	if err != nil {
		return "", err
	}

	r.mu.Lock()
	// Evict entire cache when it exceeds the size bound. This is O(1) and
	// avoids the complexity of a proper LRU while keeping memory bounded.
	if len(r.cache) >= resolverCacheSize {
		r.cache = make(map[string]string, resolverCacheSize)
	}
	r.cache[key] = path
	r.mu.Unlock()

	return path, nil
}

// InvalidateAll clears the entire handle→path cache. The engine calls this
// whenever a directory-modifying event is received (CREATE/DELETE/RENAME on a
// directory), since cached paths may no longer be accurate.
func (r *Resolver) InvalidateAll() {
	r.mu.Lock()
	r.cache = make(map[string]string, resolverCacheSize)
	r.mu.Unlock()
}

// resolveUncached performs the actual syscall sequence:
//
//  1. open_by_handle_at(mountFD, fh, O_RDONLY|O_PATH|O_CLOEXEC)
//  2. readlink /proc/self/fd/<n>
func (r *Resolver) resolveUncached(fh FileHandle) (string, error) {
	handle := unix.NewFileHandle(fh.Type, fh.Bytes)
	fd, err := unix.OpenByHandleAt(r.mountFD, handle, unix.O_RDONLY|unix.O_PATH|unix.O_CLOEXEC)
	if err != nil {
		if isStaleErr(err) {
			return "", fmt.Errorf("%w: open_by_handle_at: %w", ErrStaleHandle, err)
		}
		return "", fmt.Errorf("fanotify resolver: open_by_handle_at: %w", err)
	}
	defer unix.Close(fd)

	link, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return "", fmt.Errorf("fanotify resolver: readlink /proc/self/fd/%d: %w", fd, err)
	}
	return link, nil
}

// isStaleErr reports whether the error from open_by_handle_at indicates a
// stale or missing handle (the directory was deleted or is otherwise gone).
func isStaleErr(err error) bool {
	return errors.Is(err, syscall.ESTALE) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.EBADF)
}
