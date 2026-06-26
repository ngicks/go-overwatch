package commands

import (
	"fmt"

	"github.com/spf13/cobra"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
)

func clientStatusCmd(
	parent *cobra.Command,
	flagConfig *string,
	socketPath func() string,
) {
	cmd := &cobra.Command{
		Use:               "status",
		Short:             "Print daemon status as JSON",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runClientStatus(cmd, args, *flagConfig, socketPath())
		},
	}

	parent.AddCommand(cmd)
}

func runClientStatus(
	cmd *cobra.Command,
	_ []string,
	_ string,
	socketPath string,
) error {
	conn, err := dialSocket(socketPath)
	if err != nil {
		return err
	}
	defer conn.Close()

	client := overwatchv1.NewOverwatchServiceClient(conn)
	ctx := cmd.Context()

	resp, err := client.Status(ctx, &overwatchv1.StatusRequest{})
	if err != nil {
		return fmt.Errorf("status from %s: %w", socketPath, err)
	}

	return cli.WriteProtoJSONL(cmd.OutOrStdout(), resp)
}
