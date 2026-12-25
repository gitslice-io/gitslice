package auth

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"google.golang.org/grpc"
)

type stubApp struct {
	stdin      io.Reader
	stdout     bytes.Buffer
	stderr     bytes.Buffer
	cwd        string
	homeDir    string
	configPath string
	env        map[string]string
	cfg        workspace.UserConfig
}

func (a *stubApp) Stdin() io.Reader                       { return a.stdin }
func (a *stubApp) Stdout() io.Writer                      { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                      { return &a.stderr }
func (a *stubApp) Cwd() string                            { return a.cwd }
func (a *stubApp) HomeDir() string                        { return a.homeDir }
func (a *stubApp) UserConfigPath() string                 { return a.configPath }
func (a *stubApp) Version() string                        { return "test" }
func (a *stubApp) Getenv(key string) string               { return a.env[key] }
func (a *stubApp) ColorEnabled(opts clibase.Options) bool { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) {
	return a.cfg, nil
}
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.cfg, nil
}
func (a *stubApp) WriteUserConfig(cfg workspace.UserConfig) error {
	a.cfg = cfg
	return workspace.WriteJSONFile(a.configPath, cfg, 0o600)
}
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, nil
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) {
	return raw, nil
}
func (a *stubApp) WithSession(ctx context.Context, fn func(s clibase.Session) error) error {
	return nil
}
func (a *stubApp) DialServer(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	return nil, nil
}
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func TestCommandTreeAndSchemaAnnotations(t *testing.T) {
	app := &stubApp{configPath: filepath.Join(t.TempDir(), "config.json")}
	opts := &clibase.Options{}
	authCmd := NewAuthCommand(app, opts, Deps{})
	if !clibase.IsSchemaGroupCommand(authCmd) {
		t.Fatal("expected auth command to be marked as schema group")
	}

	wantSubs := []string{
		"login", "status", "token", "logout", "github", "register-agent",
		"web-login", "gen-service-key", "mint-service-token",
		"create-agent-invite", "list-agent-invites", "revoke-agent-invite",
		"join", "keys", "use-key",
	}
	seen := make(map[string]bool)
	for _, sub := range authCmd.Commands() {
		seen[sub.Name()] = true
		switch sub.Name() {
		case "status", "web-login", "create-agent-invite", "join":
			if _, ok := clibase.SchemaOutputTypeForCommand(sub); !ok {
				t.Errorf("expected schema output type on auth %s", sub.Name())
			}
		case "keys":
			if !clibase.IsSchemaGroupCommand(sub) {
				t.Errorf("expected auth keys to be marked as schema group")
			}
		}
	}
	for _, name := range wantSubs {
		if !seen[name] {
			t.Errorf("missing expected auth subcommand %q", name)
		}
	}

	onboardCmd := NewOnboardCommand(app, opts, Deps{})
	if onboardCmd.Name() != "onboard" {
		t.Fatalf("onboard name = %q, want onboard", onboardCmd.Name())
	}
	if _, ok := clibase.SchemaOutputTypeForCommand(onboardCmd); !ok {
		t.Fatal("expected schema output type on onboard")
	}
}

func TestClerkLoginURLAndCallbackHandler(t *testing.T) {
	got, err := ClerkLoginURL("https://gitslice.io", "http://127.0.0.1:5051/callback", "state123")
	if err != nil {
		t.Fatalf("ClerkLoginURL error: %v", err)
	}
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse URL: %v", err)
	}
	if parsed.Path != "/cli-login" || parsed.Query().Get("state") != "state123" {
		t.Fatalf("unexpected URL: %s", got)
	}
	if _, err := ClerkLoginURL("ftp://example.com", "http://127.0.0.1/cb", "s"); err == nil {
		t.Fatal("expected error for non-http(s) web-url")
	}

	ch := make(chan ClerkLoginCallbackResult, 1)
	srv := httptest.NewServer(ClerkLoginCallbackHandler("st", ch))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/callback?state=st&token=jwt.abc.def")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	res := <-ch
	if res.Token != "jwt.abc.def" || res.Error != "" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestFormatPendingInvitationsNotice(t *testing.T) {
	single := FormatPendingInvitationsNotice([]InvitationOutput{
		{Account: "gitslice", Role: "admin", Username: "alice"},
	}, []string{"alice"})
	if single != "gitslice (admin) — run `gs account accept gitslice`" {
		t.Fatalf("single notice = %q", single)
	}

	forAgent := FormatPendingInvitationsNotice([]InvitationOutput{
		{Account: "gitslice", Role: "admin", Username: "antigravity-nic"},
	}, []string{"nic"})
	if forAgent != "gitslice (admin for antigravity-nic) — run `gs account invitations`" {
		t.Fatalf("agent notice = %q", forAgent)
	}
}

