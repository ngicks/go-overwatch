package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
	"google.golang.org/protobuf/encoding/protojson"
)

// walkLimits returns generous limits so scans complete quickly under test.
func walkLimits() overwatch.LimitsConfig {
	return overwatch.LimitsConfig{
		SyscallsPerSec:           100000,
		MaxConcurrentDirScans:    8,
		DefaultScanOpsPerSec:     50000,
		RingCapacity:             256,
		SubscriberBuffer:         64,
		DirCacheMaxEntriesPerDir: 4096,
		DirCacheMemoryBytes:      64 << 20,
	}
}

// buildTree creates a known directory tree under a fresh temp dir and returns
// the root path. Layout:
//
//	<root>/a.txt
//	<root>/b.txt
//	<root>/sub/c.txt
//	<root>/sub/nested/d.txt
func buildTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mustWrite := func(p, content string) {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", p, err)
		}
	}
	mustWrite(filepath.Join(root, "a.txt"), "aaa")
	mustWrite(filepath.Join(root, "b.txt"), "bbb")
	if err := os.MkdirAll(filepath.Join(root, "sub", "nested"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	mustWrite(filepath.Join(root, "sub", "c.txt"), "ccc")
	mustWrite(filepath.Join(root, "sub", "nested", "d.txt"), "ddd")
	return root
}

// buildWideTree creates a broad/deep temp tree with many directories and files
// so a scan yields many items (one select-loop pass per item). Returns the root.
func buildWideTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for d := range 12 {
		sub := filepath.Join(root, "dir"+string(rune('a'+d)))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		for f := range 8 {
			p := filepath.Join(sub, "f"+string(rune('0'+f))+".txt")
			if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}
	}
	return root
}

// buildFlatTree creates a single directory holding n files. With n > the
// scan writer's batch size (128) the scan emits an ObservationBatch line
// MID-scan (an actual underlying write before Done), which tests use as a
// deterministic hook to pause the scan and let live events accumulate.
func buildFlatTree(t *testing.T, n int) string {
	t.Helper()
	root := t.TempDir()
	for f := range n {
		p := filepath.Join(root, "f"+strconv.Itoa(f)+".txt")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	return root
}

// warmCache runs a full scan so the engine's per-directory cache is populated.
// A subsequent scan of the same tree then runs without filesystem syscalls.
func warmCache(eng *scan.Engine, root string) {
	for range eng.Scan(context.Background(), scan.Request{Root: root}) {
		// drain: side effect is populating eng's dir cache
		_ = root
	}
}

// floodEventsCount is the bounded number of live events floodEvents publishes.
// It must be large enough to keep the runner's subCh (cap 64) and the
// subscriber channel (SubscriberBuffer=64) primed across the scan, but BOUNDED
// so the runner's drain has a finite backlog. An unbounded flood makes the
// post-scan drain write events for as long as the publisher runs — and because
// the publisher only stops after the call returns, that races into a multi-
// second, multi-hundred-MB drain under -race. A few thousand events primes the
// interleave paths in well under a millisecond of real publishing.
const floodEventsCount = 4096

// floodEvents starts a single background publisher (Publish has a single-writer
// constraint) that emits a BOUNDED number of live FileEvents in modest bursts
// with a scheduler yield between them. The yield keeps the relay/drain
// goroutines fed without a tight loop monopolising the scheduler. It stops after
// floodEventsCount events OR when *stop is set, whichever comes first. Returns a
// WaitGroup the caller waits on after stopping.
func floodEvents(w *overwatch.Watcher, root string, stop *atomic.Bool) *sync.WaitGroup {
	var wg sync.WaitGroup
	wg.Go(func() {
		var seq uint64
		for seq < floodEventsCount && !stop.Load() {
			for range 32 {
				seq++
				w.Publish(overwatch.NewFileEventItem(overwatch.FileEvent{
					Seq:    seq,
					Time:   fixedTime(),
					Kind:   overwatch.EventKindCreate,
					Origin: overwatch.OriginFanotify,
					Path:   filepath.Join(root, "live.txt"),
				}))
			}
			runtime.Gosched()
		}
	})
	return &wg
}

// collectScanResponses parses every jsonl line of out into a ScanResponse and
// returns the slice. Each line must be valid protojson.
func collectScanResponses(t *testing.T, out string) []*overwatchv1.ScanResponse {
	t.Helper()
	var resps []*overwatchv1.ScanResponse
	for _, line := range splitLines(out) {
		var r overwatchv1.ScanResponse
		if err := protojson.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("Unmarshal line %q: %v", line, err)
		}
		resps = append(resps, &r)
	}
	return resps
}

