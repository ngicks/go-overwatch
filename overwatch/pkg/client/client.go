// Package client is a thin, dependency-light gRPC client for the overwatch
// daemon. It wraps the generated OverwatchService stub with connection helpers
// so consumers (the CLI, reconcilers, ...) do not re-implement dialing and
// stream plumbing.
//
// It imports only the generated wire types and grpc — none of the server-side
// (Linux-only, CAP_SYS_ADMIN) packages — so it builds and runs on any platform
// and is safe to depend on from out-of-host consumers.
package client

import (
	"context"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
)

// Client is a connected overwatch gRPC client. Construct one with [Dial] or
// [DialSocket] and release it with [Client.Close].
type Client struct {
	conn *grpc.ClientConn
	svc  overwatchv1.OverwatchServiceClient
}

// DialSocket connects to a daemon listening on the unix socket at socketPath.
//
// The dial is lazy (grpc.NewClient): the first RPC triggers the actual
// connection, so a wrong path or a stopped daemon surfaces on the first call
// rather than here.
func DialSocket(socketPath string) (*Client, error) {
	return Dial("unix://" + socketPath)
}

// Dial connects to target, a gRPC target string such as
// "unix:///run/overwatch/default/default.sock" or "127.0.0.1:9090".
//
// Transport credentials are insecure: overwatch exposes no authentication, so
// use this only over a unix socket or a trusted/loopback network.
func Dial(target string) (*Client, error) {
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", target, err)
	}
	return &Client{conn: conn, svc: overwatchv1.NewOverwatchServiceClient(conn)}, nil
}

// Close releases the underlying connection.
func (c *Client) Close() error { return c.conn.Close() }

// Conn returns the underlying gRPC connection for callers that need it
// directly (e.g. to construct a different generated client).
func (c *Client) Conn() *grpc.ClientConn { return c.conn }

// Service returns the raw generated service client for RPCs not wrapped here.
func (c *Client) Service() overwatchv1.OverwatchServiceClient { return c.svc }

// Subscribe opens the live-event + gap-marker stream. On any GapMarker the
// caller must reconcile via [Client.Scan]; the daemon keeps no journal.
func (c *Client) Subscribe(
	ctx context.Context,
	req *overwatchv1.SubscribeRequest,
) (grpc.ServerStreamingClient[overwatchv1.SubscribeResponse], error) {
	return c.svc.Subscribe(ctx, req)
}

// Scan opens a paced, client-pulled walk of req.Root (which must be under a
// configured watch root). Used to rebuild state after a gap.
func (c *Client) Scan(
	ctx context.Context,
	req *overwatchv1.ScanRequest,
) (grpc.ServerStreamingClient[overwatchv1.ScanResponse], error) {
	return c.svc.Scan(ctx, req)
}

// Status returns daemon health and ring position.
func (c *Client) Status(
	ctx context.Context,
	req *overwatchv1.StatusRequest,
) (*overwatchv1.StatusResponse, error) {
	return c.svc.Status(ctx, req)
}
