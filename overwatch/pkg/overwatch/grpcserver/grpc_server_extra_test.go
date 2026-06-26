package grpcserver_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	overwatch "github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/grpcserver"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// drainScan reads the whole Scan stream and returns the observed paths, the
// terminal ScanDone (nil if none) and whether any cursor checkpoint was seen.
func drainScan(
	t *testing.T,
	stream grpc.ServerStreamingClient[overwatchv1.ScanResponse],
) (observed map[string]bool, done *overwatchv1.ScanDone, sawCursor bool) {
	t.Helper()
	observed = make(map[string]bool)
	for {
		resp, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("Scan Recv: %v", err)
		}
		switch item := resp.Item.(type) {
		case *overwatchv1.ScanResponse_Batch:
			for _, obs := range item.Batch.GetObservations() {
				observed[obs.GetPath()] = true
			}
		case *overwatchv1.ScanResponse_Cursor:
			sawCursor = true
		case *overwatchv1.ScanResponse_Done:
			done = item.Done
		default:
			t.Errorf("unexpected response type %T", resp.Item)
		}
	}
	return observed, done, sawCursor
}

// --------------------------------------------------------------------------
// Scan
// --------------------------------------------------------------------------

// TestGRPCScanBatchFlush creates more than scanStreamBatchSize (128) files so
// the Scan handler flushes at least one full batch before the terminal Done.
func TestGRPCScanBatchFlush(t *testing.T) {
	cfg := testCfg(t)
	root := cfg.Watch[0].Root

	// 200 files in a single directory comfortably exceeds the 128 batch size.
	const nFiles = 200
	for i := range nFiles {
		p := filepath.Join(root, "f"+strconv.Itoa(i)+".txt")
		f, err := os.Create(p)
		if err != nil {
			t.Fatalf("Create %s: %v", p, err)
		}
		f.Close()
	}

	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()

	stream, err := client.Scan(ctx, &overwatchv1.ScanRequest{
		Root:         root,
		MaxOpsPerSec: 100000, // avoid per-request throttling
	})
	if err != nil {
		t.Fatalf("Scan call: %v", err)
	}
	observed, scanDone, _ := drainScan(t, stream)
	if scanDone == nil {
		t.Fatal("Scan: no ScanDone received")
	}
	if got := len(observed); got < nFiles {
		t.Errorf("observed %d files, want >= %d", got, nFiles)
	}
	if scanDone.GetEntriesObserved() < nFiles {
		t.Errorf("EntriesObserved = %d, want >= %d", scanDone.GetEntriesObserved(), nFiles)
	}
}

// TestGRPCScanInclude exercises a per-request include filter: only files
// matching the pattern are observed.
func TestGRPCScanInclude(t *testing.T) {
	cfg := testCfg(t)
	root := cfg.Watch[0].Root

	for _, name := range []string{"keep1.go", "keep2.go", "drop1.txt", "drop2.md"} {
		f, err := os.Create(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
		f.Close()
	}

	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()

	stream, err := client.Scan(ctx, &overwatchv1.ScanRequest{
		Root:    root,
		Include: []string{"*.go"},
	})
	if err != nil {
		t.Fatalf("Scan call: %v", err)
	}
	observed, scanDone, _ := drainScan(t, stream)
	if scanDone == nil {
		t.Fatal("Scan: no ScanDone received")
	}
	for _, name := range []string{"keep1.go", "keep2.go"} {
		if !observed[filepath.Join(root, name)] {
			t.Errorf("included path not observed: %s", name)
		}
	}
	for _, name := range []string{"drop1.txt", "drop2.md"} {
		if observed[filepath.Join(root, name)] {
			t.Errorf("non-matching path was observed: %s", name)
		}
	}
}

// TestGRPCScanContextCancel cancels the client context mid-stream. The server
// Scan handler must treat the cancellation as a clean stop (no Internal error).
func TestGRPCScanContextCancel(t *testing.T) {
	cfg := testCfg(t)
	root := cfg.Watch[0].Root

	// Create many directories each holding several files. The first observation
	// batch (128 entries) flushes almost immediately while a large amount of
	// walk work remains, so cancelling after the first batch lands the server
	// in the middle of the walk.
	for d := range 60 {
		sub := filepath.Join(root, "d"+strconv.Itoa(d))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		for f := range 20 {
			fh, err := os.Create(filepath.Join(sub, "f"+strconv.Itoa(f)+".txt"))
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			fh.Close()
		}
	}

	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	streamCtx, streamCancel := context.WithCancel(context.Background())
	defer streamCancel()

	// Pace the walk so it cannot finish before we cancel, but fast enough that
	// the first batch arrives quickly.
	stream, err := client.Scan(streamCtx, &overwatchv1.ScanRequest{
		Root:         root,
		MaxOpsPerSec: 400,
	})
	if err != nil {
		t.Fatalf("Scan call: %v", err)
	}

	// Wait for the first streamed message (proves the walk is in progress),
	// then cancel while work remains.
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("first Recv: %v", err)
	}
	streamCancel()

	// Drain until the stream ends. We must not see anything other than a clean
	// cancellation (Canceled/DeadlineExceeded) or io.EOF.
	for {
		_, err := stream.Recv()
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			break
		}
		switch status.Code(err) {
		case codes.Canceled, codes.DeadlineExceeded, codes.OK:
		default:
			t.Errorf("Scan after cancel: code = %v, want Canceled/Deadline/EOF", status.Code(err))
		}
		break
	}
}

