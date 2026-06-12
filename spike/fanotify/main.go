//go:build linux

// spike/fanotify/main.go — M0 fanotify FID-mode spike.
//
// Usage: sudo ./spike <watch-dir>
//
// Verifies that fanotify FAN_REPORT_DFID_NAME + FAN_MARK_FILESYSTEM works,
// parses variable-length info records (FID / DFID_NAME / OLD_DFID_NAME /
// NEW_DFID_NAME), resolves directory handles to paths via OpenByHandleAt +
// /proc/self/fd readlink, and prints one human-readable line per event.
//
// If fanotify_init or the filesystem mark fails with EPERM/EOPNOTSUPP the
// program prints a BLOCKED report with the effective capability mask and exits
// 2 so the caller can distinguish blocked from a real failure.
package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ---------------------------------------------------------------------------
// fanotify info-record constants and struct layouts.
// x/sys exposes FanotifyEventMetadata but NOT the info records; parse manually.
// ---------------------------------------------------------------------------

// Info types from linux/fanotify.h
const (
	fanInfoTypeFID      = 1
	fanInfoTypeDFIDName = 2
	fanInfoTypeDFID     = 3
	fanInfoTypeOldDFID  = 10 // FAN_EVENT_INFO_TYPE_OLD_DFID_NAME = 0xa
	fanInfoTypeNewDFID  = 12 // FAN_EVENT_INFO_TYPE_NEW_DFID_NAME = 0xc
)

// fanotifyEventInfoHeader mirrors struct fanotify_event_info_header.
// size: 4 bytes (info_type u8, pad u8, len u16)
type fanotifyEventInfoHeader struct {
	InfoType uint8
	Pad      uint8
	Len      uint16
}

// fanotifyFsid mirrors kernel __kernel_fsid_t (two int32).
type fanotifyFsid struct {
	Val [2]int32
}

// ---------------------------------------------------------------------------
// Mask bit names for pretty printing
// ---------------------------------------------------------------------------

var maskNames = []struct {
	bit  uint64
	name string
}{
	{unix.FAN_CREATE, "CREATE"},
	{unix.FAN_DELETE, "DELETE"},
	{unix.FAN_MODIFY, "MODIFY"},
	{unix.FAN_CLOSE_WRITE, "CLOSE_WRITE"},
	{unix.FAN_RENAME, "RENAME"},
	{unix.FAN_ATTRIB, "ATTRIB"},
	{unix.FAN_ONDIR, "ONDIR"},
	{unix.FAN_DELETE_SELF, "DELETE_SELF"},
	{unix.FAN_MOVE_SELF, "MOVE_SELF"},
	{unix.FAN_Q_OVERFLOW, "Q_OVERFLOW"},
}

func decodeMask(mask uint64) string {
	var parts []string
	for _, m := range maskNames {
		if mask&m.bit != 0 {
			parts = append(parts, m.name)
			mask &^= m.bit
		}
	}
	if mask != 0 {
		parts = append(parts, fmt.Sprintf("0x%x", mask))
	}
	if len(parts) == 0 {
		return "0"
	}
	return strings.Join(parts, "|")
}

// ---------------------------------------------------------------------------
// resolvedRecord holds the parsed + resolved data from one info record.
// ---------------------------------------------------------------------------

type resolvedRecord struct {
	infoType   uint8
	dirPath    string // resolved from the dir file handle; "" on error
	name       string // entry name (for *_DFID_NAME types); "" for plain FID/DFID
	resolveErr error
}

func (r resolvedRecord) fullPath() string {
	if r.name == "" {
		return r.dirPath
	}
	if r.dirPath == "" {
		return r.name
	}
	return filepath.Join(r.dirPath, r.name)
}

func (r resolvedRecord) typeName() string {
	switch r.infoType {
	case fanInfoTypeFID:
		return "FID"
	case fanInfoTypeDFIDName:
		return "DFID_NAME"
	case fanInfoTypeDFID:
		return "DFID"
	case fanInfoTypeOldDFID:
		return "OLD_DFID_NAME"
	case fanInfoTypeNewDFID:
		return "NEW_DFID_NAME"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", r.infoType)
	}
}

