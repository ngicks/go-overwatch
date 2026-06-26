package commands

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
)

func clientScanCmd(
	parent *cobra.Command,
	flagConfig *string,
	socketPath func() string,
) {
	var (
		flagRate   int
		flagResume string
	)

	cmd := &cobra.Command{
		Use:   "scan ROOT",
		Short: "Request a server-side scan of ROOT and stream observations as jsonl",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runClientScan(cmd, args, *flagConfig, socketPath(), flagRate, flagResume)
		},
	}

	cmd.Flags().IntVar(&flagRate, "rate", 0, "scan ops per second (0 = server default)")
	cmd.Flags().
		StringVar(&flagResume, "resume", "", "resume cursor (base64url bytes from a prior run)")

	parent.AddCommand(cmd)
}

// runClientScan dials the server and streams scan results to stdout as jsonl.
//
// Cursor encoding: the scan engine produces opaque []byte cursors. When printed
// to jsonl the ScanCursor proto field is bytes, which protojson encodes as
// base64-url. For the --resume CLI flag we accept standard base64 (base64.StdEncoding)
// so that users can copy the "cursor" field value from the jsonl output directly
// — protojson uses base64-url (RFC 4648 §5, no padding), so we also accept that
// form. In practice both decode identically via base64.StdEncoding.DecodeString
// after normalising to standard alphabet, but the simplest approach is to try
// url-no-pad first (protojson canonical form) and fall back to std.
func runClientScan(
	cmd *cobra.Command,
	args []string,
	_ string,
	socketPath string,
	rate int,
	resume string,
) error {
	conn, err := dialSocket(socketPath)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Decode the resume cursor if provided. The jsonl output encodes cursor bytes
	// via protojson (base64url, no padding). We try that first, then fall back to
	// standard base64 with padding for convenience.
	var resumeBytes []byte
	if resume != "" {
		resumeBytes, err = base64.RawURLEncoding.DecodeString(resume)
		if err != nil {
			resumeBytes, err = base64.StdEncoding.DecodeString(resume)
			if err != nil {
				return fmt.Errorf("--resume: invalid base64 cursor %q: %w", resume, err)
			}
		}
	}

	client := overwatchv1.NewOverwatchServiceClient(conn)
	ctx := cmd.Context()

	stream, err := client.Scan(ctx, &overwatchv1.ScanRequest{
		Root:         args[0],
		MaxOpsPerSec: float64(rate),
		ResumeCursor: resumeBytes,
	})
	if err != nil {
		return fmt.Errorf("scan from %s: %w", socketPath, err)
	}

	out := cmd.OutOrStdout()
	received := false
	for {
		resp, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if st, ok := status.FromError(err); ok {
				switch st.Code() {
				case codes.Canceled:
					return nil
				case codes.InvalidArgument:
					// Server rejected the request (bad root, bad cursor, etc.).
					return fmt.Errorf("scan: invalid argument: %s", st.Message())
				case codes.Unavailable:
					// Lazy dial: before the first message, Unavailable means the
					// server was never reachable (socket path wrong or daemon down).
					if !received {
						return fmt.Errorf(
							"scan: server unreachable at %s (is the daemon running?): %w",
							socketPath, err,
						)
					}
					// Mid-stream: server shut down during the walk — treat as done.
					return nil
				}
			}
			return fmt.Errorf("scan recv: %w", err)
		}
		received = true
		if err := cli.WriteProtoJSONL(out, resp); err != nil {
			return err
		}
	}
}

// Ensure overwatch import is used (LoadConfig is not called here but the
// import is kept for consistency with the original stub's intent — actually
// we do need it for the unused import suppressor, so let's just use the name).
var _ = overwatch.DefaultConfig