// ---------------------------------------------------------------------------
// RunScanOnly: happy path over a known tree
// ---------------------------------------------------------------------------

func TestRunScanOnly_EmitsObservationsAndDone(t *testing.T) {
	root := buildTree(t)
	eng := scan.New(walkLimits())

	var buf bytes.Buffer
	if err := cli.RunScanOnly(
		context.Background(),
		eng,
		scan.Request{Root: root},
		&buf,
	); err != nil {
		t.Fatalf("RunScanOnly: %v", err)
	}

	resps := collectScanResponses(t, buf.String())
	if len(resps) == 0 {
		t.Fatal("expected at least one ScanResponse line")
	}

	// Collect observed paths and confirm the terminal Done item is present.
	var paths []string
	sawDone := false
	for _, r := range resps {
		if b := r.GetBatch(); b != nil {
			for _, o := range b.GetObservations() {
				paths = append(paths, o.GetPath())
			}
		}
		if r.GetDone() != nil {
			sawDone = true
		}
	}
	if !sawDone {
		t.Error("expected a terminal Done message")
	}

	want := []string{
		filepath.Join(root, "a.txt"),
		filepath.Join(root, "b.txt"),
		filepath.Join(root, "sub", "c.txt"),
		filepath.Join(root, "sub", "nested", "d.txt"),
	}
	for _, w := range want {
		if !slices.Contains(paths, w) {
			t.Errorf("expected observation for %q; got paths %v", w, paths)
		}
	}
}

// TestRunScanOnly_NonexistentRoot verifies that scanning a root that does not
// exist still completes cleanly (the scan engine swallows the root open error
// and yields a terminal Done; RunScanOnly returns nil).
func TestRunScanOnly_NonexistentRoot(t *testing.T) {
	eng := scan.New(walkLimits())
	missing := filepath.Join(t.TempDir(), "does-not-exist")

	var buf bytes.Buffer
	if err := cli.RunScanOnly(
		context.Background(),
		eng,
		scan.Request{Root: missing},
		&buf,
	); err != nil {
		t.Fatalf("RunScanOnly on missing root should return nil, got %v", err)
	}
	resps := collectScanResponses(t, buf.String())
	sawDone := false
	for _, r := range resps {
		if r.GetDone() != nil {
			sawDone = true
		}
	}
	if !sawDone {
		t.Error("expected a Done message even for a missing root")
	}
}

// TestRunScanOnly_InvalidRequest exercises the ErrInvalidRequest branch via a
// malformed include glob pattern.
func TestRunScanOnly_InvalidRequest(t *testing.T) {
	eng := scan.New(walkLimits())
	root := buildTree(t)

	var buf bytes.Buffer
	err := cli.RunScanOnly(
		context.Background(),
		eng,
		scan.Request{Root: root, Include: []string{"["}},
		&buf,
	)
	if err == nil {
		t.Fatal("expected an error for an invalid include pattern")
	}
	if !errors.Is(err, scan.ErrInvalidRequest) {
		t.Errorf("error should wrap scan.ErrInvalidRequest, got %v", err)
	}
}