// ---------------------------------------------------------------------------
// parseAndResolveInfoRecords parses the byte slice that follows
// FanotifyEventMetadata and returns one resolvedRecord per info record found.
// mountFD is an open fd on the watched filesystem (for OpenByHandleAt).
// ---------------------------------------------------------------------------

func parseAndResolveInfoRecords(buf []byte, mountFD int) []resolvedRecord {
	var results []resolvedRecord
	for len(buf) >= 4 {
		hdr := (*fanotifyEventInfoHeader)(unsafe.Pointer(&buf[0]))
		recLen := int(hdr.Len)
		if recLen < 4 || recLen > len(buf) {
			// malformed
			break
		}
		infoType := hdr.InfoType
		recBuf := buf[4:recLen] // after the 4-byte header

		switch infoType {
		case fanInfoTypeFID, fanInfoTypeDFIDName, fanInfoTypeDFID,
			fanInfoTypeOldDFID, fanInfoTypeNewDFID:
			rec := parseOneFIDRecord(infoType, recBuf, mountFD)
			results = append(results, rec)
		default:
			// skip unknown record types
		}
		buf = buf[recLen:]
	}
	return results
}

// parseOneFIDRecord parses one FID-family info record.
// recBuf is the bytes after the 4-byte header (i.e., starts at fsid).
//
// Layout (after header):
//
//	__kernel_fsid_t fsid;          // 8 bytes
//	struct file_handle {
//	  unsigned int  handle_bytes;  // 4 bytes
//	  int           handle_type;   // 4 bytes
//	  unsigned char f_handle[];    // handle_bytes bytes
//	};
//	char name[];                   // (DFID_NAME variants only) null-terminated
func parseOneFIDRecord(infoType uint8, recBuf []byte, mountFD int) resolvedRecord {
	rec := resolvedRecord{infoType: infoType}

	// Need at least fsid (8) + file_handle header (8) = 16 bytes.
	if len(recBuf) < 16 {
		rec.resolveErr = fmt.Errorf("record too short: %d bytes", len(recBuf))
		return rec
	}

	// fsid (8 bytes, two int32 in native byte order — little-endian on amd64)
	_ = fanotifyFsid{
		Val: [2]int32{
			int32(binary.NativeEndian.Uint32(recBuf[0:4])),
			int32(binary.NativeEndian.Uint32(recBuf[4:8])),
		},
	}
	recBuf = recBuf[8:]

	// file_handle header: handle_bytes (u32) + handle_type (i32)
	handleBytes := binary.NativeEndian.Uint32(recBuf[0:4])
	handleType := int32(binary.NativeEndian.Uint32(recBuf[4:8]))
	recBuf = recBuf[8:]

	if uint32(len(recBuf)) < handleBytes {
		rec.resolveErr = fmt.Errorf(
			"file_handle truncated: need %d bytes have %d",
			handleBytes,
			len(recBuf),
		)
		return rec
	}

	fhBytes := make([]byte, handleBytes)
	copy(fhBytes, recBuf[:handleBytes])
	recBuf = recBuf[handleBytes:]

	// Build a unix.FileHandle and open it.
	fh := unix.NewFileHandle(handleType, fhBytes)
	fd, err := unix.OpenByHandleAt(mountFD, fh, unix.O_RDONLY|unix.O_PATH|unix.O_CLOEXEC)
	if err != nil {
		rec.resolveErr = fmt.Errorf("OpenByHandleAt: %w", err)
	} else {
		link, lerr := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
		_ = unix.Close(fd)
		if lerr != nil {
			rec.resolveErr = fmt.Errorf("readlink fd %d: %w", fd, lerr)
		} else {
			rec.dirPath = link
		}
	}

	// For *_DFID_NAME types, a null-terminated name follows the handle bytes.
	switch infoType {
	case fanInfoTypeDFIDName, fanInfoTypeOldDFID, fanInfoTypeNewDFID:
		if len(recBuf) > 0 {
			// Find null terminator.
			end := 0
			for end < len(recBuf) && recBuf[end] != 0 {
				end++
			}
			rec.name = string(recBuf[:end])
		}
	}

	return rec
}

