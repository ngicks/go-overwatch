//go:build linux

package scan

import (
	"io/fs"
	"time"

	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch"
	"golang.org/x/sys/unix"
)

// ---------------------------------------------------------------------------
// statInfoFromUnix converts a unix.Stat_t to overwatch.StatInfo
// ---------------------------------------------------------------------------

func statInfoFromUnix(st *unix.Stat_t) *overwatch.StatInfo {
	mtime := time.Unix(st.Mtim.Sec, st.Mtim.Nsec)
	ctime := time.Unix(st.Ctim.Sec, st.Ctim.Nsec)
	return &overwatch.StatInfo{
		Size:  uint64(st.Size),
		Mode:  unixModeToFileMode(st.Mode),
		Mtime: mtime,
		Ctime: ctime,
		Ino:   st.Ino,
		Dev:   uint64(st.Dev),
		Nlink: uint32(st.Nlink),
		Uid:   st.Uid,
		Gid:   st.Gid,
	}
}

// unixModeToFileMode converts a raw unix st_mode value to fs.FileMode,
// mapping S_IFMT type bits to their fs.FileMode equivalents. This mirrors
// the same conversion in pkg/overwatch/pump_linux.go; it is duplicated here
// because the scan package cannot import the pump package (import cycle).
// All constants come from golang.org/x/sys/unix to avoid importing syscall.
func unixModeToFileMode(mode uint32) fs.FileMode {
	fm := fs.FileMode(mode & 0o777)
	switch mode & unix.S_IFMT {
	case unix.S_IFBLK:
		fm |= fs.ModeDevice
	case unix.S_IFCHR:
		fm |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFDIR:
		fm |= fs.ModeDir
	case unix.S_IFIFO:
		fm |= fs.ModeNamedPipe
	case unix.S_IFLNK:
		fm |= fs.ModeSymlink
	case unix.S_IFSOCK:
		fm |= fs.ModeSocket
	}
	if mode&unix.S_ISUID != 0 {
		fm |= fs.ModeSetuid
	}
	if mode&unix.S_ISGID != 0 {
		fm |= fs.ModeSetgid
	}
	if mode&unix.S_ISVTX != 0 {
		fm |= fs.ModeSticky
	}
	return fm
}
