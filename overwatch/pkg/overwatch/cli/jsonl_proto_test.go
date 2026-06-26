package cli_test

import (
	"bytes"
	"strings"
	"testing"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
	"google.golang.org/protobuf/encoding/protojson"
)

// TestWriteProtoJSONL_StatusResponse verifies that WriteProtoJSONL writes a
// valid single JSON line for a StatusResponse and that it round-trips cleanly.
func TestWriteProtoJSONL_StatusResponse(t *testing.T) {
	msg := &overwatchv1.StatusResponse{
		Version:     overwatch.Version,
		RingHeadSeq: 42,
		RingTailSeq: 10,
		Subscribers: 3,
		ActiveScans: 1,
		Roots: []*overwatchv1.WatchRootStatus{
			{Root: "/srv/data", FsType: "ext4", Marked: true},
		},
	}

	var buf bytes.Buffer
	if err := cli.WriteProtoJSONL(&buf, msg); err != nil {
		t.Fatalf("WriteProtoJSONL: %v", err)
	}

	output := buf.String()

	// Must end with exactly one newline.
	if len(output) == 0 || output[len(output)-1] != '\n' {
		t.Errorf("output does not end with '\\n': %q", output)
	}

	// Must be a single line (no embedded newlines before the trailing one).
	line := strings.TrimSuffix(output, "\n")
	if strings.ContainsRune(line, '\n') {
		t.Errorf("output contains embedded newline: %q", output)
	}

	// Must round-trip: unmarshal back and verify key fields.
	var got overwatchv1.StatusResponse
	if err := protojson.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("protojson.Unmarshal: %v", err)
	}
	if got.GetVersion() != msg.GetVersion() {
		t.Errorf("Version: got %q, want %q", got.GetVersion(), msg.GetVersion())
	}
	if got.GetRingHeadSeq() != msg.GetRingHeadSeq() {
		t.Errorf("RingHeadSeq: got %d, want %d", got.GetRingHeadSeq(), msg.GetRingHeadSeq())
	}
	if got.GetSubscribers() != msg.GetSubscribers() {
		t.Errorf("Subscribers: got %d, want %d", got.GetSubscribers(), msg.GetSubscribers())
	}
	if n := len(got.GetRoots()); n != 1 {
		t.Fatalf("Roots len: got %d, want 1", n)
	}
	if got.GetRoots()[0].GetRoot() != "/srv/data" {
		t.Errorf("Roots[0].Root: got %q, want /srv/data", got.GetRoots()[0].GetRoot())
	}
}

// TestWriteProtoJSONL_SubscribeResponse verifies WriteProtoJSONL works for
// SubscribeResponse (the primary message type used elsewhere).
func TestWriteProtoJSONL_SubscribeResponse(t *testing.T) {
	fe := overwatch.FileEvent{Seq: 1, Kind: overwatch.EventKindCreate, Path: "/a/b.txt"}
	it := overwatch.NewFileEventItem(fe)
	msg := cli.ItemToSubscribeResponse(it)

	var buf bytes.Buffer
	if err := cli.WriteProtoJSONL(&buf, msg); err != nil {
		t.Fatalf("WriteProtoJSONL: %v", err)
	}

	line := strings.TrimSuffix(buf.String(), "\n")
	var got overwatchv1.SubscribeResponse
	if err := protojson.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("protojson.Unmarshal: %v", err)
	}
	if got.GetEvent() == nil {
		t.Error("expected event branch, got nil")
	}
	if got.GetEvent().GetPath() != "/a/b.txt" {
		t.Errorf("Path: got %q, want /a/b.txt", got.GetEvent().GetPath())
	}
}
