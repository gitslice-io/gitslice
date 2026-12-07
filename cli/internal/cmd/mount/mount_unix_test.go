//go:build linux || darwin

package mount

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
)

func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	base := "/tmp"
	if _, err := os.Stat(base); err != nil {
		base = ""
	}
	dir, err := os.MkdirTemp(base, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func setupUnixMountFixture(t *testing.T) (fakeApp, Deps, mountd.Record) {
	t.Helper()
	home := t.TempDir()
	runDir := shortTempDir(t, "gscli-")
	mountDir := filepath.Join(t.TempDir(), "mnt")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := mountd.NewID()
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"XDG_RUNTIME_DIR": runDir}
	app := newFakeApp(t, home, mountDir, env)
	deps := Deps{Home: home, Env: env}
	rec := mountd.Record{
		ID:            id,
		Account:       "acme",
		Slice:         "app",
		MountPath:     mountDir,
		BaseCommit:    "commit-1",
		Files:         2,
		IncludedPaths: []string{"/acme/app"},
	}
	if err := WriteRecord(app, deps, rec); err != nil {
		t.Fatal(err)
	}
	return app, deps, rec
}

func TestMountSupervisorAttachRejectsTraversal(t *testing.T) {
	home := t.TempDir()
	app := newFakeApp(t, home, home, nil)
	deps := Deps{Home: home}
	sup := mountd.NewSupervisor(context.Background(), MountEnv(app, deps, context.Background()), io.Discard)
	reply := sup.Attach("../../etc/passwd")
	if reply.ErrorCode != "invalid_workspace_id" {
		t.Fatalf("Supervisor.Attach traversal reply = %+v, want invalid_workspace_id", reply)
	}
}

func TestMountRuntimeDirAndSocketSecurity(t *testing.T) {
	shortHome := shortTempDir(t, "gshome-")
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("HOME", shortHome)

	app := newFakeApp(t, shortHome, shortHome, nil)
	deps := Deps{}

	gotRun := RuntimeDir(app, deps)
	wantRun := filepath.Join(shortHome, ".gitslice", "run")
	if gotRun != wantRun {
		t.Fatalf("RuntimeDir() = %q, want %q", gotRun, wantRun)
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

	t.Setenv("XDG_RUNTIME_DIR", gotRun)
	id, err := mountd.NewID()
	if err != nil {
		t.Fatal(err)
	}
	listener, cleanup := ListenControl(app, deps, id)
	if listener == nil {
		t.Fatal("ListenControl returned nil listener")
	}
	defer cleanup()

	sockInfo, err := os.Lstat(ControlPath(app, deps, id))
	if err != nil {
		t.Fatal(err)
	}
	if sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("control socket mode = %04o, want 0600", sockInfo.Mode().Perm())
	}

	go mountd.ServeMountControl(listener, func(req mountd.ControlRequest) mountd.ControlReply {
		return mountd.ControlReply{PID: os.Getpid(), BaseCommit: "commit-ok"}
	})
	reply, err := CallDaemon(app, deps, id, mountd.ControlRequest{Op: "status"})
	if err != nil {
		t.Fatalf("CallDaemon failed: %v", err)
	}
	if reply.BaseCommit != "commit-ok" {
		t.Fatalf("reply.BaseCommit = %q, want commit-ok", reply.BaseCommit)
	}
}

func TestMountRestartWhenNoSupervisorRunning(t *testing.T) {
	home := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")
	env := map[string]string{"XDG_RUNTIME_DIR": runDir}
	app := newFakeApp(t, home, home, env)
	deps := Deps{Home: home, Env: env}

	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "restart"}); err != nil {
		t.Fatalf("gs mount restart failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "no mount supervisor is running") {
		t.Fatalf("unexpected stdout: %q", app.stdout.String())
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "restart", "--json"}); err != nil {
		t.Fatalf("gs mount restart --json failed: %v", err)
	}
	var out RestartOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid json %q: %v", app.stdout.String(), err)
	}
	if out.Restarted || out.Message != "no mount supervisor is running" {
		t.Fatalf("unexpected json output: %+v", out)
	}
}

