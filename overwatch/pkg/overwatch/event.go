package overwatch

import (
	"io/fs"
	"time"
)

// EventKind classifies the filesystem change reported in a FileEvent.
// Values mirror the EventKind enum in the proto schema.
type EventKind uint8

const (
	// EventKindCreate is emitted when a new file or directory is created.
	EventKindCreate EventKind = iota + 1
	// EventKindModify is emitted when file data changes (FAN_MODIFY).
	// It may fire many times per write session.
	EventKindModify
	// EventKindDelete is emitted when a file or directory is removed.
	EventKindDelete
	// EventKindMove is emitted for renames. Always carries both Path (new)
	// and OldPath (former location). Requires kernel ≥ 5.17 (FAN_RENAME).
	EventKindMove
	// EventKindAttrib is emitted when file metadata changes (chmod, chown,
	// utimes). On by default; opt-out via the events config key.
	EventKindAttrib
	// EventKindCloseWrite is emitted when a writable file descriptor is
	// closed (FAN_CLOSE_WRITE). It signals "write session ended" and is the
	// preferred debounce trigger for expensive downstream work (hashing,
	// thumbnails). mmap writes are a known blind spot.
	EventKindCloseWrite
)

// String returns the canonical lowercase name used in config files and jsonl
// output (mirrors the events config key values).
func (k EventKind) String() string {
	switch k {
	case EventKindCreate:
		return "create"
	case EventKindModify:
		return "modify"
	case EventKindDelete:
		return "delete"
	case EventKindMove:
		return "move"
	case EventKindAttrib:
		return "attrib"
	case EventKindCloseWrite:
		return "close_write"
	default:
		return "unspecified"
	}
}

// Origin identifies the source that produced a FileEvent.
type Origin uint8

const (
	// OriginFanotify means the event was reported by the fanotify subsystem.
	OriginFanotify Origin = iota + 1
	// OriginScan means the event was produced by the scan engine
	// (server-initiated scrub; reserved for future use).
	OriginScan
)

// GapKind describes the reason a sequence gap was introduced.
type GapKind uint8

const (
	// GapStreamStart is injected when the daemon (re)starts. Everything
	// before this marker is unknown.
	GapStreamStart GapKind = iota + 1
	// GapOverflow is injected when the kernel fanotify queue overflows
	// (FAN_Q_OVERFLOW). The number of lost events is unknown.
	GapOverflow
	// GapRingEvicted is injected when the subscriber's from_seq is older
	// than the oldest entry still held in the ring. The subscriber must
	// issue a Scan to reconcile.
	GapRingEvicted
	// GapSubscriberLagged is injected into a specific subscriber's stream
	// when its per-subscriber buffer fills up and events had to be dropped.
	// Other subscribers are unaffected.
	GapSubscriberLagged
)

// String returns the canonical lowercase name used in jsonl output.
func (g GapKind) String() string {
	switch g {
	case GapStreamStart:
		return "stream_start"
	case GapOverflow:
		return "overflow"
	case GapRingEvicted:
		return "ring_evicted"
	case GapSubscriberLagged:
		return "subscriber_lagged"
	default:
		return "unspecified"
	}
}

// StatInfo holds the file metadata captured at event time. Field layout
// mirrors the StatInfo proto message. Mode stores type bits plus permission
// bits in fs.FileMode-compatible encoding.
type StatInfo struct {
	Size  uint64
	Mode  fs.FileMode
	Mtime time.Time
	Ctime time.Time
	Ino   uint64
	Dev   uint64
	Nlink uint32
	Uid   uint32
	Gid   uint32
}

// FileEvent is a single filesystem change observation. It is cheap to copy
// (Stat is a pointer; Path and OldPath are strings).
//
// For EventKindMove, OldPath holds the previous path and Path holds the new
// path. For EventKindDelete and EventKindMove, Stat may be nil (the file is
// gone; stat is unavailable or meaningless). IsDir is set from the fanotify
// FAN_ONDIR flag and is a hint to downstreams to prune a subtree rather than
// drop a single record.
type FileEvent struct {
	Seq     uint64
	Time    time.Time
	Kind    EventKind
	Origin  Origin
	Path    string
	OldPath string // EventKindMove only
	Stat    *StatInfo
	IsDir   bool
}

// GapMarker signals a break in the event sequence. It is injected inline so
// that subscribers reading the stream always see a contiguous item flow.
type GapMarker struct {
	Seq  uint64
	Time time.Time
	Kind GapKind
}

// Item is a discriminated union of FileEvent and GapMarker. It flows through
// the ring, broadcaster, and gRPC layer. Both variants are cheap to copy.
//
// Exactly one of Event and Gap is non-zero; IsGap distinguishes them without
// a type assertion, making the common fast path branch-free.
type Item struct {
	IsGap bool
	Event FileEvent
	Gap   GapMarker
}

// NewFileEventItem wraps fe in an Item.
func NewFileEventItem(fe FileEvent) Item {
	return Item{IsGap: false, Event: fe}
}

// NewGapItem wraps gm in an Item.
func NewGapItem(gm GapMarker) Item {
	return Item{IsGap: true, Gap: gm}
}

// Seq returns the sequence number of the contained event or gap marker.
func (it Item) Seq() uint64 {
	if it.IsGap {
		return it.Gap.Seq
	}
	return it.Event.Seq
}
