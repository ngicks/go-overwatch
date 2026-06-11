package commands

import (
	"fmt"

	"github.com/spf13/cobra"
)

func clientCmd(parent *cobra.Command, flagConfig *string) {
	var (
		flagSocket   string
		flagInstance string
	)

	cmd := &cobra.Command{
		Use:   "client",
		Short: "Client-side subcommands (connect to a running daemon)",
	}

	cmd.PersistentFlags().StringVar(&flagSocket, "socket", "",
		"explicit unix socket path (wins over --instance when both are set)")
	cmd.PersistentFlags().StringVar(&flagInstance, "instance", "default",
		"daemon instance name; resolves to /run/overwatch/<instance>/<instance>.sock")

	// socketPath returns the resolved socket path: --socket wins when set,
	// otherwise derive from --instance.
	socketPath := func() string {
		if flagSocket != "" {
			return flagSocket
		}
		return fmt.Sprintf("/run/overwatch/%s/%s.sock", flagInstance, flagInstance)
	}

	clientEventsCmd(cmd, flagConfig, socketPath)
	clientScanCmd(cmd, flagConfig, socketPath)
	clientStatusCmd(cmd, flagConfig, socketPath)

	parent.AddCommand(cmd)
}
