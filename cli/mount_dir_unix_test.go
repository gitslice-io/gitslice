//go:build linux || darwin

package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/cli/mountd"
)

func TestMountSupervisorAttachRejectsTraversal(t *testing.T) {
	r := Runner{Home: t.TempDir()}
	sup := mountd.NewSupervisor(context.Background(), r.mountEnv(context.Background()), io.Discard)
	reply := sup.Attach("../../etc/passwd")
	if reply.ErrorCode != "invalid_workspace_id" {
		t.Fatalf("Supervisor.Attach traversal reply = %+v, want invalid_workspace_id", reply)
	}
}

func TestMountRuntimeDirAndSocketSecurity(t *testing.T) {
	shortHome := shortTempDir(t, "gshome-")
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("HOME", shortHome)

	gotRun := Runner{}.mountRuntimeDir()
	wantRun := filepath.Join(shortHome, ".gitslice", "run")
	if gotRun != wantRun {
		t.Fatalf("mountRuntimeDir() = %q, want %q", gotRun, wantRun)
	}
	if err := mountd.EnsureRuntimeDir(gotRun); err != nil {
		t.Fatalf("EnsureRuntimeDir: %v", err)
	}
	info, err := os.Lstat(gotRun)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("runtime dir mode = %04o, want 0700", info.Mode().Perm())
	}

	unsafeDir := filepath.Join(shortHome, "unsafe-run")
	if err := os.MkdirAll(unsafeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := mountd.VerifyRuntimeDir(unsafeDir); err == nil {
		t.Fatal("expected VerifyRuntimeDir to reject 0755 directory")
	}

	symlinkDir := filepath.Join(shortHome, "symlink-run")
	if err := os.Symlink(gotRun, symlinkDir); err != nil {
		t.Fatal(err)
	}
	if err := mountd.VerifyRuntimeDir(symlinkDir); err == nil {
		t.Fatal("expected VerifyRuntimeDir to reject symlink")
	}

	regularFile := filepath.Join(gotRun, "not-a-socket.sock")
	if err := os.WriteFile(regularFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mountd.ListenControlSocket(regularFile); err == nil {
		t.Fatal("expected ListenControlSocket to refuse overwriting regular file")
	}

	t.Setenv("XDG_RUNTIME_DIR", gotRun)
	id, err := newMountID()
	if err != nil {
		t.Fatal(err)
	}
	listener, cleanup := Runner{}.listenMountControl(id)
	if listener == nil {
		t.Fatal("listenMountControl returned nil listener")
	}
	defer cleanup()

	sockInfo, err := os.Lstat(Runner{}.mountControlPath(id))
	if err != nil {
		t.Fatal(err)
	}
	if sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("control socket mode = %04o, want 0600", sockInfo.Mode().Perm())
	}

	go mountd.ServeMountControl(listener, func(req mountControlRequest) mountControlReply {
		return mountControlReply{PID: os.Getpid(), BaseCommit: "commit-ok"}
	})
	reply, err := Runner{}.callMountDaemon(id, mountControlRequest{Op: "status"})
	if err != nil {
		t.Fatalf("callMountDaemon over verified peer socket failed: %v", err)
	}
	if reply.BaseCommit != "commit-ok" {
		t.Fatalf("reply.BaseCommit = %q, want commit-ok", reply.BaseCommit)
	}
}
