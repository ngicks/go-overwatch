package fanotify

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"
)

// DefaultMask is the recommended fanotify event mask for filesystem-wide
// monitoring. It covers all change-relevant event types defined in the plan.
//
// FAN_ONDIR causes events to be reported on directories as well as files.
// FAN_EVENT_ON_CHILD requests events for entries within watched directories.
const DefaultMask uint64 = fanCreate | fanDelete | fanModify | fanCloseWrite |
	fanRename | fanAttrib | fanOnDir | fanEventOnChild

// Mask bit constants re-exported for engine use without importing x/sys/unix.
//
// These mirror the FAN_* constants in golang.org/x/sys/unix but are stable
// across the internal package boundary. Numeric values match the kernel ABI.
const (
	MaskCreate       = fanCreate
	MaskDelete       = fanDelete
	MaskModify       = fanModify
	MaskCloseWrite   = fanCloseWrite
	MaskRename       = fanRename
	MaskAttrib       = fanAttrib
	MaskOnDir        = fanOnDir
	MaskEventOnChild = fanEventOnChild
	MaskQOverflow    = fanQOverflow
)

// fanXxx are the raw kernel constants; unexported to avoid polluting the
// package with every FAN_* name. The exported Mask* aliases above are the
// consumer surface.
const (
	fanCreate        = uint64(0x100)
	fanDelete        = uint64(0x200)
	fanModify        = uint64(0x2)
	fanCloseWrite    = uint64(0x8)
	fanRename        = uint64(0x10000000)
	fanAttrib        = uint64(0x4)
	fanOnDir         = uint64(0x40000000)
	fanEventOnChild  = uint64(0x8000000)
	fanQOverflow     = uint64(0x4000)
	fanEventMetaSize = 24 // sizeof(struct fanotify_event_metadata)
)

// Info record type constants from linux/fanotify.h.
const (
	infoTypeFID      = uint8(1)
	infoTypeDFIDName = uint8(2)
	infoTypeDFID     = uint8(3)
	infoTypeOldDFID  = uint8(10) // FAN_EVENT_INFO_TYPE_OLD_DFID_NAME
	infoTypeNewDFID  = uint8(12) // FAN_EVENT_INFO_TYPE_NEW_DFID_NAME
)

// fsid mirrors __kernel_fsid_t (two int32 in native byte order).
type fsid struct {
	Val [2]int32
}

// FileHandle identifies a directory. It is the resolved output of a fanotify
// info record's file_handle struct. Bytes holds the opaque f_handle bytes;
// Type is the kernel handle_type.
type FileHandle struct {
	Type  int32
	Bytes []byte
}

// Key returns a string suitable for use as a map key (avoids slice comparison
// issues). It encodes both handle_type and f_handle.
func (fh FileHandle) Key() string {
	// 4-byte little-endian type prefix + raw bytes ensures uniqueness.
	buf := make([]byte, 4+len(fh.Bytes))
	binary.LittleEndian.PutUint32(buf[:4], uint32(fh.Type))
	copy(buf[4:], fh.Bytes)
	return string(buf)
}

// DirEntry holds a directory file handle and the entry name within that
// directory.
type DirEntry struct {
	Dir  FileHandle
	Name string
}

// Event is the parsed, resolved-ready representation of one fanotify event.
//
// For a FAN_RENAME event, Old and New are both populated (from
// OLD_DFID_NAME and NEW_DFID_NAME info records respectively).
// For all other events, Entry holds the DFID_NAME record.
//
// IsDir is true when the FAN_ONDIR bit is set in Mask — the event target is
// a directory. Useful for DELETE/RENAME where StatInfo is absent.
//
// Overflow is true when Mask has FAN_Q_OVERFLOW. In that case no other fields
// are meaningful.
//
// Fsid carries the filesystem ID from the info record (zero for overflow).
type Event struct {
	Mask     uint64
	IsDir    bool
	Overflow bool
	Pid      int32
	Fsid     fsid

	// Entry is populated for non-rename, non-overflow events.
	Entry DirEntry

	// Old and New are populated for FAN_RENAME events.
	Old DirEntry
	New DirEntry
}

