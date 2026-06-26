package grpcserver_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	overwatch "github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/grpcserver"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
)

// testCfg returns a minimal valid Config using t.TempDir() for the unix socket.
func testCfg(t *testing.T) overwatch.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := overwatch.DefaultConfig()
	cfg.Instance = "test"
	cfg.Listen.Unix = filepath.Join(dir, "test.sock")
	cfg.Listen.TCP = ""
	cfg.Watch = []overwatch.WatchRoot{{Root: dir}}
	return cfg
}

// testWatcher returns a Watcher built from cfg.
func testWatcher(t *testing.T, cfg overwatch.Config) *overwatch.Watcher {
	t.Helper()
	w, err := overwatch.New(cfg)
	if err != nil {
		t.Fatalf("overwatch.New: %v", err)
	}
	return w
}

// startServer starts ServeGRPC in a goroutine, waits until the unix socket
// exists (up to 1s), and registers a t.Cleanup to cancel the context.
// It returns the cancel function so callers can also stop the server early.
func startServer(t *testing.T, cfg overwatch.Config, w *overwatch.Watcher) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- grpcserver.ServeGRPC(ctx, cfg, w, scan.New(cfg.Limits))
	}()
	// Wait for socket to appear (up to 1 second).
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(cfg.Listen.Unix); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("ServeGRPC returned error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("ServeGRPC did not return after context cancel")
		}
	})
	return cancel
}

// testClient dials the unix socket and returns a client. The connection is
// closed automatically via t.Cleanup.
func testClient(t *testing.T, socketPath string) overwatchv1.OverwatchServiceClient {
	t.Helper()
	conn, err := grpc.NewClient(
		"unix://"+socketPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return overwatchv1.NewOverwatchServiceClient(conn)
}

// TestGRPCStatusRoundTrip verifies that Status returns the expected fields.
func TestGRPCStatusRoundTrip(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()

	resp, err := client.Status(ctx, &overwatchv1.StatusRequest{})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got := resp.GetVersion(); got != overwatch.Version {
		t.Errorf("Version = %q, want %q", got, overwatch.Version)
	}
	if got := len(resp.GetRoots()); got != 1 {
		t.Errorf("Roots len = %d, want 1", got)
	} else if root := resp.GetRoots()[0]; root.GetRoot() != cfg.Watch[0].Root {
		t.Errorf("Roots[0].Root = %q, want %q", root.GetRoot(), cfg.Watch[0].Root)
	}
}

// TestGRPCScanHappyPath verifies that Scan returns ObservationBatch items
// covering all non-excluded files under a temporary tree, terminates with a
// Done item, and reports plausible totals.
func TestGRPCScanHappyPath(t *testing.T) {
	cfg := testCfg(t)
	// The watch root is cfg.Watch[0].Root (the temp dir created by testCfg).
	// We build a small sub-tree inside it.
	root := cfg.Watch[0].Root
	excluded := "skip"

	// Create a handful of files and subdirectories under root.
	// Layout:
	//   <root>/a.txt
	//   <root>/b.txt
	//   <root>/sub1/c.txt
	//   <root>/sub1/d.txt
	//   <root>/sub2/e.txt
	//   <root>/sub2/sub3/f.txt
	//   <root>/skip/g.txt      ← excluded by pattern "skip/**"
	//   <root>/skip/h.txt      ← excluded by pattern "skip/**"
	mustCreate := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", filepath.Dir(path), err)
		}
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("Create %s: %v", path, err)
		}
		f.Close()
	}
	for _, p := range []string{
		filepath.Join(root, "a.txt"),
		filepath.Join(root, "b.txt"),
		filepath.Join(root, "sub1", "c.txt"),
		filepath.Join(root, "sub1", "d.txt"),
		filepath.Join(root, "sub2", "e.txt"),
		filepath.Join(root, "sub2", "sub3", "f.txt"),
		filepath.Join(root, excluded, "g.txt"),
		filepath.Join(root, excluded, "h.txt"),
	} {
		mustCreate(p)
	}

	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()

	stream, err := client.Scan(ctx, &overwatchv1.ScanRequest{
		Root:    root,
		Exclude: []string{excluded + "/**"},
	})
	if err != nil {
		t.Fatalf("Scan call: %v", err)
	}

	// Collect all observed paths and verify message ordering.
	observed := make(map[string]bool)
	var doneItem *overwatchv1.ScanDone
	lastWasDone := false
	for {
		resp, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("Scan Recv: %v", err)
		}
		if lastWasDone {
			t.Error("received message after ScanDone")
		}
		switch item := resp.Item.(type) {
		case *overwatchv1.ScanResponse_Batch:
			for _, obs := range item.Batch.GetObservations() {
				observed[obs.GetPath()] = true
			}
		case *overwatchv1.ScanResponse_Cursor:
			// cursor checkpoints are optional; just ensure bytes are non-empty
			if len(item.Cursor.GetCursor()) == 0 {
				t.Error("ScanCursor: empty cursor bytes")
			}
		case *overwatchv1.ScanResponse_Done:
			doneItem = item.Done
			lastWasDone = true
		default:
			t.Errorf("unexpected response type %T", resp.Item)
		}
	}

	if doneItem == nil {
		t.Fatal("Scan: no ScanDone received")
	}

	// All non-excluded files (and their parent dirs) must be observed.
	// The scan also emits directory entries themselves.
	wantPaths := []string{
		filepath.Join(root, "a.txt"),
		filepath.Join(root, "b.txt"),
		filepath.Join(root, "sub1", "c.txt"),
		filepath.Join(root, "sub1", "d.txt"),
		filepath.Join(root, "sub2", "e.txt"),
		filepath.Join(root, "sub2", "sub3", "f.txt"),
	}
	for _, p := range wantPaths {
		if !observed[p] {
			t.Errorf("path not observed: %s", p)
		}
	}
	// Excluded paths must NOT appear.
	for _, p := range []string{
		filepath.Join(root, excluded, "g.txt"),
		filepath.Join(root, excluded, "h.txt"),
	} {
		if observed[p] {
			t.Errorf("excluded path was observed: %s", p)
		}
	}
	// Done totals must be plausible (at least the 6 non-excluded files).
	if doneItem.GetEntriesObserved() < 6 {
		t.Errorf("EntriesObserved = %d, want >= 6", doneItem.GetEntriesObserved())
	}
	if doneItem.GetDirsVisited() < 1 {
		t.Errorf("DirsVisited = %d, want >= 1", doneItem.GetDirsVisited())
	}
}

