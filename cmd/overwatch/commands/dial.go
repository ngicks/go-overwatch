package commands

import (
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// dialSocket creates a gRPC client connection to the unix socket at socketPath.
// It uses insecure credentials (unix sockets are local-only) and does not block
// until the server is ready — the first RPC call will trigger the actual dial.
func dialSocket(socketPath string) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(
		"unix://"+socketPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, fmt.Errorf("dial %s: server may not be running: %w", socketPath, err)
	}
	return conn, nil
}
