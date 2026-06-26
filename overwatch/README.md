# overwatch

A fanotify-backed Linux filesystem watcher daemon. `overwatch` attaches to one
or more directory trees using `fanotify` filesystem marks and broadcasts
structured change events to consumers over gRPC on a Unix socket.  Consumers
may run in containers on the same host — the per-instance socket directory is
bind-mounted in.  Two standalone JSONL modes (`watch`, `walk`) are also
provided for scripting use cases without a long-running daemon.

The core design constraint: fanotify has no persistent journal.  `overwatch`
makes this explicit with gap markers (`STREAM_START`, `OVERFLOW`,
`RING_EVICTED`, `SUBSCRIBER_LAGGED`).  On any gap a consumer must call `Scan`
to reconcile its state; the server is intentionally stateless — persistence is
the consumer's responsibility.

Architecture detail and rationale live in
[doc/plan/00-initial/PLAN.md](doc/plan/00-initial/PLAN.md).

---

## Requirements

| Requirement | Notes |
|---|---|
| Linux kernel >= 5.17 | `FAN_REPORT_DFID_NAME` + `FAN_RENAME` required |
| `CAP_SYS_ADMIN` | fanotify filesystem marks need this capability |
| Go 1.26+ | to build from source |

The kernel floor **consciously excludes** RHEL 9 (kernel 5.14) and Ubuntu 22.04
GA (kernel 5.15).  The binary refuses to start on kernels that do not support
the required fanotify features rather than silently degrading.

Environments that prohibit `CAP_SYS_ADMIN` (e.g. unprivileged containers)
receive a clear error at startup.  The `walk --no-fanotify` flag degrades to
an unprivileged directory scan when you only need point-in-time enumeration.

---

## Install / Build

```sh
# Install latest from source
go install github.com/ngicks/go-overwatch/overwatch/cmd/overwatch@latest

# Or build locally
git clone https://github.com/ngicks/go-overwatch
cd go-overwatch
go build -o overwatch ./cmd/overwatch
```

---

## Quick Start

### Standalone event stream (no daemon)

```sh
# Requires CAP_SYS_ADMIN (run as root or via setcap, see Privileges below)
sudo overwatch watch --root /srv/data
```

Events are emitted as newline-delimited JSON (protojson) on stdout.

### Standalone directory scan

```sh
# Privileged: fanotify-assisted live scan (also requires CAP_SYS_ADMIN)
sudo overwatch walk /srv/data

# Unprivileged: plain directory walk, no fanotify
overwatch walk --no-fanotify /srv/data

# Resume a previous scan from a cursor
overwatch walk --no-fanotify --resume <base64url-cursor> /srv/data

# Throttle ops (0 = server/config default)
sudo overwatch walk --rate 100 /srv/data
```

### Daemon mode