// ErrTruncatedBuffer is returned by ParseEvents when the byte buffer is too
// short to contain a well-formed event record.
var ErrTruncatedBuffer = errors.New("fanotify: truncated event buffer")

// rawMetadata is the memory layout of struct fanotify_event_metadata.
// Native byte order; confirmed size 24 in the spike init() check.
//
// We use an explicit struct here rather than unsafe cast to avoid alignment
// surprises and to keep the parser pure (no syscalls).
type rawMetadata struct {
	EventLen    uint32
	Vers        uint8
	Reserved    uint8
	MetadataLen uint16
	Mask        uint64
	Fd          int32
	Pid         int32
}

// rawInfoHeader is the memory layout of struct fanotify_event_info_header.
type rawInfoHeader struct {
	InfoType uint8
	Pad      uint8
	Len      uint16
}

// ParseEvents parses all fanotify events from buf, which must be the raw bytes
// returned by a read(2) on the fanotify fd.
//
// Byte order is native (little-endian on amd64). This assumption is documented
// and matches the kernel ABI — fanotify does not perform any byte-order
// conversion; structs are read directly from kernel memory into user space.
//
// Returns [ErrTruncatedBuffer] if buf is too short for a declared event_len.
// A partial final record (n < event_len bytes remaining) is silently skipped
// consistent with kernel semantics — read(2) always returns whole events.
func ParseEvents(buf []byte) ([]Event, error) {
	var events []Event
	for len(buf) >= fanEventMetaSize {
		meta, err := parseMetadata(buf)
		if err != nil {
			return events, err
		}
		evtLen := int(meta.EventLen)
		if evtLen < fanEventMetaSize {
			return events, fmt.Errorf("%w: event_len %d < metadata size %d",
				ErrTruncatedBuffer, evtLen, fanEventMetaSize)
		}
		if evtLen > len(buf) {
			// Kernel delivers whole events; this should not happen. Treat as
			// truncated so callers can log and recover.
			return events, fmt.Errorf("%w: event_len %d > remaining buffer %d",
				ErrTruncatedBuffer, evtLen, len(buf))
		}

		evtBuf := buf[:evtLen]
		buf = buf[evtLen:]

		evt := Event{
			Mask:  meta.Mask,
			Pid:   meta.Pid,
			IsDir: meta.Mask&fanOnDir != 0,
		}

		if meta.Mask&fanQOverflow != 0 {
			evt.Overflow = true
			events = append(events, evt)
			continue
		}

		// Info records start after the metadata struct.
		infoOff := int(meta.MetadataLen)
		if evtLen > infoOff {
			if err := parseInfoRecords(evtBuf[infoOff:], &evt); err != nil {
				return events, err
			}
		}
		events = append(events, evt)
	}
	return events, nil
}

// parseMetadata reads a rawMetadata from the start of buf using native byte
// order. buf must be at least fanEventMetaSize bytes long.
func parseMetadata(buf []byte) (rawMetadata, error) {
	if len(buf) < fanEventMetaSize {
		return rawMetadata{}, fmt.Errorf("%w: need %d bytes, have %d",
			ErrTruncatedBuffer, fanEventMetaSize, len(buf))
	}
	// Sanity: check Vers == 3 (FANOTIFY_METADATA_VERSION).
	// We read but do not enforce it to stay forward-compatible.
	_ = buf[1] // Vers field

	var m rawMetadata
	m.EventLen = binary.NativeEndian.Uint32(buf[0:4])
	m.Vers = buf[4]
	m.Reserved = buf[5]
	m.MetadataLen = binary.NativeEndian.Uint16(buf[6:8])
	m.Mask = binary.NativeEndian.Uint64(buf[8:16])
	m.Fd = int32(binary.NativeEndian.Uint32(buf[16:20]))
	m.Pid = int32(binary.NativeEndian.Uint32(buf[20:24]))
	return m, nil
}

