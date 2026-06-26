package commands

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
)

func clientEventsCmd(
	parent *cobra.Command,
	flagConfig *string,
	socketPath func() string,
) {
	var (
		flagFromSeq uint64
		flagInclude []string
		flagExclude []string
	)

	cmd := &cobra.Command{
		Use:               "events",
		Short:             "Subscribe to live events from the daemon and stream as jsonl",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runClientEvents(
				cmd,
				args,
				*flagConfig,
				socketPath(),
				flagFromSeq,
				flagInclude,
				flagExclude,
			)
		},
	}

	cmd.Flags().Uint64Var(&flagFromSeq, "from-seq", 0,
		"resume from sequence number (0 = live tail only)")
	cmd.Flags().StringArrayVar(&flagInclude, "include", nil,
		"path glob filter; may be repeated (empty = all configured roots)")
	cmd.Flags().StringArrayVar(&flagExclude, "exclude", nil,
		"path glob exclusion filter; may be repeated (doublestar globs relative to watch root)")

	parent.AddCommand(cmd)
}

func runClientEvents(
	cmd *cobra.Command,
	_ []string,
	_ string,
	socketPath string,
	fromSeq uint64,
	include []string,
	exclude []string,
) error {
	conn, err := dialSocket(socketPath)
	if err != nil {
		return err
	}
	defer conn.Close()

	client := overwatchv1.NewOverwatchServiceClient(conn)
	ctx := cmd.Context()

	stream, err := client.Subscribe(ctx, &overwatchv1.SubscribeRequest{
		FromSeq: fromSeq,
		Include: include,
		Exclude: exclude,
	})
	if err != nil {
		return fmt.Errorf("subscribe from %s: %w", socketPath, err)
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
				case codes.Unavailable:
					// Mid-stream Unavailable means the server shut down — a
					// clean end for a tail-style command. Before the first
					// message it means the server was never reachable: the
					// dial is lazy, so a bad socket path or stopped daemon
					// surfaces here, and exiting 0 would hide it.
					if received {
						return nil
					}
					return fmt.Errorf(
						"subscribe: server unreachable at %s (is the daemon running?): %w",
						socketPath, err,
					)
				}
			}
			return fmt.Errorf("subscribe recv: %w", err)
		}
		received = true
		if err := cli.WriteProtoJSONL(out, resp); err != nil {
			return err
		}
	}
}
