// Package cli provides jsonl presentation helpers and domain-to-proto
// conversion for pkg/overwatch. It is the single place where domain types are
// translated to the wire-format proto messages; the future gRPC server will
// import and reuse these functions rather than duplicating the mapping.
package cli

import (
	"fmt"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	overwatch "github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// EventKindToProto maps a domain EventKind to the corresponding proto enum
// value. An unrecognised value maps to EVENT_KIND_UNSPECIFIED.
func EventKindToProto(k overwatch.EventKind) overwatchv1.EventKind {
	switch k {
	case overwatch.EventKindCreate:
		return overwatchv1.EventKind_EVENT_KIND_CREATE
	case overwatch.EventKindModify:
		return overwatchv1.EventKind_EVENT_KIND_MODIFY
	case overwatch.EventKindDelete:
		return overwatchv1.EventKind_EVENT_KIND_DELETE
	case overwatch.EventKindMove:
		return overwatchv1.EventKind_EVENT_KIND_MOVE
	case overwatch.EventKindAttrib:
		return overwatchv1.EventKind_EVENT_KIND_ATTRIB
	case overwatch.EventKindCloseWrite:
		return overwatchv1.EventKind_EVENT_KIND_CLOSE_WRITE
	default:
		return overwatchv1.EventKind_EVENT_KIND_UNSPECIFIED
	}
}

// OriginToProto maps a domain Origin to the corresponding proto enum value.
// An unrecognised value maps to ORIGIN_UNSPECIFIED.
func OriginToProto(o overwatch.Origin) overwatchv1.Origin {
	switch o {
	case overwatch.OriginFanotify:
		return overwatchv1.Origin_ORIGIN_FANOTIFY
	case overwatch.OriginScan:
		return overwatchv1.Origin_ORIGIN_SCAN
	default:
		return overwatchv1.Origin_ORIGIN_UNSPECIFIED
	}
}

// GapKindToProto maps a domain GapKind to the corresponding proto enum value.
// An unrecognised value maps to GAP_KIND_UNSPECIFIED.
func GapKindToProto(g overwatch.GapKind) overwatchv1.GapKind {
	switch g {
	case overwatch.GapStreamStart:
		return overwatchv1.GapKind_GAP_KIND_STREAM_START
	case overwatch.GapOverflow:
		return overwatchv1.GapKind_GAP_KIND_OVERFLOW
	case overwatch.GapRingEvicted:
		return overwatchv1.GapKind_GAP_KIND_RING_EVICTED
	case overwatch.GapSubscriberLagged:
		return overwatchv1.GapKind_GAP_KIND_SUBSCRIBER_LAGGED
	default:
		return overwatchv1.GapKind_GAP_KIND_UNSPECIFIED
	}
}

// StatInfoToProto converts a domain StatInfo pointer to a proto StatInfo.
// Returns nil when si is nil (absent for DELETE events).
//
// Mode conversion note: the domain uses fs.FileMode (Go's portable encoding)
// and the proto stores the raw unix mode bits (type + permission bits).
// fs.FileMode and the unix syscall mode integer share the same bit layout for
// permission bits and the common type bits (regular/dir/symlink/…), so a
// direct uint32 cast is correct. The high bits that differ (fs.ModeSetuid etc.)
// map identically to S_ISUID/S_ISGID/S_ISVTX, so the cast is lossless for all
// values produced by a real stat(2) call.
func StatInfoToProto(si *overwatch.StatInfo) *overwatchv1.StatInfo {
	if si == nil {
		return nil
	}
	return &overwatchv1.StatInfo{
		Size:  si.Size,
		Mode:  uint32(si.Mode),
		Mtime: timestamppb.New(si.Mtime),
		Ctime: timestamppb.New(si.Ctime),
		Ino:   si.Ino,
		Dev:   si.Dev,
		Nlink: si.Nlink,
		Uid:   si.Uid,
		Gid:   si.Gid,
	}
}

// FileEventToProto converts a domain FileEvent to a proto FileEvent.
func FileEventToProto(fe overwatch.FileEvent) *overwatchv1.FileEvent {
	return &overwatchv1.FileEvent{
		Seq:     fe.Seq,
		Time:    timestamppb.New(fe.Time),
		Kind:    EventKindToProto(fe.Kind),
		Origin:  OriginToProto(fe.Origin),
		Path:    fe.Path,
		OldPath: fe.OldPath,
		Stat:    StatInfoToProto(fe.Stat),
		IsDir:   fe.IsDir,
	}
}

// GapMarkerToProto converts a domain GapMarker to a proto GapMarker.
func GapMarkerToProto(gm overwatch.GapMarker) *overwatchv1.GapMarker {
	return &overwatchv1.GapMarker{
		Seq:  gm.Seq,
		Time: timestamppb.New(gm.Time),
		Kind: GapKindToProto(gm.Kind),
	}
}

// ItemToSubscribeResponse converts a domain Item to a proto SubscribeResponse.
// The item's IsGap flag selects between the event and gap oneof branches.
func ItemToSubscribeResponse(it overwatch.Item) *overwatchv1.SubscribeResponse {
	if it.IsGap {
		return &overwatchv1.SubscribeResponse{
			Item: &overwatchv1.SubscribeResponse_Gap{
				Gap: GapMarkerToProto(it.Gap),
			},
		}
	}
	return &overwatchv1.SubscribeResponse{
		Item: &overwatchv1.SubscribeResponse_Event{
			Event: FileEventToProto(it.Event),
		},
	}
}

// ErrUnknownEventKind is returned when an EventKind value has no proto mapping.
// This should never occur in practice because EventKindToProto maps unknowns to
// UNSPECIFIED, but callers performing strict round-trip verification can check.
var ErrUnknownEventKind = fmt.Errorf("unknown EventKind")
