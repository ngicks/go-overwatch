package reconciler

import (
	"context"
	"io"
	"testing"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
)

// fakeSubStream replays a fixed sequence of responses, then io.EOF.
type fakeSubStream struct {
	resps []*overwatchv1.SubscribeResponse
	i     int
}

func (f *fakeSubStream) Recv() (*overwatchv1.SubscribeResponse, error) {
	if f.i >= len(f.resps) {
		return nil, io.EOF
	}
	r := f.resps[f.i]
	f.i++
	return r, nil
}

// fakeRepo is a minimal Repository for exercising the subscribe loop without a
// real store. BeginScan is unused by driveSubscribe (gaps go to the callback).
type fakeRepo struct {
	applied []*overwatchv1.FileEvent
	wm      uint64
}

func (f *fakeRepo) Watermark(context.Context) (uint64, error) { return f.wm, nil }

func (f *fakeRepo) ApplyEvent(_ context.Context, ev *overwatchv1.FileEvent) error {
	f.applied = append(f.applied, ev)
	f.wm = ev.GetSeq()
	return nil
}

func (f *fakeRepo) BeginScan(context.Context, string) (ScanSink, error) { return nil, nil }

func event(seq uint64, kind overwatchv1.EventKind, path string) *overwatchv1.SubscribeResponse {
	return &overwatchv1.SubscribeResponse{
		Item: &overwatchv1.SubscribeResponse_Event{
			Event: &overwatchv1.FileEvent{Seq: seq, Kind: kind, Path: path},
		},
	}
}

func gap(seq uint64, kind overwatchv1.GapKind) *overwatchv1.SubscribeResponse {
	return &overwatchv1.SubscribeResponse{
		Item: &overwatchv1.SubscribeResponse_Gap{Gap: &overwatchv1.GapMarker{Seq: seq, Kind: kind}},
	}
}

func TestDriveSubscribe(t *testing.T) {
	repo := &fakeRepo{}
	stream := &fakeSubStream{resps: []*overwatchv1.SubscribeResponse{
		event(1, overwatchv1.EventKind_EVENT_KIND_CREATE, "/a"),
		event(2, overwatchv1.EventKind_EVENT_KIND_CREATE, "/a/b"),
		gap(2, overwatchv1.GapKind_GAP_KIND_OVERFLOW),
		event(3, overwatchv1.EventKind_EVENT_KIND_DELETE, "/a/b"),
	}}

	gaps := 0
	err := driveSubscribe(context.Background(), repo, stream,
		func(context.Context, *overwatchv1.GapMarker) error { gaps++; return nil })
	if err != nil {
		t.Fatalf("driveSubscribe: %v", err)
	}

	if gaps != 1 {
		t.Errorf("onGap calls = %d, want 1", gaps)
	}
	if len(repo.applied) != 3 {
		t.Errorf("applied events = %d, want 3", len(repo.applied))
	}
	if repo.wm != 3 {
		t.Errorf("watermark = %d, want 3", repo.wm)
	}
}
