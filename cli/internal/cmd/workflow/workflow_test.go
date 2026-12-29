package workflow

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
	"google.golang.org/grpc/credentials/insecure"
)

type wfTestApp struct {
	cwd    string
	wsCfg  workspace.Config
	hasWS  bool
	conn   *grpc.ClientConn
	stdout *bytes.Buffer
	stderr *bytes.Buffer
	csByID map[string]*corev1.Changeset
}

func (a *wfTestApp) Stdin() io.Reader { return strings.NewReader("") }
func (a *wfTestApp) Stdout() io.Writer {
	if a.stdout != nil {
		return a.stdout
	}
	return io.Discard
}
func (a *wfTestApp) Stderr() io.Writer {
	if a.stderr != nil {
		return a.stderr
	}
	return io.Discard
}
func (a *wfTestApp) Cwd() string                         { return a.cwd }
func (a *wfTestApp) HomeDir() string                     { return a.cwd }
func (a *wfTestApp) UserConfigPath() string              { return filepath.Join(a.cwd, "config.json") }
func (a *wfTestApp) Version() string                     { return "dev" }
func (a *wfTestApp) Getenv(string) string                { return "" }
func (a *wfTestApp) ColorEnabled(clibase.Options) bool   { return false }
func (a *wfTestApp) ReadUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{ServerAddr: "127.0.0.1:1", Token: "tok_test"}, nil
}
func (a *wfTestApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return a.ReadUserConfig()
}
func (a *wfTestApp) WriteUserConfig(workspace.UserConfig) error { return nil }
func (a *wfTestApp) ReadWorkspaceConfig() (workspace.Config, error) {
	if a.hasWS {
		return a.wsCfg, nil
	}
	return workspace.Config{}, clibase.UserError("not_in_workspace", "not in a gitslice workspace", "")
}
func (a *wfTestApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *wfTestApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	return fn(&wfTestSession{ctx: ctx, conn: a.conn, csByID: a.csByID})
}
func (a *wfTestApp) DialServer(context.Context, string) (*grpc.ClientConn, error) { return a.conn, nil }
func (a *wfTestApp) WriteJSONOutput(_ clibase.Options, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = a.Stdout().Write(append(raw, '\n'))
	return err
}

type wfTestSession struct {
	ctx    context.Context
	conn   *grpc.ClientConn
	csByID map[string]*corev1.Changeset
}

