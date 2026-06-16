// Additional ParseEvents / info-record coverage tests targeting the remaining
// uncovered branches in event.go (OLD/NEW record errors, the NEW-record fsid
// fallback, and the parseMetadata short-buffer guard).
package fanotify

import (
	"errors"
	"testing"
)

// TestParseMetadataShortBuffer calls parseMetadata directly with a buffer
// shorter than fanEventMetaSize to exercise its length guard (this branch is
// unreachable through ParseEvents because the outer loop already requires a
// full metadata header).
func TestParseMetadataShortBuffer(t *testing.T) {
	short := make([]byte, fanEventMetaSize-1)
	_, err := parseMetadata(short)
	if !errors.Is(err, ErrTruncatedBuffer) {
		t.Errorf("parseMetadata(short) error = %v, want ErrTruncatedBuffer", err)
	}
}

// TestParseMetadataExact verifies a minimally-sized valid metadata buffer parses
// all fields correctly (the success return).
func TestParseMetadataExact(t *testing.T) {
	const mask = fanCreate | fanOnDir
	const pid = int32(4321)
	buf := buildMetadata(uint32(fanEventMetaSize), mask, pid)

	m, err := parseMetadata(buf)
	if err != nil {
		t.Fatalf("parseMetadata error: %v", err)
	}
	if m.EventLen != uint32(fanEventMetaSize) {
		t.Errorf("EventLen = %d, want %d", m.EventLen, fanEventMetaSize)
	}
	if m.Mask != mask {
		t.Errorf("Mask = 0x%x, want 0x%x", m.Mask, mask)
	}
	if m.Pid != pid {
		t.Errorf("Pid = %d, want %d", m.Pid, pid)
	}
	if m.MetadataLen != uint16(fanEventMetaSize) {
		t.Errorf("MetadataLen = %d, want %d", m.MetadataLen, fanEventMetaSize)
	}
}

// TestParseEventsOldDFIDTruncated verifies that an OLD_DFID_NAME record with a
// body too short for the FID minimum returns ErrTruncatedBuffer (the error
// return inside the infoTypeOldDFID case).
func TestParseEventsOldDFIDTruncated(t *testing.T) {
	// Body of only 4 bytes (< minBody 16) inside an OLD_DFID record.
	rec := buildInfoRecord(infoTypeOldDFID, []byte{0x01, 0x02, 0x03, 0x04})
	buf := buildEvent(fanRename, 1, rec)

	_, err := ParseEvents(buf)
	if !errors.Is(err, ErrTruncatedBuffer) {
		t.Errorf("want ErrTruncatedBuffer for short OLD_DFID body, got: %v", err)
	}
}

// TestParseEventsNewDFIDTruncated verifies that a NEW_DFID_NAME record with a
// body too short returns ErrTruncatedBuffer (the error return inside the
// infoTypeNewDFID case).
func TestParseEventsNewDFIDTruncated(t *testing.T) {
	rec := buildInfoRecord(infoTypeNewDFID, []byte{0x09, 0x08, 0x07, 0x06})
	buf := buildEvent(fanRename, 1, rec)

	_, err := ParseEvents(buf)
	if !errors.Is(err, ErrTruncatedBuffer) {
		t.Errorf("want ErrTruncatedBuffer for short NEW_DFID body, got: %v", err)
	}
}

// TestParseEventsNewDFIDOnlySetsFsid verifies the fsid-fallback branch in the
// infoTypeNewDFID case: when only a NEW_DFID record is present (no OLD record
// preceding it), evt.Fsid is still zero so it is populated from the NEW record.
func TestParseEventsNewDFIDOnlySetsFsid(t *testing.T) {
	// Build a rename event carrying ONLY a NEW_DFID_NAME record. Because no OLD
	// record was processed first, evt.Fsid.Val is the zero value when the NEW
	// case runs, so the `if evt.Fsid.Val == zero` branch sets it.
	newRec := newDFIDRecord("created.txt")
	buf := buildEvent(fanRename, 55, newRec)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	e := events[0]
	if e.New.Name != "created.txt" {
		t.Errorf("New.Name = %q, want %q", e.New.Name, "created.txt")
	}
	if e.Fsid.Val[0] != fakeFsidVal0 || e.Fsid.Val[1] != fakeFsidVal1 {
		t.Errorf("Fsid = %v, want [%d %d] (NEW record should populate fsid)",
			e.Fsid.Val, fakeFsidVal0, fakeFsidVal1)
	}
}

// TestParseEventsOldThenNewFsidFromOld verifies that when an OLD record precedes
// a NEW record, the NEW record's fsid-fallback branch is NOT taken (Fsid is
// already set from OLD), so the OLD fsid is retained.
func TestParseEventsOldThenNewFsidFromOld(t *testing.T) {
	// OLD record carries a distinct fsid; NEW record carries the default fsid.
	oldBody := buildFIDRecordBody(0x1111, 0x2222, fakeHandleType, fakeHandle, "old")
	oldRec := buildInfoRecord(infoTypeOldDFID, oldBody)
	newRec := newDFIDRecord("new")

	buf := buildEvent(fanRename, 1, oldRec, newRec)

	events, err := ParseEvents(buf)
	if err != nil {
		t.Fatalf("ParseEvents error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	e := events[0]
	// Fsid must come from the OLD record (processed first, non-zero), so the
	// NEW-record fallback is skipped.
	if e.Fsid.Val[0] != 0x1111 || e.Fsid.Val[1] != 0x2222 {
		t.Errorf("Fsid = %v, want [0x1111 0x2222] (from OLD record)", e.Fsid.Val)
	}
	if e.Old.Name != "old" || e.New.Name != "new" {
		t.Errorf("Old/New names = %q/%q, want old/new", e.Old.Name, e.New.Name)
	}
}
