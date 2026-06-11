// Tests for ParseEvents / info-record parsing. These tests run without
// fanotify privileges because they exercise only the pure-Go binary parsing
// layer (event.go). No syscalls are made.
package fanotify

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// ---- buffer builders -------------------------------------------------------
// These helpers mirror the kernel ABI layouts described in linux/fanotify.h so
// we can construct synthetic byte buffers without a real fanotify fd.

// putUint32 / putUint64 write native-endian values, matching parseMetadata and
// parseFIDRecord which use binary.NativeEndian.
func putU16(b []byte, off int, v uint16) {
	binary.NativeEndian.PutUint16(b[off:], v)
}

func putU32(b []byte, off int, v uint32) {
	binary.NativeEndian.PutUint32(b[off:], v)
}

func putU64(b []byte, off int, v uint64) {
	binary.NativeEndian.PutUint64(b[off:], v)
}

// buildMetadata constructs a 24-byte fanotify_event_metadata block.
//
//	offset  size  field
//	  0      4    event_len      (covers the full event including info records)
//	  4      1    vers           (FANOTIFY_METADATA_VERSION = 3)
//	  5      1    reserved
//	  6      2    metadata_len   (size of this header, always 24)
//	  8      8    mask
//	 16      4    fd
//	 20      4    pid
func buildMetadata(eventLen uint32, mask uint64, pid int32) []byte {
	b := make([]byte, fanEventMetaSize)
	putU32(b, 0, eventLen)
	b[4] = 3 // FANOTIFY_METADATA_VERSION
	b[5] = 0 // reserved
	putU16(b, 6, uint16(fanEventMetaSize))
	putU64(b, 8, mask)
	putU32(b, 16, 0xFFFFFFFF) // fd = FAN_NOFD (-1)
	putU32(b, 20, uint32(pid))
	return b
}

// buildInfoHeader constructs a 4-byte fanotify_event_info_header.
//
//	offset  size  field
//	  0      1    info_type
//	  1      1    pad
//	  2      2    len  (total record length including this header)
func buildInfoHeader(infoType uint8, totalLen uint16) []byte {
	b := make([]byte, 4)
	b[0] = infoType
	b[1] = 0
	putU16(b, 2, totalLen)
	return b
}

// buildFSID constructs the 8-byte __kernel_fsid_t body (two int32s).
func buildFSID(val0, val1 int32) []byte {
	b := make([]byte, 8)
	putU32(b, 0, uint32(val0))
	putU32(b, 4, uint32(val1))
	return b
}

// buildFileHandleHeader constructs the 8-byte file_handle header:
//
//	unsigned int  handle_bytes;
//	int           handle_type;
func buildFileHandleHeader(handleBytes uint32, handleType int32) []byte {
	b := make([]byte, 8)
	putU32(b, 0, handleBytes)
	putU32(b, 4, uint32(handleType))
	return b
}

// buildFIDRecord constructs a complete FID-family record body (after the
// 4-byte info header): fsid + file_handle header + f_handle bytes + name
// (NUL-terminated, aligned to 8 bytes if the infoType is a DFID_NAME variant).
//
// name is the entry name or "" for FID/DFID records with no name.
func buildFIDRecordBody(
	fsidVal0, fsidVal1 int32,
	handleType int32,
	handleBytes []byte,
	name string,
) []byte {
	var body []byte
	body = append(body, buildFSID(fsidVal0, fsidVal1)...)
	body = append(body, buildFileHandleHeader(uint32(len(handleBytes)), handleType)...)
	body = append(body, handleBytes...)
	if name != "" {
		body = append(body, []byte(name)...)
		body = append(body, 0) // NUL terminator
		// The kernel 8-byte-aligns the whole record; pad the body so that
		// (4 [header] + len(body)) is a multiple of 8.
		total := 4 + len(body)
		if r := total % 8; r != 0 {
			body = append(body, make([]byte, 8-r)...)
		}
	}
	return body
}

// buildInfoRecord wraps a FID body with a 4-byte info header.
func buildInfoRecord(infoType uint8, body []byte) []byte {
	totalLen := uint16(4 + len(body))
	hdr := buildInfoHeader(infoType, totalLen)
	return append(hdr, body...)
}

