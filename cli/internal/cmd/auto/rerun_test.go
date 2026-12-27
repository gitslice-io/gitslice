package auto

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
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

type fakeRerunServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedAutomationServiceServer

	mu              sync.Mutex
	changesets      map[string]*corev1.Changeset
	checkRuns       []*corev1.CheckRun
	autoRuns        []*corev1.AutomationRun
	rerunCheckCalls []string
	rerunAutoCalls  []string
	rerunCheckErrs  map[string]error
	rerunAutoErrs   map[string]error
	enqueueCalls    []*corev1.EnqueueLandRequest
}

func newFakeRerunServer() *fakeRerunServer {
	return &fakeRerunServer{
		changesets: map[string]*corev1.Changeset{
			"cs_79ad586afc0000000000": {
				Id:                "cs_79ad586afc0000000000",
				Status:            "draft",
				CurrentPatchsetId: "ps_1",
				AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
			},
		},
		rerunCheckErrs: map[string]error{},
		rerunAutoErrs:  map[string]error{},
	}
}

func (s *fakeRerunServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := strings.TrimSpace(req.GetChangesetId())
	for k, cs := range s.changesets {
		if k == id || strings.TrimPrefix(k, "cs_") == id || strings.HasPrefix(strings.TrimPrefix(k, "cs_"), id) {
			return cs, nil
		}
	}
	return nil, grpcstatus.Errorf(codes.NotFound, "changeset %s not found", id)
}

func (s *fakeRerunServer) ListCheckRuns(_ context.Context, _ *corev1.ListCheckRunsRequest) (*corev1.ListCheckRunsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &corev1.ListCheckRunsResponse{Runs: s.checkRuns}, nil
}

func (s *fakeRerunServer) GetCheckRun(_ context.Context, req *corev1.GetCheckRunRequest) (*corev1.CheckRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.checkRuns {
		if r.GetId() == req.GetRunId() {
			return r, nil
		}
	}
	return nil, grpcstatus.Error(codes.NotFound, "check run not found")
}

func (s *fakeRerunServer) RerunCheck(_ context.Context, req *corev1.RerunCheckRequest) (*corev1.CheckRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rerunCheckCalls = append(s.rerunCheckCalls, req.GetRunId())
	if err, ok := s.rerunCheckErrs[req.GetRunId()]; ok {
		return nil, err
	}
	for _, r := range s.checkRuns {
		if r.GetId() == req.GetRunId() {
			return &corev1.CheckRun{
				Id:          r.GetId() + "_retry",
				ChangesetId: r.GetChangesetId(),
				PatchsetId:  r.GetPatchsetId(),
				CheckName:   r.GetCheckName(),
				Status:      "queued",
				Attempt:     r.GetAttempt() + 1,
			}, nil
		}
	}
	return nil, grpcstatus.Error(codes.NotFound, "check run not found")
}

func (s *fakeRerunServer) ListAutomationRuns(_ context.Context, _ *corev1.ListAutomationRunsRequest) (*corev1.ListAutomationRunsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &corev1.ListAutomationRunsResponse{Runs: s.autoRuns}, nil
}

func (s *fakeRerunServer) RerunAutomationRun(_ context.Context, req *corev1.RerunAutomationRunRequest) (*corev1.AutomationRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rerunAutoCalls = append(s.rerunAutoCalls, req.GetRunId())
	if err, ok := s.rerunAutoErrs[req.GetRunId()]; ok {
		return nil, err
	}
	for _, r := range s.autoRuns {
		if r.GetId() == req.GetRunId() {
			return &corev1.AutomationRun{
				Id:           r.GetId() + "_retry",
				AutomationId: r.GetAutomationId(),
				ChangesetId:  r.GetChangesetId(),
				PatchsetId:   r.GetPatchsetId(),
				Status:       "queued",
			}, nil
		}
	}
	return nil, grpcstatus.Error(codes.NotFound, "automation run not found")
}

func (s *fakeRerunServer) EnqueueLand(_ context.Context, req *corev1.EnqueueLandRequest) (*corev1.LandQueueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enqueueCalls = append(s.enqueueCalls, req)
	return &corev1.LandQueueEntry{
		Id:            "lq_1",
		ChangesetId:   req.GetChangesetId(),
		State:         "queued",
		Position:      1,
		AutoMerge:     req.GetAutoMerge(),
		WaitForChecks: req.GetWaitForChecks(),
	}, nil
}

