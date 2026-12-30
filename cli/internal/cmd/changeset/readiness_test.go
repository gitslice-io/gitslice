package changeset

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestBuildReadinessSummaryAllCheckStatesAndBlockers(t *testing.T) {
	cs := &corev1.Changeset{
		Id:                    "cs_abcdef1234567890",
		Status:                "draft",
		Title:                 "Fix readiness output",
		CurrentPatchsetId:     "ps_2",
		CurrentPatchsetNumber: 2,
		ChangesRequestedCount: 1,
		SubmitRequirements: &corev1.SubmitRequirements{
			RequiredChecks: []string{"src/vet", "src/test", "src/build", "src/e2e", "src/github-ci"},
		},
		ApprovalStatus: &corev1.ApprovalStatus{
			Satisfied: false,
			Requirements: []*corev1.ApprovalRequirement{
				{
					Kind:      "path_owners",
					Satisfied: false,
					Required:  1,
					Current:   0,
					Label:     "Path owners (@acme/api-owners)",
					Detail:    "/acme/api/handler.go",
				},
				{
					Kind:      "gitslice_config",
					Satisfied: true,
					Required:  1,
					Current:   1,
					Label:     "Config owner approval",
					Detail:    "/acme/.gitslice/config.yaml requires an owner or admin of acme",
				},
			},
		},
		Patchsets: []*corev1.Patchset{
			{
				Id:           "ps_2",
				Number:       2,
				ChangedPaths: []string{"/acme/api/handler.go"},
				SubmitRequirements: &corev1.SubmitRequirements{
					RequiredChecks: []string{"src/vet", "src/test", "src/build", "src/e2e", "src/github-ci"},
				},
			},
		},
	}

	data := ReadinessData{
		Verdicts: []*corev1.CheckVerdict{
			{CheckKey: "src/vet", PatchsetId: "ps_2", Status: "passed", Required: true, ProducerWorkflowId: "src/vet", ActiveEvidence: &corev1.CheckEvidence{Id: "ev_vet", RunId: "wrun_vet", EvidenceKind: "runner_execution"}},
			{CheckKey: "src/test", PatchsetId: "ps_2", Status: "failed", Required: true, ProducerWorkflowId: "src/test", ActiveEvidence: &corev1.CheckEvidence{Id: "ev_test", RunId: "wrun_test", Summary: "TestFoo failed"}},
			{CheckKey: "src/build", PatchsetId: "ps_2", Status: "pending", Required: true, ProducerWorkflowId: "src/build"},
			{CheckKey: "src/e2e", PatchsetId: "ps_2", Status: "running", Required: true, ProducerWorkflowId: "src/e2e", ActiveEvidence: &corev1.CheckEvidence{Id: "ev_e2e", RunId: "wrun_e2e"}},
			{CheckKey: "extra/lint", PatchsetId: "ps_2", Status: "passed", ActiveEvidence: &corev1.CheckEvidence{Id: "ev_lint", RunId: "wrun_lint"}},
		},
		WorkflowRuns: []*corev1.WorkflowRun{
			{Id: "wrun_vet", WorkflowId: "src/vet", PatchsetId: "ps_2", Phase: "completed", Conclusion: "success", Metrics: &corev1.RunMetrics{RunMs: 1200}},
			{Id: "wrun_build", WorkflowId: "src/build", PatchsetId: "ps_2", Phase: "queued", AssignedRunnerId: "r_1", AssignedRunnerName: "ci-box", QueueReason: "runner ci-box is offline"},
			{Id: "wrun_e2e", WorkflowId: "src/e2e", PatchsetId: "ps_2", Phase: "running", AssignedRunnerName: "ci-box-2"},
		},
	}

	summary := BuildReadinessSummary(cs, data)
	if summary == nil {
		t.Fatal("expected non-nil ReadinessSummary")
	}
	if summary.Ready {
		t.Fatalf("expected Ready=false, got %+v", summary)
	}
	if len(summary.RequiredChecks) != 5 {
		t.Fatalf("len(RequiredChecks) = %d, want 5", len(summary.RequiredChecks))
	}
	if len(summary.OtherChecks) != 1 || summary.OtherChecks[0].Name != "extra/lint" {
		t.Fatalf("OtherChecks = %+v, want [extra/lint]", summary.OtherChecks)
	}

	gotStates := map[string]string{}
	for _, c := range summary.RequiredChecks {
		gotStates[c.Name] = c.State
	}
	for name, want := range map[string]string{
		"src/vet":       "passed",
		"src/test":      "failed",
		"src/build":     "running",
		"src/e2e":       "running",
		"src/github-ci": "not_started",
	} {
		if gotStates[name] != want {
			t.Errorf("check %s state = %q, want %q", name, gotStates[name], want)
		}
	}

	var buf bytes.Buffer
	PrintReadinessSummary(&buf, summary)
	text := buf.String()
	for _, want := range []string{
		"readiness: blocked (",
		"required_checks:",
		"[passed] src/vet (wrun_vet, 1.2s)",
		"[failed] src/test (wrun_test) — TestFoo failed",
		"[running] src/build (wrun_build, queued, on ci-box) — runner ci-box is offline",
		"[running] src/e2e (wrun_e2e, on ci-box-2)",
		"[not started] src/github-ci",
		"other_checks:",
		"[passed] extra/lint (wrun_lint)",
		"approvals:",
		"[missing] Path owners (@acme/api-owners) (0/1) — /acme/api/handler.go",
		"[passed] Config owner approval (1/1)",
		"blockers:",
		"fix: gs workflow logs wrun_test --failures && gs workflow rerun wrun_test",
		"fix: gs workflow runs --changeset abcdef1234",
		"fix: gs runner status",
		"fix: gs workflow watch abcdef1234",
		"fix: gs cs approve abcdef1234",
		"fix: gs push",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("PrintReadinessSummary missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "gs cs allow-secrets abcdef1234") {
		t.Errorf("PrintReadinessSummary unexpectedly suggested gs cs allow-secrets when secrets approval is not required:\n%s", text)
	}
}

func TestBuildReadinessSummaryExternalCIApprovalAndSecretGates(t *testing.T) {
	t.Run("external patchset waiting for approve-ci", func(t *testing.T) {
		cs := &corev1.Changeset{
			Id:                "cs_1122334455667788",
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredChecks: []string{"src/test", "src/vet"},
			},
			CiApprovalStatus: &corev1.PatchsetCIApprovalStatus{
				Required: true,
				Approved: false,
			},
		}
		summary := BuildReadinessSummary(cs, ReadinessData{})
		if summary.Ready {
			t.Fatal("expected Ready=false")
		}
		if len(summary.Blockers) != 1 || summary.Blockers[0].Kind != "ci_approval" {
			t.Fatalf("blockers = %+v, want single deduplicated ci_approval blocker", summary.Blockers)
		}
		if summary.Blockers[0].Remediation != "gs cs approve-ci 1122334455" {
			t.Fatalf("remediation = %q, want gs cs approve-ci 1122334455", summary.Blockers[0].Remediation)
		}
		for _, c := range summary.RequiredChecks {
			if c.State != "not_started" || !strings.Contains(c.Reason, "CI approval") {
				t.Errorf("check %+v expected not_started with CI approval reason", c)
			}
		}
	})

	t.Run("external patchset touching sensitive config", func(t *testing.T) {
		cs := &corev1.Changeset{
			Id:                "cs_1122334455667788",
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredChecks: []string{"src/test"},
			},
			CiApprovalStatus: &corev1.PatchsetCIApprovalStatus{
				Required:               true,
				Approved:               false,
				TouchesSensitiveConfig: true,
				SensitivePath:          "/acme/.gitslice/config.yaml",
			},
		}
		summary := BuildReadinessSummary(cs, ReadinessData{})
		var buf bytes.Buffer
		PrintReadinessSummary(&buf, summary)
		text := buf.String()
		if !strings.Contains(text, "/acme/.gitslice/config.yaml") || !strings.Contains(text, "account admin") || !strings.Contains(text, "gs cs approve-ci 1122334455") {
			t.Fatalf("expected sensitive path admin CI approval guidance:\n%s", text)
		}
	})

	t.Run("external secretless approved check waiting on allow-secrets", func(t *testing.T) {
		cs := &corev1.Changeset{
			Id:                "cs_1122334455667788",
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredChecks: []string{"src/test", "src/deploy-check"},
			},
			CiApprovalStatus: &corev1.PatchsetCIApprovalStatus{
				Required:   true,
				Approved:   true,
				ApprovedBy: "bob",
			},
		}
		summary := BuildReadinessSummary(cs, ReadinessData{
			Verdicts: []*corev1.CheckVerdict{
				{CheckKey: "src/test", PatchsetId: "ps_1", Status: "passed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_1"}},
			},
		})
		if len(summary.Blockers) != 1 || summary.Blockers[0].Kind != "secrets_allowance" {
			t.Fatalf("blockers = %+v, want secrets_allowance", summary.Blockers)
		}
		if summary.Blockers[0].Remediation != "gs cs allow-secrets 1122334455" {
			t.Fatalf("remediation = %q, want gs cs allow-secrets 1122334455", summary.Blockers[0].Remediation)
		}
	})

	t.Run("owner changeset with unstarted github-ci is not misclassified as secrets_allowance", func(t *testing.T) {
		cs := &corev1.Changeset{
			Id:                "cs_4e7e435a970c3036",
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredChecks: []string{"src/test", "src/github-ci"},
			},
		}
		summary := BuildReadinessSummary(cs, ReadinessData{
			Verdicts: []*corev1.CheckVerdict{
				{CheckKey: "src/test", PatchsetId: "ps_1", Status: "passed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_1"}},
			},
		})
		if len(summary.Blockers) != 1 || summary.Blockers[0].Kind != "check_not_started" {
			t.Fatalf("blockers = %+v, want single check_not_started blocker (not secrets_allowance)", summary.Blockers)
		}
		if summary.Blockers[0].Remediation != "gs workflow runs --changeset 4e7e435a97" {
			t.Fatalf("remediation = %q, want gs workflow runs --changeset 4e7e435a97", summary.Blockers[0].Remediation)
		}
	})

	t.Run("admin changeset modifying sensitive config path is not misclassified as secrets_allowance", func(t *testing.T) {
		cs := &corev1.Changeset{
			Id:                "cs_4bdb764d89563134",
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
			Patchsets: []*corev1.Patchset{
				{
					Id:           "ps_1",
					Number:       1,
					ChangedPaths: []string{"/gitslice/src/.gitslice/config.yaml"},
				},
			},
			ApprovalStatus: &corev1.ApprovalStatus{
				Requirements: []*corev1.ApprovalRequirement{
					{Kind: "gitslice_config", Satisfied: true},
				},
			},
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredChecks: []string{"src/build", "src/github-ci"},
			},
		}
		summary := BuildReadinessSummary(cs, ReadinessData{
			Verdicts: []*corev1.CheckVerdict{
				{CheckKey: "src/build", PatchsetId: "ps_1", Status: "pending", Required: true},
				{CheckKey: "src/github-ci", PatchsetId: "ps_1", Status: "pending", Required: true},
			},
		})
		for _, b := range summary.Blockers {
			if b.Kind == "secrets_allowance" {
				t.Fatalf("admin changeset with satisfied config approval should not surface secrets_allowance blocker: %+v", summary.Blockers)
			}
		}
	})

	t.Run("secrets_approval_required true surfaces secrets_allowance and clears once approved", func(t *testing.T) {
		cs := &corev1.Changeset{
			Id:                "cs_4e7e435a970c3036",
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredChecks: []string{"src/github-ci"},
			},
			CiApprovalStatus: &corev1.PatchsetCIApprovalStatus{
				SecretsApprovalRequired: true,
				SecretsApproved:         false,
			},
		}
		summary := BuildReadinessSummary(cs, ReadinessData{})
		if len(summary.Blockers) != 1 || summary.Blockers[0].Kind != "secrets_allowance" {
			t.Fatalf("blockers = %+v, want secrets_allowance when secrets_approval_required=true", summary.Blockers)
		}
		if summary.Blockers[0].Remediation != "gs cs allow-secrets 4e7e435a97" {
			t.Fatalf("remediation = %q, want gs cs allow-secrets 4e7e435a97", summary.Blockers[0].Remediation)
		}

		cs.CiApprovalStatus.SecretsApproved = true
		after := BuildReadinessSummary(cs, ReadinessData{})
		if len(after.Blockers) != 1 || after.Blockers[0].Kind != "check_not_started" {
			t.Fatalf("blockers after secrets approved = %+v, want check_not_started", after.Blockers)
		}
	})

	t.Run("workflow run errored due to missing secret", func(t *testing.T) {
		cs := &corev1.Changeset{
			Id:                "cs_1122334455667788",
			Status:            "draft",
			CurrentPatchsetId: "ps_1",
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredChecks: []string{"src/github-ci"},
			},
		}
		summary := BuildReadinessSummary(cs, ReadinessData{
			WorkflowRuns: []*corev1.WorkflowRun{
				{
					Id:         "wrun_secret_1",
					WorkflowId: "src/github-ci",
					PatchsetId: "ps_1",
					Phase:      "completed",
					Conclusion: "infra_error",
					Error:      "no secret GITHUB_TOKEN applies at /acme/src",
				},
			},
		})
		if len(summary.RequiredChecks) != 1 || summary.RequiredChecks[0].State != "failed" {
			t.Fatalf("RequiredChecks = %+v, want failed", summary.RequiredChecks)
		}
		if summary.RequiredChecks[0].Remediation != "gs cs allow-secrets 1122334455" {
			t.Fatalf("remediation = %q, want gs cs allow-secrets 1122334455", summary.RequiredChecks[0].Remediation)
		}
	})
}

