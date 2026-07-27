# Dynamic child mount detection and watching

Automatically detect filesystems mounted under a configured watch root (e.g.
nested ZFS datasets on TrueNAS) and extend fanotify coverage to them — at
startup and dynamically as mounts appear/disappear — while keeping the set of
configured roots fixed as the security boundary.

## Goal / success criteria

- A file event inside a child mount under a watched root (e.g.
  `/mnt/tank/child` under root `/mnt/tank`) is delivered to subscribers, both
  when the child was mounted before daemon start and when it is mounted while
  the daemon is running.
- Configured roots remain the only trust boundary: nothing outside a
  configured root's subtree is ever watched. No dynamic *root* registration.
- Coverage changes (child mount added / removed) are observable by callers
  (log + `Status()`; stream-visible marker per open question 2).
- Unmounted children are torn down without leaking fds or goroutines.
- Existing behavior for roots without children is unchanged.

## Scope / non-goals

- **In scope:** engine (`overwatch/pkg/overwatch`) pump/registry changes,
  config knob, status surface, mount-table monitoring, tests, docs.
- **Non-goals:**
  - Dynamic registration of new *roots* at runtime (explicitly rejected for
    security reasons — the configured root set stays fixed).
  - Watching mounts *outside* configured roots.
  - Non-Linux support (feature is Linux-only, like the rest of the engine;
    `run_other.go` untouched).
  - Reconciler-side handling of the new markers (follow-up work).

## Context (current behavior)

- Marks are `FAN_MARK_ADD | FAN_MARK_FILESYSTEM`
  (`overwatch/internal/fanotify/listener.go:71` — `Listener.MarkFilesystem`).
  A filesystem mark covers one superblock; every ZFS dataset is its own
  superblock, so children are silently invisible to a parent mark.
- `Watcher.Run` (`overwatch/pkg/overwatch/pump_linux.go:64`):
  1. probe → 2. `buildFsStates` (statfs each configured root, dedup by fsid,
  one `fanotify.Listener` + `fanotify.Resolver` per unique fsid) → 3. mark →
  3c. **startup-only warning** listing child mounts via `nestedMountsUnder`
  (`pump_linux.go:316`, parses `/proc/self/mountinfo`) → 4. `GapStreamStart`
  → 5. one `pumpFsid` goroutine per fsid in an `errgroup`.
- `fsState` (`pump_linux.go:169`) is the per-fsid unit: fsid, mountRoot,
  fsType, listener, resolver, marked.
- Status: `Watcher.rootStatusStore` is `atomic.Pointer[[]WatchRootStatus]`
  written once after setup (`watcher.go:57`; the comment already anticipates
  dynamic updates).
- Filters (`watcher.go:39`) are per configured root and anchored at the root
  path. Child-mount paths are under the root prefix, so resolved events from
  children pass `matchesAnyFilter` and inherit the root's `Exclude` globs with
  **no filter changes needed**.
- `fanotify.NewResolver(mountPoint)` (`overwatch/internal/fanotify/resolver.go:48`)
  holds an open `O_RDONLY|O_DIRECTORY` fd on the mount point for
  `open_by_handle_at` (O_PATH is rejected by the kernel — see resolver doc
  comment). This fd **pins the mount**: see risk R1.
- `GapMarker` is `{Seq, Time, Kind}` (`overwatch/pkg/overwatch/event.go:137`);
  kinds today: `GapStreamStart`, `GapOverflow`, `GapRingEvicted`,
  `GapSubscriberLagged`.

## Approach

Keep the per-fsid pump architecture and make the set of `fsState`s dynamic.

1. **Config knob (decided — D3).** Add `FollowChildMounts` to `WatchRoot`
   (`overwatch/pkg/overwatch/config.go:16`), JSON `follow_child_mounts`,
   **default true**. Because the zero value must mean "true", model it as a
   `*bool` in the file layer or use an inverted field internally — pick
   whichever matches the existing pointer-overlay convention in `fileConfig`.
   `fileConfig.Watch` already decodes `[]WatchRoot` directly, so the field
   plumbs through file config for free; no env var (per-root settings don't
   map to the flat env scheme).

2. **fsRegistry.** Extract the fsid-dedup + `fsState` construction from
   `buildFsStates` into a small mutex-guarded registry owned by the pump:
   `add(root string) (*fsState, error)` (statfs → dedup → `fanotify.New` +
   `NewResolver` → `MarkFilesystem`) and `remove(fsid)` (close listener +
   resolver). The registry also rebuilds and atomically stores the status
   slice on every change (writers serialized by its mutex; readers keep the
   lock-free `rootStatusStore.Load()` path).