type rerunDialApp struct {
	*stubApp
	addr string
}

func (a *rerunDialApp) DialServer(_ context.Context, addr string) (*grpc.ClientConn, error) {
	return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
}

func (a *rerunDialApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	conn, err := a.DialServer(ctx, a.addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(&rerunStubSession{ctx: ctx, conn: conn})
}

type rerunStubSession struct {
	clibase.Session
	ctx  context.Context
	conn *grpc.ClientConn
}

func (s *rerunStubSession) Ctx() context.Context                        { return s.ctx }
func (s *rerunStubSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *rerunStubSession) Conn() *grpc.ClientConn                      { return s.conn }
func (s *rerunStubSession) Config() workspace.UserConfig                { return workspace.UserConfig{} }
func (s *rerunStubSession) Changeset() corev1.ChangesetServiceClient {
	return corev1.NewChangesetServiceClient(s.conn)
}
func (s *rerunStubSession) Check() corev1.CheckServiceClient {
	return corev1.NewCheckServiceClient(s.conn)
}
func (s *rerunStubSession) Automation() corev1.AutomationServiceClient {
	return corev1.NewAutomationServiceClient(s.conn)
}
func (s *rerunStubSession) ResolveAccount(raw string) (string, error) {
	if strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw), nil
	}
	return "gitslice", nil
}
func (s *rerunStubSession) GetChangeset(id string) (*corev1.Changeset, error) {
	return corev1.NewChangesetServiceClient(s.conn).GetChangeset(s.ctx, &corev1.GetChangesetRequest{ChangesetId: id})
}

func startFakeRerunGRPC(t *testing.T, srv *fakeRerunServer) (*rerunDialApp, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	corev1.RegisterAutomationServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})

	base := newStubApp(t.TempDir())
	// Simulate running completely outside any local workspace!
	base.wsErr = workspace.ErrNotInWorkspace
	base.userCfg = workspace.UserConfig{ServerAddr: lis.Addr().String(), Token: "tok"}
	return &rerunDialApp{stubApp: base, addr: lis.Addr().String()}, lis.Addr().String()
}

func TestAutoRerunByNameOutsideWorkspace(t *testing.T) {
	srv := newFakeRerunServer()
	srv.checkRuns = []*corev1.CheckRun{
		{Id: "run_test1", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", CheckName: "gitslice/src/test", Status: "failed", Attempt: 1},
		{Id: "run_vet1", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", CheckName: "gitslice/src/vet", Status: "passed", Attempt: 1},
	}
	srv.autoRuns = []*corev1.AutomationRun{
		{Id: "arun_deploy1", AutomationId: "gitslice/ops/deploy-preview", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", Status: "failed"},
	}
	app, _ := startFakeRerunGRPC(t, srv)
	opts := clibase.Options{Format: "text", NonInteractive: true}

	// 1. Short basename "test" resolves gitslice/src/test outside a workspace.
	cmd := NewCommand(app, &opts, Deps{})
	cmd.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "test"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rerun by basename failed: %v", err)
	}
	if len(srv.rerunCheckCalls) != 1 || srv.rerunCheckCalls[0] != "run_test1" {
		t.Fatalf("rerunCheckCalls = %v, want [run_test1]", srv.rerunCheckCalls)
	}

	// 2. Trailing path suffix "src/test" resolves gitslice/src/test.
	app.stdout.Reset()
	cmd2 := NewCommand(app, &opts, Deps{})
	cmd2.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "src/test"})
	if err := cmd2.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rerun by path suffix failed: %v", err)
	}
	if len(srv.rerunCheckCalls) != 2 || srv.rerunCheckCalls[1] != "run_test1" {
		t.Fatalf("rerunCheckCalls = %v, want second call run_test1", srv.rerunCheckCalls)
	}

	// 3. Automation name fallback resolves gitslice/ops/deploy-preview when no CheckRun matches.
	app.stdout.Reset()
	cmd3 := NewCommand(app, &opts, Deps{})
	cmd3.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "deploy-preview"})
	if err := cmd3.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rerun by automation name failed: %v", err)
	}
	if len(srv.rerunAutoCalls) != 1 || srv.rerunAutoCalls[0] != "arun_deploy1" {
		t.Fatalf("rerunAutoCalls = %v, want [arun_deploy1]", srv.rerunAutoCalls)
	}

	// 4. Ambiguous suffix reports both matching names, while exact suffix resolves.
	srv.checkRuns = append(srv.checkRuns, &corev1.CheckRun{
		Id: "run_web_test", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", CheckName: "gitslice/web/test", Status: "failed", Attempt: 1,
	})
	cmdAmbig := NewCommand(app, &opts, Deps{})
	cmdAmbig.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "test"})
	err := cmdAmbig.ExecuteContext(context.Background())
	if !clibase.IsUserErrorCode(err, "ambiguous_check") || !strings.Contains(err.Error(), "gitslice/src/test") || !strings.Contains(err.Error(), "gitslice/web/test") {
		t.Fatalf("expected ambiguous_check listing both checks, got: %v", err)
	}

	cmdExactSuffix := NewCommand(app, &opts, Deps{})
	cmdExactSuffix.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "web/test"})
	if err := cmdExactSuffix.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("disambiguated path suffix web/test failed: %v", err)
	}
	if srv.rerunCheckCalls[len(srv.rerunCheckCalls)-1] != "run_web_test" {
		t.Fatalf("last rerunCheckCall = %q, want run_web_test", srv.rerunCheckCalls[len(srv.rerunCheckCalls)-1])
	}
}

