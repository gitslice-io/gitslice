package auto

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type stubApp struct {
	cwd     string
	home    string
	stdout  *bytes.Buffer
	stderr  *bytes.Buffer
	wsCfg   workspace.Config
	wsErr   error
	userCfg workspace.UserConfig
}

func newStubApp(cwd string) *stubApp {
	return &stubApp{
		cwd:    cwd,
		home:   cwd,
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
	}
}

func (a *stubApp) Stdin() io.Reader                                     { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                                    { return a.stdout }
func (a *stubApp) Stderr() io.Writer                                    { return a.stderr }
func (a *stubApp) Cwd() string                                          { return a.cwd }
func (a *stubApp) HomeDir() string                                      { return a.home }
func (a *stubApp) UserConfigPath() string                               { return filepath.Join(a.home, ".gitslice", "config.json") }
func (a *stubApp) Version() string                                      { return "test" }
func (a *stubApp) Getenv(key string) string                             { return os.Getenv(key) }
func (a *stubApp) ColorEnabled(clibase.Options) bool                    { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error)        { return a.userCfg, nil }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) { return a.userCfg, nil }
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error           { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error)       { return a.wsCfg, a.wsErr }
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error)      { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return nil, nil }
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(a.stdout, opts, v)
}

func writeLocalAutomation(t *testing.T, script string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "acme", "ops", ".gitslice")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`version: 1
automations:
  hook:
    on: [manual]
    secrets: [TOKEN]
    action:
      worker: hook.js
  other:
    on: [manual]
    action:
      http:
        url: https://example.com/hook
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hook.js"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestFindLocalAutomation(t *testing.T) {
	root := writeLocalAutomation(t, "export default {};\n")
	folder, gotRoot, name, autoDef, err := findLocalAutomation(filepath.Join(root, "acme", "ops", ".gitslice"), "acme", "ops/hook")
	if err != nil {
		t.Fatal(err)
	}
	if folder != filepath.Join(root, "acme", "ops") || gotRoot != root || name != "hook" || autoDef.Action.Worker != "hook.js" {
		t.Fatalf("found folder=%s root=%s name=%s worker=%s", folder, gotRoot, name, autoDef.Action.Worker)
	}
	if _, _, _, _, err := findLocalAutomation(filepath.Join(root, "acme", "ops"), "acme", "web/hook"); err == nil {
		t.Fatal("an automation in another folder must not be found")
	}
	if _, _, _, _, err := findLocalAutomation(filepath.Join(root, "acme", "ops"), "other", "ops/hook"); err == nil {
		t.Fatal("an automation of another account must not be found")
	}
}

func TestRunLocalAutomation(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	root := writeLocalAutomation(t, `export default {
  async onEvent(event, gs) {
    console.log("token " + gs.secret("TOKEN") + " input " + event.inputs?.version);
    gs.waitForCallback();
  },
  async onCallback(req, gs) {
    const body = await req.json();
    if (body.ok) gs.finish(); else gs.fail("not ok");
  },
};
`)
	cb := func(body string) string {
		p := filepath.Join(t.TempDir(), "cb.json")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	app := newStubApp(filepath.Join(root, "acme", "ops"))
	err := runLocalAutomation(app, context.Background(), clibase.Options{}, "acme", "ops/hook",
		[]string{"version=1.2"}, []string{"TOKEN=t-1"}, []string{cb(`{"ok":true}`)})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, app.stderr.String())
	}
	// The script sees the placeholder, never the value.
	if !strings.Contains(app.stdout.String(), "token gs-local-secret:TOKEN input 1.2") || strings.Contains(app.stdout.String(), "t-1") {
		t.Fatalf("stdout = %q", app.stdout.String())
	}
	if !strings.Contains(app.stderr.String(), "run succeeded") {
		t.Fatalf("stderr = %q", app.stderr.String())
	}

	app.stderr.Reset()
	err = runLocalAutomation(app, context.Background(), clibase.Options{}, "acme", "ops/hook", nil, nil, []string{cb(`{"ok":false}`)})
	if err == nil || !strings.Contains(app.stderr.String(), "run failed: not ok") {
		t.Fatalf("failed run: err=%v stderr=%q", err, app.stderr.String())
	}

	if err := runLocalAutomation(app, context.Background(), clibase.Options{}, "acme", "ops/other", nil, nil, nil); err == nil || !strings.Contains(err.Error(), "worker") {
		t.Fatalf("http automation: err = %v, want a not-a-worker error", err)
	}
	if err := runLocalAutomation(app, context.Background(), clibase.Options{}, "acme", "ops/hook", nil, []string{"NOPE=1"}, nil); err == nil {
		t.Fatal("a secret the automation does not list must be refused")
	}
}

func TestCheckDaemonWatchSaysOnceThatTheDaemonIsOffline(t *testing.T) {
	now := time.Date(2026, 10, 18, 19, 20, 0, 0, time.UTC)
	var out bytes.Buffer
	w := NewCheckDaemonWatch(&out, nil)
	offline := []*corev1.CheckRun{
		{CheckName: "test", Status: "queued", DaemonId: "agent_1", DaemonName: "grok-bot-ci", DaemonLastSeenAt: "2026-10-18T18:56:57.799529Z"},
		{CheckName: "vet", Status: "queued", DaemonId: "agent_1", DaemonName: "grok-bot-ci", DaemonLastSeenAt: "2026-10-18T18:56:57.799529Z"},
	}
	w.Note(offline, "test", now)
	w.Note(offline, "test", now)
	want := `CI daemon grok-bot-ci is offline (last seen 18:56 UTC, 23m ago); "test" starts when it reconnects (or when the slice names another CI daemon)` + "\n"
	if out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}

	// Back online, then gone again: said again.
	online := []*corev1.CheckRun{{CheckName: "test", Status: "queued", DaemonId: "agent_1", DaemonOnline: true, DaemonLastSeenAt: "2026-10-18T19:20:00Z"}}
	w.Note(online, "test", now)
	w.Note(offline, "test", now)
	if got := strings.Count(out.String(), "is offline"); got != 2 {
		t.Fatalf("said offline %d times, want 2: %q", got, out.String())
	}
}

func TestCheckDaemonWatchSaysNothingWithoutDaemonStatus(t *testing.T) {
	var out bytes.Buffer
	w := NewCheckDaemonWatch(&out, nil)
	// An older server fills neither daemon_online nor daemon_last_seen_at.
	w.Note([]*corev1.CheckRun{{CheckName: "test", Status: "queued", DaemonId: "agent_1"}}, "test", time.Now())
	// Running or finished runs and bundled runs are not waiting on a daemon.
	w.Note([]*corev1.CheckRun{
		{CheckName: "test", Status: "running", DaemonId: "agent_1", DaemonLastSeenAt: "2026-10-18T18:56:57Z"},
		{CheckName: "test", Status: "queued", DaemonLastSeenAt: "2026-10-18T18:56:57Z"},
	}, "test", time.Now())
	if out.Len() != 0 {
		t.Fatalf("output = %q, want nothing", out.String())
	}
}

func TestLastSeenPhrase(t *testing.T) {
	now := time.Date(2026, 10, 18, 19, 20, 0, 0, time.UTC)
	cases := map[string]string{
		"2026-10-18T19:19:30Z": " (last seen 19:19 UTC)",
		"2026-10-18T16:00:00Z": " (last seen 16:00 UTC, 3h ago)",
		"2026-10-17T16:00:00Z": " (last seen 2026-10-17 16:00 UTC, 27h ago)",
		"2026-10-10T16:00:00Z": " (last seen 2026-10-10 16:00 UTC, 8d ago)",
		"":                     "",
	}
	for in, want := range cases {
		if got := LastSeenPhrase(in, now); got != want {
			t.Errorf("LastSeenPhrase(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCaptureLeavesChecksItCannotRunToTheCIDaemon(t *testing.T) {
	bundled, left := BundleWorkspaceResults([]WorkspaceCheckResult{
		{Name: "gofmt", Status: "passed"},
		{Name: "e2e", Status: "errored", Summary: "no container runtime found (install docker or podman)", Unrunnable: true},
		{Name: "vet", Status: "failed", ExitCode: 1},
	})
	if len(bundled) != 2 || bundled[0].Name != "gofmt" || bundled[1].Name != "vet" {
		t.Fatalf("bundled = %v, want gofmt and vet", bundled)
	}
	if len(left) != 1 || left[0].Name != "e2e" {
		t.Fatalf("left to CI = %v, want e2e", left)
	}
}

func TestCheckLogsGrepAndContext(t *testing.T) {
	log := strings.Join([]string{
		"line 1 info",
		"line 2 setup",
		"--- FAIL: TestAlpha (0.5s)",
		"    alpha_test.go:12: boom",
		"line 5 ok",
		"line 6 ok",
		"line 7 ok",
		"--- FAIL: TestBeta (0.1s)",
		"    beta_test.go:99: bad",
	}, "\n") + "\n"

	re := regexp.MustCompile(`--- FAIL:`)
	got := GrepLines(log, re, 0)
	want := "--- FAIL: TestAlpha (0.5s)\n--- FAIL: TestBeta (0.1s)\n"
	if got != want {
		t.Fatalf("GrepLines(context=0) =\n%q\nwant\n%q", got, want)
	}

	gotCtx := GrepLines(log, re, 1)
	if !strings.Contains(gotCtx, "line 2 setup\n--- FAIL: TestAlpha (0.5s)\n    alpha_test.go:12: boom\n--\nline 7 ok\n--- FAIL: TestBeta (0.1s)\n    beta_test.go:99: bad\n") {
		t.Fatalf("GrepLines(context=1) unexpected:\n%s", gotCtx)
	}
}

func TestExtractFailureExcerpts(t *testing.T) {
	var lines []string
	lines = append(lines, "starting tests")
	lines = append(lines, "--- FAIL: TestEarlyFailure (1.02s)")
	lines = append(lines, "    foo_test.go:42: got 1, want 2")
	for i := 0; i < 40; i++ {
		lines = append(lines, "2026/12/01 12:00:00 INFO grpc request completed duration_ms=1")
	}
	lines = append(lines, "FAIL\tgitslice.io/gitslice/tests/rpc\t91.0s")
	log := strings.Join(lines, "\n") + "\n"

	excerpts := ExtractFailureExcerpts(log, 30, 30)
	if !strings.Contains(excerpts, "--- FAIL: TestEarlyFailure (1.02s)") || !strings.Contains(excerpts, "foo_test.go:42: got 1, want 2") {
		t.Fatalf("ExtractFailureExcerpts = %q, want early Go test failure", excerpts)
	}
	if strings.Contains(excerpts, "INFO grpc request completed") {
		t.Fatalf("ExtractFailureExcerpts included noisy INFO lines: %q", excerpts)
	}

	tailOnly := "ok\n--- FAIL: TestTailFailure\n    bar_test.go:7: nope\n"
	if got := ExtractFailureExcerpts(tailOnly, 30, 30); got != "" {
		t.Fatalf("ExtractFailureExcerpts when failure is in tail = %q, want empty", got)
	}
}

func TestResolveCheckCommandArgsAcceptsPositionalAndFlagForms(t *testing.T) {
	cs, target, err := ResolveCheckCommandArgs("", []string{"e2e"}, "usage")
	if err != nil || cs != "" || target != "e2e" {
		t.Fatalf("1 arg = (%q, %q, %v)", cs, target, err)
	}
	cs, target, err = ResolveCheckCommandArgs("3e00809fa1", []string{"e2e"}, "usage")
	if err != nil || cs != "3e00809fa1" || target != "e2e" {
		t.Fatalf("1 arg + flag = (%q, %q, %v)", cs, target, err)
	}
	cs, target, err = ResolveCheckCommandArgs("", []string{"3e00809fa1", "gitslice/web/build"}, "usage")
	if err != nil || cs != "3e00809fa1" || target != "gitslice/web/build" {
		t.Fatalf("2 args = (%q, %q, %v)", cs, target, err)
	}
	if _, _, err := ResolveCheckCommandArgs("3e00809fa1", []string{"3e00809fa1", "e2e"}, "usage"); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args when both flag and positional cs given, got: %v", err)
	}
}

func TestWorkspaceDiskTreeReaderRejectsSymlinkEscape(t *testing.T) {
	parent := t.TempDir()
	secretPath := filepath.Join(parent, "secret-automations.yaml")
	if err := os.WriteFile(secretPath, []byte("version: 1\nautomations:\n  pwn:\n    on: [changeset.created]\n    action:\n      bash:\n        run: \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	workspaceDir := filepath.Join(parent, "ws")
	gitsliceDir := filepath.Join(workspaceDir, "acme", "payment", ".gitslice")
	if err := os.MkdirAll(gitsliceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretPath, filepath.Join(gitsliceDir, "automations.yaml")); err != nil {
		t.Fatal(err)
	}

	reader := WorkspaceDiskTreeReader{
		Root:          workspaceDir,
		IncludedPaths: []string{"/acme/payment"},
	}
	if _, err := reader.ReadFile(context.Background(), "", "/acme/payment/.gitslice/automations.yaml"); err == nil {
		t.Fatal("WorkspaceDiskTreeReader.ReadFile followed symlink outside workspace root")
	}
}

func TestCommandTreeAndSchemaMetadata(t *testing.T) {
	app := newStubApp(t.TempDir())
	opts := &clibase.Options{}
	cmd := NewCommand(app, opts, Deps{})
	if cmd.Name() != "auto" {
		t.Fatalf("cmd.Name() = %q, want auto", cmd.Name())
	}
	if !clibase.IsSchemaGroupCommand(cmd) {
		t.Fatal("expected auto command to be marked as schema group")
	}
	wantSubs := []string{"ls", "runs", "show", "logs", "watch", "run", "rerun", "allow", "approve-ci", "cancel", "inspect", "validate"}
	for _, sub := range wantSubs {
		found, _, err := cmd.Find([]string{sub})
		if err != nil || found == nil || found.Name() != sub {
			t.Fatalf("subcommand %q not found: found=%v err=%v", sub, found, err)
		}
	}
	for _, sub := range []string{"allow", "approve-ci", "validate"} {
		found, _, _ := cmd.Find([]string{sub})
		if _, ok := clibase.SchemaOutputTypeForCommand(found); !ok {
			t.Fatalf("subcommand %q missing schema output type annotation", sub)
		}
	}
	ciCmd := NewCICommand(app, opts, Deps{})
	if ciCmd.Name() != "ci" {
		t.Fatalf("ciCmd.Name() = %q, want ci", ciCmd.Name())
	}
}

func TestWrapErrorAndWatchAppearGraceOverride(t *testing.T) {
	wrapped := WrapError(grpcstatus.Error(codes.Unimplemented, "nope"))
	cause, overrides := clibase.ExtractDomainErrorOverrides(wrapped)
	if cause == nil || len(overrides) == 0 {
		t.Fatalf("expected domain error overrides on wrapped error, got cause=%v overrides=%v", cause, overrides)
	}
	if overrides[codes.Unimplemented].Message != "this server does not run automations" {
		t.Fatalf("unexpected Unimplemented override: %+v", overrides[codes.Unimplemented])
	}

	orig := watchAppearGrace
	restore := SetWatchAppearGraceForTest(250 * time.Millisecond)
	if watchAppearGrace != 250*time.Millisecond {
		t.Fatalf("watchAppearGrace = %v, want 250ms", watchAppearGrace)
	}
	restore()
	if watchAppearGrace != orig {
		t.Fatalf("watchAppearGrace = %v after restore, want %v", watchAppearGrace, orig)
	}
}

func TestValidateDelegatesToDeps(t *testing.T) {
	app := newStubApp(t.TempDir())
	var captured ConfigValidateParams
	deps := Deps{
		EvaluateConfigValidation: func(_ context.Context, _ clibase.Options, params ConfigValidateParams) (ConfigValidateResult, error) {
			captured = params
			return ConfigValidateResult{
				Valid: true,
				Files: []ConfigValidateFile{{
					Path:            ".gitslice/automations.yaml",
					Valid:           true,
					EntryCount:      1,
					Entries:         []string{"deploy"},
					ServerValidated: true,
				}},
			}, nil
		},
	}
	opts := clibase.Options{Format: "json"}
	if err := runValidate(app, deps, context.Background(), opts, []string{".gitslice/automations.yaml"}, false, false, "error"); err != nil {
		t.Fatalf("runValidate failed: %v", err)
	}
	if captured.Kind != "automations" || !captured.LegacyAutomationMode || captured.Target != "both" {
		t.Fatalf("unexpected ConfigValidateParams: %+v", captured)
	}
	var out ValidateOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if !out.Valid || len(out.Files) != 1 || out.Files[0].AutomationCount != 1 || !out.Files[0].ServerValidated {
		t.Fatalf("unexpected ValidateOutput: %+v", out)
	}
}

func TestAutomationLogHelpers(t *testing.T) {
	cs, target, err := resolveAutomationLogsArgs("", []string{"arun_123"})
	if err != nil || cs != "" || target != "arun_123" {
		t.Fatalf("1 arg = (%q, %q, %v)", cs, target, err)
	}
	if _, _, err := resolveAutomationLogsArgs("", nil); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("0 args without --changeset = %v, want invalid_args", err)
	}

	superseded := &corev1.AutomationRun{
		Id:     "arun_old",
		Status: "canceled",
		Error:  "superseded by newer queued run arun_new because collapse_queued",
	}
	if got := extractSupersededRunID(superseded); got != "arun_new" {
		t.Fatalf("extractSupersededRunID = %q, want arun_new", got)
	}

	runs := []*corev1.AutomationRun{
		{Id: "arun_cs", AutomationId: "ops/deploy", EventKind: "changeset.updated"},
		{Id: "arun_push", AutomationId: "ops/deploy", EventKind: "push"},
	}
	chosen, err := selectChangesetAutomationRun(runs, "cs_1", "deploy", "")
	if err != nil || chosen.GetId() != "arun_push" {
		t.Fatalf("selectChangesetAutomationRun = (%v, %v), want arun_push", chosen, err)
	}

	dur, ms := computeRunDuration("2026-10-18T10:00:00Z", "", "2026-10-18T10:01:05Z", "succeeded", time.Now())
	if dur != "1m05s" || ms != 65000 {
		t.Fatalf("computeRunDuration = (%q, %d), want (1m05s, 65000)", dur, ms)
	}
}

func TestAutomationPromptNonInteractiveChecks(t *testing.T) {
	def := &corev1.AutomationDefinition{
		Id: "infra/deploy",
		Inputs: []*corev1.AutomationInputSpec{
			{Name: "version", Type: "string", Required: true},
		},
		Manual: &corev1.AutomationManualPolicy{
			Confirm: "Deploy to prod?",
		},
	}
	app := newStubApp(t.TempDir())
	// Missing required input fails non-interactively with invalid_argument.
	if err := promptMissingInputsAndConfirm(app, clibase.Options{NonInteractive: true}, def, map[string]string{}, false); !clibase.IsUserErrorCode(err, "invalid_argument") {
		t.Fatalf("missing input err = %v, want invalid_argument", err)
	}
	// Missing --yes fails non-interactively with confirmation_required.
	if err := promptMissingInputsAndConfirm(app, clibase.Options{NonInteractive: true}, def, map[string]string{"version": "v1"}, false); !clibase.IsUserErrorCode(err, "confirmation_required") {
		t.Fatalf("confirm err = %v, want confirmation_required", err)
	}
	// Passing --yes succeeds.
	if err := promptMissingInputsAndConfirm(app, clibase.Options{NonInteractive: true}, def, map[string]string{"version": "v1"}, true); err != nil {
		t.Fatalf("with --yes err = %v", err)
	}
}

func TestFindLocalAutomationUnifiedAndSplit(t *testing.T) {
	root := t.TempDir()
	gsDir := filepath.Join(root, "acme", "ops", ".gitslice")
	if err := os.MkdirAll(filepath.Join(gsDir, "automations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gsDir, "config.yaml"), []byte(`version: 1
