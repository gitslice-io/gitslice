package climem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"gitslice.io/gitslice/cli"
	"net"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc"
)

func startWatchTestServer(t *testing.T) (string, *memory.Stores, *service.Handlers, string, *corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")

	handlers := service.New(service.Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Projectors:    mem.Projectors,
	}, mem.Objects, nil)

	const tok = "tok_watch_alice"
	resolve := func(ctx context.Context, token string) (*authctx.Principal, error) {
		if token == tok {
			return &authctx.Principal{SubjectID: "user_alice", SubjectKind: "user", ControllerSubjectID: "user_alice"}, nil
		}
		return mem.Auth.AuthenticateToken(ctx, token)
	}
	grpcServer := server.NewPrincipalGRPCServer(resolve, handlers, server.Config{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- grpcServer.Serve(lis) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		if err := <-errCh; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("server failed: %v", err)
		}
	})

	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")
	head, err := mem.Repository.GetRef(aliceCtx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, err := handlers.Changeset.Changesets.Create(aliceCtx, "user_alice", &corev1.CreateChangesetRequest{
		Title:          "watch cli test",
		AuthoringSlice: sliceRef,
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	ps, err := handlers.Changeset.Changesets.AddPatchset(aliceCtx, cs.GetId(), "", &corev1.Patchset{
		Author:       "user_alice",
		BaseCommitId: head.GetCommitId(),
	})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	return lis.Addr().String(), mem, handlers, tok, cs, ps
}

func newWatchTestRunner(t *testing.T, addr, token string) (cli.Runner, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	var stdout, stderr bytes.Buffer
	r := cli.Runner{
		Home:     home,
		Insecure: true,
		Stdout:   &stdout,
		Stderr:   &stderr,
	}
	if err := r.WriteUserConfig(cli.UserConfig{
		ServerAddr: addr,
		Token:      token,
	}); err != nil {
		t.Fatalf("writeUserConfig: %v", err)
	}
	return r, &stdout, &stderr
}

func TestWorkflowWatchChangesetChecksPassAndFailFast(t *testing.T) {
	addr, mem, handlers, tok, cs, ps := startWatchTestServer(t)
	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")
	sl, err := mem.Slices.Resolve(aliceCtx, &corev1.SliceRef{Account: "acme", Slice: "app"})
	if err != nil {
		t.Fatalf("Resolve slice: %v", err)
	}

	// Seed a ValidationSubject and requirement set with a single running check.
	subj, err := handlers.Check.Workflows.CreateOrGetValidationSubject(aliceCtx, storage.ValidationSubjectRecord{
		ID:          "vsub_watch_1",
		AccountID:   "acme",
		SliceID:     sl.GetId(),
		SubjectKind: "patchset",
		SubjectKey:  cs.GetId() + ":" + ps.GetId(),
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		Status:      "active",
	})
	if err != nil {
		t.Fatalf("CreateOrGetValidationSubject: %v", err)
	}
	if err := handlers.Check.Workflows.CreateRequirementSet(aliceCtx, storage.CheckRequirementSetRecord{
		ID:                   "reqset_watch_1",
		SubjectID:            subj.ID,
		EvaluationGeneration: 1,
		EvaluationStatus:     "ok",
	}, []storage.CheckRequirementRecord{{
		RequirementSetID: "reqset_watch_1",
		CheckKey:         "app/unit",
		ProducerMode:     "external",
		Required:         true,
		Applicability:    "applicable",
	}}); err != nil {
		t.Fatalf("CreateRequirementSet: %v", err)
	}
	if _, err := handlers.Check.Workflows.RecordCheckEvidenceAndVerdict(aliceCtx, storage.CheckEvidenceRecord{
		ID:               "cev_unit_1",
		SubjectID:        subj.ID,
		RequirementSetID: "reqset_watch_1",
		CheckKey:         "app/unit",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "running",
		ActorSubjectID:   "user_alice",
	}, false); err != nil {
		t.Fatalf("RecordCheckEvidenceAndVerdict running: %v", err)
	}

	// 1. Launch `gs workflow watch <id> --direct --json`, then pass the check.
	r, stdout, stderr := newWatchTestRunner(t, addr, tok)
	done := make(chan error, 1)
	go func() {
		done <- r.Run(context.Background(), []string{"workflow", "watch", cs.GetId(), "--direct", "--json", "--timeout", "10s"})
	}()

	time.Sleep(150 * time.Millisecond)
	if _, err := handlers.Check.Workflows.RecordCheckEvidenceAndVerdict(aliceCtx, storage.CheckEvidenceRecord{
		ID:               "cev_unit_2",
		SubjectID:        subj.ID,
		RequirementSetID: "reqset_watch_1",
		CheckKey:         "app/unit",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "passed",
		Summary:          "ok",
		ActorSubjectID:   "user_alice",
	}, false); err != nil {
		t.Fatalf("RecordCheckEvidenceAndVerdict passed: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("gs workflow watch expected pass, got err=%v stderr=%s", err, stderr.String())
	}
	var summary cli.TestWatchChangesetSummary
	if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
		t.Fatalf("unmarshal json summary: %v (raw=%s)", err, stdout.String())
	}
	if summary.Status != "passed" || len(summary.Checks) != 1 || summary.Checks[0].Status != "passed" {
		t.Fatalf("unexpected watch summary: %+v", summary)
	}

	// 2. Fail-fast exits immediately when one check fails while another stays running.
	if err := handlers.Check.Workflows.CreateRequirementSet(aliceCtx, storage.CheckRequirementSetRecord{
		ID:                   "reqset_watch_2",
		SubjectID:            subj.ID,
		EvaluationGeneration: 2,
		EvaluationStatus:     "ok",
	}, []storage.CheckRequirementRecord{
		{
			RequirementSetID: "reqset_watch_2",
			CheckKey:         "app/e2e",
			ProducerMode:     "external",
			Required:         true,
			Applicability:    "applicable",
		},
		{
			RequirementSetID: "reqset_watch_2",
			CheckKey:         "app/lint",
			ProducerMode:     "external",
			Required:         true,
			Applicability:    "applicable",
		},
	}); err != nil {
		t.Fatalf("CreateRequirementSet gen 2: %v", err)
	}
	if _, err := handlers.Check.Workflows.RecordCheckEvidenceAndVerdict(aliceCtx, storage.CheckEvidenceRecord{
		ID:               "cev_e2e_1",
		SubjectID:        subj.ID,
		RequirementSetID: "reqset_watch_2",
		CheckKey:         "app/e2e",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "running",
		ActorSubjectID:   "user_alice",
	}, false); err != nil {
		t.Fatalf("RecordCheckEvidenceAndVerdict e2e: %v", err)
	}
	if _, err := handlers.Check.Workflows.RecordCheckEvidenceAndVerdict(aliceCtx, storage.CheckEvidenceRecord{
		ID:               "cev_lint_1",
		SubjectID:        subj.ID,
		RequirementSetID: "reqset_watch_2",
		CheckKey:         "app/lint",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "running",
		ActorSubjectID:   "user_alice",
	}, false); err != nil {
		t.Fatalf("RecordCheckEvidenceAndVerdict lint: %v", err)
	}

	r2, stdout2, stderr2 := newWatchTestRunner(t, addr, tok)
	done2 := make(chan error, 1)
	go func() {
		done2 <- r2.Run(context.Background(), []string{"workflow", "watch", cs.GetId(), "--fail-fast", "--direct", "--timeout", "10s"})
	}()

	time.Sleep(150 * time.Millisecond)
	if _, err := handlers.Check.Workflows.RecordCheckEvidenceAndVerdict(aliceCtx, storage.CheckEvidenceRecord{
		ID:               "cev_lint_2",
		SubjectID:        subj.ID,
		RequirementSetID: "reqset_watch_2",
		CheckKey:         "app/lint",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "failed",
		Summary:          "lint error",
		ActorSubjectID:   "user_alice",
	}, false); err != nil {
		t.Fatalf("RecordCheckEvidenceAndVerdict lint fail: %v", err)
	}

	err = <-done2
	if err == nil || !strings.Contains(stdout2.String(), "check app/lint: failed") {
		t.Fatalf("expected watch fail-fast failure with app/lint failed, got err=%v stdout=%s stderr=%s", err, stdout2.String(), stderr2.String())
	}
}

func TestWorkflowWatchInboxOnceAndPushEventGrace(t *testing.T) {
	t.Cleanup(cli.SetWatchAppearGraceForTest(2 * time.Second))

	addr, _, handlers, tok, cs, _ := startWatchTestServer(t)
	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")

	// 1. `gs workflow watch --inbox --once --json` blocks until a notification arrives and exits 0.
	r, stdout, stderr := newWatchTestRunner(t, addr, tok)
	done := make(chan error, 1)
	go func() {
		done <- r.Run(context.Background(), []string{"workflow", "watch", "--inbox", "--once", "--direct", "--json", "--timeout", "10s"})
	}()

	time.Sleep(150 * time.Millisecond)
	if _, _, err := handlers.Notification.Notifications.CreateNotification(aliceCtx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetApproved,
		ActorSubjectID:     "user_bob",
		Title:              "bob approved #1",
		ChangesetID:        cs.GetId(),
		DedupeKey:          "inbox-once-1",
	}); err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("gs workflow watch --inbox --once failed: %v stderr=%s", err, stderr.String())
	}
	var notif cli.TestWatchNotificationOutput
	if err := json.Unmarshal(stdout.Bytes(), &notif); err != nil {
		t.Fatalf("unmarshal inbox notification: %v (raw=%s)", err, stdout.String())
	}
	if notif.Kind != storage.NotificationKindChangesetApproved || notif.Title != "bob approved #1" {
		t.Fatalf("unexpected inbox notification output: %+v", notif)
	}

	// 2. `gs workflow watch <id> --event push` waits for delayed push workflow run to appear and succeed.
	r2, stdout2, stderr2 := newWatchTestRunner(t, addr, tok)
	done2 := make(chan error, 1)
	go func() {
		done2 <- r2.Run(context.Background(), []string{"workflow", "watch", cs.GetId(), "--event", "push", "--direct", "--timeout", "10s"})
	}()

	time.Sleep(150 * time.Millisecond)
	const (
		runID = "wrun_watch_push_1"
		invID = "inv_watch_push_1"
	)
	_ = handlers.Workflow.Workflows.PutRevision(aliceCtx, storage.WorkflowRevisionRecord{
		RevisionDigest:   "sha256:rev_watch_push",
		AccountID:        "acme",
		WorkflowID:       "app/deploy",
		CompiledSpecJSON: `{}`,
		AuthorityDigest:  "sha256:auth_watch_push",
	})
	if _, _, err := handlers.Workflow.Workflows.IngestDeduplicatedEvent(aliceCtx, storage.WorkflowEventRecord{
		ID:          "ev_push_1",
		AccountID:   "acme",
		Kind:        "push",
		RootEventID: "ev_push_1",
		TrustLevel:  "trusted",
		ChangesetID: cs.GetId(),
	}, "", "", "", 0); err != nil {
		t.Fatalf("IngestDeduplicatedEvent: %v", err)
	}
	if _, _, err := handlers.Workflow.Workflows.CreateOrGetInvocation(aliceCtx, storage.WorkflowInvocationRecord{
		ID:             invID,
		AccountID:      "acme",
		WorkflowID:     "app/deploy",
		EventID:        "ev_push_1",
		InvocationKey:  runID,
		RevisionDigest: "sha256:rev_watch_push",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation: %v", err)
	}
	if err := handlers.Workflow.Workflows.CreateRootRun(aliceCtx, storage.WorkflowRunRecord{
		ID:              runID,
		AccountID:       "acme",
		WorkflowID:      "app/deploy",
		InvocationID:    invID,
		Folder:          "/acme/app",
		Action:          "bash",
		EventID:         "ev_push_1",
		EventKind:       "push",
		ChangesetID:     cs.GetId(),
		ExecutionTarget: "hosted",
		TrustClass:      "hosted",
		TriggeredBy:     "user_alice",
	}); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}
	if _, _, err := handlers.Workflow.Workflows.StartHostedRun(aliceCtx, runID, "lease_watch_push_1", 0, time.Minute); err != nil {
		t.Fatalf("StartHostedRun: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := handlers.Workflow.Workflows.FinishRunAndPromoteStaged(aliceCtx, runID, 1, "success", "", nil); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged: %v", err)
	}

	if err := <-done2; err != nil {
		t.Fatalf("gs workflow watch --event push failed: %v stderr=%s", err, stderr2.String())
	}
	if !strings.Contains(stdout2.String(), "workflow app/deploy: success") {
		t.Fatalf("expected workflow success line in stdout, got: %s", stdout2.String())
	}
}