// buildEvent assembles a complete fanotify event from metadata + info record bytes.
// The event_len field in the metadata is set to cover the total length.
func buildEvent(mask uint64, pid int32, infoRecords ...[]byte) []byte {
	var infoData []byte
	for _, r := range infoRecords {
		infoData = append(infoData, r...)
	}
	totalLen := uint32(fanEventMetaSize + len(infoData))
	meta := buildMetadata(totalLen, mask, pid)
	return append(meta, infoData...)
}

// ---- helpers for common event shapes ---------------------------------------

// fakeHandle is a simple opaque file handle used throughout these tests.
var fakeHandle = []byte{0xAA, 0xBB, 0xCC, 0xDD}

const (
	fakeHandleType = int32(1)
	fakeFsidVal0   = int32(0x1234)
	fakeFsidVal1   = int32(0x5678)
)

// dfidNameRecord builds a DFID_NAME info record for a given name.
func dfidNameRecord(name string) []byte {
	body := buildFIDRecordBody(fakeFsidVal0, fakeFsidVal1, fakeHandleType, fakeHandle, name)
	return buildInfoRecord(infoTypeDFIDName, body)
}

// oldDFIDRecord builds an OLD_DFID_NAME info record.
func oldDFIDRecord(name string) []byte {
	body := buildFIDRecordBody(fakeFsidVal0, fakeFsidVal1, fakeHandleType, fakeHandle, name)
	return buildInfoRecord(infoTypeOldDFID, body)
}

// newDFIDRecord builds a NEW_DFID_NAME info record.
func newDFIDRecord(name string) []byte {
	body := buildFIDRecordBody(fakeFsidVal0, fakeFsidVal1, fakeHandleType, fakeHandle, name)
	return buildInfoRecord(infoTypeNewDFID, body)
}

// ---- tests -----------------------------------------------------------------

// TestParseEventsSingleDFIDName verifies that a single event carrying a
// DFID_NAME record is parsed into the correct Event fields.
func TestParseEventsSingleDFIDName(t *testing.T) {
	const pid = int32(1234)
	const mask = fanCreate | fanEventOnChild

	rec := dfidNameRecord("hello.txt")
	buf := buildEvent(mask, pid, rec)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents returned unexpected error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}

	e := events[0]
	if e.Mask != mask {
		t.Errorf("Mask = 0x%x, want 0x%x", e.Mask, mask)
	}
	if e.Pid != pid {
		t.Errorf("Pid = %d, want %d", e.Pid, pid)
	}
	if e.IsDir {
		t.Error("IsDir should be false for non-directory event")
	}
	if e.Overflow {
		t.Error("Overflow should be false")
	}
	if e.Entry.Name != "hello.txt" {
		t.Errorf("Entry.Name = %q, want %q", e.Entry.Name, "hello.txt")
	}
	if e.Entry.Dir.Type != fakeHandleType {
		t.Errorf("Entry.Dir.Type = %d, want %d", e.Entry.Dir.Type, fakeHandleType)
	}
	if string(e.Entry.Dir.Bytes) != string(fakeHandle) {
		t.Errorf("Entry.Dir.Bytes = %v, want %v", e.Entry.Dir.Bytes, fakeHandle)
	}
	if e.Fsid.Val[0] != fakeFsidVal0 || e.Fsid.Val[1] != fakeFsidVal1 {
		t.Errorf("Fsid = %v, want [%d %d]", e.Fsid.Val, fakeFsidVal0, fakeFsidVal1)
	}
}

// TestParseEventsFANRename verifies that a FAN_RENAME event carrying both
// OLD_DFID_NAME and NEW_DFID_NAME info records populates Old and New correctly.
func TestParseEventsFANRename(t *testing.T) {
	const pid = int32(5678)
	mask := fanRename | fanOnDir

	oldRec := oldDFIDRecord("oldname.txt")
	newRec := newDFIDRecord("newname.txt")
	buf := buildEvent(mask, pid, oldRec, newRec)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents returned unexpected error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}

	e := events[0]
	if e.Mask != mask {
		t.Errorf("Mask = 0x%x, want 0x%x", e.Mask, mask)
	}
	if !e.IsDir {
		t.Error("IsDir should be true (FAN_ONDIR set)")
	}
	if e.Overflow {
		t.Error("Overflow should be false")
	}
	if e.Old.Name != "oldname.txt" {
		t.Errorf("Old.Name = %q, want %q", e.Old.Name, "oldname.txt")
	}
	if e.New.Name != "newname.txt" {
		t.Errorf("New.Name = %q, want %q", e.New.Name, "newname.txt")
	}
	// Entry should remain zero for rename events.
	if e.Entry.Name != "" {
		t.Errorf("Entry.Name = %q, want empty for rename", e.Entry.Name)
	}
	// Fsid should be populated from the OLD record (processed first).
	if e.Fsid.Val[0] != fakeFsidVal0 {
		t.Errorf("Fsid.Val[0] = %d, want %d", e.Fsid.Val[0], fakeFsidVal0)
	}
}

