# overwatch-reconciler

The reference consumer of the [overwatch](../overwatch) daemon. It subscribes to
the live event stream and persists derived filesystem state into a
[`Repository`](./reconcile.go). Because the daemon keeps no journal, on any gap
marker — and on first run against an empty store — it rebuilds state by calling
`Scan`.

This module depends only on the daemon's wire contract and gRPC client
(`overwatch/pkg/client`), never the Linux-only server, so a reconciler can run
off-host.

## Packages

| Package | Purpose |
|---|---|
| `reconciler` (root) | The subscribe→gap→Scan loop and the `Repository` / `ScanSink` interfaces. |
| `repo/pg` | The default store: PostgreSQL via pgx. |
| `repo/memrepo` | In-memory store for tests and local development. |
| `cmd/overwatch-reconciler` | The binary. |

## Run

```sh
go run ./cmd/overwatch-reconciler run \
  --instance default \
  --postgres-dsn 'postgres://user:pass@localhost:5432/overwatch?sslmode=disable'
```

`run` discovers the watch roots from the daemon's `Status` unless `--root` is
given. Configuration layers as `defaults < file < env < flags`; see
`overwatch-reconciler config` and `config.go`.

## Deployment

- [`doc/ops/systemd.md`](./doc/ops/systemd.md) — run the binary as a hardened
  systemd service next to a host daemon ([`overwatch-reconciler.service`](./doc/ops/overwatch-reconciler.service)).
- [`doc/ops/quadlet.md`](./doc/ops/quadlet.md) — run the reconciler **and**
  PostgreSQL as Podman Quadlets ([`doc/ops/quadlet/`](./doc/ops/quadlet/)),
  built from the [`Containerfile`](./Containerfile).

## The PostgreSQL store (`repo/pg`)

`schema.sql`, `query.sql`, and `sqlc.yaml` are the [sqlc](https://sqlc.dev)
source of truth. `pg.go` currently issues the equivalent SQL directly through
pgx so the module builds without a code-generation step. To adopt the typed
layer:

```sh
cd repo/pg && sqlc generate   # emits ./sqlcgen
```

then refactor `pg.go`'s methods to delegate to the generated `Queries`. Keep
`query.sql` and `pg.go` in sync until then.

### Reconcile model

- **Live events** advance a watermark (`reconcile_state.watermark`). Applying an
  event whose seq is not past the watermark is a no-op (idempotent replay).
- **Scan** uses mark-and-sweep: each `BeginScan` draws a fresh epoch, observed
  rows are tagged with it, and `Commit` deletes any row under the root not tagged
  this epoch — recovering deletes missed during a gap.
- The bootstrap/gap scan anchors its watermark at the daemon ring head captured
  *before* the scan, so the subscription replays everything since and nothing is
  lost in the scan window.
