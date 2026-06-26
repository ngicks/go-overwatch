package cli_test

import (
	"bytes"
	"errors"
	"io/fs"
	"strings"
	"testing"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
	"google.golang.org/protobuf/encoding/protojson"
)

// ---------------------------------------------------------------------------
// errWriter is an io.Writer that fails after allowOK successful writes. It lets
// tests exercise the error branches of the jsonl writers and walk runners.
// ---------------------------------------------------------------------------

type errWriter struct {
	allowOK int   // number of Write calls that succeed before failing
	calls   int   // number of Write calls seen so far
	err     error // error returned once the budget is exhausted
}

var errWrite = errors.New("errWriter: forced write failure")

func (w *errWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > w.allowOK {
		return 0, w.err
	}
	return len(p), nil
}

// ---------------------------------------------------------------------------
// convert.go: GapKindToProto unknown branch (the only convert.go branch the
// existing convert_test.go does not already cover).
// ---------------------------------------------------------------------------

func TestGapKindToProto_Unknown(t *testing.T) {
	unknown := overwatch.GapKind(99)
	if got := cli.GapKindToProto(unknown); got != overwatchv1.GapKind_GAP_KIND_UNSPECIFIED {
		t.Errorf("GapKindToProto(unknown) = %v, want UNSPECIFIED", got)
	}
}

// ---------------------------------------------------------------------------
// scan_convert.go: ObservationToProto / ScanItemToScanResponse
// ---------------------------------------------------------------------------

func sampleStat() *overwatch.StatInfo {
	now := fixedTime()
	return &overwatch.StatInfo{
		Size:  2048,
		Mode:  fs.FileMode(0o644),
		Mtime: now,
		Ctime: now,
		Ino:   321,
		Dev:   7,
		Nlink: 1,
		Uid:   1000,
		Gid:   1000,
	}
}

func TestObservationToProto_Fields(t *testing.T) {
	si := sampleStat()
	obs := scan.Observation{Path: "/srv/data/x.txt", Stat: si}
	p := cli.ObservationToProto(obs)
	if p.GetPath() != obs.Path {
		t.Errorf("Path: got %q, want %q", p.GetPath(), obs.Path)
	}
	if p.GetStat() == nil {
		t.Fatal("Stat should be non-nil")
	}
	if p.GetStat().GetSize() != si.Size {
		t.Errorf("Stat.Size: got %d, want %d", p.GetStat().GetSize(), si.Size)
	}
	if p.GetStat().GetIno() != si.Ino {
		t.Errorf("Stat.Ino: got %d, want %d", p.GetStat().GetIno(), si.Ino)
	}
}

func TestObservationToProto_NilStat(t *testing.T) {
	obs := scan.Observation{Path: "/srv/data/dir", Stat: nil}
	p := cli.ObservationToProto(obs)
	if p.GetStat() != nil {
		t.Errorf("Stat should be nil when Observation.Stat is nil, got %v", p.GetStat())
	}
	if p.GetPath() != obs.Path {
		t.Errorf("Path: got %q, want %q", p.GetPath(), obs.Path)
	}
}

func TestScanItemToScanResponse_Observation(t *testing.T) {
	it := scan.Item{
		Kind:        scan.ItemKindObservation,
		Observation: scan.Observation{Path: "/a/b", Stat: sampleStat()},
	}
	resp := cli.ScanItemToScanResponse(it)
	batch := resp.GetBatch()
	if batch == nil {
		t.Fatal("expected batch branch for Observation item")
	}
	if n := len(batch.GetObservations()); n != 1 {
		t.Fatalf("Observations len: got %d, want 1", n)
	}
	if batch.GetObservations()[0].GetPath() != "/a/b" {
		t.Errorf("Path: got %q, want /a/b", batch.GetObservations()[0].GetPath())
	}
}

func TestScanItemToScanResponse_Cursor(t *testing.T) {
	want := []byte{0x01, 0x02, 0x03}
	it := scan.Item{Kind: scan.ItemKindCursor, Cursor: scan.Cursor{Bytes: want}}
	resp := cli.ScanItemToScanResponse(it)
	if resp.GetCursor() == nil {
		t.Fatal("expected cursor branch for Cursor item")
	}
	if !bytes.Equal(resp.GetCursor().GetCursor(), want) {
		t.Errorf("Cursor bytes: got %v, want %v", resp.GetCursor().GetCursor(), want)
	}
}

