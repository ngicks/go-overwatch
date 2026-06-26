# go-overwatch — Initial Plan

Status: draft for review
Date: 2026-06-11

## 1. Context

`go-overwatch` is a fanotify-backed filesystem watcher for Linux. It runs as a
host-space daemon (fanotify `FAN_MARK_FILESYSTEM` requires `CAP_SYS_ADMIN`) and
serves filesystem change events to downstream consumers — which may run in
containers — over gRPC, plus a standalone jsonl streaming mode for pipe-style
consumption. Target filesystems: ext4, XFS, ZFS.

The core problem beyond "relay fanotify events" is **gaps**: fanotify has no
journal, so events are lost while the daemon is down, on kernel queue overflow
(`FAN_Q_OVERFLOW`), and in known blind spots (e.g. mmap writes). Some
reconciliation mechanism is required.

### Decisions settled in design discussion

| Topic | Decision |
|---|---|
| Platform | Linux-only, build-tagged. Non-linux builds compile but `serve`/`watch` return a clear error. |
| State model | **Stateless server (Shape B).** In-memory event ring with sequence cursors; downstreams own persistence and reconciliation. No file-state index in the server. |
| Reconciliation contract | Idempotent **observations** + inline **gap markers** + client-pulled **`Scan` RPC**. Server never promises diff completeness it cannot keep (per-downstream baselines differ). |
| RPC stack | grpc-go + buf, layout mirroring `cmdman/pkg/api` (`buf.yaml`, `buf.gen.yaml`, `schema/proto/<pkg>/v1/`, `gen/proto/go/`). |
| Watch scope | Config lists **directory subtrees**; engine marks the containing filesystem(s) and filters events by prefix + include/exclude globs. |
| Walk concurrency | Per-request walk state (DFS stack, scope, pace); **shared global budget** (one `rate.Limiter` for syscalls/sec + one `semaphore.Weighted` for in-flight dir scans); `singleflight` per directory; size-capped LRU dir cache invalidated by fanotify events. |
| Enumeration | Chunked `getdents64` in native (unsorted) kernel order; **never** collect-and-sort whole directories; sorted order only for subdirectory recursion; `d_off` cookies as resumable cursors for giant directories. |
| Change detection | Stat-only observations (size, mtime, ctime, inode, mode, …). No hashing in the server — downstreams that need content identity (sha256, thumbnails) compute it themselves. |
| Storage | None initially. `modernc.org/sqlite` is the designated backend **if/when** the optional per-directory digest index or persistent scrub schedule is added later (explicitly out of scope now). |

### Defaults confirmed in review

- **Transport**: unix domain socket by default, at a **per-instance nested
  path**: `/run/overwatch/<instance>/<instance>.sock` with instance name
  defaulting to `default` (→ `/run/overwatch/default/default.sock`). The
  per-instance directory is the isolation unit: multiple servers run side by
  side, and directory ownership/mode (e.g. `0750`, instance-specific group)
  controls which clients can reach which server — and scopes any other
  per-instance runtime data (pidfile, etc.) the same way. Optional TCP listen
  stays in v0 config.
- **Kernel baseline**: **≥ 5.17 required** (`FAN_REPORT_DFID_NAME` +
  `FAN_RENAME`). Rename events are always paired old/new; there is **no**
  unpaired `MOVED_FROM`/`MOVED_TO` fallback. Verified at startup with a clear
  error. Consciously excludes RHEL 9 (5.14) and Ubuntu 22.04 GA kernel (5.15,
  non-HWE).
- **`ATTRIB` events**: delivered by default; downstreams filter via the
  `events` config key or their subscription if unwanted. (utimes-only changes
  alter ctime, which stat-based reconciliation compares anyway — keeping them
  default-on gives a consistent picture.)
- **Binary name**: `overwatch`.

### CLI conventions (per `go-edit-cobra` skill — settled)

- `--config` is a **persistent flag on the root command**, threaded as
  `&flagConfig` into every config-loading subcommand wrapper.
- Config file is **JSON** (skill-canonical), layered
  **defaults < file < env < flags**; path resolution: `--config` →
  `$OVERWATCH_CONF` → `os.UserConfigDir()/overwatch/config.json`. Env vars
  `OVERWATCH_*` via the `EnvLoader` pattern in `pkg/overwatch/config.go`.
- Mandatory `version` and `config` (prints resolved config) subcommands,
  `--version` root alias, `loggerfactory` opt-in logging, `cmdsignals`
  signal wiring — all per skill scaffold.

## 2. Architecture overview

```
                        ┌────────────────────────────────────────────┐
                        │ overwatch daemon (host, CAP_SYS_ADMIN)     │
                        │                                            │
 fanotify (per fsid) ──▶│ engine ──▶ filter ──▶ ring buffer ──┐      │
                        │   │ (path resolve)   (seq numbers)  │      │
                        │   │                                 ▼      │
                        │   │ invalidate              broadcaster    │
                        │   ▼                                 │      │
                        │ dir LRU cache ◀── scan engine       │      │
                        │ singleflight      (per-req walks,   │      │
                        │                    global budget)   │      │
                        └───────────│─────────────────│───────┴──────┘
                                    │ Scan stream     │ Subscribe stream
                                    ▼                 ▼
                              downstream A      downstream B   (containers;
                              (own sqlite,      (own state)     unix socket
                               sha256, thumbs)                  bind-mounted)
```

Components:

