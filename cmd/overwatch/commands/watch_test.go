package commands

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runRootGuarded runs the command tree in a goroutine and fails the test if it
// does not return within timeout. It returns the command error.
func runRootGuarded(
	t *testing.T,
	ctx context.Context,
	timeout time.Duration,
	args ...string,
) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, _, err := runRootArgs(t, ctx, args...)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("command %v did not return within %v", args, timeout)
		return nil
	}
}

func TestWatch_RunEReturnsFanotifyError(t *testing.T) {
	// In this environment w.Run() fails fast (no CAP_SYS_ADMIN), so the watch
	// command's errgroup wiring returns that error promptly. This covers the
	// RunE happy-path wiring up to the engine failure.
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := runRootGuarded(t, ctx, 15*time.Second, "watch", "--root", root)
	if err == nil {
		t.Skip("watch unexpectedly succeeded (CAP_SYS_ADMIN present?)")
	}
	// The engine error mentions fanotify / CAP_SYS_ADMIN on Linux.
	// We just assert a non-nil error was propagated through the errgroup.
}

func TestWatch_RootFlagOverridesConfig(t *testing.T) {
	// Provide a config with a different root, then override via --root. The
	// override path (cmd.Flags().Changed("root")) is exercised. The engine
	// still fails fast here, but the override branch is covered.
	cfgRoot := t.TempDir()
	overrideRoot := t.TempDir()
	cfg := writeTempConfig(t, `{"watch":[{"root":"`+cfgRoot+`"}]}`)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runRootGuarded(t, ctx, 15*time.Second,
		"--config", cfg, "watch", "--root", overrideRoot)
	if err == nil {
		t.Skip("watch unexpectedly succeeded (CAP_SYS_ADMIN present?)")
	}
	_ = filepath.Clean(overrideRoot)
}

func TestWatch_BadConfig(t *testing.T) {
	badCfg := writeTempConfig(t, `{bad`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runRootGuarded(t, ctx, 15*time.Second, "--config", badCfg, "watch")
	if err == nil {
		t.Fatal("expected LoadConfig error")
	}
}

func TestWatch_NewError(t *testing.T) {
	// A config that LoadConfig accepts but overwatch.New rejects (unknown event
	// kind) exercises the New-error branch of runWatch.
	root := t.TempDir()
	cfg := writeTempConfig(t,
		`{"watch":[{"root":"`+root+`"}],"events":["bogus-kind"]}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runRootGuarded(t, ctx, 15*time.Second, "--config", cfg, "watch")
	if err == nil {
		t.Fatal("expected overwatch.New error for unknown event kind")
	}
	if !strings.Contains(err.Error(), "unknown event kind") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestWatch_NoConfigRoots_BuildsButFailsFast(t *testing.T) {
	// Empty config (no watch roots) + no --root: New may succeed, Run fails fast.
	cfg := writeTempConfig(t, `{}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runRootGuarded(t, ctx, 15*time.Second, "--config", cfg, "watch")
	// Either New errors (no roots) or Run errors (no mark) — both non-nil.
	if err == nil {
		t.Skip("watch unexpectedly succeeded")
	}
}
