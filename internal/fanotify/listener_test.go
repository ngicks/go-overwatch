//go:build linux

package fanotify

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"
)

// TestEventsPollDeadlineDoesNotTerminate is a regression test for a bug where
// the Events read loop treated the periodic poll-deadline — set by
// setDeadlineForCtx when ctx has no deadline so the loop can re-check ctx — as
// a shutdown, killing the event stream after the first ~pollInterval of
// inactivity. Symptom: `overwatch watch` emitted the stream-start gap and then
// nothing once it had been idle longer than pollInterval, regardless of
// filesystem. An idle watcher must keep delivering events that arrive later.
//
// The Listener is backed by an os.Pipe so the test needs no fanotify fd / root:
// a pipe read end honours SetReadDeadline exactly like the real fd.
func TestEventsPollDeadlineDoesNotTerminate(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	l := &Listener{file: r}
	t.Cleanup(func() { _ = w.Close() })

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

	// Stay idle well past several poll intervals. Before the fix, Events would
	// have returned here and closed done.
	time.Sleep(3 * pollInterval)
	select {
	case <-done:
		t.Fatal("Events returned during idle period (poll-deadline misread as shutdown)")
	default:
	}

	// An event arriving after the idle period must still be delivered.
	if _, err := w.Write(buildEvent(fanCreate, 1, dfidNameRecord("late"))); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		if gotErr != nil {
			t.Fatalf("unexpected error from Events: %v", gotErr)
		}
		return len(got) >= 1
	}, "event written after idle was not delivered")

	mu.Lock()
	if got[0].Entry.Name != "late" {
		t.Errorf("delivered event name = %q, want %q", got[0].Entry.Name, "late")
	}
	mu.Unlock()

	// Cancelling ctx must still terminate the stream promptly.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after ctx cancel")
	}
}

// TestEventsCloseTerminates verifies Close() ends the stream even while idle
// (the closing flag must win over the poll-deadline continue path).
func TestEventsCloseTerminates(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	l := &Listener{file: r}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range l.Events(context.Background()) {
		}
	}()

	time.Sleep(2 * pollInterval) // let it enter the poll loop
	_ = l.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Events did not return after Close")
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if cond() {
			return
		}
		select {
		case <-deadline:
			t.Fatal(msg)
		case <-time.After(5 * time.Millisecond):
		}
	}
}
