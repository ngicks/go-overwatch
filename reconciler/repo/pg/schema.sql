-- schema.sql is the database schema for the PostgreSQL reconciler store. It is
-- embedded into the binary (see pg.go) and applied idempotently by Repo.Migrate,
-- and it is also the sqlc "schema" input (see sqlc.yaml).

CREATE TABLE IF NOT EXISTS observations (
    path       text PRIMARY KEY,
    size       bigint      NOT NULL DEFAULT 0,
    mode       bigint      NOT NULL DEFAULT 0,
    mtime      timestamptz,
    ino        bigint      NOT NULL DEFAULT 0,
    dev        bigint      NOT NULL DEFAULT 0,
    is_dir     boolean     NOT NULL DEFAULT false,
    -- seen_epoch tags the most recent scan that observed this path; the scan
    -- sweep deletes rows under a root whose epoch is not the current scan's.
    seen_epoch bigint      NOT NULL DEFAULT 0
);

-- text_pattern_ops makes starts_with()/prefix subtree queries index-friendly.
CREATE INDEX IF NOT EXISTS observations_path_prefix
    ON observations (path text_pattern_ops);

-- Monotonic scan epoch source; each BeginScan draws a fresh value.
CREATE SEQUENCE IF NOT EXISTS scan_epoch_seq;

-- Single-row table holding the reconcile watermark (highest applied event seq).
CREATE TABLE IF NOT EXISTS reconcile_state (
    id        boolean PRIMARY KEY DEFAULT true,
    watermark bigint  NOT NULL DEFAULT 0,
    CONSTRAINT reconcile_state_singleton CHECK (id)
);

INSERT INTO reconcile_state (id, watermark)
VALUES (true, 0)
ON CONFLICT (id) DO NOTHING;
