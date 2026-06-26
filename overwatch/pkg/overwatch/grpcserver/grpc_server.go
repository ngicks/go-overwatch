// Package grpcserver wires the overwatch domain types to the gRPC service.
// It implements overwatchv1.OverwatchServiceServer backed by *overwatch.Watcher
// and provides ServeGRPC to bring up a unix-socket (and optional TCP) gRPC server.
package grpcserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	overwatch "github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

const gracefulStopTimeout = 5 * time.Second

// Service implements overwatchv1.OverwatchServiceServer backed by a *Watcher
// and a *scan.Engine (composed at this layer per plan decision 10).
type Service struct {
	overwatchv1.UnimplementedOverwatchServiceServer
	w   *overwatch.Watcher
	eng *scan.Engine
	// watchRoots are the cleaned configured roots; Scan requests must target a
	// subtree of one of them.
	watchRoots []string
}

// NewService returns a new Service backed by w and eng. eng may be nil, in
// which case Scan responds Unimplemented. watchRoots are the configured watch
// roots used to validate ScanRequest.root.
func NewService(w *overwatch.Watcher, eng *scan.Engine, watchRoots []string) *Service {
	roots := make([]string, len(watchRoots))
	for i, r := range watchRoots {
		roots[i] = filepath.Clean(r)
	}
	return &Service{w: w, eng: eng, watchRoots: roots}
}

// Subscribe implements the Subscribe RPC. It creates a subscription on the
// Watcher and streams SubscribeResponse messages to the client until the
// client disconnects or the server context is cancelled.
func (s *Service) Subscribe(
	req *overwatchv1.SubscribeRequest,
	stream grpc.ServerStreamingServer[overwatchv1.SubscribeResponse],
) error {
	opts := overwatch.SubscribeOptions{
		FromSeq: req.GetFromSeq(),
		Include: req.GetInclude(),
		Exclude: req.GetExclude(),
	}
	sub, err := s.w.Subscribe(stream.Context(), opts)
	if err != nil {
		return status.Errorf(codes.Internal, "subscribe: %v", err)
	}

	for item, err := range sub.Events() {
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil
			}
			return status.Errorf(codes.Internal, "subscribe: iterator error: %v", err)
		}
		resp := cli.ItemToSubscribeResponse(item)
		if sendErr := stream.Send(resp); sendErr != nil {
			return sendErr
		}
	}
	return nil
}

// scanStreamBatchSize mirrors the jsonl writer's batching policy (PLAN §3.1:
// observations are batched to amortize stream overhead); cursors and the
// terminal done flush immediately.
const scanStreamBatchSize = 128

// Scan implements the Scan RPC: a client-pulled, paced walk of a subtree.
// The requested root must be under a configured watch root.
func (s *Service) Scan(
	req *overwatchv1.ScanRequest,
	stream grpc.ServerStreamingServer[overwatchv1.ScanResponse],
) error {
	if s.eng == nil {
		return status.Error(codes.Unimplemented, "scan engine not configured on this server")
	}
	root := filepath.Clean(req.GetRoot())
	if !filepath.IsAbs(root) {
		return status.Errorf(
			codes.InvalidArgument,
			"scan root %q must be an absolute path",
			req.GetRoot(),
		)
	}
	if !s.underWatchRoot(root) {
		return status.Errorf(codes.InvalidArgument,
			"scan root %q is not under a configured watch root", root)
	}

	var pending []*overwatchv1.Observation
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		err := stream.Send(&overwatchv1.ScanResponse{
			Item: &overwatchv1.ScanResponse_Batch{
				Batch: &overwatchv1.ObservationBatch{Observations: pending},
			},
		})
		pending = nil
		return err
	}

	for it, err := range s.eng.Scan(stream.Context(), scan.Request{
		Root:         root,
		Include:      req.GetInclude(),
		Exclude:      req.GetExclude(),
		MaxOpsPerSec: req.GetMaxOpsPerSec(),
		ResumeCursor: req.GetResumeCursor(),
	}) {
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil // client went away or stream deadline hit
			}
			if errors.Is(err, scan.ErrInvalidRequest) {
				return status.Errorf(codes.InvalidArgument, "scan: %v", err)
			}
			return status.Errorf(codes.Internal, "scan: %v", err)
		}
		switch it.Kind {
		case scan.ItemKindObservation:
			pending = append(pending, cli.ObservationToProto(it.Observation))
			if len(pending) >= scanStreamBatchSize {
				if err := flush(); err != nil {
					return err
				}
			}
		case scan.ItemKindCursor, scan.ItemKindDone:
			if err := flush(); err != nil {
				return err
			}
			if err := stream.Send(cli.ScanItemToScanResponse(it)); err != nil {
				return err
			}
		}
	}
	return flush()
}

