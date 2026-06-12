package overwatch

import (
	"io/fs"
	"testing"
	"time"
)

func TestEventKindString(t *testing.T) {
	cases := []struct {
		k    EventKind
		want string
	}{
		{EventKindCreate, "create"},
		{EventKindModify, "modify"},
		{EventKindDelete, "delete"},
		{EventKindMove, "move"},
		{EventKindAttrib, "attrib"},
		{EventKindCloseWrite, "close_write"},
		{EventKind(0), "unspecified"},
		{EventKind(99), "unspecified"},
	}
	for _, tc := range cases {
		if got := tc.k.String(); got != tc.want {
			t.Errorf("EventKind(%d).String() = %q, want %q", tc.k, got, tc.want)
		}
	}
}

func TestGapKindString(t *testing.T) {
	cases := []struct {
		k    GapKind
		want string
	}{
		{GapStreamStart, "stream_start"},
		{GapOverflow, "overflow"},
		{GapRingEvicted, "ring_evicted"},
		{GapSubscriberLagged, "subscriber_lagged"},
		{GapKind(0), "unspecified"},
		{GapKind(99), "unspecified"},
	}
	for _, tc := range cases {
		if got := tc.k.String(); got != tc.want {
			t.Errorf("GapKind(%d).String() = %q, want %q", tc.k, got, tc.want)
		}
	}
}

func TestItemSeq(t *testing.T) {
	fe := FileEvent{Seq: 42, Kind: EventKindCreate}
	it := NewFileEventItem(fe)
	if it.IsGap {
		t.Error("NewFileEventItem: IsGap should be false")
	}
	if got := it.Seq(); got != 42 {
		t.Errorf("Item.Seq() = %d, want 42", got)
	}

	gm := GapMarker{Seq: 99, Kind: GapOverflow}
	git := NewGapItem(gm)
	if !git.IsGap {
		t.Error("NewGapItem: IsGap should be true")
	}
	if got := git.Seq(); got != 99 {
		t.Errorf("Item.Seq() = %d, want 99", got)
	}
}

func TestStatInfoFields(t *testing.T) {
	now := time.Now()
	si := StatInfo{
		Size:  1024,
		Mode:  fs.FileMode(0o755),
		Mtime: now,
		Ctime: now,
		Ino:   12345,
		Dev:   6789,
		Nlink: 1,
		Uid:   1000,
		Gid:   1000,
	}
	if si.Size != 1024 {
		t.Errorf("Size = %d, want 1024", si.Size)
	}
	if si.Mode != fs.FileMode(0o755) {
		t.Errorf("Mode = %v, want 0755", si.Mode)
	}
	if !si.Mtime.Equal(now) {
		t.Errorf("Mtime = %v, want %v", si.Mtime, now)
	}
	if !si.Ctime.Equal(now) {
		t.Errorf("Ctime = %v, want %v", si.Ctime, now)
	}
	if si.Ino != 12345 {
		t.Errorf("Ino = %d, want 12345", si.Ino)
	}
	if si.Dev != 6789 {
		t.Errorf("Dev = %d, want 6789", si.Dev)
	}
	if si.Nlink != 1 {
		t.Errorf("Nlink = %d, want 1", si.Nlink)
	}
	if si.Uid != 1000 {
		t.Errorf("Uid = %d, want 1000", si.Uid)
	}
	if si.Gid != 1000 {
		t.Errorf("Gid = %d, want 1000", si.Gid)
	}
}
