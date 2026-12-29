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

	"gitslice.io/gitslice/cli/internal/cmd/search"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeCLIImprovementsServer struct {
	corev1.UnimplementedWorkflowServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedRepositoryServiceServer

	mu            sync.Mutex
	wfRuns        map[string]*corev1.WorkflowRun
	wfRunsByCS    map[string][]*corev1.WorkflowRun
	wfLogs        map[string][]*corev1.WorkflowRunLog
	verdicts      []*corev1.CheckVerdict
	rerunErrors   map[string]error
	rerunCalls    []string
	lastSearchReq *corev1.SearchCodeRequest
	searchResp    *corev1.SearchCodeResponse
}

func (f *fakeCLIImprovementsServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	id := req.GetChangesetId()
	if !strings.HasPrefix(id, "cs_") {
		id = "cs_" + id + "0000000000"
	}
	return &corev1.Changeset{
		Id:                id,
		Status:            "submitted",
		CurrentPatchsetId: "ps_1",
		CommitId:          "sha256:landed1234",
		AuthoringSlice:    &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
	}, nil
}

func (f *fakeCLIImprovementsServer) SubmitChangeset(_ context.Context, _ *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error) {
	return &corev1.SubmitChangesetResponse{
		Status:         "submitted",
		CommitId:       "sha256:landed1234",
		NewRefCommitId: "sha256:landed1234",
		TargetRef:      "refs/global/main",
	}, nil
}

func (f *fakeCLIImprovementsServer) ListRuns(_ context.Context, req *corev1.ListRunsRequest) (*corev1.ListRunsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*corev1.WorkflowRun
	for _, r := range f.wfRunsByCS[req.GetChangesetId()] {
		if req.GetEventKind() != "" && r.GetEventKind() != req.GetEventKind() {
			continue
		}
		out = append(out, r)
	}
	return &corev1.ListRunsResponse{Runs: out}, nil
}

func (f *fakeCLIImprovementsServer) GetRun(_ context.Context, req *corev1.GetRunRequest) (*corev1.WorkflowRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.wfRuns[req.GetRunId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "run not found")
	}
	return run, nil
}

func (f *fakeCLIImprovementsServer) ListRunLogs(_ context.Context, req *corev1.ListRunLogsRequest) (*corev1.ListRunLogsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*corev1.WorkflowRunLog
	for _, l := range f.wfLogs[req.GetRunId()] {
		if l.Seq > req.GetAfterSeq() {
			out = append(out, l)
		}
	}
	return &corev1.ListRunLogsResponse{Logs: out}, nil
}

func (f *fakeCLIImprovementsServer) ListChecks(_ context.Context, _ *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &corev1.ListChecksResponse{Checks: f.verdicts}, nil
}

func (f *fakeCLIImprovementsServer) RerunRun(_ context.Context, req *corev1.RerunRunRequest) (*corev1.RerunRunResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rerunCalls = append(f.rerunCalls, req.GetRunId())
	if err, ok := f.rerunErrors[req.GetRunId()]; ok {
		return nil, err
	}
	if r, ok := f.wfRuns[req.GetRunId()]; ok {
		return &corev1.RerunRunResponse{
			Run: &corev1.WorkflowRun{
				Id:         r.GetId() + "_retry",
				WorkflowId: r.GetWorkflowId(),
				Phase:      "queued",
				Attempt:    r.GetAttempt() + 1,
			},
		}, nil
	}
	return nil, status.Error(codes.NotFound, "workflow run not found")
}

func (f *fakeCLIImprovementsServer) SearchCode(_ context.Context, req *corev1.SearchCodeRequest) (*corev1.SearchCodeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSearchReq = req
	if f.searchResp != nil {
		return f.searchResp, nil
	}
	return &corev1.SearchCodeResponse{}, nil
}

