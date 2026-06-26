package commands

import (
	"google.golang.org/grpc"

	"github.com/ngicks/go-overwatch/overwatch/pkg/client"
)

// dialSocket creates a gRPC client connection to the unix socket at socketPath.
// It delegates to pkg/client (shared with other consumers such as the
// reconciler). The dial is lazy — the first RPC triggers the actual connection.
func dialSocket(socketPath string) (*grpc.ClientConn, error) {
	c, err := client.DialSocket(socketPath)
	if err != nil {
		return nil, err
	}
	return c.Conn(), nil
}