// parseInfoRecords iterates over the variable-length info records that follow
// the FanotifyEventMetadata and populates evt.
func parseInfoRecords(buf []byte, evt *Event) error {
	for len(buf) >= 4 {
		if len(buf) < 4 {
			break
		}
		hdr := rawInfoHeader{
			InfoType: buf[0],
			Pad:      buf[1],
			Len:      binary.NativeEndian.Uint16(buf[2:4]),
		}
		recLen := int(hdr.Len)
		if recLen < 4 || recLen > len(buf) {
			return fmt.Errorf("%w: info record len %d invalid (buf remaining %d)",
				ErrTruncatedBuffer, recLen, len(buf))
		}

		recBody := buf[4:recLen] // after the 4-byte header

		switch hdr.InfoType {
		case infoTypeFID, infoTypeDFIDName, infoTypeDFID:
			de, fid, err := parseFIDRecord(hdr.InfoType, recBody)
			if err != nil {
				return err
			}
			evt.Fsid = fid
			evt.Entry = de

		case infoTypeOldDFID:
			de, fid, err := parseFIDRecord(hdr.InfoType, recBody)
			if err != nil {
				return err
			}
			evt.Fsid = fid
			evt.Old = de

		case infoTypeNewDFID:
			de, fid, err := parseFIDRecord(hdr.InfoType, recBody)
			if err != nil {
				return err
			}
			if evt.Fsid.Val == ([2]int32{}) {
				evt.Fsid = fid
			}
			evt.New = de

		default:
			// Unknown record type: skip. Forward compatibility.
		}

		buf = buf[recLen:]
	}
	return nil
}

// parseFIDRecord parses one FID-family info record body (bytes after the
// 4-byte header). Layout:
//
//	__kernel_fsid_t  fsid;          // 8 bytes (2 × int32, native endian)
//	struct file_handle {
//	  unsigned int   handle_bytes;  // 4 bytes
//	  int            handle_type;   // 4 bytes
//	  unsigned char  f_handle[];    // handle_bytes bytes
//	};
//	char             name[];        // null-terminated (DFID_NAME variants only)
//
// Returns the parsed DirEntry, the fsid, and any error.
func parseFIDRecord(infoType uint8, recBody []byte) (DirEntry, fsid, error) {
	const minBody = 16 // 8 (fsid) + 8 (file_handle header)
	if len(recBody) < minBody {
		return DirEntry{}, fsid{}, fmt.Errorf(
			"%w: FID record body too short: need %d, have %d",
			ErrTruncatedBuffer, minBody, len(recBody))
	}

	fid := fsid{
		Val: [2]int32{
			int32(binary.NativeEndian.Uint32(recBody[0:4])),
			int32(binary.NativeEndian.Uint32(recBody[4:8])),
		},
	}
	recBody = recBody[8:]

	handleBytes := binary.NativeEndian.Uint32(recBody[0:4])
	handleType := int32(binary.NativeEndian.Uint32(recBody[4:8]))
	recBody = recBody[8:]

	if uint32(len(recBody)) < handleBytes {
		return DirEntry{}, fsid{}, fmt.Errorf(
			"%w: file_handle truncated: need %d bytes, have %d",
			ErrTruncatedBuffer, handleBytes, len(recBody))
	}

	fhBytes := make([]byte, handleBytes)
	copy(fhBytes, recBody[:handleBytes])
	recBody = recBody[handleBytes:]

	fh := FileHandle{
		Type:  handleType,
		Bytes: fhBytes,
	}

	var name string
	switch infoType {
	case infoTypeDFIDName, infoTypeOldDFID, infoTypeNewDFID:
		if len(recBody) > 0 {
			end := 0
			for end < len(recBody) && recBody[end] != 0 {
				end++
			}
			name = string(recBody[:end])
		}
	}

	return DirEntry{Dir: fh, Name: name}, fid, nil
}

// sizeofRawMetadata is a compile-time assertion that our manual layout matches
// the kernel struct size. The spike init() verified this is 24 bytes.
var _ = [1]struct{}{}[fanEventMetaSize-int(unsafe.Sizeof(rawMetadata{}))]
