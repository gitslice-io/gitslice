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
	corev1.UnimplementedAutomationServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedRepositoryServiceServer

	mu            sync.Mutex
	autoRuns      map[string]*corev1.AutomationRun
	autoRunsByCS  map[string][]*corev1.AutomationRun
	autoLogs      map[string][]*corev1.AutomationRunLog
	checkRuns     []*corev1.CheckRun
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

func (f *fakeCLIImprovementsServer) ListAutomationRuns(_ context.Context, req *corev1.ListAutomationRunsRequest) (*corev1.ListAutomationRunsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &corev1.ListAutomationRunsResponse{Runs: f.autoRunsByCS[req.GetChangesetId()]}, nil
}

func (f *fakeCLIImprovementsServer) GetAutomationRun(_ context.Context, req *corev1.GetAutomationRunRequest) (*corev1.AutomationRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.autoRuns[req.GetRunId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "run not found")
	}
	return run, nil
}

func (f *fakeCLIImprovementsServer) ListAutomationRunLogs(_ context.Context, req *corev1.ListAutomationRunLogsRequest) (*corev1.ListAutomationRunLogsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*corev1.AutomationRunLog
	for _, l := range f.autoLogs[req.GetRunId()] {
		if l.Seq > req.GetAfterSeq() {
			out = append(out, l)
		}
	}
	return &corev1.ListAutomationRunLogsResponse{Logs: out}, nil
}

func (f *fakeCLIImprovementsServer) ListCheckRuns(_ context.Context, _ *corev1.ListCheckRunsRequest) (*corev1.ListCheckRunsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &corev1.ListCheckRunsResponse{Runs: f.checkRuns}, nil
}