- **fanotify engine** — one fanotify fd per unique fsid covering configured
  roots; `FAN_CLASS_NOTIF | FAN_REPORT_DFID_NAME`; resolves dir file handles to
  paths (`open_by_handle_at` + `/proc/self/fd` readlink + entry name); emits
  raw events.
- **filter** — drops events outside configured subtrees / matching excludes,
  before they cost ring space.
- **ring buffer** — fixed-capacity in-memory history with monotonically
  increasing `seq`. Subscribers resume with `from_seq`; if evicted, they get a
  `GAP(RING_EVICTED)` marker and must `Scan` to heal.
- **broadcaster** — fan-out to subscriber streams with per-subscriber
  buffering; a slow subscriber gets a gap marker + drop, never blocks others.
- **scan engine** — serves `Scan` RPCs. Per-request DFS walk; all syscalls
  metered by the global budget; `singleflight` + LRU dedup overlapping walks.
- **gRPC server** — Subscribe / Scan / Status on unix socket (+ optional TCP).
- **jsonl mode** — `overwatch watch` runs engine + walker in-process with no
  gRPC server, streaming jsonl to stdout.

## 3. Public API

### 3.1 gRPC (`pkg/api/schema/proto/overwatch/v1/overwatch.proto`)

```proto
syntax = "proto3";
package overwatch.v1;

service OverwatchService {
  // Live events + short-gap replay from the in-memory ring.
  rpc Subscribe(SubscribeRequest) returns (stream SubscribeResponse);
  // Client-pulled, paced walk of a subtree. No client = no walk.
  rpc Scan(ScanRequest) returns (stream ScanResponse);
  rpc Status(StatusRequest) returns (StatusResponse);
}

message SubscribeRequest {
  uint64 from_seq = 1;           // 0 = live tail only
  repeated string include = 2;   // path globs; empty = all configured roots
  repeated string exclude = 3;
}

message SubscribeResponse {
  oneof item {
    FileEvent event = 1;
    GapMarker gap   = 2;
  }
}

enum EventKind {
  EVENT_KIND_UNSPECIFIED = 0;
  EVENT_KIND_CREATE = 1;
  EVENT_KIND_MODIFY = 2;       // FAN_MODIFY: data changed; may fire many times per write session
  EVENT_KIND_DELETE = 3;
  EVENT_KIND_MOVE = 4;         // always paired old/new (FAN_RENAME; kernel floor 5.17)
  EVENT_KIND_ATTRIB = 5;
  EVENT_KIND_CLOSE_WRITE = 6;  // writable fd closed: "write session ended". May fire with
                               // no actual change; debounce trigger for expensive
                               // downstream work (hashing, thumbnails). Not emitted by
                               // long-lived writers until they close; mmap blind spot applies.
}

enum Origin {
  ORIGIN_UNSPECIFIED = 0;
  ORIGIN_FANOTIFY = 1;
  ORIGIN_SCAN = 2;               // reserved: server-initiated scrub (future)
}

message FileEvent {
  uint64 seq = 1;
  google.protobuf.Timestamp time = 2;
  EventKind kind = 3;
  Origin origin = 4;
  string path = 5;
  string old_path = 6;           // EVENT_KIND_MOVE only
  StatInfo stat = 7;             // best effort; absent for DELETE
  bool is_dir = 8;               // from FAN_ONDIR; subtree-prune hint for DELETE/MOVE
}

enum GapKind {
  GAP_KIND_UNSPECIFIED = 0;
  GAP_KIND_STREAM_START = 1;     // daemon (re)started: anything before is unknown
  GAP_KIND_OVERFLOW = 2;         // FAN_Q_OVERFLOW: kernel dropped events
  GAP_KIND_RING_EVICTED = 3;     // from_seq older than ring retention
  GAP_KIND_SUBSCRIBER_LAGGED = 4;// this subscriber was too slow; events dropped
}

message GapMarker {
  uint64 seq = 1;
  google.protobuf.Timestamp time = 2;
  GapKind kind = 3;
}

message ScanRequest {
  string root = 1;               // must be under a configured watch root
  repeated string include = 2;
  repeated string exclude = 3;
  double max_ops_per_sec = 4;    // requester pace; 0 = server default;
                                 // always additionally capped by global budget
  bytes resume_cursor = 5;       // opaque (dir path + d_off cookie)
}

message ScanResponse {
  oneof item {
    ObservationBatch batch = 1;  // batched to amortize stream overhead
    ScanCursor cursor = 2;       // periodic checkpoint for resume
    ScanDone done = 3;
  }
}

message Observation {            // idempotent: "path exists with these attrs now"
  string path = 1;
  StatInfo stat = 2;
}
message ObservationBatch { repeated Observation observations = 1; }
message ScanCursor { bytes cursor = 1; }
message ScanDone { uint64 dirs_visited = 1; uint64 entries_observed = 2; }

message StatInfo {
  uint64 size = 1;
  uint32 mode = 2;               // type bits + perms (unix)
  google.protobuf.Timestamp mtime = 3;
  google.protobuf.Timestamp ctime = 4;
  uint64 ino = 5;
  uint64 dev = 6;
  uint32 nlink = 7;
  uint32 uid = 8;
  uint32 gid = 9;
}

message StatusRequest {}
message StatusResponse {
  string version = 1;
  repeated WatchRootStatus roots = 2;
  uint64 ring_head_seq = 3;
  uint64 ring_tail_seq = 4;
  uint32 subscribers = 5;
  uint32 active_scans = 6;
}
message WatchRootStatus {
  string root = 1;
  string fs_type = 2;            // ext4 / xfs / zfs ...
  string fsid = 3;
  bool marked = 4;
  string error = 5;
}
```

