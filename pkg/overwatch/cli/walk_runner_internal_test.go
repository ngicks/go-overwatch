package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// mapWalkError: direct unit tests (in-package so the unexported function and
// its companion `contains` are reachable). These cover both the pass-through
// branch (non-permission errors are returned unchanged) and every permission
// trigger string that selects the wrapped human-readable advice message.
// ---------------------------------------------------------------------------

// TestMapWalkError_NilReturnsNil verifies the nil guard.
func TestMapWalkError_NilReturnsNil(t *testing.T) {
	if got := mapWalkError(nil); got != nil {
		t.Errorf("mapWalkError(nil) = %v, want nil", got)
	}
}

// TestMapWalkError_NonPermissionPassThrough verifies that an error which does
// not look like a fanotify permission failure is returned unchanged (same
// error value, no advice block appended).
func TestMapWalkError_NonPermissionPassThrough(t *testing.T) {
	orig := errors.New("scan: some unrelated failure")
	got := mapWalkError(orig)
	if got != orig {
		t.Fatalf("non-permission error should be returned unchanged: got %v, want %v", got, orig)
	}
	if strings.Contains(got.Error(), "--no-fanotify") {
		t.Errorf("non-permission error must not gain the advice block: %v", got)
	}
}

// TestMapWalkError_PermissionVariantsWrapped checks every recognised
// permission-flavoured substring. Each must produce a wrapped error that:
//   - preserves the original error via %w (errors.Is), and
//   - appends the advice block mentioning CAP_SYS_ADMIN and --no-fanotify.
func TestMapWalkError_PermissionVariantsWrapped(t *testing.T) {
	variants := []struct {
		name string
		base string
	}{
		{"EPERM", "fanotify mark: EPERM"},
		{"operation not permitted", "fanotify mark: operation not permitted"},
		{"CAP_SYS_ADMIN upper", "fanotify mark requires CAP_SYS_ADMIN"},
		{"cap_sys_admin lower", "fanotify mark requires cap_sys_admin"},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			orig := errors.New(v.base)
			got := mapWalkError(orig)
			if got == nil {
				t.Fatal("expected a non-nil wrapped error")
			}
			if !errors.Is(got, orig) {
				t.Errorf(
					"wrapped error should wrap the original via %%w; errors.Is == false for %v",
					got,
				)
			}
			msg := got.Error()
			if !strings.Contains(msg, "CAP_SYS_ADMIN") {
				t.Errorf("advice should mention CAP_SYS_ADMIN; got: %v", msg)
			}
			if !strings.Contains(msg, "--no-fanotify") {
				t.Errorf("advice should mention --no-fanotify; got: %v", msg)
			}
			if !strings.Contains(msg, v.base) {
				t.Errorf(
					"wrapped message should still contain the original text %q; got: %v",
					v.base,
					msg,
				)
			}
		})
	}
}

// TestMapWalkError_WrappedErrorPermission verifies the substring match also
// fires when the trigger text is nested inside a wrapped error chain (mirrors
// how the real pump error arrives, e.g. fmt.Errorf("...: %w", EPERM)).
func TestMapWalkError_WrappedErrorPermission(t *testing.T) {
	inner := errors.New("operation not permitted")
	wrapped := fmt.Errorf("walk: pump: mark root: %w", inner)
	got := mapWalkError(wrapped)
	if !errors.Is(got, inner) {
		t.Errorf("mapped error should still wrap the inner cause; errors.Is == false")
	}
	if !strings.Contains(got.Error(), "--no-fanotify") {
		t.Errorf("nested permission error should still trigger the advice block; got: %v", got)
	}
}

// ---------------------------------------------------------------------------
// contains: exercises the found branch (inner return true), the not-found
// branch (loop exhausts, return false), and the early-exit case where substr
// is longer than s (loop body never runs).
// ---------------------------------------------------------------------------

func TestContains(t *testing.T) {
	cases := []struct {
		name   string
		s      string
		substr string
		want   bool
	}{
		{"found at start", "EPERM: nope", "EPERM", true},
		{"found in middle", "fanotify mark: EPERM here", "EPERM", true},
		{"found at end", "...: operation not permitted", "permitted", true},
		{"not found", "permission denied", "EPERM", false},
		{"substr longer than s", "x", "EPERM", false},
		{"empty substr always found", "anything", "", true},
		{"both empty", "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := contains(c.s, c.substr); got != c.want {
				t.Errorf("contains(%q, %q) = %v, want %v", c.s, c.substr, got, c.want)
			}
		})
	}
}
