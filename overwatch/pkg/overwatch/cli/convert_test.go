package cli_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
	"time"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
	"google.golang.org/protobuf/encoding/protojson"
)

// ---------------------------------------------------------------------------
// Enum mapping exhaustiveness
// ---------------------------------------------------------------------------

// allEventKinds lists every defined domain EventKind constant. Update this
// list when a new constant is added to pkg/overwatch/event.go.
var allEventKinds = []overwatch.EventKind{
	overwatch.EventKindCreate,
	overwatch.EventKindModify,
	overwatch.EventKindDelete,
	overwatch.EventKindMove,
	overwatch.EventKindAttrib,
	overwatch.EventKindCloseWrite,
}

// allOrigins lists every defined domain Origin constant.
var allOrigins = []overwatch.Origin{
	overwatch.OriginFanotify,
	overwatch.OriginScan,
}

// allGapKinds lists every defined domain GapKind constant.
var allGapKinds = []overwatch.GapKind{
	overwatch.GapStreamStart,
	overwatch.GapOverflow,
	overwatch.GapRingEvicted,
	overwatch.GapSubscriberLagged,
}

// TestEventKindToProto_Exhaustive checks that every domain EventKind maps to a
// non-UNSPECIFIED proto value, and that the names agree.
func TestEventKindToProto_Exhaustive(t *testing.T) {
	for _, k := range allEventKinds {
		pk := cli.EventKindToProto(k)
		if pk == overwatchv1.EventKind_EVENT_KIND_UNSPECIFIED {
			t.Errorf("EventKindToProto(%v) = UNSPECIFIED (missing mapping)", k)
		}
		// Proto enum name must not be empty.
		if pk.String() == "" {
			t.Errorf("EventKindToProto(%v).String() is empty", k)
		}
	}
}

// TestEventKindToProto_Unknown checks that an unknown value maps to UNSPECIFIED.
func TestEventKindToProto_Unknown(t *testing.T) {
	unknown := overwatch.EventKind(99)
	if got := cli.EventKindToProto(unknown); got != overwatchv1.EventKind_EVENT_KIND_UNSPECIFIED {
		t.Errorf("EventKindToProto(unknown) = %v, want UNSPECIFIED", got)
	}
}

// TestOriginToProto_Exhaustive checks that every domain Origin maps to a
// non-UNSPECIFIED proto value.
func TestOriginToProto_Exhaustive(t *testing.T) {
	for _, o := range allOrigins {
		po := cli.OriginToProto(o)
		if po == overwatchv1.Origin_ORIGIN_UNSPECIFIED {
			t.Errorf("OriginToProto(%v) = UNSPECIFIED (missing mapping)", o)
		}
	}
}

// TestGapKindToProto_Exhaustive checks that every domain GapKind maps to a
// non-UNSPECIFIED proto value.
func TestGapKindToProto_Exhaustive(t *testing.T) {
	for _, g := range allGapKinds {
		pg := cli.GapKindToProto(g)
		if pg == overwatchv1.GapKind_GAP_KIND_UNSPECIFIED {
			t.Errorf("GapKindToProto(%v) = UNSPECIFIED (missing mapping)", g)
		}
	}
}

// ---------------------------------------------------------------------------
// Conversion field-by-field
// ---------------------------------------------------------------------------

func fixedTime() time.Time {
	return time.Date(2026, 6, 12, 10, 0, 0, 123456789, time.UTC)
}

func TestStatInfoToProto_NilReturnsNil(t *testing.T) {
	if got := cli.StatInfoToProto(nil); got != nil {
		t.Errorf("StatInfoToProto(nil) = %v, want nil", got)
	}
}

