package service

import (
	"context"
	"slices"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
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

	// Verify CreateChangeset and GetChangeset return linked issues with "fixes" ordered before "mentions".
	if len(cs.GetLinkedIssues()) != 2 ||
		cs.GetLinkedIssues()[0].GetNumber() != 1 || cs.GetLinkedIssues()[0].GetRelation() != "fixes" || cs.GetLinkedIssues()[0].GetStatus() != "open" ||
		cs.GetLinkedIssues()[1].GetNumber() != 2 || cs.GetLinkedIssues()[1].GetRelation() != "mentions" || cs.GetLinkedIssues()[1].GetStatus() != "open" {
		t.Fatalf("unexpected linked issues on CreateChangeset: %+v", cs.GetLinkedIssues())
	}
	gotCS, err := handlers.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotCS.GetLinkedIssues()) != 2 ||
		gotCS.GetLinkedIssues()[0].GetTitle() != "Crash on empty input" ||
		gotCS.GetLinkedIssues()[0].GetSlice().GetAccount() != "labs" ||
		gotCS.GetLinkedIssues()[0].GetSlice().GetSlice() != "app" ||
		gotCS.GetLinkedIssues()[1].GetNumber() != 2 {
		t.Fatalf("unexpected linked issues on GetChangeset: %+v", gotCS.GetLinkedIssues())
	}

	// Updating the description re-syncs and returns updated linked issues.
	onlyFix1 := "Fixes #1"
	updatedCS, err := handlers.Changeset.UpdateChangesetInfo(bob, &corev1.UpdateChangesetInfoRequest{
		ChangesetId: cs.Id,
		Description: &onlyFix1,
	})
	if err != nil {
		t.Fatalf("UpdateChangesetInfo: %v", err)
	}
	if len(updatedCS.GetLinkedIssues()) != 1 || updatedCS.GetLinkedIssues()[0].GetNumber() != 1 {
		t.Fatalf("expected only #1 after description update, got %+v", updatedCS.GetLinkedIssues())
	}
	restoreDesc := "Fixes #1\nRelated to #2"
	if _, err := handlers.Changeset.UpdateChangesetInfo(bob, &corev1.UpdateChangesetInfoRequest{
		ChangesetId: cs.Id,
		Description: &restoreDesc,
	}); err != nil {
		t.Fatalf("UpdateChangesetInfo restore: %v", err)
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

	// GetChangeset after submit reflects #1 closed and #2 open.
	afterCS, err := handlers.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterCS.GetLinkedIssues()) != 2 ||
		afterCS.GetLinkedIssues()[0].GetStatus() != "closed" ||
		afterCS.GetLinkedIssues()[1].GetStatus() != "open" {
		t.Fatalf("unexpected linked issues after submit: %+v", afterCS.GetLinkedIssues())
	}
}

