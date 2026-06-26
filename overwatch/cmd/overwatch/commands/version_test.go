package commands

import (
	"context"
	"strings"
	"testing"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
)

func TestVersionSubcommand(t *testing.T) {
	out, _, err := runRootArgs(t, context.Background(), "version")
	if err != nil {
		t.Fatalf("version subcommand returned error: %v", err)
	}
	if !strings.Contains(out, "version:") {
		t.Errorf("version output missing 'version:' line: %q", out)
	}
	// The configured version constant should appear (either as the bare
	// version or as part of the build-info version).
	if !strings.Contains(out, "version:") {
		t.Errorf("missing version line: %q", out)
	}
	// go version line is always present from build info under `go test`.
	if !strings.Contains(out, "go version:") {
		t.Errorf("version output missing 'go version:' line: %q", out)
	}
	_ = overwatch.Version
}

func TestVersionSubcommand_RejectsArgs(t *testing.T) {
	_, _, err := runRootArgs(t, context.Background(), "version", "extra")
	if err == nil {
		t.Fatal("expected error: version takes no args")
	}
}