// underWatchRoot reports whether cleanedPath equals or is inside one of the
// configured watch roots.
func (s *Service) underWatchRoot(cleanedPath string) bool {
	for _, r := range s.watchRoots {
		if cleanedPath == r || strings.HasPrefix(cleanedPath, r+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// Status implements the Status RPC. It returns a point-in-time snapshot of
// the Watcher's state.
func (s *Service) Status(
	_ context.Context,
	_ *overwatchv1.StatusRequest,
) (*overwatchv1.StatusResponse, error) {
	st := s.w.Status()
	roots := make([]*overwatchv1.WatchRootStatus, len(st.Roots))
	for i, r := range st.Roots {
		roots[i] = &overwatchv1.WatchRootStatus{
			Root:   r.Root,
			FsType: r.FsType,
			Fsid:   r.Fsid,
			Marked: r.Marked,
			Error:  r.Error,
		}
	}
	return &overwatchv1.StatusResponse{
		Version:     st.Version,
		Roots:       roots,
		RingHeadSeq: st.RingHeadSeq,
		RingTailSeq: st.RingTailSeq,
		Subscribers: uint32(st.SubscriberCount),
		ActiveScans: func() uint32 {
			if s.eng != nil {
				return uint32(s.eng.ActiveScans())
			}
			return uint32(st.ActiveScans)
		}(),
	}, nil
}

// ServeGRPC starts the gRPC server on the unix socket at cfg.UnixSocketPath()
// (and optionally on a TCP address if cfg.Listen.TCP is non-empty). It creates
// the per-instance runtime directory, removes any stale socket file, registers
// the OverwatchService and server reflection, and serves until ctx is cancelled.
// On shutdown it calls GracefulStop, falling back to Stop after gracefulStopTimeout.
// The socket file is removed on exit. ServeGRPC never calls os.Exit.
//
// eng serves the Scan RPC (plan decision 10: the scan engine is composed at
// this layer, next to the Watcher). It may be nil, in which case Scan responds
// Unimplemented. The caller is responsible for also wiring the engine into the
// Watcher via SetDirInvalidator so live events invalidate the dir cache.
func ServeGRPC(
	ctx context.Context,
	cfg overwatch.Config,
	w *overwatch.Watcher,
	eng *scan.Engine,
	opts ...grpc.ServerOption,
) error {
	// Create per-instance runtime directory.
	socketPath := cfg.UnixSocketPath()
	dir := filepath.Dir(socketPath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return fmt.Errorf("grpcserver: create runtime dir %q: %w", dir, err)
	}

	// Remove stale socket file.
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("grpcserver: remove stale socket %q: %w", socketPath, err)
	}
	defer os.Remove(socketPath) //nolint:errcheck // best-effort cleanup

	// Create unix listener.
	unixLis, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("grpcserver: listen unix %q: %w", socketPath, err)
	}
	// Set socket file permissions so group members can connect.
	if err := os.Chmod(socketPath, 0660); err != nil {
		unixLis.Close()
		return fmt.Errorf("grpcserver: chmod socket %q: %w", socketPath, err)
	}

	// Optional TCP listener.
	var tcpLis net.Listener
	if cfg.Listen.TCP != "" {
		tcpLis, err = net.Listen("tcp", cfg.Listen.TCP)
		if err != nil {
			unixLis.Close()
			return fmt.Errorf("grpcserver: listen tcp %q: %w", cfg.Listen.TCP, err)
		}
	}

	// Build gRPC server.
	grpcSrv := grpc.NewServer(opts...)
	roots := make([]string, len(cfg.Watch))
	for i, wr := range cfg.Watch {
		roots[i] = wr.Root
	}
	overwatchv1.RegisterOverwatchServiceServer(grpcSrv, NewService(w, eng, roots))
	reflection.Register(grpcSrv)

	// Serve on all listeners concurrently; shut down when ctx is cancelled.
	eg, egCtx := errgroup.WithContext(ctx)

	serveOn := func(lis net.Listener) {
		eg.Go(func() error {
			if err := grpcSrv.Serve(lis); err != nil {
				// grpcSrv.Stop/GracefulStop closes the listener, which makes
				// Serve return; treat that as a clean stop.
				select {
				case <-egCtx.Done():
					return nil
				default:
					return fmt.Errorf("grpcserver: serve: %w", err)
				}
			}
			return nil
		})
	}
	serveOn(unixLis)
	if tcpLis != nil {
		serveOn(tcpLis)
	}

	// Wait for ctx cancellation, then gracefully stop.
	eg.Go(func() error {
		select {
		case <-ctx.Done():
		case <-egCtx.Done():
			// One of the serve goroutines errored; stop the server.
		}
		stopDone := make(chan struct{})
		go func() {
			grpcSrv.GracefulStop()
			close(stopDone)
		}()
		timer := time.NewTimer(gracefulStopTimeout)
		defer timer.Stop()
		select {
		case <-stopDone:
		case <-timer.C:
			grpcSrv.Stop()
		}
		return nil
	})

	return eg.Wait()
}
