//go:build linux

package fanotify

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrKernelTooOld is returned by [ProbeSupport] when the kernel version is too
// old to support the required fanotify features (requires ≥ 5.17).
var ErrKernelTooOld = errors.New(
	"fanotify: kernel ≥ 5.17 required (FAN_REPORT_DFID_NAME + FAN_RENAME)",
)

// ErrPermission is returned by [ProbeSupport] when CAP_SYS_ADMIN is missing.
var ErrPermission = errors.New(
	"fanotify: CAP_SYS_ADMIN required (run as root or grant cap_sys_admin)",
)

// ErrFANRenameUnsupported is returned by [ProbeSupport] when fanotify_init
// succeeds but FAN_RENAME is rejected on fanotify_mark. This distinguishes a
// kernel that has FAN_REPORT_DFID_NAME (≥ 5.9) but lacks FAN_RENAME (< 5.17).
var ErrFANRenameUnsupported = errors.New(
	"fanotify: FAN_RENAME not supported by kernel (requires ≥ 5.17)",
)

// ProbeSupport verifies that the running kernel supports the fanotify features
// required by go-overwatch:
//
//   - fanotify_init with FAN_CLASS_NOTIF | FAN_REPORT_DFID_NAME
//   - fanotify_mark with FAN_MARK_FILESYSTEM and FAN_RENAME in the mask
//
// path must be an accessible directory on the filesystem to be monitored.
//
// Returned errors:
//   - [ErrPermission] (wrapping EPERM) — CAP_SYS_ADMIN missing.
//   - [ErrKernelTooOld] (wrapping ENOSYS/EINVAL on init) — kernel too old.
//   - [ErrFANRenameUnsupported] (wrapping EINVAL on mark) — init succeeded
//     but FAN_RENAME rejected; kernel is between 5.9 and 5.17.
//   - Other errors wrapped with context for unexpected failures.
func ProbeSupport(path string) error {
	initFlags := uint(unix.FAN_CLASS_NOTIF | unix.FAN_REPORT_DFID_NAME | unix.FAN_CLOEXEC)
	fd, err := unix.FanotifyInit(initFlags, uint(unix.O_RDONLY))
	if err != nil {
		return probeInitErr(err)
	}
	defer unix.Close(fd)

	mask := DefaultMask // includes FAN_RENAME
	markFlags := uint(unix.FAN_MARK_ADD | unix.FAN_MARK_FILESYSTEM)
	if err := unix.FanotifyMark(fd, markFlags, mask, unix.AT_FDCWD, path); err != nil {
		return probeMarkErr(err)
	}
	return nil
}

func probeInitErr(err error) error {
	switch {
	case errors.Is(err, syscall.EPERM):
		return fmt.Errorf("%w: %w", ErrPermission, err)
	case errors.Is(err, syscall.ENOSYS):
		return fmt.Errorf("%w: fanotify_init ENOSYS: %w", ErrKernelTooOld, err)
	case errors.Is(err, syscall.EINVAL):
		// EINVAL on init with FAN_REPORT_DFID_NAME means kernel < 5.9.
		return fmt.Errorf(
			"%w: fanotify_init EINVAL (FAN_REPORT_DFID_NAME unsupported): %w",
			ErrKernelTooOld,
			err,
		)
	default:
		return fmt.Errorf("fanotify: fanotify_init probe failed: %w", err)
	}
}

func probeMarkErr(err error) error {
	switch {
	case errors.Is(err, syscall.EPERM):
		return fmt.Errorf("%w: fanotify_mark EPERM: %w", ErrPermission, err)
	case errors.Is(err, syscall.EINVAL):
		// EINVAL on mark with FAN_RENAME means the kernel accepted init
		// (≥ 5.9) but does not support FAN_RENAME (< 5.17).
		return fmt.Errorf(
			"%w: fanotify_mark EINVAL (FAN_RENAME unsupported): %w",
			ErrFANRenameUnsupported,
			err,
		)
	default:
		return fmt.Errorf("fanotify: fanotify_mark probe failed: %w", err)
	}
}
