package commands

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/ngicks/go-overwatch/pkg/overwatch"
)

func clientEventsCmd(
	parent *cobra.Command,
	flagConfig *string,
	socketPath func() string,
) {
	var (
		flagFromSeq uint64
		flagInclude []string
	)

	cmd := &cobra.Command{
		Use:               "events",
		Short:             "Subscribe to live events from the daemon and stream as jsonl",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runClientEvents(cmd, args, *flagConfig, socketPath(), flagFromSeq, flagInclude)
		},
	}

	cmd.Flags().Uint64Var(&flagFromSeq, "from-seq", 0,
		"resume from sequence number (0 = live tail only)")
	cmd.Flags().StringArrayVar(&flagInclude, "include", nil,
		"path glob filter; may be repeated (empty = all configured roots)")

	parent.AddCommand(cmd)
}

func runClientEvents(
	cmd *cobra.Command,
	_ []string,
	flagConfig string,
	socketPath string,
	fromSeq uint64,
	include []string,
) error {
	cfg, err := overwatch.LoadConfig(flagConfig)
	if err != nil {
		return err
	}
	_ = cfg
	_ = cmd
	_ = socketPath
	_ = fromSeq
	_ = include
	return fmt.Errorf("not implemented yet: implemented in M2/M3")
}
