package changeset

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeLandWatchServer struct {
	*fakePushLandServer
	corev1.UnimplementedCheckServiceServer

	checkMu         sync.Mutex
	checkRunSeq     [][]*corev1.CheckRun
	checkListCalls  int
	rerunCheckCalls []string
	rerunCheckErrs  map[string]error
	autoRuns        []*corev1.AutomationRun
	rerunAutoCalls  []string
	eventLog        []string
}

func newFakeLandWatchServer() *fakeLandWatchServer {
	return &fakeLandWatchServer{
		fakePushLandServer: newFakePushLandServer(),
		rerunCheckErrs:     map[string]error{},
	}
}

func (s *fakeLandWatchServer) recordEvent(ev string) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	s.eventLog = append(s.eventLog, ev)
}

func (s *fakeLandWatchServer) EnqueueLand(ctx context.Context, req *corev1.EnqueueLandRequest) (*corev1.LandQueueEntry, error) {
	s.recordEvent("EnqueueLand:" + req.GetChangesetId())
	return s.fakePushLandServer.EnqueueLand(ctx, req)
}

func (s *fakeLandWatchServer) ListCheckRuns(_ context.Context, _ *corev1.ListCheckRunsRequest) (*corev1.ListCheckRunsResponse, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	idx := s.checkListCalls
	s.checkListCalls++
	if len(s.checkRunSeq) == 0 {
		return &corev1.ListCheckRunsResponse{}, nil
	}
	if idx >= len(s.checkRunSeq) {
		idx = len(s.checkRunSeq) - 1
	}
	return &corev1.ListCheckRunsResponse{Runs: s.checkRunSeq[idx]}, nil
}

