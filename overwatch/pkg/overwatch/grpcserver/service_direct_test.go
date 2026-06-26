package grpcserver_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	overwatch "github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/grpcserver"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
	"google.golang.org/grpc/metadata"
)

// errSend is the canned error returned by the fake streams when a send fails.
var errSend = errors.New("fake stream: send failed")

// fakeStream is a minimal grpc.ServerStreamingServer implementation used to
// drive Service.Scan / Service.Subscribe directly (without a network server).
// Its Context never gets cancelled by the test, so the handlers' Send error
// branch is exercised rather than the context-cancel branch.
//
// failAfter controls when Send starts returning errSend: the first failAfter
// calls succeed, and every call from then on fails. failAfter == 0 fails on the
// very first Send.
type fakeStream[T any] struct {
	ctx       context.Context
	failAfter int
	sent      int
	received  []*T
}

func (s *fakeStream[T]) Send(m *T) error {
	if s.sent >= s.failAfter {
		s.sent++
		return errSend
	}
	s.sent++
	s.received = append(s.received, m)
	return nil
}

func (s *fakeStream[T]) Context() context.Context     { return s.ctx }
func (s *fakeStream[T]) SetHeader(metadata.MD) error  { return nil }
func (s *fakeStream[T]) SendHeader(metadata.MD) error { return nil }
func (s *fakeStream[T]) SetTrailer(metadata.MD)       {}
func (s *fakeStream[T]) SendMsg(any) error            { return nil }
func (s *fakeStream[T]) RecvMsg(any) error            { return nil }

// directService builds a Service directly over a fresh Watcher + scan engine
// for the temp watch root in cfg.
func directService(t *testing.T, cfg overwatch.Config) *grpcserver.Service {
	t.Helper()
	w := testWatcher(t, cfg)
	roots := make([]string, len(cfg.Watch))
	for i, wr := range cfg.Watch {
		roots[i] = wr.Root
	}
	return grpcserver.NewService(w, scan.New(cfg.Limits), roots)
}

// TestScanBatchFlushSendError drives Service.Scan directly against a tree with
// more than scanStreamBatchSize files using a stream that fails on the first
// Send. The Scan handler hits its full-batch flush error branch.
func TestScanBatchFlushSendError(t *testing.T) {
	cfg := testCfg(t)
	root := cfg.Watch[0].Root

	// 200 files in one directory exceeds the 128-entry batch, so a full batch is
	// flushed mid-walk and the failing Send is hit there.
	for i := range 200 {
		f, err := os.Create(filepath.Join(root, "f"+strconv.Itoa(i)+".txt"))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		f.Close()
	}

	svc := directService(t, cfg)
	stream := &fakeStream[overwatchv1.ScanResponse]{ctx: t.Context(), failAfter: 0}

	err := svc.Scan(&overwatchv1.ScanRequest{Root: root, MaxOpsPerSec: 100000}, stream)
	if !errors.Is(err, errSend) {
		t.Fatalf("Scan: err = %v, want %v", err, errSend)
	}
}

// TestScanDoneSendError drives Service.Scan directly against a small tree (fewer
// than scanStreamBatchSize files) so no full batch flushes mid-walk. The stream
// succeeds on the trailing batch flush but fails on the terminal Done send,
// exercising the done/cursor send error branch.
func TestScanDoneSendError(t *testing.T) {
	cfg := testCfg(t)
	root := cfg.Watch[0].Root

	for i := range 5 {
		f, err := os.Create(filepath.Join(root, "f"+strconv.Itoa(i)+".txt"))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		f.Close()
	}

	svc := directService(t, cfg)
	// The trailing batch (the small observation set) is sent first and succeeds;
	// the very next send is the Done item, which fails.
	stream := &fakeStream[overwatchv1.ScanResponse]{ctx: t.Context(), failAfter: 1}

	err := svc.Scan(&overwatchv1.ScanRequest{Root: root, MaxOpsPerSec: 100000}, stream)
	if !errors.Is(err, errSend) {
		t.Fatalf("Scan: err = %v, want %v", err, errSend)
	}
}

// TestSubscribeSendErrorDirect drives Service.Subscribe directly: events are
// pre-published to the ring and replayed to a stream that fails on the first
// Send. The handler must surface the send error (its iterator runs with a live
// context so the send-error branch — not the cancel branch — is taken).
func TestSubscribeSendErrorDirect(t *testing.T) {
	cfg := testCfg(t)
	root := cfg.Watch[0].Root

	w := testWatcher(t, cfg)
	w.Publish(overwatch.NewFileEventItem(overwatch.FileEvent{
		Kind:   overwatch.EventKindCreate,
		Origin: overwatch.OriginFanotify,
		Path:   filepath.Join(root, "a.txt"),
	}))

	roots := []string{root}
	svc := grpcserver.NewService(w, scan.New(cfg.Limits), roots)

	stream := &fakeStream[overwatchv1.SubscribeResponse]{ctx: t.Context(), failAfter: 0}
	err := svc.Subscribe(&overwatchv1.SubscribeRequest{FromSeq: 1}, stream)
	if !errors.Is(err, errSend) {
		t.Fatalf("Subscribe: err = %v, want %v", err, errSend)
	}
}