func TestStatInfoToProto_Fields(t *testing.T) {
	now := fixedTime()
	si := &overwatch.StatInfo{
		Size:  4096,
		Mode:  fs.FileMode(0o755) | fs.ModeDir,
		Mtime: now,
		Ctime: now.Add(time.Second),
		Ino:   9999,
		Dev:   1234,
		Nlink: 2,
		Uid:   1000,
		Gid:   100,
	}
	p := cli.StatInfoToProto(si)
	if p == nil {
		t.Fatal("StatInfoToProto returned nil for non-nil input")
	}
	if p.Size != si.Size {
		t.Errorf("Size: got %d, want %d", p.Size, si.Size)
	}
	if p.Mode != uint32(si.Mode) {
		t.Errorf("Mode: got %d, want %d", p.Mode, uint32(si.Mode))
	}
	if !p.Mtime.AsTime().Equal(now) {
		t.Errorf("Mtime: got %v, want %v", p.Mtime.AsTime(), now)
	}
	if !p.Ctime.AsTime().Equal(now.Add(time.Second)) {
		t.Errorf("Ctime: got %v, want %v", p.Ctime.AsTime(), now.Add(time.Second))
	}
	if p.Ino != si.Ino {
		t.Errorf("Ino: got %d, want %d", p.Ino, si.Ino)
	}
	if p.Dev != si.Dev {
		t.Errorf("Dev: got %d, want %d", p.Dev, si.Dev)
	}
	if p.Nlink != si.Nlink {
		t.Errorf("Nlink: got %d, want %d", p.Nlink, si.Nlink)
	}
	if p.Uid != si.Uid {
		t.Errorf("Uid: got %d, want %d", p.Uid, si.Uid)
	}
	if p.Gid != si.Gid {
		t.Errorf("Gid: got %d, want %d", p.Gid, si.Gid)
	}
}

func TestFileEventToProto_DeleteNilStat(t *testing.T) {
	now := fixedTime()
	fe := overwatch.FileEvent{
		Seq:    7,
		Time:   now,
		Kind:   overwatch.EventKindDelete,
		Origin: overwatch.OriginFanotify,
		Path:   "/srv/data/foo.txt",
		Stat:   nil, // absent for DELETE
		IsDir:  false,
	}
	p := cli.FileEventToProto(fe)
	if p.Stat != nil {
		t.Errorf("Stat should be nil for DELETE with no StatInfo, got %v", p.Stat)
	}
	if p.Kind != overwatchv1.EventKind_EVENT_KIND_DELETE {
		t.Errorf("Kind: got %v, want DELETE", p.Kind)
	}
	if p.Path != fe.Path {
		t.Errorf("Path: got %q, want %q", p.Path, fe.Path)
	}
}

func TestFileEventToProto_MoveOldPath(t *testing.T) {
	now := fixedTime()
	fe := overwatch.FileEvent{
		Seq:     10,
		Time:    now,
		Kind:    overwatch.EventKindMove,
		Origin:  overwatch.OriginFanotify,
		Path:    "/srv/data/new.txt",
		OldPath: "/srv/data/old.txt",
		Stat:    nil,
		IsDir:   false,
	}
	p := cli.FileEventToProto(fe)
	if p.Kind != overwatchv1.EventKind_EVENT_KIND_MOVE {
		t.Errorf("Kind: got %v, want MOVE", p.Kind)
	}
	if p.OldPath != fe.OldPath {
		t.Errorf("OldPath: got %q, want %q", p.OldPath, fe.OldPath)
	}
	if p.Path != fe.Path {
		t.Errorf("Path: got %q, want %q", p.Path, fe.Path)
	}
}

func TestFileEventToProto_IsDirSet(t *testing.T) {
	fe := overwatch.FileEvent{
		Seq:   3,
		Time:  fixedTime(),
		Kind:  overwatch.EventKindDelete,
		Path:  "/srv/data/subdir",
		IsDir: true,
	}
	p := cli.FileEventToProto(fe)
	if !p.IsDir {
		t.Error("IsDir: got false, want true")
	}
}

