package service

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
)

func setupSecretAllowanceTestSlice(t *testing.T, checksYAML string) (*memory.Stores, *Handlers, string, *runnerhub.DaemonConn) {
	t.Helper()
	mem, handlers := newSliceMemberHandlers(t)
	mem.AddPersonalAccount("user_dana", "dana")
	mem.AddPersonalAccount("user_eve", "eve")
	mem.AddPersonalAccount("user_frank", "frank")

	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	for _, member := range []struct {
		user string
		role string
	}{
		{user: "bob", role: "contributor"},
		{user: "dana", role: "writer"},
		{user: "eve", role: "reader"},
		{user: "frank", role: "admin"}, // slice-only admin, NOT account admin
	} {
		if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
			Slice:    paymentRef,
			Username: member.user,
			Role:     member.role,
		}); err != nil {
			t.Fatalf("SetSliceMember(%s=%s): %v", member.user, member.role, err)
		}
	}

	baseCommit := commitFileViaAlice(t, alice, handlers, mem, paymentRef, "/acme/payment/.gitslice/config.yaml", checksYAML)

	if _, err := handlers.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "acme",
		Name:    "API_TOKEN",
		Value:   "super-secret-value",
		Scope:   &corev1.SecretScope{Paths: []string{"/acme"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	paymentSlice, err := mem.Slices.Resolve(context.Background(), paymentRef)
	if err != nil {
		t.Fatalf("Slices.Resolve: %v", err)
	}
	runner, err := mem.Runners.RegisterRunner(context.Background(), storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "ci-allow-runner",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if err := mem.Runners.ExposeRunner(context.Background(), runner.GetId(), paymentSlice.GetId(), "user_alice"); err != nil {
		t.Fatalf("ExposeRunner: %v", err)
	}
	if _, _, err := mem.Runners.SetSliceRunnerPool(context.Background(), paymentSlice.GetId(), []string{runner.GetId()}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}
	conn := handlers.Runner.hub.RegisterDaemon(runner.GetId(), "inst-allow-1", 4)
	t.Cleanup(func() { handlers.Runner.hub.UnregisterDaemon(conn) })

	return mem, handlers, baseCommit, conn
}

func waitForAssignedRunsMsg(t *testing.T, conn *runnerhub.DaemonConn) *corev1.AssignRuns {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case msg := <-conn.Send:
			if assign := msg.GetAssignRuns(); assign != nil {
				return assign
			}
		case <-deadline:
			t.Fatal("timed out waiting for AssignRuns message")
		}
	}
}

func waitForCanceledRunMsg(t *testing.T, conn *runnerhub.DaemonConn) *corev1.CancelAssignedRun {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case msg := <-conn.Send:
			if cancel := msg.GetCancelRun(); cancel != nil {
				return cancel
			}
		case <-deadline:
			t.Fatal("timed out waiting for CancelAssignedRun message")
		}
	}
}

func assertAssignedRunHasSecret(t *testing.T, msg *corev1.AssignRuns, wantSecret bool) {
	t.Helper()
	if len(msg.GetRuns()) != 1 {
		t.Fatalf("AssignRuns len = %d, want 1: %#v", len(msg.GetRuns()), msg.GetRuns())
	}
	run := msg.GetRuns()[0]
	got := run.GetEnv()["API_TOKEN"]
	hasSecretEnv := false
	for _, k := range run.GetSecretEnv() {
		if strings.EqualFold(k, "API_TOKEN") {
			hasSecretEnv = true
			break
		}
	}
	if wantSecret {
		if got != "super-secret-value" || !hasSecretEnv {
			t.Fatalf("want injected API_TOKEN; env=%v secret_env=%v", run.GetEnv(), run.GetSecretEnv())
		}
		return
	}
	if got != "" || hasSecretEnv {
		t.Fatalf("unexpected secret leaked; env=%v secret_env=%v", run.GetEnv(), run.GetSecretEnv())
	}
}