3. **Mount monitor.** New Linux-only file (e.g.
   `overwatch/pkg/overwatch/mountwatch_linux.go`): holds `/proc/self/mountinfo`
   open and epoll-waits for `EPOLLPRI|EPOLLERR` (the kernel's
   mount-table-changed signal; works on all supported kernels ≥ 5.17 —
   chosen over `listmount`/`statmount`, which need ≥ 6.8; see DECISION.md
   D1). On wake (debounced ~100ms to coalesce mount storms): re-run
   `parseNestedMounts` for each followed root, diff the union of child mount
   points against the registry's current dynamic set, and emit add/remove
   deltas. Reuses the existing `parseNestedMounts` / `unescapeMountField`
   (`pump_linux.go:328`), which stay testable without `/proc`.

4. **Wire into Run.**
   - Step 3c changes from *warn* to *act* for roots with following enabled:
     each pre-existing child mount is added through the registry before
     `GapStreamStart` is published (children present at startup are covered
     from the first event, no gap semantics needed). Roots with following
     disabled keep the current warning.
   - A mount-monitor goroutine joins the errgroup. On an add delta it calls
     `registry.add`, spawns a new `pumpFsid` goroutine via `eg.Go`, logs, and
     publishes the coverage marker (decided — D4: `GapMountAdded` /
     `GapMountRemoved` gap kinds carrying the mount path). On a remove delta it
     tears down via `registry.remove` (closing the listener makes that
     `pumpFsid` return; a closed-fd error during teardown must be treated as
     clean shutdown, not a fatal pump error — small change in `pumpFsid`'s
     error handling).
   - errgroup note: `eg.Go` after `eg.Wait()` has begun is safe here because
     the monitor goroutine itself keeps the group counter ≥ 1 for the whole
     run; the new goroutine is registered before the monitor returns.
   - Failure to add a child (statfs/fanotify/mark error) is logged and
     recorded in status; it must NOT kill the daemon (mirrors the per-root
     best-effort policy in `buildFsStates`). Retry on the next mountinfo
     delta only.

5. **Coverage markers (decided — D4).** New gap kinds `GapMountAdded` and
   `GapMountRemoved` (`overwatch/pkg/overwatch/event.go:66`), plus a new
   optional `Path string` field on `GapMarker` carrying the child mount
   point. Plumbed through `GapKind.String`, JSON/proto translation, and the
   gRPC layer; the reconciler must tolerate (skip) unknown gap kinds — verify
   and add a test. Subscribers use `GapMountAdded` as a rescan trigger for
   the newly covered subtree.

6. **Status surface.** Child mounts appear as additional entries so operators
   can see live coverage — shape decided during implementation step 6 (either
   a `Parent` field on `WatchRootStatus` or a nested list).

7. **Unmount unpinning (decided — D6, risk R1).** Rework
   `fanotify.Resolver` (`overwatch/internal/fanotify/resolver.go:39`) to stop
   holding a persistent mount fd: store the mount-point path, and in
   `resolveUncached` open the mount fd `O_RDONLY|O_DIRECTORY|O_CLOEXEC`, call
   `open_by_handle_at`, and close it again. The handle→path cache means the
   open only happens on cache miss, keeping hot-path cost bounded. An
   `ENOENT`/`ESTALE` on the mount-point open maps to `ErrStaleHandle`
   (mount vanished — the pump already tolerates that). Residual: the mount is
   still pinned for the microseconds a resolve is in flight, so a concurrent
   `umount` can still see a transient `EBUSY`; document as retry-once
   behavior for operators. This change applies uniformly to root and child
   filesystems (one Resolver implementation).

### Rejected alternatives

- **Dynamic root registration via API** — rejected by the user for security
  reasons; the config'd root set is the authorization boundary.
- **Polling mountinfo on a timer** — inferior to epoll notification (latency
  vs. wasted wakeups); epoll on mountinfo is well-supported.
- **`FAN_MARK_MOUNT` with recursive semantics** — does not exist; mount marks
  are also per-mount, not per-subtree, and don't support `FAN_RENAME`
  reporting needed here.

## Implementation steps

Each step compiles and passes tests independently.

1. **Resolver rework (D6):** per-resolve mount fd open in
   `fanotify.Resolver` (`resolver.go`); `ENOENT` on mount-point open →
   `ErrStaleHandle`. Update `resolver_test.go`. Independent of everything
   else — do first so the rest builds on the unpinned resolver.