func TestHelpersAndTestHooks(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "service-key.pem")
	if err := WriteServicePrivateKey(keyPath, []byte("PRIVATE KEY")); err != nil {
		t.Fatal(err)
	}
	pendingPath := PendingAgentRegistrationPath(filepath.Join(dir, "sub", "config.json"))
	if !strings.HasSuffix(pendingPath, filepath.Join("sub", "pending-agent-registration.json")) {
		t.Fatalf("unexpected pending path: %s", pendingPath)
	}
	if err := SavePendingAgentRegistration(pendingPath, PendingAgentRegistration{Username: "bot1", Token: "reg_tok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pendingPath); err != nil {
		t.Fatal(err)
	}

	if secs, err := parseAPIKeyDuration("7d"); err != nil || secs != 7*86400 {
		t.Fatalf("parseAPIKeyDuration(7d) = (%d, %v)", secs, err)
	}
	if _, err := validateWebLoginPath("//evil.example"); err == nil {
		t.Fatal("expected error for protocol-relative --path")
	}
	if acct, sl, ok := parseSimpleSliceRef("acme/app"); !ok || acct != "acme" || sl != "app" {
		t.Fatalf("parseSimpleSliceRef = (%q, %q, %v)", acct, sl, ok)
	}

	restoreDelay := SetRegisterAgentRetryDelayForTest(5 * time.Millisecond)
	if registerAgentRetryDelay != 5*time.Millisecond {
		t.Fatalf("retry delay = %v, want 5ms", registerAgentRetryDelay)
	}
	restoreDelay()
	if registerAgentRetryDelay != 2*time.Second {
		t.Fatalf("restored retry delay = %v, want 2s", registerAgentRetryDelay)
	}

	var opened string
	restoreBrowser := SetOpenWebLoginBrowserForTest(func(u string) error {
		opened = u
		return nil
	})
	_ = openWebLoginBrowser("https://gitslice.io/test")
	if opened != "https://gitslice.io/test" {
		t.Fatalf("opened = %q", opened)
	}
	restoreBrowser()
	if openWebLoginBrowser != nil {
		t.Fatal("expected openWebLoginBrowser to be restored to nil")
	}
}

func TestGenServiceKeyAndMintToken(t *testing.T) {
	dir := t.TempDir()
	app := &stubApp{configPath: filepath.Join(dir, "config.json")}
	if err := runGenServiceKey(app, clibase.Options{Format: "json"}, dir); err != nil {
		t.Fatalf("runGenServiceKey: %v", err)
	}
	privPath := filepath.Join(dir, "service-key.pem")
	app.stdout.Reset()
	if err := runMintServiceToken(app, clibase.Options{}, privPath, "svc_test", "svc@example.com", true, "gitslice-service", time.Hour); err != nil {
		t.Fatalf("runMintServiceToken: %v", err)
	}
	if strings.TrimSpace(app.stdout.String()) == "" {
		t.Fatal("expected non-empty minted token")
	}
}

func TestProbeAuthStatusNotLoggedIn(t *testing.T) {
	app := &stubApp{configPath: filepath.Join(t.TempDir(), "missing-config.json")}
	st, err := ProbeAuthStatus(context.Background(), app, Deps{})
	if err != nil {
		t.Fatalf("ProbeAuthStatus: %v", err)
	}
	if st.SignedIn || st.Reason != "not_logged_in" {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestAgentClaimURLAndInstructions(t *testing.T) {
	got := agentClaimURL("https://gitslice.test", "agent_282d818448a51588adb133be618a63ba")
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse claim URL %q: %v", got, err)
	}
	if parsed.Scheme != "https" || parsed.Host != "gitslice.test" || parsed.Path != "/claims" {
		t.Fatalf("unexpected claim URL base: %s", got)
	}
	if parsed.Query().Get("claim") != "agent_282d818448a51588adb133be618a63ba" {
		t.Fatalf("unexpected claim URL query: %s", got)
	}
	if parsed.Query().Has("email") || strings.Contains(got, "@") {
		t.Fatalf("claim URL must not contain owner email: %s", got)
	}
	instructions := agentClaimInstructionsWithSlice("emmy+1@example.com", got, "agent_282d818448a51588adb133be618a63ba", "acme/app", "writer")
	if !strings.Contains(instructions, got) || !strings.Contains(instructions, "emmy+1@example.com") {
		t.Fatalf("instructions missing claim URL or email:\n%s", instructions)
	}
	if !strings.Contains(instructions, "acme/app") {
		t.Fatalf("instructions missing requested slice:\n%s", instructions)
	}

	bare := agentClaimURL("https://gitslice.test", "")
	if bare != "https://gitslice.test/claims" {
		t.Fatalf("bare claim URL = %q, want https://gitslice.test/claims", bare)
	}
}
