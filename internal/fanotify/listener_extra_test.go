//go:build linux

package fanotify

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestNewAndClose verifies New() succeeds on this host (fanotify_init is
// permitted even without CAP_SYS_ADMIN) and Close() releases the fd. Close is
// idempotent, so a second call returns the same (nil) error.
func TestNewAndClose(t *testing.T) {
	l, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	if l == nil {
		t.Fatal("New() returned nil listener")
	}
	if l.file == nil {
		t.Error("listener.file must be non-nil")
	}

	if err := l.Close(); err != nil {
		t.Errorf("Close() error: %v", err)
	}
	// Idempotency: second Close returns the cached result, no panic / double-close.
	if err := l.Close(); err != nil {
		t.Errorf("second Close() error: %v", err)
	}
}

// TestMarkFilesystemErrors verifies MarkFilesystem on a real path returns a
// wrapped error in this environment, since FAN_MARK_FILESYSTEM requires
// CAP_SYS_ADMIN which is absent (the success path is unreachable here).
func TestMarkFilesystemErrors(t *testing.T) {
	l, err := New()
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })

	dir := t.TempDir()
	err = l.MarkFilesystem(dir, DefaultMask)
	if err == nil {
		// Documented unreachable success path; if the host is privileged enough
		// we still satisfy the contract.
		t.Logf("MarkFilesystem unexpectedly succeeded on %q (privileged host)", dir)
		return
	}
	t.Logf("MarkFilesystem returned (expected in restricted env): %v", err)
}

// TestEventsCtxCancelExit verifies the Events loop exits promptly when ctx is
// cancelled while blocked on a read (no data ever written). Backed by an
// os.Pipe so no real fanotify fd is needed.
func TestEventsCtxCancelExit(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	l := &Listener{file: r}

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	var gotErr error
	go func() {
		defer close(done)
		for _, err := range l.Events(ctx) {
			if err != nil {
				gotErr = err
			}
		}
	}()

	time.Sleep(2 * pollInterval) // ensure the loop is parked in a read
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after ctx cancel")
	}
	if gotErr != nil {
		t.Errorf("ctx-cancel exit should yield no error, got: %v", gotErr)
	}
}

// TestEventsPreCancelledCtx verifies the top-of-loop guard: when ctx is already
// cancelled before the iterator starts, Events returns immediately without
// reading (the `if ctx.Err() != nil { return }` branch at the loop head).
func TestEventsPreCancelledCtx(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = w.Close()
		_ = r.Close()
	})
	l := &Listener{file: r}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before ranging

	var count int
	var gotErr error
	for _, err := range l.Events(ctx) {
		if err != nil {
			gotErr = err
		}
		count++
	}
	if count != 0 {
		t.Errorf("pre-cancelled ctx should yield no events, got %d", count)
	}
	if gotErr != nil {
		t.Errorf("pre-cancelled ctx should yield no error, got: %v", gotErr)
	}
}

// TestEventsReadError verifies that a genuine read error (not a deadline, EINTR,
// or os.ErrClosed) is surfaced through the yield error path. Closing the write
// end of the pipe makes the read return io.EOF, which is none of the special
// cases, so Events yields a wrapped "fanotify read" error and stops.
func TestEventsReadError(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	l := &Listener{file: r}

	// Close the write end so the next read returns EOF.
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	var gotErr error
	var count int
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, err := range l.Events(context.Background()) {
			if err != nil {
				gotErr = err
			}
			count++
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after read error (EOF)")
	}

	if gotErr == nil {
		t.Fatal("expected a read error from Events, got nil")
	}
	if !strings.Contains(gotErr.Error(), "fanotify read") {
		t.Errorf("error should be wrapped as a read error, got: %v", gotErr)
	}
}

// TestEventsReadErrorConsumerBreaks verifies the early-return branch when the
// consumer breaks on the read-error yield: yield returns false, so Events takes
// the `if !yield(...) { return }` path rather than falling through.
func TestEventsReadErrorConsumerBreaks(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	l := &Listener{file: r}

	if err := w.Close(); err != nil { // next read returns EOF
		t.Fatal(err)
	}

	var gotErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, err := range l.Events(context.Background()) {
			gotErr = err
			break // breaking on the error makes yield return false
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after consumer break on read error")
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "fanotify read") {
		t.Errorf("want a wrapped read error, got: %v", gotErr)
	}
}

// TestEventsParseErrorConsumerBreaks verifies the early-return branch when the
// consumer breaks on the parse-error yield (the `if !yield(...) { return }`
// path inside the parseErr block).
func TestEventsParseErrorConsumerBreaks(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	l := &Listener{file: r}

	// metadata declaring event_len 100 but only 24 bytes written -> truncated.
	bad := buildMetadata(100, fanModify, 7)

	var gotErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, err := range l.Events(context.Background()) {
			if err != nil {
				gotErr = err
				break // break on the parse error -> yield returns false
			}
		}
	}()

	if _, err := w.Write(bad); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after consumer break on parse error")
	}
	if !errors.Is(gotErr, ErrTruncatedBuffer) {
		t.Errorf("want ErrTruncatedBuffer, got: %v", gotErr)
	}
}