// TestParseEventsFANQOverflow verifies that FAN_Q_OVERFLOW produces an Event
// with Overflow=true and no info-record parsing.
func TestParseEventsFANQOverflow(t *testing.T) {
	// The kernel delivers overflow metadata with event_len == fanEventMetaSize
	// (no info records). Simulate this exactly.
	buf := buildMetadata(uint32(fanEventMetaSize), fanQOverflow, 0)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents returned unexpected error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}

	e := events[0]
	if !e.Overflow {
		t.Error("Overflow should be true for FAN_Q_OVERFLOW event")
	}
	if e.Entry.Name != "" || e.Old.Name != "" || e.New.Name != "" {
		t.Error("overflow event should have no entry/old/new names")
	}
}

// TestParseEventsMultipleInOneBuffer verifies that multiple consecutive events
// in one buffer are all parsed correctly.
func TestParseEventsMultipleInOneBuffer(t *testing.T) {
	rec1 := dfidNameRecord("alpha.go")
	rec2 := dfidNameRecord("beta.go")
	rec3 := dfidNameRecord("gamma.go")

	var buf []byte
	buf = append(buf, buildEvent(fanCreate, 100, rec1)...)
	buf = append(buf, buildEvent(fanDelete, 200, rec2)...)
	buf = append(buf, buildEvent(fanModify, 300, rec3)...)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents returned unexpected error: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3", len(events))
	}

	wantNames := []string{"alpha.go", "beta.go", "gamma.go"}
	wantMasks := []uint64{fanCreate, fanDelete, fanModify}
	wantPIDs := []int32{100, 200, 300}

	for i, e := range events {
		if e.Mask != wantMasks[i] {
			t.Errorf("events[%d].Mask = 0x%x, want 0x%x", i, e.Mask, wantMasks[i])
		}
		if e.Pid != wantPIDs[i] {
			t.Errorf("events[%d].Pid = %d, want %d", i, e.Pid, wantPIDs[i])
		}
		if e.Entry.Name != wantNames[i] {
			t.Errorf("events[%d].Entry.Name = %q, want %q", i, e.Entry.Name, wantNames[i])
		}
	}
}

// TestParseEventsNameNULTermination verifies that the NUL terminator ends the
// name correctly even when extra NUL or padding bytes follow.
func TestParseEventsNameNULTermination(t *testing.T) {
	// Build a buffer where the name is followed by extra padding zeros.
	const name = "file.txt"

	// Manually build a body with extra trailing NUL bytes beyond alignment.
	fsidBytes := buildFSID(fakeFsidVal0, fakeFsidVal1)
	fhHdr := buildFileHandleHeader(uint32(len(fakeHandle)), fakeHandleType)
	nameBytes := []byte(name)
	nameBytes = append(nameBytes, 0, 0, 0, 0, 0) // NUL + 4 extra zeros

	var body []byte
	body = append(body, fsidBytes...)
	body = append(body, fhHdr...)
	body = append(body, fakeHandle...)
	body = append(body, nameBytes...)
	// Align to 8 bytes for total record length.
	total := 4 + len(body)
	if r := total % 8; r != 0 {
		body = append(body, make([]byte, 8-r)...)
	}

	rec := buildInfoRecord(infoTypeDFIDName, body)
	buf := buildEvent(fanCreate, 42, rec)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if got := events[0].Entry.Name; got != name {
		t.Errorf("Entry.Name = %q, want %q (NUL padding should not leak into name)", got, name)
	}
}

