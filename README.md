# go-overwatch

A mono-repo for the **overwatch** fanotify filesystem-watcher daemon and its
reference consumer.

| Module | Path | Import path | What it is |
|---|---|---|---|
| overwatch | [`./overwatch`](./overwatch) | `github.com/ngicks/go-overwatch/overwatch` | The daemon: fanotify-backed Linux watcher that broadcasts change events over gRPC. Linux-only, needs `CAP_SYS_ADMIN`. |
| reconciler | [`./reconciler`](./reconciler) | `github.com/ngicks/go-overwatch/reconciler` | The reference consumer: subscribes to a daemon and reconciles filesystem state into a persistent store (PostgreSQL by default). Cross-platform, no privileges. |

The daemon is intentionally **stateless** — on any gap in the event stream a
consumer must re-`Scan` to rebuild its state (see
[`overwatch/README.md`](./overwatch/README.md)). The reconciler is the canonical
implementation of that contract.

## Why two modules

The reconciler pulls a PostgreSQL driver (pgx) and, later, other store drivers.
Keeping it in its own module isolates that dependency graph from the daemon, so
`go install …/overwatch/cmd/overwatch@latest` and anyone importing the daemon's
packages never inherit the store dependencies.

The dependency direction is one-way: `reconciler → overwatch` (only the wire
contract and the gRPC client in `overwatch/pkg/client`). The daemon never
depends on the reconciler.

## Layout

```
overwatch/      # daemon module (server, gRPC API, CLI client)
  pkg/api/...   # generated wire contract (protobuf + gRPC)
  pkg/client/   # thin, cross-platform gRPC client (shared by the CLI and reconciler)
  pkg/overwatch # the server (Linux-only)
  cmd/overwatch # the daemon + client binary
reconciler/     # consumer module
  reconcile.go  # subscribe→gap→Scan loop + Repository/ScanSink interfaces
  repo/pg/      # default PostgreSQL store (sqlc-over-pgx)
  repo/memrepo/ # in-memory store for tests/dev
  cmd/overwatch-reconciler
go.work         # ties both modules for in-repo development
```

## Development

The repo uses a Go workspace; with `go.work` present, both modules resolve each
other locally — no tags needed.

```sh
# Build / test everything
( cd overwatch  && go build ./... && go test ./... )
( cd reconciler && go build ./... && go test ./... )

# Run the daemon (Linux, privileged) — see overwatch/README.md
sudo go run ./overwatch/cmd/overwatch server serve --config /etc/overwatch/config.json

# Run the reconciler against it
go run ./reconciler/cmd/overwatch-reconciler run \
  --instance default \
  --postgres-dsn 'postgres://localhost:5432/overwatch?sslmode=disable'
```

`reconciler/go.mod` carries a `replace … => ../overwatch` so it also builds in
plain module mode (CI, linters). At release time, drop the replace and pin a
tagged `overwatch` version.
