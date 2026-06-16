//go:build linux

package overwatch

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestFsTypeString(t *testing.T) {
	tests := []struct {
		magic int64
		want  string
	}{
		{0xEF53, "ext4"},
		{0x58465342, "xfs"},
		{0x2FC12FC1, "zfs"},
		{0x9123683E, "btrfs"},
		{0x65735546, "fuse"},
		{0x6969, "nfs"},
		{0x1234, "0x1234"},
	}
	for _, tt := range tests {
		if got := fsTypeString(tt.magic); got != tt.want {
			t.Errorf("fsTypeString(0x%X) = %q, want %q", tt.magic, got, tt.want)
		}
	}
}

func TestSyscallModeToFileMode(t *testing.T) {
	tests := []struct {
		name string
		mode uint32
		want fs.FileMode
	}{
		{"regular", syscall.S_IFREG | 0o644, fs.FileMode(0o644)},
		{"block", syscall.S_IFBLK | 0o600, fs.FileMode(0o600) | fs.ModeDevice},
		{"char", syscall.S_IFCHR | 0o600, fs.FileMode(0o600) | fs.ModeDevice | fs.ModeCharDevice},
		{"dir", syscall.S_IFDIR | 0o755, fs.FileMode(0o755) | fs.ModeDir},
		{"fifo", syscall.S_IFIFO | 0o644, fs.FileMode(0o644) | fs.ModeNamedPipe},
		{"symlink", syscall.S_IFLNK | 0o777, fs.FileMode(0o777) | fs.ModeSymlink},
		{"socket", syscall.S_IFSOCK | 0o644, fs.FileMode(0o644) | fs.ModeSocket},
		{"setuid", syscall.S_IFREG | syscall.S_ISUID | 0o755, fs.FileMode(0o755) | fs.ModeSetuid},
		{"setgid", syscall.S_IFREG | syscall.S_ISGID | 0o755, fs.FileMode(0o755) | fs.ModeSetgid},
		{
			"sticky",
			syscall.S_IFDIR | syscall.S_ISVTX | 0o777,
			fs.FileMode(0o777) | fs.ModeDir | fs.ModeSticky,
		},
	}
	for _, tt := range tests {
		if got := syscallModeToFileMode(tt.mode); got != tt.want {
			t.Errorf(
				"%s: syscallModeToFileMode(0o%o) = %v, want %v",
				tt.name,
				tt.mode,
				got,
				tt.want,
			)
		}
	}
}

func TestStatPath(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "file.txt")
		content := []byte("hello world")
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		st := statPath(path)
		if st == nil {
			t.Fatalf("statPath(%q) = nil, want non-nil", path)
		}
		if st.Size != uint64(len(content)) {
			t.Errorf("Size = %d, want %d", st.Size, len(content))
		}
		if st.Mode&fs.ModeDir != 0 {
			t.Errorf("Mode = %v, regular file should not have ModeDir", st.Mode)
		}
		if st.Ino == 0 {
			t.Errorf("Ino = 0, want non-zero")
		}
	})

	t.Run("nonexistent", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nope")
		if st := statPath(path); st != nil {
			t.Errorf("statPath(%q) = %+v, want nil", path, st)
		}
	})

	t.Run("directory", func(t *testing.T) {
		dir := t.TempDir()
		st := statPath(dir)
		if st == nil {
			t.Fatalf("statPath(%q) = nil, want non-nil", dir)
		}
		if st.Mode&fs.ModeDir == 0 {
			t.Errorf("Mode = %v, directory should have ModeDir", st.Mode)
		}
	})
}

