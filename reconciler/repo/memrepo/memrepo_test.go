package memrepo

import (
	"context"
	"testing"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
)

func ev(seq uint64, kind overwatchv1.EventKind, path string) *overwatchv1.FileEvent {
	return &overwatchv1.FileEvent{Seq: seq, Kind: kind, Path: path}
}

func TestApplyMove(t *testing.T) {
	repo := New()
	ctx := context.Background()
	_ = repo.ApplyEvent(ctx, ev(1, overwatchv1.EventKind_EVENT_KIND_CREATE, "/a"))
	_ = repo.ApplyEvent(ctx, &overwatchv1.FileEvent{
		Seq: 2, Kind: overwatchv1.EventKind_EVENT_KIND_MOVE, OldPath: "/a", Path: "/b",
	})

	if repo.Has("/a") {
		t.Error("/a should be gone after move")
	}
	if !repo.Has("/b") {
		t.Error("/b should exist after move")
	}
}

func TestDeleteDirPrunesSubtree(t *testing.T) {
	repo := New()
	ctx := context.Background()
	_ = repo.ApplyEvent(ctx, ev(1, overwatchv1.EventKind_EVENT_KIND_CREATE, "/a"))
	_ = repo.ApplyEvent(ctx, ev(2, overwatchv1.EventKind_EVENT_KIND_CREATE, "/a/b"))
	_ = repo.ApplyEvent(ctx, ev(3, overwatchv1.EventKind_EVENT_KIND_CREATE, "/a/b/c"))

	del := &overwatchv1.FileEvent{
		Seq:   4,
		Kind:  overwatchv1.EventKind_EVENT_KIND_DELETE,
		Path:  "/a",
		IsDir: true,
	}
	_ = repo.ApplyEvent(ctx, del)

	if repo.Len() != 0 {
		t.Errorf("entries = %d, want 0 after dir delete prunes subtree", repo.Len())
	}
}

func TestApplyIdempotentSeq(t *testing.T) {
	repo := New()
	ctx := context.Background()
	_ = repo.ApplyEvent(ctx, ev(5, overwatchv1.EventKind_EVENT_KIND_CREATE, "/x"))
	// Re-applying a stale seq must be a no-op.
	_ = repo.ApplyEvent(ctx, ev(5, overwatchv1.EventKind_EVENT_KIND_DELETE, "/x"))
	if !repo.Has("/x") {
		t.Error("stale-seq delete should have been ignored")
	}
}

func TestScanSweep(t *testing.T) {
	repo := New()
	ctx := context.Background()
	for i, p := range []string{"/x/1", "/x/2", "/x/3"} {
		_ = repo.ApplyEvent(ctx, ev(uint64(i+1), overwatchv1.EventKind_EVENT_KIND_CREATE, p))
	}

	sink, err := repo.BeginScan(ctx, "/x")
	if err != nil {
		t.Fatalf("BeginScan: %v", err)
	}
	// The scan observes only /x/1 and /x/3; /x/2 vanished during the gap.
	_ = sink.Observe(ctx, &overwatchv1.Observation{Path: "/x/1"})
	_ = sink.Observe(ctx, &overwatchv1.Observation{Path: "/x/3"})
	if err := sink.Commit(ctx, 10); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if repo.Has("/x/2") {
		t.Error("/x/2 should have been swept by the scan reconcile")
	}
	if !repo.Has("/x/1") || !repo.Has("/x/3") {
		t.Error("/x/1 and /x/3 should survive the scan")
	}
	if wm, _ := repo.Watermark(ctx); wm != 10 {
		t.Errorf("watermark = %d, want 10", wm)
	}
}
