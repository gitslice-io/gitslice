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

	checkMu        sync.Mutex
	verdictSeq     [][]*corev1.CheckVerdict
	checkListCalls int
	workflowRuns   []*corev1.WorkflowRun
	rerunRunCalls  []string
	rerunRunErrs   map[string]error
	eventLog       []string
}

func newFakeLandWatchServer() *fakeLandWatchServer {
	return &fakeLandWatchServer{
		fakePushLandServer: newFakePushLandServer(),
		rerunRunErrs:       map[string]error{},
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

func (s *fakeLandWatchServer) ListChecks(_ context.Context, _ *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	idx := s.checkListCalls
	s.checkListCalls++
	if len(s.verdictSeq) == 0 {
		return &corev1.ListChecksResponse{EvaluationStatus: "ok"}, nil
	}
	if idx >= len(s.verdictSeq) {
		idx = len(s.verdictSeq) - 1
	}
	return &corev1.ListChecksResponse{Checks: s.verdictSeq[idx], EvaluationStatus: "ok"}, nil
}

func (s *fakeLandWatchServer) ListRuns(_ context.Context, _ *corev1.ListRunsRequest) (*corev1.ListRunsResponse, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	return &corev1.ListRunsResponse{Runs: s.workflowRuns}, nil
}

func (s *fakeLandWatchServer) RerunRun(_ context.Context, req *corev1.RerunRunRequest) (*corev1.RerunRunResponse, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	s.eventLog = append(s.eventLog, "RerunRun:"+req.GetRunId())
	s.rerunRunCalls = append(s.rerunRunCalls, req.GetRunId())
	if err, ok := s.rerunRunErrs[req.GetRunId()]; ok {
		return nil, err
	}
	for _, r := range s.workflowRuns {
		if r.GetId() == req.GetRunId() {
			return &corev1.RerunRunResponse{
				Run: &corev1.WorkflowRun{
					Id:          r.GetId() + "_retry",
					WorkflowId:  r.GetWorkflowId(),
					ChangesetId: r.GetChangesetId(),
					PatchsetId:  r.GetPatchsetId(),
					Phase:       "queued",
					Attempt:     r.GetAttempt() + 1,
				},
			}, nil
		}
	}
	return nil, grpcstatus.Error(codes.NotFound, "workflow run not found")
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
	corev1.RegisterWorkflowServiceServer(gs, srv)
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
	srv.verdictSeq = [][]*corev1.CheckVerdict{
		{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "running", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_1"}}},
		{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "passed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_1"}}},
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
	srv.verdictSeq = [][]*corev1.CheckVerdict{
		{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "running", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_fail1"}}},
		{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "failed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_fail1", Summary: "exit status 1"}}},
	}
	addr := startFakeLandWatchGRPC(t, srv)
	app, deps, _ := setupPushLandWorkspace(t, addr)

	var printedLogRuns []string
	deps.PrintCheckVerdictLogTail = func(_ context.Context, _ *grpc.ClientConn, _ workspace.UserConfig, verdict *corev1.CheckVerdict) {
		printedLogRuns = append(printedLogRuns, verdict.GetActiveEvidence().GetRunId())
	}

	opts := clibase.Options{Format: "text", NonInteractive: true}
	cmd := NewTopLevelLandCommand(app, &opts, deps)
	cmd.SetArgs([]string{"cs_1000000001", "--no-push", "--wait"})
	err := cmd.ExecuteContext(context.Background())
	if !clibase.IsUserErrorCode(err, "land_evicted") {
		t.Fatalf("expected land_evicted error, got %v", err)
	}
	if !strings.Contains(err.Error(), "gs workflow rerun --changeset 1000000001 --failed --reland --wait") ||
		!strings.Contains(err.Error(), "gs land 1000000001 --retry-failed --wait") {
		t.Fatalf("expected flaky-check recovery hint in error, got: %v", err)
	}
	if len(printedLogRuns) != 1 || printedLogRuns[0] != "wrun_fail1" {
		t.Fatalf("PrintCheckVerdictLogTail calls = %v, want [wrun_fail1]", printedLogRuns)
	}
	if !strings.Contains(app.stderr.String(), "check src/test: failed (wrun_fail1; exit status 1)") {
		t.Fatalf("stderr missing check failure transition:\n%s", app.stderr.String())
	}
}

func TestTopLevelLandRetryFailedRerunsBeforeEnqueueAndWatches(t *testing.T) {
	srv := newFakeLandWatchServer()
	seedFakeLandChangeset(srv, "cs_1000000001")
	srv.verdictSeq = [][]*corev1.CheckVerdict{
		{
			{CheckKey: "src/vet", PatchsetId: "ps_1", Status: "passed", Required: true, ProducerWorkflowId: "src/vet", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_vet"}},
			{CheckKey: "src/test", PatchsetId: "ps_1", Status: "failed", Required: true, ProducerWorkflowId: "src/test", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_test"}},
		},
		{
			{CheckKey: "src/vet", PatchsetId: "ps_1", Status: "passed", Required: true, ProducerWorkflowId: "src/vet", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_vet"}},
			{CheckKey: "src/test", PatchsetId: "ps_1", Status: "passed", Required: true, ProducerWorkflowId: "src/test", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_test_retry"}},
		},
	}
	srv.workflowRuns = []*corev1.WorkflowRun{
		{Id: "wrun_test", WorkflowId: "src/test", ChangesetId: "cs_1000000001", PatchsetId: "ps_1", Phase: "completed", Conclusion: "failure", Attempt: 1},
		{Id: "wrun_extra", WorkflowId: "deploy-preview", ChangesetId: "cs_1000000001", PatchsetId: "ps_1", Phase: "completed", Conclusion: "infra_error", Attempt: 1},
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

	// Verify reruns happened BEFORE EnqueueLand and wrun_test was NOT double-rerun.
	wantEvents := []string{"RerunRun:wrun_test", "RerunRun:wrun_extra", "EnqueueLand:cs_1000000001"}
	if strings.Join(srv.eventLog, ",") != strings.Join(wantEvents, ",") {
		t.Fatalf("event order = %v, want %v", srv.eventLog, wantEvents)
	}

	var out LandQueueEntryOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, app.stdout.String())
	}
	if out.State != "landed" || len(out.RerunRuns) != 2 || out.RerunRuns[0].RunID != "wrun_test_retry" || out.RerunRuns[1].RunID != "wrun_extra_retry" {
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

func TestTopLevelLandWaitCollapsesQueuedValidatingFlapsAndShowsInlineCheckProgress(t *testing.T) {
	srv := newFakeLandWatchServer()
	srv.changesets["cs_1000000001"] = &corev1.Changeset{
		Id:                "cs_1000000001",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		TargetRef:         "refs/global/main",
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
		SubmitRequirements: &corev1.SubmitRequirements{
			RequiredChecks: []string{"src/a", "src/b", "src/c", "src/d", "src/e"},
		},
		Patchsets: []*corev1.Patchset{
			{Id: "ps_1", Number: 1},
		},
	}

	// Simulate repeated server-side queued <-> validating flaps while checks progress.
	srv.statusSeq = []*corev1.LandQueueEntry{
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "validating", FailureReason: `waiting for required check "src/c" (running)`},
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "queued", Position: 1, FailureReason: `waiting for required check "src/c" (running)`},
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "validating", FailureReason: `waiting for required check "src/c" (running)`},
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "queued", Position: 1, FailureReason: `waiting for required check "src/d" (running)`},
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "validating", FailureReason: `waiting for required check "src/d" (running)`},
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "landing"},
		{Id: "lq_1", ChangesetId: "cs_1000000001", State: "landed", CommitId: "commit_77", TargetRef: "refs/global/main"},
	}

	snapInitial := []*corev1.CheckVerdict{
		{CheckKey: "src/a", PatchsetId: "ps_1", Status: "passed", Required: true},
		{CheckKey: "src/b", PatchsetId: "ps_1", Status: "passed", Required: true},
		{CheckKey: "src/c", PatchsetId: "ps_1", Status: "running", Required: true},
		{CheckKey: "src/d", PatchsetId: "ps_1", Status: "running", Required: true},
		{CheckKey: "src/e", PatchsetId: "ps_1", Status: "pending", Required: true},
	}
	snapProgress := []*corev1.CheckVerdict{
		{CheckKey: "src/a", PatchsetId: "ps_1", Status: "passed", Required: true},
		{CheckKey: "src/b", PatchsetId: "ps_1", Status: "passed", Required: true},
		{CheckKey: "src/c", PatchsetId: "ps_1", Status: "passed", Required: true},
		{CheckKey: "src/d", PatchsetId: "ps_1", Status: "running", Required: true},
		{CheckKey: "src/e", PatchsetId: "ps_1", Status: "running", Required: true},
	}
	snapDone := []*corev1.CheckVerdict{
		{CheckKey: "src/a", PatchsetId: "ps_1", Status: "passed", Required: true},
		{CheckKey: "src/b", PatchsetId: "ps_1", Status: "passed", Required: true},
		{CheckKey: "src/c", PatchsetId: "ps_1", Status: "passed", Required: true},
		{CheckKey: "src/d", PatchsetId: "ps_1", Status: "passed", Required: true},
		{CheckKey: "src/e", PatchsetId: "ps_1", Status: "passed", Required: true},
	}
	// Poll order: initial enqueue poll, then 7 status polls, then final poll.
	srv.verdictSeq = [][]*corev1.CheckVerdict{
		snapInitial,  // initial poll before loop
		snapInitial,  // statusSeq[0]: validating (first time -> embeds summary)
		snapInitial,  // statusSeq[1]: queued (suppressed, summary unchanged)
		snapInitial,  // statusSeq[2]: validating (suppressed, summary unchanged)
		snapProgress, // statusSeq[3]: queued (suppressed, summary changed -> prints checks line)
		snapProgress, // statusSeq[4]: validating (suppressed, summary unchanged -> no duplicate)
		snapDone,     // statusSeq[5]: landing (prints landing)
		snapDone,     // statusSeq[6]: landed (prints landed)
		snapDone,     // final poll
	}

	addr := startFakeLandWatchGRPC(t, srv)
	app, deps, _ := setupPushLandWorkspace(t, addr)
	opts := clibase.Options{Format: "text", NonInteractive: true}

	cmd := NewTopLevelLandCommand(app, &opts, deps)
	cmd.SetArgs([]string{"cs_1000000001", "--no-push", "--wait"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs land --wait failed: %v\nstderr:\n%s", err, app.stderr.String())
	}

	stderr := app.stderr.String()
	if got := strings.Count(stderr, "land 1000000001: validating"); got != 1 {
		t.Fatalf("expected 'land 1000000001: validating' exactly once, got %d:\n%s", got, stderr)
	}
	if got := strings.Count(stderr, "land 1000000001: queued"); got != 0 {
		t.Fatalf("expected zero 'land 1000000001: queued' flap lines, got %d:\n%s", got, stderr)
	}
	if !strings.Contains(stderr, "land 1000000001: validating (2/5 passed; running: src/c, src/d)\n") {
		t.Fatalf("expected inline check progress on validating line:\n%s", stderr)
	}
	wantProgressLine := "checks 1000000001: 3/5 passed; running: src/d, src/e\n"
	if got := strings.Count(stderr, wantProgressLine); got != 1 {
		t.Fatalf("expected %q exactly once (deduplicated), got %d:\n%s", wantProgressLine, got, stderr)
	}
	if !strings.Contains(stderr, "land 1000000001: landing\n") || !strings.Contains(stderr, "land 1000000001: landed\n") {
		t.Fatalf("expected landing and landed transitions in stderr:\n%s", stderr)
	}
}

func TestTopLevelLandWaitSurfacesCIApprovalHintOnce(t *testing.T) {
	t.Run("maintainer_ci_approval", func(t *testing.T) {
		srv := newFakeLandWatchServer()
		seedFakeLandChangeset(srv, "cs_1000000001")
		srv.changesets["cs_1000000001"].CiApprovalStatus = &corev1.PatchsetCIApprovalStatus{
			Required:   true,
			Approved:   false,
			PatchsetId: "ps_1",
		}
		srv.statusSeq = []*corev1.LandQueueEntry{
			{Id: "lq_1", ChangesetId: "cs_1000000001", State: "validating", FailureReason: `waiting for required check "src/test" to start`},
			{Id: "lq_1", ChangesetId: "cs_1000000001", State: "queued", Position: 1},
			{Id: "lq_1", ChangesetId: "cs_1000000001", State: "landed", CommitId: "commit_ci", TargetRef: "refs/global/main"},
		}
		srv.verdictSeq = [][]*corev1.CheckVerdict{nil, nil, nil, nil}

		addr := startFakeLandWatchGRPC(t, srv)
		app, deps, _ := setupPushLandWorkspace(t, addr)
		opts := clibase.Options{Format: "text", NonInteractive: true}

		cmd := NewTopLevelLandCommand(app, &opts, deps)
		cmd.SetArgs([]string{"cs_1000000001", "--no-push", "--wait"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("gs land --wait failed: %v\nstderr:\n%s", err, app.stderr.String())
		}
		stderr := app.stderr.String()
		wantHint := "waiting for CI approval — run 'gs cs approve-ci 1000000001'"
		if got := strings.Count(stderr, wantHint); got != 1 {
			t.Fatalf("expected CI approval hint %q exactly once, got %d:\n%s", wantHint, got, stderr)
		}
	})

	t.Run("sensitive_config_admin_ci_approval", func(t *testing.T) {
		srv := newFakeLandWatchServer()
		seedFakeLandChangeset(srv, "cs_1000000001")
		srv.changesets["cs_1000000001"].CiApprovalStatus = &corev1.PatchsetCIApprovalStatus{
			Required:               true,
			Approved:               false,
			PatchsetId:             "ps_1",
			TouchesSensitiveConfig: true,
			SensitivePath:          "/acme/.gitslice/config.yaml",
		}
		srv.statusSeq = []*corev1.LandQueueEntry{
			{Id: "lq_1", ChangesetId: "cs_1000000001", State: "landed", CommitId: "commit_ci2", TargetRef: "refs/global/main"},
		}
		addr := startFakeLandWatchGRPC(t, srv)
		app, deps, _ := setupPushLandWorkspace(t, addr)
		opts := clibase.Options{Format: "text", NonInteractive: true}

		cmd := NewTopLevelLandCommand(app, &opts, deps)
		cmd.SetArgs([]string{"cs_1000000001", "--no-push", "--wait"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("gs land --wait failed: %v\nstderr:\n%s", err, app.stderr.String())
		}
		stderr := app.stderr.String()
		wantHint := "waiting for account admin CI approval — run 'gs cs approve-ci 1000000001'"
		if got := strings.Count(stderr, wantHint); got != 1 {
			t.Fatalf("expected admin CI approval hint %q exactly once, got %d:\n%s", wantHint, got, stderr)
		}
	})
}

func TestCheckProgressWatchRequiredSummaryFormatting(t *testing.T) {
	w := NewCheckProgressWatch(nil)
	if got := w.RequiredSummary("cs_1"); got != "" {
		t.Fatalf("unobserved RequiredSummary = %q, want empty", got)
	}

	req5 := map[string]bool{
		"src/a": true,
		"src/b": true,
		"src/c": true,
		"src/d": true,
		"src/e": true,
	}

	// Truncation when >3 checks are running.
	_ = w.Observe("cs_1", "", req5, []*corev1.CheckVerdict{
		{CheckKey: "src/a", Status: "running"},
		{CheckKey: "src/b", Status: "running"},
		{CheckKey: "src/c", Status: "running"},
		{CheckKey: "src/d", Status: "running"},
		{CheckKey: "src/e", Status: "running"},
	})
	if got, want := w.RequiredSummary("cs_1"), "0/5 passed; running: src/a, src/b, src/c +2 more"; got != want {
		t.Fatalf("RequiredSummary(5 running) = %q, want %q", got, want)
	}

	// Pending checks shown when none are running.
	_ = w.Observe("cs_1", "", req5, []*corev1.CheckVerdict{
		{CheckKey: "src/a", Status: "passed"},
		{CheckKey: "src/b", Status: "passed"},
		{CheckKey: "src/c", Status: "pending"},
	})
	if got, want := w.RequiredSummary("cs_1"), "2/5 passed; pending: src/c, src/d, src/e"; got != want {
		t.Fatalf("RequiredSummary(pending) = %q, want %q", got, want)
	}

	// Pending required checks when 0 verdicts observed.
	wPending := NewCheckProgressWatch(nil)
	_ = wPending.Observe("cs_2", "", map[string]bool{"src/a": true, "src/b": true}, nil)
	if got, want := wPending.RequiredSummary("cs_2"), "0/2 passed; pending: src/a, src/b"; got != want {
		t.Fatalf("RequiredSummary(pending) = %q, want %q", got, want)
	}

	// Failed check summary (0 passed).
	wFail := NewCheckProgressWatch(nil)
	_ = wFail.Observe("cs_3", "", map[string]bool{"src/vet": true}, []*corev1.CheckVerdict{
		{CheckKey: "src/vet", Status: "failed"},
	})
	if got, want := wFail.RequiredSummary("cs_3"), "failed: src/vet"; got != want {
		t.Fatalf("RequiredSummary(failed) = %q, want %q", got, want)
	}
}

func TestTopLevelLandWaitFailsFastOnStaticManualGateBlockers(t *testing.T) {
	origWindow := manualGateFailFastWindow
	manualGateFailFastWindow = 0
	t.Cleanup(func() { manualGateFailFastWindow = origWindow })

	srv := newFakeLandWatchServer()
	srv.changesets["cs_2000000001"] = &corev1.Changeset{
		Id:                "cs_2000000001",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		TargetRef:         "refs/global/main",
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
		SubmitRequirements: &corev1.SubmitRequirements{
			RequiredChecks: []string{"src/test", "src/github-ci"},
		},
		CiApprovalStatus: &corev1.PatchsetCIApprovalStatus{
			PatchsetId:              "ps_1",
			SecretsApprovalRequired: true,
			SecretsApproved:         false,
		},
		Patchsets: []*corev1.Patchset{
			{Id: "ps_1", Number: 1},
		},
	}
	// First poll still has src/test running -> must NOT fail fast yet.
	// Second poll has src/test passed and only src/github-ci blocked on secrets allowance -> fails fast!
	srv.statusSeq = []*corev1.LandQueueEntry{
		{Id: "lq_1", ChangesetId: "cs_2000000001", State: "validating", AutoMerge: true, FailureReason: `waiting for required check "src/test" (running)`},
		{Id: "lq_1", ChangesetId: "cs_2000000001", State: "validating", AutoMerge: true, FailureReason: `required check "src/github-ci" has no result`},
		{Id: "lq_1", ChangesetId: "cs_2000000001", State: "validating", AutoMerge: true, FailureReason: `required check "src/github-ci" has no result`},
	}
	srv.verdictSeq = [][]*corev1.CheckVerdict{
		{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "running", Required: true}},
		{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "running", Required: true}},
		{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "running", Required: true}},
		{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "passed", Required: true}},
		{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "passed", Required: true}},
	}

	addr := startFakeLandWatchGRPC(t, srv)
	app, deps, _ := setupPushLandWorkspace(t, addr)
	opts := clibase.Options{Format: "text", NonInteractive: true}

	cmd := NewTopLevelLandCommand(app, &opts, deps)
	cmd.SetArgs([]string{"cs_2000000001", "--no-push", "--watch-timeout", "25m"})
	err := cmd.ExecuteContext(context.Background())
	if !clibase.IsUserErrorCode(err, "land_manual_gate_blocked") {
		t.Fatalf("err = %v, want land_manual_gate_blocked", err)
	}
	if !strings.Contains(err.Error(), "gs cs allow-secrets 2000000001") {
		t.Fatalf("err missing exact remediation command: %v", err)
	}
	if len(srv.statusCalls) != 2 {
		t.Fatalf("expected watch to stop on poll 2 after src/test finished, got %d status calls", len(srv.statusCalls))
	}
}
