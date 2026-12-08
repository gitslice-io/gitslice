package service

import (
	"context"
	"slices"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
)

func TestListChangesetsFiltersAndPages(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	slice := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(slice, []string{"/acme/payment"}, "private")
	mem.AddPersonalAccount("user_alice", "alice")
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, title := range []string{"Alpha fix", "Beta feature", "Gamma"} {
		cs, _ := createStandaloneChangesetWithPatchset(t, ctx, handlers, ref.CommitId, title, "/acme/payment/"+title+".go", "package payment\n")
		ids[title] = cs.Id
	}
	if _, err := handlers.Changeset.AbandonChangeset(ctx, &corev1.AbandonChangesetRequest{ChangesetId: ids["Gamma"]}); err != nil {
		t.Fatal(err)
	}
	list := func(req *corev1.ListChangesetsRequest) ([]string, string) {
		t.Helper()
		req.AuthoringSlice = slice
		listed, err := handlers.Changeset.ListChangesets(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, cs := range listed.Changesets {
			out = append(out, cs.Title)
		}
		return out, listed.NextPageToken
	}

	if got, next := list(&corev1.ListChangesetsRequest{}); len(got) != 3 || next != "" {
		t.Fatalf("all = %v, next %q", got, next)
	}

	// Status and statuses together; blank names are ignored.
	if got, _ := list(&corev1.ListChangesetsRequest{Status: "abandoned"}); !slices.Equal(got, []string{"Gamma"}) {
		t.Fatalf("status = %v", got)
	}
	if got, _ := list(&corev1.ListChangesetsRequest{Statuses: []string{"abandoned", " ", ""}}); !slices.Equal(got, []string{"Gamma"}) {
		t.Fatalf("statuses = %v", got)
	}
	if got, _ := list(&corev1.ListChangesetsRequest{Status: "abandoned", Statuses: []string{"draft"}}); len(got) != 3 {
		t.Fatalf("status plus statuses = %v", got)
	}

	if got, _ := list(&corev1.ListChangesetsRequest{Query: "BETA"}); !slices.Equal(got, []string{"Beta feature"}) {
		t.Fatalf("query = %v", got)
	}

	// An author by username: the one who wrote them, and a name nobody has.
	if got, _ := list(&corev1.ListChangesetsRequest{Author: "alice"}); len(got) != 3 {
		t.Fatalf("author alice = %v", got)
	}
	if got, _ := list(&corev1.ListChangesetsRequest{Author: "nobody"}); len(got) != 0 {
		t.Fatalf("author nobody = %v, want none", got)
	}

	// Pages continue where the last ended.
	first, token := list(&corev1.ListChangesetsRequest{Limit: 2})
	if len(first) != 2 || token == "" {
		t.Fatalf("first page = %v, token %q", first, token)
	}
	second, last := list(&corev1.ListChangesetsRequest{Limit: 2, PageToken: token})
	if len(second) != 1 || last != "" || slices.Contains(first, second[0]) {
		t.Fatalf("second page = %v, token %q", second, last)
	}
}

func TestListChangesetsSummaryPopulatesReadinessAndTimestamps(t *testing.T) {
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
	if _, err := handlers.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{
		Account: "labs", Accept: true,
	}); err != nil {
		t.Fatal(err)
	}

	seedPathInMemoryRepo(t, mem, "commit_base", "/labs/app/main.go", "package main\n")
	seedPathInMemoryRepo(t, mem, "commit_base", "/labs/app/.gitslice/automations.yaml", `version: 1
automations:
  test:
    required: true
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: "true"
  lint:
    required: true
    on: [changeset.created, changeset.updated]
    action:
      bash:
        run: "true"
`)
	sliceRef := &corev1.SliceRef{Account: "labs", Slice: "app"}
	if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:               sliceRef,
		IncludedPaths:     []string{"/labs/app"},
		Visibility:        "private",
		RequiredApprovals: 1,
	}); err != nil {
		t.Fatal(err)
	}

	createCS := func(title, bodyText string) (*corev1.Changeset, *corev1.Patchset) {
		t.Helper()
		cs, err := handlers.Changeset.CreateChangeset(bob, &corev1.CreateChangesetRequest{
			AuthoringSlice: sliceRef,
			Title:          title,
			BaseCommitId:   "commit_base",
		})
		if err != nil {
			t.Fatal(err)
		}
		body := []byte(bodyText)
		if _, err := handlers.Blob.UploadBlob(bob, &corev1.UploadBlobRequest{
			Slice: sliceRef,
			Data:  body,
		}); err != nil {
			t.Fatal(err)
		}
		ps, err := handlers.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
			ChangesetId:  cs.Id,
			BaseCommitId: "commit_base",
			FileEdits: []*corev1.FileEdit{{
				Op:          "upsert",
				Path:        "/labs/app/main.go",
				BlobId:      objectid.BlobID(body),
				ContentHash: objectid.RawContentHash(body),
				Mode:        0o100644,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return cs, ps
	}

	csReady, psReady := createCS("Ready change", "package main\n// ready\n")
	csFailing, psFailing := createCS("Failing change", "package main\n// failing\n")

	// Approve csReady and mark both checks passing (one self-reported).
	if _, err := handlers.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{ChangesetId: csReady.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: csReady.Id,
		PatchsetID:  psReady.Id,
		CheckName:   "app/test",
		Provenance:  "self",
		Status:      "passed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: csReady.Id,
		PatchsetID:  psReady.Id,
		CheckName:   "app/lint",
		Provenance:  "ci",
		Status:      "passed",
	}); err != nil {
		t.Fatal(err)
	}

	// Mark csFailing with one failed required check and one running check, unapproved.
	if _, err := mem.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: csFailing.Id,
		PatchsetID:  psFailing.Id,
		CheckName:   "app/test",
		Provenance:  "ci",
		Status:      "failed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: csFailing.Id,
		PatchsetID:  psFailing.Id,
		CheckName:   "app/lint",
		Provenance:  "ci",
		Status:      "running",
	}); err != nil {
		t.Fatal(err)
	}

	listed, err := handlers.Changeset.ListChangesets(alice, &corev1.ListChangesetsRequest{
		AuthoringSlice: sliceRef,
		Summary:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*corev1.Changeset{}
	for _, cs := range listed.Changesets {
		byID[cs.Id] = cs
	}

	ready := byID[csReady.Id]
	if ready == nil {
		t.Fatalf("missing ready changeset in summary list")
	}
	if ready.GetCreatedAt() == "" || ready.GetUpdatedAt() == "" {
		t.Fatalf("expected created_at and updated_at on summary changeset, got created=%q updated=%q", ready.GetCreatedAt(), ready.GetUpdatedAt())
	}
	if !ready.GetApprovalStatus().GetSatisfied() {
		t.Fatalf("expected approval_status.satisfied=true on ready changeset, got %+v", ready.GetApprovalStatus())
	}
	if len(ready.GetApprovals()) != 1 || ready.GetApprovals()[0].GetUsername() != "alice" {
		t.Fatalf("expected resolved alice approval on summary changeset, got %+v", ready.GetApprovals())
	}
	csSum := ready.GetCheckSummary()
	if csSum == nil || csSum.GetTotal() != 2 || csSum.GetPassed() != 2 || csSum.GetRequiredTotal() != 2 || csSum.GetRequiredPassed() != 2 || !csSum.GetHasSelfReported() {
		t.Fatalf("unexpected ready check_summary: %+v", csSum)
	}

	failing := byID[csFailing.Id]
	if failing == nil {
		t.Fatalf("missing failing changeset in summary list")
	}
	if failing.GetApprovalStatus() == nil || failing.GetApprovalStatus().GetSatisfied() {
		t.Fatalf("expected unsatisfied approval_status on failing changeset, got %+v", failing.GetApprovalStatus())
	}
	failSum := failing.GetCheckSummary()
	if failSum == nil || failSum.GetTotal() != 2 || failSum.GetFailed() != 1 || failSum.GetRunning() != 1 || failSum.GetRequiredFailed() != 1 || failSum.GetHasSelfReported() {
		t.Fatalf("unexpected failing check_summary: %+v", failSum)
	}
}