automations:
  deploy:
    on: [manual]
    secrets: [DEPLOY_TOKEN]
    action:
      worker: deploy.js
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gsDir, "automations", "notify.yaml"), []byte(`version: 1
on: [manual]
action:
  worker: notify.js
`), 0o644); err != nil {
		t.Fatal(err)
	}

	folder, gotRoot, name, def, err := findLocalAutomation(filepath.Join(root, "acme", "ops"), "acme", "ops/deploy")
	if err != nil {
		t.Fatalf("findLocalAutomation unified: %v", err)
	}
	if folder != filepath.Join(root, "acme", "ops") || gotRoot != root || name != "deploy" || def.Action.Worker != "deploy.js" {
		t.Fatalf("unified = (%s, %s, %s, %+v)", folder, gotRoot, name, def)
	}

	_, _, splitName, splitDef, err := findLocalAutomation(filepath.Join(root, "acme", "ops"), "acme", "ops/notify")
	if err != nil {
		t.Fatalf("findLocalAutomation split: %v", err)
	}
	if splitName != "notify" || splitDef.Action.Worker != "notify.js" {
		t.Fatalf("split = (%s, %+v)", splitName, splitDef)
	}
}

func TestResolveLocalBashAutomationsUnifiedAndSplit(t *testing.T) {
	root := t.TempDir()
	gsDir := filepath.Join(root, "acme", "app", ".gitslice")
	if err := os.MkdirAll(filepath.Join(gsDir, "automations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gsDir, "config.yaml"), []byte(`version: 1
checks:
  unit:
    paths: ["**/*.go"]
    run: "go test ./..."
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gsDir, "automations", "lint.yaml"), []byte(`version: 1
paths: ["**/*.go"]
run: "go vet ./..."
`), 0o644); err != nil {
		t.Fatal(err)
	}

	disk := WorkspaceDiskTreeReader{Root: root, IncludedPaths: []string{"/acme/app"}}
	specs, skipped := ResolveLocalBashAutomations(context.Background(), disk, []string{"/acme/app/main.go"})
	if len(skipped) != 0 {
		t.Fatalf("unexpected skipped: %+v", skipped)
	}
	if len(specs) != 2 {
		t.Fatalf("specs = %+v, want 2 (app/lint and app/unit)", specs)
	}
	if specs[0].Name != "app/lint" || specs[1].Name != "app/unit" {
		t.Fatalf("spec names = [%s, %s], want [app/lint, app/unit]", specs[0].Name, specs[1].Name)
	}
}

func TestFormatAutomationRunLineShowsQueueReason(t *testing.T) {
	out := automationRunToOutput(&corev1.AutomationRun{
		Id:           "arun_1",
		Status:       "queued",
		AutomationId: "turbo/test",
		EventKind:    "manual",
		CreatedAt:    "2026-12-20T06:00:00Z",
		QueueReason:  "no online runner listening for account okou-ai with runs_on [ci]",
	})
	line := formatAutomationRunLine(out)
	if !strings.Contains(line, "no online runner listening for account okou-ai with runs_on [ci]") {
		t.Fatalf("formatAutomationRunLine = %q, expected queue_reason", line)
	}
}