Notes:

- Deletion semantics for `Scan`: observations only assert existence. Downstream
  detects deletion by "entry I have under scanned root not observed by a
  completed scan". `ScanDone` is the signal that the scope was fully covered.
- A scan that resumes via cursor may miss entries created behind the cursor's
  hash position — acceptable; fanotify (live) or the next scan covers them.

### 3.2 Go package API (`pkg/overwatch`)

Programmatic-caller-first per house rules; the CLI and gRPC server are thin
wrappers over this.

```go
type Watcher struct{ /* unexported */ }

func New(cfg Config) (*Watcher, error)

// Run owns the fanotify fd(s) and event pump. Blocks until ctx cancel.
func (w *Watcher) Run(ctx context.Context) error

type Subscription struct{ /* unexported */ }
// Events yields FileEvent | GapMarker values; resumes from opts.FromSeq.
func (w *Watcher) Subscribe(ctx context.Context, opts SubscribeOptions) (*Subscription, error)
func (s *Subscription) Events() iter.Seq2[Event, error]

// Scan walks root under the global budget at opts pace.
func (w *Watcher) Scan(ctx context.Context, opts ScanOptions) iter.Seq2[ScanItem, error]

func (w *Watcher) Status() Status
```

Internal domain types mirror the proto messages; conversion lives next to the
gRPC server, not in the domain packages.

### 3.3 CLI (`overwatch`, cobra; built with the `go-edit-cobra` skill)

`--config` is a root persistent flag (applies to every subcommand). Server-
and client-side commands are split into group parents:

```
overwatch [--config PATH] [--log[=fmt]] [--log-level[=lvl]] ...

overwatch server serve                       # gRPC daemon
overwatch watch [--root PATH]                # standalone: engine -> jsonl on stdout, no gRPC
overwatch walk ROOT [--no-fanotify] [--rate N] [--resume CURSOR]
                                             # standalone one-shot: scan -> jsonl, exits on completion
overwatch client events [--from-seq N] [--include G]      # Subscribe -> jsonl
overwatch client scan ROOT [--rate N] [--resume CURSOR]   # Scan -> jsonl
overwatch client status                                   # Status -> json
overwatch version                            # mandatory (skill); also --version alias
overwatch config                             # mandatory (skill); prints resolved config
```

`overwatch walk` semantics: by default it holds fanotify marks on ROOT's
filesystem **for the duration of the walk** (mark first, then scan — the
standard order that closes the "file changed mid-walk" race), interleaving
live `FileEvent`s with `Observation`s on stdout; it exits after `ScanDone`,
draining fanotify events received up to that point. Requires privileges
(sudo, or `setcap cap_sys_admin+ep` on the binary as the no-sudo
alternative); environments that forbid it (SELinux etc.) get a clear error.
`--no-fanotify` degrades to a pure unprivileged scan — observations only,
racy against concurrent writes; consumers reconcile later against a running
daemon if they need the gap closed.

- `--socket` (explicit socket path) and `--instance` (resolves to
  `/run/overwatch/<instance>/<instance>.sock`; default `default`) are
  persistent flags on the `client` group parent, passed to child wrappers per
  the skill's persistent-flag rule. `--socket` wins when both are given.
- Command files follow the skill's canonical mapping:
  `commands/server.go` + `commands/server_serve.go`, `commands/client.go` +
  `commands/client_events.go` / `client_scan.go` / `client_status.go`,
  `commands/watch.go`, `commands/walk.go`, plus the always-present `root.go`,
  `version.go`, `config.go`.

jsonl output = protojson encoding of `SubscribeResponse` / `ScanResponse`
items, one object per line (single encoding shared between gRPC-JSON and jsonl
modes; no second schema to maintain). Presentation code lives in
`pkg/overwatch/cli/`, not under `./cmd`.

### 3.4 Config schema (JSON, skill-canonical layering)

`pkg/overwatch/config.go` holds `Config`/`DefaultConfig`/`fileConfig`/
`EnvLoader`/`LoadConfig` per the skill. Resolution:
`--config` → `$OVERWATCH_CONF` → `os.UserConfigDir()/overwatch/config.json`
(a daemon deployment passes `--config /etc/overwatch/config.json` explicitly).

```jsonc
{
  "instance": "default",  // names the runtime dir /run/overwatch/<instance>/
  "listen": {
    "unix": "",  // default: /run/overwatch/<instance>/<instance>.sock
    "tcp": ""    // optional, e.g. "127.0.0.1:7333"
  },
  "watch": [
    { "root": "/srv/data", "exclude": ["**/.git/**", "**/*.tmp"] },
    { "root": "/home/x/docs" }
  ],
  "events": ["create", "modify", "delete", "move", "attrib", "close_write"], // default: all
  "limits": {
    "syscalls_per_sec": 1000,         // global budget shared by ALL scan activity
    "max_concurrent_dir_scans": 8,    // global semaphore weight (default min(8, NumCPU))
    "default_scan_ops_per_sec": 200,  // per-request default when ScanRequest leaves it 0
    "ring_capacity": 65536,           // events held for from_seq resume
    "subscriber_buffer": 4096,        // per-subscriber; overflow -> SUBSCRIBER_LAGGED gap
    "dir_cache_max_entries_per_dir": 4096, // bigger dirs bypass the LRU cache
    "dir_cache_memory_bytes": 67108864     // 64 MiB
  }
}
```