// TestParseEventsEmptyBuffer verifies that an empty buffer produces zero events
// with no error (the for-loop condition is len(buf) >= fanEventMetaSize).
func TestParseEventsEmptyBuffer(t *testing.T) {
	events, err := ParseEvents(nil)
	if err != nil {
		t.Fatalf("ParseEvents(nil) returned unexpected error: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("got %d events, want 0", len(events))
	}

	events, err = ParseEvents([]byte{})
	if err != nil {
		t.Fatalf("ParseEvents([]) returned unexpected error: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("got %d events, want 0", len(events))
	}
}

// TestParseEventsTruncatedMetadata verifies that a buffer too short for a
// metadata header is handled cleanly (returns 0 events, no panic).
func TestParseEventsTruncatedMetadata(t *testing.T) {
	// < fanEventMetaSize bytes: the outer for loop just won't enter.
	buf := make([]byte, fanEventMetaSize-1)
	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("short buf returned unexpected error: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("got %d events, want 0", len(events))
	}
}

// TestParseEventsTruncatedBody verifies that a declared event_len that exceeds
// the remaining buffer returns ErrTruncatedBuffer and whatever events preceded
// the bad record.
func TestParseEventsTruncatedBody(t *testing.T) {
	// Build a valid first event.
	rec := dfidNameRecord("ok.txt")
	good := buildEvent(fanCreate, 1, rec)

	// Build a second event but truncate it: declare event_len = 100 but only
	// append 24 bytes of metadata and nothing else.
	var bad []byte
	truncatedLen := uint32(100) // claims 100 bytes
	meta := buildMetadata(truncatedLen, fanModify, 2)
	// Append only the 24-byte metadata (< 100 bytes claimed).
	bad = append(bad, meta...)

	good = append(good, bad...)
	buf := good

	events, err := ParseEvents(buf)
	if !errors.Is(err, ErrTruncatedBuffer) {
		t.Errorf("expected ErrTruncatedBuffer, got: %v", err)
	}
	// The first valid event must have been returned.
	if len(events) != 1 {
		t.Fatalf("got %d events before error, want 1", len(events))
	}
	if events[0].Entry.Name != "ok.txt" {
		t.Errorf("first event name = %q, want %q", events[0].Entry.Name, "ok.txt")
	}
}

// TestParseEventsEventLenTooSmall verifies that an event_len smaller than the
// minimum metadata size returns ErrTruncatedBuffer.
func TestParseEventsEventLenTooSmall(t *testing.T) {
	// Build metadata with event_len = 4 (impossibly small).
	meta := buildMetadata(4, fanCreate, 1)
	events, err := ParseEvents(meta)
	if !errors.Is(err, ErrTruncatedBuffer) {
		t.Errorf("expected ErrTruncatedBuffer for tiny event_len, got: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("expected no events before error, got %d", len(events))
	}
}

// TestParseEventsGarbageBuffer verifies that a buffer of all-zeros or random
// garbage does not panic — it either parses (producing synthetic zero-value
// events) or returns an error.
func TestParseEventsGarbageBuffer(t *testing.T) {
	tests := []struct {
		name string
		buf  []byte
	}{
		{"all-zeros", make([]byte, 64)},
		{"all-0xFF", bytes255(64)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Must not panic. Error or events are both acceptable.
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("ParseEvents panicked: %v", r)
					}
				}()
				_, _ = ParseEvents(tc.buf)
			}()
		})
	}
}

// bytes255 returns a slice of length n filled with 0xFF.
func bytes255(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = 0xFF
	}
	return b
}

// TestParseEventsInfoRecordLenInvalid verifies that a malformed info record
// with an invalid Len field (0 or negative-equivalent) returns ErrTruncatedBuffer
// without panicking.
func TestParseEventsInfoRecordLenInvalid(t *testing.T) {
	// Build a valid metadata but append an info record header with Len=0.
	infoHdr := buildInfoHeader(infoTypeDFIDName, 0) // Len=0 is < 4, invalid

	totalLen := uint32(fanEventMetaSize + len(infoHdr))
	meta := buildMetadata(totalLen, fanCreate, 1)

	meta = append(meta, infoHdr...)
	buf := meta

	events, err := ParseEvents(buf)
	if err == nil {
		t.Fatal("expected error for invalid info record Len=0, got nil")
	}
	if !errors.Is(err, ErrTruncatedBuffer) {
		t.Errorf("expected ErrTruncatedBuffer, got: %v", err)
	}
	_ = events // events may be empty or non-empty depending on prior good events
}

