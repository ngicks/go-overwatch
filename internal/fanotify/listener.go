//go:build linux

package fanotify

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Listener wraps a fanotify file descriptor and exposes an iterator-based
// event stream. It is safe for concurrent use after construction.
//
// Exactly one goroutine may call Events at a time; Close may be called
// concurrently from any goroutine.
type Listener struct {
	fd   int
	file *os.File // wraps fd for SetReadDeadline / non-blocking I/O

	closeOnce sync.Once
	closeErr  error

	// closing is set by Close before it trips the read deadline, so the Events
	// loop can tell a real shutdown apart from the periodic poll-deadline.
	closing atomic.Bool
}

// New creates a fanotify listener with the flags required for FID-mode
// filesystem-wide event reporting:
//
//	fanotify_init(FAN_CLASS_NOTIF | FAN_REPORT_DFID_NAME | FAN_CLOEXEC | FAN_NONBLOCK,
//	              O_RDONLY | O_LARGEFILE | O_CLOEXEC)
//
// The listener fd is non-blocking; context cancellation is handled via
// os.File.SetReadDeadline so Events unblocks promptly when ctx is done
// without requiring a background goroutine.
func New() (*Listener, error) {
	initFlags := uint(unix.FAN_CLASS_NOTIF | unix.FAN_REPORT_DFID_NAME |
		unix.FAN_CLOEXEC | unix.FAN_NONBLOCK)
	eventFlags := uint(unix.O_RDONLY | unix.O_LARGEFILE | unix.O_CLOEXEC)

	fd, err := unix.FanotifyInit(initFlags, eventFlags)
	if err != nil {
		return nil, fmt.Errorf("fanotify_init: %w", err)
	}

	// Wrap in os.File so we can use SetReadDeadline for ctx cancellation
	// without a separate goroutine or epoll.
	f := os.NewFile(uintptr(fd), "fanotify")
	if f == nil {
		_ = unix.Close(fd)
		return nil, errors.New("fanotify: os.NewFile returned nil")
	}

	return &Listener{fd: fd, file: f}, nil
}

// MarkFilesystem adds a filesystem-wide mark for the filesystem containing
// path. It uses FAN_MARK_ADD | FAN_MARK_FILESYSTEM with the provided mask.
//
// For the default recommended mask use [DefaultMask].
func (l *Listener) MarkFilesystem(path string, mask uint64) error {
	flags := uint(unix.FAN_MARK_ADD | unix.FAN_MARK_FILESYSTEM)
	err := unix.FanotifyMark(l.fd, flags, mask, unix.AT_FDCWD, path)
	if err != nil {
		return fmt.Errorf("fanotify_mark(FAN_MARK_FILESYSTEM, %q): %w", path, err)
	}
	return nil
}

// Close closes the fanotify fd. It is safe to call from any goroutine and
// idempotent (subsequent calls return the same error as the first).
func (l *Listener) Close() error {
	l.closeOnce.Do(func() {
		// Mark closing first so the Events loop treats the unblocked read as a
		// shutdown rather than a periodic poll-deadline.
		l.closing.Store(true)
		// Setting a past deadline causes any blocked read to unblock immediately
		// with ErrDeadlineExceeded, which Events interprets as a clean shutdown.
		_ = l.file.SetReadDeadline(time.Unix(0, 1))
		l.closeErr = l.file.Close()
	})
	return l.closeErr
}

// Events returns an iterator over parsed fanotify events. The iterator
// reads from the fanotify fd in a loop, yielding events as they arrive.
//
// The iterator stops when:
//   - ctx is cancelled (yields no error; ctx.Err() carries the reason).
//   - The listener is closed (yields no error).
//   - A fatal read error occurs (yields the error in the second value).
//
// FAN_Q_OVERFLOW is surfaced as a normal Event with Overflow == true; it is
// not treated as an error.
//
// Only one goroutine may range over Events at a time.
func (l *Listener) Events(ctx context.Context) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		buf := make([]byte, readBufSize)
		for {
			// Check cancellation before every read attempt.
			if ctx.Err() != nil {
				return
			}

			// Drive the read deadline from ctx so the Read below unblocks
			// promptly on cancellation without a separate goroutine.
			setDeadlineForCtx(l.file, ctx)

			n, err := l.file.Read(buf)
			if err != nil {
				if isDeadlineErr(err) {
					// A deadline fired. When ctx has no deadline this is just the
					// periodic poll-deadline (see setDeadlineForCtx) and we must
					// keep reading. Only a cancelled ctx or a Close() is a real
					// shutdown; otherwise loop back and read again.
					if ctx.Err() != nil || l.closing.Load() {
						return
					}
					continue
				}
				if errors.Is(err, syscall.EINTR) {
					continue
				}
				// For os.ErrClosed the listener was closed; treat as clean exit.
				if errors.Is(err, os.ErrClosed) {
					return
				}
				if !yield(Event{}, fmt.Errorf("fanotify read: %w", err)) {
					return
				}
				return
			}
			if n == 0 {
				continue
			}

			events, parseErr := ParseEvents(buf[:n])
			for _, e := range events {
				if !yield(e, nil) {
					return
				}
			}
			if parseErr != nil {
				if !yield(Event{}, fmt.Errorf("fanotify parse: %w", parseErr)) {
					return
				}
				return
			}
		}
	}
}

// readBufSize is the read buffer size for the fanotify fd.
// 16 × page = 65536 bytes; each event is ~24 + variable info records.
const readBufSize = 4096 * 16

// pollInterval is used when ctx has no deadline: we set a short read deadline
// so the loop can periodically re-check ctx.Err().
const pollInterval = 100 * time.Millisecond

// setDeadlineForCtx sets the read deadline on f based on ctx.
// If ctx has a deadline, that deadline is used directly.
// Otherwise a short timeout is set so the loop re-checks ctx.Err regularly.
func setDeadlineForCtx(f *os.File, ctx context.Context) {
	if dl, ok := ctx.Deadline(); ok {
		_ = f.SetReadDeadline(dl)
	} else {
		_ = f.SetReadDeadline(time.Now().Add(pollInterval))
	}
}

// isDeadlineErr reports whether err is a timeout/deadline-exceeded error.
func isDeadlineErr(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr interface{ Timeout() bool }
	return errors.As(err, &netErr) && netErr.Timeout()
}
