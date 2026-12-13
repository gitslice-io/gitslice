//go:build linux || darwin

package mountd

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestTakeoverHeaderError(t *testing.T) {
	t.Run("structured mountd error", func(t *testing.T) {
		hdr := takeoverHeaderError(NewError("custom_code", "custom message", "custom hint"))
		if hdr.Version != TakeoverProtocolVersion {
			t.Fatalf("version = %d, want %d", hdr.Version, TakeoverProtocolVersion)
		}
		if hdr.ErrorCode != "custom_code" || hdr.Error != "custom message" || hdr.Hint != "custom hint" {
			t.Fatalf("unexpected header: %+v", hdr)
		}
	})

	t.Run("unsupported sentinel", func(t *testing.T) {
		hdr := takeoverHeaderError(ErrTakeoverUnsupported)
		if hdr.ErrorCode != "takeover_unsupported" || hdr.Hint == "" {
			t.Fatalf("unexpected unsupported header: %+v", hdr)
		}
	})

	t.Run("generic error", func(t *testing.T) {
		hdr := takeoverHeaderError(errors.New("boom"))
		if hdr.ErrorCode != "takeover_failed" || hdr.Error != "boom" {
			t.Fatalf("unexpected generic header: %+v", hdr)
		}
	})
}

func TestVerifySocketReplaceTarget(t *testing.T) {
	dir := t.TempDir()

	if err := verifySocketReplaceTarget(filepath.Join(dir, "missing.sock")); err != nil {
		t.Fatalf("missing path should be allowed, got %v", err)
	}

	regular := filepath.Join(dir, "regular.txt")
	if err := os.WriteFile(regular, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifySocketReplaceTarget(regular); err == nil {
		t.Fatalf("regular file should be rejected")
	}

	sockPath := filepath.Join(dir, "live.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := verifySocketReplaceTarget(sockPath); err != nil {
		t.Fatalf("existing unix socket should be allowed, got %v", err)
	}
}