// TestParseEventsInfoRecordLenExceedsBuffer verifies that an info record whose
// Len field exceeds the remaining buffer returns ErrTruncatedBuffer.
func TestParseEventsInfoRecordLenExceedsBuffer(t *testing.T) {
	// Build metadata + 4-byte info header that claims a very large record length.
	infoHdr := buildInfoHeader(infoTypeDFIDName, 0xFFFF)

	totalLen := uint32(fanEventMetaSize + len(infoHdr))
	meta := buildMetadata(totalLen, fanCreate, 1)

	meta = append(meta, infoHdr...)
	buf := meta

	_, err := ParseEvents(buf)
	if !errors.Is(err, ErrTruncatedBuffer) {
		t.Errorf("expected ErrTruncatedBuffer for oversized Len, got: %v", err)
	}
}

// TestParseEventsFIDBodyTooShort verifies that an info record body shorter than
// the minimum FID size (16 bytes) returns ErrTruncatedBuffer.
func TestParseEventsFIDBodyTooShort(t *testing.T) {
	// Record body that is only 4 bytes (needs at least 16).
	shortBody := []byte{0x01, 0x02, 0x03, 0x04}
	rec := buildInfoRecord(infoTypeDFIDName, shortBody)

	buf := buildEvent(fanCreate, 1, rec)

	_, err := ParseEvents(buf)
	if !errors.Is(err, ErrTruncatedBuffer) {
		t.Errorf("expected ErrTruncatedBuffer for short FID body, got: %v", err)
	}
}

// TestParseEventsUnknownInfoTypeSkipped verifies that an unknown info record
// type is silently skipped (forward compatibility), and subsequent records are
// still parsed correctly.
func TestParseEventsUnknownInfoTypeSkipped(t *testing.T) {
	// Build a header-only record (Len=4) with an unknown info type so the
	// skip path is exercised. buildInfoRecord with an empty body would produce
	// Len=4, but we need the body slice to be empty without a trailing name,
	// so assemble manually to be explicit.
	var manualUnknown [4]byte
	manualUnknown[0] = 255          // unknown type
	manualUnknown[1] = 0            // pad
	putU16(manualUnknown[2:], 0, 4) // Len = 4 (header only)

	dfid := dfidNameRecord("after.txt")

	buf := buildEvent(fanCreate, 1, manualUnknown[:], dfid)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents with unknown info type returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].Entry.Name != "after.txt" {
		t.Errorf("Entry.Name = %q, want %q", events[0].Entry.Name, "after.txt")
	}
}

// TestParseEventsOnDirFlag verifies that IsDir is set iff FAN_ONDIR is in Mask.
func TestParseEventsOnDirFlag(t *testing.T) {
	tests := []struct {
		name    string
		mask    uint64
		wantDir bool
	}{
		{"FAN_ONDIR set", fanCreate | fanOnDir, true},
		{"FAN_ONDIR clear", fanCreate, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := dfidNameRecord("somefile")
			buf := buildEvent(tc.mask, 1, rec)
			events, err := ParseEvents(buf)
			if err != nil {
				t.Fatalf("ParseEvents error: %v", err)
			}
			if len(events) != 1 {
				t.Fatalf("got %d events, want 1", len(events))
			}
			if events[0].IsDir != tc.wantDir {
				t.Errorf("IsDir = %v, want %v", events[0].IsDir, tc.wantDir)
			}
		})
	}
}

// TestParseEventsFileHandleKeyUniqueness verifies that FileHandle.Key produces
// unique strings for distinct handles and identical strings for equal handles.
func TestParseEventsFileHandleKeyUniqueness(t *testing.T) {
	fh1 := FileHandle{Type: 1, Bytes: []byte{0xAA, 0xBB}}
	fh2 := FileHandle{Type: 1, Bytes: []byte{0xAA, 0xBB}}
	fh3 := FileHandle{Type: 2, Bytes: []byte{0xAA, 0xBB}}
	fh4 := FileHandle{Type: 1, Bytes: []byte{0xCC, 0xDD}}

	if fh1.Key() != fh2.Key() {
		t.Error("identical handles must have the same Key()")
	}
	if fh1.Key() == fh3.Key() {
		t.Error("different handle_type must produce different Key()")
	}
	if fh1.Key() == fh4.Key() {
		t.Error("different f_handle bytes must produce different Key()")
	}
}