func TestListIssuesByAccountAggregatesAndEnforcesAuthz(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	bob := authctx.WithSubjectID(context.Background(), "user_bob")
	anon := context.Background()

	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddPersonalAccount("user_bob", "bob")
	if err := mem.Auth.CreateOrganization(context.Background(), "issorg", []string{"user_alice"}, "user_alice"); err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.CreateOrganization(context.Background(), "otherissorg", []string{"user_alice"}, "user_alice"); err != nil {
		t.Fatal(err)
	}

	pubSlice := mem.PutSlice(&corev1.SliceRef{Account: "issorg", Slice: "web"}, []string{"/issorg/web"}, "public")
	privSlice := mem.PutSlice(&corev1.SliceRef{Account: "issorg", Slice: "secret"}, []string{"/issorg/secret"}, "private")
	sharedSlice := mem.PutSlice(&corev1.SliceRef{Account: "issorg", Slice: "shared"}, []string{"/issorg/shared"}, "private")
	otherSlice := mem.PutSlice(&corev1.SliceRef{Account: "otherissorg", Slice: "app"}, []string{"/otherissorg/app"}, "public")
	if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    sharedSlice.Ref,
		Username: "bob",
		Role:     "reader",
	}); err != nil {
		t.Fatalf("SetSliceMember: %v", err)
	}

	create := func(sref *corev1.SliceRef, title string, labels ...string) *corev1.Issue {
		t.Helper()
		iss, err := handlers.Issue.CreateIssue(alice, &corev1.CreateIssueRequest{
			Slice:  sref,
			Title:  title,
			Labels: labels,
		})
		if err != nil {
			t.Fatalf("CreateIssue(%s): %v", title, err)
		}
		return iss
	}

	issPub := create(pubSlice.Ref, "Web layout bug", "bug")
	issPriv := create(privSlice.Ref, "Secret audit task", "security")
	_ = create(sharedSlice.Ref, "Shared feature request", "enhancement")
	_ = create(otherSlice.Ref, "Other org issue", "bug")

	closed := "closed"
	if _, err := handlers.Issue.UpdateIssue(alice, &corev1.UpdateIssueRequest{
		Id:     issPriv.GetId(),
		Status: &closed,
	}); err != nil {
		t.Fatal(err)
	}

	titles := func(resp *corev1.ListIssuesResponse) []string {
		out := make([]string, len(resp.GetIssues()))
		for i, iss := range resp.GetIssues() {
			out[i] = iss.GetTitle()
		}
		slices.Sort(out)
		return out
	}

	// Missing both slice and account is rejected.
	if _, err := handlers.Issue.ListIssues(alice, &corev1.ListIssuesRequest{}); err == nil {
		t.Fatal("expected error when both slice and account are empty")
	}

	// Member alice sees aggregated open & closed counts across issorg (excluding otherissorg).
	allOpen, err := handlers.Issue.ListIssues(alice, &corev1.ListIssuesRequest{
		Account: "issorg",
		Status:  "open",
	})
	if err != nil {
		t.Fatalf("ListIssues(alice, issorg, open): %v", err)
	}
	if allOpen.GetOpenCount() != 2 || allOpen.GetClosedCount() != 1 {
		t.Fatalf("counts = (open=%d, closed=%d), want (2, 1)", allOpen.GetOpenCount(), allOpen.GetClosedCount())
	}
	if got := titles(allOpen); !slices.Equal(got, []string{"Shared feature request", "Web layout bug"}) {
		t.Fatalf("alice open = %v", got)
	}

	allIssues, err := handlers.Issue.ListIssues(alice, &corev1.ListIssuesRequest{
		Account: "issorg",
		Status:  "all",
	})
	if err != nil {
		t.Fatalf("ListIssues(alice, issorg, all): %v", err)
	}
	wantAll := []string{"Secret audit task", "Shared feature request", "Web layout bug"}
	if got := titles(allIssues); !slices.Equal(got, wantAll) {
		t.Fatalf("alice all = %v, want %v", got, wantAll)
	}

	// Label filter works across slices.
	bugOnly, err := handlers.Issue.ListIssues(alice, &corev1.ListIssuesRequest{
		Account: "issorg",
		Status:  "all",
		Label:   "bug",
	})
	if err != nil {
		t.Fatalf("ListIssues(label=bug): %v", err)
	}
	if got := titles(bugOnly); !slices.Equal(got, []string{"Web layout bug"}) {
		t.Fatalf("label=bug = %v", got)
	}

	// Anonymous caller sees ONLY public slice issues in issorg.
	anonResp, err := handlers.Issue.ListIssues(anon, &corev1.ListIssuesRequest{
		Account: "issorg",
		Status:  "all",
	})
	if err != nil {
		t.Fatalf("ListIssues(anon, issorg): %v", err)
	}
	if got := titles(anonResp); !slices.Equal(got, []string{"Web layout bug"}) {
		t.Fatalf("anon = %v, want [Web layout bug]", got)
	}

	// Non-member bob sees public + shared slice issues, never private unshared secret slice.
	bobResp, err := handlers.Issue.ListIssues(bob, &corev1.ListIssuesRequest{
		Account: "issorg",
		Status:  "all",
	})
	if err != nil {
		t.Fatalf("ListIssues(bob, issorg): %v", err)
	}
	if got := titles(bobResp); !slices.Equal(got, []string{"Shared feature request", "Web layout bug"}) {
		t.Fatalf("bob = %v", got)
	}

	// Slice-scoped API key restricts account-level ListIssues to only allowed slices.
	scopedCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:     "user_alice",
		KeyID:         "key_scoped",
		HasSliceScope: true,
		SliceIDs:      []string{pubSlice.Id},
	})
	scopedResp, err := handlers.Issue.ListIssues(scopedCtx, &corev1.ListIssuesRequest{
		Account: "issorg",
		Status:  "all",
	})
	if err != nil {
		t.Fatalf("ListIssues(scoped): %v", err)
	}
	if len(scopedResp.GetIssues()) != 1 || scopedResp.GetIssues()[0].GetId() != issPub.GetId() {
		t.Fatalf("scoped = %v, want only %s", titles(scopedResp), issPub.GetId())
	}
}
