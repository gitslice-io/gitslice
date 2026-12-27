package auto

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type fakeFollowServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedAutomationServiceServer

	mu          sync.Mutex
	getCalls    int
	canceledIDs []string
	listRuns    func(call int) []*corev1.AutomationRun
	getRun      func(call int, id string) *corev1.AutomationRun
	logs        func(call int, id string, afterSeq int64) []*corev1.AutomationRunLog
}

func (s *fakeFollowServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return &corev1.Changeset{
		Id:             "cs_79ad586afc0000000000",
		Status:         "submitted",
		AuthoringSlice: &corev1.SliceRef{Account: "gitslice", Slice: "home"},
	}, nil
}

func (s *fakeFollowServer) ListCheckRuns(_ context.Context, _ *corev1.ListCheckRunsRequest) (*corev1.ListCheckRunsResponse, error) {
	return &corev1.ListCheckRunsResponse{}, nil
}

func (s *fakeFollowServer) ListAutomationRuns(_ context.Context, _ *corev1.ListAutomationRunsRequest) (*corev1.ListAutomationRunsResponse, error) {
	s.mu.Lock()
	s.getCalls++
	call := s.getCalls
	fn := s.listRuns
	s.mu.Unlock()
	if fn == nil {
		return &corev1.ListAutomationRunsResponse{}, nil
	}
	return &corev1.ListAutomationRunsResponse{Runs: fn(call)}, nil
}

func (s *fakeFollowServer) GetAutomationRun(_ context.Context, req *corev1.GetAutomationRunRequest) (*corev1.AutomationRun, error) {
	s.mu.Lock()
	s.getCalls++
	call := s.getCalls
	fn := s.getRun
	s.mu.Unlock()
	return fn(call, req.GetRunId()), nil
}

func (s *fakeFollowServer) ListAutomationRunLogs(_ context.Context, req *corev1.ListAutomationRunLogsRequest) (*corev1.ListAutomationRunLogsResponse, error) {
	s.mu.Lock()
	call := s.getCalls
	fn := s.logs
	s.mu.Unlock()
	return &corev1.ListAutomationRunLogsResponse{Logs: fn(call, req.GetRunId(), req.GetAfterSeq())}, nil
}

func startFakeFollowApp(t *testing.T, srv *fakeFollowServer) (*rerunDialApp, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	corev1.RegisterAutomationServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()

	app := &rerunDialApp{
		stubApp: newStubApp(t.TempDir()),
		addr:    lis.Addr().String(),
	}
	return app, func() {
		gs.Stop()
		_ = lis.Close()
	}
}

func TestAutoLogsFollowWithTailStreamsUntilComplete(t *testing.T) {
	prevPoll := autoFollowPollInterval
	autoFollowPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { autoFollowPollInterval = prevPoll })

	var logPolls int
	srv := &fakeFollowServer{
		getRun: func(call int, id string) *corev1.AutomationRun {
			status := "running"
			if call >= 4 {
				status = "succeeded"
			}
			return &corev1.AutomationRun{Id: id, AutomationId: "web/deploy-web", Status: status}
		},
		logs: func(_ int, _ string, afterSeq int64) []*corev1.AutomationRunLog {
			logPolls++
			all := []*corev1.AutomationRunLog{
				{Seq: 1, Stream: "stdout", Chunk: "line1\nline2\nline3\nline4\nline5\n"},
			}
			// Emit the live chunk after the initial tail drain (which reads seq=1, then empty).
			if logPolls >= 3 {
				all = append(all, &corev1.AutomationRunLog{Seq: 2, Stream: "stdout", Chunk: "live-line6\n"})
			}
			var out []*corev1.AutomationRunLog
			for _, l := range all {
				if l.Seq > afterSeq {
					out = append(out, l)
				}
			}
			return out
		},
	}
	app, cleanup := startFakeFollowApp(t, srv)
	defer cleanup()

	opts := clibase.Options{Format: "text"}
	err := runLogsFiltered(app, Deps{}, context.Background(), opts, "", "arun_tail_1", "", true, LogFilterOptions{Tail: 2})
	if err != nil {
		t.Fatalf("runLogsFiltered(--follow --tail 2): %v", err)
	}
	got := app.stdout.String()
	if strings.Contains(got, "line1") || strings.Contains(got, "line3") {
		t.Fatalf("expected initial lines before tail to be omitted, got:\n%s", got)
	}
	for _, want := range []string{"line4\n", "line5\n", "live-line6\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in output, got:\n%s", want, got)
		}
	}
}

