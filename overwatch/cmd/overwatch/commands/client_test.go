package commands

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

// newServerFixture builds a Config + Watcher with a unix socket under t.TempDir,
// starts an in-process gRPC server, and returns the config and watcher. The
// server is torn down via t.Cleanup (registered by startTestServer).
func newServerFixture(t *testing.T) (overwatch.Config, *overwatch.Watcher, context.CancelFunc) {
	t.Helper()
	dir := t.TempDir()
	cfg := overwatch.DefaultConfig()
	cfg.Instance = "clienttest"
	cfg.Listen.Unix = filepath.Join(dir, "test.sock")
	cfg.Listen.TCP = ""
	cfg.Watch = []overwatch.WatchRoot{{Root: dir}}

	w, err := overwatch.New(cfg)
	if err != nil {
		t.Fatalf("overwatch.New: %v", err)
	}
	srvCancel := startTestServer(t, cfg, w)
	return cfg, w, srvCancel
}

// publishUntil keeps publishing a synthetic event for the given watch root every
// 30ms until stop is closed. Repeated publishing avoids the subscribe/publish
// race: even if the client's Subscribe lands after the first publish, a later
// one is delivered. It returns a func that stops the publisher and waits for it.
func publishUntil(w *overwatch.Watcher, root string, kind overwatch.EventKind) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(30 * time.Millisecond)
		defer ticker.Stop()
		var seq uint64
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				seq++
				w.Publish(overwatch.NewFileEventItem(overwatch.FileEvent{
					Seq:  seq,
					Time: time.Now(),
					Kind: kind,
					Path: filepath.Join(root, "synthetic.txt"),
				}))
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

func TestClientStatus_ViaTree(t *testing.T) {
	cfg, _, _ := newServerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out, _, err := runRootArgs(t, ctx, "client", "status", "--socket", cfg.Listen.Unix)
	if err != nil {
		t.Fatalf("client status: %v", err)
	}
	var resp overwatchv1.StatusResponse
	if err := protojson.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		t.Fatalf("unmarshal status: %v\n%s", err, out)
	}
	if resp.GetVersion() != overwatch.Version {
		t.Errorf("version: got %q want %q", resp.GetVersion(), overwatch.Version)
	}
}