func TestScanItemToScanResponse_Done(t *testing.T) {
	it := scan.Item{
		Kind: scan.ItemKindDone,
		Done: scan.Done{DirsVisited: 5, EntriesObserved: 42},
	}
	resp := cli.ScanItemToScanResponse(it)
	done := resp.GetDone()
	if done == nil {
		t.Fatal("expected done branch for Done item")
	}
	if done.GetDirsVisited() != 5 {
		t.Errorf("DirsVisited: got %d, want 5", done.GetDirsVisited())
	}
	if done.GetEntriesObserved() != 42 {
		t.Errorf("EntriesObserved: got %d, want 42", done.GetEntriesObserved())
	}
}

func TestScanItemToScanResponse_UnknownKindFallback(t *testing.T) {
	// Kind 0 is not a valid ItemKind; the function must fall back to an empty Done.
	it := scan.Item{Kind: scan.ItemKind(0)}
	resp := cli.ScanItemToScanResponse(it)
	if resp.GetDone() == nil {
		t.Fatal("unknown kind should fall back to an (empty) Done branch")
	}
	if resp.GetDone().GetDirsVisited() != 0 || resp.GetDone().GetEntriesObserved() != 0 {
		t.Errorf("fallback Done should be zero-valued, got %v", resp.GetDone())
	}
}

// ---------------------------------------------------------------------------
// jsonl.go: ScanResponseWriter (Write / Flush / flushBatch)
// ---------------------------------------------------------------------------

func obsItem(path string) scan.Item {
	return scan.Item{
		Kind:        scan.ItemKindObservation,
		Observation: scan.Observation{Path: path, Stat: sampleStat()},
	}
}

// splitLines splits the buffer into its constituent JSON lines (trailing
// newline stripped). An empty buffer yields zero lines.
func splitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func TestScanResponseWriter_ObservationBufferedThenFlush(t *testing.T) {
	var buf bytes.Buffer
	w := cli.NewScanResponseWriter(&buf)

	// A handful of observations stay buffered (below scanBatchSize=128).
	for range 3 {
		if err := w.Write(obsItem("/a/file")); err != nil {
			t.Fatalf("Write observation: %v", err)
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("observations below batch size must not flush; got %q", buf.String())
	}

	// Flush emits exactly one ObservationBatch line containing all 3.
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	lines := splitLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("Flush should emit one batch line, got %d lines", len(lines))
	}
	var resp overwatchv1.ScanResponse
	if err := protojson.Unmarshal([]byte(lines[0]), &resp); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if n := len(resp.GetBatch().GetObservations()); n != 3 {
		t.Fatalf("batch should hold 3 observations, got %d", n)
	}
}

func TestScanResponseWriter_FlushEmptyIsNoop(t *testing.T) {
	var buf bytes.Buffer
	w := cli.NewScanResponseWriter(&buf)
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush on empty: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("Flush on empty buffer must write nothing, got %q", buf.String())
	}
}

func TestScanResponseWriter_AutoFlushAtBatchSize(t *testing.T) {
	var buf bytes.Buffer
	w := cli.NewScanResponseWriter(&buf)

	// Writing scanBatchSize (128) observations triggers an automatic flush.
	const batchSize = 128
	for i := range batchSize {
		if err := w.Write(obsItem("/a/file")); err != nil {
			t.Fatalf("Write[%d]: %v", i, err)
		}
	}
	lines := splitLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("reaching batch size should auto-flush one line, got %d", len(lines))
	}
	var resp overwatchv1.ScanResponse
	if err := protojson.Unmarshal([]byte(lines[0]), &resp); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if n := len(resp.GetBatch().GetObservations()); n != batchSize {
		t.Fatalf("auto-flushed batch should hold %d, got %d", batchSize, n)
	}
}

