package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type fakeAuthClient struct {
	corev1.AuthServiceClient
	enrollReq  *corev1.EnrollAgentRequest
	enrollResp *corev1.EnrollAgentResponse
	createReq  *corev1.CreateDelegatedAgentRequest
	createResp *corev1.CreateDelegatedAgentResponse
}

func (f *fakeAuthClient) EnrollAgent(_ context.Context, req *corev1.EnrollAgentRequest, _ ...grpc.CallOption) (*corev1.EnrollAgentResponse, error) {
	f.enrollReq = req
	return f.enrollResp, nil
}

func (f *fakeAuthClient) CreateDelegatedAgent(_ context.Context, req *corev1.CreateDelegatedAgentRequest, _ ...grpc.CallOption) (*corev1.CreateDelegatedAgentResponse, error) {
	f.createReq = req
	return f.createResp, nil
}

type stubSession struct {
	clibase.Session
	auth corev1.AuthServiceClient
	cfg  workspace.UserConfig
}

func (s stubSession) Ctx() context.Context           { return context.Background() }
func (s stubSession) Auth() corev1.AuthServiceClient { return s.auth }
func (s stubSession) Config() workspace.UserConfig   { return s.cfg }
func (s stubSession) ResolveSliceRef(input string, _ bool) (*corev1.SliceRef, error) {
	if strings.ContainsAny(input, ":/") {
		return clibase.ParseSliceRef(input)
	}
	return &corev1.SliceRef{Account: clibase.FirstNonEmpty(s.cfg.ActiveAccount, "acme"), Slice: input}, nil
}

type stubApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	sess   clibase.Session
}

func (a *stubApp) Stdin() io.Reader                              { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                             { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                             { return &a.stderr }
func (a *stubApp) Cwd() string                                   { return "" }
func (a *stubApp) HomeDir() string                               { return "" }
func (a *stubApp) UserConfigPath() string                        { return "" }
func (a *stubApp) Version() string                               { return "test" }
func (a *stubApp) Getenv(key string) string                      { return os.Getenv(key) }
func (a *stubApp) ColorEnabled(clibase.Options) bool             { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error) { return workspace.UserConfig{}, nil }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{}, nil
}
func (a *stubApp) WriteUserConfig(workspace.UserConfig) error { return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, os.ErrNotExist
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(_ context.Context, fn func(clibase.Session) error) error {
	return fn(a.sess)
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return nil, nil }
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func TestEnrollCommandFullOptionsAndJSON(t *testing.T) {
	fake := &fakeAuthClient{
		enrollResp: &corev1.EnrollAgentResponse{
			AgentSubjectId: "agent_abc123",
			Username:       "ci-bot",
			Account:        "acme",
			Role:           "writer",
			ApiKey:         "gsk_secret_token_once",
			KeyId:          "key_01",
			ExpiresAt:      "2027-01-15T00:00:00Z",
		},
	}
	app := &stubApp{sess: stubSession{auth: fake}}
	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts)

	enrollCmd, _, err := cmd.Find([]string{"enroll"})
	if err != nil || enrollCmd.Name() != "enroll" {
		t.Fatalf("expected enroll subcommand, got %v %v", enrollCmd, err)
	}
	if _, ok := clibase.SchemaOutputTypeForCommand(enrollCmd); !ok {
		t.Fatal("expected schema output type registered on enroll command")
	}

	cmd.SetArgs([]string{
		"enroll",
		"--account", "acme",
		"--name", "ci-bot",
		"--display-name", "CI Bot",
		"--role", "writer",
		"--slice", "acme/app",
		"--slice", "ops",
		"--write-path", "src/**",
		"--write-path", "docs/**",
		"--max-changesets", "5",
		"--expires", "720h",
	})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("enroll failed: %v", err)
	}

	req := fake.enrollReq
	if req == nil {
		t.Fatal("expected EnrollAgent RPC call")
	}
	if req.GetAccount() != "acme" || req.GetName() != "ci-bot" || req.GetDisplayName() != "CI Bot" || req.GetRole() != "writer" {
		t.Fatalf("unexpected basic request fields: %+v", req)
	}
	if !reflect.DeepEqual(req.GetSlices(), []string{"acme/app", "acme/ops"}) {
		t.Fatalf("slices = %v, want [acme/app acme/ops]", req.GetSlices())
	}
	if !reflect.DeepEqual(req.GetWritePaths(), []string{"src/**", "docs/**"}) {
		t.Fatalf("write_paths = %v", req.GetWritePaths())
	}
	if req.GetMaxChangesets() != 5 {
		t.Fatalf("max_changesets = %d, want 5", req.GetMaxChangesets())
	}
	if req.GetExpiresInSeconds() != 720*3600 {
		t.Fatalf("expires_in_seconds = %d, want %d", req.GetExpiresInSeconds(), 720*3600)
	}

	var got EnrollOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, app.stdout.String())
	}
	if got.APIKey != "gsk_secret_token_once" || got.KeyID != "key_01" || got.Account != "acme" || got.Username != "ci-bot" {
		t.Fatalf("unexpected JSON output: %+v", got)
	}
}

