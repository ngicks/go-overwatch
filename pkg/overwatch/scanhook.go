package overwatch

// DirInvalidator is the Watcher's view of the scan engine's directory cache
// (consumer-side interface; see plan decision 10). The fanotify pump calls
// Invalidate with the parent directory of every event path so cached
// directory listings never go stale while the daemon runs.
//
// pkg/overwatch must not import pkg/overwatch/scan (the scan package imports
// this one), so the wiring is inverted: the composition layer constructs the
// engine and hands it to [Watcher.SetDirInvalidator].
type DirInvalidator interface {
	// Invalidate drops the cached listing for the directory at dirPath.
	Invalidate(dirPath string)
	// InvalidateAll drops every cached listing.
	InvalidateAll()
}

// SetDirInvalidator attaches inv to the Watcher. It must be called before
// [Watcher.Run]; the pump reads it without synchronization once running.
// A nil invalidator (the default) disables cache invalidation.
func (w *Watcher) SetDirInvalidator(inv DirInvalidator) {
	w.dirInvalidator.Store(&inv)
}

// loadDirInvalidator returns the attached invalidator or nil.
func (w *Watcher) loadDirInvalidator() DirInvalidator {
	if p := w.dirInvalidator.Load(); p != nil {
		return *p
	}
	return nil
}
