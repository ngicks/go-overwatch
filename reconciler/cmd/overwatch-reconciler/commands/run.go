package commands

import (
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/ngicks/go-overwatch/overwatch/pkg/client"
	"github.com/ngicks/go-overwatch/reconciler"
	"github.com/ngicks/go-overwatch/reconciler/repo/pg"
)

func runCmd(parent *cobra.Command, flagConfig *string) {
	var (
		flagSocket   string
		flagInstance string
		flagDSN      string
		flagRoots    []string
	)

	cmd := &cobra.Command{
		Use:               "run",
		Short:             "Subscribe to the daemon and reconcile state into the PostgreSQL store",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRun(cmd, args, *flagConfig, flagSocket, flagInstance, flagDSN, flagRoots)
		},
	}

	cmd.Flags().StringVar(&flagSocket, "socket", "",
		"explicit daemon unix socket path (wins over --instance)")
	cmd.Flags().StringVar(&flagInstance, "instance", "",
		"daemon instance name; resolves to /run/overwatch/<instance>/<instance>.sock")
	cmd.Flags().StringVar(&flagDSN, "postgres-dsn", "",
		"PostgreSQL connection string for the state store")
	cmd.Flags().StringArrayVar(&flagRoots, "root", nil,
		"watch root to reconcile; may be repeated (empty = discover from daemon)")

	parent.AddCommand(cmd)
}

// runRun composes the reconciler from config + flags and runs it until the
// context is cancelled. It is wiring only: the reconcile logic lives in the
// reconciler package.
func runRun(
	cmd *cobra.Command,
	_ []string,
	flagConfig, flagSocket, flagInstance, flagDSN string,
	flagRoots []string,
) error {
	cfg, err := reconciler.LoadConfig(flagConfig)
	if err != nil {
		return err
	}
	if cmd.Flags().Changed("socket") {
		cfg.Socket = flagSocket
	}
	if cmd.Flags().Changed("instance") {
		cfg.Instance = flagInstance
	}
	if cmd.Flags().Changed("postgres-dsn") {
		cfg.PostgresDSN = flagDSN
	}
	if cmd.Flags().Changed("root") {
		cfg.Roots = flagRoots
	}

	ctx := cmd.Context()

	conn, err := client.DialSocket(cfg.SocketPath())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	repo, err := pg.Open(ctx, cfg.PostgresDSN)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer repo.Close()

	opts := []reconciler.Option{reconciler.WithLogger(slog.Default())}
	if len(cfg.Roots) > 0 {
		opts = append(opts, reconciler.WithRoots(cfg.Roots...))
	}

	return reconciler.New(conn, repo, opts...).Run(ctx)
}