Scalar limits are env-overridable (`OVERWATCH_SYSCALLS_PER_SEC`, …); the
`watch` list is file-only.

`syscalls_per_sec: 1000` rationale: a 5 M-file scan ≈ 5.5 M syscalls → ~1.5 h
per full pass; cold-cache, 1 000 random metadata reads/sec is ~1 % of modest
NVMe capability but would **saturate an HDD** (~100–200 IOPS) — the default
assumes local SSD; HDD/NFS operators should set ~100. Future refinement:
treat the value as a ceiling and back off on rising syscall latency
(ZFS-scrub-style adaptive pacing); not v0.

No persistent server state. The daemon may create its socket and pidfile at
runtime; nothing survives restart by design (`STREAM_START` gap marker tells
subscribers so).

## 4. Key mechanisms

### 4.1 fanotify engine (kernel ≥ 5.17)

- `fanotify_init(FAN_CLASS_NOTIF | FAN_REPORT_DFID_NAME | FAN_NONBLOCK, ...)`,
  one fd per unique fsid among configured roots (dedup via `statfs` fsid).
- `fanotify_mark(FAN_MARK_ADD | FAN_MARK_FILESYSTEM, mask, ...)` with mask:
  `FAN_CREATE|FAN_DELETE|FAN_MODIFY|FAN_CLOSE_WRITE|FAN_RENAME|FAN_ATTRIB|
  FAN_ONDIR|FAN_EVENT_ON_CHILD`. Kernel floor checked at startup (probe
  `FAN_RENAME` support; fail with a clear error below 5.17).
- Path resolution: dir file handle → `open_by_handle_at` → readlink
  `/proc/self/fd/N` → join with record name. Maintain a small in-memory
  fh→path cache; stale handles (dir already deleted) produce best-effort
  events with empty path + a counter in Status.
- `FAN_Q_OVERFLOW` → emit `GAP(OVERFLOW)`; do not attempt to localize loss.
- `FAN_CLOSE_WRITE` maps to its own `EVENT_KIND_CLOSE_WRITE` (not collapsed
  into MODIFY): it is the debounce signal downstreams use to trigger expensive
  derivation once a write session ends. `FAN_CLOSE_NOWRITE` is excluded from
  the mask (read-noise; opt-in config value later if read tracking is wanted).
- mmap-write blind spot: `FAN_CLOSE_WRITE` catches most cases; documented
  limitation otherwise (downstream heals via Scan).
- Raw syscall layer via `golang.org/x/sys/unix` in `internal/fanotify`
  (unstable surface → `internal/`), engine logic in `pkg/overwatch`.
- ZFS caveat: FID mode requires exportfs support — **VERIFIED working**
  (2026-06-12, e2e VM, kernel 6.8, OpenZFS via zfsutils 2.2): filesystem mark,
  all event kinds, FAN_RENAME pairing, and FID→path resolution all behave
  identically to ext4/XFS.
- **mount_fd must NOT be O_PATH**: `open_by_handle_at` rejects an O_PATH
  mount_fd with `EBADF` (verified on kernel 6.8 via probe; affected the
  resolver until fixed 2026-06-12). Open the mount point
  `O_RDONLY|O_DIRECTORY` instead.

### 4.2 Ring buffer + broadcaster

- Single writer (engine), fixed capacity, `seq` strictly increasing.
- Subscriber resume: `from_seq` within retention → replay then tail; older →
  `GAP(RING_EVICTED)` then tail.
- Per-subscriber bounded buffer; on overflow drop events and inject
  `GAP(SUBSCRIBER_LAGGED)` — slow consumers harm only themselves.

### 4.3 Scan engine

- **Per-request state**: DFS stack of pending dirs, include/exclude matcher,
  `rate.Limiter` at requested pace, gRPC stream. Cancellation = ctx.
- **Global budget**: every syscall (getdents batch, lstat, open) acquires the
  global `rate.Limiter`; every in-flight directory scan holds the global
  `semaphore.Weighted`. Concurrency inside one request: `errgroup` +
  `SetLimit`.
