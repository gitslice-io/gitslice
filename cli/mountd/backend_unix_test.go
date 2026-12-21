//go:build linux || darwin

package mountd

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"

	"gitslice.io/gitslice/client/fusefs"
)

func TestWrapFUSEMountErrorLinuxContainerHints(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "syscall EPERM", err: fmt.Errorf("mount failed: %w", syscall.EPERM)},
		{name: "syscall EACCES", err: fmt.Errorf("open /dev/fuse: %w", syscall.EACCES)},
		{name: "os.ErrPermission", err: fmt.Errorf("mount: %w", os.ErrPermission)},
		{name: "os.ErrNotExist", err: fmt.Errorf("open /dev/fuse: %w", os.ErrNotExist)},
		{name: "operation not permitted text", err: errors.New("fusermount: mount failed: Operation not permitted")},
		{name: "permission denied text", err: errors.New("cannot open /dev/fuse: Permission denied")},
		{name: "no such file or directory text", err: errors.New("stat /dev/fuse: No such file or directory")},
		{name: "fusermount binary missing", err: errors.New("exec: \"fusermount3\": executable file not found in $PATH")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := wrapFUSEMountError("/tmp/ws", "linux", tc.err)
			var merr *Error
			if !errors.As(wrapped, &merr) {
				t.Fatalf("wrapFUSEMountError returned %T, want *Error", wrapped)
			}
			if merr.Code != "mount_failed" {
				t.Fatalf("Code = %q, want mount_failed", merr.Code)
			}
			if !strings.Contains(merr.Message, "/tmp/ws") {
				t.Fatalf("Message %q missing mount dir", merr.Message)
			}
			for _, want := range []string{"/dev/fuse", "container", "gs init", "--lazy", "--eager"} {
				if !strings.Contains(strings.ToLower(merr.Hint), want) {
					t.Fatalf("Hint %q missing %q", merr.Hint, want)
				}
			}
		})
	}
}

func TestWrapFUSEMountErrorFallbackAndTimeout(t *testing.T) {
	t.Run("timeout preserves mount_timeout", func(t *testing.T) {
		wrapped := wrapFUSEMountError("/tmp/ws", "linux", fusefs.ErrMountTimeout)
		var merr *Error
		if !errors.As(wrapped, &merr) {
			t.Fatalf("wrapFUSEMountError returned %T, want *Error", wrapped)
		}
		if merr.Code != "mount_timeout" {
			t.Fatalf("Code = %q, want mount_timeout", merr.Code)
		}
		if !strings.Contains(merr.Hint, "/dev/fuse") {
			t.Fatalf("Hint = %q, want Linux timeout hint mentioning /dev/fuse", merr.Hint)
		}
	})

	t.Run("unrelated Linux error uses generic FUSE hint", func(t *testing.T) {
		wrapped := wrapFUSEMountError("/tmp/ws", "linux", errors.New("unexpected io failure"))
		var merr *Error
		if !errors.As(wrapped, &merr) {
			t.Fatalf("wrapFUSEMountError returned %T, want *Error", wrapped)
		}
		if merr.Code != "mount_failed" {
			t.Fatalf("Code = %q, want mount_failed", merr.Code)
		}
		if strings.Contains(strings.ToLower(merr.Hint), "container") {
			t.Fatalf("Hint %q should not emit container-specific hint for unrelated error", merr.Hint)
		}
		if !strings.Contains(merr.Hint, "gs init") {
			t.Fatalf("Hint %q missing gs init fallback", merr.Hint)
		}
	})

	t.Run("darwin EPERM uses generic FUSE hint", func(t *testing.T) {
		wrapped := wrapFUSEMountError("/tmp/ws", "darwin", fmt.Errorf("mount: %w", syscall.EPERM))
		var merr *Error
		if !errors.As(wrapped, &merr) {
			t.Fatalf("wrapFUSEMountError returned %T, want *Error", wrapped)
		}
		if merr.Code != "mount_failed" {
			t.Fatalf("Code = %q, want mount_failed", merr.Code)
		}
		if strings.Contains(strings.ToLower(merr.Hint), "container") {
			t.Fatalf("Hint %q should not emit Linux container hint on darwin", merr.Hint)
		}
		if !strings.Contains(merr.Hint, "macFUSE") {
			t.Fatalf("Hint %q missing macFUSE guidance", merr.Hint)
		}
	})
}