func (s *fakeLandWatchServer) RerunCheck(_ context.Context, req *corev1.RerunCheckRequest) (*corev1.CheckRun, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	s.eventLog = append(s.eventLog, "RerunCheck:"+req.GetRunId())
	s.rerunCheckCalls = append(s.rerunCheckCalls, req.GetRunId())
	if err, ok := s.rerunCheckErrs[req.GetRunId()]; ok {
		return nil, err
	}
	if len(s.checkRunSeq) > 0 {
		for _, r := range s.checkRunSeq[0] {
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
	}
	return nil, grpcstatus.Error(codes.NotFound, "check run not found")
}

func (s *fakeLandWatchServer) ListAutomationRuns(_ context.Context, _ *corev1.ListAutomationRunsRequest) (*corev1.ListAutomationRunsResponse, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	return &corev1.ListAutomationRunsResponse{Runs: s.autoRuns}, nil
}

func (s *fakeLandWatchServer) RerunAutomationRun(_ context.Context, req *corev1.RerunAutomationRunRequest) (*corev1.AutomationRun, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	s.eventLog = append(s.eventLog, "RerunAutomation:"+req.GetRunId())
	s.rerunAutoCalls = append(s.rerunAutoCalls, req.GetRunId())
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

func startFakeLandWatchGRPC(t *testing.T, srv *fakeLandWatchServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterChangesetStackServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	corev1.RegisterAutomationServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func seedFakeLandChangeset(srv *fakeLandWatchServer, csID string) {
	srv.changesets[csID] = &corev1.Changeset{
		Id:                csID,
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		TargetRef:         "refs/global/main",
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
		SubmitRequirements: &corev1.SubmitRequirements{
			RequiredChecks: []string{"src/test"},
		},
		Patchsets: []*corev1.Patchset{
			{Id: "ps_1", Number: 1},
		},
	}
}

func TestResolveLandAndSubmitWatchFlags(t *testing.T) {
	cases := []struct {
		name        string
		waitFlag    bool
		noWatch     bool
		timeoutSet  bool
		wantWait    bool
		wantErrCode string
	}{
		{name: "default fast enqueue", wantWait: false},
		{name: "explicit --wait", waitFlag: true, wantWait: true},
		{name: "explicit --watch-timeout implies wait", timeoutSet: true, wantWait: true},
		{name: "explicit --no-watch", noWatch: true, wantWait: false},
		{name: "--watch-timeout with --no-watch opts out", noWatch: true, timeoutSet: true, wantWait: false},
		{name: "--wait and --no-watch conflict", waitFlag: true, noWatch: true, wantErrCode: "invalid_args"},
	}
	for _, tc := range cases {
		t.Run("land/"+tc.name, func(t *testing.T) {
			got, err := ResolveLandWatchFlags(tc.waitFlag, tc.noWatch, tc.timeoutSet)
			if tc.wantErrCode != "" {
				if !clibase.IsUserErrorCode(err, tc.wantErrCode) {
					t.Fatalf("err = %v, want code %q", err, tc.wantErrCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != tc.wantWait {
				t.Fatalf("wait = %v, want %v", got, tc.wantWait)
			}
		})
	}

	if w, err := ResolveSubmitWatchFlags(false, false); err != nil || !w {
		t.Fatalf("submit default = (%v, %v), want (true, nil)", w, err)
	}
	if w, err := ResolveSubmitWatchFlags(true, false); err != nil || !w {
		t.Fatalf("submit --wait = (%v, %v), want (true, nil)", w, err)
	}
	if w, err := ResolveSubmitWatchFlags(false, true); err != nil || w {
		t.Fatalf("submit --no-watch = (%v, %v), want (false, nil)", w, err)
	}
	if _, err := ResolveSubmitWatchFlags(true, true); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("submit --wait --no-watch err = %v, want invalid_args", err)
	}
}

func TestTopLevelLandWatchTimeoutImpliesWaitAndStreamsCheckProgress(t *testing.T) {
	srv := newFakeLandWatchServer()
	seedFakeLandChangeset(srv, "cs_1000000001")
	srv.statusSeq = []*corev1.LandQueueEntry{
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "validating", FailureReason: `waiting for required check "src/test" (running)`},
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "landed", CommitId: "commit_42", TargetRef: "refs/global/main"},
	}
	srv.checkRunSeq = [][]*corev1.CheckRun{
		{{Id: "run_1", PatchsetId: "ps_1", CheckName: "src/test", Status: "running"}},
		{{Id: "run_1", PatchsetId: "ps_1", CheckName: "src/test", Status: "passed", DurationMs: 1200}},
	}
	addr := startFakeLandWatchGRPC(t, srv)
	app, deps, _ := setupPushLandWorkspace(t, addr)

	// 1. Explicit --watch-timeout 25m MUST block until landed and stream live check progress.
	opts := clibase.Options{Format: "text", NonInteractive: true}
	cmd := NewTopLevelLandCommand(app, &opts, deps)
	cmd.SetArgs([]string{"cs_1000000001", "--no-push", "--watch-timeout", "25m"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs land --watch-timeout 25m failed: %v\nstderr:\n%s", err, app.stderr.String())
	}
	if len(srv.statusCalls) < 2 {
		t.Fatalf("expected GetLandStatus polling when --watch-timeout is set, got %d calls", len(srv.statusCalls))
	}
	if !strings.Contains(app.stdout.String(), "landed 1000000001 to refs/global/main") {
		t.Fatalf("expected landed output on stdout:\n%s", app.stdout.String())
	}
	stderr := app.stderr.String()
	for _, want := range []string{"waiting for 1000000001 to land", "check src/test: running", "check src/test: passed", "land 1000000001: validating", "land 1000000001: landed"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr missing %q:\n%s", want, stderr)
		}
	}

	// 2. Default (no --wait, no --watch-timeout) returns immediately without polling.
	app.stdout.Reset()
	app.stderr.Reset()
	srv.statusCalls = nil
	cmdDefault := NewTopLevelLandCommand(app, &opts, deps)
	cmdDefault.SetArgs([]string{"cs_1000000001", "--no-push"})
	if err := cmdDefault.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("default gs land failed: %v", err)
	}
	if len(srv.statusCalls) != 0 {
		t.Fatalf("default gs land should not poll GetLandStatus, got %d calls", len(srv.statusCalls))
	}
	if !strings.Contains(app.stdout.String(), "queued 1000000001 to land") {
		t.Fatalf("expected fast-enqueue queued message:\n%s", app.stdout.String())
	}

	// 3. Explicit --watch-timeout with --no-watch opts out of waiting.
	app.stdout.Reset()
	app.stderr.Reset()
	srv.statusCalls = nil
	cmdNoWatch := NewTopLevelLandCommand(app, &opts, deps)
	cmdNoWatch.SetArgs([]string{"cs_1000000001", "--no-push", "--watch-timeout", "25m", "--no-watch"})
	if err := cmdNoWatch.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs land --no-watch failed: %v", err)
	}
	if len(srv.statusCalls) != 0 {
		t.Fatalf("--no-watch should not poll GetLandStatus, got %d calls", len(srv.statusCalls))
	}

	// 4. --wait and --no-watch together are rejected.
	cmdConflict := NewTopLevelLandCommand(app, &opts, deps)
	cmdConflict.SetArgs([]string{"cs_1000000001", "--no-push", "--wait", "--no-watch"})
	if err := cmdConflict.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args for --wait --no-watch, got %v", err)
	}
}

