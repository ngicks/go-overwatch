//go:build linux

package scan

import (
	"fmt"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ---------------------------------------------------------------------------
// enumerateDir — raw getdents64 loop
// ---------------------------------------------------------------------------

// getdentsBufSize is the buffer passed to unix.Getdents. 1 MiB per the spec.
const getdentsBufSize = 1 << 20

// enumerateDir opens dir, optionally seeks to cookie, and reads all dirents,
// returning stat'd entries. It rate-limits every syscall through w's limiters.
func (w *walker) enumerateDir(dir string, cookie int64) ([]cachedEntry, error) {
	// Rate-limit the open syscall.
	if err := w.waitLimiters(); err != nil {
		return nil, err
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("scan: open %s: %w", dir, err)
	}
	defer unix.Close(fd)

	// Seek to cookie if resuming.
	if cookie != 0 {
		if err := w.waitLimiters(); err != nil {
			return nil, err
		}
		if _, err := unix.Seek(fd, cookie, unix.SEEK_SET); err != nil {
			return nil, fmt.Errorf("scan: seek %s to %d: %w", dir, cookie, err)
		}
	}

	buf := make([]byte, getdentsBufSize)
	var entries []cachedEntry

	for {
		// Rate-limit the getdents syscall.
		if err := w.waitLimiters(); err != nil {
			return nil, err
		}
		n, err := unix.Getdents(fd, buf)
		if err != nil {
			return nil, fmt.Errorf("scan: getdents %s: %w", dir, err)
		}
		if n == 0 {
			break
		}

		batch := parseDirents(buf[:n])
		for _, de := range batch {
			absPath := filepath.Join(dir, de.name)

			// Rate-limit lstat.
			if err := w.waitLimiters(); err != nil {
				return nil, err
			}
			var st unix.Stat_t
			if err := unix.Lstat(absPath, &st); err != nil {
				// Entry disappeared between getdents and lstat — skip it.
				continue
			}
			stat := statInfoFromUnix(&st)
			entries = append(entries, cachedEntry{
				obs:        Observation{Path: absPath, Stat: stat},
				lastCookie: de.doff,
			})
		}

		// ctx check between batches (avoids hot-spinning if ctx is cancelled
		// between two rate-limiter waits that happen to both be immediate).
		select {
		case <-w.ctx.Done():
			return nil, w.ctx.Err()
		default:
		}
	}

	return entries, nil
}

// ---------------------------------------------------------------------------
// Dirent parsing (mirrors spike/getdents/main.go)
// ---------------------------------------------------------------------------

// dirent holds the fields we care about from a linux_dirent64.
type dirent struct {
	name string
	doff int64
}

// parseDirents parses a raw getdents64 buffer into dirent records.
//
// linux_dirent64 ABI (x86-64, little-endian):
//
//	u64  d_ino    @ 0
//	i64  d_off    @ 8
//	u16  d_reclen @ 16
//	u8   d_type   @ 18
//	char d_name[] @ 19  (null-terminated, padded to 8-byte alignment)
func parseDirents(buf []byte) []dirent {
	var out []dirent
	for len(buf) >= 19 {
		reclen := *(*uint16)(unsafe.Pointer(&buf[16]))
		if reclen == 0 || int(reclen) > len(buf) {
			break
		}
		doff := *(*int64)(unsafe.Pointer(&buf[8]))
		// name bytes: 19..(reclen-1), null-terminated
		nameBytes := buf[19:reclen]
		var name string
		for i, b := range nameBytes {
			if b == 0 {
				name = string(nameBytes[:i])
				break
			}
		}
		if name != "" && name != "." && name != ".." {
			out = append(out, dirent{name: name, doff: doff})
		}
		buf = buf[reclen:]
	}
	return out
}
