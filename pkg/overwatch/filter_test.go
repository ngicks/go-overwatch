package overwatch

import (
	"testing"
)

// TestFilterNewFilter covers construction-time validation.
func TestFilterNewFilter(t *testing.T) {
	t.Run("relative root rejected", func(t *testing.T) {
		_, err := NewFilter("relative/path", nil, nil)
		if err == nil {
			t.Error("expected error for relative root, got nil")
		}
	})

	t.Run("invalid include pattern rejected", func(t *testing.T) {
		_, err := NewFilter("/srv/data", []string{"["}, nil)
		if err == nil {
			t.Error("expected error for invalid include pattern, got nil")
		}
	})

	t.Run("invalid exclude pattern rejected", func(t *testing.T) {
		_, err := NewFilter("/srv/data", nil, []string{"["})
		if err == nil {
			t.Error("expected error for invalid exclude pattern, got nil")
		}
	})

	t.Run("valid construction", func(t *testing.T) {
		f, err := NewFilter("/srv/data", []string{"**/*.go"}, []string{".git/**"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if f.Root() != "/srv/data" {
			t.Errorf("Root() = %q, want /srv/data", f.Root())
		}
	})

	t.Run("root is cleaned", func(t *testing.T) {
		f, err := NewFilter("/srv/data/", nil, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if f.Root() != "/srv/data" {
			t.Errorf("Root() = %q, want /srv/data (cleaned)", f.Root())
		}
	})
}

// TestFilterMatchEmptyInclude verifies that an empty include list matches everything
// under the root (plan decision 6: empty include = match all).
func TestFilterMatchEmptyInclude(t *testing.T) {
	f, err := NewFilter("/srv/data", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		path string
		want bool
	}{
		{"/srv/data", true},           // root itself
		{"/srv/data/file.txt", true},  // direct child
		{"/srv/data/sub/dir/f", true}, // deeply nested
		{"/srv/other", false},         // sibling directory — outside root
		{"/srv", false},               // parent of root
		{"/", false},                  // filesystem root
		{"/srv/database", false},      // common-prefix but NOT a child (bug guard)
		{"/srv/dataother", false},     // common-prefix but NOT a child (bug guard)
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := f.Match(tc.path); got != tc.want {
				t.Errorf("Match(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestFilterExcludeWinsOverInclude verifies that exclude takes precedence over
// include when a path matches both (plan decision 6).
func TestFilterExcludeWinsOverInclude(t *testing.T) {
	f, err := NewFilter("/srv/data", []string{"**"}, []string{"**/*.tmp"})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		path string
		want bool
	}{
		{"/srv/data/file.go", true},       // included, not excluded
		{"/srv/data/file.tmp", false},     // matches exclude — wins
		{"/srv/data/sub/file.tmp", false}, // nested exclude — wins
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := f.Match(tc.path); got != tc.want {
				t.Errorf("Match(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestFilterDoublestarGlobPatterns covers the standard glob patterns mentioned
// in the plan: .git/**, **/*.tmp (plan decision 6 examples).
func TestFilterDoublestarGlobPatterns(t *testing.T) {
	cases := []struct {
		name    string
		root    string
		include []string
		exclude []string
		path    string
		want    bool
	}{
		{
			name:    "exclude .git/** hides objects inside .git",
			root:    "/srv/data",
			exclude: []string{".git/**"},
			path:    "/srv/data/.git/objects/pack",
			want:    false,
		},
		{
			// Plan decision #9 (doc/plan/00-initial/PLAN.md §8): doublestar v4
			// Match(".git/**", ".git") == true, so exclude ".git/**" suppresses
			// the directory entry itself as well as its contents.  No custom
			// contents-only refinement; we follow library-native semantics.
			name:    "exclude .git/** also hides .git itself (doublestar native semantics)",
			root:    "/srv/data",
			exclude: []string{".git/**"},
			path:    "/srv/data/.git",
			want:    false,
		},
		{
			name:    "exclude **/.git/** hides nested .git",
			root:    "/srv/data",
			exclude: []string{"**/.git/**"},
			path:    "/srv/data/sub/repo/.git/config",
			want:    false,
		},
		{
			name:    "exclude **/*.tmp hides tmp at any depth",
			root:    "/srv/data",
			exclude: []string{"**/*.tmp"},
			path:    "/srv/data/build/cache/file.tmp",
			want:    false,
		},
		{
			name:    "exclude **/*.tmp does not hide .go files",
			root:    "/srv/data",
			exclude: []string{"**/*.tmp"},
			path:    "/srv/data/main.go",
			want:    true,
		},
		{
			name:    "include **/*.go selects go files only",
			root:    "/home/x/docs",
			include: []string{"**/*.go"},
			path:    "/home/x/docs/pkg/foo.go",
			want:    true,
		},
		{
			name:    "include **/*.go excludes non-go files",
			root:    "/home/x/docs",
			include: []string{"**/*.go"},
			path:    "/home/x/docs/README.md",
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := NewFilter(tc.root, tc.include, tc.exclude)
			if err != nil {
				t.Fatalf("NewFilter: %v", err)
			}
			if got := f.Match(tc.path); got != tc.want {
				t.Errorf("Match(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestFilterPathsOutsideRoot verifies that paths outside the watch root always
// return false, regardless of include patterns.
func TestFilterPathsOutsideRoot(t *testing.T) {
	f, err := NewFilter("/srv/data", []string{"**"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	outsiders := []string{
		"/srv/other",
		"/tmp/file",
		"/",
		"/srv",
		"/srv/database",  // common prefix, not a child
		"/srv/dataother", // common prefix, not a child
	}
	for _, p := range outsiders {
		t.Run(p, func(t *testing.T) {
			if got := f.Match(p); got {
				t.Errorf("Match(%q) = true, want false (outside root)", p)
			}
		})
	}
}

// TestFilterMatchesRoot covers the MatchesRoot prefix check, including the
// important /srv/data vs /srv/database distinction.
func TestFilterMatchesRoot(t *testing.T) {
	f, err := NewFilter("/srv/data", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		path string
		want bool
	}{
		{"/srv/data", true},         // exact root
		{"/srv/data/", true},        // trailing slash cleaned
		{"/srv/data/foo", true},     // child
		{"/srv/data/foo/bar", true}, // deep child
		{"/srv/database", false},    // common prefix, NOT a child — must NOT match
		{"/srv/dataother", false},   // common prefix, NOT a child — must NOT match
		{"/srv/dat", false},         // prefix shorter than root
		{"/srv", false},             // parent
		{"/srv/other", false},       // sibling
		{"/other", false},           // unrelated
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := f.MatchesRoot(tc.path); got != tc.want {
				t.Errorf("MatchesRoot(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestFilterAbsolutePathHandling verifies that paths with redundant components
// (extra slashes, dots) are normalised before matching.
func TestFilterAbsolutePathHandling(t *testing.T) {
	f, err := NewFilter("/srv/data", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		path string
		want bool
	}{
		{"/srv/data/./file", true},         // dot component
		{"/srv/data/sub/../file", true},    // dotdot inside root
		{"/srv/data//file", true},          // double slash
		{"/srv/data/../other/file", false}, // dotdot escapes root
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := f.Match(tc.path); got != tc.want {
				t.Errorf("Match(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestFilterRootItselfMatch checks that the root path itself is matched when
// there are no include patterns and no exclude patterns cover it.
func TestFilterRootItselfMatch(t *testing.T) {
	f, err := NewFilter("/srv/data", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.Match("/srv/data") {
		t.Error("Match(root) should be true with empty include/exclude")
	}
}

// TestFilterPatternMutationSafety confirms that mutating the slices passed to
// NewFilter does not affect the filter's behaviour.
func TestFilterPatternMutationSafety(t *testing.T) {
	inc := []string{"**/*.go"}
	exc := []string{"vendor/**"}
	f, err := NewFilter("/src", inc, exc)
	if err != nil {
		t.Fatal(err)
	}

	// Mutate the originals.
	inc[0] = "GARBAGE"
	exc[0] = "GARBAGE"

	if !f.Match("/src/main.go") {
		t.Error("Match should still work after caller mutates input slices")
	}
}
