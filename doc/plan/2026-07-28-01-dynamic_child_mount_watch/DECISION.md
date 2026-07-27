# Decisions — dynamic child mount detection

## D1 — Mount-change detection: epoll on /proc/self/mountinfo

**Decided (planning).** Detect mount-table changes by holding
`/proc/self/mountinfo` open and epoll-waiting for `EPOLLPRI|EPOLLERR`, then
re-parsing and diffing.

- **Rationale:** works on every kernel the engine already requires (≥ 5.17 for
  `FAN_REPORT_DFID_NAME`/`FAN_RENAME`); event-driven, no polling interval; the
  parser (`parseNestedMounts`) already exists and is testable without `/proc`.
- **Rejected:** `listmount`/`statmount` (cleaner API but kernel ≥ 6.8 — would
  raise the floor or fork code paths); timer polling (latency/wakeup
  trade-off with no upside over epoll).

## D2 — Fixed roots remain the only trust boundary

**Decided (user, conversation 2026-07-28).** No dynamic registration of watch
roots; only filesystems mounted *under* an already-configured root are ever
auto-followed. Rationale: configured roots are the authorization boundary;
following children never widens it.

## D3 — Config knob: per-root `follow_child_mounts`, default true

**Decided (user, 2026-07-28).** `WatchRoot` gains `follow_child_mounts`
(JSON), default **true** — nested datasets are covered out of the box; opt
out per root.

- **Rationale:** auto-follow doesn't widen the trust boundary (children are
  inside the configured subtree); today's behavior is a silent coverage
  hole, not something to preserve.
- **Rejected:** default-false opt-in (leaves the TrueNAS default layout
  broken out of the box); a global toggle (less precise, no per-root
  opt-out).

## D4 — Coverage-change signal: new gap kinds with mount path

**Decided (user, 2026-07-28).** Add `GapMountAdded` / `GapMountRemoved` gap
kinds and a `Path` field on `GapMarker` carrying the child mount point,
plumbed through the gRPC layer.

- **Rationale:** subscribers (reconciler) need a stream-visible trigger to
  rescan a newly covered subtree; log/Status-only would leave stream
  consumers blind to coverage changes.
- **Rejected:** log + `Status()` only (invisible on stream); synthesizing
  create events for the child's contents (heavyweight, duplicates the scan
  subsystem's job — subscribers can request a scan themselves).

## D5 — Keep per-fsid listener for children

**Decided (user, 2026-07-28).** Each child filesystem gets its own
`fanotify.Listener` + `Resolver` + pump goroutine, same as configured roots.

- **Rationale:** minimal refactor, consistent with the existing per-fsid
  architecture, per-filesystem overflow isolation.
- **Rejected:** single shared listener marking many superblocks (fewer fds
  at 500+ dataset scale, but a bigger refactor and one kernel queue shared
  by all filesystems). Revisit if that scale becomes a target.

## D6 — Unmount pinning: reopen mount fd per resolve

**Decided (user, 2026-07-28).** `fanotify.Resolver` stops holding a
persistent mount-point fd; it stores the mount-point path and opens/closes
the fd inside each uncached resolve. `ENOENT`/`ESTALE` on the mount-point
open maps to `ErrStaleHandle`.

- **Rationale:** plain `umount` of a child dataset succeeds whenever no
  resolve is in flight — no operator workaround, no new kernel-API
  dependency.
- **Cost accepted:** two extra syscalls per resolver-cache miss; a transient
  `EBUSY` remains possible if `umount` races an in-flight resolve
  (documented as retry-once).
- **Rejected:** accept-and-document persistent pinning (breaks
  dataset unmount/destroy on TrueNAS while the daemon runs);
  `open_tree(OPEN_TREE_CLONE)` spike (unverified `open_by_handle_at`
  compatibility, added complexity).