func (f *fakeCLIImprovementsServer) RerunCheck(_ context.Context, req *corev1.RerunCheckRequest) (*corev1.CheckRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rerunCalls = append(f.rerunCalls, req.GetRunId())
	if err, ok := f.rerunErrors[req.GetRunId()]; ok {
		return nil, err
	}
	for _, r := range f.checkRuns {
		if r.GetId() == req.GetRunId() {
			return &corev1.CheckRun{
				Id:        r.GetId() + "_retry",
				CheckName: r.GetCheckName(),
				Status:    "queued",
				Attempt:   r.GetAttempt() + 1,
			}, nil
		}
	}
	return nil, status.Error(codes.NotFound, "check run not found")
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
	corev1.RegisterAutomationServiceServer(grpcServer, srv)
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

func TestAutomationLogsByChangesetFollowsCollapsedRun(t *testing.T) {
	csID := "cs_79ad586afc0000000000"
	collapsedRun := &corev1.AutomationRun{
		Id:           "arun_old1",
		Account:      "gitslice",
		AutomationId: "deploy-server-vm",
		EventKind:    "push",
		ChangesetId:  csID,
		Status:       "canceled",
		Error:        "superseded by newer queued run arun_new2",
	}
	supersedingRun := &corev1.AutomationRun{
		Id:           "arun_new2",
		Account:      "gitslice",
		AutomationId: "deploy-server-vm",
		EventKind:    "push",
		Status:       "succeeded",
	}
	ciRun := &corev1.AutomationRun{
		Id:           "arun_ci1",
		Account:      "gitslice",
		AutomationId: "ci",
		EventKind:    "changeset.created",
		ChangesetId:  csID,
		Status:       "succeeded",
	}
	srv := &fakeCLIImprovementsServer{
		autoRuns: map[string]*corev1.AutomationRun{
			"arun_old1": collapsedRun,
			"arun_new2": supersedingRun,
			"arun_ci1":  ciRun,
		},
		autoRunsByCS: map[string][]*corev1.AutomationRun{
			csID: {collapsedRun, ciRun},
		},
		autoLogs: map[string][]*corev1.AutomationRunLog{
			"arun_new2": {{Seq: 1, Stream: "stdout", Chunk: "deployed slot=8081\n"}},
		},
	}
	_, home := startFakeCLIImprovementsServer(t, srv)

	// 1. gs auto logs --changeset 79ad586afc deploy-server-vm follows collapsed chain to arun_new2.
	var stdout, stderr bytes.Buffer
	r := Runner{Stdout: &stdout, Stderr: &stderr, Home: home, Dir: t.TempDir(), Insecure: true}
	if err := r.Run(context.Background(), []string{"auto", "logs", "--changeset", "79ad586afc", "deploy-server-vm"}); err != nil {
		t.Fatalf("gs auto logs --changeset failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "deployed slot=8081") {
		t.Fatalf("stdout = %q, want deployed log from superseding run", stdout.String())
	}
	if !strings.Contains(stderr.String(), "collapsed into arun_new2") {
		t.Fatalf("stderr = %q, want collapsed-run notice", stderr.String())
	}

	// 2. gs auto runs --changeset 79ad586afc --event push filters to push runs only.
	stdout.Reset()
	stderr.Reset()
	if err := r.Run(context.Background(), []string{"auto", "runs", "--changeset", "79ad586afc", "--event", "push"}); err != nil {
		t.Fatalf("gs auto runs --event push failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "arun_old1") || strings.Contains(stdout.String(), "arun_ci1") {
		t.Fatalf("gs auto runs --event push stdout = %q, want only push run arun_old1", stdout.String())
	}
}

func TestSubmitPrintsTriggeredAutomationsAndHint(t *testing.T) {
	csID := "cs_79ad586afc0000000000"
	deployRun := &corev1.AutomationRun{
		Id:           "arun_deploy1",
		Account:      "gitslice",
		AutomationId: "deploy-server-vm",
		EventKind:    "push",
		ChangesetId:  csID,
		Status:       "queued",
	}
	srv := &fakeCLIImprovementsServer{
		autoRuns: map[string]*corev1.AutomationRun{"arun_deploy1": deployRun},
		autoRunsByCS: map[string][]*corev1.AutomationRun{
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
	if !strings.Contains(out, "triggered automations:") || !strings.Contains(out, "arun_deploy1") {
		t.Fatalf("expected triggered automations summary in submit output:\n%s", out)
	}
	if !strings.Contains(out, "gs auto logs --changeset 79ad586afc deploy-server-vm --follow") {
		t.Fatalf("expected actionable automation hint in submit output:\n%s", out)
	}
}

func TestCheckRerunFailedRetriesAllAndReportsSkipped(t *testing.T) {
	srv := &fakeCLIImprovementsServer{
		checkRuns: []*corev1.CheckRun{
			{Id: "run_pass", PatchsetId: "ps_1", CheckName: "vet", Status: "passed", Attempt: 1},
			{Id: "run_fail1", PatchsetId: "ps_1", CheckName: "test", Status: "failed", Attempt: 1},
			{Id: "run_fail2", PatchsetId: "ps_1", CheckName: "web/build", Status: "errored", Attempt: 1},
			{Id: "run_ext", PatchsetId: "ps_1", CheckName: "github-ci", Status: "failed", Attempt: 1},
		},
		rerunErrors: map[string]error{
			"run_ext": status.Error(codes.FailedPrecondition, "external checks cannot be rerun by server"),
		},
	}
	_, home := startFakeCLIImprovementsServer(t, srv)

	var stdout, stderr bytes.Buffer
	r := Runner{Stdout: &stdout, Stderr: &stderr, Home: home, Dir: t.TempDir(), Insecure: true}
	if err := r.Run(context.Background(), []string{"auto", "rerun", "79ad586afc", "--failed"}); err != nil {
		t.Fatalf("gs auto rerun --failed failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "rerunning test as run_fail1_retry") || !strings.Contains(stdout.String(), "rerunning web/build as run_fail2_retry") {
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
	err := w.Observe("cs_abc12345670000", "test", required, []*corev1.CheckRun{
		{Id: "run_1", CheckName: "test", Status: "failed"},
		{Id: "run_2", CheckName: "web/build", Status: "running"},
	})
	if err != nil {
		t.Fatalf("waitAll returned early while web/build was running: %v", err)
	}

	// Poll 2: web/build also fails -> waitAll now reports both failures with --failed hint.
	err = w.Observe("cs_abc12345670000", "test", required, []*corev1.CheckRun{
		{Id: "run_1", CheckName: "test", Status: "failed"},
		{Id: "run_2", CheckName: "web/build", Status: "failed"},
	})
	if !isUserErrorCode(err, "required_check_failed") {
		t.Fatalf("expected required_check_failed, got %v", err)
	}
	if !strings.Contains(err.Error(), "2 required checks failed") || !strings.Contains(err.Error(), "gs auto rerun --changeset abc1234567 --failed") {
		t.Fatalf("unexpected multi-failure error: %v", err)
	}
	if len(w.FailedRuns) != 2 {
		t.Fatalf("failedRuns = %d, want 2", len(w.FailedRuns))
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
	if len(parsed.Matches) != 1 || parsed.Matches[0].Slice != "gitslice:gitslice" {
		t.Fatalf("unexpected JSON search output: %+v", parsed)
	}
}