**1. Write a config file** (see [Configuration](#configuration)):

```json
{
  "instance": "default",
  "watch": [{ "root": "/srv/data" }]
}
```

**2. Start the server** (requires `CAP_SYS_ADMIN`):

```sh
sudo overwatch server serve --config /etc/overwatch/config.json
```

The server creates `/run/overwatch/default/` (mode `0750`) and binds
`/run/overwatch/default/default.sock` (mode `0660`).

**3. Consume events from another terminal:**

```sh
# Live event tail
overwatch client events

# Subscribe replaying from sequence 42
overwatch client events --from-seq 42

# Filter to a path glob
overwatch client events --include '/srv/data/uploads/**'

# Point-in-time directory scan via gRPC
overwatch client scan /srv/data

# Daemon health / ring position
overwatch client status
```

Connect to a non-default instance:

```sh
overwatch client --instance myapp events
overwatch client --socket /run/overwatch/myapp/myapp.sock events
```

---

## Privileges

`overwatch server serve`, `overwatch watch`, and `overwatch walk` (without
`--no-fanotify`) require `CAP_SYS_ADMIN`.

**Option A — run as root:**

```sh
sudo overwatch server serve --config /etc/overwatch/config.json
```

**Option B — capability on the binary (recommended for production):**

```sh
sudo setcap cap_sys_admin+ep /usr/local/bin/overwatch
overwatch server serve --config /etc/overwatch/config.json
```

See [doc/ops/systemd.md](doc/ops/systemd.md) for a systemd unit that uses
`AmbientCapabilities` to run as a non-root user.

---

## Configuration

Configuration is layered: built-in defaults are overridden by the config file,
then by environment variables, then by CLI flags.

### File resolution order

1. `--config <path>` flag
2. `$OVERWATCH_CONF`
3. `os.UserConfigDir()/overwatch/config.json` (e.g. `~/.config/overwatch/config.json`)

Print the resolved config (useful for debugging):

```sh
overwatch config
```

### Full config schema with defaults

```json
{
  "instance": "default",
  "listen": {
    "unix": "",
    "tcp":  ""
  },
  "watch": [],
  "events": ["create", "modify", "delete", "move", "attrib", "close_write"],
  "limits": {
    "syscalls_per_sec":              1000,
    "max_concurrent_dir_scans":      8,
    "default_scan_ops_per_sec":      200,
    "ring_capacity":                 65536,
    "subscriber_buffer":             4096,
    "dir_cache_max_entries_per_dir": 4096,
    "dir_cache_memory_bytes":        67108864
  }
}
```

`max_concurrent_dir_scans` defaults to `min(runtime.NumCPU(), 8)`.

`listen.unix` empty → socket path derived as
`/run/overwatch/<instance>/<instance>.sock`.  
`listen.tcp` empty → TCP disabled.  When set (e.g. `"0.0.0.0:9090"`) the
server also listens on TCP — **no authentication**; restrict to trusted
networks or loopback. See [doc/ops/containers.md](doc/ops/containers.md).

`instance` must match `^[A-Za-z0-9._-]+$` and must not be `.` or `..`.

### Environment variables

| Variable | Config field overridden |
|---|---|
| `OVERWATCH_CONF` | config file path |
| `OVERWATCH_INSTANCE` | `instance` |
| `OVERWATCH_SYSCALLS_PER_SEC` | `limits.syscalls_per_sec` |
| `OVERWATCH_MAX_CONCURRENT_DIR_SCANS` | `limits.max_concurrent_dir_scans` |
| `OVERWATCH_DEFAULT_SCAN_OPS_PER_SEC` | `limits.default_scan_ops_per_sec` |
| `OVERWATCH_RING_CAPACITY` | `limits.ring_capacity` |
| `OVERWATCH_SUBSCRIBER_BUFFER` | `limits.subscriber_buffer` |
| `OVERWATCH_DIR_CACHE_MAX_ENTRIES_PER_DIR` | `limits.dir_cache_max_entries_per_dir` |
| `OVERWATCH_DIR_CACHE_MEMORY_BYTES` | `limits.dir_cache_memory_bytes` |

`watch` and `events` are not overridable via environment; use a config file.

### `syscalls_per_sec` budget

This is the global budget shared by **all scan activity** (`Scan` RPCs,
`walk`): every `getdents`/`lstat` a walk performs draws from it.  It does not
affect live fanotify event delivery.  The default of `1000` assumes a local
SSD (a 5M-file scan ≈ 5.5M syscalls → ~1.5h per full pass; ~1% of modest NVMe
random-read capability).  On HDD (~100–200 IOPS) or NFS-backed paths, drop it
to ~100 to avoid saturating the disk:

```json
{ "limits": { "syscalls_per_sec": 100 } }
```

---

## Event Semantics

Events are emitted in sequence order.  Each `FileEvent` carries a monotonic
`seq` number, an RFC 3339 `time`, a `kind`, an `origin` (`FANOTIFY` or
`SCAN`), and `path` (plus `old_path` for `MOVE`).

| Kind | Meaning |
|---|---|
| `CREATE` | File or directory created |
| `MODIFY` | File content modified |
| `DELETE` | File or directory deleted |
| `MOVE` | Rename; `old_path` holds the source |
| `ATTRIB` | Metadata change (permissions, owner, xattr) |
| `CLOSE_WRITE` | File closed after write — use this as the debounce signal |

### Gap markers

When the event stream has a discontinuity, a `GapMarker` is emitted instead of
a `FileEvent`.  **On any gap, the consumer must call `Scan` to reconcile.**

| Kind | When emitted | Required consumer action |
|---|---|---|
| `STREAM_START` | Daemon (re)started — anything before it is unknown | Scan all watched roots |
| `OVERFLOW` | Kernel fanotify queue overflowed | Scan affected roots |
| `RING_EVICTED` | Ring buffer wrapped past the consumer's position | Scan to catch up |
| `SUBSCRIBER_LAGGED` | Consumer read too slowly; events were skipped | Scan to catch up |

### Known blind spots

- **mmap writes** — files modified via `mmap` do not produce `MODIFY` or
  `CLOSE_WRITE` events.
- `ATTRIB` events are on by default; remove `"attrib"` from `events` to
  suppress them if your workload produces excessive metadata noise.

---

## Consuming from Containers

Bind-mount the per-instance directory into the container.  Access control is
directory ownership and mode (`0750`; group ownership = instance group).
See [doc/ops/containers.md](doc/ops/containers.md) for examples.

---

## Development and Testing

```sh
# Unit tests (no privileges required)
go test ./...

# Privileged integration tests (must run as root; env vars must survive sudo)
sudo OVERWATCH_E2E=1 OVERWATCH_E2E_ROOTS=/tmp/e2e-root go test ./e2e/overwatch/...
```

For full kernel-level testing, a QEMU/KVM VM fixture is provided.  See
[e2e/vm/README.md](e2e/vm/README.md) for setup and usage.

---

## Status

Pre-release (v0).  The public API and config schema may change without notice.

Architecture decisions and milestone status: [doc/plan/00-initial/PLAN.md](doc/plan/00-initial/PLAN.md).
