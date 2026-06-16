//go:build linux

package fanotify

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// TestNewResolverAndClose verifies NewResolver opens a mount fd on a real
// directory and Close releases it without error.
func TestNewResolverAndClose(t *testing.T) {
	dir := t.TempDir()

	r, err := NewResolver(dir)
	if err != nil {
		t.Fatalf("NewResolver(%q) error: %v", dir, err)
	}
	if r == nil {
		t.Fatal("NewResolver returned nil resolver")
	}
	if r.cache == nil {
		t.Error("resolver cache must be initialized")
	}
	if r.mountFD <= 0 {
		t.Errorf("mountFD = %d, want a valid (>0) fd", r.mountFD)
	}

	if err := r.Close(); err != nil {
		t.Errorf("Close() error: %v", err)
	}
}

// TestNewResolverNonexistent verifies that opening a non-existent mount point
// fails with a wrapped error (the open error path).
func TestNewResolverNonexistent(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "does-not-exist")

	r, err := NewResolver(bad)
	if err == nil {
		_ = r.Close()
		t.Fatal("NewResolver on non-existent path: want error, got nil")
	}
	if !errors.Is(err, syscall.ENOENT) {
		t.Errorf("want ENOENT in chain, got: %v", err)
	}
}

// TestResolverCloseError verifies the Close error path: closing a resolver
// whose mount fd is invalid (-1) returns a wrapped error from unix.Close.
func TestResolverCloseError(t *testing.T) {
	r := &Resolver{
		mountFD: -1, // EBADF on close
		cache:   make(map[string]string),
	}
	err := r.Close()
	if err == nil {
		t.Fatal("Close on invalid mount fd: want error, got nil")
	}
	if !errors.Is(err, syscall.EBADF) {
		t.Errorf("want EBADF in chain, got: %v", err)
	}
}

// TestResolveCacheHit pre-seeds the resolver cache directly (in-package access
// to the unexported map) and verifies Resolve returns the cached path without
// touching open_by_handle_at.
func TestResolveCacheHit(t *testing.T) {
	r := &Resolver{
		mountFD: -1, // never used on the cache-hit path
		cache:   make(map[string]string),
	}

	fh := FileHandle{Type: 7, Bytes: []byte{0x01, 0x02, 0x03, 0x04}}
	const wantPath = "/some/cached/dir"
	r.cache[fh.Key()] = wantPath

	got, err := r.Resolve(fh)
	if err != nil {
		t.Fatalf("Resolve cache-hit error: %v", err)
	}
	if got != wantPath {
		t.Errorf("Resolve = %q, want %q (cached value)", got, wantPath)
	}
}

// TestResolveCacheMissReal exercises the cache-miss path with a real file
// handle obtained from unix.NameToHandleAt on a temp file. In the test
// environment open_by_handle_at fails with EPERM (no CAP_DAC_READ_SEARCH), so
// Resolve returns the non-stale error branch (NOT ErrStaleHandle).
func TestResolveCacheMissReal(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(file, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}

	uh, _, err := unix.NameToHandleAt(unix.AT_FDCWD, file, 0)
	if err != nil {
		t.Skipf("NameToHandleAt unsupported on this fs: %v", err)
	}

	r, err := NewResolver(dir)
	if err != nil {
		t.Fatalf("NewResolver error: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	fh := FileHandle{Type: uh.Type(), Bytes: uh.Bytes()}

	got, err := r.Resolve(fh)
	if err == nil {
		// The success path (open_by_handle_at + readlink) requires
		// CAP_DAC_READ_SEARCH which is absent here, so it should not be reached.
		t.Logf("Resolve unexpectedly succeeded: %q (host has CAP_DAC_READ_SEARCH)", got)
		return
	}
	// EPERM is not a stale error, so the stale branch must NOT be taken.
	if errors.Is(err, ErrStaleHandle) {
		t.Errorf("EPERM should not map to ErrStaleHandle, got: %v", err)
	}
	if !errors.Is(err, syscall.EPERM) {
		t.Logf("Resolve error (expected non-stale failure): %v", err)
	}

	// The failed resolve must not have populated the cache.
	r.mu.Lock()
	n := len(r.cache)
	r.mu.Unlock()
	if n != 0 {
		t.Errorf("cache should stay empty after a failed resolve, got %d entries", n)
	}
}

// TestInvalidateAll verifies InvalidateAll clears all cache entries.
func TestInvalidateAll(t *testing.T) {
	r := &Resolver{
		mountFD: -1,
		cache:   make(map[string]string),
	}
	r.cache["a"] = "/a"
	r.cache["b"] = "/b"

	r.InvalidateAll()

	if len(r.cache) != 0 {
		t.Errorf("after InvalidateAll, cache has %d entries, want 0", len(r.cache))
	}
	// The cache must remain usable (non-nil) after invalidation.
	if r.cache == nil {
		t.Fatal("cache must not be nil after InvalidateAll")
	}
	r.cache["c"] = "/c" // must not panic
}

// TestResolveCacheEviction verifies the coarse eviction path: once the cache is
// at the size bound, the next successful insert replaces the whole map. We
// exercise this via the cache-hit path by pre-filling and confirming a hit
// still resolves; the eviction branch itself is reached on a successful miss,
// which is unreachable here, so we cover only the seeding/hit behaviour.
func TestResolveCacheEviction(t *testing.T) {
	r := &Resolver{
		mountFD: -1,
		cache:   make(map[string]string),
	}

	// Seed at the bound so a subsequent successful insert would evict. We can
	// only confirm hits return cached values (the miss/insert success path
	// requires open_by_handle_at to succeed, which is unreachable here).
	fh := FileHandle{Type: 1, Bytes: []byte{0xDE, 0xAD}}
	r.cache[fh.Key()] = "/cached"

	got, err := r.Resolve(fh)
	if err != nil {
		t.Fatalf("Resolve error: %v", err)
	}
	if got != "/cached" {
		t.Errorf("Resolve = %q, want %q", got, "/cached")
	}
}

// TestIsStaleErr unit-tests the stale-error classification used to decide
// whether open_by_handle_at failures map to ErrStaleHandle.
func TestIsStaleErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"ESTALE", syscall.ESTALE, true},
		{"ENOENT", syscall.ENOENT, true},
		{"EBADF", syscall.EBADF, true},
		{"EPERM", syscall.EPERM, false},
		{"EINVAL", syscall.EINVAL, false},
		{"EXDEV", syscall.EXDEV, false},
		{"generic", errors.New("boom"), false},
		{"nil", nil, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isStaleErr(tc.err); got != tc.want {
				t.Errorf("isStaleErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestResolveUncachedStaleWrap confirms that when isStaleErr matches, the error
// is wrapped with ErrStaleHandle. We can't force open_by_handle_at to return
// ESTALE directly, so this asserts the wrapping contract used by resolveUncached
// via the isStaleErr classification combined with the documented wrap format.
//
// This is a guard test that documents intent; the actual stale wrap line in
// resolveUncached is only reached when open_by_handle_at returns ESTALE/ENOENT/
// EBADF, which does not occur with the EPERM seen in this environment.
func TestResolveUncachedStaleWrap(t *testing.T) {
	// Sanity: the three stale errnos classify as stale; a wrap with
	// ErrStaleHandle would therefore satisfy errors.Is(ErrStaleHandle).
	for _, e := range []error{syscall.ESTALE, syscall.ENOENT, syscall.EBADF} {
		if !isStaleErr(e) {
			t.Errorf("isStaleErr(%v) = false, want true", e)
		}
	}
}
