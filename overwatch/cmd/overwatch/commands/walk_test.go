package commands

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// makeTree creates a small known directory tree under a fresh temp dir and
// returns its root path.
func makeTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "c.txt"), []byte("nested"), 0o600); err != nil {
		t.Fatalf("write nested: %v", err)
	}
	return dir
}

func TestWalk_NoFanotify(t *testing.T) {
	root := makeTree(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	out, _, err := runRootArgs(t, ctx, "walk", root, "--no-fanotify")
	if err != nil {
		t.Fatalf("walk --no-fanotify returned error: %v", err)
	}
	if !strings.Contains(out, "a.txt") || !strings.Contains(out, "c.txt") {
		t.Errorf("walk output missing expected files; got:\n%s", out)
	}
	// Output is jsonl: each non-empty line should start with '{'.
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(line), "{") {
			t.Errorf("non-jsonl line: %q", line)
		}
	}
}

func TestWalk_NoFanotify_WithRate(t *testing.T) {
	root := makeTree(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	out, _, err := runRootArgs(t, ctx, "walk", root, "--no-fanotify", "--rate", "1000")
	if err != nil {
		t.Fatalf("walk --rate returned error: %v", err)
	}
	if !strings.Contains(out, "a.txt") {
		t.Errorf("walk --rate output missing files; got:\n%s", out)
	}
}

func TestWalk_BadResumeCursor(t *testing.T) {
	root := makeTree(t)
	// "!!!" is invalid in both base64url and std base64 -> decode error.
	_, _, err := runRootArgs(t, context.Background(),
		"walk", root, "--no-fanotify", "--resume", "!!!not-base64!!!")
	if err == nil {
		t.Fatal("expected invalid base64 cursor error")
	}
	if !strings.Contains(err.Error(), "invalid base64 cursor") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestWalk_StdBase64ResumeCursorAccepted(t *testing.T) {
	// A standard-base64 (with padding) blob that is NOT valid RawURL: the std
	// fallback path must accept it. We use a value whose decoding differs:
	// "QQ==" is valid std base64 ("A") but invalid RawURLEncoding (padding).
	root := makeTree(t)
	cursor := base64.StdEncoding.EncodeToString([]byte("not-a-real-cursor"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The cursor is garbage so the scan engine may error; we only assert the
	// CLI decode path accepted the std-base64 form (i.e. did not fail with the
	// "invalid base64 cursor" message).
	_, _, err := runRootArgs(t, ctx, "walk", root, "--no-fanotify", "--resume", cursor)
	if err != nil && strings.Contains(err.Error(), "invalid base64 cursor") {
		t.Fatalf("std base64 cursor was rejected: %v", err)
	}
}

func TestWalk_RequiresExactlyOneArg(t *testing.T) {
	_, _, err := runRootArgs(t, context.Background(), "walk")
	if err == nil {
		t.Fatal("expected error: walk requires ROOT")
	}
}

func TestWalk_BadConfig(t *testing.T) {
	root := makeTree(t)
	badCfg := writeTempConfig(t, `{bad json`)
	_, _, err := runRootArgs(t, context.Background(),
		"--config", badCfg, "walk", root, "--no-fanotify")
	if err == nil {
		t.Fatal("expected LoadConfig error")
	}
}

func TestWalk_FanotifyModeNewError(t *testing.T) {
	// Fanotify mode constructs a Watcher via overwatch.New. A config with an
	// unknown event kind (kept across the Watch-root override) makes New fail,
	// covering walk.go's New-error branch deterministically (no fanotify needed).
	root := makeTree(t)
	cfg := writeTempConfig(t, `{"events":["bogus-kind"]}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, _, err := runRootArgs(t, ctx, "--config", cfg, "walk", root)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected overwatch.New error for unknown event kind")
		}
		if !strings.Contains(err.Error(), "unknown event kind") {
			t.Errorf("unexpected error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("walk (fanotify New error) hung")
	}
}

func TestWalk_FanotifyModeReturnsError(t *testing.T) {
	// Default (fanotify) mode: in this environment marking the watch root fails
	// because CAP_SYS_ADMIN is missing, so RunWalkWithFanotify returns an error
	// quickly. This covers the non-degraded branch of runWalk.
	root := makeTree(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, _, err := runRootArgs(t, ctx, "walk", root)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Skip("fanotify walk unexpectedly succeeded (CAP_SYS_ADMIN present?)")
		}
		// Any error is acceptable; we just covered the wiring.
	case <-time.After(15 * time.Second):
		t.Fatal("walk (fanotify mode) hung")
	}
}
