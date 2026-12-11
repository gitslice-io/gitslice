package service

import (
	"context"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseIssueRefs(t *testing.T) {
	refs := ParseIssueRefs("Fix crash (#2)", "This change fixes #1, also see #2 and resolves #3.")
	if len(refs) != 3 {
		t.Fatalf("expected 3 refs, got %+v", refs)
	}
	want := map[int64]string{1: "fixes", 2: "mentions", 3: "fixes"}
	for _, r := range refs {
		if want[r.Number] != r.Relation {
			t.Fatalf("ref #%d = %q, want %q", r.Number, r.Relation, want[r.Number])
		}
	}
}

func TestIssueLifecycleAndAutoCloseOnSubmit(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := asUser(t, handlers, "user_alice", "alice")
	bob := asUser(t, handlers, "user_bob", "bobby")

	if _, err := handlers.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "labs"}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
		Account: "labs", Username: "bobby", Role: "writer",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{Account: "labs", Accept: true}); err != nil {
		t.Fatal(err)
	}

	seedPathInMemoryRepo(t, mem, "commit_base", "/labs/app/main.go", "package main\n")
	sliceRef := &corev1.SliceRef{Account: "labs", Slice: "app"}
	if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/labs/app"},
		Visibility:    "private",
	}); err != nil {
		t.Fatal(err)
	}

	iss1, err := handlers.Issue.CreateIssue(alice, &corev1.CreateIssueRequest{
		Slice:     sliceRef,
		Title:     "Crash on empty input",
		Body:      "Steps to repro...",
		Labels:    []string{"bug", "p1"},
		Assignees: []string{"bobby"},
	})
	if err != nil {
		t.Fatalf("CreateIssue #1: %v", err)
	}
	if iss1.GetNumber() != 1 || iss1.GetAuthorUsername() != "alice" || len(iss1.GetAssignees()) != 1 || iss1.GetAssignees()[0] != "bobby" {
		t.Fatalf("unexpected issue #1: %+v", iss1)
	}

	iss2, err := handlers.Issue.CreateIssue(bob, &corev1.CreateIssueRequest{
		Slice:  sliceRef,
		Title:  "Add telemetry",
		Labels: []string{"enhancement"},
	})
	if err != nil {
		t.Fatalf("CreateIssue #2: %v", err)
	}
	if iss2.GetNumber() != 2 {
		t.Fatalf("expected issue #2, got %d", iss2.GetNumber())
	}

	if _, err := handlers.Issue.CreateIssueComment(bob, &corev1.CreateIssueCommentRequest{
		Slice:  sliceRef,
		Number: 1,
		Body:   "Working on a fix now!",
	}); err != nil {
		t.Fatalf("CreateIssueComment: %v", err)
	}

	listed, err := handlers.Issue.ListIssues(alice, &corev1.ListIssuesRequest{
		Slice:  sliceRef,
		Status: "open",
		Label:  "bug",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetIssues()) != 1 || listed.GetOpenCount() != 2 || listed.GetIssues()[0].GetCommentCount() != 1 {
		t.Fatalf("unexpected ListIssues result: %+v", listed)
	}

	// Author filter: @me returns only the caller's issues.
	mineAlice, err := handlers.Issue.ListIssues(alice, &corev1.ListIssuesRequest{
		Slice:  sliceRef,
		Status: "all",
		Author: "@me",
	})
	if err != nil {
		t.Fatalf("ListIssues(@me alice): %v", err)
	}
	if len(mineAlice.GetIssues()) != 1 || mineAlice.GetIssues()[0].GetNumber() != 1 {
		t.Fatalf("expected only #1 for alice @me, got %+v", mineAlice.GetIssues())
	}

	byBob, err := handlers.Issue.ListIssues(alice, &corev1.ListIssuesRequest{
		Slice:  sliceRef,
		Status: "all",
		Author: "bobby",
	})
	if err != nil {
		t.Fatalf("ListIssues(author=bobby): %v", err)
	}
	if len(byBob.GetIssues()) != 1 || byBob.GetIssues()[0].GetNumber() != 2 {
		t.Fatalf("expected only #2 for author=bobby, got %+v", byBob.GetIssues())
	}

	unknownAuthor, err := handlers.Issue.ListIssues(alice, &corev1.ListIssuesRequest{
		Slice:  sliceRef,
		Status: "all",
		Author: "nobody",
	})
	if err != nil {
		t.Fatalf("ListIssues(author=nobody): %v", err)
	}
	if len(unknownAuthor.GetIssues()) != 0 {
		t.Fatalf("expected 0 issues for unknown author, got %+v", unknownAuthor.GetIssues())
	}

	if _, err := handlers.Issue.ListIssues(context.Background(), &corev1.ListIssuesRequest{
		Slice:  sliceRef,
		Author: "@me",
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated for anonymous @me, got %v", err)
	}

	// Create a changeset that Fixes #1 and mentions #2.
	cs, err := handlers.Changeset.CreateChangeset(bob, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "app: guard empty input",
		Description:    "Fixes #1\nRelated to #2",
		BaseCommitId:   "commit_base",
	})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("package main\n// guarded\n")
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

	// Verify #1 shows the linked draft changeset.
	got1, err := handlers.Issue.GetIssue(alice, &corev1.GetIssueRequest{Slice: sliceRef, Number: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(got1.GetLinkedChangesets()) != 1 || got1.GetLinkedChangesets()[0].GetRelation() != "fixes" {
		t.Fatalf("expected linked fixes changeset on #1, got %+v", got1.GetLinkedChangesets())
	}

	// Submit the changeset -> #1 should auto-close, #2 should remain open.
	if _, err := handlers.Changeset.SubmitChangeset(bob, &corev1.SubmitChangesetRequest{ChangesetId: cs.Id}); err != nil {
		t.Fatalf("SubmitChangeset: %v", err)
	}

	after1, err := handlers.Issue.GetIssue(alice, &corev1.GetIssueRequest{Slice: sliceRef, Number: 1})
	if err != nil {
		t.Fatal(err)
	}
	if after1.GetStatus() != "closed" || after1.GetClosedByChangesetId() != cs.Id || after1.GetClosedByUsername() != "bobby" {
		t.Fatalf("expected #1 to auto-close by %s, got %+v", cs.Id, after1)
	}

	after2, err := handlers.Issue.GetIssue(alice, &corev1.GetIssueRequest{Slice: sliceRef, Number: 2})
	if err != nil {
		t.Fatal(err)
	}
	if after2.GetStatus() != "open" {
		t.Fatalf("expected #2 (mentions only) to stay open, got %q", after2.GetStatus())
	}
}
