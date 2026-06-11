package commands

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/ngicks/go-overwatch/pkg/overwatch"
)

func walkCmd(parent *cobra.Command, flagConfig *string) {
	var (
		flagNoFanotify bool
		flagRate       int
		flagResume     string
	)

	cmd := &cobra.Command{
		Use:   "walk ROOT",
		Short: "One-shot scan of ROOT, streaming observations as jsonl, then exit",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWalk(cmd, args, *flagConfig, flagNoFanotify, flagRate, flagResume)
		},
	}

	cmd.Flags().BoolVar(&flagNoFanotify, "no-fanotify", false,
		"degrade to unprivileged scan-only mode (no fanotify marks)")
	cmd.Flags().IntVar(&flagRate, "rate", 0, "scan ops per second (0 = server default)")
	cmd.Flags().
		StringVar(&flagResume, "resume", "", "resume cursor (opaque bytes from a prior run)")

	parent.AddCommand(cmd)
}

func runWalk(
	cmd *cobra.Command,
	args []string,
	flagConfig string,
	flagNoFanotify bool,
	flagRate int,
	flagResume string,
) error {
	cfg, err := overwatch.LoadConfig(flagConfig)
	if err != nil {
		return err
	}
	_ = cfg
	_ = args[0] // root path
	_ = flagNoFanotify
	_ = flagRate
	_ = flagResume
	_ = cmd
	return fmt.Errorf("not implemented yet: implemented in M2/M3")
}