func TestFileEventToProto_WithStat(t *testing.T) {
	now := fixedTime()
	si := &overwatch.StatInfo{
		Size:  1024,
		Mode:  0o644,
		Mtime: now,
		Ctime: now,
		Ino:   1,
		Dev:   2,
		Nlink: 1,
		Uid:   0,
		Gid:   0,
	}
	fe := overwatch.FileEvent{
		Seq:    1,
		Time:   now,
		Kind:   overwatch.EventKindCreate,
		Origin: overwatch.OriginFanotify,
		Path:   "/srv/data/a.txt",
		Stat:   si,
	}
	p := cli.FileEventToProto(fe)
	if p.Stat == nil {
		t.Fatal("Stat should be non-nil")
	}
	if p.Stat.Size != si.Size {
		t.Errorf("Stat.Size: got %d, want %d", p.Stat.Size, si.Size)
	}
}

func TestGapMarkerToProto_Fields(t *testing.T) {
	now := fixedTime()
	gm := overwatch.GapMarker{Seq: 5, Time: now, Kind: overwatch.GapOverflow}
	p := cli.GapMarkerToProto(gm)
	if p.Seq != gm.Seq {
		t.Errorf("Seq: got %d, want %d", p.Seq, gm.Seq)
	}
	if !p.Time.AsTime().Equal(now) {
		t.Errorf("Time: got %v, want %v", p.Time.AsTime(), now)
	}
	if p.Kind != overwatchv1.GapKind_GAP_KIND_OVERFLOW {
		t.Errorf("Kind: got %v, want OVERFLOW", p.Kind)
	}
}

func TestItemToSubscribeResponse_EventBranch(t *testing.T) {
	fe := overwatch.FileEvent{Seq: 1, Kind: overwatch.EventKindCreate, Path: "/a"}
	it := overwatch.NewFileEventItem(fe)
	resp := cli.ItemToSubscribeResponse(it)
	if resp.GetEvent() == nil {
		t.Error("expected event branch, got nil")
	}
	if resp.GetGap() != nil {
		t.Error("gap branch should be nil for event item")
	}
}

func TestItemToSubscribeResponse_GapBranch(t *testing.T) {
	gm := overwatch.GapMarker{Seq: 2, Kind: overwatch.GapStreamStart}
	it := overwatch.NewGapItem(gm)
	resp := cli.ItemToSubscribeResponse(it)
	if resp.GetGap() == nil {
		t.Error("expected gap branch, got nil")
	}
	if resp.GetEvent() != nil {
		t.Error("event branch should be nil for gap item")
	}
}

// ---------------------------------------------------------------------------
// jsonl format: line count, valid JSON, round-trip
// ---------------------------------------------------------------------------

func TestSubscribeResponseWriter_LineFormat(t *testing.T) {
	now := fixedTime()
	items := []overwatch.Item{
		overwatch.NewFileEventItem(overwatch.FileEvent{
			Seq:    1,
			Time:   now,
			Kind:   overwatch.EventKindCreate,
			Origin: overwatch.OriginFanotify,
			Path:   "/srv/data/foo.txt",
			Stat: &overwatch.StatInfo{
				Size: 512, Mode: 0o644, Mtime: now, Ctime: now,
				Ino: 10, Dev: 5, Nlink: 1, Uid: 1000, Gid: 1000,
			},
		}),
		overwatch.NewGapItem(overwatch.GapMarker{
			Seq:  2,
			Time: now,
			Kind: overwatch.GapStreamStart,
		}),
		overwatch.NewFileEventItem(overwatch.FileEvent{
			Seq:     3,
			Time:    now,
			Kind:    overwatch.EventKindMove,
			Origin:  overwatch.OriginFanotify,
			Path:    "/srv/data/new.txt",
			OldPath: "/srv/data/old.txt",
		}),
	}

	var buf bytes.Buffer
	w := cli.NewSubscribeResponseWriter(&buf)
	for _, it := range items {
		if err := w.Write(it); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	output := buf.String()
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != len(items) {
		t.Fatalf("got %d lines, want %d", len(lines), len(items))
	}

	// Verify each line is valid JSON.
	for i, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Errorf("line %d is not valid JSON: %q", i, line)
		}
		// Verify no embedded newlines within a line.
		if strings.ContainsRune(line, '\n') {
			t.Errorf("line %d contains an embedded newline", i)
		}
	}

	// Verify the buffer ends with exactly one newline per item (the split above
	// already checks count; additionally verify the last byte is '\n').
	if len(output) == 0 || output[len(output)-1] != '\n' {
		t.Error("output does not end with '\\n'")
	}
}