func TestAutoRerunFailedDeduplicatesLinkedRunsAndPropagatesErrors(t *testing.T) {
	srv := newFakeRerunServer()
	srv.checkRuns = []*corev1.CheckRun{
		{Id: "run_pass", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", CheckName: "src/vet", Status: "passed", Attempt: 1},
		{Id: "run_fail1", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", CheckName: "src/test", Status: "failed", Attempt: 1, AutomationRunId: "arun_linked"},
	}
	srv.autoRuns = []*corev1.AutomationRun{
		{Id: "arun_linked", AutomationId: "src/test", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", Status: "failed"},
		{Id: "arun_unlinked", AutomationId: "deploy-preview", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", Status: "timed_out"},
	}
	app, _ := startFakeRerunGRPC(t, srv)
	opts := clibase.Options{Format: "text", NonInteractive: true}

	cmd := NewCommand(app, &opts, Deps{})
	cmd.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "--failed"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs auto rerun --failed failed: %v", err)
	}
	if len(srv.rerunCheckCalls) != 1 || srv.rerunCheckCalls[0] != "run_fail1" {
		t.Fatalf("rerunCheckCalls = %v, want [run_fail1]", srv.rerunCheckCalls)
	}
	if len(srv.rerunAutoCalls) != 1 || srv.rerunAutoCalls[0] != "arun_unlinked" {
		t.Fatalf("rerunAutoCalls = %v, want [arun_unlinked] (must not double-rerun arun_linked)", srv.rerunAutoCalls)
	}

	// If ALL failed checks are un-rerunnable (e.g. external github-ci), error must NOT be swallowed.
	srv2 := newFakeRerunServer()
	srv2.checkRuns = []*corev1.CheckRun{
		{Id: "run_ext", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", CheckName: "github-ci", Status: "failed", Attempt: 1},
	}
	srv2.rerunCheckErrs["run_ext"] = grpcstatus.Error(codes.FailedPrecondition, "external checks cannot be rerun by server")
	app2, _ := startFakeRerunGRPC(t, srv2)
	cmd2 := NewCommand(app2, &opts, Deps{})
	cmd2.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "--failed"})
	if err := cmd2.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "rerun_failed") {
		t.Fatalf("expected rerun_failed when all failed checks are skipped, got %v", err)
	}
}

func TestAutoRerunRelandFlagsAndJSONWorkflow(t *testing.T) {
	srv := newFakeRerunServer()
	srv.checkRuns = []*corev1.CheckRun{
		{Id: "run_test1", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", CheckName: "src/test", Status: "failed", Attempt: 1},
	}
	app, _ := startFakeRerunGRPC(t, srv)

	// 1. Watch flags without --reland must fail cleanly.
	for _, flagArgs := range [][]string{
		{"rerun", "--changeset", "79ad586afc", "--failed", "--wait"},
		{"rerun", "--changeset", "79ad586afc", "--failed", "--no-watch"},
		{"rerun", "--changeset", "79ad586afc", "--failed", "--watch-timeout", "10m"},
		{"rerun", "--changeset", "79ad586afc", "--failed", "--reland", "--wait", "--no-watch"},
	} {
		opts := clibase.Options{Format: "text", NonInteractive: true}
		cmd := NewCommand(app, &opts, Deps{})
		cmd.SetArgs(flagArgs)
		if err := cmd.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "invalid_args") {
			t.Fatalf("args %v err = %v, want invalid_args", flagArgs, err)
		}
	}

	// 2. --reland --watch-timeout 25m invokes LandChangeset with Wait=true, WatchTimeout=25m.
	var capturedCS string
	var capturedLandOpts LandRelandOptions
	deps := Deps{
		LandChangeset: func(_ context.Context, _ clibase.Options, csID string, lo LandRelandOptions) (LandRelandResult, error) {
			capturedCS = csID
			capturedLandOpts = lo
			return LandRelandResult{
				ID:          "lq_1",
				ChangesetID: csID,
				Changeset:   "79ad586afc",
				State:       "landed",
				CommitID:    "commit_reland_1",
			}, nil
		},
	}

	jsonOpts := clibase.Options{Format: "json", NonInteractive: true}
	cmd := NewCommand(app, &jsonOpts, deps)
	cmd.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "--failed", "--reland", "--watch-timeout", "25m"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rerun --failed --reland --watch-timeout failed: %v", err)
	}
	if capturedCS != "cs_79ad586afc0000000000" || !capturedLandOpts.Wait || capturedLandOpts.WatchTimeout != 25*time.Minute || !capturedLandOpts.SuppressOutput {
		t.Fatalf("captured land call = (%q, %+v)", capturedCS, capturedLandOpts)
	}
	var parsed map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("expected single valid JSON document on stdout, got err=%v:\n%s", err, app.stdout.String())
	}
	landObj, ok := parsed["land"].(map[string]any)
	if !ok || landObj["state"] != "landed" {
		t.Fatalf("JSON missing land.state=landed: %+v", parsed)
	}

	// 3. Single check by name with --reland --json emits combined JSON and queues land without waiting.
	app.stdout.Reset()
	capturedLandOpts = LandRelandOptions{}
	cmdSingle := NewCommand(app, &jsonOpts, deps)
	cmdSingle.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "test", "--reland"})
	if err := cmdSingle.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rerun <check> --reland failed: %v", err)
	}
	if capturedLandOpts.Wait {
		t.Fatalf("plain --reland without --wait/--watch-timeout should default to Wait=false, got %+v", capturedLandOpts)
	}
	var singleParsed map[string]any
	if err := json.Unmarshal(app.stdout.Bytes(), &singleParsed); err != nil {
		t.Fatalf("expected single valid JSON document on stdout: %v\n%s", err, app.stdout.String())
	}
	if _, ok := singleParsed["check"].(map[string]any); !ok {
		t.Fatalf("expected check object in single --reland JSON: %+v", singleParsed)
	}
	if _, ok := singleParsed["land"].(map[string]any); !ok {
		t.Fatalf("expected land object in single --reland JSON: %+v", singleParsed)
	}

	// 4. --failed --reland when 0 checks are failed still proceeds to reland!
	app.stdout.Reset()
	srv.checkRuns = []*corev1.CheckRun{
		{Id: "run_pass", ChangesetId: "cs_79ad586afc0000000000", PatchsetId: "ps_1", CheckName: "src/test", Status: "passed", Attempt: 2},
	}
	capturedCS = ""
	textOpts := clibase.Options{Format: "text", NonInteractive: true}
	cmdZeroFailed := NewCommand(app, &textOpts, deps)
	cmdZeroFailed.SetArgs([]string{"rerun", "--changeset", "79ad586afc", "--failed", "--reland"})
	if err := cmdZeroFailed.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rerun --failed --reland with 0 failed checks failed: %v", err)
	}
	if capturedCS != "cs_79ad586afc0000000000" {
		t.Fatalf("expected LandChangeset to still be called when 0 failed checks exist, got %q", capturedCS)
	}
}
