package cli

import (
	"fmt"
	"io"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	overwatch "github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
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

// WriteProtoJSONL marshals msg to a single line of JSON followed by '\n'
// and writes it to w. It uses the same marshal options as SubscribeResponseWriter
// (UseProtoNames=true, EmitUnpopulated=false).
func WriteProtoJSONL(w io.Writer, msg proto.Message) error {
	return writeJSONLMessage(w, msg)
}

// scanBatchSize is the number of Observation items accumulated before the
// ScanResponseWriter flushes a batch message. A Cursor or Done item always
// triggers an immediate flush of any pending observations before the
// checkpoint/done message is emitted.
//
// 128 is chosen to amortize gRPC stream overhead (each Send() call has
// syscall + framing cost) while keeping latency reasonable for interactive
// consumers. Values in the 64–256 range are all sensible; 128 is the midpoint.
const scanBatchSize = 128

// ScanResponseWriter batches scan.Item values into protojson-encoded
// ScanResponse lines written to an io.Writer.
//
// Batching policy (documented per PLAN §3.1 "batched to amortize stream overhead"):
//   - Observation items are accumulated in an internal buffer.
//   - The buffer is flushed as an ObservationBatch when it reaches
//     [scanBatchSize] entries, or immediately when a Cursor or Done item
//     arrives — ensuring checkpoints and the terminal Done are never delayed.
//
// Each flushed message occupies exactly one JSON line followed by '\n'.
// It is not safe for concurrent use.
type ScanResponseWriter struct {
	w       io.Writer
	pending []*overwatchv1.Observation
}

// NewScanResponseWriter returns a ScanResponseWriter that writes to w.
func NewScanResponseWriter(w io.Writer) *ScanResponseWriter {
	return &ScanResponseWriter{w: w}
}

// Write accepts a scan.Item and writes zero or more JSON lines to the
// underlying writer. An ObservationBatch line is emitted only when the
// internal buffer reaches [scanBatchSize] or when a Cursor/Done item forces
// a flush. Callers must call [ScanResponseWriter.Flush] after the last item
// if the final item is an Observation (in practice the scan engine always
// ends with a Done item which triggers an automatic flush).
func (srw *ScanResponseWriter) Write(it scan.Item) error {
	switch it.Kind {
	case scan.ItemKindObservation:
		srw.pending = append(srw.pending, ObservationToProto(it.Observation))
		if len(srw.pending) >= scanBatchSize {
			return srw.flushBatch()
		}
		return nil

	case scan.ItemKindCursor:
		// Flush pending observations before emitting the cursor checkpoint.
		if err := srw.flushBatch(); err != nil {
			return err
		}
		return writeJSONLMessage(srw.w, &overwatchv1.ScanResponse{
			Item: &overwatchv1.ScanResponse_Cursor{
				Cursor: &overwatchv1.ScanCursor{Cursor: it.Cursor.Bytes},
			},
		})

	case scan.ItemKindDone:
		// Flush any remaining observations before the terminal done message.
		if err := srw.flushBatch(); err != nil {
			return err
		}
		return writeJSONLMessage(srw.w, &overwatchv1.ScanResponse{
			Item: &overwatchv1.ScanResponse_Done{
				Done: &overwatchv1.ScanDone{
					DirsVisited:     it.Done.DirsVisited,
					EntriesObserved: it.Done.EntriesObserved,
				},
			},
		})

	default:
		return nil
	}
}

// Flush writes any buffered observations as a batch line. It is a no-op when
// the buffer is empty. Callers should call Flush after the iteration loop if
// they break out early before a Done item is emitted.
func (srw *ScanResponseWriter) Flush() error {
	return srw.flushBatch()
}

// flushBatch emits the current pending observations as one ObservationBatch
// line and resets the buffer. It is a no-op when the buffer is empty.
func (srw *ScanResponseWriter) flushBatch() error {
	if len(srw.pending) == 0 {
		return nil
	}
	msg := &overwatchv1.ScanResponse{
		Item: &overwatchv1.ScanResponse_Batch{
			Batch: &overwatchv1.ObservationBatch{
				Observations: srw.pending,
			},
		},
	}
	srw.pending = nil
	return writeJSONLMessage(srw.w, msg)
}
