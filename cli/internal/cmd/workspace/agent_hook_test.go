package workspace

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/friction"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc"
)

type stubHookApp struct {
	home   string
	cwd    string
	cfg    workspace.UserConfig
	ws     workspace.Config
	env    map[string]string
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func (a *stubHookApp) Stdin() io.Reader  { return strings.NewReader("{}") }
func (a *stubHookApp) Stdout() io.Writer { return &a.stdout }
func (a *stubHookApp) Stderr() io.Writer { return &a.stderr }
func (a *stubHookApp) Cwd() string       { return a.cwd }
func (a *stubHookApp) HomeDir() string   { return a.home }
func (a *stubHookApp) UserConfigPath() string {
	return filepath.Join(a.home, ".gitslice", "config.json")
}
func (a *stubHookApp) Version() string { return "dev" }
func (a *stubHookApp) Getenv(k string) string {
	return a.env[k]
}
func (a *stubHookApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *stubHookApp) ReadUserConfig() (workspace.UserConfig, error) { return a.cfg, nil }
func (a *stubHookApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.cfg, nil
}
func (a *stubHookApp) WriteUserConfig(cfg workspace.UserConfig) error { a.cfg = cfg; return nil }
func (a *stubHookApp) ReadWorkspaceConfig() (workspace.Config, error) { return a.ws, nil }
func (a *stubHookApp) ResolveCommitLogPath(raw string) (string, error) {
	return raw, nil
}
func (a *stubHookApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *stubHookApp) DialServer(context.Context, string) (*grpc.ClientConn, error) {
	return nil, nil
}
func (a *stubHookApp) WriteJSONOutput(clibase.Options, any) error { return nil }

func TestRunAgentHookStopEmitsFeedbackPromptOnlyOnFriction(t *testing.T) {
	home := t.TempDir()
	app := &stubHookApp{
		home: home,
		cwd:  home,
		ws:   workspace.Config{Account: "gitslice", Slice: "home"},
		env:  map[string]string{},
	}

	// Silent when no friction occurred.
	if err := RunAgentHook(app, clibase.Options{Format: "text"}, "claude", "stop"); err != nil {
		t.Fatal(err)
	}
	if app.stdout.String() != "" {
		t.Fatalf("expected silent stop hook without friction, got %q", app.stdout.String())
	}

	cfgDir := filepath.Dir(app.UserConfigPath())
	wsKey := friction.WorkspaceKey("gitslice/home", home)
	if err := friction.RecordError(cfgDir, wsKey, []string{"auto", "logs", "-f"}, "timeout", "timed out", time.Now()); err != nil {
		t.Fatal(err)
	}

	// Non-stop event stays silent.
	if err := RunAgentHook(app, clibase.Options{Format: "text"}, "claude", "prompt"); err != nil {
		t.Fatal(err)
	}
	if app.stdout.String() != "" {
		t.Fatalf("expected silent prompt hook, got %q", app.stdout.String())
	}

	// feedback_prompt=off stays silent.
	app.cfg.FeedbackPrompt = "off"
	if err := RunAgentHook(app, clibase.Options{Format: "text"}, "claude", "stop"); err != nil {
		t.Fatal(err)
	}
	if app.stdout.String() != "" {
		t.Fatalf("expected silent stop hook when feedback_prompt=off, got %q", app.stdout.String())
	}

	// feedback_prompt=auto emits once, then cooldown suppresses repeat.
	app.cfg.FeedbackPrompt = "auto"
	if err := RunAgentHook(app, clibase.Options{Format: "text"}, "claude", "stop"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(app.stdout.String(), "[gs feedback]") || !strings.Contains(app.stdout.String(), "`gs auto logs -f`") {
		t.Fatalf("expected stop hook feedback nudge, got %q", app.stdout.String())
	}

	app.stdout.Reset()
	if err := RunAgentHook(app, clibase.Options{Format: "text"}, "claude", "stop"); err != nil {
		t.Fatal(err)
	}
	if app.stdout.String() != "" {
		t.Fatalf("expected cooldown to suppress second stop hook nudge, got %q", app.stdout.String())
	}
}
