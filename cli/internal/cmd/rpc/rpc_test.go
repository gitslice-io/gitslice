package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type fakeAuthServer struct {
	corev1.UnimplementedAuthServiceServer
	wantToken string
	subjectID string
}

func (s *fakeAuthServer) GetAuthStatus(ctx context.Context, _ *corev1.GetAuthStatusRequest) (*corev1.GetAuthStatusResponse, error) {
	if s.wantToken != "" {
		md, _ := metadata.FromIncomingContext(ctx)
		auth := md.Get("authorization")
		if len(auth) == 0 || auth[0] != "Bearer "+s.wantToken {
			return nil, status.Error(codes.Unauthenticated, "missing bearer token")
		}
	}
	return &corev1.GetAuthStatusResponse{SubjectId: s.subjectID}, nil
}

type stubApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	cfg    workspace.UserConfig
}

func (a *stubApp) Stdin() io.Reader                                     { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                                    { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                                    { return &a.stderr }
func (a *stubApp) Cwd() string                                          { return "" }
func (a *stubApp) HomeDir() string                                      { return "" }
func (a *stubApp) UserConfigPath() string                               { return "" }
func (a *stubApp) Version() string                                      { return "dev" }
func (a *stubApp) Getenv(key string) string                             { return os.Getenv(key) }
func (a *stubApp) ColorEnabled(clibase.Options) bool                    { return false }
func (a *stubApp) ReadUserConfig() (workspace.UserConfig, error)        { return a.cfg, nil }
func (a *stubApp) ReadPartialUserConfig() (workspace.UserConfig, error) { return a.cfg, nil }
func (a *stubApp) WriteUserConfig(cfg workspace.UserConfig) error       { a.cfg = cfg; return nil }
func (a *stubApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return workspace.Config{}, os.ErrNotExist
}
func (a *stubApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *stubApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *stubApp) DialServer(_ context.Context, addr string) (*grpc.ClientConn, error) {
	return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
}
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func TestRPCListAndCall(t *testing.T) {
	app := &stubApp{}
	opts := &clibase.Options{Format: "json"}

	cmd := NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rpc list: %v", err)
	}
	var listed struct {
		Methods []MethodOutput `json:"methods"`
	}
	if err := json.Unmarshal(app.stdout.Bytes(), &listed); err != nil {
		t.Fatalf("unmarshal list: %v\n%s", err, app.stdout.String())
	}
	found := false
	for _, m := range listed.Methods {
		if m.FullMethod == "/gitslice.core.v1.AuthService/GetAuthStatus" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("rpc list missing AuthService/GetAuthStatus")
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	corev1.RegisterAuthServiceServer(srv, &fakeAuthServer{wantToken: "tok_123", subjectID: "user_alice"})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	app.cfg = workspace.UserConfig{ServerAddr: lis.Addr().String(), Token: "tok_123", SubjectID: "user_alice"}
	app.stdout.Reset()
	opts = &clibase.Options{Format: "text"}
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"call", "AuthService/GetAuthStatus", "--request", "{}"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rpc call: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal call: %v\n%s", err, app.stdout.String())
	}
	if got["subject_id"] != "user_alice" {
		t.Fatalf("unexpected response: %#v", got)
	}

	app.stdout.Reset()
	opts = &clibase.Options{Format: "json", JSONFields: []string{"subject_id"}}
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"call", "/gitslice.core.v1.AuthService/GetAuthStatus", "{}"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("rpc call field-selected: %v", err)
	}
	got = map[string]any{}
	if err := json.Unmarshal(app.stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal field-selected: %v", err)
	}
	if len(got) != 1 || got["subject_id"] != "user_alice" {
		t.Fatalf("unexpected field-selected response: %#v", got)
	}
}

func TestFindMethodErrors(t *testing.T) {
	if _, err := FindMethod("bad"); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args, got %v", err)
	}
	if _, err := FindMethod("NoSuchService/Nope"); !clibase.IsUserErrorCode(err, "unknown_rpc") {
		t.Fatalf("expected unknown_rpc, got %v", err)
	}
}
