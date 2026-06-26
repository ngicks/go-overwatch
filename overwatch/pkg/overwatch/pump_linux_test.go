//go:build linux

package overwatch

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseNestedMounts(t *testing.T) {
	// Abbreviated /proc/self/mountinfo lines: only the mount-point field (5th,
	// 1-based) matters here. Mirrors a TrueNAS-style nested-dataset layout.
	const mountinfo = `
21 1 0:20 / / rw - zfs tank/root rw
30 21 0:21 / /mnt/tank rw - zfs tank rw
31 30 0:22 / /mnt/tank/share rw - zfs tank/share rw
32 31 0:23 / /mnt/tank/share/data rw - zfs tank/share/data rw
33 31 0:24 / /mnt/tank/share/backup rw - zfs tank/share/backup rw
34 21 0:25 / /mnt/tank/other rw - zfs tank/other rw
40 21 0:26 / /mnt/tank/share-sibling rw - zfs x rw
`
	tests := []struct {
		root string
		want []string
	}{
		{
			// Children strictly under /mnt/tank/share — sorted, and the
			// "share-sibling" prefix-trap must NOT match.
			root: "/mnt/tank/share",
			want: []string{"/mnt/tank/share/backup", "/mnt/tank/share/data"},
		},
		{
			// The leaf dataset has no children.
			root: "/mnt/tank/share/data",
			want: nil,
		},
		{
			// Trailing slash on root is cleaned.
			root: "/mnt/tank/share/",
			want: []string{"/mnt/tank/share/backup", "/mnt/tank/share/data"},
		},
	}
	for _, tt := range tests {
		got := parseNestedMounts(strings.NewReader(mountinfo), tt.root)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("parseNestedMounts(%q) = %v, want %v", tt.root, got, tt.want)
		}
	}
}

func TestUnescapeMountField(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{`/mnt/tank/share`, `/mnt/tank/share`},
		{`/mnt/my\040share`, `/mnt/my share`},
		{`/a\011b\012c\134d`, "/a\tb\nc\\d"},
	} {
		if got := unescapeMountField(tt.in); got != tt.want {
			t.Errorf("unescapeMountField(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
