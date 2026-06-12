package scan

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// cursorVersion prefixes every encoded cursor blob.
// Increment when the layout changes incompatibly.
const cursorVersion byte = 1

// resumeCursor is the decoded form of an opaque cursor blob. The d_off cookie
// is produced and consumed by the Linux walker, but the wire format itself is
// portable so cursors can be encoded/decoded (and tested) on any platform.
type resumeCursor struct {
	// dirPath is the absolute path of the directory being walked when the
	// cursor was emitted.
	dirPath string
	// cookie is the d_off value of the last dirent consumed. Passing it to
	// lseek(fd, cookie, SEEK_SET) resumes from the next entry.
	cookie int64
}

// encodeCursor serialises a resumeCursor into an opaque []byte.
//
// Wire format (big-endian):
//
//	[0]          uint8  — version
//	[1..4]       uint32 — len(dirPath)
//	[5..5+n)     []byte — dirPath (UTF-8, absolute)
//	[5+n..5+n+8] int64  — d_off cookie
func encodeCursor(c resumeCursor) []byte {
	n := len(c.dirPath)
	buf := make([]byte, 1+4+n+8)
	buf[0] = cursorVersion
	binary.BigEndian.PutUint32(buf[1:5], uint32(n))
	copy(buf[5:5+n], c.dirPath)
	binary.BigEndian.PutUint64(buf[5+n:], uint64(c.cookie))
	return buf
}

// decodeCursor deserialises a cursor blob produced by encodeCursor.
func decodeCursor(b []byte) (resumeCursor, error) {
	if len(b) < 1 {
		return resumeCursor{}, errors.New("scan cursor: empty blob")
	}
	if b[0] != cursorVersion {
		return resumeCursor{}, fmt.Errorf("scan cursor: unsupported version %d", b[0])
	}
	if len(b) < 5 {
		return resumeCursor{}, errors.New("scan cursor: truncated (missing path length)")
	}
	n := int(binary.BigEndian.Uint32(b[1:5]))
	need := 5 + n + 8
	if len(b) < need {
		return resumeCursor{}, fmt.Errorf(
			"scan cursor: truncated (need %d bytes, have %d)",
			need,
			len(b),
		)
	}
	return resumeCursor{
		dirPath: string(b[5 : 5+n]),
		cookie:  int64(binary.BigEndian.Uint64(b[5+n : 5+n+8])),
	}, nil
}
