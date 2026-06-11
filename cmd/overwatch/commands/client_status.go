package commands

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/ngicks/go-overwatch/pkg/overwatch"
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
	flagConfig string,
	socketPath string,
) error {
	cfg, err := overwatch.LoadConfig(flagConfig)
	if err != nil {
		return err
	}
	_ = cfg
	_ = cmd
	_ = socketPath
	return fmt.Errorf("not implemented yet: implemented in M2/M3")
}