func (s *wfTestSession) Config() workspace.UserConfig {
	return workspace.UserConfig{ServerAddr: "127.0.0.1:1", Token: "tok_test"}
}
func (s *wfTestSession) Conn() *grpc.ClientConn                      { return s.conn }
func (s *wfTestSession) Ctx() context.Context                        { return s.ctx }
func (s *wfTestSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *wfTestSession) DefaultAccount() (string, error)             { return "acme", nil }
func (s *wfTestSession) ResolveAccount(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "acme", nil
	}
	return strings.TrimSpace(raw), nil
}
func (s *wfTestSession) ActiveAccount() (string, error)       { return "acme", nil }
func (s *wfTestSession) PersonalAccountSlug() (string, error) { return "alice", nil }
func (s *wfTestSession) ResolveSliceRef(raw string, _ bool) (*corev1.SliceRef, error) {
	acct, sl, ok := strings.Cut(strings.TrimSpace(raw), "/")
	if !ok {
		return &corev1.SliceRef{Account: "acme", Slice: strings.TrimSpace(raw)}, nil
	}
	return &corev1.SliceRef{Account: acct, Slice: sl}, nil
}
func (s *wfTestSession) ResolveOptionalSliceRef(raw string) (*corev1.SliceRef, error) {
	return s.ResolveSliceRef(raw, true)
}
func (s *wfTestSession) GetChangeset(id string) (*corev1.Changeset, error) {
	if s.csByID != nil {
		if cs, ok := s.csByID[id]; ok {
			return cs, nil
		}
	}
	return &corev1.Changeset{
		Id:                id,
		CurrentPatchsetId: "ps_1",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
	}, nil
}
func (s *wfTestSession) Auth() corev1.AuthServiceClient { return corev1.NewAuthServiceClient(s.conn) }
func (s *wfTestSession) Slice() corev1.SliceServiceClient {
	return corev1.NewSliceServiceClient(s.conn)
}
func (s *wfTestSession) Changeset() corev1.ChangesetServiceClient {
	return corev1.NewChangesetServiceClient(s.conn)
}
func (s *wfTestSession) ChangesetStack() corev1.ChangesetStackServiceClient {
	return corev1.NewChangesetStackServiceClient(s.conn)
}
func (s *wfTestSession) Repository() corev1.RepositoryServiceClient {
	return corev1.NewRepositoryServiceClient(s.conn)
}
func (s *wfTestSession) Blob() corev1.BlobServiceClient { return corev1.NewBlobServiceClient(s.conn) }
func (s *wfTestSession) Runner() corev1.RunnerServiceClient {
	return corev1.NewRunnerServiceClient(s.conn)
}
func (s *wfTestSession) Check() corev1.CheckServiceClient {
	return corev1.NewCheckServiceClient(s.conn)
}
func (s *wfTestSession) Secret() corev1.SecretServiceClient {
	return corev1.NewSecretServiceClient(s.conn)
}
func (s *wfTestSession) Workflow() corev1.WorkflowServiceClient {
	return corev1.NewWorkflowServiceClient(s.conn)
}
func (s *wfTestSession) Notification() corev1.NotificationServiceClient {
	return corev1.NewNotificationServiceClient(s.conn)
}
func (s *wfTestSession) Issue() corev1.IssueServiceClient {
	return corev1.NewIssueServiceClient(s.conn)
}

type fakeWorkflowServer struct {
	corev1.UnimplementedWorkflowServiceServer
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedRunnerServiceServer

	workflows []*corev1.WorkflowDefinition
	runs      []*corev1.WorkflowRun
	grants    []*corev1.WorkflowSliceGrant
	runners   []*corev1.Runner

	lastTriggerReq *corev1.TriggerWorkflowRequest
	lastRerunReq   *corev1.RerunRunRequest
	lastCancelReq  *corev1.CancelRunRequest
	lastGrantReq   *corev1.ApproveSliceBindingRequest
	lastRevokeReq  *corev1.RevokeSliceBindingRequest
}

func (f *fakeWorkflowServer) ListWorkflows(_ context.Context, _ *corev1.ListWorkflowsRequest) (*corev1.ListWorkflowsResponse, error) {
	return &corev1.ListWorkflowsResponse{
		CommitId:  "sha256:def1",
		Workflows: f.workflows,
	}, nil
}

func (f *fakeWorkflowServer) GetWorkflow(_ context.Context, req *corev1.GetWorkflowRequest) (*corev1.WorkflowDefinition, error) {
	for _, wf := range f.workflows {
		if wf.GetId() == req.GetWorkflowId() {
			return wf, nil
		}
	}
	return &corev1.WorkflowDefinition{Id: req.GetWorkflowId(), Name: req.GetWorkflowId(), Folder: "/acme/app", Action: "bash", Enabled: true}, nil
}

func (f *fakeWorkflowServer) ListRuns(_ context.Context, _ *corev1.ListRunsRequest) (*corev1.ListRunsResponse, error) {
	return &corev1.ListRunsResponse{Runs: f.runs}, nil
}

func (f *fakeWorkflowServer) GetRun(_ context.Context, req *corev1.GetRunRequest) (*corev1.WorkflowRun, error) {
	for _, r := range f.runs {
		if r.GetId() == req.GetRunId() {
			return r, nil
		}
	}
	return &corev1.WorkflowRun{Id: req.GetRunId(), WorkflowId: "app/ci", Phase: "completed", Conclusion: "success"}, nil
}

