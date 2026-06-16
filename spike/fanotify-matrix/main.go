//go:build linux

// spike/fanotify-matrix — fanotify reporting-mode record matrix probe.
//
// Usage: sudo ./fanotify-matrix <dfid_name|fid|dfid_name_target> <watchdir>
//
// Marks <watchdir>'s filesystem (FAN_MARK_FILESYSTEM) in the chosen reporting
// mode, performs a fixed sequence of filesystem operations, and prints, for
// every delivered event, the decoded mask plus every info record (type, name,
// and the open_by_handle_at + /proc/self/fd readlink resolution of its handle).
//
// It exists to answer, empirically and per-filesystem, "which fanotify info
// records does this filesystem actually emit for each operation?" — the
// question that disambiguated the go-overwatch TrueNAS/OpenZFS investigation
// (DFID_NAME works fine on ZFS 2.3; the real bug was elsewhere). Run it under
// e2e/vm-truenas to compare ext4/xfs/zfs.
package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

var start = time.Now()

func mono() string { return fmt.Sprintf("t=%4dms", time.Since(start).Milliseconds()) }

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(
			os.Stderr,
			"usage: fanotify-matrix <dfid_name|fid|dfid_name_target> <watchdir>",
		)
		os.Exit(2)
	}
	mode, watch := os.Args[1], os.Args[2]

	var report uint
	switch mode {
	case "dfid_name":
		report = unix.FAN_REPORT_DFID_NAME
	case "fid":
		report = unix.FAN_REPORT_FID
	case "dfid_name_target":
		report = unix.FAN_REPORT_DFID_NAME_TARGET
	default:
		fmt.Fprintln(os.Stderr, "bad mode:", mode)
		os.Exit(2)
	}

	fmt.Printf("=== MODE %s  watch=%s ===\n", mode, watch)
	initFlags := uint(unix.FAN_CLASS_NOTIF|unix.FAN_CLOEXEC|unix.FAN_NONBLOCK) | report
	fd, err := unix.FanotifyInit(initFlags, uint(unix.O_RDONLY))
	if err != nil {
		fmt.Printf("fanotify_init(%s) FAILED: %v\n", mode, err)
		os.Exit(1)
	}
	defer func() { _ = unix.Close(fd) }()

	// Per-mode mask. FAN_RENAME requires FAN_REPORT_NAME, so FID-only mode must
	// fall back to the legacy MOVED_FROM/TO pair.
	mask := uint64(unix.FAN_CREATE | unix.FAN_DELETE | unix.FAN_MODIFY |
		unix.FAN_CLOSE_WRITE | unix.FAN_ATTRIB | unix.FAN_ONDIR | unix.FAN_EVENT_ON_CHILD)
	if mode == "fid" {
		mask |= unix.FAN_MOVED_FROM | unix.FAN_MOVED_TO
	} else {
		mask |= unix.FAN_RENAME
	}
	markFlags := uint(unix.FAN_MARK_ADD | unix.FAN_MARK_FILESYSTEM)
	if err := unix.FanotifyMark(fd, markFlags, mask, unix.AT_FDCWD, watch); err != nil {
		fmt.Printf("fanotify_mark(FILESYSTEM) FAILED: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("mark OK (mask=0x%x)\n", mask)

	mountFD, err := unix.Open(watch, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		fmt.Printf("open mount fd FAILED: %v\n", err)
		os.Exit(1)
	}
	defer func() { _ = unix.Close(mountFD) }()

	dir := filepath.Join(watch, "probe")
	_ = os.RemoveAll(dir)

	go ops(dir)

	buf := make([]byte, 1<<16)
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_ = unix.SetNonblock(fd, true)
		n, e := unix.Read(fd, buf)
		if e != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		dump(buf[:n], mountFD)
	}
	fmt.Println("DONE")
}