// TestSubscribeResponseWriter_RoundTrip verifies that each emitted line can be
// unmarshalled back into a SubscribeResponse that equals the original message.
func TestSubscribeResponseWriter_RoundTrip(t *testing.T) {
	now := fixedTime()
	items := []overwatch.Item{
		overwatch.NewFileEventItem(overwatch.FileEvent{
			Seq:    42,
			Time:   now,
			Kind:   overwatch.EventKindCloseWrite,
			Origin: overwatch.OriginFanotify,
			Path:   "/srv/data/bar.bin",
			Stat: &overwatch.StatInfo{
				Size: 8192, Mode: 0o600, Mtime: now, Ctime: now,
				Ino: 77, Dev: 3, Nlink: 1, Uid: 500, Gid: 500,
			},
			IsDir: false,
		}),
		overwatch.NewGapItem(overwatch.GapMarker{
			Seq:  43,
			Time: now,
			Kind: overwatch.GapRingEvicted,
		}),
		// DELETE with nil Stat
		overwatch.NewFileEventItem(overwatch.FileEvent{
			Seq:    44,
			Time:   now,
			Kind:   overwatch.EventKindDelete,
			Origin: overwatch.OriginFanotify,
			Path:   "/srv/data/gone.txt",
			Stat:   nil,
			IsDir:  false,
		}),
		// MOVE with OldPath
		overwatch.NewFileEventItem(overwatch.FileEvent{
			Seq:     45,
			Time:    now,
			Kind:    overwatch.EventKindMove,
			Origin:  overwatch.OriginFanotify,
			Path:    "/srv/data/after.txt",
			OldPath: "/srv/data/before.txt",
			IsDir:   false,
		}),
		// Directory DELETE (IsDir = true)
		overwatch.NewFileEventItem(overwatch.FileEvent{
			Seq:   46,
			Time:  now,
			Kind:  overwatch.EventKindDelete,
			Path:  "/srv/data/subdir",
			IsDir: true,
		}),
	}

	unmarshalOpts := protojson.UnmarshalOptions{}

	var buf bytes.Buffer
	w := cli.NewSubscribeResponseWriter(&buf)
	// Also build the original proto messages for comparison.
	originals := make([]*overwatchv1.SubscribeResponse, len(items))
	for i, it := range items {
		originals[i] = cli.ItemToSubscribeResponse(it)
		if err := w.Write(it); err != nil {
			t.Fatalf("Write[%d]: %v", err, i)
		}
	}

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != len(items) {
		t.Fatalf("line count mismatch: got %d, want %d", len(lines), len(items))
	}

	for i, line := range lines {
		var got overwatchv1.SubscribeResponse
		if err := unmarshalOpts.Unmarshal([]byte(line), &got); err != nil {
			t.Errorf("line %d: Unmarshal error: %v", i, err)
			continue
		}
		want := originals[i]
		// Compare by re-marshalling to a canonical form (proto.Equal is ideal
		// but requires importing proto; re-marshalling both catches field-level
		// mismatches without adding a dep).
		gotBytes, _ := marshalForCompare(&got)
		wantBytes, _ := marshalForCompare(want)
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Errorf("line %d round-trip mismatch:\n  got:  %s\n  want: %s", i, gotBytes, wantBytes)
		}
	}
}

// marshalForCompare produces a deterministic JSON encoding for comparison.
// We use protojson with EmitUnpopulated=false and UseProtoNames=true, same as
// the writer, so the round-trip comparison is self-consistent.
func marshalForCompare(msg *overwatchv1.SubscribeResponse) ([]byte, error) {
	opts := protojson.MarshalOptions{
		UseProtoNames:   true,
		EmitUnpopulated: false,
	}
	return opts.Marshal(msg)
}
