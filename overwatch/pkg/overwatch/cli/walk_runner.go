package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"golang.org/x/sync/errgroup"

	overwatch "github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
)

// RunScanOnly executes a pure scan of root (no fanotify marks) and writes
// jsonl-encoded ScanResponse items to out. It is the --no-fanotify path for
// `overwatch walk`. Returns nil when the scan completes with a Done item.
func RunScanOnly(ctx context.Context, eng *scan.Engine, req scan.Request, out io.Writer) error {
	w := NewScanResponseWriter(out)
	for it, err := range eng.Scan(ctx, req) {
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			if errors.Is(err, scan.ErrInvalidRequest) {
				return fmt.Errorf("scan: %w", err)
			}
			return fmt.Errorf("scan: %w", err)
		}
		if err := w.Write(it); err != nil {
			return err
		}
	}
	return w.Flush()
}

// RunWalkWithFanotify runs an `overwatch walk` session with fanotify marks
// held for the duration of the scan. It:
//
//  1. Subscribes to live events from w (marks are already active because the
//     caller constructed w with ROOT as the watch root and called
//     SetDirInvalidator before starting Run).
//  2. Starts the errgroup: one goroutine runs w (the fanotify pump) and one
//     interleaves live SubscribeResponse items with scan ScanResponse items on
//     out.
//  3. After the scan's Done item is written, cancels the pump context and
//     drains the subscription to its natural end, then returns nil.
//
// If the pump goroutine fails before the scan completes, the error is
// inspected: an EPERM-flavoured failure returns a clear human-readable message
// advising the user to run with sudo / grant cap_sys_admin / use --no-fanotify.
// All other pump errors are returned as-is.
func RunWalkWithFanotify(
	ctx context.Context,
	w *overwatch.Watcher,
	eng *scan.Engine,
	req scan.Request,
	out io.Writer,
) error {
	// pumpCtx is cancelled when we want the fanotify pump to stop. We use a
	// child of ctx so that external cancellation still propagates. The live
	// subscription is bound to pumpCtx too: [overwatch.Watcher.Run] returning
	// does NOT close the broadcaster, so cancelling pumpCtx is the only thing
	// that ends sub.Events(). Binding it here lets cancelPump tear the
	// subscription down; otherwise the drain loops below would block forever
	// waiting on a stream that never closes.
	pumpCtx, cancelPump := context.WithCancel(ctx)
	defer cancelPump()

	sub, err := w.Subscribe(pumpCtx, overwatch.SubscribeOptions{})
	if err != nil {
		return fmt.Errorf("walk: subscribe: %w", err)
	}

	eg, egCtx := errgroup.WithContext(pumpCtx)

	// Goroutine 1: run the fanotify pump. Errors here (e.g. EPERM on mark) are
	// mapped to a user-friendly message in the caller.
	eg.Go(func() error {
		err := w.Run(egCtx)
		if err != nil && !errors.Is(err, context.Canceled) &&
			!errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return nil
	})

	// Goroutine 2: interleave live events and scan observations onto out.
	eg.Go(func() error {
		subWriter := NewSubscribeResponseWriter(out)
		scanWriter := NewScanResponseWriter(out)

		// eventsDone signals that the subscription has been drained (closed).
		eventsDone := make(chan struct{})

		// Inner goroutine: drain the subscription into a channel so we can
		// select between live events and scan items. We use a buffered channel
		// to reduce blocking between the two producers.
		type subResult struct {
			item overwatch.Item
			err  error
		}
		subCh := make(chan subResult, 64)
		go func() {
			defer close(subCh)
			defer close(eventsDone)
			for item, err := range sub.Events() {
				subCh <- subResult{item: item, err: err}
			}
		}()

		// Drain any pending live events from subCh before returning. Cancelling
		// pumpCtx first tears down the subscription (Watcher.Run does not), so
		// the relay goroutine finishes and subCh closes — without this the range
		// below would block forever on an open subscription.
		drainSub := func() {
			cancelPump()
			for range subCh {
				// discard
			}
		}

		// Run the scan, interleaving any queued live events between scan items.
		scanDone := false
		for it, err := range eng.Scan(egCtx, req) {
			// Flush any live events that arrived while we were waiting for
			// the next scan item.
			for {
				select {
				case sr, ok := <-subCh:
					if !ok {
						goto scanLoop
					}
					if sr.err != nil {
						if errors.Is(sr.err, context.Canceled) ||
							errors.Is(sr.err, context.DeadlineExceeded) {
							goto scanLoop
						}
						drainSub()
						return sr.err
					}
					if writeErr := subWriter.Write(sr.item); writeErr != nil {
						drainSub()
						return writeErr
					}
				default:
					goto scanLoop
				}
			}
		scanLoop:
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					drainSub()
					return nil
				}
				drainSub()
				return fmt.Errorf("scan: %w", err)
			}
			if writeErr := scanWriter.Write(it); writeErr != nil {
				drainSub()
				return writeErr
			}
			if it.Kind == scan.ItemKindDone {
				scanDone = true
				break
			}
		}
		_ = scanDone

		// Scan is complete. Cancel the pump so the fanotify goroutine stops.
		cancelPump()

		// Drain remaining live events until the subscription closes.
		for sr := range subCh {
			if sr.err != nil {
				if errors.Is(sr.err, context.Canceled) ||
					errors.Is(sr.err, context.DeadlineExceeded) {
					break
				}
				return sr.err
			}
			if writeErr := subWriter.Write(sr.item); writeErr != nil {
				return writeErr
			}
		}

		return scanWriter.Flush()
	})

	if err := eg.Wait(); err != nil {
		return mapWalkError(err)
	}
	return nil
}

// mapWalkError converts fanotify startup failures (EPERM / kernel-too-old) to
// a human-readable message that tells the user exactly what to do.
func mapWalkError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	// Both ErrPermission and ErrKernelTooOld contain the word "fanotify" and
	// typically wrap EPERM or ENOSYS. We check for the permission string
	// directly because the fanotify package is internal and we cannot import
	// its sentinel errors here without creating an import cycle.
	if contains(msg, "EPERM") || contains(msg, "operation not permitted") ||
		contains(msg, "CAP_SYS_ADMIN") || contains(msg, "cap_sys_admin") {
		return fmt.Errorf(
			"%w\n\nThe fanotify filesystem mark requires CAP_SYS_ADMIN. Options:\n"+
				"  • sudo overwatch walk <root>\n"+
				"  • sudo setcap cap_sys_admin+ep $(which overwatch)\n"+
				"  • overwatch walk --no-fanotify <root>  (unprivileged, racy scan only)",
			err,
		)
	}
	return err
}

// contains is strings.Contains without importing strings (avoids a dep just
// for this one call).
func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
