package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/cmd/changeset"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeLandRerunIntegrationServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedWorkflowServiceServer

	mu             sync.Mutex
	cs             *corev1.Changeset
	verdictSeq     [][]*corev1.CheckVerdict
	checkListCalls int
	wfRuns         []*corev1.WorkflowRun
	rerunRunCalls  []string
	enqueueCalls   []*corev1.EnqueueLandRequest
	statusSeq      []*corev1.LandQueueEntry
	statusCalls    int
	events         []string
}

func (s *fakeLandRerunIntegrationServer) GetChangeset(_ context.Context, _ *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cs, nil
}

func (s *fakeLandRerunIntegrationServer) ListChecks(_ context.Context, _ *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.checkListCalls
	s.checkListCalls++
	if len(s.verdictSeq) == 0 {
		return &corev1.ListChecksResponse{}, nil
	}
	if idx >= len(s.verdictSeq) {
		idx = len(s.verdictSeq) - 1
	}
	return &corev1.ListChecksResponse{Checks: s.verdictSeq[idx]}, nil
}

func (s *fakeLandRerunIntegrationServer) ListRuns(_ context.Context, _ *corev1.ListRunsRequest) (*corev1.ListRunsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &corev1.ListRunsResponse{Runs: s.wfRuns}, nil
}

func (s *fakeLandRerunIntegrationServer) RerunRun(_ context.Context, req *corev1.RerunRunRequest) (*corev1.RerunRunResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rerunRunCalls = append(s.rerunRunCalls, req.GetRunId())
	s.events = append(s.events, "RerunRun:"+req.GetRunId())
	for _, r := range s.wfRuns {
		if r.GetId() == req.GetRunId() {
			return &corev1.RerunRunResponse{
				Run: &corev1.WorkflowRun{
					Id:          r.GetId() + "_retry",
					ChangesetId: r.GetChangesetId(),
					PatchsetId:  r.GetPatchsetId(),
					WorkflowId:  r.GetWorkflowId(),
					Phase:       "queued",
					Attempt:     r.GetAttempt() + 1,
				},
			}, nil
		}
	}
	return nil, status.Error(codes.NotFound, "workflow run not found")
}

func (s *fakeLandRerunIntegrationServer) EnqueueLand(_ context.Context, req *corev1.EnqueueLandRequest) (*corev1.LandQueueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enqueueCalls = append(s.enqueueCalls, req)
	s.events = append(s.events, "EnqueueLand:"+req.GetChangesetId())
	return &corev1.LandQueueEntry{
		Id:            "lq_int_1",
		ChangesetId:   req.GetChangesetId(),
		TargetRef:     "refs/global/main",
		State:         "queued",
		Position:      1,
		AutoMerge:     req.GetAutoMerge(),
		WaitForChecks: req.GetWaitForChecks(),
	}, nil
}

func (s *fakeLandRerunIntegrationServer) GetLandStatus(_ context.Context, req *corev1.GetLandStatusRequest) (*corev1.LandQueueEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.statusCalls
	s.statusCalls++
	if len(s.statusSeq) == 0 {
		return &corev1.LandQueueEntry{Id: "lq_int_1", ChangesetId: req.GetChangesetId(), State: "landed", CommitId: "commit_int_1", TargetRef: "refs/global/main"}, nil
	}
	if idx >= len(s.statusSeq) {
		idx = len(s.statusSeq) - 1
	}
	return s.statusSeq[idx], nil
}

