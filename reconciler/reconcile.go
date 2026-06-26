// Package reconciler is the reference consumer of the overwatch daemon.
//
// It subscribes to the live event stream and persists derived filesystem state
// into a [Repository]. Because the daemon keeps no journal (see the project
// README's gap-marker contract), the reconciler rebuilds state by calling Scan
// whenever the stream reports a gap, and on first run against an empty store.
//
// The package depends only on pkg/client and the generated wire types — none of
// the server-side, Linux-only packages — so a reconciler can run off-host.
package reconciler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/client"
)

// Repository is the persistence boundary the reconciler drives. It is defined
// here, at the consumer, so a store only has to satisfy what the loop needs.
// Implementations must be safe for the single-goroutine use of [Reconciler.Run].
type Repository interface {
	// Watermark returns the highest event seq durably applied, or 0 if the
	// store has never been reconciled (which triggers a bootstrap scan).
	Watermark(ctx context.Context) (uint64, error)

	// ApplyEvent durably records one live event and advances the watermark to
	// ev.Seq. It must be idempotent: re-applying a seq <= the current watermark
	// is a no-op. Deletes/moves of a directory (ev.IsDir) prune the subtree.
	ApplyEvent(ctx context.Context, ev *overwatchv1.FileEvent) error

	// BeginScan opens a reconcile epoch for root. Observations streamed into the
	// returned [ScanSink] are upserted; Commit then sweeps away any entry under
	// root not observed this epoch — that is how deletes missed during a gap are
	// recovered.
	BeginScan(ctx context.Context, root string) (ScanSink, error)
}

// ScanSink collects the observations of a single scan epoch and atomically
// reconciles them against the store on Commit.
type ScanSink interface {
	// Observe records that path exists now with these attrs (idempotent).
	Observe(ctx context.Context, obs *overwatchv1.Observation) error
	// Commit atomically replaces the store's view of the scanned subtree with
	// the observed set and advances the watermark.
	Commit(ctx context.Context, watermark uint64) error
	// Close aborts the epoch if Commit was not called; it is a no-op afterwards.
	Close() error
}

// Reconciler drives a [Repository] from an overwatch daemon. Construct it with
// [New] and run it with [Run].
type Reconciler struct {
	client  *client.Client
	repo    Repository
	roots   []string
	logger  *slog.Logger
	backoff time.Duration
}

// Option configures a [Reconciler].
type Option func(*Reconciler)

// WithRoots pins the set of watch roots to reconcile. When unset, the roots are
// discovered from the daemon's Status response.
func WithRoots(roots ...string) Option {
	return func(r *Reconciler) { r.roots = roots }
}

// WithLogger sets the structured logger. Defaults to slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(r *Reconciler) {
		if l != nil {
			r.logger = l
		}
	}
}

// WithBackoff sets the delay before re-subscribing after the stream drops.
func WithBackoff(d time.Duration) Option {
	return func(r *Reconciler) {
		if d > 0 {
			r.backoff = d
		}
	}
}

