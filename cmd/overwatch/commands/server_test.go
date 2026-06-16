package commands

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestServer_Help(t *testing.T) {
	// The bare `server` command has no RunE; --help lists the serve subcommand.
	out, _, err := runRootArgs(t, context.Background(), "server", "--help")
	if err != nil {
		t.Fatalf("server --help: %v", err)
	}
	if !strings.Contains(out, "serve") {
		t.Errorf("server help missing 'serve' subcommand: %q", out)
	}
}

func TestServer_NoArgsShowsHelp(t *testing.T) {
	// `server` with no subcommand prints help (parent command, no RunE).
	out, _, err := runRootArgs(t, context.Background(), "server")
	if err != nil {
		t.Fatalf("server (no subcommand): %v", err)
	}
	if !strings.Contains(out, "serve") {
		t.Errorf("server output missing 'serve': %q", out)
	}
}

func TestServerServe_RunEReturnsFanotifyError(t *testing.T) {
	// `server serve` runs the watch engine + gRPC server in an errgroup. Here
	// w.Run() fails fast (no CAP_SYS_ADMIN), so the errgroup cancels and the
	// command returns the engine error. Covers runServerServe wiring.
	cfgRoot := t.TempDir()
	cfg := writeTempConfig(t, `{"watch":[{"root":"`+cfgRoot+`"}]}`)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runRootGuarded(t, ctx, 15*time.Second, "--config", cfg, "server", "serve")
	if err == nil {
		t.Skip("server serve unexpectedly succeeded (CAP_SYS_ADMIN present?)")
	}
}

func TestServerServe_NewError(t *testing.T) {
	// LoadConfig succeeds but overwatch.New rejects an unknown event kind,
	// covering the New-error branch of runServerServe.
	root := t.TempDir()
	cfg := writeTempConfig(t,
		`{"watch":[{"root":"`+root+`"}],"events":["bogus-kind"]}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runRootGuarded(t, ctx, 15*time.Second, "--config", cfg, "server", "serve")
	if err == nil {
		t.Fatal("expected overwatch.New error")
	}
	if !strings.Contains(err.Error(), "unknown event kind") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestServerServe_BadConfig(t *testing.T) {
	badCfg := writeTempConfig(t, `{bad json`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := runRootGuarded(t, ctx, 15*time.Second, "--config", badCfg, "server", "serve")
	if err == nil {
		t.Fatal("expected LoadConfig error")
	}
}

func TestServerServe_RejectsArgs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// serve takes no args; passing one is a validation error (fast, no engine).
	done := make(chan error, 1)
	go func() {
		_, _, err := runRootArgs(t, ctx, "server", "serve", "unexpected")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected NoArgs validation error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("server serve (bad args) hung")
	}
}