func TestAutoLogsFollowQueuedWithGrepWaitsAndFailsOnErroredRun(t *testing.T) {
	prevPoll := autoFollowPollInterval
	autoFollowPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { autoFollowPollInterval = prevPoll })

	srv := &fakeFollowServer{
		getRun: func(call int, id string) *corev1.AutomationRun {
			status := "queued"
			errMsg := ""
			if call == 2 {
				status = "running"
			} else if call >= 3 {
				status = "failed"
				errMsg = "exit status 1"
			}
			return &corev1.AutomationRun{Id: id, AutomationId: "src/deploy-server-vm", Status: status, Error: errMsg}
		},
		logs: func(call int, _ string, afterSeq int64) []*corev1.AutomationRunLog {
			if call < 2 || afterSeq >= 1 {
				return nil
			}
			return []*corev1.AutomationRunLog{
				{Seq: 1, Stream: "stdout", Chunk: "INFO starting\nERROR deploy boom\nINFO done\n"},
			}
		},
	}
	app, cleanup := startFakeFollowApp(t, srv)
	defer cleanup()

	err := runLogsFiltered(app, Deps{}, context.Background(), clibase.Options{Format: "text"}, "", "arun_grep_1", "", true, LogFilterOptions{Grep: "ERROR"})
	if !clibase.IsUserErrorCode(err, "automation_failed") {
		t.Fatalf("expected automation_failed error, got %v", err)
	}
	got := app.stdout.String()
	if got != "ERROR deploy boom\n" {
		t.Fatalf("got filtered output %q, want %q", got, "ERROR deploy boom\n")
	}
}

func TestAutoRunsWatchPollsUntilTerminal(t *testing.T) {
	prevPoll := autoFollowPollInterval
	autoFollowPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { autoFollowPollInterval = prevPoll })

	srv := &fakeFollowServer{
		listRuns: func(call int) []*corev1.AutomationRun {
			s1, s2 := "queued", "running"
			if call >= 2 {
				s1, s2 = "running", "succeeded"
			}
			if call >= 3 {
				s1, s2 = "succeeded", "succeeded"
			}
			return []*corev1.AutomationRun{
				{Id: "arun_1", AutomationId: "src/deploy-server-vm", EventKind: "push", Status: s1, CreatedAt: "2026-12-18T00:00:00Z"},
				{Id: "arun_2", AutomationId: "web/deploy-web", EventKind: "push", Status: s2, CreatedAt: "2026-12-18T00:00:00Z"},
			}
		},
	}
	app, cleanup := startFakeFollowApp(t, srv)
	defer cleanup()

	if err := runRuns(app, context.Background(), clibase.Options{Format: "text"}, "", "", "79ad586afc", "push", "", "", 20, true, 5*time.Second); err != nil {
		t.Fatalf("runRuns(--watch) error = %v", err)
	}
	out := app.stdout.String()
	if !strings.Contains(out, "arun_1\tqueued") || !strings.Contains(out, "arun_1\tsucceeded") || !strings.Contains(out, "arun_2\tsucceeded") {
		t.Fatalf("unexpected watch output:\n%s", out)
	}

	// Failing run surfaces automation_failed exit error.
	srv.listRuns = func(int) []*corev1.AutomationRun {
		return []*corev1.AutomationRun{
			{Id: "arun_fail", AutomationId: "src/deploy-server-vm", EventKind: "push", Status: "failed", CreatedAt: "2026-12-18T00:00:00Z"},
		}
	}
	app.stdout.Reset()
	err := runRuns(app, context.Background(), clibase.Options{Format: "text"}, "", "", "79ad586afc", "push", "", "", 20, true, 5*time.Second)
	if !clibase.IsUserErrorCode(err, "automation_failed") {
		t.Fatalf("expected automation_failed for failed watched run, got %v", err)
	}
}

