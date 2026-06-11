package commands

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/ngicks/go-overwatch/pkg/overwatch"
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
		StringVar(&flagResume, "resume", "", "resume cursor (opaque bytes from a prior run)")

	parent.AddCommand(cmd)
}

func runClientScan(
	cmd *cobra.Command,
	args []string,
	flagConfig string,
	socketPath string,
	rate int,
	resume string,
) error {
	cfg, err := overwatch.LoadConfig(flagConfig)
	if err != nil {
		return err
	}
	_ = cfg
	_ = cmd
	_ = args[0] // root path
	_ = socketPath
	_ = rate
	_ = resume
	return fmt.Errorf("not implemented yet: implemented in M2/M3")
}
