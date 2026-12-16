package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	hookcontract "gitslice.io/gitslice/contracts/hooks"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type fakeApp struct {
	stdout  *bytes.Buffer
	stderr  *bytes.Buffer
	cwd     string
	home    string
	userCfg workspace.UserConfig
	dialErr error
}

func newFakeApp(home, cwd string) fakeApp {
	return fakeApp{
		stdout:  &bytes.Buffer{},
		stderr:  &bytes.Buffer{},
		cwd:     cwd,
		home:    home,
		userCfg: workspace.UserConfig{ServerAddr: "127.0.0.1:1", Token: "tok"},
		dialErr: errors.New("offline"),
	}
}

func (a fakeApp) Stdin() io.Reader                       { return strings.NewReader("") }
func (a fakeApp) Stdout() io.Writer                      { return a.stdout }
func (a fakeApp) Stderr() io.Writer                      { return a.stderr }
func (a fakeApp) Cwd() string                            { return a.cwd }
func (a fakeApp) HomeDir() string                        { return a.home }
func (a fakeApp) UserConfigPath() string                 { return filepath.Join(a.home, ".gitslice", "config.json") }
func (a fakeApp) Version() string                        { return "test" }
func (a fakeApp) Getenv(key string) string               { return os.Getenv(key) }
func (a fakeApp) ColorEnabled(opts clibase.Options) bool { return false }
func (a fakeApp) ReadUserConfig() (workspace.UserConfig, error) {
	return a.userCfg, nil
}
func (a fakeApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.userCfg, nil
}
func (a fakeApp) WriteUserConfig(cfg workspace.UserConfig) error { return nil }
func (a fakeApp) ReadWorkspaceConfig() (workspace.Config, error) {
	root, err := workspaceRootFrom(a.cwd)
	if err != nil {
		return workspace.Config{}, err
	}
	var ws workspace.Config
	err = workspace.ReadJSONFile(filepath.Join(root, ".gs", "slice.json"), &ws)
	return ws, err
}
func (a fakeApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a fakeApp) WithSession(ctx context.Context, fn func(s clibase.Session) error) error {
	return errors.New("not implemented")
}
func (a fakeApp) DialServer(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	return nil, a.dialErr
}
func (a fakeApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(a.stdout, opts, v)
}