func ops(dir string) {
	time.Sleep(300 * time.Millisecond)
	step := func(label string, fn func() error) {
		err := fn()
		fmt.Printf("[%s] OP %-22s err=%v\n", mono(), label, err)
		time.Sleep(150 * time.Millisecond)
	}
	f1 := filepath.Join(dir, "f1")
	f2 := filepath.Join(dir, "f2")
	d1 := filepath.Join(dir, "d1")
	d2 := filepath.Join(dir, "d2")
	step("mkdir probe/", func() error { return os.Mkdir(dir, 0o777) })
	step("create f1", func() error {
		f, e := os.Create(f1)
		if e == nil {
			_ = f.Close()
		}
		return e
	})
	step("write+close f1", func() error { return os.WriteFile(f1, []byte("hello"), 0o666) })
	step("chmod f1", func() error { return os.Chmod(f1, 0o600) })
	step("mkdir d1", func() error { return os.Mkdir(d1, 0o777) })
	step("rename f1->f2", func() error { return os.Rename(f1, f2) })
	step("rename d1->d2", func() error { return os.Rename(d1, d2) })
	step("unlink f2", func() error { return os.Remove(f2) })
	step("rmdir d2", func() error { return os.Remove(d2) })
	time.Sleep(400 * time.Millisecond)
}

func dump(buf []byte, mountFD int) {
	for len(buf) >= 24 {
		evlen := binary.NativeEndian.Uint32(buf[0:4])
		if int(evlen) > len(buf) || evlen < 24 {
			break
		}
		mask := binary.NativeEndian.Uint64(buf[8:16])
		metaLen := binary.NativeEndian.Uint16(buf[6:8])
		recs := parseRecs(buf[metaLen:evlen], mountFD)
		fmt.Printf("[%s] EVT mask=%-28s %s\n", mono(), decodeMask(mask), recs)
		buf = buf[evlen:]
	}
}

func parseRecs(rec []byte, mountFD int) string {
	out := ""
	for len(rec) >= 4 {
		it := rec[0]
		rl := int(binary.NativeEndian.Uint16(rec[2:4]))
		if rl < 4 || rl > len(rec) {
			break
		}
		body := rec[4:rl]
		out += " | " + recName(it)
		if len(body) >= 16 {
			hb := int(binary.NativeEndian.Uint32(body[8:12]))
			htype := int32(binary.NativeEndian.Uint32(body[12:16]))
			hstart := 16
			if hstart+hb <= len(body) {
				handle := body[hstart : hstart+hb]
				name := ""
				if it == 2 || it == 10 || it == 12 {
					ns := hstart + hb
					end := ns
					for end < len(body) && body[end] != 0 {
						end++
					}
					name = string(body[ns:end])
				}
				out += fmt.Sprintf("(name=%q resolve=%s)", name, resolve(mountFD, htype, handle))
			}
		}
		rec = rec[rl:]
	}
	if out == "" {
		out = " | (no records)"
	}
	return out
}

func resolve(mountFD int, htype int32, handle []byte) string {
	fh := unix.NewFileHandle(htype, handle)
	hfd, err := unix.OpenByHandleAt(mountFD, fh, unix.O_RDONLY|unix.O_PATH|unix.O_CLOEXEC)
	if err != nil {
		return "ERR:" + err.Error()
	}
	defer func() { _ = unix.Close(hfd) }()
	link, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", hfd))
	if err != nil {
		return "READLINK_ERR:" + err.Error()
	}
	return link
}

func recName(t uint8) string {
	switch t {
	case 1:
		return "FID"
	case 2:
		return "DFID_NAME"
	case 3:
		return "DFID"
	case 10:
		return "OLD_DFID_NAME"
	case 12:
		return "NEW_DFID_NAME"
	default:
		return fmt.Sprintf("TYPE%d", t)
	}
}

func decodeMask(m uint64) string {
	bits := []struct {
		b uint64
		n string
	}{
		{0x100, "CREATE"}, {0x200, "DELETE"}, {0x2, "MODIFY"}, {0x8, "CLOSE_WRITE"},
		{0x4, "ATTRIB"}, {0x40, "MOVED_FROM"}, {0x80, "MOVED_TO"}, {0x10000000, "RENAME"},
		{0x400, "DELETE_SELF"}, {0x800, "MOVE_SELF"}, {0x40000000, "ONDIR"}, {0x4000, "Q_OVERFLOW"},
	}
	s := ""
	for _, x := range bits {
		if m&x.b != 0 {
			if s != "" {
				s += "|"
			}
			s += x.n
		}
	}
	if s == "" {
		s = fmt.Sprintf("0x%x", m)
	}
	return s
}
