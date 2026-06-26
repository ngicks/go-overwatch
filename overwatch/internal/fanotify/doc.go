// Package fanotify provides a raw, policy-free wrapper around the Linux
// fanotify(7) subsystem via golang.org/x/sys/unix.
//
// It is intentionally thin: no filtering, no ring buffering, no sequence
// numbers. Those concerns belong in the engine layer (pkg/overwatch). The
// only transformations performed here are:
//
//   - fanotify_init / fanotify_mark syscall wrappers with sensible defaults.
//   - Parsing of variable-length fanotify info records (FID, DFID_NAME,
//     OLD_DFID_NAME, NEW_DFID_NAME) into the [Event] struct.
//   - Resolution of directory file handles to paths via open_by_handle_at +
//     /proc/self/fd readlink, with a small bounded cache.
//
// # Kernel requirements
//
// Requires Linux ≥ 5.17 (FAN_REPORT_DFID_NAME + FAN_RENAME).
// Requires CAP_SYS_ADMIN. Use [ProbeSupport] at startup to produce a clear
// error before any privileged operation is attempted.
//
// # Thread safety
//
// [Listener] is safe for concurrent use after construction. The [Resolver]
// is safe for concurrent use.
package fanotify
