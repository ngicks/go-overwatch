package commands

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// runRootArgs builds the full root command tree, sets args/out/err and runs it
// with the given context. It returns combined stdout, stderr and the error.
func runRootArgs(t *testing.T, ctx context.Context, args ...string) (string, string, error) {
	t.Helper()
	cmd := rootCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	return out.String(), errBuf.String(), err
}

func TestExecute_Help(t *testing.T) {
	// Execute uses the production wiring; --help exits 0 and prints usage.
	if err := Execute(context.Background()); err != nil {
		// Execute with no args runs runRoot -> cmd.Help(); should be nil.
		t.Fatalf("Execute (no args) returned error: %v", err)
	}
}

func TestRootCmd_Help(t *testing.T) {
	out, _, err := runRootArgs(t, context.Background(), "--help")
	if err != nil {
		t.Fatalf("--help returned error: %v", err)
	}
	if !strings.Contains(out, "overwatch") {
		t.Errorf("--help output missing program name: %q", out)
	}
	// Subcommands should be advertised in help.
	for _, sub := range []string{"version", "config", "walk", "watch", "server", "client"} {
		if !strings.Contains(out, sub) {
			t.Errorf("--help output missing subcommand %q: %q", sub, out)
		}
	}
}

func TestRootCmd_NoArgs_PrintsHelp(t *testing.T) {
	// No subcommand -> RunE -> runRoot -> cmd.Help(). Help is written to stdout.
	out, _, err := runRootArgs(t, context.Background())
	if err != nil {
		t.Fatalf("no-args returned error: %v", err)
	}
	if !strings.Contains(out, "Usage:") {
		t.Errorf("no-args output missing usage: %q", out)
	}
}

func TestRootCmd_UnknownSubcommand(t *testing.T) {
	_, _, err := runRootArgs(t, context.Background(), "definitely-not-a-command")
	if err == nil {
		t.Fatal("expected error for unknown subcommand, got nil")
	}
	if !strings.Contains(err.Error(), "unknown command") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestRootCmd_VersionFlag(t *testing.T) {
	// --version on the root command routes RunE to runVersion.
	out, _, err := runRootArgs(t, context.Background(), "--version")
	if err != nil {
		t.Fatalf("--version returned error: %v", err)
	}
	if !strings.Contains(out, "version:") {
		t.Errorf("--version output missing version line: %q", out)
	}
}

func TestRootCmd_RejectsPositionalArgs(t *testing.T) {
	// cobra.NoArgs: passing a bare positional arg that is not a subcommand is an
	// unknown-command error; this exercises the Args validator wiring.
	_, _, err := runRootArgs(t, context.Background(), "extra-positional")
	if err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}
}