func TestBuildReadinessSummaryReadyBaseUpdateAndTerminal(t *testing.T) {
	readyCS := &corev1.Changeset{
		Id:                "cs_9988776655443322",
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
		SubmitRequirements: &corev1.SubmitRequirements{
			RequiredChecks: []string{"src/test"},
		},
		ApprovalStatus: &corev1.ApprovalStatus{
			Satisfied: true,
			Requirements: []*corev1.ApprovalRequirement{
				{Kind: "slice_approvals", Satisfied: true, Required: 1, Current: 1, Label: "Approvals"},
			},
		},
	}
	ready := BuildReadinessSummary(readyCS, ReadinessData{
		Verdicts: []*corev1.CheckVerdict{{CheckKey: "src/test", PatchsetId: "ps_1", Status: "passed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_1"}}},
	})
	if !ready.Ready || len(ready.Blockers) != 0 {
		t.Fatalf("expected Ready=true, got %+v", ready)
	}
	var buf bytes.Buffer
	PrintReadinessSummary(&buf, ready)
	if !strings.Contains(buf.String(), "readiness: ready") {
		t.Fatalf("expected readiness: ready in:\n%s", buf.String())
	}

	if got := BuildReadinessSummary(&corev1.Changeset{Id: "cs_done", Status: "submitted"}, ReadinessData{}); got != nil {
		t.Fatalf("expected nil ReadinessSummary for submitted changeset, got %+v", got)
	}
	if got := BuildReadinessSummary(&corev1.Changeset{Id: "cs_ab", Status: "abandoned"}, ReadinessData{}); got != nil {
		t.Fatalf("expected nil ReadinessSummary for abandoned changeset, got %+v", got)
	}

	blockedCS := &corev1.Changeset{
		Id:                  "cs_5555666677778888",
		Status:              "draft",
		CurrentPatchsetId:   "ps_1",
		SubmitBlockedReason: "BlockedOnStackParent",
		ParentChangesetId:   "cs_aaaabbbbccccdddd",
		Patchsets: []*corev1.Patchset{
			{
				Id:        "ps_1",
				Number:    1,
				Conflicts: []*corev1.PatchsetConflict{{Path: "/acme/a.go"}},
			},
		},
	}
	blocked := BuildReadinessSummary(blockedCS, ReadinessData{})
	buf.Reset()
	PrintReadinessSummary(&buf, blocked)
	for _, want := range []string{"gs land aaaabbbbcc", "unresolved merge conflicts", "gs sync"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("blocked output missing %q:\n%s", want, buf.String())
		}
	}
}