func TestMountTopCLITextJSONSortIntervalAndErrors(t *testing.T) {
	app, deps, rec := setupUnixMountFixture(t)

	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "top", rec.MountPath}); !clibase.IsUserErrorCode(err, "not_mounted") {
		t.Fatalf("unmounted mount top err = %v, want not_mounted", err)
	}
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "top", "--sort", "bogus"}); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("invalid sort err = %v, want invalid_args", err)
	}
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "top", "--interval", "-1s"}); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("negative interval err = %v, want invalid_args", err)
	}

	listener, cleanup := ListenControl(app, deps, rec.ID)
	if listener == nil {
		t.Fatal("ListenControl returned nil")
	}
	defer cleanup()

	var topCalls atomic.Int32
	go mountd.ServeMountControl(listener, func(req mountd.ControlRequest) mountd.ControlReply {
		if req.Op != "top" {
			return mountd.ControlReply{Error: "unexpected op " + req.Op}
		}
		topCalls.Add(1)
		return mountd.ControlReply{
			PID: 4242,
			Processes: []mountd.ProcessAccessStat{
				{PID: 10, Process: "rg", Opens: 100, Fetches: 5, CacheHits: 95, FetchedBytes: 2048, LastPath: "/acme/app/a.go"},
				{PID: 20, Process: "go", Opens: 20, Fetches: 12, CacheHits: 8, FetchedBytes: 1024, LastPath: "/acme/app/b.go"},
				{PID: 30, Process: "clang", Opens: 4, Fetches: 2, CacheHits: 2, FetchedBytes: 512000, Errors: 1, LastPath: "/acme/app/c.o"},
			},
			InFlight: []mountd.InFlightOp{
				{PID: 20, Process: "go", Op: "fetch", Path: "/acme/app/big.go", DurationMs: 42},
			},
		}
	})

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "top", rec.MountPath}); err != nil {
		t.Fatalf("mount top text failed: %v", err)
	}
	for _, want := range []string{"daemon pid 4242", "go", "rg", "clang", "In-flight (1):", "/acme/app/big.go"} {
		if !strings.Contains(app.stdout.String(), want) {
			t.Fatalf("mount top text missing %q:\n%s", want, app.stdout.String())
		}
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "top", rec.MountPath, "--json", "--sort", "bytes"}); err != nil {
		t.Fatalf("mount top --json --sort bytes failed: %v", err)
	}
	var got TopOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(got.Processes) != 3 || got.Processes[0].PID != 30 || got.Processes[1].PID != 10 || got.Processes[2].PID != 20 {
		t.Fatalf("sorted by bytes order = %+v, want [30, 10, 20]", got.Processes)
	}

	app.stdout.Reset()
	beforeCalls := topCalls.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := runTestCommand(t, app, deps, ctx, []string{"mount", "top", rec.MountPath, "--json", "--interval", "20ms"}); err != nil {
		t.Fatalf("mount top --interval failed: %v", err)
	}
	if delta := topCalls.Load() - beforeCalls; delta < 2 {
		t.Fatalf("expected at least 2 interval polls, got %d", delta)
	}
}

func TestMountChangesCLITextJSONSinceAndErrors(t *testing.T) {
	app, deps, rec := setupUnixMountFixture(t)

	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "changes", rec.MountPath}); !clibase.IsUserErrorCode(err, "not_mounted") {
		t.Fatalf("unmounted mount changes err = %v, want not_mounted", err)
	}

	listener, cleanup := ListenControl(app, deps, rec.ID)
	if listener == nil {
		t.Fatal("ListenControl returned nil")
	}
	defer cleanup()

	ts := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	var lastSince atomic.Uint64
	go mountd.ServeMountControl(listener, func(req mountd.ControlRequest) mountd.ControlReply {
		if req.Op != "changes" {
			return mountd.ControlReply{Error: "unexpected op " + req.Op}
		}
		lastSince.Store(req.Since)
		return mountd.ControlReply{
			CurrentSeq: 15,
			Truncated:  req.Since == 1,
			Events: []mountd.ChangeEvent{
				{Seq: 14, Time: ts, Op: "write", Path: "/acme/app/main.go"},
				{Seq: 15, Time: ts.Add(time.Second), Op: "rename", Path: "/acme/app/new.go", OldPath: "/acme/app/old.go"},
			},
		}
	})

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "changes", rec.MountPath, "--since", "1"}); err != nil {
		t.Fatalf("mount changes text failed: %v", err)
	}
	if lastSince.Load() != 1 {
		t.Fatalf("daemon saw since=%d, want 1", lastSince.Load())
	}
	for _, want := range []string{"wrapped since sequence 1", "/acme/app/main.go", "/acme/app/old.go -> /acme/app/new.go", "current sequence: 15"} {
		if !strings.Contains(app.stdout.String(), want) {
			t.Fatalf("mount changes output missing %q:\n%s", want, app.stdout.String())
		}
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "changes", rec.MountPath, "--since", "10", "--json"}); err != nil {
		t.Fatalf("mount changes --json failed: %v", err)
	}
	var got ChangesOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got.CurrentSeq != 15 || got.Truncated || len(got.Events) != 2 || got.Events[1].OldPath != "/acme/app/old.go" {
		t.Fatalf("unexpected changes JSON: %+v", got)
	}
}

