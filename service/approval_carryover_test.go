package service

import (
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestGitsliceApprovalCarriedForwardAcrossCleanRestackAndSync(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bob := asUser(t, h, "writer_bob", "bobby")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "carryorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "carryorg", Username: "bobby", Role: "writer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{Account: "carryorg", Accept: true}); err != nil {
		t.Fatal(err)
	}
	home := &corev1.SliceRef{Account: "carryorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, home, "/carryorg/app/README.md", "v1\n")
	commitSliceFile(t, alice, h, mem, home, "/carryorg/app/.gitslice/automations.yaml", "version: 1\nautomations: {}\n")
	baseRef, err := mem.Repository.GetRef(alice, "refs/global/main")
	if err != nil {
		t.Fatal(err)
	}

	// Bob creates a 2-changeset stack: parent touches README.md, child touches .gitslice/automations.yaml.
	stack, err := h.Stack.CreateStack(bob, &corev1.CreateStackRequest{
		AuthoringSlice: home,
		TargetRef:      "refs/global/main",
		BaseCommitId:   baseRef.CommitId,
		Title:          "stack with gitslice config",
	})
	if err != nil {
		t.Fatal(err)
	}
	parentCS, err := h.Stack.AddStackEntry(bob, &corev1.AddStackEntryRequest{
		StackId: stack.Id,
		Title:   "parent readme",
	})
	if err != nil {
		t.Fatal(err)
	}
	parentPS, err := h.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  parentCS.Id,
		BaseCommitId: baseRef.CommitId,
		FileEdits: []*corev1.FileEdit{
			upsertEdit(t, bob, h, home, "/carryorg/app/README.md", "v2\n"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	childCS, err := h.Stack.AddStackEntry(bob, &corev1.AddStackEntryRequest{
		StackId:           stack.Id,
		Title:             "child automation",
		ParentChangesetId: parentCS.Id,
		ParentPatchsetId:  parentPS.Id,
	})
	if err != nil {
		t.Fatal(err)
	}
	childEdit := upsertEdit(t, bob, h, home, "/carryorg/app/.gitslice/automations.yaml", "version: 1\nautomations:\n  ping:\n    on: [manual]\n    action:\n      bash:\n        run: echo hi\n")
	if _, err := h.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:              childCS.Id,
		BaseCommitId:             baseRef.CommitId,
		BaseKind:                 "patchset",
		BasePatchsetId:           parentPS.Id,
		ExpectedParentPatchsetId: parentPS.Id,
		FileEdits:                []*corev1.FileEdit{childEdit},
	}); err != nil {
		t.Fatal(err)
	}

	// Admin Alice approves child's .gitslice/ change once.
	if _, err := h.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{ChangesetId: childCS.Id}); err != nil {
		t.Fatalf("ApproveChangeset(child): %v", err)
	}

	// An unrelated commit lands on main while the stack is open.
	commitSliceFile(t, alice, h, mem, home, "/carryorg/other/notes.txt", "unrelated\n")

	// Submit parent and publish it; child auto-advances to needs_restack.
	if _, err := h.Changeset.SubmitChangeset(bob, &corev1.SubmitChangesetRequest{
		ChangesetId:               parentCS.Id,
		ExpectedCurrentPatchsetId: parentPS.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset(parent): %v", err)
	}
	if _, err := mem.Changesets.PublishPending(alice, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}

	// Now SubmitStack auto-restacks child onto the landed parent commit, preserves Alice's
	// .gitslice/ approval on the new restacked patchset, and admits child without re-approval!
	submitRes, err := h.Stack.SubmitStack(bob, &corev1.SubmitStackRequest{StackId: stack.Id})
	if err != nil {
		t.Fatalf("SubmitStack: %v", err)
	}
	if submitRes.Status != "submitted" {
		t.Fatalf("SubmitStack status = %q, results = %+v", submitRes.Status, submitRes.Results)
	}
	for _, r := range submitRes.Results {
		if r.Status != "submitted" && r.Status != "pending_publish" {
			t.Fatalf("entry %s status = %q blocked = %q", r.ChangesetId, r.Status, r.BlockedReason)
		}
	}
}

func TestApprovalCarryoverFailClosedOnContentOrUpstreamChange(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	bob := asUser(t, h, "writer_bob", "bobby")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "failclosedorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{Account: "failclosedorg", Username: "bobby", Role: "writer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(bob, &corev1.RespondToInvitationRequest{Account: "failclosedorg", Accept: true}); err != nil {
		t.Fatal(err)
	}
	home := &corev1.SliceRef{Account: "failclosedorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, home, "/failclosedorg/app/.gitslice/automations.yaml", "version: 1\nautomations: {}\n")
	baseRef, err := mem.Repository.GetRef(alice, "refs/global/main")
	if err != nil {
		t.Fatal(err)
	}

	cs, err := h.Changeset.CreateChangeset(bob, &corev1.CreateChangesetRequest{
		AuthoringSlice: home,
		TargetRef:      "refs/global/main",
		BaseCommitId:   baseRef.CommitId,
		Title:          "gitslice edit",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps1, err := h.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: baseRef.CommitId,
		FileEdits: []*corev1.FileEdit{
			upsertEdit(t, bob, h, home, "/failclosedorg/app/.gitslice/automations.yaml", "version: 1\nautomations:\n  a:\n    on: [manual]\n    action:\n      bash:\n        run: echo safe\n"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.ApproveChangeset(alice, &corev1.ApproveChangesetRequest{ChangesetId: cs.Id}); err != nil {
		t.Fatal(err)
	}

	// Unrelated commit lands on main -> bob sneaks in a DIFFERENT .gitslice/ edit while rebasing -> approval MUST NOT carry over!
	commitSliceFile(t, alice, h, mem, home, "/failclosedorg/app/other.txt", "hi\n")
	headRef, err := mem.Repository.GetRef(alice, "refs/global/main")
	if err != nil {
		t.Fatal(err)
	}
	ps2, err := h.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps1.Id,
		BaseCommitId:              headRef.CommitId,
		PatchsetKind:              "sync",
		FileEdits: []*corev1.FileEdit{
			upsertEdit(t, bob, h, home, "/failclosedorg/app/.gitslice/automations.yaml", "version: 1\nautomations:\n  a:\n    on: [manual]\n    action:\n      bash:\n        run: echo sneaky\n"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Changeset.SubmitChangeset(bob, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps2.Id,
	}); err == nil {
		t.Fatal("expected modified .gitslice/ edit on rebase to require fresh approval")
	}

	// Also verify spoofing PatchsetKind: storage.RestackKind over external RPC is stripped.
	if storage.IsMechanicalPatchsetKind(ps2.Kind) {
		t.Fatalf("ps2.Kind = %q, must not be mechanical when edits changed", ps2.Kind)
	}
}
