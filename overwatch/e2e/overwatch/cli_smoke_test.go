//go:build linux

// Package overwatch_e2e — cli_smoke_test.go
//
// CLI smoke tests for the overwatch binary. The supervisor builds the binary
// and sets OVERWATCH_BINARY to its path; all tests in this file are skipped
// when that variable is unset.
//
// Two tests are provided:
//
//   - TestCLIWalkSmoke: execs `overwatch walk <scratch> --no-fanotify`, parses
//     every stdout line as a ScanResponse proto (protojson), and asserts that
//     all created paths appear as observations and the last item is ScanDone.
//
//   - TestCLIWatchSmoke: execs `overwatch watch --root <scratch>`, reads lines
//     with a deadline-guarded loop, uses the first STREAM_START gap as a
//     readiness signal, creates/removes files, then waits for the created path
//     to appear in a SubscribeResponse. Every line must decode as
//     SubscribeResponse. The process is SIGTERMed at the end.
package overwatch_e2e

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
)

// unmarshalOpts is a lenient protojson unmarshaller — it discards unknown
// fields so tests don't break on new proto additions.
var unmarshalOpts = protojson.UnmarshalOptions{DiscardUnknown: true}

// TestCLIWalkSmoke runs `overwatch walk <scratch> --no-fanotify` against a
// small synthetic tree and verifies:
//   - exit 0
//   - every stdout line decodes as a ScanResponse
//   - all created file/dir paths appear in at least one ObservationBatch
//   - the last line decodes to a ScanDone item
func TestCLIWalkSmoke(t *testing.T) {
	if overwatchBinary == "" {
		t.Skip("OVERWATCH_BINARY not set; skipping CLI smoke tests")
	}

	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testCLIWalkSmokeOnMount(t, root)
		})
	}
}

func testCLIWalkSmokeOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	// Build a small synthetic tree.
	subdir := filepath.Join(scratch, "subdir")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	fileA := filepath.Join(scratch, "a.txt")
	fileB := filepath.Join(subdir, "b.txt")
	writeFile(t, fileA, "aaa")
	writeFile(t, fileB, "bbb")

	// The scan root itself is never emitted: observations cover entries found
	// within directories, and the root is not an entry of anything in scope.
	wantPaths := map[string]bool{
		subdir: false,
		fileA:  false,
		fileB:  false,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, overwatchBinary, "walk", scratch, "--no-fanotify")
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("overwatch walk: %v\nstdout: %s", err, out)
	}

	lines := splitLines(string(out))
	if len(lines) == 0 {
		t.Fatal("overwatch walk produced no output")
	}

	var lastResp *overwatchv1.ScanResponse
	for i, line := range lines {
		var resp overwatchv1.ScanResponse
		if err := unmarshalOpts.Unmarshal([]byte(line), &resp); err != nil {
			t.Errorf("line %d: protojson.Unmarshal ScanResponse: %v\nline: %s", i, err, line)
			continue
		}
		lastResp = &resp

		// Collect observed paths from ObservationBatch items.
		if batch := resp.GetBatch(); batch != nil {
			for _, obs := range batch.GetObservations() {
				if p := obs.GetPath(); p != "" {
					wantPaths[p] = true
				}
			}
		}
	}

	// Assert all created paths were observed.
	for path, seen := range wantPaths {
		if !seen {
			t.Errorf("path %q not observed in walk output", path)
		}
	}

	// Assert last item is ScanDone.
	if lastResp == nil {
		t.Fatal("no lines decoded")
	}
	if lastResp.GetDone() == nil {
		t.Errorf("last ScanResponse item is not ScanDone; got: %T", lastResp.GetItem())
	}
}

