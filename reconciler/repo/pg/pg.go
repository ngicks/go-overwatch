// Package pg is the default, PostgreSQL-backed [reconciler.Repository].
//
// It is the reference persistence layer for the reconciler. The SQL lives in
// query.sql / schema.sql as the sqlc source of truth (see sqlc.yaml); this file
// currently issues the equivalent statements directly through pgx so the module
// builds without a code-generation step. Running `sqlc generate` produces a
// typed Queries layer in ./sqlcgen that these methods can delegate to.
package pg

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/reconciler"
)

//go:embed schema.sql
var schemaSQL string

// compile-time assertion that Repo satisfies the consumer interface.
var _ reconciler.Repository = (*Repo)(nil)

// Repo is a PostgreSQL-backed reconciler store.
type Repo struct {
	pool *pgxpool.Pool
}

// New wraps an existing pool. The caller owns the pool's lifecycle.
func New(pool *pgxpool.Pool) *Repo {
	return &Repo{pool: pool}
}

// Open creates a pool from a libpq DSN and applies the schema. The returned
// Repo owns the pool; call Close to release it.
func Open(ctx context.Context, dsn string) (*Repo, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	r := New(pool)
	if err := r.Migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return r, nil
}

// Close releases the underlying pool (only meaningful when created via Open).
func (r *Repo) Close() { r.pool.Close() }

// Migrate applies the embedded schema idempotently.
func (r *Repo) Migrate(ctx context.Context) error {
	if _, err := r.pool.Exec(ctx, schemaSQL); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

// Watermark returns the highest applied event seq, or 0 for a fresh store.
func (r *Repo) Watermark(ctx context.Context) (uint64, error) {
	var wm int64
	err := r.pool.QueryRow(ctx, `SELECT watermark FROM reconcile_state WHERE id`).Scan(&wm)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get watermark: %w", err)
	}
	return uint64(wm), nil
}

// ApplyEvent records one live event in a transaction, advancing the watermark.
// It is idempotent: an event whose seq is not past the stored watermark is
// dropped.
func (r *Repo) ApplyEvent(ctx context.Context, ev *overwatchv1.FileEvent) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var wm int64
	if err := tx.QueryRow(ctx, `SELECT watermark FROM reconcile_state WHERE id FOR UPDATE`).
		Scan(&wm); err != nil {
		return fmt.Errorf("lock watermark: %w", err)
	}
	if ev.GetSeq() <= uint64(wm) {
		return nil // already applied
	}

	switch ev.GetKind() {
	case overwatchv1.EventKind_EVENT_KIND_CREATE,
		overwatchv1.EventKind_EVENT_KIND_MODIFY,
		overwatchv1.EventKind_EVENT_KIND_ATTRIB,
		overwatchv1.EventKind_EVENT_KIND_CLOSE_WRITE:
		if err := upsert(ctx, tx, ev.GetPath(), ev.GetStat(), ev.GetIsDir(), 0); err != nil {
			return err
		}
	case overwatchv1.EventKind_EVENT_KIND_DELETE:
		if err := deleteTree(ctx, tx, ev.GetPath(), ev.GetIsDir()); err != nil {
			return err
		}
	case overwatchv1.EventKind_EVENT_KIND_MOVE:
		if err := deleteTree(ctx, tx, ev.GetOldPath(), ev.GetIsDir()); err != nil {
			return err
		}
		if err := upsert(ctx, tx, ev.GetPath(), ev.GetStat(), ev.GetIsDir(), 0); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(
		ctx,
		`UPDATE reconcile_state SET watermark = $1 WHERE id`,
		int64(ev.GetSeq()),
	); err != nil {
		return fmt.Errorf("set watermark: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// BeginScan starts a transactional mark-and-sweep epoch for root.
func (r *Repo) BeginScan(ctx context.Context, root string) (reconciler.ScanSink, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin scan: %w", err)
	}
	var epoch int64
	if err := tx.QueryRow(ctx, `SELECT nextval('scan_epoch_seq')`).Scan(&epoch); err != nil {
		_ = tx.Rollback(ctx)
		return nil, fmt.Errorf("next scan epoch: %w", err)
	}
	return &scanSink{tx: tx, root: root, epoch: epoch}, nil
}

// scanSink upserts observations tagged with its epoch, then on Commit deletes
// any entry under root not tagged this epoch (i.e. no longer present).
type scanSink struct {
	tx    pgx.Tx
	root  string
	epoch int64
	done  bool
}

func (s *scanSink) Observe(ctx context.Context, obs *overwatchv1.Observation) error {
	return upsert(ctx, s.tx, obs.GetPath(), obs.GetStat(), false, s.epoch)
}

func (s *scanSink) Commit(ctx context.Context, watermark uint64) error {
	if _, err := s.tx.Exec(ctx,
		`DELETE FROM observations WHERE (path = $1 OR starts_with(path, $2)) AND seen_epoch <> $3`,
		s.root, s.root+"/", s.epoch,
	); err != nil {
		return fmt.Errorf("sweep: %w", err)
	}
	if _, err := s.tx.Exec(ctx,
		`UPDATE reconcile_state SET watermark = GREATEST(watermark, $1) WHERE id`, int64(watermark),
	); err != nil {
		return fmt.Errorf("set watermark: %w", err)
	}
	if err := s.tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit scan: %w", err)
	}
	s.done = true
	return nil
}

func (s *scanSink) Close() error {
	if s.done {
		return nil
	}
	s.done = true
	// Roll back on a fresh context so abort still runs if the caller's ctx was
	// cancelled (the common reason Close is reached without Commit).
	return s.tx.Rollback(context.Background())
}

// upsert inserts or updates one observation row, tagging it with seenEpoch.
func upsert(
	ctx context.Context,
	q pgx.Tx,
	path string,
	stat *overwatchv1.StatInfo,
	isDir bool,
	seenEpoch int64,
) error {
	var (
		size, ino, dev int64
		mode           int64
		mtime          *time.Time
	)
	if stat != nil {
		size = int64(stat.GetSize())
		mode = int64(stat.GetMode())
		ino = int64(stat.GetIno())
		dev = int64(stat.GetDev())
		if ts := stat.GetMtime(); ts != nil {
			mtime = new(ts.AsTime())
		}
	}
	_, err := q.Exec(ctx,
		`INSERT INTO observations (path, size, mode, mtime, ino, dev, is_dir, seen_epoch)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 ON CONFLICT (path) DO UPDATE SET
		   size = EXCLUDED.size, mode = EXCLUDED.mode, mtime = EXCLUDED.mtime,
		   ino = EXCLUDED.ino, dev = EXCLUDED.dev, is_dir = EXCLUDED.is_dir,
		   seen_epoch = EXCLUDED.seen_epoch`,
		path, size, mode, mtime, ino, dev, isDir, seenEpoch,
	)
	if err != nil {
		return fmt.Errorf("upsert %s: %w", path, err)
	}
	return nil
}

// deleteTree removes path and, when isDir, every entry beneath it.
func deleteTree(ctx context.Context, q pgx.Tx, path string, isDir bool) error {
	if _, err := q.Exec(ctx, `DELETE FROM observations WHERE path = $1`, path); err != nil {
		return fmt.Errorf("delete %s: %w", path, err)
	}
	if isDir {
		if _, err := q.Exec(
			ctx,
			`DELETE FROM observations WHERE starts_with(path, $1)`,
			path+"/",
		); err != nil {
			return fmt.Errorf("delete subtree %s: %w", path, err)
		}
	}
	return nil
}