- **Enumeration**: raw `unix.Getdents` on an `O_RDONLY|O_DIRECTORY` fd with a
  modest buffer (~1 MiB), native kernel order, never collect-and-sort. `d_off`
  of the last consumed entry forms the resume cursor `(dir, cookie)` — stable
  across reopens on ext4/XFS/ZFS (NFS-grade cookie stability). Explicit
  per-entry `lstat` (not `Readdir`'s implicit ones) so every syscall passes
  the limiter.
- **Recursion order**: collect subdirectory names only, sort, then descend —
  cross-request alignment where it is cheap; file entries stream unsorted.
- **Dedup**: `singleflight` keyed by dir path collapses simultaneous scans of
  the same directory; LRU cache stores results for dirs ≤
  `dir_cache_max_entries_per_dir`, invalidated by fanotify events touching
  that directory (live event stream doubles as cache invalidation — entries
  are provably fresh while the daemon runs).
- Cursor checkpoints emitted periodically on the stream so a disconnected
  client can resume a multi-hour walk.

### 4.4 Reconciler backends (future, design hook only)

Behind one interface with capability detection per root (statfs → fs type):

| Backend | FS | Status |
|---|---|---|
| Generic walk (above) | any | M3 |
| `zfs diff` against checkpoint snapshots (stateless: baseline lives in the snapshot; needs snapshot lifecycle mgmt) | ZFS | later, after spike |
| bulkstat sweep (`XFS_IOC_BULKSTAT`; needs inode-keyed index → pairs with optional SQLite digest work) | XFS | later |
| Per-directory digest index (modernc SQLite, ~30–50 MB @ 5 M files) to suppress no-change observations | any | only if measured need |

The proto already accommodates these (`Origin`, gap markers, `Scan`): adding
them later is non-breaking.

## 5. Repository layout

```
cmd/overwatch/main.go          # signal wiring only (cmdsignals), per skill
cmd/overwatch/commands/        # root.go, version.go, config.go, watch.go,
                               #   walk.go, server.go, server_serve.go,
                               #   client.go, client_events.go,
                               #   client_scan.go, client_status.go
cmd/internal/cmdsignals/       # skill helper, copied as-is
internal/loggerfactory/        # skill helper, copied as-is
internal/versioninfo/          # skill helper, copied as-is
internal/cmd/release/          # skill helper (release tool), copied as-is
internal/fanotify/             # raw fanotify wrapper over x/sys/unix
pkg/api/                       # buf module, mirrors cmdman/pkg/api
  buf.yaml
  buf.gen.yaml                 # protoc-gen-go + protoc-gen-go-grpc,
  schema/proto/overwatch/v1/overwatch.proto   # managed go_package_prefix =
  gen/proto/go/overwatch/v1/   #   github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go
pkg/overwatch/                 # core service: Watcher, ring, broadcaster,
                               #   filter, grpc server glue
pkg/overwatch/version.go       # const Version (skill release contract)
pkg/overwatch/config.go        # Config/DefaultConfig/fileConfig/EnvLoader/LoadConfig
pkg/overwatch/scan/            # scan engine (walker, budget, cache)
pkg/overwatch/cli/             # jsonl writers, presentation
e2e/overwatch/                 # privileged end-to-end tests (like cmdman/e2e)
e2e/vm/                        # KVM test-fixture VM (vm.sh up/provision/ssh/down):
                               #   Ubuntu cloud image + real ext4/XFS/ZFS mounts
                               #   for privileged verification; see its README
doc/plan/00-initial/PLAN.md    # this file
```

## 6. Milestones

- **M0 — spikes (throwaway code, answers locked into this doc)**
  1. Minimal fanotify FID-mode program; verify event delivery + name reporting
     on ext4, XFS (loopback images), and ZFS (file-backed pool). Verify
     `FAN_RENAME` detection logic.
  2. `getdents64` `d_off` cursor: enumerate a 300 k-entry dir chunked, kill and
     resume from cookie, confirm exactly-once for untouched entries on all
     three filesystems.
- **M1 — skeleton**: cobra scaffold per `go-edit-cobra` skill (root +
  `version`/`config` + `server`/`client` groups, helpers copied in), proto +
  buf generation, `pkg/overwatch/config.go`, `Watcher` skeleton,
  `server serve` bringing up a unix-socket gRPC server with `Status`.
- **M2 — live events**: fanotify engine, path resolution, filter, ring,
  broadcaster, `Subscribe`, `overwatch watch` (standalone jsonl) and
  `overwatch client events`.
- **M3 — scan**: scan engine with global budget + singleflight + LRU +
  cursors, `Scan` RPC, `overwatch client scan`, `overwatch walk`
  (one-shot scan + temporary fanotify marks, `--no-fanotify` degraded mode).
- **M4 — hardening**: overflow/lag gap paths, slow-subscriber isolation,
  e2e suite, README + operational docs (capabilities, socket sharing into
  containers, systemd unit example).
- **Later**: ZFS diff backend, XFS bulkstat backend, per-dir digest index,
  metrics endpoint.

## 7. Verification

- **Unit**: filter/glob matching; ring resume + eviction semantics;
  broadcaster lag-drop; cursor encode/decode; config validation. Walker logic
  tested against `testing/fstest`-style fakes plus real tmpdirs.
- **E2E (privileged; skipped unless root/CAP_SYS_ADMIN, env-gated like
  `OVERWATCH_E2E=1`)** in `e2e/overwatch/`:
  - Loopback ext4 + XFS images, file-backed ZFS pool when `zfs` available.
  - create/write/rename/delete/chmod files → assert event kinds, paths, seq
    monotonicity over `Subscribe`.
  - Restart daemon mid-stream → assert `STREAM_START` gap; resume with stale
    `from_seq` → `RING_EVICTED`.
  - Overflow: tiny event queue (or event storm) → assert `OVERFLOW` gap.
  - Scan: synthetic tree (incl. one 100 k+-entry dir), assert complete
    coverage vs ground truth, resume-from-cursor correctness, two concurrent
    scans observing global rate ceiling (wall-clock based assertion).
  - **Privileged environment**: the `e2e/vm` fixture (verified working
    2026-06-12) — a KVM guest (`vm.sh up && vm.sh provision`) booting the
    Ubuntu 24.04 cloud image from the read-only image store
    `~/blobs/os-image/`, with loopback ext4 + XFS and a file-backed ZFS pool
    at `/mnt/{ext4,xfs,zfs}`. Guest kernel 6.8 ≥ the 5.17 floor. Use it for
    everything the sandbox blocks (CAP_SYS_ADMIN fanotify marks, mkfs/mount,
    ZFS). WSL2 (kernel 6.6) also works for ext4/XFS if running directly on
    the host.
- **CLI smoke**: `watch`/`events`/`scan` jsonl output parses line-by-line and
  round-trips through protojson.

## 8. Review resolutions

All open questions were resolved in review (2026-06-11):

1. TCP listen **stays** as an optional config key in v0.
2. Kernel floor raised to **5.17**; unpaired `MOVED_FROM`/`MOVED_TO` fallback
   removed from the proto and engine.
3. `ATTRIB` events **on by default**; opt out via `events` config or
   subscription filters.
4. `overwatch walk` added in v0: one-shot scan with **fanotify marks held for
   the walk's duration by default** (run via sudo / file caps);
   `--no-fanotify` for unprivileged scan-only mode.
5. `FAN_CLOSE_WRITE` split into its own `EVENT_KIND_CLOSE_WRITE` (not
   collapsed into MODIFY) — the "write session ended" debounce signal for
   downstreams doing expensive derivation. `FAN_CLOSE_NOWRITE` stays out of
   the default mask.

Decisions added during implementation (2026-06-11):

6. **Glob library/semantics**: `github.com/bmatcuk/doublestar/v4`; include/
   exclude patterns match the path **relative to the watch root** (e.g.
   `.git/**`, `**/*.tmp`), both in config and in Subscribe/Scan requests.
7. **`FileEvent.is_dir`** added (field 8), set from the fanotify event mask
   (`FAN_ONDIR`): DELETE/MOVE carry no StatInfo, and downstreams need to know
   whether to prune a subtree or drop a single record.
8. **gRPC server reflection**: registered unconditionally — the unix socket is
   already permission-gated; reflection only exposes the (public) schema.

Decisions added during M2 implementation (2026-06-12):

9. **Exclude-glob semantics follow doublestar natively** (user-confirmed):
   `dir/**` matches `dir` itself as well as its contents (verified against
   doublestar v4.10), so `exclude: [".git/**"]` also suppresses events for the
   `.git` directory entry itself. No custom contents-only refinement.
10. **Scan composes at the server layer, not on Watcher** (user-confirmed,
    2026-06-12): `pkg/overwatch/scan` imports `pkg/overwatch` (Filter,
    StatInfo, LimitsConfig), so `Watcher` cannot hold a `scan.Engine` — the
    §3.2 `Watcher.Scan` method is **amended away**. Instead: `Watcher` exposes
    a consumer-side `DirInvalidator` interface (`SetDirInvalidator`); the
    fanotify pump calls `Invalidate(dir)` on directory-touching events; the
    composition layer (`serve` / `walk` commands) constructs `scan.New(
    cfg.Limits)` next to the Watcher and ties them; the gRPC `Scan` handler
    consumes the engine directly and reports `active_scans` from it.

Decisions added during M4 (2026-06-12):

11. **`client events --exclude` added** (user-confirmed): the §3.3 CLI sketch
    listed only `--include`, but the Subscribe proto carries both; the flag is
    wired for parity (same doublestar root-relative semantics as everywhere
    else).

## 9. Implementation state

Updated as milestones land, so work can resume from this file alone.

### M0 spike results (2026-06-11, podman container on WSL2 kernel 6.6)

- **getdents/d_off (spike/getdents, run on btrfs): PASS.**
  - 300 k-entry dir: full enumeration 96 ms (~3.1 M entries/sec), 1 MiB
    getdents buffer (RSS delta in the spike is verification bookkeeping, not
    enumeration cost).
  - Close-fd → reopen → `lseek(cookie)` resume: union exactly equals the file
    set — 0 duplicates, 0 missing.
  - Mutation while paused (1 000 deleted + 1 000 created): all 168 930
    untouched entries seen exactly once; 0 stale deleted entries; new files
    happened to all appear (POSIX allows either way — do not rely on it).
  - btrfs d_off values are small sequential ints; final entry reports
    0x7fffffff. Treat cookies as fully opaque.
  - ext4 / XFS / ZFS cookie verification **pending real-host run** (container
    has no mkfs/zfs).
- **fanotify FID mode (spike/fanotify): BLOCKED in this container, design
  unrefuted.** `fanotify_init(FAN_CLASS_NOTIF|FAN_REPORT_DFID_NAME)` succeeds;
  `fanotify_mark(FAN_MARK_FILESYSTEM)` fails `EPERM` (CapEff lacks
  CAP_SYS_ADMIN over the mount ns). Event-kind verification (incl. FAN_RENAME
  pairing and name resolution) **must be re-run on a real host** —
  `go run ./spike/fanotify` is kept runnable for that purpose.

### M0 spike results — real-fs matrix (2026-06-12, e2e VM, kernel 6.8.0-117-generic)

- **fanotify FID mode (spike/fanotify): PASS on ext4, XFS, and ZFS.**
  - `fanotify_init(FAN_CLASS_NOTIF|FAN_REPORT_DFID_NAME)` +
    `fanotify_mark(FAN_MARK_FILESYSTEM)` succeed on all three (ZFS included —
    resolves the §4.1 exportfs question).
  - All masked kinds delivered on all three: CREATE, MODIFY, CLOSE_WRITE,
    ATTRIB, RENAME, DELETE, with ONDIR variants. FAN_RENAME always arrives as
    paired OLD_DFID_NAME/NEW_DFID_NAME records with correct entry names.
  - Full dir-handle→path resolution works (0 resolve errors across the matrix)
    **after fixing the mount-fd bug**: an O_PATH mount fd makes
    `open_by_handle_at` fail `EBADF` on every event (kernel 6.8). Both the
    spike and `internal/fanotify/resolver.go` were fixed to open the mount
    point `O_RDONLY|O_DIRECTORY`. This bug would have shipped silently —
    container spikes could not catch it (mark was EPERM-blocked there).
  - Cross-fs nuance: event-bit coalescing differs — ext4 delivered
    `CREATE|MODIFY` as one event with `CLOSE_WRITE` separate; XFS/ZFS
    delivered `CREATE` then `MODIFY|CLOSE_WRITE`. Engines must treat each set
    bit independently (the pump's maskKindTable already does).
  - Driver gotcha (encoded in spike/fanotify/drive.sh): stop the spike with
    SIGTERM, not SIGINT — bash runs async children with SIGINT ignored, and Go
    inherits that disposition unless the program installs a handler.
- **getdents/d_off (spike/getdents): PASS on ext4, XFS, and ZFS** (300 k-entry
  dir per fs, loopback ext4/XFS + file-backed ZFS pool).
  - Close-fd → reopen → `lseek(cookie)` resume: 0 duplicates, 0 missing on all
    three; mutation-while-paused: untouched entries exactly-once on all three.
  - Throughput 1.3–1.7 M entries/sec (1 MiB getdents buffer, VM).
  - Cookie shapes differ wildly per fs — ext4: 64-bit hash-like values
    (terminator `0x7fffffffffffffff`); XFS: small sequential ints; ZFS:
    mid-range clustered ints; btrfs (earlier run): small sequential ints with
    `0x7fffffff` terminator. Confirms cookies must be treated as fully opaque
    `(dir, cookie)` pairs — never compared, ordered, or persisted across
    directories.

### VM verification environment (2026-06-12)

The sandbox now passes through `/dev/kvm`; a KVM-based verification VM is
established and confirmed working, unblocking the pending M0 re-runs and the
future privileged e2e suite. Facts:

- **Fixture**: `e2e/vm/vm.sh` (`up` / `provision` / `ssh` / `scp` / `down` /
  `destroy`) + `e2e/vm/guest-fs-setup.sh`. Runtime artifacts (qcow2 overlay,
  ssh key, rendered seed, logs) live in gitignored `e2e/vm/run/`.
- **Images**: `~/blobs/os-image/` is the read-only image store (user-managed;
  the sandbox cannot write it). Base: `ubuntu-24.04-server-cloudimg-amd64.img`
  (cloud image — pre-installed qcow2 + cloud-init; boots to ssh in ~40 s, no
  installer). The VM disk is a qcow2 **overlay** backed by the read-only base;
  `destroy` + `up` = pristine guest. sha256 verified against upstream
  `SHA256SUMS`.
- **Confirmed working**: KVM acceleration; boot + cloud-init (NoCloud over
  HTTP); ssh; apt; `provision` mounted loopback **ext4** (`/dev/loop0`),
  loopback **XFS** (`/dev/loop1`), and a file-backed **ZFS** pool
  (`spikepool/data`) at `/mnt/{ext4,xfs,zfs}`. Guest: Ubuntu 24.04, kernel
  **6.8.0-117-generic**. ZFS kernel module comes from
  `linux-modules-extra-$(uname -r)` (cloud image does not ship it).
- **Sandbox quirks encoded in the fixture** (do not rediscover these):
  qemu vvfat delivered all-NUL seed file contents → seed is served over HTTP
  (`10.0.2.2`, SMBIOS `ds=nocloud;s=…`); slirp UDP DNS forwarding is broken →
  `vm.sh up` pins host-resolved `/etc/hosts` entries for the apt mirrors
  (guest TCP egress works); without an explicit `bootindex` SeaBIOS can pick
  the wrong disk and spin in a reboot loop.
- **Still pending** (now one command away): fanotify event-kind matrix +
  `FAN_RENAME` pairing and getdents `d_off` cookie resume on ext4/XFS/ZFS —
  build the spikes (`spike/getdents` honors `SPIKE_SCRATCH=/mnt/<fs>/…`;
  `spike/fanotify/drive.sh` scripts the event sequence), `vm.sh scp` them in,
  run on each mount. The ZFS FID/exportfs question (§4.1) resolves with the
  fanotify run.

### M2 implementation notes (2026-06-12)

Deviations / decisions of record made during M2, kept so the code and plan
stay reconcilable:

- **Domain→proto conversion lives in `pkg/overwatch/cli`** (exported) and is
  reused by `pkg/overwatch/grpcserver` — §3.1's "conversion lives next to the
  gRPC server" is satisfied by reuse rather than duplication; no import cycle.
- **`Watcher.Publish` exists** (publish.go) as a programmatic event-injection
  escape hatch (testing harnesses, replay-on-start). Single-writer contract
  applies; not part of the §3.2 surface proper.
- **Lag markers are guaranteed**: the broadcaster reserves one channel slot
  per subscriber beyond the item watermark, so `GAP(SUBSCRIBER_LAGGED)` can
  always be enqueued at the lag transition (the naive design could silently
  drop the marker when the buffer was full — caught by tests).
- **`WatchRoot.Exclude` uses `json:"exclude,omitzero"`** — intentional;
  valid since Go 1.24 (module targets 1.26).
- Stale-handle resolutions are counted (`Resolver` atomic counter) and
  surfaced via `Status.StaleResolveCount` per §4.1.

### M4 implementation notes (2026-06-12)

- **E2E suite** (`e2e/overwatch/`, gated `OVERWATCH_E2E=1` + root;
  parameterised by `OVERWATCH_E2E_ROOTS`, default `/mnt/{ext4,xfs,zfs}`):
  `live_events_test.go` (event-kind matrix incl. exact MOVE pairing, per-path
  ATTRIB/CLOSE_WRITE, IsDir create/delete), `gaps_test.go` (restart →
  STREAM_START, RING_EVICTED via tiny ring + `Publish`, SUBSCRIBER_LAGGED via
  unconsumed subscriber + post-lag second batch, OVERFLOW), `scan_test.go`
  (coverage vs ground truth incl. 100k-entry dir, cursor resume, shared global
  rate ceiling, invalid-cursor → ErrInvalidRequest), `cli_smoke_test.go`
  (protojson round-trip of `walk --no-fanotify` / `watch` output; needs
  `OVERWATCH_BINARY`). **Full suite PASS on ext4+XFS+ZFS** (e2e VM, kernel
  6.8, 2026-06-12). Run procedure documented in `e2e/vm/README.md` —
  binaries must be `CGO_ENABLED=0` static.
- **Scan cursor-resume bug found by the suite and fixed**: resume walked only
  the cursor directory — the pending DFS (sorted-after siblings along the
  spine, and the cursor dir's own subdirs) was never re-derived, silently
  dropping whole untouched subtrees (identical on all three filesystems).
  Fix in `pkg/overwatch/scan` (`buildResumeStack`): re-derive pending state
  from the cursor path per §4.3 — walk the spine from root, push sorted-after
  siblings per level; enumerate the cursor dir from offset 0 for its subdirs
  (descent happens only after full enumeration, so none were entered yet) and
  skip subdir collection during its cookie-offset rescan. Spine missing
  between passes → graceful restart from root. Unprivileged regression tests
  in `scan_resume_test.go` (flat, deep-spine, cursor-dir-with-subdirs).
- **FAN_Q_OVERFLOW made deterministically testable**: the kernel queue depth
  is read from `/proc/sys/fs/fanotify/max_queued_events` at `fanotify_init`
  time; the e2e test lowers it (parent-level `t.Cleanup` restores) so a
  ~20k-op burst reliably overflows. A plain storm does NOT overflow the
  default 16384-deep queue against the continuously-draining pump.
- **Subscriber-lag semantics confirmed**: a fully-lagged subscriber receives
  buffer + lag marker and nothing more from the dropped batch (by design —
  dropped events are gone); continued delivery is only observable with events
  published after the lag transition. The e2e test encodes this.
- **Scan root is not self-observed**: observations cover entries found within
  directories; the requested root itself is never emitted (it is not an entry
  of anything in scope). Downstreams should stat the root themselves if they
  need it.
- **Docs delivered**: root `README.md`, `doc/ops/systemd.md` +
  `overwatch.service` (root and non-root+AmbientCapabilities variants;
  ProtectHome caveat), `doc/ops/containers.md` (socket bind-mount, SELinux
  `:z`, TCP listener limits — CLI client is unix-socket-only).

### Milestone status

- [x] M0 — spikes **complete** (2026-06-12): getdents PASS on
      btrfs/ext4/XFS/ZFS; fanotify FID-mode PASS on ext4/XFS/ZFS incl. the
      ZFS exportfs question; found+fixed the O_PATH mount-fd resolver bug.
      See "M0 spike results" sections above.
- [x] M1 — skeleton: skill-conformant cobra scaffold (all commands + flags,
      run functions stubbed "not implemented yet"), helpers copied,
      `pkg/overwatch/{version,config}.go` with layering tests, `pkg/api` buf
      module generated (`buf lint` clean), deps wired; build/vet/lint/tests
      green.
- [x] M2 — live events **code-complete** (2026-06-12): fanotify engine pump
      (`Watcher` New/Run/Subscribe/Status, one listener+resolver per fsid,
      paired-rename translation, pre-ring filtering), ring + broadcaster
      (with guaranteed lag-marker delivery via a reserved channel slot),
      `pkg/overwatch/grpcserver` (Subscribe/Status on unix socket, reflection,
      graceful stop), `pkg/overwatch/cli` (domain↔proto conversion + protojson
      jsonl), CLI wiring (`server serve`, `watch`, `client events`,
      `client status`). All unit-tested (`-race`); privileged end-to-end
      behavior is verified in M4's VM e2e suite.
- [x] M3 — scan **code-complete** (2026-06-12): engine in `pkg/overwatch/scan`
      (getdents walker, global budget, singleflight, LRU dir cache, versioned
      cursors, `ActiveScans`) with unprivileged tests; pump→cache invalidation
      per decision 10 (`SetDirInvalidator`); Scan RPC (root validation →
      InvalidArgument via `scan.ErrInvalidRequest`, 128-observation batching,
      engine-sourced `active_scans` in Status); scan jsonl
      (`cli.ScanResponseWriter`); `client scan` and `walk` (both modes;
      interleaving runners live in `pkg/overwatch/cli/walk_runner.go`;
      `--resume` cursors are base64url-no-pad, matching protojson bytes
      encoding, with std-base64 fallback). Smoke-verified unprivileged
      (`walk --no-fanotify`). Real-fs behavior → M4 e2e.
- [x] M4 — hardening **complete** (2026-06-12): full e2e suite green on
      ext4+XFS+ZFS in the verification VM (live events, all four gap paths —
      OVERFLOW deterministic via queue-depth sysctl —, scan coverage/resume/
      rate-ceiling, CLI jsonl smoke); found and fixed the scan cursor-resume
      DFS-rederivation bug; README + doc/ops (systemd, containers) shipped;
      `client events --exclude` added (decision 11). See "M4 implementation
      notes" above.
- Next: "Later" items (§4.4 backends, metrics endpoint) remain out of scope.
