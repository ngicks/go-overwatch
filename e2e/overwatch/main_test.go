//go:build linux

// Package overwatch_e2e contains privileged end-to-end tests for go-overwatch.
//
// # Gating
//
// Tests run only when OVERWATCH_E2E=1 AND running as root (geteuid==0).
// Both conditions are checked in TestMain; all sub-tests are skipped otherwise.
//
// # Parameterisation
//
// Tests are run against up to three filesystems configured via the environment:
//
//	OVERWATCH_E2E_ROOTS=/mnt/ext4,/mnt/xfs,/mnt/zfs   (default)
//
// Each root must be an absolute path to an already-mounted filesystem.
// Roots that don't exist are skipped (logged but not fatal).
//
// # Approach
//
// Each sub-test gets an isolated scratch directory under its mount root:
//
//	<root>/overwatch-e2e/<test-name>/
//
// The scratch directory is cleaned up at the end of each test via t.Cleanup.
// Binaries (overwatch CLI) are expected in the working directory when
// OVERWATCH_BINARY is set; otherwise the grpc tests fall back to in-process
// wiring.
package overwatch_e2e

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

const (
	// envGate is the environment variable that enables the e2e suite.
	envGate = "OVERWATCH_E2E"
	// envRoots is the comma-separated list of filesystem mount roots to test.
	envRoots = "OVERWATCH_E2E_ROOTS"
	// envBinary is the optional path to the compiled overwatch binary.
	envBinary = "OVERWATCH_BINARY"

	defaultRoots = "/mnt/ext4,/mnt/xfs,/mnt/zfs"
)

// mountRoots holds the list of filesystem roots to test, populated by TestMain.
var mountRoots []string

// overwatchBinary is the path to the compiled overwatch binary (may be empty).
var overwatchBinary string

func TestMain(m *testing.M) {
	// Gate 1: env variable.
	if os.Getenv(envGate) != "1" {
		fmt.Fprintf(os.Stderr, "SKIP: set %s=1 to run the e2e suite\n", envGate)
		os.Exit(0)
	}

	// Gate 2: must be root.
	if syscall.Geteuid() != 0 {
		fmt.Fprintf(os.Stderr, "SKIP: e2e tests require root (geteuid==%d)\n", syscall.Geteuid())
		os.Exit(0)
	}

	// Resolve mount roots.
	rootsEnv := os.Getenv(envRoots)
	if rootsEnv == "" {
		rootsEnv = defaultRoots
	}
	for r := range strings.SplitSeq(rootsEnv, ",") {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if _, err := os.Stat(r); err != nil {
			fmt.Fprintf(os.Stderr, "SKIP root %q: %v\n", r, err)
			continue
		}
		mountRoots = append(mountRoots, r)
	}
	if len(mountRoots) == 0 {
		fmt.Fprintf(os.Stderr, "SKIP: no accessible mount roots (tried %q)\n", rootsEnv)
		os.Exit(0)
	}

	overwatchBinary = os.Getenv(envBinary)

	os.Exit(m.Run())
}

// scratchDir creates an isolated scratch directory for a test under root and
// registers a cleanup that removes it.
func scratchDir(t *testing.T, root string) string {
	t.Helper()
	// Sanitise name: replace slashes and spaces with underscores.
	name := strings.ReplaceAll(t.Name(), "/", "_")
	name = strings.ReplaceAll(name, " ", "_")
	dir := fmt.Sprintf("%s/overwatch-e2e/%s", root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("scratchDir: MkdirAll %q: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Logf("scratchDir cleanup: RemoveAll %q: %v", dir, err)
		}
	})
	return dir
}

// fsLabel returns a short label for a mount path (last path component).
func fsLabel(root string) string {
	parts := strings.Split(strings.TrimRight(root, "/"), "/")
	return parts[len(parts)-1]
}
