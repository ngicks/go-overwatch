package client

import "testing"

func TestDialSocketLazy(t *testing.T) {
	// grpc.NewClient is lazy: no daemon needs to be running for construction to
	// succeed. A bad path surfaces only on the first RPC.
	c, err := DialSocket("/run/overwatch/does-not-exist/x.sock")
	if err != nil {
		t.Fatalf("DialSocket: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	if c.Conn() == nil {
		t.Error("Conn() is nil")
	}
	if c.Service() == nil {
		t.Error("Service() is nil")
	}
}