func TestMatchesAnyFilter(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Watch = []WatchRoot{
		{Root: "/tmp/pxroot1"},
		{Root: "/tmp/pxroot2", Exclude: []string{"*.tmp"}},
	}
	w, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	tests := []struct {
		path string
		want bool
	}{
		{"/tmp/pxroot1/file", true},
		{"/tmp/pxroot2/file", true},
		{"/tmp/pxroot2/x.tmp", false},
		{"/etc/passwd", false},
	}
	for _, tt := range tests {
		if got := w.matchesAnyFilter(tt.path); got != tt.want {
			t.Errorf("matchesAnyFilter(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestBuildFsStates(t *testing.T) {
	t.Run("real roots", func(t *testing.T) {
		d1 := t.TempDir()
		d2 := t.TempDir()
		cfg := DefaultConfig()
		cfg.Watch = []WatchRoot{{Root: d1}, {Root: d2}}
		w, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		states, statuses := w.buildFsStates()
		// Always close any opened fds to avoid leaks, even if an assertion fails.
		defer func() {
			for i := range states {
				_ = states[i].listener.Close()
				_ = states[i].resolver.Close()
			}
		}()

		if len(statuses) != 2 {
			t.Fatalf("len(statuses) = %d, want 2", len(statuses))
		}
		for i := range statuses {
			if statuses[i].Root != cfg.Watch[i].Root {
				t.Errorf("statuses[%d].Root = %q, want %q", i, statuses[i].Root, cfg.Watch[i].Root)
			}
			if statuses[i].Fsid == "" {
				t.Errorf("statuses[%d].Fsid is empty, want non-empty (statfs succeeded)", i)
			}
			if statuses[i].FsType == "" {
				t.Errorf("statuses[%d].FsType is empty, want non-empty (statfs succeeded)", i)
			}
			if statuses[i].Error != "" {
				t.Errorf("statuses[%d].Error = %q, want empty", i, statuses[i].Error)
			}
		}

		// Temp dirs may share a filesystem (dedup -> 1) or differ (-> 2).
		if len(states) < 1 || len(states) > 2 {
			t.Fatalf("len(states) = %d, want between 1 and 2", len(states))
		}
		roots := map[string]bool{d1: true, d2: true}
		for i := range states {
			if states[i].listener == nil {
				t.Errorf("states[%d].listener = nil, want non-nil", i)
			}
			if states[i].resolver == nil {
				t.Errorf("states[%d].resolver = nil, want non-nil", i)
			}
			if !roots[states[i].mountRoot] {
				t.Errorf(
					"states[%d].mountRoot = %q, want one of the configured roots",
					i,
					states[i].mountRoot,
				)
			}
		}
	})

	t.Run("nonexistent root", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Watch = []WatchRoot{{Root: "/nonexistent/path/xyz123"}}
		w, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		states, statuses := w.buildFsStates()
		defer func() {
			for i := range states {
				_ = states[i].listener.Close()
				_ = states[i].resolver.Close()
			}
		}()

		if len(states) != 0 {
			t.Fatalf("len(states) = %d, want 0 (statfs failed)", len(states))
		}
		if len(statuses) != 1 {
			t.Fatalf("len(statuses) = %d, want 1", len(statuses))
		}
		if !strings.Contains(statuses[0].Error, "statfs") {
			t.Errorf("statuses[0].Error = %q, want it to contain %q", statuses[0].Error, "statfs")
		}
	})
}

func TestBuildFsStatesDedupRegression(t *testing.T) {
	// Regression for the buildFsStates dedup bug: the fsid used to be marked
	// "seen" before fanotify.New()/NewResolver() succeeded. So if the FIRST
	// configured root on a filesystem failed setup, a LATER root on the SAME
	// filesystem was wrongly skipped as already-seen and got no fsState.
	//
	// Setup: two roots on the same filesystem (a regular file and a directory,
	// both inside one t.TempDir() -> identical fsid). statfs succeeds for both,
	// but NewResolver opens its path with O_RDONLY|O_DIRECTORY and so fails with
	// ENOTDIR on the regular file. The valid directory root must still yield an
	// fsState (before the fix it was stranded and missing).
	dir := t.TempDir()
	file := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg := DefaultConfig()
	cfg.Watch = []WatchRoot{
		{Root: file}, // [0] regular file: NewResolver fails (ENOTDIR).
		{Root: dir},  // [1] directory on the same filesystem: must NOT be stranded.
	}
	w, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	states, statuses := w.buildFsStates()
	t.Cleanup(func() {
		for i := range states {
			if states[i].listener != nil {
				_ = states[i].listener.Close()
			}
			if states[i].resolver != nil {
				_ = states[i].resolver.Close()
			}
		}
	})

	// Assertion 1: the second, valid root produced an fsState. Before the fix
	// this entry was missing because root[0] marked the shared fsid "seen".
	var found bool
	for i := range states {
		if states[i].mountRoot == dir {
			found = true
			break
		}
	}
	if !found {
		t.Errorf(
			"no fsState with mountRoot == %q; the valid directory root was "+
				"stranded by the first (file) root's resolver failure",
			dir,
		)
	}

	// Assertion 2: the file root recorded a resolver setup error.
	if len(statuses) != 2 {
		t.Fatalf("len(statuses) = %d, want 2", len(statuses))
	}
	if statuses[0].Root != file {
		t.Errorf("statuses[0].Root = %q, want %q", statuses[0].Root, file)
	}
	if statuses[0].Error == "" {
		t.Errorf("statuses[0].Error is empty, want a NewResolver failure mention")
	} else if !strings.Contains(statuses[0].Error, "resolver") {
		t.Errorf("statuses[0].Error = %q, want it to mention %q", statuses[0].Error, "resolver")
	}
}

func TestRunHead(t *testing.T) {
	// In this environment fanotify.ProbeSupport fails (no CAP_SYS_ADMIN), so
	// Run returns at step 1 (the kernel probe) before reaching buildFsStates /
	// mark. This exercises Run's head: probe call + early error return.
	d := t.TempDir()
	cfg := DefaultConfig()
	cfg.Watch = []WatchRoot{{Root: d}}
	w, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	runErr := w.Run(t.Context())
	if runErr == nil {
		t.Fatalf("Run() = nil, want non-nil error")
	}
	if !strings.Contains(runErr.Error(), "overwatch.Run") {
		t.Errorf("Run() error = %q, want it to mention %q", runErr.Error(), "overwatch.Run")
	}
}

func TestNestedMounts(t *testing.T) {
	// Reads /proc/self/mountinfo (present). May return zero or more children;
	// the call must not panic. Sorted results imply non-decreasing order.
	root := nestedMountsUnder("/")
	for i := 1; i < len(root); i++ {
		if root[i-1] > root[i] {
			t.Errorf("nestedMountsUnder(/) not sorted: %q before %q", root[i-1], root[i])
		}
	}

	// A bogus prefix has no children mounted under it.
	if got := nestedMountsUnder("/this/definitely/does/not/exist/anywhere"); len(got) != 0 {
		t.Errorf("nestedMountsUnder(bogus) = %v, want empty", got)
	}
}

// pxErrReader yields its data once, then returns err on the next Read. Used to
// drive bufio.Scanner into its sc.Err() != nil branch inside parseNestedMounts.
type pxErrReader struct {
	data []byte
	pos  int
	err  error
}

func (r *pxErrReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

func TestParseNestedMountsScanErr(t *testing.T) {
	// The scanner reads the single line first, then the next Read returns the
	// error -> sc.Scan() == false with sc.Err() != nil -> parseNestedMounts
	// returns whatever it parsed before the error (the early return branch).
	r := &pxErrReader{
		data: []byte("21 1 0:20 / /a/b rw - zfs x rw\n"),
		err:  errors.New("boom"),
	}
	got := parseNestedMounts(r, "/a")
	want := []string{"/a/b"}
	if len(got) != len(want) || (len(got) == 1 && got[0] != want[0]) {
		t.Fatalf("parseNestedMounts (scan err) = %v, want %v", got, want)
	}
}