// TestCLIWatchSmoke runs `overwatch watch --root <scratch>`, uses the first
// STREAM_START SubscribeResponse as a readiness signal, then creates and
// removes files and waits until the created path appears in the stream. Every
// line must decode as SubscribeResponse. The process is SIGTERMed at the end.
func TestCLIWatchSmoke(t *testing.T) {
	if overwatchBinary == "" {
		t.Skip("OVERWATCH_BINARY not set; skipping CLI smoke tests")
	}

	for _, root := range mountRoots {
		t.Run(fsLabel(root), func(t *testing.T) {
			t.Parallel()
			testCLIWatchSmokeOnMount(t, root)
		})
	}
}

func testCLIWatchSmokeOnMount(t *testing.T, root string) {
	t.Helper()
	scratch := scratchDir(t, root)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, overwatchBinary, "watch", "--root", scratch)
	cmd.WaitDelay = 5 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}

	// Ensure the process is killed and waited on test cleanup regardless of
	// how the test exits. cmd.WaitDelay ensures Wait does not hang forever
	// after the kill.
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		_ = cmd.Wait()
	})

	scanner := bufio.NewScanner(stdout)

	// readLine reads the next line with an overall deadline from ctx.
	// Returns ("", false) when the stream ends or the deadline expires.
	readLine := func() (string, bool) {
		done := make(chan struct {
			line string
			ok   bool
		}, 1)
		go func() {
			if scanner.Scan() {
				done <- struct {
					line string
					ok   bool
				}{scanner.Text(), true}
			} else {
				done <- struct {
					line string
					ok   bool
				}{"", false}
			}
		}()
		select {
		case <-ctx.Done():
			return "", false
		case r := <-done:
			return r.line, r.ok
		}
	}

	// parseSubscribeResponse unmarshals a line as SubscribeResponse and fails
	// the test if it cannot.
	parseSubscribeResponse := func(t *testing.T, line string) *overwatchv1.SubscribeResponse {
		t.Helper()
		var resp overwatchv1.SubscribeResponse
		if err := unmarshalOpts.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("protojson.Unmarshal SubscribeResponse: %v\nline: %s", err, line)
		}
		return &resp
	}

	// Wait for the STREAM_START gap — this is our readiness signal that the
	// watcher is live and fanotify marks are in place.
	t.Log("waiting for STREAM_START readiness signal")
	for {
		line, ok := readLine()
		if !ok {
			t.Fatal("stream ended or timed out before STREAM_START gap")
		}
		resp := parseSubscribeResponse(t, line)
		if gap := resp.GetGap(); gap != nil {
			if gap.GetKind() == overwatchv1.GapKind_GAP_KIND_STREAM_START {
				t.Log("got STREAM_START — watcher is ready")
				break
			}
		}
	}

	// Create a file and remove it; the watcher should surface both.
	targetFile := filepath.Join(scratch, "watch-smoke.txt")
	writeFile(t, targetFile, "watch smoke")
	if err := os.Remove(targetFile); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	// Read lines until the created path appears or the deadline fires.
	t.Logf("waiting for event on %q", targetFile)
	foundCreate := false
	deadline := time.Now().Add(20 * time.Second)
	for !foundCreate && time.Now().Before(deadline) {
		line, ok := readLine()
		if !ok {
			break
		}
		resp := parseSubscribeResponse(t, line)
		if ev := resp.GetEvent(); ev != nil {
			if ev.GetPath() == targetFile {
				foundCreate = true
			}
		}
	}
	if !foundCreate {
		t.Errorf("event for path %q not received within deadline", targetFile)
	}

	// SIGTERM the process and assert it exits cleanly.
	if cmd.Process != nil {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Logf("Signal: %v", err)
		}
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case err := <-waitDone:
		// A signal-terminated process may exit non-zero; that is fine.
		// We just want it to exit, not hang.
		t.Logf("overwatch watch exited: %v", err)
	case <-time.After(10 * time.Second):
		t.Error("overwatch watch did not exit after SIGTERM")
	}
}

// splitLines splits s by newlines, dropping empty entries.
func splitLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}
