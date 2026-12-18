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

	mu       sync.Mutex
	getCalls int
	listRuns func(call int) []*corev1.AutomationRun
	getRun   func(call int, id string) *corev1.AutomationRun
	logs     func(call int, id string, afterSeq int64) []*corev1.AutomationRunLog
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

	if err := runRuns(app, context.Background(), clibase.Options{Format: "text"}, "", "", "79ad586afc", "push", 20, true, 5*time.Second); err != nil {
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
	err := runRuns(app, context.Background(), clibase.Options{Format: "text"}, "", "", "79ad586afc", "push", 20, true, 5*time.Second)
	if !clibase.IsUserErrorCode(err, "automation_failed") {
		t.Fatalf("expected automation_failed for failed watched run, got %v", err)
	}
}
