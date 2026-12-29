package service

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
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
	if got, _ := list(&corev1.ListChangesetsRequest{Status: "all"}); len(got) != 3 {
		t.Fatalf("status all = %v, want all 3 changesets", got)
	}
	if got, _ := list(&corev1.ListChangesetsRequest{Status: "ALL"}); len(got) != 3 {
		t.Fatalf("status ALL = %v, want all 3 changesets", got)
	}
	if got, _ := list(&corev1.ListChangesetsRequest{Statuses: []string{"all"}}); len(got) != 3 {
		t.Fatalf("statuses [all] = %v, want all 3 changesets", got)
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
	seedPathInMemoryRepo(t, mem, "commit_base", "/labs/app/.gitslice/config.yaml", `version: 2
checks:
  test:
    required: true
    container:
      image: alpine
    run: "true"
  lint:
    required: true
    container:
      image: alpine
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

	// Approve csReady and mark both checks passing (one user_attestation / self-reported).
	if _, err := handlers.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{ChangesetId: csReady.Id}); err != nil {
		t.Fatal(err)
	}
	readySubj, err := mem.Workflows.GetValidationSubjectByPatchset(alice, csReady.Id, psReady.Id)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset(ready): %v", err)
	}
	if _, err := mem.Workflows.RecordCheckEvidenceAndVerdict(alice, storage.CheckEvidenceRecord{
		ID:               "cev_ready_test",
		SubjectID:        readySubj.ID,
		RequirementSetID: readySubj.ActiveRequirementSetID,
		CheckKey:         "app/test",
		EvidenceKind:     "user_attestation",
		ReportedStatus:   "passed",
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Workflows.RecordCheckEvidenceAndVerdict(alice, storage.CheckEvidenceRecord{
		ID:               "cev_ready_lint",
		SubjectID:        readySubj.ID,
		RequirementSetID: readySubj.ActiveRequirementSetID,
		CheckKey:         "app/lint",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "passed",
	}, false); err != nil {
		t.Fatal(err)
	}

	// Mark csFailing with one failed required check and one running check, unapproved.
	failSubj, err := mem.Workflows.GetValidationSubjectByPatchset(alice, csFailing.Id, psFailing.Id)
	if err != nil {
		t.Fatalf("GetValidationSubjectByPatchset(failing): %v", err)
	}
	if _, err := mem.Workflows.RecordCheckEvidenceAndVerdict(alice, storage.CheckEvidenceRecord{
		ID:               "cev_fail_test",
		SubjectID:        failSubj.ID,
		RequirementSetID: failSubj.ActiveRequirementSetID,
		CheckKey:         "app/test",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "failed",
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Workflows.RecordCheckEvidenceAndVerdict(alice, storage.CheckEvidenceRecord{
		ID:               "cev_fail_lint",
		SubjectID:        failSubj.ID,
		RequirementSetID: failSubj.ActiveRequirementSetID,
		CheckKey:         "app/lint",
		EvidenceKind:     "external_attestation",
		ReportedStatus:   "running",
	}, false); err != nil {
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

func TestListChangesetsByAccountAggregatesAndEnforcesAuthz(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	bob := authctx.WithSubjectID(context.Background(), "user_bob")
	anon := context.Background()

	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddPersonalAccount("user_bob", "bob")
	if err := mem.Auth.CreateOrganization(context.Background(), "teamorg", []string{"user_alice"}, "user_alice"); err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.CreateOrganization(context.Background(), "otherorg", []string{"user_alice"}, "user_alice"); err != nil {
		t.Fatal(err)
	}

	pubSlice := mem.PutSlice(&corev1.SliceRef{Account: "teamorg", Slice: "web"}, []string{"/teamorg/web"}, "public")
	privSlice := mem.PutSlice(&corev1.SliceRef{Account: "teamorg", Slice: "secret"}, []string{"/teamorg/secret"}, "private")
	sharedSlice := mem.PutSlice(&corev1.SliceRef{Account: "teamorg", Slice: "shared"}, []string{"/teamorg/shared"}, "private")
	otherSlice := mem.PutSlice(&corev1.SliceRef{Account: "otherorg", Slice: "app"}, []string{"/otherorg/app"}, "public")
	if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    sharedSlice.Ref,
		Username: "bob",
		Role:     "reader",
	}); err != nil {
		t.Fatalf("SetSliceMember: %v", err)
	}

	ref, err := handlers.Repository.GetRef(alice, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	createCS := func(ctx context.Context, sref *corev1.SliceRef, title string) *corev1.Changeset {
		t.Helper()
		cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
			AuthoringSlice: sref,
			BaseCommitId:   ref.CommitId,
			Title:          title,
		})
		if err != nil {
			t.Fatalf("CreateChangeset(%s): %v", title, err)
		}
		return cs
	}

	csPub := createCS(alice, pubSlice.Ref, "Public web fix")
	csPriv := createCS(alice, privSlice.Ref, "Private secret refactor")
	csShared := createCS(alice, sharedSlice.Ref, "Shared feature")
	_ = createCS(alice, otherSlice.Ref, "Other org change")
	if _, err := handlers.Changeset.AbandonChangeset(alice, &corev1.AbandonChangesetRequest{ChangesetId: csPriv.Id}); err != nil {
		t.Fatal(err)
	}

	titles := func(resp *corev1.ListChangesetsResponse) []string {
		out := make([]string, len(resp.Changesets))
		for i, cs := range resp.Changesets {
			out[i] = cs.Title
		}
		slices.Sort(out)
		return out
	}

	// Missing both authoring_slice and account is rejected.
	if _, err := handlers.Changeset.ListChangesets(alice, &corev1.ListChangesetsRequest{}); err == nil {
		t.Fatal("expected error when both authoring_slice and account are empty")
	}

	// Account member (alice) sees all slices in teamorg (and NOT otherorg).
	allTeam, err := handlers.Changeset.ListChangesets(alice, &corev1.ListChangesetsRequest{
		Account: "teamorg",
		Summary: true,
	})
	if err != nil {
		t.Fatalf("ListChangesets(alice, teamorg): %v", err)
	}
	wantAll := []string{"Private secret refactor", "Public web fix", "Shared feature"}
	if got := titles(allTeam); !slices.Equal(got, wantAll) {
		t.Fatalf("alice teamorg = %v, want %v", got, wantAll)
	}

	// Status + query + pagination work across slices in the account.
	openTeam, err := handlers.Changeset.ListChangesets(alice, &corev1.ListChangesetsRequest{
		Account:  "teamorg",
		Statuses: []string{"draft"},
		Summary:  true,
	})
	if err != nil {
		t.Fatalf("ListChangesets(open): %v", err)
	}
	wantOpen := []string{"Public web fix", "Shared feature"}
	if got := titles(openTeam); !slices.Equal(got, wantOpen) {
		t.Fatalf("alice open teamorg = %v, want %v", got, wantOpen)
	}

	page1, err := handlers.Changeset.ListChangesets(alice, &corev1.ListChangesetsRequest{
		Account: "teamorg",
		Limit:   2,
		Summary: true,
	})
	if err != nil || len(page1.Changesets) != 2 || page1.NextPageToken == "" {
		t.Fatalf("page1 = (%d, %q, %v)", len(page1.Changesets), page1.NextPageToken, err)
	}
	page2, err := handlers.Changeset.ListChangesets(alice, &corev1.ListChangesetsRequest{
		Account:   "teamorg",
		Limit:     2,
		PageToken: page1.NextPageToken,
		Summary:   true,
	})
	if err != nil || len(page2.Changesets) != 1 || page2.NextPageToken != "" {
		t.Fatalf("page2 = (%d, %q, %v)", len(page2.Changesets), page2.NextPageToken, err)
	}

	// Anonymous caller sees ONLY public slices in teamorg.
	anonResp, err := handlers.Changeset.ListChangesets(anon, &corev1.ListChangesetsRequest{
		Account: "teamorg",
		Summary: true,
	})
	if err != nil {
		t.Fatalf("ListChangesets(anon, teamorg): %v", err)
	}
	if got := titles(anonResp); !slices.Equal(got, []string{"Public web fix"}) {
		t.Fatalf("anon teamorg = %v, want [Public web fix]", got)
	}

	// Non-member bob sees public + explicitly shared slices, NOT private secret slice.
	bobResp, err := handlers.Changeset.ListChangesets(bob, &corev1.ListChangesetsRequest{
		Account: "teamorg",
		Summary: true,
	})
	if err != nil {
		t.Fatalf("ListChangesets(bob, teamorg): %v", err)
	}
	if got := titles(bobResp); !slices.Equal(got, []string{"Public web fix", "Shared feature"}) {
		t.Fatalf("bob teamorg = %v, want [Public web fix Shared feature]", got)
	}

	// Slice-scoped API key for alice restricted to pubSlice sees only pubSlice.
	scopedCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:     "user_alice",
		KeyID:         "key_scoped",
		HasSliceScope: true,
		SliceIDs:      []string{pubSlice.Id},
	})
	scopedResp, err := handlers.Changeset.ListChangesets(scopedCtx, &corev1.ListChangesetsRequest{
		Account: "teamorg",
		Summary: true,
	})
	if err != nil {
		t.Fatalf("ListChangesets(scoped, teamorg): %v", err)
	}
	if len(scopedResp.Changesets) != 1 || scopedResp.Changesets[0].Id != csPub.Id {
		t.Fatalf("scoped key teamorg = %v, want only %s", titles(scopedResp), csPub.Id)
	}
	_ = csShared
}

func TestListChangesetsAllAccessibleAcrossAccountsAndSharedSlices(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	bob := authctx.WithSubjectID(context.Background(), "user_bob")
	anon := context.Background()

	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddPersonalAccount("user_bob", "bob")
	if err := mem.Auth.CreateOrganization(context.Background(), "orgone", []string{"user_alice"}, "user_alice"); err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.CreateOrganization(context.Background(), "orgtwo", []string{"user_alice"}, "user_alice"); err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.CreateOrganization(context.Background(), "partner", []string{"user_bob"}, "user_bob"); err != nil {
		t.Fatal(err)
	}

	s1 := mem.PutSlice(&corev1.SliceRef{Account: "orgone", Slice: "core"}, []string{"/orgone/core"}, "private")
	s2 := mem.PutSlice(&corev1.SliceRef{Account: "orgtwo", Slice: "web"}, []string{"/orgtwo/web"}, "private")
	sShared := mem.PutSlice(&corev1.SliceRef{Account: "partner", Slice: "shared"}, []string{"/partner/shared"}, "private")
	sPartnerSecret := mem.PutSlice(&corev1.SliceRef{Account: "partner", Slice: "secret"}, []string{"/partner/secret"}, "private")
	if _, err := handlers.Slice.SetSliceMember(bob, &corev1.SetSliceMemberRequest{
		Slice:    sShared.Ref,
		Username: "alice",
		Role:     "reader",
	}); err != nil {
		t.Fatalf("SetSliceMember: %v", err)
	}

	ref, err := handlers.Repository.GetRef(alice, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	createCS := func(ctx context.Context, sref *corev1.SliceRef, title string) *corev1.Changeset {
		t.Helper()
		cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
			AuthoringSlice: sref,
			BaseCommitId:   ref.CommitId,
			Title:          title,
		})
		if err != nil {
			t.Fatalf("CreateChangeset(%s): %v", title, err)
		}
		return cs
	}

	cs1 := createCS(alice, s1.Ref, "Org one change")
	_ = createCS(alice, s2.Ref, "Org two change")
	_ = createCS(bob, sShared.Ref, "Partner shared change")
	_ = createCS(bob, sPartnerSecret.Ref, "Partner secret change")

	// Unauthenticated caller cannot use all_accessible.
	if _, err := handlers.Changeset.ListChangesets(anon, &corev1.ListChangesetsRequest{
		AllAccessible: true,
	}); err == nil {
		t.Fatal("expected unauthenticated error for all_accessible")
	}

	// Alice sees orgone + orgtwo + partner/shared, and NEVER partner/secret.
	resp, err := handlers.Changeset.ListChangesets(alice, &corev1.ListChangesetsRequest{
		AllAccessible: true,
		Summary:       true,
	})
	if err != nil {
		t.Fatalf("ListChangesets(alice, all_accessible): %v", err)
	}
	got := make([]string, len(resp.Changesets))
	for i, cs := range resp.Changesets {
		got[i] = cs.Title
	}
	slices.Sort(got)
	want := []string{"Org one change", "Org two change", "Partner shared change"}
	if !slices.Equal(got, want) {
		t.Fatalf("alice all_accessible = %v, want %v", got, want)
	}

	// Slice-scoped API key restricts all_accessible to only the key's allowed slices.
	scopedCtx := authctx.WithPrincipal(context.Background(), authctx.Principal{
		SubjectID:     "user_alice",
		KeyID:         "key_scoped",
		HasSliceScope: true,
		SliceIDs:      []string{s1.Id},
	})
	scopedResp, err := handlers.Changeset.ListChangesets(scopedCtx, &corev1.ListChangesetsRequest{
		AllAccessible: true,
		Summary:       true,
	})
	if err != nil {
		t.Fatalf("ListChangesets(scoped, all_accessible): %v", err)
	}
	if len(scopedResp.Changesets) != 1 || scopedResp.Changesets[0].Id != cs1.Id {
		t.Fatalf("scoped all_accessible = %d, want only %s", len(scopedResp.Changesets), cs1.Id)
	}
}

type countingListRepoStore struct {
	storage.RepositoryStore
	getRefCalls   atomic.Int64
	rootTreeCalls atomic.Int64
}

func (c *countingListRepoStore) GetRef(ctx context.Context, name string) (*corev1.Ref, error) {
	c.getRefCalls.Add(1)
	return c.RepositoryStore.GetRef(ctx, name)
}

func (c *countingListRepoStore) RootTreeForCommit(ctx context.Context, commitID string) (string, error) {
	c.rootTreeCalls.Add(1)
	return c.RepositoryStore.RootTreeForCommit(ctx, commitID)
}

func TestListChangesetsDeduplicatesRefTreeAndAuthLookups(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	mem.AddPersonalAccount("user_alice", "alice")
	if err := mem.Auth.CreateOrganization(context.Background(), "orgperf", []string{"user_alice"}, "user_alice"); err != nil {
		t.Fatal(err)
	}
	s1 := mem.PutSlice(&corev1.SliceRef{Account: "orgperf", Slice: "web"}, []string{"/orgperf/web"}, "private")
	s2 := mem.PutSlice(&corev1.SliceRef{Account: "orgperf", Slice: "api"}, []string{"/orgperf/api"}, "private")

	ref, err := handlers.Repository.GetRef(alice, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	for i := range 12 {
		sref := s1.Ref
		filePath := fmt.Sprintf("/orgperf/web/file_%d.ts", i)
		if i%2 == 1 {
			sref = s2.Ref
			filePath = fmt.Sprintf("/orgperf/api/file_%d.go", i)
		}
		createStandaloneChangesetWithPatchsetForSlice(
			t, alice, handlers, sref, ref.CommitId,
			fmt.Sprintf("Change %d", i), filePath, fmt.Sprintf("v%d\n", i),
		)
	}

	counter := &countingListRepoStore{RepositoryStore: handlers.Changeset.Repository}
	handlers.Changeset.Repository = counter

	resp, err := handlers.Changeset.ListChangesets(alice, &corev1.ListChangesetsRequest{
		AllAccessible: true,
		Statuses:      []string{"draft", "open"},
		Summary:       true,
		Limit:         30,
	})
	if err != nil {
		t.Fatalf("ListChangesets: %v", err)
	}
	if len(resp.Changesets) != 12 {
		t.Fatalf("got %d changesets, want 12", len(resp.Changesets))
	}
	if got := counter.getRefCalls.Load(); got != 1 {
		t.Fatalf("GetRef called %d times for 12 open changesets, want 1", got)
	}
	if got := counter.rootTreeCalls.Load(); got != 1 {
		t.Fatalf("RootTreeForCommit called %d times for 12 open changesets, want 1", got)
	}
	for _, cs := range resp.Changesets {
		if cs.Author != "alice" {
			t.Fatalf("changeset %s author = %q, want alice", cs.Id, cs.Author)
		}
		if cs.ApprovalStatus == nil {
			t.Fatalf("changeset %s missing ApprovalStatus", cs.Id)
		}
	}
}
