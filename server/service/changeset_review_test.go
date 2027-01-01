package service

import (
	"testing"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestChangesetReviewThreadsAndVerdicts(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := asUser(t, handlers, "user_alice", "alice")
	bob := asUser(t, handlers, "user_bob", "bobby")
	carol := asUser(t, handlers, "user_carol", "carol")

	if _, err := handlers.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "labs"}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"bobby", "carol"} {
		if _, err := handlers.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
			Account: "labs", Username: u, Role: "writer",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := handlers.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{Account: "labs", Accept: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Auth.RespondToInvitation(carol, &corev1.RespondToInvitationRequest{Account: "labs", Accept: true}); err != nil {
		t.Fatal(err)
	}

	seedPathInMemoryRepo(t, mem, "commit_base", "/labs/app/main.go", "package main\nfunc main() {}\n")
	sliceRef := &corev1.SliceRef{Account: "labs", Slice: "app"}
	if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:               sliceRef,
		IncludedPaths:     []string{"/labs/app"},
		Visibility:        "private",
		RequiredApprovals: 1,
	}); err != nil {
		t.Fatal(err)
	}

	cs, err := handlers.Changeset.CreateChangeset(bob, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "app: add handler",
		BaseCommitId:   "commit_base",
	})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("package main\nfunc main() { println(\"hi\") }\n")
	if _, err := handlers.Blob.UploadBlob(bob, &corev1.UploadBlobRequest{Slice: sliceRef, Data: body}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: "commit_base",
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/labs/app/main.go",
			BlobId:      objectid.BlobID(body),
			ContentHash: objectid.RawContentHash(body),
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Create an inline thread with a suggested edit and a general thread.
	inline, err := handlers.Changeset.CreateReviewThread(alice, &corev1.CreateReviewThreadRequest{
		ChangesetId: cs.Id,
		Path:        "/labs/app/main.go",
		Side:        "new",
		StartLine:   2,
		EndLine:     2,
		Body:        "Prefer slog over println",
		Suggestion:  `func main() { slog.Info("hi") }`,
	})
	if err != nil {
		t.Fatalf("CreateReviewThread(inline): %v", err)
	}
	if inline.GetStatus() != "open" || inline.GetCreatedByUsername() != "alice" || len(inline.GetComments()) != 1 {
		t.Fatalf("unexpected inline thread: %+v", inline)
	}
	if inline.GetComments()[0].GetSuggestion() == "" {
		t.Fatalf("expected suggestion to be preserved")
	}

	reply, err := handlers.Changeset.ReplyReviewThread(bob, &corev1.ReplyReviewThreadRequest{
		ChangesetId: cs.Id,
		ThreadId:    inline.Id,
		Body:        "Good catch, updating!",
	})
	if err != nil {
		t.Fatalf("ReplyReviewThread: %v", err)
	}
	if reply.GetAuthorUsername() != "bobby" {
		t.Fatalf("expected reply author username bobby, got %q", reply.GetAuthorUsername())
	}

	// 2. Request changes via SubmitChangesetReview (first approve, then request changes to verify approval revocation).
	if _, err := handlers.Changeset.SubmitChangesetReview(alice, &corev1.SubmitChangesetReviewRequest{
		ChangesetId: cs.Id,
		Verdict:     "approved",
		Body:        "LGTM initially",
	}); err != nil {
		t.Fatalf("SubmitChangesetReview(approved): %v", err)
	}
	gotApproved, err := handlers.Changeset.GetChangeset(bob, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if !gotApproved.GetApprovalStatus().GetSatisfied() || gotApproved.GetChangesRequestedCount() != 0 {
		t.Fatalf("expected satisfied approval & 0 changes_requested, got approval=%+v cr=%d", gotApproved.GetApprovalStatus(), gotApproved.GetChangesRequestedCount())
	}

	if _, err := handlers.Changeset.SubmitChangesetReview(alice, &corev1.SubmitChangesetReviewRequest{
		ChangesetId: cs.Id,
		Verdict:     "changes_requested",
		Body:        "Actually please switch to slog before landing",
	}); err != nil {
		t.Fatalf("SubmitChangesetReview(changes_requested): %v", err)
	}

	// Verify ListChangesets(summary: true) surfaces unresolved_thread_count and changes_requested_count, and approval was revoked.
	listed, err := handlers.Changeset.ListChangesets(bob, &corev1.ListChangesetsRequest{
		AuthoringSlice: sliceRef,
		Summary:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Changesets) != 1 {
		t.Fatalf("expected 1 changeset, got %d", len(listed.Changesets))
	}
	summary := listed.Changesets[0]
	if summary.GetUnresolvedThreadCount() != 1 || summary.GetChangesRequestedCount() != 1 ||
		summary.GetReviewThreadCount() != 1 || summary.GetReviewCount() != 2 {
		t.Fatalf("expected unresolved=1 cr=1 threads=1 reviews=2, got unresolved=%d cr=%d threads=%d reviews=%d",
			summary.GetUnresolvedThreadCount(), summary.GetChangesRequestedCount(),
			summary.GetReviewThreadCount(), summary.GetReviewCount())
	}
	if summary.GetApprovalStatus().GetSatisfied() {
		t.Fatalf("expected approval to be revoked after changes_requested")
	}

	// 3. Resolve the thread, add a commented review, and approve again.
	resolved, err := handlers.Changeset.SetReviewThreadStatus(bob, &corev1.SetReviewThreadStatusRequest{
		ChangesetId: cs.Id,
		ThreadId:    inline.Id,
		Status:      "resolved",
	})
	if err != nil {
		t.Fatalf("SetReviewThreadStatus(resolved): %v", err)
	}
	if resolved.GetStatus() != "resolved" || resolved.GetResolvedByUsername() != "bobby" {
		t.Fatalf("unexpected resolved thread: %+v", resolved)
	}

	if _, err := handlers.Changeset.SubmitChangesetReview(carol, &corev1.SubmitChangesetReviewRequest{
		ChangesetId: cs.Id,
		Verdict:     "commented",
		Body:        "Checked the formatting too",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := handlers.Changeset.SubmitChangesetReview(alice, &corev1.SubmitChangesetReviewRequest{
		ChangesetId: cs.Id,
		Verdict:     "approved",
		Body:        "Looks great now",
	}); err != nil {
		t.Fatal(err)
	}

	after, err := handlers.Changeset.GetChangeset(bob, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if after.GetUnresolvedThreadCount() != 0 || after.GetChangesRequestedCount() != 0 ||
		after.GetReviewThreadCount() != 1 || after.GetReviewCount() != 4 ||
		!after.GetApprovalStatus().GetSatisfied() {
		t.Fatalf("expected unresolved=0 cr=0 threads=1 reviews=4 approved=true, got unresolved=%d cr=%d threads=%d reviews=%d approval=%+v",
			after.GetUnresolvedThreadCount(), after.GetChangesRequestedCount(),
			after.GetReviewThreadCount(), after.GetReviewCount(), after.GetApprovalStatus())
	}

	reviews, err := handlers.Changeset.ListChangesetReviews(carol, &corev1.ListChangesetReviewsRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if len(reviews.GetReviews()) != 4 || reviews.GetReviews()[1].GetVerdict() != "changes_requested" {
		t.Fatalf("unexpected reviews history: %+v", reviews.GetReviews())
	}

	// Invalid verdict returns InvalidArgument.
	if _, err := handlers.Changeset.SubmitChangesetReview(alice, &corev1.SubmitChangesetReviewRequest{
		ChangesetId: cs.Id,
		Verdict:     "bogus",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for bogus verdict, got %v", err)
	}
}
