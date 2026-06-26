package commands

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/grpcserver"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
)

// startTestServer starts ServeGRPC in a background goroutine and waits until
// the unix socket appears (up to 1 s). It registers a t.Cleanup to cancel the
// server and drain the error channel.
func startTestServer(t *testing.T, cfg overwatch.Config, w *overwatch.Watcher) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- grpcserver.ServeGRPC(ctx, cfg, w, scan.New(cfg.Limits)) }()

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
				t.Errorf("ServeGRPC returned unexpected error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("ServeGRPC did not return after context cancel")
		}
	})
	return cancel
}

// TestRunClientStatus_RoundTrip starts an in-process gRPC server, invokes
// runClientStatus via a cobra.Command, and checks that the JSON output
// contains the expected version and root fields.
func TestRunClientStatus_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := overwatch.DefaultConfig()
	cfg.Instance = "test"
	cfg.Listen.Unix = filepath.Join(dir, "test.sock")
	cfg.Listen.TCP = ""
	cfg.Watch = []overwatch.WatchRoot{{Root: dir}}

	w, err := overwatch.New(cfg)
	if err != nil {
		t.Fatalf("overwatch.New: %v", err)
	}

	cancel := startTestServer(t, cfg, w)
	defer cancel()

	// Build a minimal cobra.Command that carries a context and captures stdout.
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	cmd.SetContext(ctx)

	if err := runClientStatus(cmd, nil, "", cfg.Listen.Unix); err != nil {
		t.Fatalf("runClientStatus: %v", err)
	}

	line := strings.TrimSuffix(out.String(), "\n")
	if line == "" {
		t.Fatal("no output from runClientStatus")
	}

	var resp overwatchv1.StatusResponse
	if err := protojson.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("protojson.Unmarshal: %v\noutput: %s", err, line)
	}
	if got := resp.GetVersion(); got != overwatch.Version {
		t.Errorf("Version: got %q, want %q", got, overwatch.Version)
	}
	if n := len(resp.GetRoots()); n != 1 {
		t.Errorf("Roots len: got %d, want 1", n)
	} else if root := resp.GetRoots()[0].GetRoot(); root != dir {
		t.Errorf("Roots[0].Root: got %q, want %q", root, dir)
	}
}