func (f *fakeWorkflowServer) TriggerWorkflow(_ context.Context, req *corev1.TriggerWorkflowRequest) (*corev1.TriggerWorkflowResponse, error) {
	f.lastTriggerReq = req
	return &corev1.TriggerWorkflowResponse{
		Run: &corev1.WorkflowRun{
			Id:         "wrun_trig_1",
			Account:    req.GetAccount(),
			WorkflowId: req.GetWorkflowId(),
			Phase:      "queued",
			Attempt:    1,
		},
	}, nil
}

func (f *fakeWorkflowServer) RerunRun(_ context.Context, req *corev1.RerunRunRequest) (*corev1.RerunRunResponse, error) {
	f.lastRerunReq = req
	return &corev1.RerunRunResponse{
		Run: &corev1.WorkflowRun{
			Id:         "wrun_retry_2",
			WorkflowId: "app/ci",
			Phase:      "queued",
			Attempt:    2,
		},
	}, nil
}

func (f *fakeWorkflowServer) CancelRun(_ context.Context, req *corev1.CancelRunRequest) (*corev1.CancelRunResponse, error) {
	f.lastCancelReq = req
	return &corev1.CancelRunResponse{
		Run: &corev1.WorkflowRun{
			Id:         req.GetRunId(),
			WorkflowId: "app/ci",
			Phase:      "completed",
			Conclusion: "canceled",
		},
	}, nil
}

func (f *fakeWorkflowServer) ApproveSliceBinding(_ context.Context, req *corev1.ApproveSliceBindingRequest) (*corev1.WorkflowSliceGrant, error) {
	f.lastGrantReq = req
	return &corev1.WorkflowSliceGrant{
		Account:           req.GetAccount(),
		WorkflowId:        req.GetWorkflowId(),
		TargetSliceHandle: req.GetTargetSlice(),
		TargetSliceId:     "sl_1",
		Active:            true,
		AuthorityDigest:   "sha256:auth1",
	}, nil
}

func (f *fakeWorkflowServer) RevokeSliceBinding(_ context.Context, req *corev1.RevokeSliceBindingRequest) (*corev1.RevokeSliceBindingResponse, error) {
	f.lastRevokeReq = req
	return &corev1.RevokeSliceBindingResponse{
		RevokedGrants: 1,
		CanceledRuns:  2,
	}, nil
}

func (f *fakeWorkflowServer) ListSliceBindings(_ context.Context, _ *corev1.ListSliceBindingsRequest) (*corev1.ListSliceBindingsResponse, error) {
	return &corev1.ListSliceBindingsResponse{Grants: f.grants}, nil
}

func (f *fakeWorkflowServer) ListRunners(_ context.Context, _ *corev1.ListRunnersRequest) (*corev1.ListRunnersResponse, error) {
	return &corev1.ListRunnersResponse{Runners: f.runners}, nil
}

func TestWorkflowCommandAliasesCleanBreak(t *testing.T) {
	cmd := NewCommand(&wfTestApp{cwd: t.TempDir()}, &clibase.Options{Format: "text"}, Deps{})
	if cmd.Use != "workflow" {
		t.Fatalf("Use = %q, want workflow", cmd.Use)
	}
	aliases := map[string]bool{}
	for _, a := range cmd.Aliases {
		aliases[a] = true
	}
	if !aliases["wf"] || !aliases["workflows"] {
		t.Fatalf("expected wf and workflows aliases, got %v", cmd.Aliases)
	}
	for _, forbidden := range []string{"auto", "automation", "automations"} {
		if aliases[forbidden] {
			t.Fatalf("clean break violated: forbidden alias %q present on gs workflow", forbidden)
		}
	}
	// Verify all required v2 subcommands are registered.
	for _, sub := range []string{"ls", "runs", "show", "logs", "watch", "run", "rerun", "cancel", "inspect", "validate", "grant-slice", "revoke-slice", "slice-grants"} {
		found, _, err := cmd.Find([]string{sub})
		if err != nil || found == nil || found == cmd {
			t.Errorf("missing expected subcommand %q (err=%v)", sub, err)
		}
	}
}

