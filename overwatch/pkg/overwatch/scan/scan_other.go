//go:build !linux

package scan

import (
	"context"
	"fmt"
	"iter"
	"runtime"
)

// Scan is unsupported off Linux: the walker relies on getdents64 and d_off
// cookies. Non-linux builds compile (so Engine construction and cursor types
// are usable everywhere) but starting a walk yields a single clear error, per
// the platform decision in the plan.
func (e *Engine) Scan(_ context.Context, _ Request) iter.Seq2[Item, error] {
	return func(yield func(Item, error) bool) {
		e.activeScans.Add(1)
		defer e.activeScans.Add(-1)
		yield(Item{}, fmt.Errorf(
			"scan: the scan engine requires Linux getdents64; unsupported on GOOS=%s",
			runtime.GOOS,
		))
	}
}