// TestParseEventsRenameWithOverflowMixed verifies a buffer containing a rename
// event followed by an overflow event: both parsed correctly.
func TestParseEventsRenameWithOverflowMixed(t *testing.T) {
	oldRec := oldDFIDRecord("src.go")
	newRec := newDFIDRecord("dst.go")
	renameEvt := buildEvent(fanRename, 111, oldRec, newRec)
	overflowEvt := buildMetadata(uint32(fanEventMetaSize), fanQOverflow, 0)

	renameEvt = append(renameEvt, overflowEvt...)
	buf := renameEvt

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}

	// First event: rename
	r := events[0]
	if r.Overflow {
		t.Error("rename event: Overflow should be false")
	}
	if r.Old.Name != "src.go" {
		t.Errorf("rename Old.Name = %q, want %q", r.Old.Name, "src.go")
	}
	if r.New.Name != "dst.go" {
		t.Errorf("rename New.Name = %q, want %q", r.New.Name, "dst.go")
	}

	// Second event: overflow
	o := events[1]
	if !o.Overflow {
		t.Error("overflow event: Overflow should be true")
	}
}

// TestParseEventsLongName verifies that a filename longer than a typical cache
// line is parsed correctly without truncation.
func TestParseEventsLongName(t *testing.T) {
	// 255-byte name is the Linux PATH_MAX for a single component.
	longName := strings.Repeat("a", 255)
	rec := dfidNameRecord(longName)
	buf := buildEvent(fanCreate, 1, rec)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if events[0].Entry.Name != longName {
		t.Errorf("long name mismatch: len=%d, want %d", len(events[0].Entry.Name), len(longName))
	}
}

// TestParseEventsFIDType verifies that the FID info type (type=1, no name) is
// also handled without error and produces an empty Name.
func TestParseEventsFIDType(t *testing.T) {
	// FID records have no name field; build body without a name suffix.
	fsidBytes := buildFSID(fakeFsidVal0, fakeFsidVal1)
	fhHdr := buildFileHandleHeader(uint32(len(fakeHandle)), fakeHandleType)

	var body []byte
	body = append(body, fsidBytes...)
	body = append(body, fhHdr...)
	body = append(body, fakeHandle...)
	// Align to 8 bytes.
	total := 4 + len(body)
	if r := total % 8; r != 0 {
		body = append(body, make([]byte, 8-r)...)
	}

	rec := buildInfoRecord(infoTypeFID, body)
	buf := buildEvent(fanModify, 99, rec)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	e := events[0]
	if e.Entry.Name != "" {
		t.Errorf("FID record should produce empty name, got %q", e.Entry.Name)
	}
	if e.Entry.Dir.Type != fakeHandleType {
		t.Errorf("Dir.Type = %d, want %d", e.Entry.Dir.Type, fakeHandleType)
	}
}

// TestParseEventsHandleFileTruncated verifies that a file_handle whose
// handle_bytes field claims more bytes than available returns ErrTruncatedBuffer.
func TestParseEventsHandleFileTruncated(t *testing.T) {
	// Build a FID body where handle_bytes = 100 but only 4 bytes follow.
	fsidBytes := buildFSID(fakeFsidVal0, fakeFsidVal1)
	// claim 100 bytes but only provide 4
	fhHdr := buildFileHandleHeader(100, fakeHandleType)

	var body []byte
	body = append(body, fsidBytes...)
	body = append(body, fhHdr...)
	body = append(body, 0x01, 0x02, 0x03, 0x04) // only 4 bytes of handle data

	// Don't pad — just build the raw record
	totalLen := uint16(4 + len(body))
	hdr := buildInfoHeader(infoTypeDFIDName, totalLen)
	hdr = append(hdr, body...)
	rec := hdr

	eventTotalLen := uint32(fanEventMetaSize + len(rec))
	meta := buildMetadata(eventTotalLen, fanCreate, 1)
	meta = append(meta, rec...)
	buf := meta

	_, err := ParseEvents(buf)
	if !errors.Is(err, ErrTruncatedBuffer) {
		t.Errorf("expected ErrTruncatedBuffer for truncated handle, got: %v", err)
	}
}