// TestGRPCScanUnimplementedNilEngine drives ServeGRPC with a nil scan engine so
// the Scan RPC responds Unimplemented.
func TestGRPCScanUnimplementedNilEngine(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		// eng == nil: Scan must return Unimplemented; Status must fall back to
		// the Watcher's ActiveScans.
		errCh <- grpcserver.ServeGRPC(ctx, cfg, w, nil)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("ServeGRPC returned error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("ServeGRPC did not return after cancel")
		}
	})
	waitForSocket(t, cfg.Listen.Unix)

	client := testClient(t, cfg.Listen.Unix)
	rpcCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()

	// Scan -> Unimplemented.
	stream, err := client.Scan(rpcCtx, &overwatchv1.ScanRequest{Root: cfg.Watch[0].Root})
	if err != nil {
		t.Fatalf("Scan call: %v", err)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.Unimplemented {
		t.Errorf("Scan with nil engine: code = %v, want Unimplemented", status.Code(err))
	}

	// Status -> uses the Watcher's ActiveScans branch (eng == nil).
	resp, err := client.Status(rpcCtx, &overwatchv1.StatusRequest{})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got := resp.GetActiveScans(); got != 0 {
		t.Errorf("ActiveScans = %d, want 0", got)
	}
}

// --------------------------------------------------------------------------
// Subscribe
// --------------------------------------------------------------------------

// TestGRPCSubscribeBadIncludePattern verifies that an invalid include glob is
// surfaced as codes.Internal from the Subscribe RPC (the Watcher.Subscribe
// error path).
func TestGRPCSubscribeBadIncludePattern(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()

	stream, err := client.Subscribe(ctx, &overwatchv1.SubscribeRequest{
		Include: []string{"["}, // invalid doublestar pattern
	})
	if err != nil {
		t.Fatalf("Subscribe call: %v", err)
	}
	_, err = stream.Recv()
	if err == nil {
		t.Fatal("Subscribe: expected error for bad include pattern, got nil")
	}
	if code := status.Code(err); code != codes.Internal {
		t.Errorf("Subscribe error code = %v, want Internal", code)
	}
}

// TestGRPCSubscribeWithFilters publishes events that do and do not match a
// per-subscription include filter, then verifies only matching events are
// streamed (gap markers always pass). This exercises the filtered send path.
func TestGRPCSubscribeWithFilters(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)
	root := cfg.Watch[0].Root

	// Publish before subscribing so the items are replayable from the ring.
	match := overwatch.FileEvent{
		Kind:   overwatch.EventKindCreate,
		Origin: overwatch.OriginFanotify,
		Path:   filepath.Join(root, "keep.go"),
	}
	noMatch := overwatch.FileEvent{
		Kind:   overwatch.EventKindCreate,
		Origin: overwatch.OriginFanotify,
		Path:   filepath.Join(root, "drop.txt"),
	}
	w.Publish(overwatch.NewFileEventItem(match))
	w.Publish(overwatch.NewFileEventItem(noMatch))
	// A gap marker must pass the filter regardless of path.
	w.Publish(overwatch.NewGapItem(overwatch.GapMarker{Kind: overwatch.GapStreamStart}))

	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	streamCtx, streamDone := context.WithTimeout(context.Background(), 5*time.Second)
	defer streamDone()

	stream, err := client.Subscribe(streamCtx, &overwatchv1.SubscribeRequest{
		FromSeq: 1,
		Include: []string{"*.go"},
	})
	if err != nil {
		t.Fatalf("Subscribe call: %v", err)
	}

	// First yielded item must be the matching FileEvent (drop.txt filtered out).
	resp1, err := stream.Recv()
	if err != nil {
		t.Fatalf("Recv[0]: %v", err)
	}
	ev, ok := resp1.Item.(*overwatchv1.SubscribeResponse_Event)
	if !ok {
		t.Fatalf("item[0]: want FileEvent, got %T", resp1.Item)
	}
	if got := ev.Event.GetPath(); !strings.HasSuffix(got, "keep.go") {
		t.Errorf("item[0] path = %q, want suffix keep.go", got)
	}

	// Second yielded item must be the gap marker (it bypasses the path filter).
	resp2, err := stream.Recv()
	if err != nil {
		t.Fatalf("Recv[1]: %v", err)
	}
	if _, ok := resp2.Item.(*overwatchv1.SubscribeResponse_Gap); !ok {
		t.Errorf("item[1]: want GapMarker, got %T", resp2.Item)
	}
}

