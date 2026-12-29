package runnerd

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/net/websocket"
	"google.golang.org/grpc"
)

func TestDoorbellListenerWakeAndOrigin(t *testing.T) {
	srv := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		_ = websocket.Message.Send(conn, "wake")
		time.Sleep(100 * time.Millisecond)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bell := ListenDoorbell(ctx, srv.URL, "tok-1", nil)
	defer bell.Stop()
	bell.WaitReady(ctx, 2*time.Second)

	select {
	case <-bell.Woken():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for doorbell wake")
	}
	if got := OriginForDoorbell("wss://bell.gitslice.io/wait?x=1"); got != "https://bell.gitslice.io" {
		t.Fatalf("OriginForDoorbell = %q", got)
	}
}

type fakeRepo struct {
	files map[string][]byte
}

func (f fakeRepo) ListDirectory(_ context.Context, req *corev1.ListDirectoryRequest, _ ...grpc.CallOption) (*corev1.ListDirectoryResponse, error) {
	if req.GetPath() != "/acme" && req.GetPath() != "/" {
		return &corev1.ListDirectoryResponse{}, nil
	}
	return &corev1.ListDirectoryResponse{
		Entries: []*corev1.TreeEntry{
			{Path: "/acme/hello.txt", Name: "hello.txt", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: 6},
		},
	}, nil
}

func (f fakeRepo) ReadFile(_ context.Context, req *corev1.ReadFileRequest, _ ...grpc.CallOption) (*corev1.ReadFileResponse, error) {
	return &corev1.ReadFileResponse{Data: f.files[req.GetPath()]}, nil
}

func TestMaterializeCheckTreeAndOutbox(t *testing.T) {
	dest := t.TempDir()
	cache, err := clientcache.New(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	repo := NewCheckTreeRepoClient(fakeRepo{files: map[string][]byte{"/acme/hello.txt": []byte("hello\n")}}, "acme")
	if err := MaterializeCheckTree(context.Background(), repo, cache, nil, CheckTreeWriter{}, "tree-1", []string{"/"}, dest); err != nil {
		t.Fatalf("MaterializeCheckTree: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "hello.txt"))
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("materialized file = %q, err = %v", got, err)
	}

	outbox := &CheckRunOutbox{}
	outbox.AppendLocked(&corev1.WorkflowRunUpdate{RunId: "r1", ExecutionEpoch: 1, Phase: "running", ClientSeq: 1})
	outbox.AppendLocked(&corev1.WorkflowRunUpdate{RunId: "r1", ExecutionEpoch: 1, Phase: "completed", Conclusion: "success", ClientSeq: 2, Final: true})
	if outbox.AckLocked(1) {
		t.Fatal("expected outbox not drained after seq 1")
	}
	if !outbox.AckLocked(2) {
		t.Fatal("expected outbox drained after terminal seq 2")
	}
}

func TestDoctorAndServiceRendering(t *testing.T) {
	checks := RunDoctorChecks(context.Background(), DoctorConfig{
		Token:      "gsk_live",
		SubjectID:  "agent_1",
		ConfigPath: "/tmp/config.json",
	}, DoctorProbes{
		DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
			return checkexec.RuntimeInfo{Name: "docker", Rootless: true}
		},
		CacheRoot:     func() (string, error) { return t.TempDir(), nil },
		FreeBytes:     func(string) (uint64, error) { return 20 * 1024 * 1024 * 1024, nil },
		LookPath:      func(name string) (string, error) { return "/usr/bin/" + name, nil },
		CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) { return []byte(name + " 1.0"), nil },
	})
	if err := DoctorFailure(checks); err != nil {
		t.Fatalf("DoctorFailure: %v (%+v)", err, checks)
	}

	unit := RenderSystemdService("ci-1", "/usr/local/bin/gs", "/home/dev", []string{"--account", "acme"}, map[string]string{"HOME": "/home/dev"})
	if !strings.Contains(unit, "runner start") || !strings.Contains(unit, "--account") || !strings.Contains(unit, "acme") {
		t.Fatalf("unexpected systemd unit:\n%s", unit)
	}
	plist := RenderLaunchdService("ci-1", "/usr/local/bin/gs", "/Users/dev", nil, map[string]string{"HOME": "/Users/dev"}, "/Users/dev/runner.log")
	if !strings.Contains(plist, "io.gitslice.runner.ci-1") {
		t.Fatalf("unexpected launchd plist:\n%s", plist)
	}

	var uerr interface {
		UserError() (string, string, string)
	}
	if !errors.As(NewError("bad", "msg", "hint"), &uerr) {
		t.Fatal("NewError must implement UserError")
	}
}

func TestDoctorPodmanHealthWarnings(t *testing.T) {
	checks := RunDoctorChecks(context.Background(), DoctorConfig{
		Token:      "gsk_live",
		SubjectID:  "agent_1",
		ConfigPath: "/tmp/config.json",
	}, DoctorProbes{
		DetectRuntime: func(context.Context) checkexec.RuntimeInfo {
			return checkexec.RuntimeInfo{Name: "podman", Path: "/usr/bin/podman", Rootless: true}
		},
		PodmanWarnings: func(context.Context, checkexec.RuntimeInfo) []string {
			return []string{`using SHM locks (freeLocks=2048); set lock_type = "file"`}
		},
		CacheRoot:     func() (string, error) { return t.TempDir(), nil },
		FreeBytes:     func(string) (uint64, error) { return 20 * 1024 * 1024 * 1024, nil },
		LookPath:      func(name string) (string, error) { return "/usr/bin/" + name, nil },
		CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) { return []byte(name + " 1.0"), nil },
	})
	if err := DoctorFailure(checks); err != nil {
		t.Fatalf("DoctorFailure should not fail on warnings: %v (%+v)", err, checks)
	}
	if got := checks[1]; got.Name != "container runtime" || got.Status != "ok" || !strings.Contains(got.Detail, `lock_type = "file"`) {
		t.Fatalf("runtime check = %+v, want ok with lock_type hint in detail", got)
	}
}

func TestSanitizeEnv(t *testing.T) {
	env := SanitizedRuntimeEnv([]string{"PATH=/bin", "GS_TOKEN=secret", "DATABASE_URL=postgres://x"})
	if len(env) != 1 || env[0] != "PATH=/bin" {
		t.Fatalf("SanitizedRuntimeEnv = %v", env)
	}
}