func TestMountRedirectCLILiveDaemon(t *testing.T) {
	app, deps, rec := setupUnixMountFixture(t)

	listener, cleanup := ListenControl(app, deps, rec.ID)
	if listener == nil {
		t.Fatal("ListenControl returned nil")
	}
	defer cleanup()

	var current []mountd.RedirectStatus
	go mountd.ServeMountControl(listener, func(req mountd.ControlRequest) mountd.ControlReply {
		switch req.Op {
		case "redirect_apply":
			if req.Redirect != nil {
				current = []mountd.RedirectStatus{{
					Path:          req.Redirect.Path,
					Type:          req.Redirect.Type,
					EffectiveType: mountd.RedirectTypeSymlink,
					Target:        mountd.ResolveRedirectTarget(MountsRoot(app, deps), rec.ID, *req.Redirect),
					State:         mountd.RedirectStateOK,
				}}
			}
			return mountd.ControlReply{PID: os.Getpid(), Redirects: current}
		case "redirect_list":
			return mountd.ControlReply{PID: os.Getpid(), Redirects: current}
		case "redirect_remove":
			current = nil
			return mountd.ControlReply{PID: os.Getpid(), Redirects: current}
		default:
			return mountd.ControlReply{Error: "unexpected op " + req.Op}
		}
	})

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "redirect", "add", "acme/app/target", "--type", "auto", "--json"}); err != nil {
		t.Fatalf("live redirect add failed: %v", err)
	}
	var added RedirectChangeOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &added); err != nil {
		t.Fatalf("invalid live add JSON: %v", err)
	}
	if !added.Mounted || added.Redirect == nil || added.Redirect.State != mountd.RedirectStateOK {
		t.Fatalf("unexpected live add output: %+v", added)
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "redirect", "fixup", rec.MountPath, "--json"}); err != nil {
		t.Fatalf("live redirect fixup failed: %v", err)
	}
	var listed RedirectListOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &listed); err != nil {
		t.Fatalf("invalid live fixup JSON: %v", err)
	}
	if !listed.Mounted || len(listed.Redirects) != 1 || listed.Redirects[0].Path != "acme/app/target" {
		t.Fatalf("unexpected live fixup output: %+v", listed)
	}

	app.stdout.Reset()
	if err := runTestCommand(t, app, deps, context.Background(), []string{"mount", "redirect", "remove", "acme/app/target", "--json"}); err != nil {
		t.Fatalf("live redirect remove failed: %v", err)
	}
}

func TestRunRestoreAllClearsConflicts(t *testing.T) {
	app, deps, rec := setupUnixMountFixture(t)
	gsDir := filepath.Join(rec.MountPath, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(gsDir, "slice.json"), workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(gsDir, "lazy.json"), LazyMarker{ID: rec.ID}, 0o644); err != nil {
		t.Fatal(err)
	}
	conflictsPath := filepath.Join(gsDir, "conflicts.json")
	if err := workspace.WriteJSONFile(conflictsPath, workspace.ConflictState{OldBaseCommitID: "c1", NewBaseCommitID: "c2"}, 0o644); err != nil {
		t.Fatal(err)
	}

	listener, cleanup := ListenControl(app, deps, rec.ID)
	if listener == nil {
		t.Fatal("ListenControl returned nil")
	}
	defer cleanup()
	go mountd.ServeMountControl(listener, func(req mountd.ControlRequest) mountd.ControlReply {
		return mountd.ControlReply{PID: os.Getpid(), Changed: 1}
	})

	if err := RunRestore(app, deps, context.Background(), clibase.Options{}, nil, true); err != nil {
		t.Fatalf("RunRestore --all failed: %v", err)
	}
	if _, err := os.Stat(conflictsPath); !os.IsNotExist(err) {
		t.Fatalf("expected conflicts.json to be removed, stat err = %v", err)
	}
}
