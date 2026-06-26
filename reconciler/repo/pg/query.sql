-- query.sql is the sqlc query input (see sqlc.yaml). Running `sqlc generate`
-- produces a typed Queries layer in ./sqlcgen; until that is wired into pg.go,
-- pg.go issues the equivalent SQL directly via pgx. Keep the two in sync.

-- name: GetWatermark :one
SELECT watermark FROM reconcile_state WHERE id;

-- name: SetWatermark :exec
UPDATE reconcile_state SET watermark = GREATEST(watermark, $1) WHERE id;

-- name: UpsertObservation :exec
INSERT INTO observations (path, size, mode, mtime, ino, dev, is_dir, seen_epoch)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (path) DO UPDATE SET
    size       = EXCLUDED.size,
    mode       = EXCLUDED.mode,
    mtime      = EXCLUDED.mtime,
    ino        = EXCLUDED.ino,
    dev        = EXCLUDED.dev,
    is_dir     = EXCLUDED.is_dir,
    seen_epoch = EXCLUDED.seen_epoch;

-- name: DeletePath :exec
DELETE FROM observations WHERE path = $1;

-- name: DeleteSubtree :exec
DELETE FROM observations WHERE starts_with(path, $1);

-- name: NextScanEpoch :one
SELECT nextval('scan_epoch_seq');

-- name: SweepScan :exec
DELETE FROM observations
WHERE (path = $1 OR starts_with(path, $2))
  AND seen_epoch <> $3;