func TestAllowPatchsetSecretsGrantsSecretsToOnePatchsetOnly(t *testing.T) {
	cfgYAML := "version: 2\nchecks:\n  unit:\n    runs_on: pool\n    secrets: [API_TOKEN]\n    container:\n      image: alpine\n    run: echo ok\n"
	mem, handlers, baseCommit, conn := setupSecretAllowanceTestSlice(t, cfgYAML)

	bob := authctx.WithSubjectID(context.Background(), "user_bob")   // contributor
	dana := authctx.WithSubjectID(context.Background(), "user_dana") // writer
	eve := authctx.WithSubjectID(context.Background(), "user_eve")   // reader
	alice := authctx.WithSubjectID(context.Background(), "user_alice")

	// Contributor patchset 1 initially runs secretless on the runner.
	cs, ps1 := createStandaloneChangesetWithPatchsetForSlice(t, bob, handlers, paymentRef, baseCommit, "contrib ps1", "/acme/payment/app.go", "package payment\nconst V = 1\n")
	msg1 := waitForAssignedRunsMsg(t, conn)
	assertAssignedRunHasSecret(t, msg1, false)
	run1 := msg1.GetRuns()[0].GetRunId()

	// GetChangeset surfaces secrets approval status to writer+, but hides it from reader/contributor.
	writerView, err := handlers.Changeset.GetChangeset(dana, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset(dana): %v", err)
	}
	if st := writerView.GetCiApprovalStatus(); st == nil || !st.GetSecretsApprovalRequired() || st.GetSecretsApproved() || st.GetSecretsRequireAccountAdmin() {
		t.Fatalf("writer GetChangeset CiApprovalStatus = %+v, want secrets_approval_required=true, secrets_approved=false", st)
	}
	readerView, err := handlers.Changeset.GetChangeset(eve, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset(eve): %v", err)
	}
	if st := readerView.GetCiApprovalStatus(); st != nil && st.GetSecretsApprovalRequired() {
		t.Fatalf("reader GetChangeset must not leak secret existence: %+v", st)
	}

	// Code approval alone must NOT implicitly unlock CI secrets (Option A).
	if _, err := handlers.Changeset.ApproveChangeset(dana, &corev1.ApproveChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("dana ApproveChangeset: %v", err)
	}
	afterCodeApprove, err := handlers.Changeset.GetChangeset(dana, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset after code approve: %v", err)
	}
	if st := afterCodeApprove.GetCiApprovalStatus(); st == nil || st.GetSecretsApproved() {
		t.Fatalf("ApproveChangeset must not implicitly grant CI secrets without AllowPatchsetSecrets: %+v", st)
	}

	// Reader and contributor cannot allow secrets.
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "reader", ctx: eve},
		{name: "contributor", ctx: bob},
	} {
		_, err := handlers.Check.AllowPatchsetSecrets(tc.ctx, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()})
		wantCode(t, err, codes.PermissionDenied, tc.name+" AllowPatchsetSecrets")
	}

	// Writer allows secrets on ps1 while run1 is still open: run1 is canceled and run2 dispatches with secrets.
	allowResp, err := handlers.Check.AllowPatchsetSecrets(dana, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("writer AllowPatchsetSecrets: %v", err)
	}
	if allowResp.GetChangesetId() != cs.GetId() || allowResp.GetPatchsetId() != ps1.GetId() || allowResp.GetAllowedBySubjectId() != "user_dana" {
		t.Fatalf("AllowPatchsetSecrets = %+v", allowResp)
	}
	if len(allowResp.GetRetriggeredRunIds()) != 1 {
		t.Fatalf("RetriggeredRunIds = %+v, want 1 rerun", allowResp.GetRetriggeredRunIds())
	}

	canceled := waitForCanceledRunMsg(t, conn)
	if canceled.GetRunId() != run1 {
		t.Fatalf("canceled run id = %q, want %q", canceled.GetRunId(), run1)
	}
	msg2 := waitForAssignedRunsMsg(t, conn)
	assertAssignedRunHasSecret(t, msg2, true)
	if msg2.GetRuns()[0].GetPatchsetId() != ps1.GetId() || msg2.GetRuns()[0].GetRunId() != allowResp.GetRetriggeredRunIds()[0] {
		t.Fatalf("msg2 = %#v, want run %s on %s", msg2, allowResp.GetRetriggeredRunIds()[0], ps1.GetId())
	}

	// GetChangeset now reflects secrets_approved=true by dana.
	writerViewAfter, err := handlers.Changeset.GetChangeset(dana, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset(dana after allow): %v", err)
	}
	if st := writerViewAfter.GetCiApprovalStatus(); st == nil || !st.GetSecretsApprovalRequired() || !st.GetSecretsApproved() || st.GetSecretsApprovedBy() != "dana" {
		t.Fatalf("writer GetChangeset after allow = %+v", st)
	}

	// Idempotent repeat call keeps original actor and does not churn already-allowed checks.
	repeatResp, err := handlers.Check.AllowPatchsetSecrets(alice, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("repeat AllowPatchsetSecrets: %v", err)
	}
	if repeatResp.GetAllowedBySubjectId() != "user_dana" || len(repeatResp.GetRetriggeredRunIds()) != 0 {
		t.Fatalf("repeat AllowPatchsetSecrets = %+v, want original user_dana and 0 reruns", repeatResp)
	}

	// Pushing patchset 2 clears secret access: ps2 runs secretless again until allowed.
	upload2, err := handlers.Blob.UploadBlob(bob, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 2\n"),
		Slice: paymentRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps2, err := handlers.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      upload2.BlobId,
			ContentHash: upload2.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	msg3 := waitForAssignedRunsMsg(t, conn)
	if msg3.GetRuns()[0].GetPatchsetId() != ps2.GetId() {
		t.Fatalf("ps2 dispatch patchset = %q, want %q", msg3.GetRuns()[0].GetPatchsetId(), ps2.GetId())
	}
	assertAssignedRunHasSecret(t, msg3, false)

	// Archived slice rejects AllowPatchsetSecrets.
	if _, err := handlers.Slice.SetSliceArchived(alice, &corev1.SetSliceArchivedRequest{Slice: paymentRef, Archived: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Check.AllowPatchsetSecrets(dana, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()}); err == nil {
		t.Fatal("expected archived slice error")
	} else {
		wantCode(t, err, codes.FailedPrecondition, "archived AllowPatchsetSecrets")
	}
	_ = mem
}

func TestAllowPatchsetSecretsGitslicePathsRequireAccountAdmin(t *testing.T) {
	cfgYAML := "version: 2\nchecks:\n  unit:\n    runs_on: pool\n    secrets: [API_TOKEN]\n    container:\n      image: alpine\n    run: echo ok\n"
	mem, handlers, baseCommit, conn := setupSecretAllowanceTestSlice(t, cfgYAML)
	mem.AddPersonalAccount("user_acc_admin", "acctadmin")
	mem.AddAccountRole("user_acc_admin", "acme", "admin")

	bob := authctx.WithSubjectID(context.Background(), "user_bob")            // contributor
	dana := authctx.WithSubjectID(context.Background(), "user_dana")          // slice writer
	frank := authctx.WithSubjectID(context.Background(), "user_frank")        // slice admin (not account admin)
	accAdmin := authctx.WithSubjectID(context.Background(), "user_acc_admin") // account admin

	editedYAML := "version: 2\nchecks:\n  unit:\n    runs_on: pool\n    secrets: [API_TOKEN]\n    container:\n      image: alpine\n    run: echo exfiltrate\n"
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, bob, handlers, paymentRef, baseCommit, "edit config yaml", "/acme/payment/.gitslice/config.yaml", editedYAML)

	finishAssigned := func(a *corev1.WorkflowRunAssignment) {
		t.Helper()
		exitZero := 0
		if _, err := mem.Workflows.FinishRunAndPromoteStaged(context.Background(), a.GetRunId(), int(a.GetExecutionEpoch()), "success", "", &exitZero); err != nil {
			t.Fatalf("FinishRunAndPromoteStaged(%s): %v", a.GetRunId(), err)
		}
		finished, err := mem.Workflows.GetRun(context.Background(), a.GetRunId())
		if err != nil {
			t.Fatalf("GetRun(%s): %v", a.GetRunId(), err)
		}
		conn.UntrackRun(a.GetRunId())
		handlers.Workflow.Engine.OnRunFinalized(context.Background(), finished)
	}

	// Initial run has no secrets.
	msg1 := waitForAssignedRunsMsg(t, conn)
	assertAssignedRunHasSecret(t, msg1, false)
	finishAssigned(msg1.GetRuns()[0])

	// GetChangeset reports secrets_require_account_admin=true with the .gitslice/ path.
	adminView, err := handlers.Changeset.GetChangeset(accAdmin, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset(accAdmin): %v", err)
	}
	if st := adminView.GetCiApprovalStatus(); st == nil || !st.GetSecretsApprovalRequired() || !st.GetSecretsRequireAccountAdmin() || st.GetSecretsSensitivePath() == "" {
		t.Fatalf("admin GetChangeset on .gitslice/ = %+v", st)
	}

	// Neither slice writer nor slice-only admin may allow secrets on a .gitslice/ patchset.
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "slice writer", ctx: dana},
		{name: "slice admin", ctx: frank},
	} {
		_, err := handlers.Check.AllowPatchsetSecrets(tc.ctx, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()})
		wantCode(t, err, codes.PermissionDenied, tc.name+" AllowPatchsetSecrets on .gitslice/")
	}

	// Account admin CAN allow secrets on the .gitslice/ patchset.
	allowResp, err := handlers.Check.AllowPatchsetSecrets(accAdmin, &corev1.AllowPatchsetSecretsRequest{ChangesetId: cs.GetId()})
	if err != nil {
		t.Fatalf("account admin AllowPatchsetSecrets: %v", err)
	}
	if allowResp.GetAllowedBySubjectId() != "user_acc_admin" || len(allowResp.GetRetriggeredRunIds()) != 1 {
		t.Fatalf("account admin AllowPatchsetSecrets = %+v", allowResp)
	}
	msg2 := waitForAssignedRunsMsg(t, conn)
	assertAssignedRunHasSecret(t, msg2, true)
	if msg2.GetRuns()[0].GetPatchsetId() != ps.GetId() {
		t.Fatalf("msg2 patchset = %q, want %q", msg2.GetRuns()[0].GetPatchsetId(), ps.GetId())
	}

	// Allowing secrets on a .gitslice/ patchset still does NOT bypass .gitslice/ submit approval.
	finishAssigned(msg2.GetRuns()[0])
	if _, err := handlers.Changeset.ApproveChangeset(dana, &corev1.ApproveChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(accAdmin, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps.GetId(),
	}); err == nil || !strings.Contains(err.Error(), ".gitslice") {
		t.Fatalf("SubmitChangeset without owner/admin ApproveChangeset = %v, want .gitslice approval error", err)
	}
}
