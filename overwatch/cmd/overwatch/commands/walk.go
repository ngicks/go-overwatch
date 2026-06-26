package commands

import (
	"encoding/base64"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/cli"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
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
		Long: `Walk ROOT, streaming jsonl-encoded ScanResponse items to stdout and then exit.

By default, fanotify marks are held on ROOT's filesystem for the duration of
the walk (mark first, scan second) so that live FileEvents are interleaved with
scan Observations on stdout. This closes the "file changed mid-walk" race but
requires CAP_SYS_ADMIN (run as root or grant file capabilities):

  sudo overwatch walk /srv/data
  sudo setcap cap_sys_admin+ep $(which overwatch)

Use --no-fanotify for an unprivileged, racy scan-only mode.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.FixedCompletions(nil, cobra.ShellCompDirectiveFilterDirs),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWalk(cmd, args, *flagConfig, flagNoFanotify, flagRate, flagResume)
		},
	}

	cmd.Flags().BoolVar(&flagNoFanotify, "no-fanotify", false,
		"degrade to unprivileged scan-only mode (no fanotify marks)")
	cmd.Flags().IntVar(&flagRate, "rate", 0, "scan ops per second (0 = server default)")
	cmd.Flags().StringVar(&flagResume, "resume", "",
		"resume cursor (base64url bytes from a prior run's ScanCursor line)")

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
	root := args[0]

	cfg, err := overwatch.LoadConfig(flagConfig)
	if err != nil {
		return err
	}
	// Override watch roots: walk operates on the single ROOT argument.
	cfg.Watch = []overwatch.WatchRoot{{Root: root}}

	// Decode the resume cursor if provided. protojson encodes bytes as
	// base64url (no padding); we try that first, then fall back to standard
	// base64 with padding for convenience (same policy as client_scan.go).
	var resumeBytes []byte
	if flagResume != "" {
		resumeBytes, err = base64.RawURLEncoding.DecodeString(flagResume)
		if err != nil {
			resumeBytes, err = base64.StdEncoding.DecodeString(flagResume)
			if err != nil {
				return fmt.Errorf("--resume: invalid base64 cursor %q: %w", flagResume, err)
			}
		}
	}

	eng := scan.New(cfg.Limits)
	req := scan.Request{
		Root:         root,
		MaxOpsPerSec: float64(flagRate),
		ResumeCursor: resumeBytes,
	}

	ctx := cmd.Context()
	out := cmd.OutOrStdout()

	if flagNoFanotify {
		return cli.RunScanOnly(ctx, eng, req, out)
	}

	// Fanotify mode: construct Watcher, wire the dir-cache invalidator, then
	// run the interleaved pump+scan. The Watcher is constructed with ROOT as
	// the sole watch root so marks are scoped to that filesystem only.
	w, err := overwatch.New(cfg)
	if err != nil {
		return err
	}
	w.SetDirInvalidator(eng)
	return cli.RunWalkWithFanotify(ctx, w, eng, req, out)
}