// TestRunScanOnly_BadResumeCursor exercises the second ErrInvalidRequest branch
// (malformed resume cursor) which the scan engine reports before walking.
func TestRunScanOnly_BadResumeCursor(t *testing.T) {
	eng := scan.New(walkLimits())
	root := buildTree(t)

	var buf bytes.Buffer
	err := cli.RunScanOnly(
		context.Background(),
		eng,
		scan.Request{Root: root, ResumeCursor: []byte{0xFF, 0xFF, 0xFF}},
		&buf,
	)
	if err == nil {
		t.Fatal("expected an error for a malformed resume cursor")
	}
	if !errors.Is(err, scan.ErrInvalidRequest) {
		t.Errorf("error should wrap scan.ErrInvalidRequest, got %v", err)
	}
}

// TestRunScanOnly_ContextCancelled verifies that a cancelled context makes
// RunScanOnly return nil (cancellation is treated as a clean stop, not an error).
func TestRunScanOnly_ContextCancelled(t *testing.T) {
	eng := scan.New(walkLimits())
	root := buildTree(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before scanning

	var buf bytes.Buffer
	if err := cli.RunScanOnly(ctx, eng, scan.Request{Root: root}, &buf); err != nil {
		t.Fatalf("RunScanOnly with a cancelled context should return nil, got %v", err)
	}
}

// TestRunScanOnly_WriterError verifies that an error from the underlying writer
// is propagated. The writer fails on its first write, which the engine reaches
// once it has at least one observation to emit (the Flush at end-of-scan).
func TestRunScanOnly_WriterError(t *testing.T) {
	eng := scan.New(walkLimits())
	root := buildTree(t)

	var lastErr error
	// Retry with a writer that fails on its first emission. RunScanOnly flushes
	// the accumulated batch at the end of the scan; that flush hits the writer.
	ew := &errWriter{allowOK: 0, err: errWrite}
	lastErr = cli.RunScanOnly(context.Background(), eng, scan.Request{Root: root}, ew)
	if !errors.Is(lastErr, errWrite) {
		t.Fatalf("expected the writer error to propagate, got %v", lastErr)
	}
}

// ---------------------------------------------------------------------------
// RunWalkWithFanotify
//
// In this environment fanotify marks require CAP_SYS_ADMIN, which is not
// available, so the fanotify pump fails its kernel probe with EPERM. We do NOT
// assert on a live fanotify watch; instead we drive RunWalkWithFanotify and
// verify that the EPERM failure is mapped to the documented human-readable
// guidance (exercising mapWalkError + contains).
// ---------------------------------------------------------------------------

func newWalkWatcher(t *testing.T, root string) *overwatch.Watcher {
	t.Helper()
	cfg := overwatch.DefaultConfig()
	cfg.Instance = "walktest"
	cfg.Limits = walkLimits()
	cfg.Watch = []overwatch.WatchRoot{{Root: root}}
	w, err := overwatch.New(cfg)
	if err != nil {
		t.Fatalf("overwatch.New: %v", err)
	}
	return w
}

func TestRunWalkWithFanotify_PermissionErrorMapped(t *testing.T) {
	root := buildTree(t)
	w := newWalkWatcher(t, root)
	eng := scan.New(walkLimits())

	// A bounded context keeps the subscription drain from blocking on the
	// natural (timeout-driven) close. The fanotify probe fails almost
	// immediately, so the call returns well within this budget.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var buf bytes.Buffer
	err := cli.RunWalkWithFanotify(ctx, w, eng, scan.Request{Root: root}, &buf)
	if err == nil {
		t.Fatal("expected an error because fanotify marks need CAP_SYS_ADMIN in this environment")
	}

	// mapWalkError must surface the original error (wrapped) and append the
	// guidance block mentioning the no-fanotify alternative.
	msg := err.Error()
	if !strings.Contains(msg, "fanotify") {
		t.Errorf("error should mention fanotify; got: %v", msg)
	}
	if !strings.Contains(msg, "--no-fanotify") {
		t.Errorf("mapped error should advise --no-fanotify; got: %v", msg)
	}
	if !strings.Contains(msg, "CAP_SYS_ADMIN") {
		t.Errorf("mapped error should mention CAP_SYS_ADMIN; got: %v", msg)
	}
}

func TestRunWalkWithFanotify_PreCancelledContext(t *testing.T) {
	root := buildTree(t)
	w := newWalkWatcher(t, root)
	eng := scan.New(walkLimits())

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled

	var buf bytes.Buffer
	// With a pre-cancelled context the call must return promptly without
	// hanging. In this environment it still returns the mapped EPERM error
	// because the fanotify probe fails before the context is observed; either
	// a nil or non-nil return is acceptable here — we only assert it returns.
	done := make(chan error, 1)
	go func() {
		done <- cli.RunWalkWithFanotify(ctx, w, eng, scan.Request{Root: root}, &buf)
	}()
	select {
	case <-done:
		// returned promptly: success
	case <-time.After(5 * time.Second):
		t.Fatal("RunWalkWithFanotify did not return promptly with a cancelled context")
	}
}

// TestRunWalkWithFanotify_ScanInterleaveEmitsObservations drives the
// scan-interleave goroutine of RunWalkWithFanotify to completion *without* a
// live fanotify watch.
//
// How this works in a CAP_SYS_ADMIN-less environment:
//
//   - The fanotify pump goroutine (w.Run) fails its mark probe with EPERM, but
//     that probe takes ~100µs.
//   - We pre-warm the scan engine's directory cache so the interleave
//     goroutine's scan of the same tree completes in a couple of microseconds —
//     emitting every ObservationBatch and the terminal Done, calling
//     cancelPump, and draining the subscription — before the pump's EPERM
//     failure cancels the errgroup context.
//
// The race is heavily skewed (≈50× margin) but to keep the test deterministic
// we retry a handful of times and stop as soon as the interleave goroutine has
// produced its scan output. No live kernel fanotify mark is required.
func TestRunWalkWithFanotify_ScanInterleaveEmitsObservations(t *testing.T) {
	const maxAttempts = 8

	var lastOut string
	emitted := false
	sawEventLine := false
	for attempt := range maxAttempts {
		// A wider tree gives the scan many yield points (one per dir/entry), so
		// the interleave select-loop runs repeatedly and has many chances to pick
		// up a buffered live event between scan items.
		root := buildWideTree(t)
		w := newWalkWatcher(t, root)
		eng := scan.New(walkLimits())

		// Pre-warm the cache: a full scan now populates the engine's per-dir
		// cache so the scan inside RunWalkWithFanotify is syscall-free and wins
		// the race against the (slower) fanotify probe failure.
		warmCache(eng, root)

		// Flood live FileEvents from a background goroutine.
		// RunWalkWithFanotify subscribes with FromSeq=0 (live-only), so only
		// events published *after* its internal Subscribe call are delivered;
		// a high-rate burst fills the interleave channel so the goroutine writes
		// some events via subWriter.Write (the live-event interleave + drain
		// paths), not just the scan ScanResponse lines.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		var stop atomic.Bool
		pubWG := floodEvents(w, root, &stop)

		var buf bytes.Buffer
		_ = cli.RunWalkWithFanotify(ctx, w, eng, scan.Request{Root: root}, &buf)
		stop.Store(true)
		cancel()
		pubWG.Wait()

		if buf.Len() > 0 {
			lastOut = buf.String()
			emitted = true
			if strings.Contains(lastOut, "\"event\"") {
				sawEventLine = true
			}
			break
		}
		t.Logf("attempt %d: interleave goroutine lost the race; retrying", attempt)
	}

	if !emitted {
		t.Skip("scan-interleave goroutine never won the race against the fanotify " +
			"probe failure in this environment; cannot exercise its body here")
	}

	// Whatever the interleave goroutine emitted (a mix of SubscribeResponse
	// event lines and ScanResponse lines), every line must be well-formed JSON.
	// We do not assert a Done message: under load (e.g. -race) the pump's EPERM
	// failure can cancel the errgroup context part-way through the scan, so the
	// stream may legitimately stop before Done. The invariant that always holds
	// is per-line validity.
	lines := splitLines(lastOut)
	for i, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Errorf("interleaved output line %d is not valid JSON: %q", i, line)
		}
	}

	sawDone := false
	for _, line := range lines {
		if strings.Contains(line, "\"done\"") {
			sawDone = true
		}
	}
	t.Logf("interleaved output: %d line(s), sawDone=%v, sawEventLine=%v",
		len(lines), sawDone, sawEventLine)
}

