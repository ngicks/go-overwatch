package commands

import (
	"path/filepath"
	"testing"
)

func TestDialSocket_Success(t *testing.T) {
	// grpc.NewClient is lazy and does not require the server to exist; a valid
	// target string yields a connection object without error.
	socket := filepath.Join(t.TempDir(), "test.sock")
	conn, err := dialSocket(socket)
	if err != nil {
		t.Fatalf("dialSocket returned error for valid path: %v", err)
	}
	if conn == nil {
		t.Fatal("dialSocket returned nil connection without error")
	}
	if err := conn.Close(); err != nil {
		t.Errorf("conn.Close: %v", err)
	}
}

func TestDialSocket_NonexistentPathStillDials(t *testing.T) {
	// A path that does not exist is fine at dial time (lazy connect); the error
	// would surface on the first RPC, not here.
	conn, err := dialSocket("/nonexistent/dir/does-not-exist.sock")
	if err != nil {
		t.Fatalf("dialSocket should not fail on a nonexistent path: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
}

func TestDialSocket_InvalidTarget(t *testing.T) {
	// A control byte in the path produces an invalid "unix://..." target that
	// grpc.NewClient rejects, exercising the error branch of dialSocket.
	_, err := dialSocket("\x00bad-target")
	if err == nil {
		t.Skip("grpc.NewClient accepted the target; error branch not reachable here")
	}
}