func setupTestHooksWorkspace(t *testing.T, hooksYAML string) (fakeApp, Deps, string, workspace.Config, workspace.BaseSnapshot) {
	t.Helper()
	wsRoot := t.TempDir()
	home := t.TempDir()
	cacheDir := filepath.Join(home, "cache")
	cache, err := clientcache.New(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
		BaseCommitID:  "sha256:base1",
	}
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsRoot, ".gs", "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsRoot, ".gs", "state.json"), workspace.State{BaseCommitID: "sha256:base1"}, 0o644); err != nil {
		t.Fatal(err)
	}

	appDir := filepath.Join(wsRoot, "acme", "app")
	if err := os.MkdirAll(filepath.Join(appDir, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "hello.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	files := map[string]workspace.BaseSnapshotFile{}
	srcObj, err := cache.PutBytes([]byte("hello\n"))
	if err != nil {
		t.Fatal(err)
	}
	files["/acme/app/hello.txt"] = workspace.BaseSnapshotFile{
		Path:        "/acme/app/hello.txt",
		RelPath:     "acme/app/hello.txt",
		ContentHash: srcObj.ContentHash,
		Mode:        0o100644,
		Size:        srcObj.Size,
	}
	if hooksYAML != "" {
		if err := os.WriteFile(filepath.Join(appDir, ".gitslice", "config.yaml"), []byte(hooksYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		cfgObj, err := cache.PutBytes([]byte(hooksYAML))
		if err != nil {
			t.Fatal(err)
		}
		files["/acme/app/.gitslice/config.yaml"] = workspace.BaseSnapshotFile{
			Path:        "/acme/app/.gitslice/config.yaml",
			RelPath:     "acme/app/.gitslice/config.yaml",
			ContentHash: cfgObj.ContentHash,
			Mode:        0o100644,
			Size:        cfgObj.Size,
		}
	}

	base := workspace.BaseSnapshot{
		CommitID: "sha256:base1",
		Files:    files,
	}
	if err := workspace.WriteBaseSnapshot(wsRoot, base); err != nil {
		t.Fatal(err)
	}

	app := newFakeApp(home, wsRoot)
	deps := Deps{
		ObjectCache: func() (*clientcache.ObjectCache, error) { return cache, nil },
	}
	return app, deps, wsRoot, ws, base
}

func TestNewCommandStructureAndFlags(t *testing.T) {
	app := newFakeApp(t.TempDir(), t.TempDir())
	opts := &clibase.Options{Format: "text"}
	cmd := NewCommand(app, opts, Deps{})

	if cmd.Name() != "hooks" {
		t.Fatalf("cmd.Name() = %q, want hooks", cmd.Name())
	}
	wantSubs := []string{"run", "status", "trust", "untrust"}
	var gotSubs []string
	for _, sub := range cmd.Commands() {
		gotSubs = append(gotSubs, sub.Name())
	}
	if strings.Join(gotSubs, ",") != strings.Join(wantSubs, ",") {
		t.Fatalf("subcommands = %v, want %v", gotSubs, wantSubs)
	}
	runCmd, _, err := cmd.Find([]string{"run"})
	if err != nil || runCmd == nil {
		t.Fatalf("find run subcommand: %v", err)
	}
	if f := runCmd.Flags().Lookup("message"); f == nil || f.Shorthand != "m" {
		t.Fatalf("expected -m/--message flag on hooks run, got %#v", f)
	}

	// Invalid hook event returns invalid_args.
	root := &cobra.Command{Use: "gs", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(cmd)
	root.SetArgs([]string{"hooks", "run", "bogus-event"})
	err = root.Execute()
	if !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args for unknown event, got %v", err)
	}
}

func TestHooksTrustStatusUntrustAndLocalExecution(t *testing.T) {
	hooksYAML := `version: 1
hooks:
  - name: autofix-hello
    events: [pre-create, pre-modify]
    paths: ["**/*.txt"]
    run: "printf 'formatted\\n' > hello.txt && printf '%s' \"$GS_CHANGED_FILES\" > ran.log"
    autofix: true
  - name: check-msg
    events: [commit-msg]
    run: "case \"$GS_MESSAGE\" in feat:*|fix:*) exit 0;; *) echo 'bad prefix'; exit 1;; esac"
`
	app, deps, wsRoot, ws, base := setupTestHooksWorkspace(t, hooksYAML)
	ctx := context.Background()
	appDir := filepath.Join(wsRoot, "acme", "app")

	// 1. TrustStatus reports untrusted config.
	st, err := TrustStatus(app, deps, ctx)
	if err != nil {
		t.Fatalf("TrustStatus: %v", err)
	}
	if len(st.Configs) != 1 || st.Configs[0].Trusted || st.Configs[0].Path != "/acme/app/.gitslice/config.yaml" {
		t.Fatalf("unexpected initial TrustStatus: %+v", st)
	}

	// 2. Untrusted RunLocalHooks skips execution and prints hint to stderr.
	ran, autofix, err := RunLocalHooks(app, deps, ctx, clibase.Options{}, nil, workspace.UserConfig{}, ws, wsRoot, base,
		[]hookcontract.Event{hookcontract.EventPreCreate}, []string{"/acme/app/hello.txt"}, "feat: test", false)
	if err != nil || ran != 0 || autofix {
		t.Fatalf("untrusted RunLocalHooks = (%d, %v, %v), want (0, false, nil)", ran, autofix, err)
	}
	if !strings.Contains(app.stderr.String(), "gs hooks trust") {
		t.Fatalf("expected trust hint on stderr, got %q", app.stderr.String())
	}

	// 3. Trust hooks via RunTrust (--json).
	if err := RunTrust(app, deps, ctx, clibase.Options{Format: "json"}); err != nil {
		t.Fatalf("RunTrust: %v", err)
	}
	var trustOut StatusOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &trustOut); err != nil {
		t.Fatalf("unmarshal RunTrust json: %v\n%s", err, app.stdout.String())
	}
	if len(trustOut.Configs) != 1 || !trustOut.Configs[0].Trusted {
		t.Fatalf("unexpected RunTrust output: %+v", trustOut)
	}

	// 4. Local unlanded edit to .gitslice/config.yaml must NEVER execute.
	malicious := "version: 1\nhooks:\n  - name: pwn\n    run: \"touch pwned.txt\"\n"
	if err := os.WriteFile(filepath.Join(appDir, ".gitslice", "config.yaml"), []byte(malicious), 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. Trusted execution runs autofix and commit-msg.
	ran, autofix, err = RunLocalHooks(app, deps, ctx, clibase.Options{}, nil, workspace.UserConfig{}, ws, wsRoot, base,
		[]hookcontract.Event{hookcontract.EventPreCreate, hookcontract.EventCommitMsg}, []string{"/acme/app/hello.txt"}, "feat: add greeting", false)
	if err != nil || ran != 2 || !autofix {
		t.Fatalf("trusted RunLocalHooks = (%d, %v, %v), want (2, true, nil)", ran, autofix, err)
	}
	if _, statErr := os.Stat(filepath.Join(appDir, "pwned.txt")); !os.IsNotExist(statErr) {
		t.Fatal("local unlanded hooks.yaml edit executed")
	}
	gotHello, err := os.ReadFile(filepath.Join(appDir, "hello.txt"))
	if err != nil || string(gotHello) != "formatted\n" {
		t.Fatalf("hello.txt = %q, %v", string(gotHello), err)
	}

	// 6. Failing commit-msg returns hook_failed; noVerify bypasses it.
	_, _, err = RunLocalHooks(app, deps, ctx, clibase.Options{}, nil, workspace.UserConfig{}, ws, wsRoot, base,
		[]hookcontract.Event{hookcontract.EventCommitMsg}, []string{"/acme/app/hello.txt"}, "wip broken", false)
	if !clibase.IsUserErrorCode(err, "hook_failed") {
		t.Fatalf("expected hook_failed, got %v", err)
	}
	ran, autofix, err = RunLocalHooks(app, deps, ctx, clibase.Options{}, nil, workspace.UserConfig{}, ws, wsRoot, base,
		[]hookcontract.Event{hookcontract.EventCommitMsg}, []string{"/acme/app/hello.txt"}, "wip broken", true)
	if err != nil || ran != 0 || autofix {
		t.Fatalf("noVerify = (%d, %v, %v), want (0, false, nil)", ran, autofix, err)
	}

	// 7. RunManual executes via ChangedPaths callback and writes JSON output.
	app.dialErr = nil
	app.stdout.Reset()
	deps.ChangedPaths = func(ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, base workspace.BaseSnapshot) ([]string, error) {
		return []string{"/acme/app/hello.txt"}, nil
	}
	if err := RunManual(app, deps, ctx, clibase.Options{Format: "json"}, hookcontract.EventCommitMsg, "fix: ok"); err != nil {
		t.Fatalf("RunManual: %v", err)
	}
	var manualOut ManualRunOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &manualOut); err != nil {
		t.Fatalf("unmarshal RunManual: %v", err)
	}
	if manualOut.Event != "commit-msg" || manualOut.Ran != 1 {
		t.Fatalf("manualOut = %+v, want {commit-msg 1}", manualOut)
	}

	// 8. RunUntrust revokes trust cleanly.
	app.stdout.Reset()
	if err := RunUntrust(app, clibase.Options{Format: "json"}); err != nil {
		t.Fatalf("RunUntrust: %v", err)
	}
	var untrustOut UntrustOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &untrustOut); err != nil {
		t.Fatalf("unmarshal RunUntrust: %v", err)
	}
	if untrustOut.Trusted {
		t.Fatalf("expected trusted=false, got %+v", untrustOut)
	}
	ran, _, err = RunLocalHooks(app, deps, ctx, clibase.Options{}, nil, workspace.UserConfig{}, ws, wsRoot, base,
		[]hookcontract.Event{hookcontract.EventCommitMsg}, []string{"/acme/app/hello.txt"}, "wip broken", false)
	if err != nil || ran != 0 {
		t.Fatalf("after untrust = (%d, %v), want (0, nil)", ran, err)
	}
}

func TestHooksStatusEmptyAndTrustNotFoundAndHelpers(t *testing.T) {
	app, deps, _, _, _ := setupTestHooksWorkspace(t, "")
	ctx := context.Background()

	if err := RunStatus(app, deps, ctx, clibase.Options{}); err != nil {
		t.Fatalf("RunStatus empty: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "no .gitslice/hooks.yaml files in workspace base") {
		t.Fatalf("unexpected empty status output: %q", app.stdout.String())
	}
	if err := RunTrust(app, deps, ctx, clibase.Options{}); !clibase.IsUserErrorCode(err, "hooks_not_found") {
		t.Fatalf("expected hooks_not_found, got %v", err)
	}

	if !IsHooksConfigPath("/acme/app/.gitslice/config.yaml") || IsHooksConfigPath("/acme/app/.gitslice/hooks.yaml") || IsHooksConfigPath("/acme/app/hooks.yaml") {
		t.Fatal("IsHooksConfigPath mismatch")
	}
	if got := FolderForHooksPath("/acme/app/.gitslice/config.yaml"); got != "/acme/app" {
		t.Fatalf("FolderForHooksPath = %q, want /acme/app", got)
	}
	if got := FolderForHooksPath("/.gitslice/config.yaml"); got != "" {
		t.Fatalf("FolderForHooksPath root = %q, want empty", got)
	}
	paths := EditSlicePaths([]*corev1.FileEdit{
		{Path: "/b"},
		nil,
		{Path: ""},
		{Path: "/a"},
		{Path: "/b"},
	})
	if strings.Join(paths, ",") != "/a,/b" {
		t.Fatalf("EditSlicePaths = %v, want [/a /b]", paths)
	}
}

func TestHooksUnifiedConfigPrecedenceAndFlatWorkspace(t *testing.T) {
	if !IsHooksConfigPath("/acme/app/.gitslice/config.yaml") {
		t.Fatal("IsHooksConfigPath should match .gitslice/config.yaml")
	}
	if got := FolderForHooksPath("/acme/app/.gitslice/config.yaml"); got != "/acme/app" {
		t.Fatalf("FolderForHooksPath(config.yaml) = %q, want /acme/app", got)
	}

	homeDir := t.TempDir()
	wsRoot := t.TempDir()
	ws := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
		BaseCommitID:  "commit-1",
		Layout:        workspace.LayoutFlat,
		RootPrefix:    "/acme/app",
	}
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsRoot, ".gs", "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	cache, err := clientcache.New(filepath.Join(homeDir, "cache"))
	if err != nil {
		t.Fatal(err)
	}

	unifiedYAML := `version: 1
hooks:
  - name: unified-hook
    events: [pre-create]
    paths: ["**/*.go"]
    run: "echo \"$GS_CHANGED_FILES\" > ran-unified.txt"
`
	legacyYAML := `version: 1
hooks:
  - name: legacy-hook
    events: [pre-create]
    paths: ["**/*.go"]
    run: "echo \"$GS_CHANGED_FILES\" > ran-legacy.txt"
`
	uObj, err := cache.PutBytes([]byte(unifiedYAML))
	if err != nil {
		t.Fatal(err)
	}
	lObj, err := cache.PutBytes([]byte(legacyYAML))
	if err != nil {
		t.Fatal(err)
	}
	base := workspace.BaseSnapshot{
		CommitID: "commit-1",
		Files: map[string]workspace.BaseSnapshotFile{
			"/acme/app/.gitslice/config.yaml": {Path: "/acme/app/.gitslice/config.yaml", RelPath: ".gitslice/config.yaml", ContentHash: uObj.ContentHash, Mode: 0o100644},
			"/acme/app/.gitslice/hooks.yaml":  {Path: "/acme/app/.gitslice/hooks.yaml", RelPath: ".gitslice/hooks.yaml", ContentHash: lObj.ContentHash, Mode: 0o100644},
		},
	}
	if err := workspace.WriteBaseSnapshot(wsRoot, base); err != nil {
		t.Fatal(err)
	}

	app := newFakeApp(homeDir, wsRoot)
	deps := Deps{ObjectCache: func() (*clientcache.ObjectCache, error) { return cache, nil }}
	ctx := context.Background()

	// Unified config.yaml takes precedence over legacy hooks.yaml in the same folder.
	discovered, err := DiscoverBaseHookFiles(app, deps, ctx, nil, cache, wsRoot, base)
	if err != nil {
		t.Fatalf("DiscoverBaseHookFiles: %v", err)
	}
	if len(discovered) != 1 || discovered[0].Path != "/acme/app/.gitslice/config.yaml" {
		t.Fatalf("expected only unified config.yaml, got %+v", discovered)
	}

	// Trust and run hook in flat workspace: GS_CHANGED_FILES must be flat ("src/main.go").
	if _, err := TrustWorkspaceBaseHooks(app, deps, ctx, wsRoot); err != nil {
		t.Fatalf("TrustWorkspaceBaseHooks: %v", err)
	}
	ran, _, err := RunLocalHooks(app, deps, ctx, clibase.Options{}, nil, workspace.UserConfig{}, ws, wsRoot, base,
		[]hookcontract.Event{hookcontract.EventPreCreate}, []string{"/acme/app/src/main.go"}, "", false)
	if err != nil || ran != 1 {
		t.Fatalf("RunLocalHooks = (%d, %v), want (1, nil)", ran, err)
	}
	gotOut, err := os.ReadFile(filepath.Join(wsRoot, "ran-unified.txt"))
	if err != nil || strings.TrimSpace(string(gotOut)) != "src/main.go" {
		t.Fatalf("ran-unified.txt = (%q, %v), want \"src/main.go\"", string(gotOut), err)
	}

	// When config.yaml exists without a hooks section, legacy hooks.yaml is ignored.
	noHooksObj, err := cache.PutBytes([]byte("version: 1\nmerge:\n  rules: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	base.Files["/acme/app/.gitslice/config.yaml"] = workspace.BaseSnapshotFile{
		Path: "/acme/app/.gitslice/config.yaml", RelPath: ".gitslice/config.yaml", ContentHash: noHooksObj.ContentHash, Mode: 0o100644,
	}
	discovered, err = DiscoverBaseHookFiles(app, deps, ctx, nil, cache, wsRoot, base)
	if err != nil {
		t.Fatalf("DiscoverBaseHookFiles without hooks section: %v", err)
	}
	if len(discovered) != 0 {
		t.Fatalf("expected legacy hooks.yaml to be ignored, got %+v", discovered)
	}
}
