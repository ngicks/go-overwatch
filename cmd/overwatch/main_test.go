package main

import (
	"os"
	"testing"
)

// TestMainSuccess drives main() end-to-end on a successful invocation. Execute
// reads os.Args and returns nil for the `version` subcommand, so main() runs
// its full composition path (NotifyContext, the signal goroutine, Execute, and
// teardown via cancel + wg.Wait) and returns WITHOUT calling os.Exit.
//
// The error branch (signal-cause extraction + os.Exit(1)) is intentionally not
// exercised: os.Exit would terminate the test binary, so it cannot be unit
// tested in-process. Execute itself is covered exhaustively in the commands
// package.
func TestMainSuccess(t *testing.T) {
	origArgs := os.Args
	origStdout := os.Stdout
	origStderr := os.Stderr
	t.Cleanup(func() {
		os.Args = origArgs
		os.Stdout = origStdout
		os.Stderr = origStderr
	})

	// Silence the subcommand's output so it does not pollute test logs.
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	t.Cleanup(func() { _ = devnull.Close() })
	os.Stdout = devnull
	os.Stderr = devnull

	// A subcommand that always succeeds, so main() returns without os.Exit.
	os.Args = []string{"overwatch", "version"}

	main()
}
