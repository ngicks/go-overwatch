//go:build !linux

package overwatch

import (
	"context"
	"fmt"
	"runtime"
)

// Run is unsupported off Linux: fanotify is a Linux-only kernel API. Non-linux
// builds compile (so [New], [Config], and client-side code work everywhere) but
// running the watch engine returns a clear error, per the platform decision in
// the plan.
func (w *Watcher) Run(_ context.Context) error {
	return fmt.Errorf(
		"overwatch: the watch engine requires Linux fanotify; unsupported on GOOS=%s",
		runtime.GOOS,
	)
}