func TestTopLevelLandWaitEvictedPrintsCheckLogTailAndRecoveryHint(t *testing.T) {
	srv := newFakeLandWatchServer()
	seedFakeLandChangeset(srv, "cs_1000000001")
	srv.statusSeq = []*corev1.LandQueueEntry{
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "evicted", FailureReason: `required check "src/test" status is failed`},
	}
	srv.checkRunSeq = [][]*corev1.CheckRun{
		{{Id: "run_fail1", PatchsetId: "ps_1", CheckName: "src/test", Status: "running"}},
		{{Id: "run_fail1", PatchsetId: "ps_1", CheckName: "src/test", Status: "failed", Summary: "exit status 1"}},
	}
	addr := startFakeLandWatchGRPC(t, srv)
	app, deps, _ := setupPushLandWorkspace(t, addr)

	var printedLogRuns []string
	deps.PrintCheckRunLogTail = func(_ context.Context, _ *grpc.ClientConn, _ workspace.UserConfig, run *corev1.CheckRun) {
		printedLogRuns = append(printedLogRuns, run.GetId())
	}

	opts := clibase.Options{Format: "text", NonInteractive: true}
	cmd := NewTopLevelLandCommand(app, &opts, deps)
	cmd.SetArgs([]string{"cs_1000000001", "--no-push", "--wait"})
	err := cmd.ExecuteContext(context.Background())
	if !clibase.IsUserErrorCode(err, "land_evicted") {
		t.Fatalf("expected land_evicted error, got %v", err)
	}
	if !strings.Contains(err.Error(), "gs auto rerun --changeset 1000000001 --failed --reland --wait") ||
		!strings.Contains(err.Error(), "gs land 1000000001 --retry-failed --wait") {
		t.Fatalf("expected flaky-check recovery hint in error, got: %v", err)
	}
	if len(printedLogRuns) != 1 || printedLogRuns[0] != "run_fail1" {
		t.Fatalf("PrintCheckRunLogTail calls = %v, want [run_fail1]", printedLogRuns)
	}
	if !strings.Contains(app.stderr.String(), "check src/test: failed (run_fail1; exit status 1)") {
		t.Fatalf("stderr missing check failure transition:\n%s", app.stderr.String())
	}
}

