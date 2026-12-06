package service

import (
	"context"
	"slices"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/commitgraph"
	"gitslice.io/gitslice/server/storage"
)

func TestRepositoryServiceCommitGraphIntegration(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem, h := newMemoryHandlers()

	if _, err := h.Slice.CreateSlice(ctx, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "payment"},
		IncludedPaths: []string{"/acme/payment"},
		Visibility:    "public",
	}); err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	submitText := func(base, title, content string) string {
		t.Helper()
		cs, ps := createStandaloneChangesetWithPatchset(t, ctx, h, base, title, "/acme/payment/a.txt", content)
		if _, err := h.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.Id,
			ExpectedCurrentPatchsetId: ps.Id,
		}); err != nil {
			t.Fatalf("SubmitChangeset(%s): %v", title, err)
		}
		if published, err := mem.Changesets.PublishPending(ctx, 10); err != nil || published != 1 {
			t.Fatalf("PublishPending(%s) = (%d, %v), want (1, nil)", title, published, err)
		}
		r, err := h.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
		if err != nil || r.CommitId == "" {
			t.Fatalf("GetRef after %s = (%v, %v)", title, r, err)
		}
		return r.CommitId
	}

	ref, err := h.Repository.GetRef(ctx, &corev1.GetRefRequest{RefName: storage.DefaultTargetRef})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	c1 := submitText(ref.CommitId, "first", "v1")
	c2 := submitText(c1, "second", "v2")
	c3 := submitText(c2, "third", "v3")

	dag := commitgraph.New()
	wrappedRepo := commitgraph.WrapRepository(mem.Repository, dag)
	h.Repository.Repository = wrappedRepo

	// Before hydration: transparent fallback to storage works.
	anc, err := h.Repository.IsCommitAncestor(ctx, c1, c3)
	if err != nil || !anc {
		t.Fatalf("pre-hydrate IsCommitAncestor(c1, c3) = (%v, %v), want (true, nil)", anc, err)
	}
	mb, err := h.Repository.MergeBaseCommits(ctx, c2, c3)
	if err != nil || mb != c2 {
		t.Fatalf("pre-hydrate MergeBaseCommits(c2, c3) = (%q, %v), want (%s, nil)", mb, err, c2)
	}

	// Hydrate ref into in-memory IdDag.
	added, err := wrappedRepo.HydrateRef(ctx, storage.DefaultTargetRef)
	if err != nil || added < 3 {
		t.Fatalf("HydrateRef = (%d, %v), want >= 3 commits", added, err)
	}
	if h.Repository.CommitGraph() != dag {
		t.Fatal("RepositoryService.CommitGraph() did not return attached IdDag")
	}

	// Post-hydration queries served from IdDag.
	if anc, err := h.Repository.IsCommitAncestor(ctx, c1, c3); err != nil || !anc {
		t.Fatalf("IsCommitAncestor(c1, c3) = (%v, %v), want (true, nil)", anc, err)
	}
	if anc, err := h.Repository.IsCommitAncestor(ctx, c3, c1); err != nil || anc {
		t.Fatalf("IsCommitAncestor(c3, c1) = (%v, %v), want (false, nil)", anc, err)
	}
	if mb, err := h.Repository.MergeBaseCommits(ctx, c1, c3); err != nil || mb != c1 {
		t.Fatalf("MergeBaseCommits(c1, c3) = (%q, %v), want (%s, nil)", mb, err, c1)
	}
	rng, err := h.Repository.CommitRange(ctx, c1, c3)
	if err != nil || !slices.Equal(rng, []string{c3, c2}) {
		t.Fatalf("CommitRange(c1, c3) = (%v, %v), want [%s %s]", rng, err, c3, c2)
	}
	chain, err := h.Repository.CommitAncestry(ctx, c3, 2)
	if err != nil || !slices.Equal(chain, []string{c3, c2}) {
		t.Fatalf("CommitAncestry(c3, 2) = (%v, %v), want [%s %s]", chain, err, c3, c2)
	}

	// ListCommits continues to paginate identically through the wrapped repository.
	listResp, err := h.Repository.ListCommits(ctx, &corev1.ListCommitsRequest{
		RefName: storage.DefaultTargetRef,
		Limit:   2,
	})
	if err != nil || len(listResp.Commits) != 2 {
		t.Fatalf("ListCommits = (%d commits, err=%v), want 2", len(listResp.Commits), err)
	}
	if listResp.Commits[0].Id != c3 || listResp.Commits[1].Id != c2 {
		t.Fatalf("ListCommits IDs = [%s, %s], want [%s, %s]", listResp.Commits[0].Id, listResp.Commits[1].Id, c3, c2)
	}
}
