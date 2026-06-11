package commands

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/ngicks/go-overwatch/pkg/overwatch"
)

func serverServeCmd(parent *cobra.Command, flagConfig *string) {
	cmd := &cobra.Command{
		Use:               "serve",
		Short:             "Run the gRPC daemon",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runServerServe(cmd, args, *flagConfig)
		},
	}

	parent.AddCommand(cmd)
}

func runServerServe(cmd *cobra.Command, _ []string, flagConfig string) error {
	cfg, err := overwatch.LoadConfig(flagConfig)
	if err != nil {
		return err
	}
	_ = cfg
	_ = cmd
	return fmt.Errorf("not implemented yet: implemented in M2/M3")
}