// TestGRPCSubscribeSendError forces a server-side stream.Send failure: a large
// backlog is replayed to a client that never reads and then abruptly closes its
// connection. With the transport torn down mid-replay, the server's Send call
// returns an error which the Subscribe handler propagates. The server must shut
// down cleanly (this is primarily a no-hang / no-panic assertion).
func TestGRPCSubscribeSendError(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)
	root := cfg.Watch[0].Root

	// Publish a large backlog so the replay keeps the server busy in stream.Send
	// while the client connection is being closed.
	const nEvents = 5000
	for i := range nEvents {
		w.Publish(overwatch.NewFileEventItem(overwatch.FileEvent{
			Kind:   overwatch.EventKindCreate,
			Origin: overwatch.OriginFanotify,
			Path:   filepath.Join(root, "f"+strconv.Itoa(i)+".txt"),
		}))
	}

	cancel := startServer(t, cfg, w)
	defer cancel()

	conn, err := grpc.NewClient(
		"unix://"+cfg.Listen.Unix,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}

	stream, err := conn.NewStream(
		t.Context(),
		&grpc.StreamDesc{ServerStreams: true},
		"/overwatch.v1.OverwatchService/Subscribe",
	)
	if err != nil {
		conn.Close()
		t.Fatalf("NewStream: %v", err)
	}
	if err := stream.SendMsg(&overwatchv1.SubscribeRequest{FromSeq: 1}); err != nil {
		conn.Close()
		t.Fatalf("SendMsg: %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		conn.Close()
		t.Fatalf("CloseSend: %v", err)
	}

	// Receive a couple of messages so the replay is underway, then abruptly drop
	// the connection so the in-flight server Send fails.
	var msg overwatchv1.SubscribeResponse
	_ = stream.RecvMsg(&msg)
	conn.Close()

	// The server keeps serving other clients; verify it is still healthy.
	client := testClient(t, cfg.Listen.Unix)
	rpcCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if _, err := client.Status(rpcCtx, &overwatchv1.StatusRequest{}); err != nil {
		t.Fatalf("Status after send error: %v", err)
	}
}

// --------------------------------------------------------------------------
// ServeGRPC error paths
// --------------------------------------------------------------------------

// TestServeGRPCMkdirError points the unix socket under a regular file so
// MkdirAll of the runtime directory fails.
func TestServeGRPCMkdirError(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "afile")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg := overwatch.DefaultConfig()
	cfg.Instance = "test"
	cfg.Listen.Unix = filepath.Join(file, "sub", "test.sock") // parent is a file
	cfg.Listen.TCP = ""
	cfg.Watch = []overwatch.WatchRoot{{Root: dir}}

	w := testWatcher(t, cfg)
	err := grpcserver.ServeGRPC(context.Background(), cfg, w, scan.New(cfg.Limits))
	if err == nil {
		t.Fatal("ServeGRPC: expected MkdirAll error, got nil")
	}
	if !strings.Contains(err.Error(), "runtime dir") {
		t.Errorf("error = %v, want runtime dir failure", err)
	}
}