2. **Config (D3):** add `follow_child_mounts` (default true) to `WatchRoot`
   (config.go), document in `overwatch/README.md` config section; extend
   `config_test.go` for file-layer round-trip incl. explicit-false.
3. **Registry extraction:** introduce `fsRegistry` in `pump_linux.go` (or a
   new `fsregistry_linux.go`); refactor `buildFsStates` + Run step 3 to use
   it with no behavior change. Existing pump tests stay green.
4. **Startup child adoption:** replace Run step 3c warning with
   registry-based adds for follow-enabled roots (warning retained for
   disabled ones). Unit-test the desired-children computation
   (parse-based, injectable reader — extend `pump_linux_test.go` /
   `translate_pump_linux_test.go` conventions).
5. **Mount monitor:** `mountwatch_linux.go` with epoll wait + debounce +
   diff; emits deltas on a channel. Unit tests for the diff logic; an
   `_extra_linux_test.go` test doing a real tmpfs mount/unmount under a
   temp root (skips without root, runs in the e2e VM like the existing
   `pump_extra_linux_test.go` suite).
6. **Gap kinds (D4):** `GapMountAdded`/`GapMountRemoved` + `GapMarker.Path`
   in `event.go`; proto enum + translate through the gRPC layer; reconciler
   ignores unknown gap kinds gracefully (verify + test).
7. **Runtime add/remove wiring in Run:** monitor goroutine, `registry.add`
   → `eg.Go(pumpFsid)` → publish `GapMountAdded`; remove → teardown →
   `GapMountRemoved`; pump treats closed-fd during teardown as clean exit.
8. **Status:** dynamic child entries + registry-owned atomic republish;
   update `Status` docs and `client`/CLI display if it renders roots.
9. **e2e:** scenario in `overwatch/e2e/overwatch/` — start daemon with a
   root, mount tmpfs child, write file inside child, assert event arrives;
   unmount, assert `GapMountRemoved` + status. Follows `live_events_test.go`
   patterns. Include a plain-`umount`-succeeds check (D6 acceptance).
10. **Docs:** `overwatch/README.md` (feature + TrueNAS/ZFS example +
    transient-EBUSY caveat), top-level `README.md` mention.

## Testing / verification

- Unit: mountinfo diffing, registry add/remove/dedup (incl. bind-mount same
  fsid), status rebuild, debounce.
- Privileged (`_extra_linux_test.go`, e2e VM): real tmpfs/bind mounts —
  startup adoption, runtime add, runtime remove, event delivery inside child,
  unmount-while-events-flowing race.
- Regression: full existing suite; roots without children behave identically.
- Manual: TrueNAS-shaped layout (nested ZFS datasets) if available.

## Risks

- **R1 — mount pinning by resolver fd (mitigated by D6).** A persistently
  held directory fd on a mount point makes plain `umount(2)` fail `EBUSY`;
  on TrueNAS, dataset unmount/destroy would start failing once overwatch
  watches the child. Fanotify superblock marks themselves do not block
  unmount. Mitigation: per-resolve open/close (approach step 7). Residual: a
  resolve in flight during `umount` can still cause a transient `EBUSY`;
  also slightly higher syscall cost on resolver-cache misses — measure in
  the e2e VM if event-storm benchmarks exist.
- **R2 — mount storms.** Boot-time ZFS imports mount hundreds of datasets in
  quick succession; the debounce + one-diff-per-wake design must coalesce
  (verify with the e2e mount-storm test; bound: one mountinfo parse per
  debounce window, not per mount).
- **R3 — fd/goroutine footprint.** Per-fsid listener (D5) means N children =
  N fanotify fds + N goroutines (resolver fds are no longer persistent after
  D6). Hundreds of datasets is plausible on TrueNAS; revisit with a shared
  listener if 500+ datasets becomes a target.
- **R4 — add/mark races.** A child can unmount between mountinfo parse and
  `MarkFilesystem`; treat every add failure as transient, re-diff on next
  delta.
- **R5 — overlapping roots.** Two configured roots where one contains the
  other (e.g. `/mnt/tank` and `/mnt/tank/a`): the child-set diff must not
  double-add or fight over the same fsid — fsid dedup in the registry already
  guarantees one fsState, but ownership for status attribution needs a rule
  (attribute to the first root in config order, matching current dedup
  behavior).

## Open questions

None — questions 1–4 resolved with the user on 2026-07-28; see DECISION.md
D3–D6.
