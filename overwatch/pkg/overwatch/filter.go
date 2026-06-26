package overwatch

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// Filter matches absolute paths against a set of doublestar include/exclude
// glob patterns. Patterns are relative to a watch root (decision 6 in the
// plan review: REL-TO-ROOT semantics).
//
// Rules:
//   - Patterns are matched against the path relative to root, using forward
//     slashes (filepath.ToSlash), to keep patterns portable across POSIX and
//     potential future platforms.
//   - Empty include list means "match everything".
//   - Exclude wins over include: a path that matches any exclude pattern is
//     rejected even if it also matches an include pattern.
//   - Paths outside root always return false from Match.
type Filter struct {
	root    string
	include []string
	exclude []string
}

// NewFilter constructs a Filter rooted at root. include and exclude are
// doublestar glob patterns relative to root. All patterns are validated at
// construction time; an invalid pattern returns an error.
//
// root must be an absolute path. It is cleaned with filepath.Clean before
// storing.
func NewFilter(root string, include, exclude []string) (*Filter, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("filter: root %q must be an absolute path", root)
	}
	for _, p := range include {
		if !doublestar.ValidatePattern(p) {
			return nil, fmt.Errorf("filter: invalid include pattern %q", p)
		}
	}
	for _, p := range exclude {
		if !doublestar.ValidatePattern(p) {
			return nil, fmt.Errorf("filter: invalid exclude pattern %q", p)
		}
	}
	// Defensive copies so the caller cannot mutate the slices in place.
	inc := make([]string, len(include))
	copy(inc, include)
	exc := make([]string, len(exclude))
	copy(exc, exclude)
	return &Filter{
		root:    filepath.Clean(root),
		include: inc,
		exclude: exc,
	}, nil
}

// Match reports whether absPath should be processed.
//
// It returns false when:
//   - absPath is outside root (filepath.Rel returns a path starting with ".."),
//   - absPath matches any exclude pattern, or
//   - the include list is non-empty and absPath matches none of the include
//     patterns.
//
// Pattern matching uses doublestar.Match against the slash-separated path
// relative to root. The root itself (rel == ".") is included when the include
// list is empty and not excluded.
func (f *Filter) Match(absPath string) bool {
	rel, ok := f.relPath(absPath)
	if !ok {
		return false
	}

	for _, p := range f.exclude {
		if matchPattern(p, rel) {
			return false
		}
	}

	if len(f.include) == 0 {
		return true
	}
	for _, p := range f.include {
		if matchPattern(p, rel) {
			return true
		}
	}
	return false
}

// MatchesRoot reports whether absPath is equal to or nested under the filter's
// root. It is a cheap prefix-containment check used by the engine to decide
// whether to even attempt a full Match call.
//
// Examples (root = "/srv/data"):
//
//	"/srv/data"          → true  (root itself)
//	"/srv/data/foo"      → true
//	"/srv/dataother"     → false (not a sub-path)
//	"/other"             → false
func (f *Filter) MatchesRoot(absPath string) bool {
	_, ok := f.relPath(absPath)
	return ok
}

// Root returns the watch root this filter is anchored to.
func (f *Filter) Root() string {
	return f.root
}

// relPath converts absPath to a slash-separated path relative to f.root.
// It returns ("", false) for paths outside root.
func (f *Filter) relPath(absPath string) (string, bool) {
	clean := filepath.Clean(absPath)
	rel, err := filepath.Rel(f.root, clean)
	if err != nil {
		return "", false
	}
	// filepath.Rel returns ".." or starts with "../" for paths outside root.
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// matchPattern wraps doublestar.Match; errors from an invalid pattern are
// treated as non-matching (patterns are validated at construction, so this
// branch is unreachable in normal use).
func matchPattern(pattern, path string) bool {
	ok, err := doublestar.Match(pattern, path)
	if err != nil {
		return false
	}
	return ok
}