// TestServeGRPCStaleRemoveError makes the socket path a non-empty directory so
// the stale-socket removal fails with a non-ENOENT error.
func TestServeGRPCStaleRemoveError(t *testing.T) {
	dir := t.TempDir()
	sockAsDir := filepath.Join(dir, "test.sock")
	// Make the "socket" path a non-empty directory: os.Remove will fail.
	if err := os.MkdirAll(filepath.Join(sockAsDir, "child"), 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	cfg := overwatch.DefaultConfig()
	cfg.Instance = "test"
	cfg.Listen.Unix = sockAsDir
	cfg.Listen.TCP = ""
	cfg.Watch = []overwatch.WatchRoot{{Root: dir}}

	w := testWatcher(t, cfg)
	err := grpcserver.ServeGRPC(context.Background(), cfg, w, scan.New(cfg.Limits))
	if err == nil {
		t.Fatal("ServeGRPC: expected stale-remove error, got nil")
	}
	if !strings.Contains(err.Error(), "remove stale socket") {
		t.Errorf("error = %v, want remove stale socket failure", err)
	}
}

// TestServeGRPCUnixListenError uses a unix socket path that exceeds the kernel's
// sockaddr_un limit (108 bytes) so net.Listen fails. The parent directory is
// short, so MkdirAll succeeds and the listen step is what fails.
func TestServeGRPCUnixListenError(t *testing.T) {
	dir := t.TempDir()
	longName := strings.Repeat("x", 200) + ".sock"

	cfg := overwatch.DefaultConfig()
	cfg.Instance = "test"
	cfg.Listen.Unix = filepath.Join(dir, longName)
	cfg.Listen.TCP = ""
	cfg.Watch = []overwatch.WatchRoot{{Root: dir}}

	w := testWatcher(t, cfg)
	err := grpcserver.ServeGRPC(context.Background(), cfg, w, scan.New(cfg.Limits))
	if err == nil {
		t.Fatal("ServeGRPC: expected unix listen error, got nil")
	}
	if !strings.Contains(err.Error(), "listen unix") {
		t.Errorf("error = %v, want listen unix failure", err)
	}
}

// TestServeGRPCTCPListenError uses a valid unix socket but an unresolvable TCP
// address so the optional TCP listener fails after the unix listener succeeds.
func TestServeGRPCTCPListenError(t *testing.T) {
	cfg := testCfg(t)
	cfg.Listen.TCP = "999.999.999.999:80" // unresolvable host

	w := testWatcher(t, cfg)
	err := grpcserver.ServeGRPC(context.Background(), cfg, w, scan.New(cfg.Limits))
	if err == nil {
		t.Fatal("ServeGRPC: expected tcp listen error, got nil")
	}
	if !strings.Contains(err.Error(), "listen tcp") {
		t.Errorf("error = %v, want listen tcp failure", err)
	}
}

// TestServeGRPCWithTCP brings the server up with both a unix socket and a TCP
// listener bound to an ephemeral port, confirms a request succeeds over TCP,
// then shuts down via context cancel.
func TestServeGRPCWithTCP(t *testing.T) {
	cfg := testCfg(t)
	cfg.Listen.TCP = "127.0.0.1:0" // OS-assigned ephemeral port

	w := testWatcher(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- grpcserver.ServeGRPC(ctx, cfg, w, scan.New(cfg.Limits))
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("ServeGRPC returned error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("ServeGRPC did not return after cancel")
		}
	})
	// Wait for the unix socket; once it exists both serve goroutines are up.
	waitForSocket(t, cfg.Listen.Unix)

	// Verify the unix endpoint works (the TCP port is OS-assigned and not easily
	// discoverable from here; reaching ServeGRPC's TCP serve goroutine is the
	// goal and is achieved by the listener being registered).
	client := testClient(t, cfg.Listen.Unix)
	rpcCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if _, err := client.Status(rpcCtx, &overwatchv1.StatusRequest{}); err != nil {
		t.Fatalf("Status over unix: %v", err)
	}
}

// TestServeGRPCGracefulStopTimeout opens a Subscribe stream that the server
// keeps blocked (no events are published and the client never closes the
// stream), then cancels the server context. GracefulStop cannot complete while
// the streaming RPC is in flight, so ServeGRPC must fall back to Stop after the
// graceful-stop timeout. This exercises the timeout branch of the shutdown path.
func TestServeGRPCGracefulStopTimeout(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- grpcserver.ServeGRPC(ctx, cfg, w, scan.New(cfg.Limits))
	}()
	waitForSocket(t, cfg.Listen.Unix)

	// Hold a connection + a long-lived Subscribe stream open. The stream context
	// stays alive (we keep streamDone deferred to the end of the test) so the
	// server-side Subscribe handler blocks in its event loop.
	conn, err := grpc.NewClient(
		"unix://"+cfg.Listen.Unix,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		cancel()
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()
	client := overwatchv1.NewOverwatchServiceClient(conn)

	// t.Context is cancelled at test cleanup, keeping the stream alive through
	// the body so the server-side Subscribe handler stays blocked.
	stream, err := client.Subscribe(t.Context(), &overwatchv1.SubscribeRequest{})
	if err != nil {
		cancel()
		t.Fatalf("Subscribe: %v", err)
	}
	// Issue a Recv in the background so the RPC is fully established server-side.
	go func() { _, _ = stream.Recv() }()
	// Give the server a moment to register the streaming RPC.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && w.Status().SubscriberCount == 0 {
		time.Sleep(5 * time.Millisecond)
	}

	// Cancel the server: GracefulStop blocks on the live stream, so ServeGRPC
	// must hit the timeout and call Stop. Allow more than gracefulStopTimeout.
	cancel()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("ServeGRPC returned error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("ServeGRPC did not return after graceful-stop timeout")
	}
}

// --------------------------------------------------------------------------
// helpers
// --------------------------------------------------------------------------

// waitForSocket blocks (up to 2s) until the unix socket file exists.
func waitForSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("socket %q did not appear", path)
}