// New builds a Reconciler that drives repo from the daemon reachable via c.
func New(c *client.Client, repo Repository, opts ...Option) *Reconciler {
	r := &Reconciler{
		client:  c,
		repo:    repo,
		logger:  slog.Default(),
		backoff: time.Second,
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Run reconciles until ctx is cancelled or the daemon shuts down cleanly. It
// re-subscribes with a fixed backoff when the stream drops mid-flight; the
// watermark in the store makes each re-subscription resume where it left off.
func (r *Reconciler) Run(ctx context.Context) error {
	roots, err := r.resolveRoots(ctx)
	if err != nil {
		return err
	}
	r.logger.Info("reconciler starting", "roots", roots)

	for {
		err := r.runOnce(ctx, roots)
		if err == nil {
			return nil // daemon shut down cleanly (stream EOF)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.logger.Warn("subscription ended; retrying", "err", err, "backoff", r.backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.backoff):
		}
	}
}

// runOnce bootstraps if needed, then drives a single Subscribe stream to
// completion. It returns nil only on a clean stream EOF.
func (r *Reconciler) runOnce(ctx context.Context, roots []string) error {
	wm, err := r.repo.Watermark(ctx)
	if err != nil {
		return fmt.Errorf("read watermark: %w", err)
	}

	if wm == 0 {
		// Fresh store: anchor the watermark at the ring head captured *before*
		// scanning, so the subscription below replays every event since the
		// snapshot and nothing is lost in the bootstrap window.
		head, err := r.ringHead(ctx)
		if err != nil {
			return err
		}
		if err := r.reconcileRoots(ctx, roots, head); err != nil {
			return err
		}
		wm = head
		r.logger.Info("bootstrap scan complete", "watermark", wm)
	}

	stream, err := r.client.Subscribe(ctx, &overwatchv1.SubscribeRequest{FromSeq: wm + 1})
	if err != nil {
		return fmt.Errorf("subscribe from seq %d: %w", wm+1, err)
	}

	return driveSubscribe(
		ctx,
		r.repo,
		stream,
		func(ctx context.Context, gap *overwatchv1.GapMarker) error {
			r.logger.Info("gap; reconciling", "kind", gap.GetKind(), "seq", gap.GetSeq())
			head, err := r.ringHead(ctx)
			if err != nil {
				return err
			}
			return r.reconcileRoots(ctx, roots, head)
		},
	)
}

// subStream is the slice of a Subscribe stream the loop needs; grpc's generated
// client satisfies it, which keeps driveSubscribe unit-testable with a fake.
type subStream interface {
	Recv() (*overwatchv1.SubscribeResponse, error)
}

// driveSubscribe reads a Subscribe stream, applying events to repo and invoking
// onGap for each gap marker. It returns nil on a clean EOF.
func driveSubscribe(
	ctx context.Context,
	repo Repository,
	stream subStream,
	onGap func(context.Context, *overwatchv1.GapMarker) error,
) error {
	for {
		resp, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if st, ok := status.FromError(err); ok && st.Code() == codes.Canceled {
				return ctx.Err()
			}
			return fmt.Errorf("subscribe recv: %w", err)
		}

		switch item := resp.GetItem().(type) {
		case *overwatchv1.SubscribeResponse_Event:
			if err := repo.ApplyEvent(ctx, item.Event); err != nil {
				return fmt.Errorf("apply event seq %d: %w", item.Event.GetSeq(), err)
			}
		case *overwatchv1.SubscribeResponse_Gap:
			if err := onGap(ctx, item.Gap); err != nil {
				return fmt.Errorf("reconcile after gap %s: %w", item.Gap.GetKind(), err)
			}
		}
	}
}

// reconcileRoots scans every root, anchoring each epoch's watermark at the same
// ring head so a partial failure leaves the store at a consistent seq.
func (r *Reconciler) reconcileRoots(ctx context.Context, roots []string, watermark uint64) error {
	for _, root := range roots {
		if err := r.reconcileRoot(ctx, root, watermark); err != nil {
			return err
		}
	}
	return nil
}

// reconcileRoot pulls a full scan of root and commits it as one epoch.
func (r *Reconciler) reconcileRoot(ctx context.Context, root string, watermark uint64) error {
	stream, err := r.client.Scan(ctx, &overwatchv1.ScanRequest{Root: root})
	if err != nil {
		return fmt.Errorf("scan %s: %w", root, err)
	}

	sink, err := r.repo.BeginScan(ctx, root)
	if err != nil {
		return fmt.Errorf("begin scan %s: %w", root, err)
	}
	defer func() { _ = sink.Close() }()

	for {
		resp, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("scan %s recv: %w", root, err)
		}
		if batch := resp.GetBatch(); batch != nil {
			for _, obs := range batch.GetObservations() {
				if err := sink.Observe(ctx, obs); err != nil {
					return fmt.Errorf("observe %s: %w", obs.GetPath(), err)
				}
			}
		}
		// ScanCursor checkpoints and ScanDone are informational for a
		// full-pass reconcile and need no action here.
	}

	if err := sink.Commit(ctx, watermark); err != nil {
		return fmt.Errorf("commit scan %s: %w", root, err)
	}
	return nil
}

// ringHead returns the daemon's current ring head sequence.
func (r *Reconciler) ringHead(ctx context.Context) (uint64, error) {
	st, err := r.client.Status(ctx, &overwatchv1.StatusRequest{})
	if err != nil {
		return 0, fmt.Errorf("status: %w", err)
	}
	return st.GetRingHeadSeq(), nil
}

// resolveRoots returns the configured roots, discovering them from Status when
// none were pinned via WithRoots.
func (r *Reconciler) resolveRoots(ctx context.Context) ([]string, error) {
	if len(r.roots) > 0 {
		return r.roots, nil
	}
	st, err := r.client.Status(ctx, &overwatchv1.StatusRequest{})
	if err != nil {
		return nil, fmt.Errorf("status: %w", err)
	}
	roots := make([]string, 0, len(st.GetRoots()))
	for _, root := range st.GetRoots() {
		roots = append(roots, root.GetRoot())
	}
	if len(roots) == 0 {
		return nil, errors.New("no watch roots configured on the daemon")
	}
	return roots, nil
}