func startFakeCLIImprovementsServer(t *testing.T, srv *fakeCLIImprovementsServer) (string, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	corev1.RegisterWorkflowServiceServer(grpcServer, srv)
	corev1.RegisterChangesetServiceServer(grpcServer, srv)
	corev1.RegisterCheckServiceServer(grpcServer, srv)
	corev1.RegisterRepositoryServiceServer(grpcServer, srv)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	home := t.TempDir()
	cfgDir := filepath.Join(home, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON, _ := json.Marshal(UserConfig{ServerAddr: lis.Addr().String(), Token: "tok_test"})
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	return lis.Addr().String(), home
}

func TestWorkflowLogsByChangesetAndEventFilter(t *testing.T) {
	csID := "cs_79ad586afc0000000000"
	deployRun := &corev1.WorkflowRun{
		Id:          "wrun_deploy2",
		Account:     "gitslice",
		WorkflowId:  "deploy-server-vm",
		EventKind:   "push",
		ChangesetId: csID,
		PatchsetId:  "ps_1",
		Phase:       "completed",
		Conclusion:  "success",
		Attempt:     2,
	}
	ciRun := &corev1.WorkflowRun{
		Id:          "wrun_ci1",
		Account:     "gitslice",
		WorkflowId:  "ci",
		EventKind:   "changeset",
		ChangesetId: csID,
		PatchsetId:  "ps_1",
		Phase:       "completed",
		Conclusion:  "success",
		Attempt:     1,
	}
	srv := &fakeCLIImprovementsServer{
		wfRuns: map[string]*corev1.WorkflowRun{
			"wrun_deploy2": deployRun,
			"wrun_ci1":     ciRun,
		},
		wfRunsByCS: map[string][]*corev1.WorkflowRun{
			csID: {deployRun, ciRun},
		},
		wfLogs: map[string][]*corev1.WorkflowRunLog{
			"wrun_deploy2": {{Seq: 1, Stream: "stdout", Chunk: "deployed slot=8081\n"}},
		},
	}
	_, home := startFakeCLIImprovementsServer(t, srv)

	// 1. gs workflow logs --changeset 79ad586afc deploy-server-vm fetches logs for deployRun.
	var stdout, stderr bytes.Buffer
	r := Runner{Stdout: &stdout, Stderr: &stderr, Home: home, Dir: t.TempDir(), Insecure: true}
	if err := r.Run(context.Background(), []string{"workflow", "logs", "--changeset", "79ad586afc", "deploy-server-vm"}); err != nil {
		t.Fatalf("gs workflow logs --changeset failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "deployed slot=8081") {
		t.Fatalf("stdout = %q, want deployed log", stdout.String())
	}

	// 2. gs workflow runs --changeset 79ad586afc --event push filters to push runs only.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"workflow", "runs", "--changeset", "79ad586afc", "--event", "push"}); err != nil {
		t.Fatalf("gs workflow runs --event push failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "wrun_deploy2") || strings.Contains(stdout.String(), "wrun_ci1") {
		t.Fatalf("gs workflow runs --event push stdout = %q, want only push run wrun_deploy2", stdout.String())
	}
}

func TestSubmitPrintsTriggeredWorkflowsAndHint(t *testing.T) {
	csID := "cs_79ad586afc0000000000"
	deployRun := &corev1.WorkflowRun{
		Id:          "wrun_deploy1",
		Account:     "gitslice",
		WorkflowId:  "deploy-server-vm",
		EventKind:   "push",
		ChangesetId: csID,
		Phase:       "queued",
	}
	srv := &fakeCLIImprovementsServer{
		wfRuns: map[string]*corev1.WorkflowRun{"wrun_deploy1": deployRun},
		wfRunsByCS: map[string][]*corev1.WorkflowRun{
			csID: {deployRun},
		},
	}
	_, home := startFakeCLIImprovementsServer(t, srv)

	var stdout, stderr bytes.Buffer
	r := Runner{Stdout: &stdout, Stderr: &stderr, Home: home, Dir: t.TempDir(), Insecure: true}
	if err := r.Run(context.Background(), []string{"submit", "79ad586afc", "--no-watch"}); err != nil {
		t.Fatalf("gs submit failed: %v\nstderr:\n%s", err, stderr.String())
	}
	out := stdout.String()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "submitted changeset 79ad586afc") || !strings.HasPrefix(lines[2], "landed as commit sha256:") {
		t.Fatalf("submit first 3 lines changed unexpectedly:\n%s", out)
	}
	if !strings.Contains(out, "triggered workflows:") || !strings.Contains(out, "wrun_deploy1") {
		t.Fatalf("expected triggered workflows summary in submit output:\n%s", out)
	}
	if !strings.Contains(out, "gs workflow logs --changeset 79ad586afc deploy-server-vm --follow") {
		t.Fatalf("expected actionable workflow hint in submit output:\n%s", out)
	}
}

func TestWorkflowRerunFailedRetriesAllAndReportsSkipped(t *testing.T) {
	csID := "cs_79ad586afc0000000000"
	fail1 := &corev1.WorkflowRun{Id: "wrun_fail1", PatchsetId: "ps_1", WorkflowId: "test", Phase: "completed", Conclusion: "failure", Attempt: 1}
	fail2 := &corev1.WorkflowRun{Id: "wrun_fail2", PatchsetId: "ps_1", WorkflowId: "web/build", Phase: "completed", Conclusion: "infra_error", Attempt: 1}
	srv := &fakeCLIImprovementsServer{
		wfRuns: map[string]*corev1.WorkflowRun{
			"wrun_fail1": fail1,
			"wrun_fail2": fail2,
		},
		wfRunsByCS: map[string][]*corev1.WorkflowRun{
			csID: {fail1, fail2},
		},
		verdicts: []*corev1.CheckVerdict{
			{CheckKey: "vet", Status: "passed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_pass"}},
			{CheckKey: "test", Status: "failed", Required: true, ProducerWorkflowId: "test", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_fail1"}},
			{CheckKey: "web/build", Status: "failed", Required: true, ProducerWorkflowId: "web/build", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_fail2"}},
			{CheckKey: "github-ci", Status: "failed", Required: true, ProducerMode: "external", ActiveEvidence: &corev1.CheckEvidence{EvidenceKind: "external_attestation"}},
		},
	}
	_, home := startFakeCLIImprovementsServer(t, srv)

	var stdout, stderr bytes.Buffer
	r := Runner{Stdout: &stdout, Stderr: &stderr, Home: home, Dir: t.TempDir(), Insecure: true}
	if err := r.Run(context.Background(), []string{"workflow", "rerun", "79ad586afc", "--failed"}); err != nil {
		t.Fatalf("gs workflow rerun --failed failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "rerunning test as wrun_fail1_retry") || !strings.Contains(stdout.String(), "rerunning web/build as wrun_fail2_retry") {
		t.Fatalf("unexpected rerun stdout:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "could not rerun github-ci") {
		t.Fatalf("expected skipped external check note on stderr, got:\n%s", stderr.String())
	}
}

func TestCheckProgressWatchWaitAllMode(t *testing.T) {
	var out bytes.Buffer
	w := newCheckProgressWatch(&out)
	w.WaitAll = true
	required := map[string]bool{"test": true, "web/build": true}

	// Poll 1: test failed, web/build still running -> waitAll must NOT return an error yet.
	err := w.Observe("cs_abc12345670000", "test", required, []*corev1.CheckVerdict{
		{CheckKey: "test", Status: "failed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_1"}},
		{CheckKey: "web/build", Status: "running", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_2"}},
	})
	if err != nil {
		t.Fatalf("waitAll returned early while web/build was running: %v", err)
	}

	// Poll 2: web/build also fails -> waitAll now reports both failures with --failed hint.
	err = w.Observe("cs_abc12345670000", "test", required, []*corev1.CheckVerdict{
		{CheckKey: "test", Status: "failed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_1"}},
		{CheckKey: "web/build", Status: "failed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_2"}},
	})
	if !isUserErrorCode(err, "required_check_failed") {
		t.Fatalf("expected required_check_failed, got %v", err)
	}
	if !strings.Contains(err.Error(), "2 required checks failed") || !strings.Contains(err.Error(), "gs workflow rerun --changeset abc1234567 --failed") {
		t.Fatalf("unexpected multi-failure error: %v", err)
	}
	if len(w.FailedVerdicts) != 2 {
		t.Fatalf("FailedVerdicts = %d, want 2", len(w.FailedVerdicts))
	}
}

func TestCreateDescriptionShorthandFlag(t *testing.T) {
	r := Runner{}
	root := r.rootCommand()
	for _, path := range [][]string{{"create"}, {"cs", "create"}} {
		cmd, _, err := root.Find(path)
		if err != nil {
			t.Fatalf("Find(%v): %v", path, err)
		}
		flag := cmd.Flags().ShorthandLookup("d")
		if flag == nil || flag.Name != "description" {
			t.Fatalf("%v -d shorthand = %v, want description", path, flag)
		}
	}
}

func TestSearchCommandDefaultsToWorkspaceSliceAndSupportsFlags(t *testing.T) {
	srv := &fakeCLIImprovementsServer{
		searchResp: &corev1.SearchCodeResponse{
			CommitId:     "sha256:abc12345",
			IndexSource:  "searchshard",
			ShardsTotal:  8,
			ShardsRouted: 2,
			Matches: []*corev1.SearchCodeMatch{
				{
					Path:   "/gitslice/service/repository_search.go",
					Line:   42,
					Column: 6,
					Text:   "func (s *RepositoryService) SearchCode(",
					Slice:  &corev1.SliceRef{Account: "gitslice", Slice: "gitslice"},
				},
			},
		},
	}
	_, home := startFakeCLIImprovementsServer(t, srv)

	// Set up a minimal workspace so default scope picks gitslice:gitslice.
	wsDir := t.TempDir()
	gsDir := filepath.Join(wsDir, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsCfg, _ := json.Marshal(WorkspaceConfig{Account: "gitslice", Slice: "gitslice", IncludedPaths: []string{"/gitslice"}})
	if err := os.WriteFile(filepath.Join(gsDir, "slice.json"), wsCfg, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	r := Runner{Stdout: &stdout, Stderr: &stderr, Home: home, Dir: wsDir, Insecure: true}
	if err := r.Run(context.Background(), []string{"search", "SearchCode", "--glob", "*.go"}); err != nil {
		t.Fatalf("gs search failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if srv.lastSearchReq.GetSlice().GetAccount() != "gitslice" || srv.lastSearchReq.GetSlice().GetSlice() != "gitslice" {
		t.Fatalf("expected workspace default slice gitslice:gitslice, got %+v", srv.lastSearchReq.GetSlice())
	}
	if srv.lastSearchReq.GetGlob() != "*.go" {
		t.Fatalf("glob = %q, want *.go", srv.lastSearchReq.GetGlob())
	}
	if !strings.Contains(stdout.String(), "/gitslice/service/repository_search.go:42:6: func (s *RepositoryService) SearchCode(") {
		t.Fatalf("unexpected search stdout:\n%s", stdout.String())
	}

	// --all clears slice/account and --json outputs structured matches.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"search", "SearchCode", "--all", "--regex", "--json"}); err != nil {
		t.Fatalf("gs search --all --json failed: %v", err)
	}
	if srv.lastSearchReq.GetSlice() != nil || srv.lastSearchReq.GetAccount() != "" || !srv.lastSearchReq.GetRegex() {
		t.Fatalf("expected global regex request, got %+v", srv.lastSearchReq)
	}
	var parsed search.Output
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid search JSON output: %v\n%s", err, stdout.String())
	}
	if len(parsed.Matches) != 1 || parsed.Matches[0].Slice != "gitslice/gitslice" {
		t.Fatalf("unexpected JSON search output: %+v", parsed)
	}
}
