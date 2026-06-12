package overwatch

// Publish appends item to the ring and broadcasts it to all current
// subscribers. It is intended for programmatic event injection (e.g. testing
// harnesses, replay-on-start logic) and shares the single-writer constraint
// of Broadcaster.Publish: only one goroutine may call Publish at a time.
func (w *Watcher) Publish(item Item) {
	w.bc.Publish(item)
}