func TestEnrollCommandTextOutputAndDefaults(t *testing.T) {
	fake := &fakeAuthClient{
		enrollResp: &corev1.EnrollAgentResponse{
			AgentSubjectId: "agent_xyz",
			Username:       "review-bot",
			Account:        "gitslice",
			Role:           "contributor",
			ApiKey:         "gsk_plain_key",
			KeyId:          "key_02",
		},
	}
	app := &stubApp{sess: stubSession{
		auth: fake,
		cfg:  workspace.UserConfig{ActiveAccount: "gitslice"},
	}}
	opts := &clibase.Options{Format: "text"}
	cmd := NewCommand(app, opts)
	cmd.SetArgs([]string{"enroll", "review-bot", "--expires", "30d"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("enroll text failed: %v", err)
	}
	if fake.enrollReq.GetAccount() != "gitslice" || fake.enrollReq.GetRole() != "contributor" || fake.enrollReq.GetExpiresInSeconds() != 30*86400 {
		t.Fatalf("unexpected request: %+v", fake.enrollReq)
	}
	// Stdout must contain ONLY the plaintext API key so scripts can capture it cleanly.
	if got := strings.TrimSpace(app.stdout.String()); got != "gsk_plain_key" {
		t.Fatalf("stdout = %q, want gsk_plain_key", got)
	}
	if !strings.Contains(app.stderr.String(), "enrolled agent review-bot (agent_xyz) in account gitslice as contributor") ||
		!strings.Contains(app.stderr.String(), "gs runner start --account gitslice --label <label>") {
		t.Fatalf("stderr = %q", app.stderr.String())
	}
}

func TestEnrollCommandValidationErrors(t *testing.T) {
	app := &stubApp{sess: stubSession{auth: &fakeAuthClient{}}}
	opts := &clibase.Options{}

	cases := []struct {
		name string
		args []string
		code string
	}{
		{"missing name", []string{"enroll", "--account", "acme"}, "agent_name_required"},
		{"duplicate name", []string{"enroll", "bot", "--name", "bot"}, "invalid_args"},
		{"bad role", []string{"enroll", "--name", "bot", "--role", "superuser"}, "invalid_role"},
		{"negative max changesets", []string{"enroll", "--name", "bot", "--max-changesets", "-1"}, "invalid_max_changesets"},
		{"bad expires", []string{"enroll", "--name", "bot", "--expires", "never"}, "invalid_duration"},
		{"short expires", []string{"enroll", "--name", "bot", "--expires", "100ms"}, "invalid_duration"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewCommand(app, opts)
			cmd.SetArgs(tc.args)
			err := cmd.ExecuteContext(context.Background())
			if !clibase.IsUserErrorCode(err, tc.code) {
				t.Fatalf("args %v: got err=%v, want code %s", tc.args, err, tc.code)
			}
		})
	}
}