// TestGRPCScanRootOutsideWatchRoots verifies that a Scan request whose root is
// not under any configured watch root returns codes.InvalidArgument.
func TestGRPCScanRootOutsideWatchRoots(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()

	// Use a path that is definitely not under the temp watch root.
	stream, err := client.Scan(ctx, &overwatchv1.ScanRequest{Root: "/nonexistent_outside_watch"})
	if err != nil {
		t.Fatalf("Scan call: %v", err)
	}
	_, err = stream.Recv()
	if err == nil {
		t.Fatal("Scan: expected error, got nil")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.InvalidArgument {
		t.Errorf("Scan error code = %v, want %v", status.Code(err), codes.InvalidArgument)
	}
}

// TestGRPCScanGarbageCursor verifies that a malformed resume_cursor returns
// codes.InvalidArgument.
func TestGRPCScanGarbageCursor(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()

	stream, err := client.Scan(ctx, &overwatchv1.ScanRequest{
		Root:         cfg.Watch[0].Root,
		ResumeCursor: []byte("this is not a valid cursor blob"),
	})
	if err != nil {
		t.Fatalf("Scan call: %v", err)
	}
	_, err = stream.Recv()
	if err == nil {
		t.Fatal("Scan: expected error for garbage cursor, got nil")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.InvalidArgument {
		t.Errorf("Scan error code = %v, want %v", status.Code(err), codes.InvalidArgument)
	}
}

// TestGRPCScanRelativeRoot verifies that a relative root path returns
// codes.InvalidArgument.
func TestGRPCScanRelativeRoot(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()

	stream, err := client.Scan(ctx, &overwatchv1.ScanRequest{Root: "relative/path"})
	if err != nil {
		t.Fatalf("Scan call: %v", err)
	}
	_, err = stream.Recv()
	if err == nil {
		t.Fatal("Scan: expected error for relative root, got nil")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.InvalidArgument {
		t.Errorf("Scan error code = %v, want %v", status.Code(err), codes.InvalidArgument)
	}
}

// TestGRPCSubscribeContextCancel verifies that cancelling the stream context
// causes the Subscribe RPC to terminate cleanly (no hang, no panic).
func TestGRPCSubscribeContextCancel(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	streamCtx, streamDone := context.WithCancel(context.Background())

	stream, err := client.Subscribe(streamCtx, &overwatchv1.SubscribeRequest{FromSeq: 0})
	if err != nil {
		streamDone()
		t.Fatalf("Subscribe call: %v", err)
	}

	// Cancel the stream context to exercise the cancellation path.
	streamDone()

	// Recv should return an error (Canceled or EOF) promptly.
	_, err = stream.Recv()
	if err == nil {
		t.Fatal("Subscribe: expected error after ctx cancel, got nil")
	}
}

// TestGRPCSubscribeFromSeqReplay verifies from_seq replay and gap marker
// conversion. It publishes items directly via Watcher.Publish, then connects
// with from_seq=1 to replay them via the gRPC stream.
func TestGRPCSubscribeFromSeqReplay(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)

	// Publish a FileEvent and a GapMarker before subscribing to populate the ring.
	fe := overwatch.FileEvent{
		Kind:   overwatch.EventKindCreate,
		Origin: overwatch.OriginFanotify,
		Path:   cfg.Watch[0].Root + "/test.txt",
	}
	w.Publish(overwatch.NewFileEventItem(fe))
	gm := overwatch.GapMarker{Kind: overwatch.GapStreamStart}
	w.Publish(overwatch.NewGapItem(gm))

	cancel := startServer(t, cfg, w)
	defer cancel()

	client := testClient(t, cfg.Listen.Unix)
	streamCtx, streamDone := context.WithTimeout(context.Background(), 5*time.Second)
	defer streamDone()

	// from_seq=1 should replay both items (seqs 1 and 2).
	stream, err := client.Subscribe(streamCtx, &overwatchv1.SubscribeRequest{FromSeq: 1})
	if err != nil {
		t.Fatalf("Subscribe call: %v", err)
	}

	// Receive first item: FileEvent.
	resp1, err := stream.Recv()
	if err != nil {
		t.Fatalf("Recv[0]: %v", err)
	}
	if _, ok := resp1.Item.(*overwatchv1.SubscribeResponse_Event); !ok {
		t.Errorf("item[0]: want FileEvent, got %T", resp1.Item)
	}

	// Receive second item: GapMarker.
	resp2, err := stream.Recv()
	if err != nil {
		t.Fatalf("Recv[1]: %v", err)
	}
	gap, ok := resp2.Item.(*overwatchv1.SubscribeResponse_Gap)
	if !ok {
		t.Errorf("item[1]: want GapMarker, got %T", resp2.Item)
	} else if got := gap.Gap.GetKind(); got != overwatchv1.GapKind_GAP_KIND_STREAM_START {
		t.Errorf("gap kind = %v, want GAP_KIND_STREAM_START", got)
	}
}

// TestGRPCReflectionRegistered verifies that the reflection service is
// registered by listing services via the reflection client.
func TestGRPCReflectionRegistered(t *testing.T) {
	cfg := testCfg(t)
	w := testWatcher(t, cfg)
	cancel := startServer(t, cfg, w)
	defer cancel()

	conn, err := grpc.NewClient(
		"unix://"+cfg.Listen.Unix,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()

	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()

	rc := grpc_reflection_v1.NewServerReflectionClient(conn)
	stream, err := rc.ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatalf("ServerReflectionInfo: %v", err)
	}
	if err := stream.Send(&grpc_reflection_v1.ServerReflectionRequest{
		MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{
			ListServices: "",
		},
	}); err != nil {
		t.Fatalf("Send ListServices: %v", err)
	}
	resp, err := stream.Recv()
	if err != nil {
		t.Fatalf("Recv reflection: %v", err)
	}
	type listSvcResp = grpc_reflection_v1.ServerReflectionResponse_ListServicesResponse
	lsr, ok := resp.MessageResponse.(*listSvcResp)
	if !ok {
		t.Fatalf("response type = %T, want ListServicesResponse", resp.MessageResponse)
	}
	found := false
	for _, svc := range lsr.ListServicesResponse.GetService() {
		if svc.GetName() == "overwatch.v1.OverwatchService" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("overwatch.v1.OverwatchService not found in reflection service list")
	}
}
