package runnerd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/contracts/workflowspec"
)

func TestLocalCheckSocketExecutionSlotsIdentityAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket local check delegation is disabled on windows")
	}
	tmp, err := os.MkdirTemp("/tmp", "gs-lchk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	sockPath := filepath.Join(tmp, "runner.sock")
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		startedCh   = make(chan struct{}, 2)
		canceledCh  = make(chan struct{}, 2)
	)
	d := NewDaemon(ctx, HostCallbacks{
		ServerAddr: "api.gitslice.io:443",
		Token:      "tok_local_ci_secret",
	})
	d.DaemonID = "agent_local_t420"
	d.EventsSocket = sockPath
	d.CheckSlots = make(chan struct{}, 1)
	d.LocalCheckRunner = func(runCtx context.Context, workspaceRoot string, spec workflowspec.ExecSpec) (checkexec.Result, error) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		if spec.Name == "hang" {
			startedCh <- struct{}{}
			<-runCtx.Done()
			canceledCh <- struct{}{}
			return checkexec.Result{Status: "canceled", ExitCode: -1}, runCtx.Err()
		}
		if spec.Name == "slow" {
			time.Sleep(80 * time.Millisecond)
		}
		return checkexec.Result{
			Status:         "passed",
			ExitCode:       0,
			Summary:        "ok " + spec.Name,
			Log:            "ran in " + workspaceRoot,
			Runtime:        "container",
			DockerfileHash: "sha256:abcdef",
			RunMs:          42,
			Cached:         true,
		}, nil
	}

	stop := d.startEventsSocketServer(ctx)
	defer stop()

	// 1. Server and identity mismatches fail closed with ErrLocalRunnerUnavailable.
	if _, _, err := RunLocalCheckViaSocket(ctx, sockPath, "other.example.com:443", "tok_local_ci_secret", wsDir, workflowspec.ExecSpec{Name: "unit", Run: "go test ./..."}); !errors.Is(err, ErrLocalRunnerUnavailable) {
		t.Fatalf("server mismatch err = %v, want ErrLocalRunnerUnavailable", err)
	}
	if _, _, err := RunLocalCheckViaSocket(ctx, sockPath, "api.gitslice.io:443", "tok_wrong", wsDir, workflowspec.ExecSpec{Name: "unit", Run: "go test ./..."}); !errors.Is(err, ErrLocalRunnerUnavailable) {
		t.Fatalf("token mismatch err = %v, want ErrLocalRunnerUnavailable", err)
	}

	// 2. Valid request executes through runner and preserves container metadata.
	res, daemonID, err := RunLocalCheckViaSocket(ctx, sockPath, "api.gitslice.io:443", "tok_local_ci_secret", wsDir, workflowspec.ExecSpec{
		Name:  "unit",
		Run:   "go test ./...",
		Image: "golang:1.24",
	})
	if err != nil {
		t.Fatalf("RunLocalCheckViaSocket: %v", err)
	}
	if daemonID != "agent_local_t420" {
		t.Fatalf("daemonID = %q, want agent_local_t420", daemonID)
	}
	if res.Status != "passed" || res.Runtime != "container" || res.DockerfileHash != "sha256:abcdef" || !res.Cached || res.Log != "ran in "+wsDir {
		t.Fatalf("unexpected result: %+v", res)
	}

	// 3. Concurrent requests respect CheckSlots (cap=1).
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, _, rerr := RunLocalCheckViaSocket(ctx, sockPath, "api.gitslice.io:443", "tok_local_ci_secret", wsDir, workflowspec.ExecSpec{
				Name: "slow",
				Run:  "sleep 1",
			})
			errCh <- rerr
		}()
	}
	for i := 0; i < 2; i++ {
		if rerr := <-errCh; rerr != nil {
			t.Fatalf("concurrent run %d: %v", i, rerr)
		}
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("maxInFlight = %d, want 1 (CheckSlots cap)", got)
	}

	// 4. Client context cancellation cancels the running check on the daemon immediately.
	hangCtx, hangCancel := context.WithCancel(ctx)
	hangDone := make(chan error, 1)
	go func() {
		_, _, herr := RunLocalCheckViaSocket(hangCtx, sockPath, "api.gitslice.io:443", "tok_local_ci_secret", wsDir, workflowspec.ExecSpec{
			Name: "hang",
			Run:  "sleep 60",
		})
		hangDone <- herr
	}()
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hang check to start")
	}
	hangCancel()
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for daemon check context to cancel on disconnect")
	}
	if herr := <-hangDone; !errors.Is(herr, context.Canceled) {
		t.Fatalf("canceled client err = %v, want context.Canceled", herr)
	}

	// 5. EventsOnly daemon returns ErrLocalRunnerUnavailable so callers fall back cleanly.
	d.EventsOnly = true
	if _, _, err := RunLocalCheckViaSocket(ctx, sockPath, "api.gitslice.io:443", "tok_local_ci_secret", wsDir, workflowspec.ExecSpec{Name: "unit", Run: "echo ok"}); !errors.Is(err, ErrLocalRunnerUnavailable) {
		t.Fatalf("events-only daemon err = %v, want ErrLocalRunnerUnavailable", err)
	}
}
