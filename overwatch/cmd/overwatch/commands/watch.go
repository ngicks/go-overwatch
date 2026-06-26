package commands

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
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
	w, err := overwatch.New(cfg)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	sub, err := w.Subscribe(ctx, overwatch.SubscribeOptions{})
	if err != nil {
		return err
	}

	eg, egCtx := errgroup.WithContext(ctx)
	eg.Go(func() error { return w.Run(egCtx) })
	eg.Go(func() error {
		wr := cli.NewSubscribeResponseWriter(cmd.OutOrStdout())
		for item, err := range sub.Events() {
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil
				}
				return err
			}
			if err := wr.Write(item); err != nil {
				return err
			}
		}
		return nil
	})
	return eg.Wait()
}