func TestScanResponseWriter_CursorFlushesPending(t *testing.T) {
	var buf bytes.Buffer
	w := cli.NewScanResponseWriter(&buf)

	// Two pending observations, then a Cursor: the cursor must flush the
	// pending batch first, then emit the cursor line.
	for range 2 {
		if err := w.Write(obsItem("/a/file")); err != nil {
			t.Fatalf("Write observation: %v", err)
		}
	}
	cur := scan.Item{Kind: scan.ItemKindCursor, Cursor: scan.Cursor{Bytes: []byte{9, 8, 7}}}
	if err := w.Write(cur); err != nil {
		t.Fatalf("Write cursor: %v", err)
	}

	lines := splitLines(buf.String())
	if len(lines) != 2 {
		t.Fatalf("expected batch line + cursor line = 2, got %d", len(lines))
	}
	var batchResp overwatchv1.ScanResponse
	if err := protojson.Unmarshal([]byte(lines[0]), &batchResp); err != nil {
		t.Fatalf("Unmarshal batch: %v", err)
	}
	if batchResp.GetBatch() == nil {
		t.Error("first line should be the pending ObservationBatch")
	}
	var cursorResp overwatchv1.ScanResponse
	if err := protojson.Unmarshal([]byte(lines[1]), &cursorResp); err != nil {
		t.Fatalf("Unmarshal cursor: %v", err)
	}
	if !bytes.Equal(cursorResp.GetCursor().GetCursor(), []byte{9, 8, 7}) {
		t.Errorf("cursor bytes: got %v, want [9 8 7]", cursorResp.GetCursor().GetCursor())
	}
}

func TestScanResponseWriter_DoneFlushesPending(t *testing.T) {
	var buf bytes.Buffer
	w := cli.NewScanResponseWriter(&buf)

	if err := w.Write(obsItem("/a/file")); err != nil {
		t.Fatalf("Write observation: %v", err)
	}
	done := scan.Item{Kind: scan.ItemKindDone, Done: scan.Done{DirsVisited: 1, EntriesObserved: 1}}
	if err := w.Write(done); err != nil {
		t.Fatalf("Write done: %v", err)
	}

	lines := splitLines(buf.String())
	if len(lines) != 2 {
		t.Fatalf("expected batch line + done line = 2, got %d", len(lines))
	}
	var doneResp overwatchv1.ScanResponse
	if err := protojson.Unmarshal([]byte(lines[1]), &doneResp); err != nil {
		t.Fatalf("Unmarshal done: %v", err)
	}
	if doneResp.GetDone() == nil {
		t.Error("last line should be the Done message")
	}
}

