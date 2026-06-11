package cli

import (
	"fmt"
	"io"

	overwatch "github.com/ngicks/go-overwatch/pkg/overwatch"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// marshalOpts is the shared protojson marshaller used for all jsonl output.
// EmitUnpopulated is false (proto3 defaults are omitted) to keep lines compact.
// UseProtoNames uses the proto field names (snake_case) rather than camelCase,
// matching the gRPC-JSON transcoding convention and making jsonl output
// consistent with what a gRPC-JSON gateway would emit.
// Multiline is not set, so output is always a single line.
var marshalOpts = protojson.MarshalOptions{
	UseProtoNames:   true,
	EmitUnpopulated: false,
}

// writeJSONLMessage marshals msg to a single line of JSON followed by '\n'
// and writes it to w.
func writeJSONLMessage(w io.Writer, msg proto.Message) error {
	b, err := marshalOpts.Marshal(msg)
	if err != nil {
		return fmt.Errorf("protojson marshal: %w", err)
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	_, err = io.WriteString(w, "\n")
	return err
}

// SubscribeResponseWriter writes domain Items as protojson-encoded
// SubscribeResponse lines to an io.Writer. Each call to Write emits exactly
// one JSON object followed by a newline character.
//
// It is not safe for concurrent use; callers must synchronise externally if
// multiple goroutines share the same writer.
type SubscribeResponseWriter struct {
	w io.Writer
}

// NewSubscribeResponseWriter returns a SubscribeResponseWriter that writes to w.
func NewSubscribeResponseWriter(w io.Writer) *SubscribeResponseWriter {
	return &SubscribeResponseWriter{w: w}
}

// Write converts item to a proto SubscribeResponse and emits one JSON line.
func (sw *SubscribeResponseWriter) Write(item overwatch.Item) error {
	msg := ItemToSubscribeResponse(item)
	return writeJSONLMessage(sw.w, msg)
}
