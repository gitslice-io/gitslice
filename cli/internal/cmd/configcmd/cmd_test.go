package configcmd

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc"
)

type stubConfigApp struct {
	home   string
	cfg    workspace.UserConfig
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func (a *stubConfigApp) Stdin() io.Reader  { return strings.NewReader("") }
func (a *stubConfigApp) Stdout() io.Writer { return &a.stdout }
func (a *stubConfigApp) Stderr() io.Writer { return &a.stderr }
func (a *stubConfigApp) Cwd() string       { return a.home }
func (a *stubConfigApp) HomeDir() string   { return a.home }
func (a *stubConfigApp) UserConfigPath() string {
	return filepath.Join(a.home, ".gitslice", "config.json")
}
func (a *stubConfigApp) Version() string                               { return "dev" }
func (a *stubConfigApp) Getenv(string) string                          { return "" }
func (a *stubConfigApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *stubConfigApp) ReadUserConfig() (workspace.UserConfig, error) { return a.cfg, nil }
func (a *stubConfigApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.cfg, nil
}
func (a *stubConfigApp) WriteUserConfig(cfg workspace.UserConfig) error { a.cfg = cfg; return nil }
func (a *stubConfigApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, nil
}
func (a *stubConfigApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubConfigApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *stubConfigApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, nil
}
func (a *stubConfigApp) WriteJSONOutput(clibase.Options, any) error { return nil }

func TestConfigLocalCIResourceKeys(t *testing.T) {
	app := &stubConfigApp{home: t.TempDir()}
	opts := clibase.Options{Format: "text"}

	if err := runSet(app, opts, "local_ci_cpus", "4"); err != nil {
		t.Fatalf("set local_ci_cpus: %v", err)
	}
	if err := runSet(app, opts, "local_ci_memory", "8g"); err != nil {
		t.Fatalf("set local_ci_memory: %v", err)
	}
	if app.cfg.LocalCICPUs != "4" || app.cfg.LocalCIMemory != "8g" {
		t.Fatalf("cfg = (%q, %q), want (4, 8g)", app.cfg.LocalCICPUs, app.cfg.LocalCIMemory)
	}

	app.stdout.Reset()
	if err := runList(app, opts); err != nil {
		t.Fatalf("runList: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "local_ci_cpus: 4") || !strings.Contains(app.stdout.String(), "local_ci_memory: 8g") {
		t.Fatalf("list output missing local_ci_* fields:\n%s", app.stdout.String())
	}

	app.stdout.Reset()
	if err := runGet(app, opts, "local_ci_cpus"); err != nil {
		t.Fatalf("runGet local_ci_cpus: %v", err)
	}
	if strings.TrimSpace(app.stdout.String()) != "4" {
		t.Fatalf("get local_ci_cpus = %q, want 4", app.stdout.String())
	}

	// Invalid values rejected.
	if err := runSet(app, opts, "local_ci_cpus", "abc"); !clibase.IsUserErrorCode(err, "invalid_config_value") {
		t.Fatalf("expected invalid_config_value for bad local_ci_cpus, got %v", err)
	}
	if err := runSet(app, opts, "local_ci_memory", "bad"); !clibase.IsUserErrorCode(err, "invalid_config_value") {
		t.Fatalf("expected invalid_config_value for bad local_ci_memory, got %v", err)
	}

	// "auto" resets back to empty.
	if err := runSet(app, opts, "local_ci_cpus", "auto"); err != nil {
		t.Fatalf("reset local_ci_cpus: %v", err)
	}
	if err := runSet(app, opts, "local_ci_memory", "default"); err != nil {
		t.Fatalf("reset local_ci_memory: %v", err)
	}
	if app.cfg.LocalCICPUs != "" || app.cfg.LocalCIMemory != "" {
		t.Fatalf("expected cleared local_ci_* after reset, got (%q, %q)", app.cfg.LocalCICPUs, app.cfg.LocalCIMemory)
	}
}

func TestConfigLocalCIAndConversationHarnessKeys(t *testing.T) {
	app := &stubConfigApp{home: t.TempDir()}
	opts := clibase.Options{Format: "text"}

	if err := runSet(app, opts, "local_ci", "true"); err != nil {
		t.Fatalf("set local_ci: %v", err)
	}
	if err := runSet(app, opts, "conversation_harness", "agy"); err != nil {
		t.Fatalf("set conversation_harness: %v", err)
	}
	if !app.cfg.LocalCIEnabled() || app.cfg.ConversationHarness != "agy" {
		t.Fatalf("cfg = (local_ci=%v, harness=%q), want (true, agy)", app.cfg.LocalCIEnabled(), app.cfg.ConversationHarness)
	}

	app.stdout.Reset()
	if err := runList(app, opts); err != nil {
		t.Fatalf("runList: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "local_ci: true") || !strings.Contains(app.stdout.String(), "conversation_harness: agy") {
		t.Fatalf("list output missing local_ci/conversation_harness:\n%s", app.stdout.String())
	}

	app.stdout.Reset()
	if err := runGet(app, opts, "local_ci"); err != nil {
		t.Fatalf("runGet local_ci: %v", err)
	}
	if strings.TrimSpace(app.stdout.String()) != "true" {
		t.Fatalf("get local_ci = %q, want true", app.stdout.String())
	}

	if err := runSet(app, opts, "local_ci", "maybe"); !clibase.IsUserErrorCode(err, "invalid_config_value") {
		t.Fatalf("expected invalid_config_value for bad local_ci, got %v", err)
	}
	if err := runSet(app, opts, "conversation_harness", "unknown-tool"); !clibase.IsUserErrorCode(err, "invalid_config_value") {
		t.Fatalf("expected invalid_config_value for bad conversation_harness, got %v", err)
	}

	if err := runSet(app, opts, "local_ci", "auto"); err != nil {
		t.Fatalf("reset local_ci: %v", err)
	}
	if err := runSet(app, opts, "conversation_harness", "auto"); err != nil {
		t.Fatalf("reset conversation_harness: %v", err)
	}
	if app.cfg.LocalCI != nil || app.cfg.ConversationHarness != "" {
		t.Fatalf("expected cleared local_ci and conversation_harness, got (%v, %q)", app.cfg.LocalCI, app.cfg.ConversationHarness)
	}

	if err := runSet(app, opts, "feedback_prompt", "auto"); err != nil {
		t.Fatalf("set feedback_prompt: %v", err)
	}
	if app.cfg.FeedbackPrompt != "auto" {
		t.Fatalf("FeedbackPrompt = %q, want auto", app.cfg.FeedbackPrompt)
	}
	app.stdout.Reset()
	if err := runGet(app, opts, "feedback_prompt"); err != nil {
		t.Fatalf("get feedback_prompt: %v", err)
	}
	if strings.TrimSpace(app.stdout.String()) != "auto" {
		t.Fatalf("get feedback_prompt = %q, want auto", app.stdout.String())
	}
	if err := runSet(app, opts, "feedback_prompt", "bogus"); !clibase.IsUserErrorCode(err, "invalid_config_value") {
		t.Fatalf("expected invalid_config_value for bad feedback_prompt, got %v", err)
	}
	if err := runSet(app, opts, "feedback_prompt", "off"); err != nil {
		t.Fatalf("set feedback_prompt off: %v", err)
	}
	if app.cfg.FeedbackPrompt != "off" {
		t.Fatalf("FeedbackPrompt = %q, want off", app.cfg.FeedbackPrompt)
	}
}
