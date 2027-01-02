package service

import (
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func seedFilesInMemoryRepo(t *testing.T, mem interface {
	PutObject(key string, data []byte)
	PutCommitWithFiles(commitID string, files []storage.FileEntry, changedPaths []string)
}, commitID string, files map[string]string) {
	t.Helper()
	entries := make([]storage.FileEntry, 0, len(files))
	paths := make([]string, 0, len(files))
	for p, content := range files {
		data := []byte(content)
		hash := objectid.RawContentHash(data)
		mem.PutObject(objectstore.BlobKey(hash), data)
		entries = append(entries, storage.FileEntry{
			Path:        p,
			BlobID:      objectid.BlobID(data),
			ContentHash: hash,
			Mode:        0o100644,
			Size:        int64(len(data)),
		})
		paths = append(paths, p)
	}
	mem.PutCommitWithFiles(commitID, entries, paths)
}

func TestMultiAgentReviewLoopAndAgentApprovalGates(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	owner := asUser(t, handlers, "user_owner", "owner")

	if _, err := handlers.Auth.CreateOrganization(owner, &corev1.CreateOrganizationRequest{Slug: "labs"}); err != nil {
		t.Fatal(err)
	}

	// Enroll two agents owned by the same controller:
	// 1) neon-builder (google / neon-2.5-pro)
	// 2) gpt-reviewer (openai / gpt-5.4)
	neonEnroll, err := handlers.Auth.EnrollAgent(owner, &corev1.EnrollAgentRequest{
		Account:      "labs",
		Name:         "neon-builder",
		Role:         "writer",
		DefaultModel: "neon-2.5-pro",
	})
	if err != nil {
		t.Fatalf("EnrollAgent(neon): %v", err)
	}
	if neonEnroll.GetDefaultModelFamily() != "google" {
		t.Fatalf("expected google family for neon-2.5-pro, got %q", neonEnroll.GetDefaultModelFamily())
	}

	gptEnroll, err := handlers.Auth.EnrollAgent(owner, &corev1.EnrollAgentRequest{
		Account:      "labs",
		Name:         "gpt-reviewer",
		Role:         "writer",
		DefaultModel: "gpt-5.4",
	})
	if err != nil {
		t.Fatalf("EnrollAgent(gpt): %v", err)
	}
	if gptEnroll.GetDefaultModelFamily() != "openai" {
		t.Fatalf("expected openai family for gpt-5.4, got %q", gptEnroll.GetDefaultModelFamily())
	}

	geminiEnroll, err := handlers.Auth.EnrollAgent(owner, &corev1.EnrollAgentRequest{
		Account:      "labs",
		Name:         "gemini-reviewer",
		Role:         "writer",
		DefaultModel: "gemini-2.5-pro",
	})
	if err != nil {
		t.Fatalf("EnrollAgent(gemini): %v", err)
	}

	neonCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:           neonEnroll.GetAgentSubjectId(),
		AttestedModel:       "neon-2.5-pro",
		AttestedModelFamily: "google",
	})
	gptCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:           gptEnroll.GetAgentSubjectId(),
		AttestedModel:       "gpt-5.4",
		AttestedModelFamily: "openai",
	})
	geminiCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:           geminiEnroll.GetAgentSubjectId(),
		AttestedModel:       "gemini-2.5-pro",
		AttestedModelFamily: "google",
	})

	// Seed repo with .gitslice/config.yaml enforcing different_family agent approval,
	// require_resolved_p0_p1, and block_on_changes_requested.
	cfgYAML := `version: 2
owners:
  agent_approval:
    require: 1
    model_policy: different_family
  require_resolved_p0_p1: true
  block_on_changes_requested: true
`
	seedFilesInMemoryRepo(t, mem, "commit_base", map[string]string{
		"/labs/app/.gitslice/config.yaml": cfgYAML,
		"/labs/app/main.go":               "package main\nfunc main() {}\n",
	})

	sliceRef := &corev1.SliceRef{Account: "labs", Slice: "app"}
	if _, err := handlers.Slice.CreateSlice(owner, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/labs/app"},
		Visibility:    "private",
	}); err != nil {
		t.Fatal(err)
	}

	// Neon creates changeset v1.
	cs, err := handlers.Changeset.CreateChangeset(neonCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "feat: multi-agent workflow",
		BaseCommitId:   "commit_base",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	v1Body := []byte("package main\nfunc main() { panic(\"todo\") }\n")
	if _, err := handlers.Blob.UploadBlob(neonCtx, &corev1.UploadBlobRequest{Slice: sliceRef, Data: v1Body}); err != nil {
		t.Fatal(err)
	}
	ps1, err := handlers.Changeset.UpdateChangeset(neonCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: "commit_base",
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/labs/app/main.go",
			BlobId:      objectid.BlobID(v1Body),
			ContentHash: objectid.RawContentHash(v1Body),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset v1: %v", err)
	}

	// Start a review loop (max 3 rounds, p1 gate).
	loop, err := handlers.Changeset.StartReviewLoop(owner, &corev1.StartReviewLoopRequest{
		ChangesetId:  cs.Id,
		MaxRounds:    3,
		SeverityGate: "p1",
	})
	if err != nil {
		t.Fatalf("StartReviewLoop: %v", err)
	}
	if loop.GetStatus() != "active" || loop.GetMaxRounds() != 3 || loop.GetRound() != 0 {
		t.Fatalf("unexpected started loop: %+v", loop)
	}

	// Same-family Gemini approval must NOT satisfy different_family gate!
	if _, err := handlers.Changeset.SubmitChangesetReview(geminiCtx, &corev1.SubmitChangesetReviewRequest{
		ChangesetId: cs.Id,
		Verdict:     "approved",
		Body:        "Looks fine to gemini",
	}); err != nil {
		t.Fatalf("gemini approve: %v", err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(owner, &corev1.SubmitChangesetRequest{ChangesetId: cs.Id}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition when only same-family agent approved, got %v", err)
	}

	// GPT reviewer opens a P1 thread with a repro_patch and requests changes.
	reproPatch := "--- a/main.go\n+++ b/main.go\n@@ -2 +2 @@\n-func main() { panic(\"todo\") }\n+func main() {}\n"
	thread, err := handlers.Changeset.CreateReviewThread(gptCtx, &corev1.CreateReviewThreadRequest{
		ChangesetId: cs.Id,
		Path:        "/labs/app/main.go",
		Side:        "new",
		StartLine:   2,
		EndLine:     2,
		Body:        "Avoid panic in main",
		Severity:    "p1",
		ReproPatch:  reproPatch,
	})
	if err != nil {
		t.Fatalf("CreateReviewThread(p1): %v", err)
	}
	if thread.GetSeverity() != "p1" || thread.GetReproPatch() != reproPatch {
		t.Fatalf("unexpected thread metadata: severity=%q repro=%q", thread.GetSeverity(), thread.GetReproPatch())
	}
	if _, err := handlers.Changeset.SubmitChangesetReview(gptCtx, &corev1.SubmitChangesetReviewRequest{
		ChangesetId: cs.Id,
		Verdict:     "changes_requested",
		Body:        "Please fix the P1 panic.",
	}); err != nil {
		t.Fatalf("SubmitChangesetReview(changes_requested): %v", err)
	}

	// Routine agent comments and changes_requested should NOT spam owner under default escalations_only!
	notifsBefore, err := handlers.Notification.ListNotifications(owner, &corev1.ListNotificationsRequest{Limit: 50})
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	for _, n := range notifsBefore.GetNotifications() {
		if n.GetKind() == storage.NotificationKindChangesetCommented ||
			n.GetKind() == storage.NotificationKindChangesetChangesRequested ||
			n.GetKind() == storage.NotificationKindChangesetApproved {
			t.Fatalf("unexpected routine agent notification delivered to owner under default escalations_only: %+v", n)
		}
	}

	// GetChangesetReviewContext should return the open P1 thread and waiting_on="author".
	rctx, err := handlers.Changeset.GetChangesetReviewContext(neonCtx, &corev1.GetChangesetReviewContextRequest{
		ChangesetId: cs.Id,
	})
	if err != nil {
		t.Fatalf("GetChangesetReviewContext: %v", err)
	}
	if rctx.GetWaitingOn() != "author" || len(rctx.GetOpenThreads()) != 1 || rctx.GetOpenThreads()[0].GetSeverity() != "p1" {
		t.Fatalf("unexpected review context: waiting_on=%q open=%+v", rctx.GetWaitingOn(), rctx.GetOpenThreads())
	}
	if rctx.GetReviewLoop().GetRound() != 1 {
		t.Fatalf("expected round=1 after first review cycle, got %d", rctx.GetReviewLoop().GetRound())
	}

	// Neon uploads v2 fixing the panic and marks the P1 thread addressed in v2.
	v2Body := []byte("package main\nfunc main() { println(\"ok\") }\n")
	if _, err := handlers.Blob.UploadBlob(neonCtx, &corev1.UploadBlobRequest{Slice: sliceRef, Data: v2Body}); err != nil {
		t.Fatal(err)
	}
	ps2, err := handlers.Changeset.UpdateChangeset(neonCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: "commit_base",
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/labs/app/main.go",
			BlobId:      objectid.BlobID(v2Body),
			ContentHash: objectid.RawContentHash(v2Body),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset v2: %v", err)
	}
	if ps2.GetId() == ps1.GetId() {
		t.Fatal("expected distinct patchset v2")
	}

	addressedThread, err := handlers.Changeset.SetReviewThreadStatus(neonCtx, &corev1.SetReviewThreadStatusRequest{
		ChangesetId:           cs.Id,
		ThreadId:              thread.Id,
		Status:                "addressed",
		AddressedInPatchsetId: ps2.GetId(),
	})
	if err != nil {
		t.Fatalf("SetReviewThreadStatus(addressed): %v", err)
	}
	if addressedThread.GetStatus() != "addressed" || addressedThread.GetAddressedInPatchsetId() != ps2.GetId() {
		t.Fatalf("unexpected addressed thread: %+v", addressedThread)
	}

	// Submit must still fail because P1 thread is only "addressed" (not resolved) and GPT hasn't approved v2.
	if _, err := handlers.Changeset.SubmitChangeset(owner, &corev1.SubmitChangesetRequest{ChangesetId: cs.Id}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition before P1 resolved and different_family approved, got %v", err)
	}

	// GPT resolves the P1 thread and approves v2 -> loop converges and sends a single escalation notification to owner!
	if _, err := handlers.Changeset.SetReviewThreadStatus(gptCtx, &corev1.SetReviewThreadStatusRequest{
		ChangesetId: cs.Id,
		ThreadId:    thread.Id,
		Status:      "resolved",
	}); err != nil {
		t.Fatalf("SetReviewThreadStatus(resolved): %v", err)
	}
	if _, err := handlers.Changeset.SubmitChangesetReview(gptCtx, &corev1.SubmitChangesetReviewRequest{
		ChangesetId: cs.Id,
		Verdict:     "approved",
		Body:        "Verified fix on v2; LGTM.",
	}); err != nil {
		t.Fatalf("SubmitChangesetReview(approved): %v", err)
	}

	loopAfter, err := handlers.Changeset.GetReviewLoop(owner, &corev1.GetReviewLoopRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatalf("GetReviewLoop: %v", err)
	}
	if loopAfter.GetStatus() != "converged" {
		t.Fatalf("expected loop status converged, got %q (reason=%q)", loopAfter.GetStatus(), loopAfter.GetEscalationReason())
	}

	notifsAfter, err := handlers.Notification.ListNotifications(owner, &corev1.ListNotificationsRequest{Limit: 50})
	if err != nil {
		t.Fatalf("ListNotifications after convergence: %v", err)
	}
	escalationCount := 0
	for _, n := range notifsAfter.GetNotifications() {
		if n.GetKind() == storage.NotificationKindChangesetEscalation {
			escalationCount++
		}
	}
	if escalationCount != 1 {
		t.Fatalf("expected exactly 1 convergence escalation notification for owner, got %d (%+v)", escalationCount, notifsAfter.GetNotifications())
	}

	// Now all three gates (different_family agent approval, resolved P0/P1, no active changes_requested) are satisfied!
	gotCS, err := handlers.Changeset.GetChangeset(owner, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatalf("GetChangeset: %v", err)
	}
	if !gotCS.GetApprovalStatus().GetSatisfied() {
		t.Fatalf("expected approval_status satisfied, got %+v", gotCS.GetApprovalStatus())
	}
	if _, err := handlers.Changeset.SubmitChangeset(owner, &corev1.SubmitChangesetRequest{ChangesetId: cs.Id}); err != nil {
		t.Fatalf("SubmitChangeset after cross-family approval & resolution failed: %v", err)
	}
}

func TestReviewLoopGuardrailsEscalationsAndHumanPause(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	owner := asUser(t, handlers, "user_owner", "owner")
	if _, err := handlers.Auth.CreateOrganization(owner, &corev1.CreateOrganizationRequest{Slug: "labs"}); err != nil {
		t.Fatal(err)
	}
	neonEnroll, err := handlers.Auth.EnrollAgent(owner, &corev1.EnrollAgentRequest{Account: "labs", Name: "neon-agent", Role: "writer", DefaultModel: "neon-2.5-pro"})
	if err != nil {
		t.Fatal(err)
	}
	gptEnroll, err := handlers.Auth.EnrollAgent(owner, &corev1.EnrollAgentRequest{Account: "labs", Name: "gpt-agent", Role: "writer", DefaultModel: "gpt-5.4"})
	if err != nil {
		t.Fatal(err)
	}
	neonCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{SubjectID: neonEnroll.GetAgentSubjectId()})
	gptCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{SubjectID: gptEnroll.GetAgentSubjectId()})

	seedPathInMemoryRepo(t, mem, "commit_base", "/labs/app/a.go", "package app\n")
	sliceRef := &corev1.SliceRef{Account: "labs", Slice: "app"}
	if _, err := handlers.Slice.CreateSlice(owner, &corev1.CreateSliceRequest{Ref: sliceRef, IncludedPaths: []string{"/labs/app"}, Visibility: "private"}); err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(neonCtx, &corev1.CreateChangesetRequest{AuthoringSlice: sliceRef, Title: "loop guardrails", BaseCommitId: "commit_base"})
	if err != nil {
		t.Fatal(err)
	}
	v1 := []byte("package app\n// v1\n")
	if _, err := handlers.Blob.UploadBlob(neonCtx, &corev1.UploadBlobRequest{Slice: sliceRef, Data: v1}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.UpdateChangeset(neonCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: "commit_base",
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/labs/app/a.go",
			BlobId:      objectid.BlobID(v1),
			ContentHash: objectid.RawContentHash(v1),
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Start with max_rounds=1 -> first changes_requested reaches cap and escalates!
	if _, err := handlers.Changeset.StartReviewLoop(owner, &corev1.StartReviewLoopRequest{ChangesetId: cs.Id, MaxRounds: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangesetReview(gptCtx, &corev1.SubmitChangesetReviewRequest{ChangesetId: cs.Id, Verdict: "changes_requested", Body: "round 1"}); err != nil {
		t.Fatal(err)
	}
	loop, err := handlers.Changeset.GetReviewLoop(owner, &corev1.GetReviewLoopRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if loop.GetStatus() != "escalated" || !strings.Contains(loop.GetEscalationReason(), "max_rounds") {
		t.Fatalf("expected escalated/max_rounds, got status=%q reason=%q", loop.GetStatus(), loop.GetEscalationReason())
	}

	// Resume with +3 rounds -> active again.
	resumed, err := handlers.Changeset.ResumeReviewLoop(owner, &corev1.ResumeReviewLoopRequest{ChangesetId: cs.Id, AddRounds: 3})
	if err != nil {
		t.Fatalf("ResumeReviewLoop: %v", err)
	}
	if resumed.GetStatus() != "active" || resumed.GetMaxRounds() != 4 {
		t.Fatalf("expected active with max_rounds=4, got %+v", resumed)
	}

	// Reopening the same thread twice escalates disagreement!
	th, err := handlers.Changeset.CreateReviewThread(gptCtx, &corev1.CreateReviewThreadRequest{
		ChangesetId: cs.Id, Path: "/labs/app/a.go", Side: "new", StartLine: 1, EndLine: 1, Body: "disputed", Severity: "p1",
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := handlers.Changeset.SetReviewThreadStatus(neonCtx, &corev1.SetReviewThreadStatusRequest{ChangesetId: cs.Id, ThreadId: th.Id, Status: "addressed"}); err != nil {
			t.Fatal(err)
		}
		if _, err := handlers.Changeset.SetReviewThreadStatus(gptCtx, &corev1.SetReviewThreadStatusRequest{ChangesetId: cs.Id, ThreadId: th.Id, Status: "open"}); err != nil {
			t.Fatal(err)
		}
	}
	loopDisputed, err := handlers.Changeset.GetReviewLoop(owner, &corev1.GetReviewLoopRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if loopDisputed.GetStatus() != "escalated" || loopDisputed.GetEscalationReason() != "disagreement" {
		t.Fatalf("expected escalated/disagreement on repeated reopen, got status=%q reason=%q", loopDisputed.GetStatus(), loopDisputed.GetEscalationReason())
	}

	// Resume and verify a human comment auto-pauses the loop.
	if _, err := handlers.Changeset.ResumeReviewLoop(owner, &corev1.ResumeReviewLoopRequest{ChangesetId: cs.Id, AddRounds: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.ReplyReviewThread(owner, &corev1.ReplyReviewThreadRequest{ChangesetId: cs.Id, ThreadId: th.Id, Body: "Human stepping in."}); err != nil {
		t.Fatal(err)
	}
	loopPaused, err := handlers.Changeset.GetReviewLoop(owner, &corev1.GetReviewLoopRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if loopPaused.GetStatus() != "paused" {
		t.Fatalf("expected human comment to auto-pause loop, got status=%q", loopPaused.GetStatus())
	}
}