func TestWorkflowCommandsEndToEndWithFakeServer(t *testing.T) {
	srv := &fakeWorkflowServer{
		workflows: []*corev1.WorkflowDefinition{
			{
				Id:      "app/ci",
				Name:    "ci",
				Folder:  "/acme/app",
				Action:  "bash",
				On:      []string{"changeset", "manual"},
				Enabled: true,
				Checks: []*corev1.WorkflowCheckDeclaration{
					{CheckKey: "app/ci", Name: "ci", Required: true, LocalCi: "review"},
				},
			},
		},
		runs: []*corev1.WorkflowRun{
			{
				Id:         "wrun_1",
				Account:    "acme",
				WorkflowId: "app/ci",
				Phase:      "completed",
				Conclusion: "failure",
				Attempt:    1,
				EventKind:  "changeset",
				CreatedAt:  "2026-12-28T00:00:00Z",
			},
		},
		grants: []*corev1.WorkflowSliceGrant{
			{
				Account:           "acme",
				WorkflowId:        "ops/deploy",
				TargetSliceHandle: "acme/prod",
				TargetSliceId:     "sl_1",
				Active:            true,
			},
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterWorkflowServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	corev1.RegisterRunnerServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	var stdout, stderr bytes.Buffer
	app := &wfTestApp{
		cwd:    t.TempDir(),
		conn:   conn,
		stdout: &stdout,
		stderr: &stderr,
	}
	opts := clibase.Options{Format: "json"}
	var validatedParams ConfigValidateParams
	deps := Deps{
		EvaluateConfigValidation: func(_ context.Context, _ clibase.Options, params ConfigValidateParams) (ConfigValidateResult, error) {
			validatedParams = params
			return ConfigValidateResult{
				Valid: true,
				Files: []ConfigValidateFile{{Path: ".gitslice/config.yaml", Valid: true, EntryCount: 1}},
			}, nil
		},
	}

	execCmd := func(args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		cmd := NewCommand(app, &opts, deps)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("workflow %v failed: %v", args, err)
		}
		return stdout.String()
	}

	// ls
	out := execCmd("ls", "--all")
	if !strings.Contains(out, `"app/ci"`) {
		t.Fatalf("ls output = %s, want app/ci", out)
	}

	// show run & show workflow
	out = execCmd("show", "wrun_1")
	if !strings.Contains(out, `"wrun_1"`) {
		t.Fatalf("show run output = %s, want wrun_1", out)
	}
	out = execCmd("show", "app/ci")
	if !strings.Contains(out, `"app/ci"`) {
		t.Fatalf("show workflow output = %s, want app/ci", out)
	}

	// runs
	out = execCmd("runs")
	if !strings.Contains(out, `"wrun_1"`) {
		t.Fatalf("runs output = %s, want wrun_1", out)
	}

	// run (trigger)
	out = execCmd("run", "app/ci", "--input", "env=staging", "--idempotency-key", "idem-1")
	if !strings.Contains(out, `"wrun_trig_1"`) || srv.lastTriggerReq.GetInputs()["env"] != "staging" || srv.lastTriggerReq.GetIdempotencyKey() != "idem-1" {
		t.Fatalf("trigger output=%s req=%+v", out, srv.lastTriggerReq)
	}

	// rerun
	out = execCmd("rerun", "wrun_1", "--step", "build")
	if !strings.Contains(out, `"wrun_retry_2"`) || srv.lastRerunReq.GetStepKey() != "build" {
		t.Fatalf("rerun output=%s req=%+v", out, srv.lastRerunReq)
	}

	// cancel
	out = execCmd("cancel", "wrun_1", "--reason", "superseded")
	if !strings.Contains(out, `"canceled"`) || srv.lastCancelReq.GetReason() != "superseded" {
		t.Fatalf("cancel output=%s req=%+v", out, srv.lastCancelReq)
	}

	// inspect
	out = execCmd("inspect", "app/ci")
	if !strings.Contains(out, `"app/ci"`) {
		t.Fatalf("inspect output = %s, want app/ci", out)
	}

	// validate
	out = execCmd("validate")
	if !validatedParams.WorkflowMode || validatedParams.Kind != "workflows" || !strings.Contains(out, `"valid":true`) {
		t.Fatalf("validate params=%+v out=%s", validatedParams, out)
	}

	// grant-slice, revoke-slice, slice-grants
	out = execCmd("grant-slice", "ops/deploy", "acme/prod")
	if !strings.Contains(out, `"sl_1"`) || srv.lastGrantReq.GetTargetSlice() != "acme/prod" {
		t.Fatalf("grant-slice out=%s req=%+v", out, srv.lastGrantReq)
	}
	out = execCmd("revoke-slice", "ops/deploy", "acme/prod")
	if !strings.Contains(out, `"revoked_grants":1`) || !strings.Contains(out, `"canceled_runs":2`) {
		t.Fatalf("revoke-slice out=%s", out)
	}
	out = execCmd("slice-grants")
	if !strings.Contains(out, `"ops/deploy"`) {
		t.Fatalf("slice-grants out=%s", out)
	}
}

func TestCheckDaemonWatchReportsOfflineRunnerOnce(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 30, 0, 0, time.UTC)
	srv := &fakeWorkflowServer{
		runs: []*corev1.WorkflowRun{
			{
				Id:                 "wrun_q1",
				Account:            "acme",
				WorkflowId:         "app/unit",
				Phase:              "queued",
				AssignedRunnerId:   "runner_1",
				AssignedRunnerName: "mac-studio",
			},
		},
		runners: []*corev1.Runner{
			{
				Id:          "runner_1",
				Name:        "mac-studio",
				DisplayName: "Mac Studio",
				Status:      "offline",
				LastSeenAt:  "2026-12-28T12:07:00Z",
			},
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterWorkflowServiceServer(gs, srv)
	corev1.RegisterRunnerServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	var out bytes.Buffer
	watch := NewCheckDaemonWatch(&out, nil)
	watch.now = func() time.Time { return now }

	watch.Look(context.Background(), conn, workspace.UserConfig{}, "cs_1", "app/unit", true)
	if !strings.Contains(out.String(), "CI runner Mac Studio is offline (last seen 12:07 UTC, 23m ago)") {
		t.Fatalf("unexpected offline notice: %q", out.String())
	}

	// Second look while still offline emits nothing.
	out.Reset()
	watch.Look(context.Background(), conn, workspace.UserConfig{}, "cs_1", "app/unit", true)
	if out.Len() != 0 {
		t.Fatalf("expected duplicate offline notice to be suppressed, got %q", out.String())
	}
}

func TestResolveLocalBashChecksV2ConfigAndContainerSpecDigest(t *testing.T) {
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
	mustWrite("acme/app/.gitslice/config.yaml", `version: 2
checks:
  unit:
    runs_on: pool
    container:
      image: golang:1.24
    run: go test ./...
  secret-check:
    runs_on: pool
    container:
      image: golang:1.24
    secrets: [API_KEY]
    run: echo secret
`)
	disk := WorkspaceDiskTreeReader{Root: wsRoot, IncludedPaths: []string{"/acme/app"}}
	specs, skipped := ResolveLocalBashChecks(context.Background(), disk, []string{"/acme/app/main.go"})
	if len(specs) != 1 || specs[0].Exec.Name != "app/unit" || specs[0].Exec.Image != "golang:1.24" || !specs[0].Exec.Required {
		t.Fatalf("specs = %+v, want 1 runnable app/unit", specs)
	}
	if len(specs[0].CheckKeys) != 1 || specs[0].CheckKeys[0] != "app/unit" {
		t.Fatalf("checkKeys = %v, want [app/unit]", specs[0].CheckKeys)
	}
	if !strings.HasPrefix(specs[0].ContainerSpecDigest, "sha256:") {
		t.Fatalf("ContainerSpecDigest = %q, want sha256:...", specs[0].ContainerSpecDigest)
	}
	if len(skipped) != 1 || skipped[0].Name != "app/secret-check" {
		t.Fatalf("skipped = %+v, want [app/secret-check]", skipped)
	}
}
