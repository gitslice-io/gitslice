package auto

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/runnerd"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/checks"
	"google.golang.org/grpc"
)

type localCIStubApp struct {
	home string
	cfg  workspace.UserConfig
	env  map[string]string
}

func (a *localCIStubApp) Stdin() io.Reader  { return strings.NewReader("") }
func (a *localCIStubApp) Stdout() io.Writer { return io.Discard }
func (a *localCIStubApp) Stderr() io.Writer { return io.Discard }
func (a *localCIStubApp) Cwd() string       { return a.home }
func (a *localCIStubApp) HomeDir() string   { return a.home }
func (a *localCIStubApp) UserConfigPath() string {
	return filepath.Join(a.home, ".gitslice", "config.json")
}
func (a *localCIStubApp) Version() string                               { return "dev" }
func (a *localCIStubApp) Getenv(key string) string                      { return a.env[key] }
func (a *localCIStubApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *localCIStubApp) ReadUserConfig() (workspace.UserConfig, error) { return a.cfg, nil }
func (a *localCIStubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.cfg, nil
}
func (a *localCIStubApp) WriteUserConfig(cfg workspace.UserConfig) error { a.cfg = cfg; return nil }
func (a *localCIStubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, os.ErrNotExist
}
func (a *localCIStubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *localCIStubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *localCIStubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, nil
}
func (a *localCIStubApp) WriteJSONOutput(clibase.Options, any) error { return nil }

func TestMaterializeCleanLocalCISnapshotIsolatesUntrackedAndMutations(t *testing.T) {
	wsRoot := t.TempDir()
	mustWrite := func(rel, body string, perm os.FileMode) {
		t.Helper()
		full := filepath.Join(wsRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), perm); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(".gs/state.json", `{"base_commit_id":"sha256:abc"}`, 0o600)
	mustWrite(".git/HEAD", "ref: refs/heads/main\n", 0o644)
	mustWrite("acme/web/.gitignore", "node_modules\ndist/\n.env\n", 0o644)
	mustWrite("acme/web/.gitslice/Dockerfile", "FROM node:22\n", 0o644)
	mustWrite("acme/web/src/app.ts", "export const v = 2;\n", 0o644)
	mustWrite("acme/web/node_modules/pkg/index.js", "ignored\n", 0o644)
	mustWrite("acme/web/dist/bundle.js", "ignored\n", 0o644)
	mustWrite("acme/web/.env", "SECRET=do-not-leak\n", 0o600)

	ws := workspace.Config{Account: "acme", Slice: "web", IncludedPaths: []string{"/acme/web"}}
	snapDir, depWarnings, cleanup, err := materializeCleanLocalCISnapshot(wsRoot, ws)
	if err != nil {
		t.Fatalf("materializeCleanLocalCISnapshot: %v", err)
	}
	defer cleanup()
	if len(depWarnings) != 0 {
		t.Fatalf("expected no untracked dependency warnings when node_modules is .gitignore'd, got %v", depWarnings)
	}

	// Tracked/non-ignored files exist in snapshot.
	for _, want := range []string{
		"acme/web/.gitignore",
		"acme/web/.gitslice/Dockerfile",
		"acme/web/src/app.ts",
	} {
		if _, err := os.Stat(filepath.Join(snapDir, filepath.FromSlash(want))); err != nil {
			t.Fatalf("snapshot missing %s: %v", want, err)
		}
	}
	// .gs, .git, and .gitignore'd paths must NOT leak into snapshot.
	for _, forbidden := range []string{
		".gs",
		".git",
		"acme/web/node_modules",
		"acme/web/dist",
		"acme/web/.env",
	} {
		if _, err := os.Stat(filepath.Join(snapDir, filepath.FromSlash(forbidden))); !os.IsNotExist(err) {
			t.Fatalf("snapshot unexpectedly contains %s (err=%v)", forbidden, err)
		}
	}

	// Mutations inside the snapshot (including read-only outputs) never dirty wsRoot,
	// and cleanup removes them cleanly.
	roDir := filepath.Join(snapDir, "acme", "web", "out")
	if err := os.MkdirAll(roDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "artifact.txt"), []byte("built"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(roDir, 0o555); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wsRoot, "acme", "web", "out")); !os.IsNotExist(err) {
		t.Fatal("snapshot mutation leaked into live workspace")
	}

	cleanup()
	if _, err := os.Stat(snapDir); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove snapshot dir %s: %v", snapDir, err)
	}
}