func (s *fakeFollowServer) RunAutomation(_ context.Context, req *corev1.RunAutomationRequest) (*corev1.AutomationRun, error) {
	return &corev1.AutomationRun{
		Id:           "arun_follow_json",
		AutomationId: req.GetAutomationId(),
		Status:       "queued",
		CreatedAt:    "2026-12-20T00:00:00Z",
	}, nil
}

func (s *fakeFollowServer) CancelAutomationRun(_ context.Context, req *corev1.CancelAutomationRunRequest) (*corev1.AutomationRun, error) {
	s.mu.Lock()
	s.canceledIDs = append(s.canceledIDs, req.GetRunId())
	s.mu.Unlock()
	return &corev1.AutomationRun{
		Id:           req.GetRunId(),
		AutomationId: "tests/unit",
		Status:       "canceled",
		CreatedAt:    "2026-12-20T00:00:00Z",
	}, nil
}

func TestAutoShowSurfacesMetricsAndQueueMs(t *testing.T) {
	srv := &fakeFollowServer{
		getRun: func(_ int, id string) *corev1.AutomationRun {
			return &corev1.AutomationRun{
				Id:           id,
				AutomationId: "turbo/lint",
				Status:       "succeeded",
				Action:       "bash",
				EventKind:    "changeset.created",
				CreatedAt:    "2026-12-20T00:00:00Z",
				StartedAt:    "2026-12-20T00:00:05Z",
				FinishedAt:   "2026-12-20T00:00:45Z",
				Metrics: &corev1.RunMetrics{
					SetupMs:     3000,
					RunMs:       37000,
					ImageCached: true,
					CacheHits:   2,
					CacheMisses: 1,
					Runtime:     "container",
				},
			}
		},
	}
	app, cleanup := startFakeFollowApp(t, srv)
	defer cleanup()

	if err := runShow(app, context.Background(), clibase.Options{Format: "text"}, "arun_m1"); err != nil {
		t.Fatalf("runShow(text): %v", err)
	}
	text := app.stdout.String()
	for _, want := range []string{"queue: 5s", "metrics: setup 3s, exec 37s, cache 2/3 warm, image cached (container)"} {
		if !strings.Contains(text, want) {
			t.Fatalf("runShow text missing %q:\n%s", want, text)
		}
	}

	app.stdout.Reset()
	if err := runShow(app, context.Background(), clibase.Options{Format: "json"}, "arun_m1"); err != nil {
		t.Fatalf("runShow(json): %v", err)
	}
	jsonOut := app.stdout.String()
	for _, want := range []string{`"queue_ms": 5000`, `"setup_ms": 3000`, `"run_ms": 37000`, `"cache_hits": 2`, `"cache_misses": 1`, `"image_cached": true`} {
		if !strings.Contains(jsonOut, want) {
			t.Fatalf("runShow json missing %q:\n%s", want, jsonOut)
		}
	}
}