func TestScanResponseWriter_DefaultKindIsNoop(t *testing.T) {
	var buf bytes.Buffer
	w := cli.NewScanResponseWriter(&buf)
	if err := w.Write(scan.Item{Kind: scan.ItemKind(0)}); err != nil {
		t.Fatalf("Write unknown kind: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("unknown kind should write nothing, got %q", buf.String())
	}
}

// ---------------------------------------------------------------------------
// jsonl.go: error branches via a failing io.Writer
// ---------------------------------------------------------------------------

func TestScanResponseWriter_FlushWriteError(t *testing.T) {
	w := cli.NewScanResponseWriter(&errWriter{allowOK: 0, err: errWrite})
	if err := w.Write(obsItem("/a/file")); err != nil {
		t.Fatalf("buffered Write should not fail: %v", err)
	}
	// Flush attempts the underlying write, which fails.
	if err := w.Flush(); !errors.Is(err, errWrite) {
		t.Fatalf("Flush should surface the writer error, got %v", err)
	}
}

func TestScanResponseWriter_CursorWriteError(t *testing.T) {
	// allowOK=0: the very first underlying write (the cursor line, no pending
	// observations) fails.
	w := cli.NewScanResponseWriter(&errWriter{allowOK: 0, err: errWrite})
	cur := scan.Item{Kind: scan.ItemKindCursor, Cursor: scan.Cursor{Bytes: []byte{1}}}
	if err := w.Write(cur); !errors.Is(err, errWrite) {
		t.Fatalf("cursor Write should surface writer error, got %v", err)
	}
}

func TestScanResponseWriter_CursorFlushPendingError(t *testing.T) {
	// One pending observation, then a cursor. The pending flush (first write)
	// fails before the cursor line is attempted.
	w := cli.NewScanResponseWriter(&errWriter{allowOK: 0, err: errWrite})
	if err := w.Write(obsItem("/a/file")); err != nil {
		t.Fatalf("buffered Write should not fail: %v", err)
	}
	cur := scan.Item{Kind: scan.ItemKindCursor, Cursor: scan.Cursor{Bytes: []byte{1}}}
	if err := w.Write(cur); !errors.Is(err, errWrite) {
		t.Fatalf("cursor Write should surface pending-flush error, got %v", err)
	}
}

func TestScanResponseWriter_DoneWriteError(t *testing.T) {
	w := cli.NewScanResponseWriter(&errWriter{allowOK: 0, err: errWrite})
	done := scan.Item{Kind: scan.ItemKindDone, Done: scan.Done{}}
	if err := w.Write(done); !errors.Is(err, errWrite) {
		t.Fatalf("done Write should surface writer error, got %v", err)
	}
}

func TestScanResponseWriter_ObservationAutoFlushError(t *testing.T) {
	// Auto-flush at batch size triggers an underlying write that fails.
	w := cli.NewScanResponseWriter(&errWriter{allowOK: 0, err: errWrite})
	var lastErr error
	for range 128 {
		lastErr = w.Write(obsItem("/a/file"))
		if lastErr != nil {
			break
		}
	}
	if !errors.Is(lastErr, errWrite) {
		t.Fatalf("auto-flush at batch size should surface writer error, got %v", lastErr)
	}
}

// ---------------------------------------------------------------------------
// jsonl.go: writeJSONLMessage error branches (newline write + body write)
// ---------------------------------------------------------------------------

func TestWriteProtoJSONL_BodyWriteError(t *testing.T) {
	// allowOK=0: the marshalled-body write fails immediately.
	msg := &overwatchv1.StatusResponse{Version: "v"}
	if err := cli.WriteProtoJSONL(
		&errWriter{allowOK: 0, err: errWrite},
		msg,
	); !errors.Is(
		err,
		errWrite,
	) {
		t.Fatalf("body write error should propagate, got %v", err)
	}
}

func TestWriteProtoJSONL_NewlineWriteError(t *testing.T) {
	// allowOK=1: the body write succeeds, the trailing newline write fails.
	msg := &overwatchv1.StatusResponse{Version: "v"}
	if err := cli.WriteProtoJSONL(
		&errWriter{allowOK: 1, err: errWrite},
		msg,
	); !errors.Is(
		err,
		errWrite,
	) {
		t.Fatalf("newline write error should propagate, got %v", err)
	}
}

func TestSubscribeResponseWriter_WriteError(t *testing.T) {
	it := overwatch.NewFileEventItem(overwatch.FileEvent{
		Seq: 1, Kind: overwatch.EventKindCreate, Path: "/x",
	})
	w := cli.NewSubscribeResponseWriter(&errWriter{allowOK: 0, err: errWrite})
	if err := w.Write(it); !errors.Is(err, errWrite) {
		t.Fatalf("SubscribeResponseWriter.Write should surface writer error, got %v", err)
	}
}

// TestWriteProtoJSONL_MarshalError deterministically exercises the protojson
// marshal-error branch of writeJSONLMessage. A string field containing invalid
// UTF-8 makes protojson.Marshal fail before any byte is written, so the wrapped
// "protojson marshal" error is returned and the writer is never touched.
func TestWriteProtoJSONL_MarshalError(t *testing.T) {
	// 0xff/0xfe/0xfd is not valid UTF-8; protojson rejects it for string fields.
	msg := &overwatchv1.StatusResponse{Version: string([]byte{0xff, 0xfe, 0xfd})}

	// A writer that would fail if reached — proving marshal fails first and the
	// writer is never invoked (Write would otherwise also error, but with a
	// different error value).
	var buf bytes.Buffer
	err := cli.WriteProtoJSONL(&buf, msg)
	if err == nil {
		t.Fatal("expected a marshal error for an invalid-UTF-8 string field")
	}
	if !strings.Contains(err.Error(), "protojson marshal") {
		t.Errorf("error should be the wrapped protojson marshal failure; got %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("nothing should be written when marshal fails; got %q", buf.String())
	}
}
