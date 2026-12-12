package intent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

type stubApp struct {
	stdout bytes.Buffer
	stderr bytes.Buffer
	cwd    string
	home   string
	wsCfg  workspace.Config
	wsErr  error
	sess   clibase.Session
}

func (a *stubApp) Stdin() io.Reader                       { return strings.NewReader("") }
func (a *stubApp) Stdout() io.Writer                      { return &a.stdout }
func (a *stubApp) Stderr() io.Writer                      { return &a.stderr }
func (a *stubApp) Cwd() string                            { return a.cwd }
func (a *stubApp) HomeDir() string                        { return a.home }
func (a *stubApp) UserConfigPath() string                 { return filepath.Join(a.home, ".gitslice", "config.json") }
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
func (a *stubApp) WithSession(ctx context.Context, fn func(s clibase.Session) error) error {
	return fn(a.sess)
}
func (a *stubApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return nil, nil }
func (a *stubApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

type stubSession struct {
	cfg  workspace.UserConfig
	conn *grpc.ClientConn
	ctx  context.Context
}

func (s *stubSession) Config() workspace.UserConfig                { return s.cfg }
func (s *stubSession) Conn() *grpc.ClientConn                      { return s.conn }
func (s *stubSession) Ctx() context.Context                        { return s.ctx }
func (s *stubSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *stubSession) DefaultAccount() (string, error)             { return "acme", nil }
func (s *stubSession) ResolveAccount(raw string) (string, error)   { return raw, nil }
func (s *stubSession) ActiveAccount() (string, error)              { return "acme", nil }
func (s *stubSession) PersonalAccountSlug() (string, error)        { return "alice", nil }
func (s *stubSession) ResolveSliceRef(value string, _ bool) (*corev1.SliceRef, error) {
	return clibase.ParseSliceRef(value)
}
func (s *stubSession) ResolveOptionalSliceRef(value string) (*corev1.SliceRef, error) {
	return clibase.ParseSliceRef(value)
}
func (s *stubSession) GetChangeset(string) (*corev1.Changeset, error) { return nil, nil }
func (s *stubSession) Auth() corev1.AuthServiceClient                 { return corev1.NewAuthServiceClient(s.conn) }
func (s *stubSession) Slice() corev1.SliceServiceClient               { return corev1.NewSliceServiceClient(s.conn) }
func (s *stubSession) Changeset() corev1.ChangesetServiceClient {
	return corev1.NewChangesetServiceClient(s.conn)
}
func (s *stubSession) ChangesetStack() corev1.ChangesetStackServiceClient {
	return corev1.NewChangesetStackServiceClient(s.conn)
}
func (s *stubSession) Repository() corev1.RepositoryServiceClient {
	return corev1.NewRepositoryServiceClient(s.conn)
}
func (s *stubSession) Blob() corev1.BlobServiceClient { return corev1.NewBlobServiceClient(s.conn) }
func (s *stubSession) Runner() corev1.RunnerServiceClient {
	return corev1.NewRunnerServiceClient(s.conn)
}
func (s *stubSession) Check() corev1.CheckServiceClient { return corev1.NewCheckServiceClient(s.conn) }
func (s *stubSession) Secret() corev1.SecretServiceClient {
	return corev1.NewSecretServiceClient(s.conn)
}
func (s *stubSession) Automation() corev1.AutomationServiceClient {
	return corev1.NewAutomationServiceClient(s.conn)
}
func (s *stubSession) Notification() corev1.NotificationServiceClient {
	return corev1.NewNotificationServiceClient(s.conn)
}
func (s *stubSession) Issue() corev1.IssueServiceClient {
	return corev1.NewIssueServiceClient(s.conn)
}
func (s *stubSession) Decision() corev1.DecisionServiceClient {
	return corev1.NewDecisionServiceClient(s.conn)
}

type fakeIntentServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedSliceServiceServer
	corev1.UnimplementedAuthServiceServer

	intents     []*corev1.PathIntent
	deleted     []string
	slices      map[string][]string
	authSubject string
	createErr   error
}

func (f *fakeIntentServer) CreatePathIntent(_ context.Context, req *corev1.CreatePathIntentRequest) (*corev1.PathIntent, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	item := &corev1.PathIntent{
		Id:          "int_created_1",
		Slice:       req.GetSlice(),
		SliceId:     "slc_1",
		SubjectId:   "usr_bob",
		Username:    "bob",
		Pattern:     req.GetPattern(),
		Message:     req.GetMessage(),
		ChangesetId: req.GetChangesetId(),
		ExpiresAt:   time.Now().UTC().Add(time.Duration(req.GetTtlSeconds()) * time.Second).Format(time.RFC3339),
	}
	f.intents = append(f.intents, item)
	return item, nil
}