func TestCompactChangesetForShowBriefAndNoEdits(t *testing.T) {
	orig := &corev1.Changeset{
		Id:                    "cs_abcdef1234567890",
		Status:                "draft",
		Title:                 "Large refactor",
		CurrentPatchsetId:     "ps_1",
		CurrentPatchsetNumber: 1,
		Patchsets: []*corev1.Patchset{
			{
				Id:     "ps_1",
				Number: 1,
				FileEdits: []*corev1.FileEdit{
					{Op: "upsert", Path: "/acme/a.go", BlobId: "blob_1", ContentHash: "sha256:1"},
					{Op: "delete", Path: "/acme/b.go"},
				},
				Coverage: []*corev1.PathCoverage{
					{Path: "/acme/a.go", CoveringSliceIds: []string{"slice_1"}},
				},
				PathBases: []*corev1.PathBase{{Path: "/acme/a.go", Exists: true}},
				ReadSet:   []*corev1.PathSetEntry{{Path: "/acme/a.go"}},
				WriteSet:  []*corev1.PathSetEntry{{Path: "/acme/a.go"}},
			},
		},
	}

	noEdits := CompactChangesetForShow(orig, ShowFlags{NoEdits: true})
	if len(orig.Patchsets[0].FileEdits) != 2 {
		t.Fatal("CompactChangesetForShow mutated original changeset")
	}
	psNoEdits := noEdits.Patchsets[0]
	if len(psNoEdits.FileEdits) != 0 || len(psNoEdits.Coverage) != 0 {
		t.Fatalf("expected file_edits and coverage omitted with --no-edits, got edits=%d cov=%d", len(psNoEdits.FileEdits), len(psNoEdits.Coverage))
	}
	if len(psNoEdits.ChangedPaths) != 2 {
		t.Fatalf("expected changed_paths derived from file_edits, got %v", psNoEdits.ChangedPaths)
	}
	if len(psNoEdits.PathBases) != 1 {
		t.Fatalf("expected path_bases retained with --no-edits, got %d", len(psNoEdits.PathBases))
	}

	brief := CompactChangesetForShow(orig, ShowFlags{Brief: true})
	psBrief := brief.Patchsets[0]
	if len(psBrief.FileEdits) != 0 || len(psBrief.Coverage) != 0 || len(psBrief.PathBases) != 0 || len(psBrief.ReadSet) != 0 || len(psBrief.WriteSet) != 0 {
		t.Fatalf("expected all bulky patchset arrays omitted with --brief, got %+v", psBrief)
	}
	if len(psBrief.ChangedPaths) != 2 {
		t.Fatalf("expected changed_paths preserved with --brief, got %v", psBrief.ChangedPaths)
	}
	raw, err := json.Marshal(brief)
	if err != nil {
		t.Fatal(err)
	}
	rawStr := string(raw)
	for _, forbidden := range []string{`"file_edits"`, `"coverage"`, `"path_bases"`, `"read_set"`, `"write_set"`} {
		if strings.Contains(rawStr, forbidden) {
			t.Errorf("--brief JSON unexpectedly contains %s:\n%s", forbidden, rawStr)
		}
	}
	if !strings.Contains(rawStr, `"changed_paths"`) {
		t.Errorf("--brief JSON missing changed_paths:\n%s", rawStr)
	}
}

type fakeReadinessServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedCheckServiceServer
	corev1.UnimplementedWorkflowServiceServer

	cs           *corev1.Changeset
	verdicts     []*corev1.CheckVerdict
	workflowRuns []*corev1.WorkflowRun
}

func (f *fakeReadinessServer) GetChangeset(context.Context, *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return f.cs, nil
}

func (f *fakeReadinessServer) ListChecks(context.Context, *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	return &corev1.ListChecksResponse{Checks: f.verdicts, EvaluationStatus: "ok"}, nil
}

func (f *fakeReadinessServer) ListRuns(context.Context, *corev1.ListRunsRequest) (*corev1.ListRunsResponse, error) {
	return &corev1.ListRunsResponse{Runs: f.workflowRuns}, nil
}

type fakeSession struct {
	ctx  context.Context
	conn *grpc.ClientConn
	cs   *corev1.Changeset
}

func (s *fakeSession) Config() workspace.UserConfig                { return workspace.UserConfig{} }
func (s *fakeSession) Conn() *grpc.ClientConn                      { return s.conn }
func (s *fakeSession) Ctx() context.Context                        { return s.ctx }
func (s *fakeSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *fakeSession) DefaultAccount() (string, error)             { return "acme", nil }
func (s *fakeSession) ResolveAccount(raw string) (string, error)   { return raw, nil }
func (s *fakeSession) ActiveAccount() (string, error)              { return "acme", nil }
func (s *fakeSession) PersonalAccountSlug() (string, error)        { return "alice", nil }
func (s *fakeSession) ResolveSliceRef(string, bool) (*corev1.SliceRef, error) {
	return &corev1.SliceRef{Account: "acme", Slice: "app"}, nil
}
func (s *fakeSession) ResolveOptionalSliceRef(string) (*corev1.SliceRef, error) {
	return &corev1.SliceRef{Account: "acme", Slice: "app"}, nil
}
func (s *fakeSession) GetChangeset(id string) (*corev1.Changeset, error) {
	return corev1.NewChangesetServiceClient(s.conn).GetChangeset(s.ctx, &corev1.GetChangesetRequest{ChangesetId: id})
}
func (s *fakeSession) Auth() corev1.AuthServiceClient   { return corev1.NewAuthServiceClient(s.conn) }
func (s *fakeSession) Slice() corev1.SliceServiceClient { return corev1.NewSliceServiceClient(s.conn) }
func (s *fakeSession) Changeset() corev1.ChangesetServiceClient {
	return corev1.NewChangesetServiceClient(s.conn)
}
func (s *fakeSession) ChangesetStack() corev1.ChangesetStackServiceClient {
	return corev1.NewChangesetStackServiceClient(s.conn)
}
func (s *fakeSession) Repository() corev1.RepositoryServiceClient {
	return corev1.NewRepositoryServiceClient(s.conn)
}
func (s *fakeSession) Blob() corev1.BlobServiceClient { return corev1.NewBlobServiceClient(s.conn) }
func (s *fakeSession) Runner() corev1.RunnerServiceClient {
	return corev1.NewRunnerServiceClient(s.conn)
}
func (s *fakeSession) Check() corev1.CheckServiceClient { return corev1.NewCheckServiceClient(s.conn) }
func (s *fakeSession) Secret() corev1.SecretServiceClient {
	return corev1.NewSecretServiceClient(s.conn)
}
func (s *fakeSession) Workflow() corev1.WorkflowServiceClient {
	return corev1.NewWorkflowServiceClient(s.conn)
}
func (s *fakeSession) Notification() corev1.NotificationServiceClient {
	return corev1.NewNotificationServiceClient(s.conn)
}
func (s *fakeSession) Issue() corev1.IssueServiceClient { return corev1.NewIssueServiceClient(s.conn) }

