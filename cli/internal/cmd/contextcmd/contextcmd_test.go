package contextcmd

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

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc"
)

type stubApp struct {
	stdout     bytes.Buffer
	stderr     bytes.Buffer
	cwd        string
	home       string
	configPath string
	wsCfg      workspace.Config
	wsErr      error
}

func (a *stubApp) Stdin() io.Reader                       { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                      { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                      { return &a.stderr }
func (a *stubApp) Cwd() string                            { return a.cwd }
func (a *stubApp) HomeDir() string                        { return a.home }
func (a *stubApp) UserConfigPath() string                 { return a.configPath }
func (a *stubApp) Version() string                        { return "test" }
func (a *stubApp) Getenv(string) string                   { return "" }
func (a *stubApp) ColorEnabled(opts clibase.Options) bool { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	if a.wsErr != nil {
		return workspace.Config{}, a.wsErr
	}
	return a.wsCfg, nil
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return nil, nil }
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func TestContextCommandMetadata(t *testing.T) {
	app := &stubApp{cwd: t.TempDir(), home: t.TempDir(), configPath: "/tmp/config.json"}
	opts := &clibase.Options{}
	cmd := NewCommand(app, opts, Deps{})
	if cmd.Name() != "context" {
		t.Fatalf("Name() = %q, want context", cmd.Name())
	}
	if len(cmd.Aliases) != 1 || cmd.Aliases[0] != "ctx" {
		t.Fatalf("Aliases = %v, want [ctx]", cmd.Aliases)
	}
	cmd.SetArgs([]string{"extra"})
	if err := cmd.Execute(); !clibase.IsUserErrorCode(err, "unexpected_args") {
		t.Fatalf("expected unexpected_args, got %v", err)
	}
}

func TestContextInsideWorkspaceJSONAndText(t *testing.T) {
	wsRoot := t.TempDir()
	nested := filepath.Join(wsRoot, "src", "pkg")
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsRoot, ".gs", "slice.json"), workspace.Config{
		Account:        "acme",
		Slice:          "payment",
		SliceID:        "slice_acme_payment",
		DefinitionHash: "sha256:def",
		IncludedPaths:  []string{"/acme/payment"},
		BaseCommitID:   "cmt_config",
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsRoot, ".gs", "state.json"), workspace.State{
		CurrentChangesetID: "cs_1234567890abcdef",
		CurrentPatchsetID:  "ps_123",
		BaseCommitID:       "cmt_state",
	}, 0o644); err != nil {
		t.Fatal(err)
	}

	app := &stubApp{
		cwd:        nested,
		home:       t.TempDir(),
		configPath: "/home/alice/.gitslice/config.json",
		wsCfg: workspace.Config{
			Account:        "acme",
			Slice:          "payment",
			SliceID:        "slice_acme_payment",
			DefinitionHash: "sha256:def",
			IncludedPaths:  []string{"/acme/payment"},
			BaseCommitID:   "cmt_config",
		},
	}
	deps := Deps{
		ProbeAuthStatus: func(context.Context) (AuthStatus, error) {
			return AuthStatus{
				SignedIn:   true,
				ServerAddr: "127.0.0.1:50051",
				SubjectID:  "user_alice",
				Accounts:   []string{"alice"},
			}, nil
		},
	}

	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts, deps)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("context --json failed: %v", err)
	}
	var got Output
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal JSON: %v\n%s", err, app.stdout.String())
	}
	if !got.SignedIn || got.SubjectID != "user_alice" || got.ServerAddr != "127.0.0.1:50051" {
		t.Fatalf("unexpected auth fields: %+v", got)
	}
	if got.Workspace == nil || got.Workspace.Root != wsRoot || got.Workspace.Ref != "acme:payment" || got.Workspace.BaseCommitID != "cmt_state" {
		t.Fatalf("unexpected workspace: %+v", got.Workspace)
	}
	if got.ActiveSlice != "acme:payment" || got.ActiveSliceSource != "workspace" {
		t.Fatalf("unexpected active slice: %+v", got)
	}

	// Text mode.
	app.stdout.Reset()
	opts.Format = "text"
	if err := Run(app, deps, context.Background(), *opts); err != nil {
		t.Fatalf("context text failed: %v", err)
	}
	text := app.stdout.String()
	for _, want := range []string{
		"auth: signed in as user_alice",
		"workspace: " + wsRoot,
		"workspace_slice: acme:payment",
		"base_commit: cmt_state",
		"active_slice: acme:payment (workspace)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text output missing %q:\n%s", want, text)
		}
	}
}

func TestContextOutsideWorkspaceInvitationsAndAuthError(t *testing.T) {
	app := &stubApp{
		cwd:        t.TempDir(),
		home:       t.TempDir(),
		configPath: "/home/bob/.gitslice/config.json",
	}
	deps := Deps{
		ProbeAuthStatus: func(context.Context) (AuthStatus, error) {
			return AuthStatus{
				SignedIn:  true,
				SubjectID: "usr_bob",
				Accounts:  []string{"bob"},
				PendingInvitations: []InvitationOutput{
					{Account: "acmeorg", Role: "admin"},
				},
			}, nil
		},
		FormatPendingInvitationsNotice: func(invs []InvitationOutput, _ []string) string {
			if len(invs) == 1 {
				return invs[0].Account + " (" + invs[0].Role + ") — run `gs account accept " + invs[0].Account + "`"
			}
			return ""
		},
	}

	if err := Run(app, deps, context.Background(), clibase.Options{}); err != nil {
		t.Fatalf("context text failed: %v", err)
	}
	text := app.stdout.String()
	if !strings.Contains(text, "workspace: none") ||
		!strings.Contains(text, "active_slice: bob:home (signed_in_home)") ||
		!strings.Contains(text, "pending_invitations: acmeorg (admin)") {
		t.Fatalf("unexpected text output:\n%s", text)
	}

	// Signed-out with error and quiet mode.
	app.stdout.Reset()
	errDeps := Deps{
		ProbeAuthStatus: func(context.Context) (AuthStatus, error) {
			return AuthStatus{SignedIn: false, Reason: "token_expired"}, errors.New("rpc unavailable")
		},
	}
	if err := Run(app, errDeps, context.Background(), clibase.Options{Quiet: true}); err != nil {
		t.Fatalf("quiet context failed: %v", err)
	}
	if app.stdout.Len() != 0 {
		t.Fatalf("expected empty output in quiet mode, got %q", app.stdout.String())
	}

	if err := Run(app, errDeps, context.Background(), clibase.Options{}); err != nil {
		t.Fatalf("signed-out context failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "auth_reason: token expired") || !strings.Contains(app.stdout.String(), "auth_error: rpc unavailable") {
		t.Fatalf("unexpected signed-out text output:\n%s", app.stdout.String())
	}
}
