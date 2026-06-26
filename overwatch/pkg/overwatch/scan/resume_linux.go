//go:build linux

package scan

import (
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// buildResumeStack re-derives the full pending DFS stack from the resume cursor.
//
// Algorithm (PLAN §4.3):
//
//  1. Decompose cursor.dirPath relative to root into spine components.
//
//  2. Walk the spine from root down to cursor.dirPath.  At each ancestor level,
//     list subdirectory names from offset 0, sort them.  Every name that sorts
//     AFTER the spine component at that level is still pending — collect those
//     paths as a "siblings" group.  Names before the spine component were fully
//     traversed in pass-1 — skip them.
//
//  3. The cursor dir itself goes onto the stack; it will be processed with the
//     stored d_off cookie (observations from cookie onward only).
//
//  4. Subdirectories of the cursor dir: per §4.3, subdirs are collected during
//     getdents enumeration and descended only AFTER the parent dir is fully
//     enumerated.  Therefore a cursor mid-directory means NO subdir of the
//     cursor dir has been descended yet.  We enumerate the cursor dir from
//     offset 0 (listSubdirNames) to collect ALL its subdirs and push them
//     immediately after the cursor dir on the stack.  scanDir for the cursor dir
//     then skips subdir collection (resumeSubdirsPreloaded=true) to avoid
//     duplicating them from the partial cookie-offset enumeration.
//
// Graceful degrade: if the cursor dir (or any spine ancestor) is missing
// between passes, the walk restarts from root (observations are best-effort
// per PLAN §3.1; the next full scan heals any gaps).
//
// After buildResumeStack returns, w.resumeSubdirsPreloaded == true.
func (w *walker) buildResumeStack(root string) []string {
	cursorDir := w.resume.dirPath

	// filepath.Rel fails only when root and cursorDir are on different volumes
	// (impossible on Linux since both are absolute paths on the same filesystem).
	rel, err := filepath.Rel(root, cursorDir)
	if err != nil || strings.HasPrefix(rel, "..") {
		// Cursor path is outside root (or Rel failed) — start fresh from root.
		w.resumeSubdirsPreloaded = false
		return []string{root}
	}
	// rel == "." means the cursor dir IS the root. spineComps is then empty and
	// the logic below treats root as the cursor dir: it preloads root's subdirs
	// from offset 0 and resumes root from the stored cookie. Falling back to a
	// fresh scan here would drop every root subdir that sorted before the cookie
	// (their subtrees would never be descended).

	// spineComps is the sequence of directory-name components from root down to
	// cursorDir.  E.g. root="/r", cursorDir="/r/a/b/c" → ["a","b","c"].
	spineComps := splitPathComponents(rel)

	// We build the stack in the desired pop-order:
	//   [cursorDir, cursorDir_subdirs..., sibs_after_cursor..., sibs_after_parent..., ...]
	// i.e. deepest pending work first.
	//
	// We collect layers from deepest (cursor level) to shallowest (root's
	// children level) and then construct the final slice in the right order.

	// layers[i] holds the sibling paths that sort AFTER spineComps[i] at
	// depth i (children of the spine node at depth i-1, i.e. children of root
	// for i==0).
	layers := make([][]string, len(spineComps))

	current := root
	for i, comp := range spineComps {
		subdirNames, ok := w.listSubdirNames(current)
		if !ok {
			// current is missing or unreadable between passes — fall back to root.
			w.resumeSubdirsPreloaded = false
			return []string{root}
		}
		slices.Sort(subdirNames)

		var after []string
		for _, name := range subdirNames {
			if name > comp {
				after = append(after, filepath.Join(current, name))
			}
		}
		layers[i] = after // already in sorted order

		current = filepath.Join(current, comp)
	}
	// current == cursorDir at this point.

	// Collect ALL subdirs of the cursor dir (from offset 0).
	// These are pending because descent happens only after a dir is fully
	// enumerated; a mid-dir cursor means none of them have been entered yet.
	cursorSubdirNames, _ := w.listSubdirNames(
		current,
	) // ok==false → empty slice, handled gracefully
	slices.Sort(cursorSubdirNames)
	cursorSubdirPaths := make([]string, len(cursorSubdirNames))
	for i, name := range cursorSubdirNames {
		cursorSubdirPaths[i] = filepath.Join(current, name)
	}

	// Assemble the stack (front = first to be popped):
	//
	//   [cursorDir, cursorSubdirs..., sibs_at_cursor_level..., sibs_at_parent_level..., ...]
	//
	// layers[len-1] = siblings after cursorDir at its own level (depth = last).
	// layers[len-2] = siblings after cursorDir's parent at its level.
	// ...
	// layers[0]     = siblings after root's child on the spine.
	//
	// Desired order: cursorDir first, then its subdirs, then layers deepest-first.
	totalCap := 1 + len(cursorSubdirPaths)
	for _, l := range layers {
		totalCap += len(l)
	}
	stack := make([]string, 0, totalCap)
	stack = append(stack, current) // cursor dir
	stack = append(stack, cursorSubdirPaths...)
	// Append sibling layers deepest-first (layers[last] is deepest).
	for _, layer := range slices.Backward(layers) {
		stack = append(stack, layer...)
	}

	w.resumeSubdirsPreloaded = true
	return stack
}

// listSubdirNames opens dir, reads all dirents (from offset 0), and returns
// the names of entries whose lstat reports IsDir.  Returns (nil, false) on
// any open/getdents error.  Rate-limits every syscall.
func (w *walker) listSubdirNames(dir string) ([]string, bool) {
	if err := w.waitLimiters(); err != nil {
		return nil, false
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, false
	}
	defer unix.Close(fd)

	buf := make([]byte, getdentsBufSize)
	var names []string
	for {
		if err := w.waitLimiters(); err != nil {
			return nil, false
		}
		n, err := unix.Getdents(fd, buf)
		if err != nil {
			return nil, false
		}
		if n == 0 {
			break
		}
		for _, de := range parseDirents(buf[:n]) {
			absPath := filepath.Join(dir, de.name)
			if err := w.waitLimiters(); err != nil {
				return nil, false
			}
			var st unix.Stat_t
			if err := unix.Lstat(absPath, &st); err != nil {
				continue
			}
			if st.Mode&unix.S_IFMT == unix.S_IFDIR {
				names = append(names, de.name)
			}
		}
		select {
		case <-w.ctx.Done():
			return nil, false
		default:
		}
	}
	return names, true
}

// splitPathComponents splits a relative path (as returned by filepath.Rel)
// into its individual directory-name components.
// "a/b/c" → ["a","b","c"]; "." → [].
func splitPathComponents(rel string) []string {
	if rel == "." || rel == "" {
		return nil
	}
	return strings.Split(filepath.ToSlash(rel), "/")
}
