package commands

import (
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/grpcserver"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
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
	w, err := overwatch.New(cfg)
	if err != nil {
		return err
	}
	// Scan composes at this layer (plan decision 10): the engine serves the
	// Scan RPC and receives dir-cache invalidations from the live event pump.
	eng := scan.New(cfg.Limits)
	w.SetDirInvalidator(eng)
	eg, ctx := errgroup.WithContext(cmd.Context())
	eg.Go(func() error { return w.Run(ctx) })
	eg.Go(func() error { return grpcserver.ServeGRPC(ctx, cfg, w, eng) })
	return eg.Wait()
}