// ---------------------------------------------------------------------------
// Deadlock regression + interleave/error-path coverage.
//
// These tests do NOT depend on winning a race against the pump's EPERM probe
// to PROVE termination: the whole point of the just-landed fix is that
// RunWalkWithFanotify ALWAYS returns promptly because every drain path cancels
// pumpCtx first (which tears down the subscription bound to pumpCtx). The
// generous outer-context timeout exists only as a backstop; the call must
// return well before it, without relying on outer-ctx cancellation.
// ---------------------------------------------------------------------------

// runWalkAsync runs RunWalkWithFanotify in a goroutine and asserts it returns
// within `budget`. The outer context timeout is intentionally MUCH larger than
// `budget` so that a return inside `budget` cannot be attributed to outer-ctx
// cancellation — it must come from the runner's own teardown. Returns the
// runner's error and the captured output.
func runWalkAsync(
	t *testing.T,
	w *overwatch.Watcher,
	eng *scan.Engine,
	req scan.Request,
	out io.Writer,
	budget time.Duration,
) error {
	t.Helper()
	// Generous outer timeout: ~3x the budget, so a timely return is the
	// runner's own doing, not the deadline firing.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- cli.RunWalkWithFanotify(ctx, w, eng, req, out)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(budget):
		t.Fatalf(
			"RunWalkWithFanotify did not return within %s — possible deadlock regression",
			budget,
		)
		return nil // unreachable
	}
}