func startFakeLandRerunIntegrationGRPC(t *testing.T, srv *fakeLandRerunIntegrationServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterCheckServiceServer(gs, srv)
	corev1.RegisterWorkflowServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})

	home := t.TempDir()
	cfgDir := filepath.Join(home, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON, _ := json.Marshal(UserConfig{ServerAddr: lis.Addr().String(), Token: "tok_int"})
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestEndToEndWorkflowRerunRelandAndLandRetryFailedOutsideWorkspace(t *testing.T) {
	csID := "cs_79ad586afc0000000000"
	srv := &fakeLandRerunIntegrationServer{
		cs: &corev1.Changeset{
			Id:                csID,
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
			TargetRef:         "refs/global/main",
			AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredChecks: []string{"gitslice/src/test"},
			},
			Patchsets: []*corev1.Patchset{{Id: "ps_1", Number: 1}},
		},
		wfRuns: []*corev1.WorkflowRun{
			{Id: "wrun_flaky1", ChangesetId: csID, PatchsetId: "ps_1", WorkflowId: "gitslice/src/test", Phase: "completed", Conclusion: "failure", Attempt: 1},
		},
		verdictSeq: [][]*corev1.CheckVerdict{
			{{CheckKey: "gitslice/src/test", Status: "failed", Required: true, ProducerWorkflowId: "gitslice/src/test", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_flaky1"}}},
			{{CheckKey: "gitslice/src/test", Status: "running", Required: true, ProducerWorkflowId: "gitslice/src/test", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_flaky1_retry"}}},
			{{CheckKey: "gitslice/src/test", Status: "passed", Required: true, ProducerWorkflowId: "gitslice/src/test", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_flaky1_retry"}}},
		},
		statusSeq: []*corev1.LandQueueEntry{
			{Id: "lq_int_1", ChangesetId: csID, State: "validating", FailureReason: `waiting for required check "gitslice/src/test" (running)`},
			{Id: "lq_int_1", ChangesetId: csID, State: "landed", CommitId: "commit_int_77", TargetRef: "refs/global/main"},
		},
	}
	home := startFakeLandRerunIntegrationGRPC(t, srv)
	nonWorkspaceDir := t.TempDir()

	// 1. gs workflow rerun --changeset 79ad586afc --failed --reland --watch-timeout 25m (outside workspace!)
	var stdout, stderr bytes.Buffer
	r := Runner{
		Stdout:   &stdout,
		Stderr:   &stderr,
		Home:     home,
		Dir:      nonWorkspaceDir,
		Insecure: true,
		changesetWait: &changeset.WaitConfig{
			PublishSteps: []time.Duration{time.Millisecond},
			Sleep:        func(context.Context, time.Duration) error { return nil },
		},
	}
	if err := r.Run(context.Background(), []string{"workflow", "rerun", "--changeset", "79ad586afc", "--failed", "--reland", "--watch-timeout", "25m"}); err != nil {
		t.Fatalf("gs workflow rerun --failed --reland --watch-timeout failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if strings.Join(srv.events, ",") != "RerunRun:wrun_flaky1,EnqueueLand:"+csID {
		t.Fatalf("events = %v, want rerun before enqueue", srv.events)
	}
	if !strings.Contains(stdout.String(), "rerunning gitslice/src/test as wrun_flaky1_retry") ||
		!strings.Contains(stdout.String(), "landed 79ad586afc to refs/global/main") {
		t.Fatalf("unexpected stdout:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "check gitslice/src/test: running") ||
		!strings.Contains(stderr.String(), "check gitslice/src/test: passed") {
		t.Fatalf("expected live check progress on stderr:\n%s", stderr.String())
	}

	// 2. gs land 79ad586afc --no-push --retry-failed --watch-timeout 25m --json (outside workspace!)
	stdout.Reset()
	stderr.Reset()
	srv.events = nil
	srv.checkListCalls = 0
	srv.statusCalls = 0
	if err := r.Run(context.Background(), []string{"land", "79ad586afc", "--no-push", "--retry-failed", "--watch-timeout", "25m", "--json"}); err != nil {
		t.Fatalf("gs land --retry-failed --watch-timeout --json failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if strings.Join(srv.events, ",") != "RerunRun:wrun_flaky1,EnqueueLand:"+csID {
		t.Fatalf("land --retry-failed events = %v, want rerun before enqueue", srv.events)
	}
	var landOut changeset.LandQueueEntryOutput
	if err := json.Unmarshal(stdout.Bytes(), &landOut); err != nil {
		t.Fatalf("invalid land JSON: %v\n%s", err, stdout.String())
	}
	if landOut.State != "landed" || len(landOut.RerunRuns) != 1 || landOut.RerunRuns[0].RunID != "wrun_flaky1_retry" {
		t.Fatalf("unexpected land --retry-failed JSON: %+v", landOut)
	}
}