func TestClientStatus_Unreachable(t *testing.T) {
	// Pointing at a socket that no server is listening on: the lazy dial
	// succeeds but the Status RPC fails, exercising runClientStatus error path.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sock := filepath.Join(t.TempDir(), "absent.sock")
	_, _, err := runRootArgs(t, ctx, "client", "status", "--socket", sock)
	if err == nil {
		t.Fatal("expected error talking to absent server")
	}
	if !strings.Contains(err.Error(), "status from") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestClientScan_ViaTree(t *testing.T) {
	cfg, _, _ := newServerFixture(t)
	// Populate the watch root so the server-side scan yields observations.
	root := cfg.Watch[0].Root
	if err := os.WriteFile(filepath.Join(root, "scanned.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	out, _, err := runRootArgs(t, ctx, "client", "scan", root, "--socket", cfg.Listen.Unix)
	if err != nil {
		t.Fatalf("client scan: %v", err)
	}
	if !strings.Contains(out, "scanned.txt") {
		t.Errorf("scan output missing file; got:\n%s", out)
	}
}

func TestClientScan_InvalidArgument(t *testing.T) {
	cfg, _, _ := newServerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// A root outside any configured watch root is rejected by the server with
	// InvalidArgument, exercising that branch of runClientScan.
	outside := t.TempDir()
	_, _, err := runRootArgs(t, ctx, "client", "scan", outside, "--socket", cfg.Listen.Unix)
	if err == nil {
		t.Fatal("expected InvalidArgument error for out-of-root scan")
	}
	if !strings.Contains(err.Error(), "invalid argument") &&
		!strings.Contains(err.Error(), "scan") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestClientScan_BadResumeCursor(t *testing.T) {
	cfg, _, _ := newServerFixture(t)
	root := cfg.Watch[0].Root
	_, _, err := runRootArgs(t, context.Background(),
		"client", "scan", root, "--socket", cfg.Listen.Unix, "--resume", "!!!bad!!!")
	if err == nil {
		t.Fatal("expected invalid base64 cursor error")
	}
	if !strings.Contains(err.Error(), "invalid base64 cursor") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestClientScan_Unreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sock := filepath.Join(t.TempDir(), "absent.sock")
	root := t.TempDir()
	_, _, err := runRootArgs(t, ctx, "client", "scan", root, "--socket", sock)
	if err == nil {
		t.Fatal("expected error talking to absent server")
	}
}

func TestClientScan_RequiresRoot(t *testing.T) {
	_, _, err := runRootArgs(t, context.Background(), "client", "scan")
	if err == nil {
		t.Fatal("expected error: scan requires ROOT")
	}
}

func TestClientEvents_TailUntilCancel(t *testing.T) {
	cfg, w, _ := newServerFixture(t)

	// Continuously publish synthetic events so the live tail delivers at least
	// one (covers received=true + WriteProtoJSONL), then cancel the client
	// context to end the tail (codes.Canceled -> nil).
	stopPub := publishUntil(w, cfg.Watch[0].Root, overwatch.EventKindCreate)
	defer stopPub()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(400 * time.Millisecond)
		cancel()
	}()

	type result struct {
		out string
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		out, _, err := runRootArgs(t, ctx, "client", "events", "--socket", cfg.Listen.Unix)
		resCh <- result{out, err}
	}()

	select {
	case res := <-resCh:
		// Cancellation (codes.Canceled) returns nil from runClientEvents.
		if res.err != nil {
			t.Fatalf("client events returned error: %v", res.err)
		}
		// At least one synthetic event should have been streamed as jsonl.
		if !strings.Contains(res.out, "synthetic.txt") {
			t.Errorf("expected at least one streamed event; got:\n%s", res.out)
		}
		scanner := bufio.NewScanner(strings.NewReader(res.out))
		for scanner.Scan() {
			if scanner.Text() == "" {
				continue
			}
			if !strings.HasPrefix(strings.TrimSpace(scanner.Text()), "{") {
				t.Errorf("non-jsonl line: %q", scanner.Text())
			}
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("client events did not return after cancel")
	}
}

func TestClientEvents_ServerShutdownMidStream(t *testing.T) {
	cfg, w, srvCancel := newServerFixture(t)

	// Deliver at least one event so the client marks received=true, then stop
	// the server. A mid-stream Unavailable with received=true returns nil,
	// covering that branch of runClientEvents.
	stopPub := publishUntil(w, cfg.Watch[0].Root, overwatch.EventKindCreate)
	defer stopPub()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resCh := make(chan error, 1)
	outCh := make(chan string, 1)
	go func() {
		out, _, err := runRootArgs(t, ctx, "client", "events", "--socket", cfg.Listen.Unix)
		outCh <- out
		resCh <- err
	}()

	// Give the stream time to deliver an event, then shut the server down.
	time.Sleep(400 * time.Millisecond)
	srvCancel()

	select {
	case err := <-resCh:
		// received==true + Unavailable -> nil. (A race where nothing was
		// received yet would surface as an "unreachable" error; tolerate it.)
		out := <-outCh
		if err != nil && !strings.Contains(err.Error(), "unreachable") {
			t.Fatalf("unexpected error: %v\noutput:\n%s", err, out)
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("client events did not return after server shutdown")
	}
}

func TestClientEvents_Unreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sock := filepath.Join(t.TempDir(), "absent.sock")
	_, _, err := runRootArgs(t, ctx, "client", "events", "--socket", sock)
	if err == nil {
		t.Fatal("expected error talking to absent server (lazy dial then recv)")
	}
	if !strings.Contains(err.Error(), "unreachable") &&
		!strings.Contains(err.Error(), "subscribe") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestClientEvents_WithFilters(t *testing.T) {
	cfg, w, _ := newServerFixture(t)

	stopPub := publishUntil(w, cfg.Watch[0].Root, overwatch.EventKindModify)
	defer stopPub()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(400 * time.Millisecond)
		cancel()
	}()

	resCh := make(chan error, 1)
	go func() {
		_, _, err := runRootArgs(t, ctx,
			"client", "events", "--socket", cfg.Listen.Unix,
			"--include", "**/*.txt", "--exclude", "**/skip/**", "--from-seq", "0")
		resCh <- err
	}()
	select {
	case err := <-resCh:
		if err != nil {
			t.Fatalf("client events with filters: %v", err)
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("client events (filters) did not return")
	}
}

// TestClientInstanceFlag verifies the --instance derived socket path is used
// (and fails to reach a server), exercising the socketPath closure's instance
// branch in client.go.
func TestClientInstanceFlag(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// No --socket; rely on --instance which resolves to /run/overwatch/...
	// which will not exist. We expect an error (not reachable), but the
	// socketPath() instance branch is exercised on the way there.
	_, _, err := runRootArgs(t, ctx, "client", "status", "--instance", "no-such-instance")
	if err == nil {
		t.Fatal("expected error: instance socket does not exist")
	}
}

// failWriter always returns an error from Write; used to drive the
// WriteProtoJSONL error branches in the client commands.
type failWriter struct{}

func (failWriter) Write(_ []byte) (int, error) {
	return 0, errors.New("forced write failure")
}

// newCmdWithOut builds a bare cobra.Command carrying ctx and writing stdout to
// out. Used to invoke run* functions directly with a custom output sink.
func newCmdWithOut(ctx context.Context, out io.Writer) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.SetOut(out)
	cmd.SetContext(ctx)
	return cmd
}

func TestClientStatus_WriteError(t *testing.T) {
	cfg, _, _ := newServerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := newCmdWithOut(ctx, failWriter{})
	err := runClientStatus(cmd, nil, "", cfg.Listen.Unix)
	if err == nil {
		t.Fatal("expected write error from runClientStatus")
	}
	if !strings.Contains(err.Error(), "forced write failure") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestClientScan_WriteError(t *testing.T) {
	cfg, _, _ := newServerFixture(t)
	root := cfg.Watch[0].Root
	if err := os.WriteFile(filepath.Join(root, "w.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := newCmdWithOut(ctx, failWriter{})
	err := runClientScan(cmd, []string{root}, "", cfg.Listen.Unix, 0, "")
	if err == nil {
		t.Fatal("expected write error from runClientScan")
	}
	if !strings.Contains(err.Error(), "forced write failure") {
		t.Errorf("unexpected error: %v", err)
	}
}