func (f *fakeIntentServer) ListPathIntents(_ context.Context, req *corev1.ListPathIntentsRequest) (*corev1.ListPathIntentsResponse, error) {
	return &corev1.ListPathIntentsResponse{
		Slice:   req.GetSlice(),
		Intents: f.intents,
	}, nil
}

func (f *fakeIntentServer) ListChangesets(_ context.Context, _ *corev1.ListChangesetsRequest) (*corev1.ListChangesetsResponse, error) {
	return &corev1.ListChangesetsResponse{}, nil
}

func (f *fakeIntentServer) DeletePathIntent(_ context.Context, req *corev1.DeletePathIntentRequest) (*corev1.Empty, error) {
	f.deleted = append(f.deleted, req.GetIntentId())
	return &corev1.Empty{}, nil
}

func (f *fakeIntentServer) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	key := req.GetRef().GetAccount() + ":" + req.GetRef().GetSlice()
	inc, ok := f.slices[key]
	if !ok {
		return nil, grpcstatus.Error(codes.NotFound, "slice not found")
	}
	return &corev1.Slice{
		Id:  "slc_" + key,
		Ref: req.GetRef(),
		Definition: &corev1.SliceDefinition{
			IncludedPaths: inc,
		},
	}, nil
}

func (f *fakeIntentServer) GetAuthStatus(_ context.Context, _ *corev1.GetAuthStatusRequest) (*corev1.GetAuthStatusResponse, error) {
	return &corev1.GetAuthStatusResponse{SubjectId: f.authSubject}, nil
}

func startFakeIntentGRPC(t *testing.T, srv *fakeIntentServer) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterSliceServiceServer(gs, srv)
	corev1.RegisterAuthServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() { gs.Stop() })

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestCommandTreeAndValidation(t *testing.T) {
	app := &stubApp{home: t.TempDir(), cwd: t.TempDir()}
	opts := &clibase.Options{}
	cmd := NewCommand(app, opts, Deps{})

	if cmd.Name() != "intent" {
		t.Fatalf("cmd.Name() = %q, want intent", cmd.Name())
	}
	if _, ok := clibase.SchemaOutputTypeForCommand(cmd); !ok {
		t.Fatal("expected schema output type on intent command")
	}
	for _, flag := range []string{"slice", "for", "message", "changeset"} {
		if cmd.Flags().Lookup(flag) == nil && cmd.PersistentFlags().Lookup(flag) == nil {
			t.Errorf("missing expected flag --%s", flag)
		}
	}

	// Missing pattern error.
	cmd.SetArgs(nil)
	if err := cmd.Execute(); !clibase.IsUserErrorCode(err, "intent_pattern_required") {
		t.Fatalf("expected intent_pattern_required, got %v", err)
	}

	// Too many args error.
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"a", "b"})
	if err := cmd.Execute(); !clibase.IsUserErrorCode(err, "unexpected_arguments") {
		t.Fatalf("expected unexpected_arguments, got %v", err)
	}

	// Conflicting flags on clear.
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"clear", "int_1", "--all"})
	if err := cmd.Execute(); !clibase.IsUserErrorCode(err, "conflicting_flags") {
		t.Fatalf("expected conflicting_flags, got %v", err)
	}

	// Missing target on clear.
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"clear"})
	if err := cmd.Execute(); !clibase.IsUserErrorCode(err, "intent_target_required") {
		t.Fatalf("expected intent_target_required, got %v", err)
	}
}