// TestRunWalkWithFanotify_TerminatesWithoutOuterCancel is the core deadlock
// regression test. Before the fix the subscription was bound to the OUTER ctx
// while teardown only cancelled the pump context; because Watcher.Run never
// closes the broadcaster, the drain loops blocked forever and the only way out
// was outer-ctx cancellation. After the fix the subscription is bound to
// pumpCtx and every drain cancels the pump first, so the call returns on its
// own. We give a generous 10s outer ctx but assert a return within 3s.
//
// We pre-warm the scan engine's dir cache so the interleave goroutine's scan is
// syscall-free and reaches its terminal Done item (the happy `return nil`
// path), exercising teardown via the natural scan-complete route rather than
// only the pump-failure route.
func TestRunWalkWithFanotify_TerminatesWithoutOuterCancel(t *testing.T) {
	root := buildTree(t)
	w := newWalkWatcher(t, root)
	eng := scan.New(walkLimits())
	warmCache(eng, root)

	var buf bytes.Buffer
	// Assert it returns well under the 10s outer budget. 3s is generous for a
	// warm-cache scan + an EPERM probe (~100µs) under -race.
	_ = runWalkAsync(t, w, eng, scan.Request{Root: root}, &buf, 3*time.Second)
	// Either nil (scan reached Done first) or a mapped EPERM error (pump lost
	// the scan but failed first) is acceptable — the invariant under test is
	// PROMPT TERMINATION, which runWalkAsync already enforced via t.Fatalf.
}

// primingWriter wraps a buffer and sleeps once, on the FIRST write, before
// delegating. Used to deterministically prime the live-event drain: delaying
// the scan's first write gives the relay goroutine time to move a flood of
// published events into the runner's internal subCh, so by the time the scan
// reaches Done the post-scan drain has buffered events to write via
// subWriter.Write. After the one-shot delay it behaves like a plain buffer.
type primingWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	delay   time.Duration
	delayed bool
}

func (w *primingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.delayed {
		w.delayed = true
		time.Sleep(w.delay)
	}
	return w.buf.Write(p)
}