func startFakeReadinessConn(t *testing.T, srv *fakeReadinessServer) *grpc.ClientConn {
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
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestRunChangesetStatusShowExplainWithReadinessAndBrief(t *testing.T) {
	srv := &fakeReadinessServer{
		cs: &corev1.Changeset{
			Id:                    "cs_abcdef1234567890",
			Status:                "draft",
			Title:                 "Unified readiness",
			Description:           "Long description line",
			Author:                "alice",
			AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
			CurrentPatchsetId:     "ps_1",
			CurrentPatchsetNumber: 1,
			SubmitRequirements: &corev1.SubmitRequirements{
				RequiredApprovals: 1,
				RequiredChecks:    []string{"src/vet", "src/test"},
			},
			ApprovalStatus: &corev1.ApprovalStatus{
				Satisfied: false,
				Requirements: []*corev1.ApprovalRequirement{
					{Kind: "path_owners", Satisfied: false, Required: 1, Current: 0, Label: "Path owners (@acme/core)", Detail: "/acme/app/a.go"},
				},
			},
			Patchsets: []*corev1.Patchset{
				{
					Id:     "ps_1",
					Number: 1,
					FileEdits: []*corev1.FileEdit{
						{Op: "upsert", Path: "/acme/app/a.go", BlobId: "blob_1"},
					},
					Coverage: []*corev1.PathCoverage{
						{Path: "/acme/app/a.go", CoveringSliceIds: []string{"slice_1"}},
					},
					SubmitRequirements: &corev1.SubmitRequirements{
						RequiredApprovals: 1,
						RequiredChecks:    []string{"src/vet", "src/test"},
					},
				},
			},
		},
		verdicts: []*corev1.CheckVerdict{
			{CheckKey: "src/vet", PatchsetId: "ps_1", Status: "passed", Required: true, ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_vet"}},
			{CheckKey: "src/test", PatchsetId: "ps_1", Status: "failed", Required: true, ProducerWorkflowId: "src/test", ActiveEvidence: &corev1.CheckEvidence{RunId: "wrun_test", Summary: "TestX failed"}},
		},
	}
	conn := startFakeReadinessConn(t, srv)
	deps := Deps{
		WithChangesetSession: func(ctx context.Context, requestedID string, fn func(s clibase.Session, target Target) error) error {
			return fn(&fakeSession{ctx: ctx, conn: conn}, Target{ChangesetID: requestedID})
		},
	}

	// 1. gs cs status (text + json)
	app := newStubApp()
	if err := RunChangesetStatus(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_abcdef1234567890", false, 0); err != nil {
		t.Fatalf("RunChangesetStatus text: %v", err)
	}
	for _, want := range []string{"readiness: blocked", "[passed] src/vet", "[failed] src/test", "[missing] Path owners (@acme/core)", "gs workflow logs wrun_test --failures", "gs cs approve abcdef1234"} {
		if !strings.Contains(app.stdout.String(), want) {
			t.Errorf("cs status text missing %q:\n%s", want, app.stdout.String())
		}
	}

	app.stdout.Reset()
	if err := RunChangesetStatus(app, deps, context.Background(), clibase.Options{Format: "json"}, "cs_abcdef1234567890", false, 0); err != nil {
		t.Fatalf("RunChangesetStatus json: %v", err)
	}
	var statusOut ChangesetOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &statusOut); err != nil {
		t.Fatalf("unmarshal status json: %v", err)
	}
	if statusOut.Readiness == nil || statusOut.Readiness.Ready || len(statusOut.Readiness.Blockers) != 2 {
		t.Fatalf("unexpected status readiness JSON: %+v", statusOut.Readiness)
	}

	// 2. gs cs show --brief (text + json)
	app.stdout.Reset()
	if err := RunChangesetShowWithFlags(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_abcdef1234567890", ShowFlags{Brief: true}); err != nil {
		t.Fatalf("RunChangesetShowWithFlags --brief text: %v", err)
	}
	briefText := app.stdout.String()
	if strings.Contains(briefText, "Long description line") || strings.Contains(briefText, "    /acme/app/a.go") {
		t.Fatalf("cs show --brief text should omit description and per-revision path list:\n%s", briefText)
	}
	if !strings.Contains(briefText, "readiness: blocked") || !strings.Contains(briefText, "v1 current changed=1") {
		t.Fatalf("cs show --brief text missing readiness or revision summary:\n%s", briefText)
	}

	app.stdout.Reset()
	if err := RunChangesetShowWithFlags(app, deps, context.Background(), clibase.Options{Format: "json"}, "cs_abcdef1234567890", ShowFlags{Brief: true}); err != nil {
		t.Fatalf("RunChangesetShowWithFlags --brief json: %v", err)
	}
	showJSON := app.stdout.String()
	if strings.Contains(showJSON, `"file_edits"`) || strings.Contains(showJSON, `"coverage"`) {
		t.Fatalf("cs show --brief --json should omit file_edits and coverage:\n%s", showJSON)
	}
	// Must remain unmarshalable into corev1.Changeset!
	var protoCS corev1.Changeset
	if err := json.Unmarshal([]byte(showJSON), &protoCS); err != nil {
		t.Fatalf("unmarshal cs show --json into corev1.Changeset: %v", err)
	}
	if protoCS.GetId() != "cs_abcdef1234567890" || len(protoCS.GetPatchsets()) != 1 || len(protoCS.GetPatchsets()[0].GetChangedPaths()) != 1 {
		t.Fatalf("unexpected unmarshaled Changeset: %+v", &protoCS)
	}
	var generic map[string]any
	if err := json.Unmarshal([]byte(showJSON), &generic); err != nil {
		t.Fatal(err)
	}
	if _, ok := generic["readiness"]; !ok {
		t.Fatalf("cs show --json missing readiness key:\n%s", showJSON)
	}

	// 3. gs cs explain (text)
	app.stdout.Reset()
	if err := RunChangesetExplain(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_abcdef1234567890"); err != nil {
		t.Fatalf("RunChangesetExplain text: %v", err)
	}
	explainText := app.stdout.String()
	for _, want := range []string{"readiness: blocked", "[failed] src/test", "validation:", "submit_requirements:"} {
		if !strings.Contains(explainText, want) {
			t.Errorf("cs explain text missing %q:\n%s", want, explainText)
		}
	}
}

func TestBuildReadinessSummaryErroredAndCanceledVerdicts(t *testing.T) {
	cs := &corev1.Changeset{
		Id:                "cs_f39baccbcd123456",
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
		SubmitRequirements: &corev1.SubmitRequirements{
			RequiredChecks: []string{"src/e2e-mysql", "src/lint", "src/no-run"},
		},
	}
	data := ReadinessData{
		Verdicts: []*corev1.CheckVerdict{
			{
				CheckKey:           "src/e2e-mysql",
				PatchsetId:         "ps_1",
				Status:             "errored",
				Required:           true,
				ProducerWorkflowId: "src/e2e-mysql",
				ActiveEvidence: &corev1.CheckEvidence{
					Id:           "ev_mysql",
					RunId:        "wrun_mysql",
					EvidenceKind: "runner_execution",
				},
			},
			{
				CheckKey:           "src/lint",
				PatchsetId:         "ps_1",
				Status:             "canceled",
				Required:           true,
				ProducerWorkflowId: "src/lint",
				ActiveEvidence: &corev1.CheckEvidence{
					Id:           "ev_lint",
					RunId:        "wrun_lint",
					EvidenceKind: "runner_execution",
					Reason:       "canceled",
				},
			},
			{
				CheckKey:           "src/no-run",
				PatchsetId:         "ps_1",
				Status:             "errored",
				Required:           true,
				ProducerWorkflowId: "src/no-run",
			},
		},
		WorkflowRuns: []*corev1.WorkflowRun{
			{
				Id:         "wrun_mysql",
				WorkflowId: "src/e2e-mysql",
				PatchsetId: "ps_1",
				Phase:      "completed",
				Conclusion: "infra_error",
				Reason:     "checkout_error",
				Error:      "manifest HTTP 502: error code: 502",
			},
			{
				Id:         "wrun_lint",
				WorkflowId: "src/lint",
				PatchsetId: "ps_1",
				Phase:      "completed",
				Conclusion: "canceled",
				Reason:     "canceled",
			},
		},
	}

	summary := BuildReadinessSummary(cs, data)
	if summary == nil || summary.Ready {
		t.Fatalf("expected blocked ReadinessSummary, got %+v", summary)
	}
	if len(summary.RequiredChecks) != 3 {
		t.Fatalf("len(RequiredChecks) = %d, want 3", len(summary.RequiredChecks))
	}
	for _, c := range summary.RequiredChecks {
		if c.State != "failed" {
			t.Errorf("check %s (raw=%s) state = %q, want failed", c.Name, c.RawStatus, c.State)
		}
		if c.Remediation == "" {
			t.Errorf("check %s (raw=%s) missing remediation", c.Name, c.RawStatus)
		}
	}
	if len(summary.Blockers) != 3 {
		t.Fatalf("len(Blockers) = %d, want 3: %+v", len(summary.Blockers), summary.Blockers)
	}
	wantByTarget := map[string]struct {
		summarySubstr string
		remediation   string
	}{
		"src/e2e-mysql": {
			summarySubstr: "required check src/e2e-mysql errored (wrun_mysql): manifest HTTP 502: error code: 502",
			remediation:   "gs workflow logs wrun_mysql --failures && gs workflow rerun wrun_mysql",
		},
		"src/lint": {
			summarySubstr: "required check src/lint canceled (wrun_lint): canceled",
			remediation:   "gs workflow logs wrun_lint --failures && gs workflow rerun wrun_lint",
		},
		"src/no-run": {
			summarySubstr: "required check src/no-run errored",
			remediation:   "gs workflow rerun --changeset f39baccbcd src/no-run",
		},
	}
	for _, b := range summary.Blockers {
		if b.Kind != "check_failed" {
			t.Errorf("blocker %s kind = %q, want check_failed (summary=%q)", b.Target, b.Kind, b.Summary)
		}
		want, ok := wantByTarget[b.Target]
		if !ok {
			t.Errorf("unexpected blocker target %q", b.Target)
			continue
		}
		if !strings.Contains(b.Summary, want.summarySubstr) {
			t.Errorf("blocker %s summary = %q, want substring %q", b.Target, b.Summary, want.summarySubstr)
		}
		if b.Remediation != want.remediation {
			t.Errorf("blocker %s remediation = %q, want %q", b.Target, b.Remediation, want.remediation)
		}
	}
}
