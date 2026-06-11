package commands

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/ngicks/go-overwatch/pkg/overwatch"
)

func watchCmd(parent *cobra.Command, flagConfig *string) {
	var flagRoot string

	cmd := &cobra.Command{
		Use:               "watch",
		Short:             "Run standalone engine and stream filesystem events as jsonl to stdout",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWatch(cmd, args, *flagConfig, flagRoot)
		},
	}

	cmd.Flags().StringVar(&flagRoot, "root", "", "watch root path (overrides config)")

	parent.AddCommand(cmd)
}

func runWatch(cmd *cobra.Command, _ []string, flagConfig, flagRoot string) error {
	cfg, err := overwatch.LoadConfig(flagConfig)
	if err != nil {
		return err
	}
	if cmd.Flags().Changed("root") {
		cfg.Watch = []overwatch.WatchRoot{{Root: flagRoot}}
	}
	_ = cfg
	return fmt.Errorf("not implemented yet: implemented in M2/M3")
}