func TestMaterializeCleanLocalCISnapshotNestedGitignoreAndUntrackedDepWarning(t *testing.T) {
	wsRoot := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(wsRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(".gs/state.json", `{"base_commit_id":"sha256:abc"}`)
	// Nested .gitignore ignores anchored /node_modules under packages/ui.
	mustWrite("acme/web/packages/ui/.gitignore", "/node_modules/\n")
	mustWrite("acme/web/packages/ui/node_modules/pkg/a.js", "ignored\n")
	mustWrite("acme/web/packages/ui/src/btn.ts", "export const x = 1;\n")
	// Unignored node_modules at acme/web/node_modules (e.g. monorepo root .gitignore outside slice).
	mustWrite("acme/web/node_modules/pkg/b.js", "unignored\n")

	ws := workspace.Config{Account: "acme", Slice: "web", IncludedPaths: []string{"/acme/web"}}
	snapDir, depWarnings, cleanup, err := materializeCleanLocalCISnapshot(wsRoot, ws)
	if err != nil {
		t.Fatalf("materializeCleanLocalCISnapshot: %v", err)
	}
	defer cleanup()

	if _, err := os.Stat(filepath.Join(snapDir, "acme/web/packages/ui/node_modules")); !os.IsNotExist(err) {
		t.Fatalf("nested .gitignore failed to skip packages/ui/node_modules (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(snapDir, "acme/web/packages/ui/src/btn.ts")); err != nil {
		t.Fatalf("expected tracked/non-ignored btn.ts in snapshot: %v", err)
	}
	if len(depWarnings) != 1 || depWarnings[0] != "acme/web/node_modules" {
		t.Fatalf("depWarnings = %v, want [acme/web/node_modules]", depWarnings)
	}
}

func TestExecuteLocalWorkspaceCheckDelegatesIsolatedSnapshotToRunnerSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket local check delegation is disabled on windows")
	}
	tmp, err := os.MkdirTemp("/tmp", "gs-autolci-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })

	wsRoot := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(wsRoot, "acme", "svc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "acme", "svc", ".gitignore"), []byte("ignored.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "acme", "svc", "main.go"), []byte("package svc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "acme", "svc", "ignored.txt"), []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(tmp, "runner.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var seenRoot string
	var sawIgnored bool
	var sawMain bool
	d := runnerd.NewDaemon(ctx, runnerd.HostCallbacks{
		ServerAddr: "api.gitslice.io:443",
		Token:      "tok_runner_1",
	})
	d.DaemonID = "agent_runner_local"
	d.EventsSocket = sockPath
	d.LocalCheckRunner = func(_ context.Context, workspaceRoot string, spec checks.CheckSpec) (checkexec.Result, error) {
		seenRoot = workspaceRoot
		_, mainErr := os.Stat(filepath.Join(workspaceRoot, "acme", "svc", "main.go"))
		sawMain = mainErr == nil
		_, ignErr := os.Stat(filepath.Join(workspaceRoot, "acme", "svc", "ignored.txt"))
		sawIgnored = ignErr == nil
		// Simulate container writing a build artifact inside the snapshot.
		_ = os.WriteFile(filepath.Join(workspaceRoot, "acme", "svc", "build-temp.bin"), []byte("bin"), 0o644)
		return checkexec.Result{
			Status:         "passed",
			ExitCode:       0,
			Summary:        "passed via local runner",
			Runtime:        "container",
			DockerfileHash: "sha256:1234",
		}, nil
	}
	stop := d.StartLocalSocketServer(ctx)
	defer stop()

	app := &localCIStubApp{
		home: tmp,
		cfg: workspace.UserConfig{
			ServerAddr: "api.gitslice.io:443",
			Token:      "tok_runner_1",
		},
		env: map[string]string{
			runnerd.EventsSocketEnv: sockPath,
		},
	}
	ws := workspace.Config{Account: "acme", Slice: "svc", IncludedPaths: []string{"/acme/svc"}}
	res, viaRunner, err := executeLocalWorkspaceCheck(ctx, app, clibase.Options{Format: "text"}, wsRoot, ws, checks.CheckSpec{
		Name:  "svc/unit",
		Run:   "go test ./...",
		Image: "golang:1.24",
	}, nil, false)
	if err != nil {
		t.Fatalf("executeLocalWorkspaceCheck: %v", err)
	}
	if viaRunner != "agent_runner_local" {
		t.Fatalf("viaRunner = %q, want agent_runner_local", viaRunner)
	}
	if res.Status != "passed" || res.Runtime != "container" || res.DockerfileHash != "sha256:1234" {
		t.Fatalf("unexpected res: %+v", res)
	}
	if seenRoot == "" || seenRoot == wsRoot {
		t.Fatalf("expected isolated snapshot dir distinct from wsRoot %q, got %q", wsRoot, seenRoot)
	}
	if !sawMain || sawIgnored {
		t.Fatalf("snapshot contents wrong: sawMain=%t sawIgnored=%t", sawMain, sawIgnored)
	}
	if _, err := os.Stat(filepath.Join(wsRoot, "acme", "svc", "build-temp.bin")); !os.IsNotExist(err) {
		t.Fatal("build-temp.bin leaked into live workspace")
	}
	if _, err := os.Stat(seenRoot); !os.IsNotExist(err) {
		t.Fatalf("snapshot dir %s was not cleaned up after check", seenRoot)
	}
}