// ---------------------------------------------------------------------------
// capEffStr reads /proc/self/status and returns the CapEff hex string.
// ---------------------------------------------------------------------------

func capEffStr() string {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "(unreadable)"
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "CapEff:"); ok {
			return strings.TrimSpace(rest)
		}
	}
	return "(not found)"
}

// ---------------------------------------------------------------------------
// blockedExit prints a BLOCKED report and exits 2.
// ---------------------------------------------------------------------------

func blockedExit(call string, err error) {
	fmt.Fprintf(os.Stderr, "BLOCKED: %s failed: %v\n", call, err)
	fmt.Fprintf(os.Stderr, "  errno: %v\n", err)
	if errno, ok := err.(syscall.Errno); ok {
		fmt.Fprintf(os.Stderr, "  errno number: %d (%s)\n", errno, errno.Error())
	}
	fmt.Fprintf(os.Stderr, "  CapEff: %s\n", capEffStr())
	fmt.Fprintf(os.Stderr, "  --> Container likely lacks CAP_SYS_ADMIN over the mount namespace.\n")
	fmt.Fprintf(os.Stderr, "  --> Re-run on a real host with full CAP_SYS_ADMIN.\n")
	os.Exit(2)
}

// ---------------------------------------------------------------------------
// openMountFd returns an O_RDONLY|O_DIRECTORY fd on the given directory,
// usable as mountFD. NOTE: O_PATH does not work as open_by_handle_at's
// mount_fd — kernel 6.8 returns EBADF (verified in the e2e VM).
// for OpenByHandleAt.
// ---------------------------------------------------------------------------

func openMountFd(dir string) (int, error) {
	return unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: spike <watch-dir>")
		os.Exit(1)
	}
	watchDir := os.Args[1]

	// --- fanotify_init ---
	initFlags := uint(unix.FAN_CLASS_NOTIF | unix.FAN_REPORT_DFID_NAME | unix.FAN_CLOEXEC)
	fanFD, err := unix.FanotifyInit(initFlags, unix.O_RDONLY)
	if err != nil {
		blockedExit("fanotify_init", err)
	}
	fmt.Printf(
		"fanotify_init OK: fd=%d flags=FAN_CLASS_NOTIF|FAN_REPORT_DFID_NAME|FAN_CLOEXEC\n",
		fanFD,
	)

	// --- fanotify_mark (filesystem-wide) ---
	markMask := uint64(unix.FAN_CREATE | unix.FAN_DELETE | unix.FAN_MODIFY |
		unix.FAN_CLOSE_WRITE | unix.FAN_RENAME | unix.FAN_ATTRIB |
		unix.FAN_ONDIR | unix.FAN_EVENT_ON_CHILD)
	markFlags := uint(unix.FAN_MARK_ADD | unix.FAN_MARK_FILESYSTEM)

	err = unix.FanotifyMark(fanFD, markFlags, markMask, unix.AT_FDCWD, watchDir)
	if err != nil {
		blockedExit("fanotify_mark(FAN_MARK_FILESYSTEM)", err)
	}
	fmt.Printf("fanotify_mark OK: FAN_MARK_ADD|FAN_MARK_FILESYSTEM on %q\n", watchDir)
	fmt.Println("  mask: FAN_CREATE|FAN_DELETE|FAN_MODIFY|FAN_CLOSE_WRITE" +
		"|FAN_RENAME|FAN_ATTRIB|FAN_ONDIR|FAN_EVENT_ON_CHILD")

	// --- open a mount fd for OpenByHandleAt ---
	mountFD, err := openMountFd(watchDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: open O_PATH %q: %v\n", watchDir, err)
		os.Exit(1)
	}
	fmt.Printf("mount fd OK: fd=%d → %q\n", mountFD, watchDir)
	fmt.Println("--- waiting for events (send SIGINT to stop) ---")

	// --- event read loop ---
	buf := make([]byte, 4096*16)
	metaSize := int(unsafe.Sizeof(unix.FanotifyEventMetadata{}))

	for {
		n, err := unix.Read(fanFD, buf)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			fmt.Fprintf(os.Stderr, "read error: %v\n", err)
			os.Exit(1)
		}
		if n == 0 {
			continue
		}

		data := buf[:n]
		for len(data) >= metaSize {
			meta := (*unix.FanotifyEventMetadata)(unsafe.Pointer(&data[0]))
			evtLen := int(meta.Event_len)
			if evtLen < metaSize || evtLen > len(data) {
				fmt.Fprintf(os.Stderr, "malformed event_len=%d\n", evtLen)
				break
			}

			evtBuf := data[:evtLen]
			mask := meta.Mask

			// Check for queue overflow — no info records in this case.
			if mask&unix.FAN_Q_OVERFLOW != 0 {
				fmt.Printf("EVENT: Q_OVERFLOW\n")
				data = data[evtLen:]
				continue
			}

			// The info records start immediately after the metadata struct.
			// meta.Metadata_len is the size of FanotifyEventMetadata itself.
			infoOff := int(meta.Metadata_len)
			var records []resolvedRecord
			if evtLen > infoOff {
				records = parseAndResolveInfoRecords(evtBuf[infoOff:], mountFD)
			}

			// Print the event.
			maskStr := decodeMask(mask)
			pid := meta.Pid

			if len(records) == 0 {
				fmt.Printf("EVENT mask=%-40s pid=%-6d  (no info records)\n", maskStr, pid)
			} else {
				for _, r := range records {
					pathStr := r.fullPath()
					errStr := ""
					if r.resolveErr != nil {
						errStr = " [resolve_err: " + r.resolveErr.Error() + "]"
					}
					fmt.Printf("EVENT mask=%-40s pid=%-6d  type=%-14s path=%q name=%q%s\n",
						maskStr, pid, r.typeName(), pathStr, r.name, errStr)
				}
			}

			data = data[evtLen:]
		}
	}
}