func TestTopLevelLandRetryFailedRerunsBeforeEnqueueAndWatches(t *testing.T) {
	srv := newFakeLandWatchServer()
	seedFakeLandChangeset(srv, "cs_1000000001")
	srv.checkRunSeq = [][]*corev1.CheckRun{
		{
			{Id: "run_vet", PatchsetId: "ps_1", CheckName: "src/vet", Status: "passed", Attempt: 1},
			{Id: "run_test", PatchsetId: "ps_1", CheckName: "src/test", Status: "failed", Attempt: 1, AutomationRunId: "arun_linked"},
		},
		{
			{Id: "run_vet", PatchsetId: "ps_1", CheckName: "src/vet", Status: "passed", Attempt: 1},
			{Id: "run_test_retry", PatchsetId: "ps_1", CheckName: "src/test", Status: "passed", Attempt: 2, DurationMs: 800},
		},
	}
	srv.autoRuns = []*corev1.AutomationRun{
		{Id: "arun_linked", AutomationId: "src/test", ChangesetId: "cs_1000000001", PatchsetId: "ps_1", Status: "failed"},
		{Id: "arun_extra", AutomationId: "deploy-preview", ChangesetId: "cs_1000000001", PatchsetId: "ps_1", Status: "errored"},
	}
	srv.statusSeq = []*corev1.LandQueueEntry{
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "landed", CommitId: "commit_99", TargetRef: "refs/global/main"},
	}
	addr := startFakeLandWatchGRPC(t, srv)
	app, deps, _ := setupPushLandWorkspace(t, addr)

	opts := clibase.Options{Format: "json", NonInteractive: true}
	cmd := NewTopLevelLandCommand(app, &opts, deps)
	cmd.SetArgs([]string{"cs_1000000001", "--no-push", "--retry-failed", "--watch-timeout", "5m"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs land --retry-failed --watch-timeout failed: %v", err)
	}

	// Verify reruns happened BEFORE EnqueueLand and linked arun_linked was NOT double-rerun.
	wantEvents := []string{"RerunCheck:run_test", "RerunAutomation:arun_extra", "EnqueueLand:cs_1000000001"}
	if strings.Join(srv.eventLog, ",") != strings.Join(wantEvents, ",") {
		t.Fatalf("event order = %v, want %v", srv.eventLog, wantEvents)
	}

	var out LandQueueEntryOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, app.stdout.String())
	}
	if out.State != "landed" || len(out.RerunChecks) != 1 || out.RerunChecks[0].RunID != "run_test_retry" || len(out.RerunAutomations) != 1 || out.RerunAutomations[0].ID != "arun_extra_retry" {
		t.Fatalf("unexpected JSON output: %+v", out)
	}

	// --retry-failed with --status is rejected.
	cmdBad := NewTopLevelLandCommand(app, &opts, deps)
	cmdBad.SetArgs([]string{"cs_1000000001", "--retry-failed", "--status"})
	if err := cmdBad.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args for --retry-failed --status, got %v", err)
	}
}

func TestTopLevelSubmitWaitAndNoWatchFlags(t *testing.T) {
	srv := newFakeLandWatchServer()
	seedFakeLandChangeset(srv, "cs_1000000001")
	addr := startFakeLandWatchGRPC(t, srv)
	app, deps, _ := setupPushLandWorkspace(t, addr)
	opts := clibase.Options{Format: "text", NonInteractive: true}

	// --wait and --no-watch together must fail with invalid_args.
	cmdConflict := newTopLevelSubmitCommand(app, &opts, deps)
	cmdConflict.SetArgs([]string{"cs_1000000001", "--wait", "--no-watch"})
	if err := cmdConflict.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args for gs submit --wait --no-watch, got %v", err)
	}

	// --wait alone succeeds cleanly.
	cmdWait := newTopLevelSubmitCommand(app, &opts, deps)
	cmdWait.SetArgs([]string{"cs_1000000001", "--wait"})
	if err := cmdWait.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs submit --wait failed: %v", err)
	}
	if len(srv.submitCalls) != 1 {
		t.Fatalf("expected 1 SubmitChangeset call, got %d", len(srv.submitCalls))
	}
}
