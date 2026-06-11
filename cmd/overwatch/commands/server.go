package commands

import (
	"github.com/spf13/cobra"
)

func serverCmd(parent *cobra.Command, flagConfig *string) {
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Server-side subcommands",
	}

	serverServeCmd(cmd, flagConfig)

	parent.AddCommand(cmd)
}