func TestIntentDeclareListOverlapAndClear(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := &fakeIntentServer{
		intents: []*corev1.PathIntent{
			{
				Id:        "int_alice_1",
				Slice:     &corev1.SliceRef{Account: "acme", Slice: "api"},
				SubjectId: "usr_alice",
				Username:  "alice",
				Pattern:   "/acme/api/src/auth/**",
				Message:   "refactor auth",
				ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			},
		},
		slices: map[string][]string{
			"acme:api": {"/acme/api"},
		},
	}
	conn := startFakeIntentGRPC(t, srv)
	sess := &stubSession{
		cfg:  workspace.UserConfig{SubjectID: "usr_bob", Token: "tok"},
		conn: conn,
		ctx:  context.Background(),
	}
	app := &stubApp{
		cwd:  wsDir,
		home: t.TempDir(),
		wsCfg: workspace.Config{
			Account:       "acme",
			Slice:         "api",
			IncludedPaths: []string{"/acme/api"},
		},
		sess: sess,
	}

	// Declare overlapping intent with --json.
	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"src/auth/login.go", "--for", "30m", "-m", "touch login"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("intent create failed: %v", err)
	}
	var created PathIntentOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal intent JSON: %v\n%s", err, app.stdout.String())
	}
	if created.Pattern != "/acme/api/src/auth/login.go" || created.Slice != "acme:api" {
		t.Fatalf("unexpected created intent: %+v", created)
	}
	if len(created.OverlapWarnings) != 1 || created.OverlapWarnings[0].ID != "int_alice_1" {
		t.Fatalf("expected overlap warning for int_alice_1, got %+v", created.OverlapWarnings)
	}

	// List intents via alias `ls` in text mode.
	app.stdout.Reset()
	opts.Format = "text"
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"ls"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("intent ls failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "int_alice_1") || !strings.Contains(app.stdout.String(), "int_created_1") {
		t.Fatalf("unexpected ls output:\n%s", app.stdout.String())
	}

	// Clear own intents via --all (should delete only bob's int_created_1, not alice's).
	app.stdout.Reset()
	opts.Format = "json"
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"clear", "--all"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("intent clear --all failed: %v", err)
	}
	if len(srv.deleted) != 1 || srv.deleted[0] != "int_created_1" {
		t.Fatalf("deleted = %v, want [int_created_1]", srv.deleted)
	}

	// Clear directly by intent ID.
	app.stdout.Reset()
	opts.Format = "text"
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"rm", "int_created_1"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("intent rm by id failed: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "cleared intent int_created_1") {
		t.Fatalf("unexpected clear output: %s", app.stdout.String())
	}
}

func TestResolveIntentTargetCases(t *testing.T) {
	app := &stubApp{
		cwd:   t.TempDir(),
		home:  t.TempDir(),
		wsErr: clibase.UserError("not_in_workspace", "not in workspace", ""),
	}
	sess := &stubSession{ctx: context.Background()}

	ref, pat, err := ResolveIntentTarget(app, sess, "", "acme/api/src/**")
	if err != nil || ref.GetAccount() != "acme" || ref.GetSlice() != "api" || pat != "/acme/api/src/**" {
		t.Fatalf("outside workspace resolve = (%v, %q, %v)", ref, pat, err)
	}

	ref, pat, err = ResolveIntentTarget(app, sess, "", "acme:api/src/**")
	if err != nil || ref.GetAccount() != "acme" || ref.GetSlice() != "api" || pat != "/acme/api/src/**" {
		t.Fatalf("colon syntax resolve = (%v, %q, %v)", ref, pat, err)
	}

	if _, _, err := ResolveIntentTarget(app, sess, "", `!src/**`); !clibase.IsUserErrorCode(err, "invalid_intent_pattern") {
		t.Fatalf("expected invalid_intent_pattern for negation, got %v", err)
	}
	if _, _, err := ResolveIntentTarget(app, sess, "", `src\foo`); !clibase.IsUserErrorCode(err, "invalid_intent_pattern") {
		t.Fatalf("expected invalid_intent_pattern for backslash, got %v", err)
	}
	if _, _, err := ResolveIntentTarget(app, sess, "", "bare"); !clibase.IsUserErrorCode(err, "slice_required") {
		t.Fatalf("expected slice_required outside workspace, got %v", err)
	}
}

func TestFormatActorLabelAndExcludeStackIDs(t *testing.T) {
	if got := FormatActorLabel("agent1", "alice", "usr_1"); got != "agent1 (for alice)" {
		t.Fatalf("FormatActorLabel = %q", got)
	}
	if got := FormatActorLabel("", "", "usr_1"); got != "usr_1" {
		t.Fatalf("FormatActorLabel fallback = %q", got)
	}
	ids := ExcludeChangesetIDsFromStack("cs_1", &corev1.ChangesetStack{
		Entries: []*corev1.ChangesetStackEntry{
			{ChangesetId: "cs_1"},
			{ChangesetId: "cs_2", Changeset: &corev1.Changeset{Id: "cs_3"}},
		},
	})
	if len(ids) != 3 || ids[0] != "cs_1" || ids[1] != "cs_2" || ids[2] != "cs_3" {
		t.Fatalf("ExcludeChangesetIDsFromStack = %v", ids)
	}
}