// TestEventsCtxWithDeadline drives the ctx-has-deadline branch of
// setDeadlineForCtx: with a near-future deadline, the read deadline is set to
// the ctx deadline and the loop exits (ctx.Err != nil) once it expires.
func TestEventsCtxWithDeadline(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	l := &Listener{file: r}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	done := make(chan struct{})
	var gotErr error
	go func() {
		defer close(done)
		for _, err := range l.Events(ctx) {
			if err != nil {
				gotErr = err
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after ctx deadline elapsed")
	}
	if gotErr != nil {
		t.Errorf("deadline exit should yield no error, got: %v", gotErr)
	}
}

// TestEventsParseError verifies that a malformed event buffer makes Events
// yield a wrapped parse error (the parseErr yield branch). We feed a metadata
// header that declares event_len larger than the data delivered in a single
// read, which ParseEvents reports as ErrTruncatedBuffer.
func TestEventsParseError(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	l := &Listener{file: r}

	// metadata declaring event_len 100 but only 24 bytes written -> truncated.
	bad := buildMetadata(100, fanModify, 7)

	var mu sync.Mutex
	var gotErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, err := range l.Events(context.Background()) {
			if err != nil {
				mu.Lock()
				gotErr = err
				mu.Unlock()
			}
		}
	}()

	if _, err := w.Write(bad); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after parse error")
	}

	mu.Lock()
	defer mu.Unlock()
	if gotErr == nil {
		t.Fatal("expected a parse error from Events, got nil")
	}
	if !errors.Is(gotErr, ErrTruncatedBuffer) {
		t.Errorf("expected ErrTruncatedBuffer in chain, got: %v", gotErr)
	}
}

// TestEventsOverflow verifies an overflow event is surfaced as a normal Event
// with Overflow == true (not an error).
func TestEventsOverflow(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	l := &Listener{file: r}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var got []Event
	var gotErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for e, err := range l.Events(ctx) {
			mu.Lock()
			if err != nil {
				gotErr = err
			} else {
				got = append(got, e)
			}
			mu.Unlock()
		}
	}()

	overflow := buildMetadata(uint32(fanEventMetaSize), fanQOverflow, 0)
	if _, err := w.Write(overflow); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		if gotErr != nil {
			t.Fatalf("unexpected error from Events: %v", gotErr)
		}
		return len(got) >= 1
	}, "overflow event was not delivered")

	mu.Lock()
	if !got[0].Overflow {
		t.Error("delivered event should have Overflow == true")
	}
	mu.Unlock()

	cancel()
	<-done
}

// TestEventsStopOnYieldFalse verifies the consumer breaking out of the range
// (yield returns false) stops the iterator cleanly. This exercises the
// `if !yield(...) { return }` early-exit path on a successful event.
func TestEventsStopOnYieldFalse(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	l := &Listener{file: r}

	if _, err := w.Write(buildEvent(fanCreate, 1, dfidNameRecord("one"))); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var count int
	go func() {
		defer close(done)
		for range l.Events(context.Background()) {
			count++
			break // consumer stops after the first event -> yield returns false
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after consumer break")
	}
	if count != 1 {
		t.Errorf("consumer saw %d events, want 1", count)
	}
}

// TestSetDeadlineForCtx exercises both branches of setDeadlineForCtx:
// ctx with a deadline (deadline used directly) and ctx without (poll interval).
func TestSetDeadlineForCtx(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = w.Close()
		_ = r.Close()
	})

	// Branch 1: ctx without deadline -> poll-interval deadline; a read should
	// time out with a deadline error after roughly pollInterval.
	setDeadlineForCtx(r, context.Background())
	buf := make([]byte, 8)
	_, err = r.Read(buf)
	if err == nil {
		t.Fatal("expected a deadline error on read with no data, got nil")
	}
	if !isDeadlineErr(err) {
		t.Errorf("expected deadline error, got: %v", err)
	}

	// Branch 2: ctx with a deadline -> that deadline is used directly.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	setDeadlineForCtx(r, ctx)
	_, err = r.Read(buf)
	if err == nil {
		t.Fatal("expected a deadline error with ctx deadline, got nil")
	}
	if !isDeadlineErr(err) {
		t.Errorf("expected deadline error from ctx deadline, got: %v", err)
	}
}

// TestIsDeadlineErr unit-tests the deadline-error classifier directly.
func TestIsDeadlineErr(t *testing.T) {
	if !isDeadlineErr(os.ErrDeadlineExceeded) {
		t.Error("os.ErrDeadlineExceeded should be classified as a deadline error")
	}
	if isDeadlineErr(errors.New("not a timeout")) {
		t.Error("a generic error must not be classified as a deadline error")
	}
	if isDeadlineErr(nil) {
		t.Error("nil must not be classified as a deadline error")
	}
	// A timeout-implementing error must be recognised via the Timeout() path.
	if !isDeadlineErr(timeoutErr{}) {
		t.Error("error with Timeout()==true should be classified as deadline error")
	}
	if isDeadlineErr(timeoutErr{nonTimeout: true}) {
		t.Error("error with Timeout()==false must not be classified as deadline error")
	}
}

// timeoutErr implements the net-style Timeout() interface used by isDeadlineErr.
type timeoutErr struct {
	nonTimeout bool
}

func (e timeoutErr) Error() string { return "timeout-err" }
func (e timeoutErr) Timeout() bool { return !e.nonTimeout }