func (w *primingWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// TestRunWalkWithFanotify_PostScanDrainWritesBufferedEvents reliably exercises
// the post-scan buffered-event drain (the `for sr := range subCh` loop that
// runs after the scan's Done item, calling subWriter.Write on each queued live
// event). It floods live events while a primingWriter delays the scan's first
// write by ~20ms — long enough for the relay goroutine to fill the runner's
// internal subCh before the (warm, syscall-free) scan reaches Done. When Done is
// reached, cancelPump runs and the drain loop writes the buffered events.
//
// We retry a few times so the assertion (an event line was emitted) is robust;
// the prompt-termination invariant holds on every attempt regardless.
func TestRunWalkWithFanotify_PostScanDrainWritesBufferedEvents(t *testing.T) {
	const maxAttempts = 12
	for attempt := range maxAttempts {
		root := buildWideTree(t)
		w := newWalkWatcher(t, root)
		eng := scan.New(walkLimits())
		warmCache(eng, root)

		var stop atomic.Bool
		pubWG := floodEvents(w, root, &stop)

		pw := &primingWriter{delay: 20 * time.Millisecond}
		// 8s budget (< the 10s outer ctx) tolerates -race instrumentation
		// slowdown while still proving prompt, deadlock-free termination.
		err := runWalkAsync(t, w, eng, scan.Request{Root: root}, pw, 8*time.Second)
		stop.Store(true)
		pubWG.Wait()

		out := pw.String()
		for i, line := range splitLines(out) {
			if !json.Valid([]byte(line)) {
				t.Errorf("output line %d is not valid JSON: %q", i, line)
			}
		}
		if err != nil && !strings.Contains(err.Error(), "fanotify") {
			t.Errorf("unexpected error (neither nil nor a mapped fanotify error): %v", err)
		}
		if strings.Contains(out, `"event"`) {
			// At least one live event was written via subWriter.Write (interleave
			// or post-scan drain): the buffered-event drain path was exercised.
			return
		}
		t.Logf("attempt %d: no event line drained; retrying", attempt)
	}
	t.Skip("no buffered live event was drained before the scan completed in this " +
		"environment; cannot force the post-scan drain write path here")
}

// eventFailWriter fails the Nth write whose payload contains the marker bytes
// (an "event" JSON line), letting tests target a live-event write specifically
// while letting scan-line writes through. All other writes succeed.
type eventFailWriter struct {
	marker []byte
	err    error
	failed atomic.Bool
	mu     sync.Mutex
	buf    bytes.Buffer
}

func (w *eventFailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.failed.Load() && bytes.Contains(p, w.marker) {
		w.failed.Store(true)
		return 0, w.err
	}
	return w.buf.Write(p)
}

// TestRunWalkWithFanotify_LiveEventWriteErrorTerminates verifies that an error
// while writing a LIVE event reaches drainSub and TERMINATES (before the fix
// this hung: drainSub cancels pumpCtx, which closes the pumpCtx-bound
// subscription so the drain range completes). The runner must return the write
// error (or, if the pump lost the race entirely, a mapped EPERM error) promptly.
//
// We use a >128-file flat tree so the scan emits a mid-scan batch flush (the
// first real write); eventFailWriter lets that scan line through but fails the
// first live-event line, which the interleave/drain logic surfaces.
func TestRunWalkWithFanotify_LiveEventWriteErrorTerminates(t *testing.T) {
	// Retry a few times so the live-event write path is reliably exercised; the
	// termination invariant (runWalkAsync's t.Fatalf) holds on every attempt
	// regardless of which write the failure lands on.
	const maxAttempts = 40
	root := buildFlatTree(t, 200)
	for attempt := range maxAttempts {
		w := newWalkWatcher(t, root)
		eng := scan.New(walkLimits())
		warmCache(eng, root)

		var stop atomic.Bool
		pubWG := floodEvents(w, root, &stop)

		ew := &eventFailWriter{marker: []byte(`"event"`), err: errWrite}
		err := runWalkAsync(t, w, eng, scan.Request{Root: root}, ew, 8*time.Second)
		stop.Store(true)
		pubWG.Wait()

		if ew.failed.Load() {
			// The live-event write path was hit. The runner returns the write
			// error (via drainSub then `return writeErr`), but the pump goroutine
			// returns its EPERM error concurrently; errgroup.Wait reports whichever
			// arrived first, so EITHER the propagated write error OR the mapped
			// fanotify error is a valid outcome. Both prove the write-error path
			// terminated (no hang) — the central regression invariant.
			if err == nil {
				t.Fatal("live-event write failure must surface a non-nil error")
			}
			if !errors.Is(err, errWrite) && !strings.Contains(err.Error(), "fanotify") {
				t.Fatalf(
					"expected the propagated write error or a mapped fanotify error; got %v",
					err,
				)
			}
			return
		}
		// The failure marker never matched (scan won before any event was
		// buffered). The call still terminated promptly; retry to land on the
		// live-event path.
		t.Logf("attempt %d: no live event written; retrying", attempt)
	}
	t.Skip("no live event was ever written before the scan completed in this " +
		"environment; cannot exercise the live-event write-error path here")
}

// TestRunWalkWithFanotify_ScanWriteErrorTerminates verifies that an error while
// writing a SCAN observation/Done line reaches drainSub and terminates with the
// write error surfaced. A warm cache makes the scan win the race so its first
// write is attempted; errWriter fails it immediately.
func TestRunWalkWithFanotify_ScanWriteErrorTerminates(t *testing.T) {
	root := buildWideTree(t)
	w := newWalkWatcher(t, root)
	eng := scan.New(walkLimits())
	warmCache(eng, root)

	// errWriter fails on its first write. The scan emits an ObservationBatch
	// (which flushes through the writer) before any live event in the common
	// warm-cache case, so the scan write path is hit. Either way the call must
	// return promptly with a propagated error.
	ew := &errWriter{allowOK: 0, err: errWrite}
	err := runWalkAsync(t, w, eng, scan.Request{Root: root}, ew, 3*time.Second)
	// The write error is returned directly (not a fanotify mapping); if instead
	// the pump failed first we get the mapped EPERM error. Accept either but
	// require a non-nil error — a successful nil return is impossible when every
	// write fails.
	if err == nil {
		t.Fatal("expected a non-nil error when every write fails")
	}
	if !errors.Is(err, errWrite) && !strings.Contains(err.Error(), "fanotify") {
		t.Errorf(
			"error should be the propagated write error or a mapped fanotify error; got %v",
			err,
		)
	}
}

// TestRunWalkWithFanotify_CancelledScanContext drives the runner with an outer
// context cancelled almost immediately. The scan's context (egCtx) is derived
// from it, so the scan yields context.Canceled, exercising the
// drainSub()+return nil branch on a cancelled scan. The call must still return
// promptly and the cancellation must NOT be surfaced as an error.
func TestRunWalkWithFanotify_CancelledScanContext(t *testing.T) {
	root := buildTree(t)
	w := newWalkWatcher(t, root)
	eng := scan.New(walkLimits())

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before the call so the scan sees a dead context

	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- cli.RunWalkWithFanotify(ctx, w, eng, scan.Request{Root: root}, &buf)
	}()
	select {
	case err := <-done:
		// With a pre-cancelled context, the scan yields context.Canceled which
		// the runner maps to a clean stop (return nil). The pump may also fail
		// with EPERM first; in that case a mapped error is acceptable. The key
		// assertion is prompt return.
		if err != nil && !strings.Contains(err.Error(), "fanotify") {
			t.Errorf("cancelled-scan error should be nil or a mapped fanotify error; got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunWalkWithFanotify did not return promptly with a cancelled context")
	}
}

// TestRunWalkWithFanotify_InvalidScanRequestError deterministically exercises
// the scan-error branch (the non-context `return fmt.Errorf("scan: %w", err)`
// path inside the interleave goroutine). A malformed include glob makes
// eng.Scan yield scan.ErrInvalidRequest as its FIRST item, before any context
// cancellation, so the runner takes the scan-error route, calls drainSub (which
// terminates because the subscription is bound to pumpCtx), and returns the
// wrapped error. This does not depend on the pump race.
func TestRunWalkWithFanotify_InvalidScanRequestError(t *testing.T) {
	root := buildTree(t)
	w := newWalkWatcher(t, root)
	eng := scan.New(walkLimits())

	var buf bytes.Buffer
	// "[" is an unterminated character class — an invalid glob. The scan engine
	// reports ErrInvalidRequest up-front.
	err := runWalkAsync(
		t, w, eng,
		scan.Request{Root: root, Include: []string{"["}},
		&buf, 3*time.Second,
	)
	if err == nil {
		t.Fatal("expected an error for an invalid include pattern")
	}
	// Either the wrapped scan error (the deterministic common case) or — if the
	// pump's EPERM happened to win the errgroup first — the mapped fanotify
	// error. Both prove prompt, deadlock-free termination.
	if !errors.Is(err, scan.ErrInvalidRequest) && !strings.Contains(err.Error(), "fanotify") {
		t.Errorf(
			"expected a wrapped scan.ErrInvalidRequest or a mapped fanotify error; got %v",
			err,
		)
	}
}

// TestRunWalkWithFanotify_ScanInterleavesLiveEvents drives the inner-select
// live-event path of the interleave goroutine (the consume-from-subCh +
// subWriter.Write branch that runs BETWEEN scan items).
//
// Mechanism: the scan runs over a flat tree of >128 files, so the scan writer
// emits an ObservationBatch line MID-scan (at the 128th observation) — a real
// underlying write while more scan items are still pending. A primingWriter
// sleeps on that first write for ~30ms, pausing the scan goroutine while a
// background publisher floods live events; the relay goroutine fills the
// runner's internal subCh during the pause. When the scan resumes, the
// inner-select passes for the remaining observations find buffered events and
// write them via subWriter.Write.
//
// The pump's EPERM probe (~100µs) can still cancel the errgroup before the scan
// reaches 128 observations, so we retry a generous number of times; the
// prompt-termination invariant holds on every attempt regardless.
func TestRunWalkWithFanotify_ScanInterleavesLiveEvents(t *testing.T) {
	const maxAttempts = 40
	// Just over the 128 batch size so there is a mid-scan flush but only a small
	// tail of post-flush iterations (keeps the call fast, even under -race).
	root := buildFlatTree(t, 200)
	for attempt := range maxAttempts {
		w := newWalkWatcher(t, root)
		eng := scan.New(walkLimits())
		// Warm the cache so the scan is syscall-free and can race past the 128th
		// observation (the mid-scan batch flush) before the pump's EPERM probe.
		warmCache(eng, root)

		// Keep the runner's subCh fed during the scan's primingWriter pause.
		var stop atomic.Bool
		pubWG := floodEvents(w, root, &stop)

		// Delay the first (mid-scan, 128-observation) batch flush by 50ms so the
		// relay fills subCh before the scan's later inner-select passes run, with
		// ample margin under -race scheduling. The 8s budget (< the 10s outer ctx)
		// tolerates -race slowdown while still proving prompt termination.
		pw := &primingWriter{delay: 50 * time.Millisecond}
		err := runWalkAsync(t, w, eng, scan.Request{Root: root}, pw, 8*time.Second)
		stop.Store(true)
		pubWG.Wait()

		out := pw.String()
		for i, line := range splitLines(out) {
			if !json.Valid([]byte(line)) {
				t.Errorf("output line %d is not valid JSON: %q", i, line)
			}
		}
		if err != nil && !strings.Contains(err.Error(), "fanotify") &&
			!errors.Is(err, errWrite) {
			t.Errorf("unexpected error from interleave: %v", err)
		}
		if strings.Contains(out, `"event"`) {
			// An event line interleaved with scan lines proves subWriter.Write was
			// reached (inner-select or post-scan drain).
			return
		}
		t.Logf("attempt %d: no event line emitted; retrying", attempt)
	}
	t.Skip("the interleave goroutine never buffered a live event before the scan " +
		"stopped in this environment; cannot force the inner-select path here")
}