// ---------------------------------------------------------------------------
// Verify that the spike binary can be cross-compiled for non-linux too
// (build tag prevents it from being used there).
// ---------------------------------------------------------------------------

func init() {
	// Confirm constants are what the plan expects.
	const (
		wantFanRename           = 0x10000000
		wantFanReportDfidName   = 0xc00
		wantFanMarkFilesystem   = 0x100
		wantFanEventInfoDFID    = 3
		wantFanEventInfoOldDFID = 10
		wantFanEventInfoNewDFID = 12
	)
	checks := []struct {
		name string
		got  uint64
		want uint64
	}{
		{"FAN_RENAME", unix.FAN_RENAME, wantFanRename},
		{"FAN_REPORT_DFID_NAME", unix.FAN_REPORT_DFID_NAME, wantFanReportDfidName},
		{"FAN_MARK_FILESYSTEM", unix.FAN_MARK_FILESYSTEM, wantFanMarkFilesystem},
		{"FAN_EVENT_INFO_TYPE_DFID", unix.FAN_EVENT_INFO_TYPE_DFID, wantFanEventInfoDFID},
		{
			"FAN_EVENT_INFO_TYPE_OLD_DFID_NAME",
			unix.FAN_EVENT_INFO_TYPE_OLD_DFID_NAME,
			wantFanEventInfoOldDFID,
		},
		{
			"FAN_EVENT_INFO_TYPE_NEW_DFID_NAME",
			unix.FAN_EVENT_INFO_TYPE_NEW_DFID_NAME,
			wantFanEventInfoNewDFID,
		},
	}
	for _, c := range checks {
		if c.got != c.want {
			fmt.Fprintf(
				os.Stderr,
				"CONSTANT MISMATCH %s: got 0x%x want 0x%x\n",
				c.name,
				c.got,
				c.want,
			)
			os.Exit(3)
		}
	}
	// Verify FanotifyEventMetadata.Metadata_len matches sizeof the struct.
	// The kernel sets metadata_len to sizeof(struct fanotify_event_metadata) = 24.
	expectedMetaSize := uintptr(24)
	actualMetaSize := unsafe.Sizeof(unix.FanotifyEventMetadata{})
	if actualMetaSize != expectedMetaSize {
		fmt.Fprintf(os.Stderr, "FanotifyEventMetadata size mismatch: got %d want %d\n",
			actualMetaSize, expectedMetaSize)
	}
	_ = strconv.Itoa // keep import used
}