func TestAutoRunFollowJSONWaitsForFinalRun(t *testing.T) {
	prevPoll := autoFollowPollInterval
	autoFollowPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { autoFollowPollInterval = prevPoll })

	srv := &fakeFollowServer{
		getRun: func(call int, id string) *corev1.AutomationRun {
			status := "running"
			if call >= 2 {
				status = "succeeded"
			}
			return &corev1.AutomationRun{
				Id:           id,
				AutomationId: "turbo/lint",
				Status:       status,
				CreatedAt:    "2026-12-20T00:00:00Z",
				StartedAt:    "2026-12-20T00:00:01Z",
				FinishedAt:   "2026-12-20T00:00:11Z",
			}
		},
		logs: func(_ int, _ string, _ int64) []*corev1.AutomationRunLog { return nil },
	}
	app, cleanup := startFakeFollowApp(t, srv)
	defer cleanup()

	if err := runRun(app, context.Background(), clibase.Options{Format: "json"}, "okou-ai", "turbo/lint", "", "", "", nil, true, true); err != nil {
		t.Fatalf("runRun(--follow --json): %v", err)
	}
	got := app.stdout.String()
	if !strings.Contains(got, `"status": "succeeded"`) || !strings.Contains(got, `"id": "arun_follow_json"`) {
		t.Fatalf("expected final succeeded JSON payload, got:\n%s", got)
	}
}

func TestAutoRunsLimitValidation(t *testing.T) {
	app := newStubApp(t.TempDir())
	for _, bad := range []int{0, -5, 201, 500} {
		err := runRuns(app, context.Background(), clibase.Options{Format: "text"}, "", "", "", "", "", "", bad, false, 0)
		if !clibase.IsUserErrorCode(err, "invalid_argument") {
			t.Fatalf("limit=%d: expected invalid_argument error, got %v", bad, err)
		}
	}
}

func TestAutoCancelBulkByChangesetAndQueued(t *testing.T) {
	srv := &fakeFollowServer{
		listRuns: func(_ int) []*corev1.AutomationRun {
			return []*corev1.AutomationRun{
				{Id: "arun_q1", AutomationId: "tests/unit", Status: "queued"},
				{Id: "arun_r1", AutomationId: "tests/e2e", Status: "running"},
				{Id: "arun_s1", AutomationId: "tests/lint", Status: "succeeded"},
			}
		},
	}
	app, cleanup := startFakeFollowApp(t, srv)
	defer cleanup()

	if err := runCancelBulk(app, context.Background(), clibase.Options{Format: "text"}, "79ad586afc", "", true); err != nil {
		t.Fatalf("runCancelBulk(--queued): %v", err)
	}
	if len(srv.canceledIDs) != 1 || srv.canceledIDs[0] != "arun_q1" {
		t.Fatalf("canceledIDs(--queued) = %v, want [arun_q1]", srv.canceledIDs)
	}

	srv.canceledIDs = nil
	app.stdout.Reset()
	if err := runCancelBulk(app, context.Background(), clibase.Options{Format: "json"}, "79ad586afc", "", false); err != nil {
		t.Fatalf("runCancelBulk(all open): %v", err)
	}
	if len(srv.canceledIDs) != 2 {
		t.Fatalf("canceledIDs(all open) = %v, want 2 runs", srv.canceledIDs)
	}
	if !strings.Contains(app.stdout.String(), `"count": 2`) {
		t.Fatalf("expected JSON count 2, got:\n%s", app.stdout.String())
	}
}

func TestAutoCommandValidateLocalAndCancelFlags(t *testing.T) {
	app := newStubApp(t.TempDir())
	opts := clibase.Options{Format: "text"}
	cmd := NewCommand(app, &opts, Deps{})

	validateCmd, _, err := cmd.Find([]string{"validate"})
	if err != nil {
		t.Fatalf("find validate: %v", err)
	}
	if validateCmd.Flags().Lookup("local") == nil {
		t.Fatal("expected --local flag on gs auto validate")
	}

	cancelCmd, _, err := cmd.Find([]string{"cancel"})
	if err != nil {
		t.Fatalf("find cancel: %v", err)
	}
	for _, flag := range []string{"changeset", "queued", "automation"} {
		if cancelCmd.Flags().Lookup(flag) == nil {
			t.Fatalf("expected --%s flag on gs auto cancel", flag)
		}
	}
	cmd.SetArgs([]string{"cancel"})
	if err := cmd.ExecuteContext(context.Background()); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("gs auto cancel with no args/flags: got %v, want invalid_args", err)
	}
}
