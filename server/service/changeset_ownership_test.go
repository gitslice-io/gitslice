package service

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
)

// design/36 section 2: only an owner (author, author's controller,
// collaborator, slice admin) may push to, edit, submit or abandon a changeset.
func TestChangesetOwnershipControllerCollaboratorsAndHandoff(t *testing.T) {
	mem, h := newMemoryHandlers()
	h.Auth.AgentSignupEnabled = true
	ctx := context.Background()

	human, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_own", "own@example.com")
	if err != nil {
		t.Fatal(err)
	}
	h.Auth.ClerkUsers = fakeClerkUsers{emails: map[string][]string{"clerk_own": {"own@example.com"}}}
	agent, err := h.Auth.RegisterAgent(ctx, &corev1.RegisterAgentRequest{Username: "own-agent", OwnerEmail: "own@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	humanCtx := authctx.WithSubjectID(ctx, human)
	if _, err := h.Auth.AcceptClaim(humanCtx, &corev1.AcceptClaimRequest{AgentSubjectId: agent.SubjectId}); err != nil {
		t.Fatal(err)
	}
	// The agent is a writer of acme; its controller is not a member at all.
	mem.AddAccountRole(agent.SubjectId, "acme", "writer")
	mem.AddPersonalAccount("user_other", "other")
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_other", "acme", "writer")
	agentCtx := authctx.WithSubjectID(ctx, agent.SubjectId)
	mem.AddPersonalAccount("user_bystander", "bystander")
	otherCtx := subjectCtx("user_other")
	adminCtx := subjectCtx("user_alice") // admin of acme

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	ref, err := h.Repository.GetRef(adminCtx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, agentCtx, h, sliceRef, ref.CommitId, "agent work", "/acme/own.txt", "v1\n")

	pushEdit := func(who context.Context, expected, content string) error {
		// Blobs are uploaded as the agent: a non-member controller has no slice role of its own.
		up, err := h.Blob.UploadBlob(agentCtx, &corev1.UploadBlobRequest{Data: []byte(content), Slice: sliceRef})
		if err != nil {
			return err
		}
		_, err = h.Changeset.UpdateChangeset(who, &corev1.UpdateChangesetRequest{
			ChangesetId:               cs.Id,
			ExpectedCurrentPatchsetId: expected,
			BaseCommitId:              ref.CommitId,
			FileEdits: []*corev1.FileEdit{{
				Op: "upsert", Path: "/acme/own.txt", BlobId: up.BlobId, ContentHash: up.ContentHash, Mode: 0o100644,
			}},
		})
		return err
	}

	// A writer who is not an owner cannot push, edit or abandon.
	wantCode(t, pushEdit(otherCtx, ps.Id, "hijack\n"), codes.PermissionDenied, "non-owner writer UpdateChangeset")
	title := "hijacked"
	_, err = h.Changeset.UpdateChangesetInfo(otherCtx, &corev1.UpdateChangesetInfoRequest{ChangesetId: cs.Id, Title: &title})
	wantCode(t, err, codes.PermissionDenied, "non-owner writer UpdateChangesetInfo")
	_, err = h.Changeset.AbandonChangeset(otherCtx, &corev1.AbandonChangesetRequest{ChangesetId: cs.Id})
	wantCode(t, err, codes.PermissionDenied, "non-owner writer AbandonChangeset")
	_, err = h.Changeset.AddChangesetCollaborator(otherCtx, &corev1.AddChangesetCollaboratorRequest{ChangesetId: cs.Id, Username: "other"})
	wantCode(t, err, codes.PermissionDenied, "non-owner adding collaborator")

	// The agent's controller owns it, though not a member of acme.
	if err := pushEdit(humanCtx, ps.Id, "from controller\n"); err != nil {
		t.Fatalf("controller UpdateChangeset: %v", err)
	}
	got, err := h.Changeset.GetChangeset(adminCtx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if err != nil {
		t.Fatal(err)
	}
	// The patchset records the controller (the person), not the agent.
	if last := got.Patchsets[len(got.Patchsets)-1]; last.Author == "own-agent" {
		t.Fatalf("patchset author = %q, want the controller", last.Author)
	}

	// A slice admin may add a collaborator, who may then push; removal revokes it.
	if _, err := h.Changeset.AddChangesetCollaborator(adminCtx, &corev1.AddChangesetCollaboratorRequest{ChangesetId: cs.Id, Username: "other"}); err != nil {
		t.Fatalf("admin AddChangesetCollaborator: %v", err)
	}
	cur, _ := h.Changeset.GetChangeset(adminCtx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	if len(cur.Collaborators) != 1 {
		t.Fatalf("collaborators = %v", cur.Collaborators)
	}
	if err := pushEdit(otherCtx, cur.CurrentPatchsetId, "from collaborator\n"); err != nil {
		t.Fatalf("collaborator UpdateChangeset: %v", err)
	}
	if _, err := h.Changeset.RemoveChangesetCollaborator(agentCtx, &corev1.RemoveChangesetCollaboratorRequest{ChangesetId: cs.Id, Username: "other"}); err != nil {
		t.Fatalf("author RemoveChangesetCollaborator: %v", err)
	}
	cur, _ = h.Changeset.GetChangeset(adminCtx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
	wantCode(t, pushEdit(otherCtx, cur.CurrentPatchsetId, "after removal\n"), codes.PermissionDenied, "removed collaborator")

	// A collaborator must be able to propose on the slice.
	_, err = h.Changeset.AddChangesetCollaborator(adminCtx, &corev1.AddChangesetCollaboratorRequest{ChangesetId: cs.Id, Username: "bystander"})
	wantCode(t, err, codes.FailedPrecondition, "collaborator without propose access")

	// Handoff keeps the original author and makes the target the owner.
	handed, err := h.Changeset.HandoffChangeset(agentCtx, &corev1.HandoffChangesetRequest{ChangesetId: cs.Id, Username: "alice"})
	if err != nil {
		t.Fatalf("HandoffChangeset: %v", err)
	}
	if handed.Author != "alice" || handed.OriginalAuthor != "own-agent" {
		t.Fatalf("after handoff author=%q original=%q", handed.Author, handed.OriginalAuthor)
	}
	// The previous author no longer owns it.
	_, err = h.Changeset.AbandonChangeset(agentCtx, &corev1.AbandonChangesetRequest{ChangesetId: cs.Id})
	wantCode(t, err, codes.PermissionDenied, "previous author after handoff")
	// A second handoff keeps the first original author.
	again, err := h.Changeset.HandoffChangeset(adminCtx, &corev1.HandoffChangesetRequest{ChangesetId: cs.Id, Username: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if again.OriginalAuthor != "own-agent" {
		t.Fatalf("original author after second handoff = %q", again.OriginalAuthor)
	}
}

func TestStackMutationsRequireOwnership(t *testing.T) {
	mem, h := newMemoryHandlers()
	mem.AddAccountRole("user_other", "acme", "writer")
	mem.AddAccountRole("user_owner", "acme", "writer")
	owner, other, admin := subjectCtx("user_owner"), subjectCtx("user_other"), subjectCtx("user_alice")
	slice := &corev1.SliceRef{Account: "acme", Slice: "home"}
	ref, err := h.Repository.GetRef(admin, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	stack, err := h.Stack.CreateStack(owner, &corev1.CreateStackRequest{AuthoringSlice: slice, BaseCommitId: ref.CommitId, Title: "s"})
	if err != nil {
		t.Fatal(err)
	}
	stack2, err := h.Stack.CreateStack(owner, &corev1.CreateStackRequest{AuthoringSlice: slice, BaseCommitId: ref.CommitId, Title: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Stack.AddStackEntry(owner, &corev1.AddStackEntryRequest{StackId: stack2.Id, Title: "one"}); err != nil {
		t.Fatalf("owner AddStackEntry: %v", err)
	}
	_, err = h.Stack.AddStackEntry(other, &corev1.AddStackEntryRequest{StackId: stack.Id, Title: "intruder"})
	wantCode(t, err, codes.PermissionDenied, "non-owner writer AddStackEntry")
	_, err = h.Stack.SubmitStack(other, &corev1.SubmitStackRequest{StackId: stack.Id})
	wantCode(t, err, codes.PermissionDenied, "non-owner writer SubmitStack")
	if _, err := h.Stack.AddStackEntry(admin, &corev1.AddStackEntryRequest{StackId: stack.Id, Title: "admin"}); err != nil {
		t.Fatalf("admin AddStackEntry: %v", err)
	}
}

// CreateChangeset with a stack_id takes the same ownership as AddStackEntry,
// and moving an entry needs ownership of everything below it.
func TestCreateChangesetIntoStackAndReparentSubtreeRequireOwnership(t *testing.T) {
	mem, h := newMemoryHandlers()
	mem.AddAccountRole("user_other", "acme", "writer")
	mem.AddAccountRole("user_owner", "acme", "writer")
	owner, other, admin := subjectCtx("user_owner"), subjectCtx("user_other"), subjectCtx("user_alice")
	slice := &corev1.SliceRef{Account: "acme", Slice: "home"}
	ref, err := h.Repository.GetRef(admin, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	stack, err := h.Stack.CreateStack(owner, &corev1.CreateStackRequest{AuthoringSlice: slice, BaseCommitId: ref.CommitId, Title: "s"})
	if err != nil {
		t.Fatal(err)
	}

	// A non-owner cannot attach a changeset to someone else's stack by way of CreateChangeset.
	_, err = h.Changeset.CreateChangeset(other, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice, BaseCommitId: ref.CommitId, Title: "sneaky", StackId: stack.Id,
	})
	wantCode(t, err, codes.PermissionDenied, "non-owner CreateChangeset into another's stack")
	if _, err := h.Changeset.CreateChangeset(owner, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice, BaseCommitId: ref.CommitId, Title: "mine", StackId: stack.Id,
	}); err != nil {
		t.Fatalf("owner CreateChangeset into own stack: %v", err)
	}
	// Standalone changesets stay slice-level.
	if _, err := h.Changeset.CreateChangeset(other, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice, BaseCommitId: ref.CommitId, Title: "standalone",
	}); err != nil {
		t.Fatalf("standalone CreateChangeset: %v", err)
	}

	// Reparent: owner owns the root entry but not its child, which the admin added.
	root, err := h.Stack.GetStack(owner, &corev1.GetStackRequest{StackId: stack.Id})
	if err != nil || len(root.Entries) != 1 {
		t.Fatalf("stack entries = %+v, %v", root, err)
	}
	rootID := root.Entries[0].ChangesetId
	up, err := h.Blob.UploadBlob(owner, &corev1.UploadBlobRequest{Data: []byte("root\n"), Slice: slice})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := h.Changeset.UpdateChangeset(owner, &corev1.UpdateChangesetRequest{
		ChangesetId: rootID, BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/acme/root.txt", BlobId: up.BlobId, ContentHash: up.ContentHash, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	child, err := h.Stack.AddStackEntry(admin, &corev1.AddStackEntryRequest{
		StackId: stack.Id, Title: "admin child", ParentChangesetId: rootID, ParentPatchsetId: ps.Id,
	})
	if err != nil {
		t.Fatalf("admin AddStackEntry under owner's entry: %v", err)
	}
	_, err = h.Stack.ReparentStackEntry(owner, &corev1.ReparentStackEntryRequest{StackId: stack.Id, ChangesetId: rootID})
	wantCode(t, err, codes.PermissionDenied, "reparent over a descendant the caller does not own")
	_ = child
}

func TestSameControllerAgentCollaboration(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	h.Auth.AgentSignupEnabled = true

	// Provision two human controllers: alice (admin of acme) and bob.
	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice_collab", "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "alice-ctrl"); err != nil {
		t.Fatal(err)
	}
	mem.AddAccountRole(aliceID, "acme", "admin")

	bobID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_bob_collab", "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, bobID, "bob-ctrl"); err != nil {
		t.Fatal(err)
	}
	mem.AddAccountRole(bobID, "acme", "writer")

	h.Auth.ClerkUsers = fakeClerkUsers{emails: map[string][]string{
		"clerk_alice_collab": {"alice@example.com"},
		"clerk_bob_collab":   {"bob@example.com"},
	}}

	aliceCtx := authctx.WithSubjectID(ctx, aliceID)
	bobCtx := authctx.WithSubjectID(ctx, bobID)

	authCtxForSecret := func(secret string) context.Context {
		t.Helper()
		p, err := mem.Auth.AuthenticateToken(ctx, secret)
		if err != nil {
			t.Fatalf("AuthenticateToken: %v", err)
		}
		return authctx.WithPrincipal(ctx, *p)
	}

	registerClaimedAgent := func(username, ownerEmail string, claimerCtx context.Context) (*corev1.RegisterAgentResponse, context.Context) {
		t.Helper()
		reg, err := h.Auth.RegisterAgent(ctx, &corev1.RegisterAgentRequest{
			Username:   username,
			OwnerEmail: ownerEmail,
		})
		if err != nil {
			t.Fatalf("RegisterAgent(%s): %v", username, err)
		}
		if _, err := h.Auth.AcceptClaim(claimerCtx, &corev1.AcceptClaimRequest{AgentSubjectId: reg.SubjectId}); err != nil {
			t.Fatalf("AcceptClaim(%s): %v", username, err)
		}
		return reg, authCtxForSecret(reg.ApiKey)
	}

	// Claimed agents controlled by alice.
	aliceAuthor, aliceAuthorCtx := registerClaimedAgent("alice-author", "alice@example.com", aliceCtx)
	aliceWriter, aliceWriterCtx := registerClaimedAgent("alice-writer", "alice@example.com", aliceCtx)
	aliceContrib, aliceContribCtx := registerClaimedAgent("alice-contrib", "alice@example.com", aliceCtx)
	aliceReader, aliceReaderCtx := registerClaimedAgent("alice-reader", "alice@example.com", aliceCtx)
	aliceNonMember, aliceNonMemberCtx := registerClaimedAgent("alice-outsider", "alice@example.com", aliceCtx)
	aliceSliceWriter, aliceSliceWriterCtx := registerClaimedAgent("alice-slice-writer", "alice@example.com", aliceCtx)

	// Claimed writer agent controlled by bob (different controller).
	bobWriter, bobWriterCtx := registerClaimedAgent("bob-writer", "bob@example.com", bobCtx)

	// Unclaimed writer agents (empty controller_subject_id).
	unclaimedA, err := h.Auth.RegisterAgent(ctx, &corev1.RegisterAgentRequest{Username: "unclaimed-a", OwnerEmail: "alice@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	unclaimedACtx := authCtxForSecret(unclaimedA.ApiKey)
	unclaimedB, err := h.Auth.RegisterAgent(ctx, &corev1.RegisterAgentRequest{Username: "unclaimed-b", OwnerEmail: "alice@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	unclaimedBCtx := authCtxForSecret(unclaimedB.ApiKey)

	// Account roles on acme.
	mem.AddAccountRole(aliceAuthor.SubjectId, "acme", "writer")
	mem.AddAccountRole(aliceWriter.SubjectId, "acme", "writer")
	mem.AddAccountRole(aliceContrib.SubjectId, "acme", "contributor")
	mem.AddAccountRole(aliceReader.SubjectId, "acme", "reader")
	mem.AddAccountRole(bobWriter.SubjectId, "acme", "writer")
	mem.AddAccountRole(unclaimedA.SubjectId, "acme", "writer")
	mem.AddAccountRole(unclaimedB.SubjectId, "acme", "writer")
	// Note: aliceNonMember and aliceSliceWriter have NO account role on acme.

	// Create additional slices: public, slice-shared sub, archived, and approval-gated.
	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	pubSlice, err := mem.Slices.Create(ctx, aliceID, &corev1.SliceRef{Account: "acme", Slice: "pub"}, []string{"/acme/pub"}, "public", 0)
	if err != nil {
		t.Fatal(err)
	}
	subSlice, err := mem.Slices.Create(ctx, aliceID, &corev1.SliceRef{Account: "acme", Slice: "sub"}, []string{"/acme/sub"}, "private", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.SetMember(ctx, subSlice.Id, aliceSliceWriter.SubjectId, "writer", aliceID); err != nil {
		t.Fatal(err)
	}
	gatedSlice, err := mem.Slices.Create(ctx, aliceID, &corev1.SliceRef{Account: "acme", Slice: "gated"}, []string{"/acme/gated"}, "private", 1)
	if err != nil {
		t.Fatal(err)
	}
	archivedSlice, err := mem.Slices.Create(ctx, aliceID, &corev1.SliceRef{Account: "acme", Slice: "old"}, []string{"/acme/old"}, "private", 0)
	if err != nil {
		t.Fatal(err)
	}

	ref, err := h.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}

	pushEdit := func(who context.Context, uploader context.Context, slice *corev1.SliceRef, csID, expectedPS, filePath, content string) (*corev1.Patchset, error) {
		headRef, err := h.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
		if err != nil {
			return nil, err
		}
		up, err := h.Blob.UploadBlob(uploader, &corev1.UploadBlobRequest{Data: []byte(content), Slice: slice})
		if err != nil {
			return nil, err
		}
		return h.Changeset.UpdateChangeset(who, &corev1.UpdateChangesetRequest{
			ChangesetId:               csID,
			ExpectedCurrentPatchsetId: expectedPS,
			BaseCommitId:              headRef.CommitId,
			FileEdits: []*corev1.FileEdit{{
				Op: "upsert", Path: filePath, BlobId: up.BlobId, ContentHash: up.ContentHash, Mode: 0o100644,
			}},
		})
	}

	assertAllMutationsDenied := func(t *testing.T, label string, actorCtx, uploaderCtx context.Context, slice *corev1.SliceRef, cs *corev1.Changeset, ps *corev1.Patchset, filePath string) {
		t.Helper()
		_, err := pushEdit(actorCtx, uploaderCtx, slice, cs.Id, ps.Id, filePath, "denied-"+label+"\n")
		wantCode(t, err, codes.PermissionDenied, label+" UpdateChangeset")
		title := "denied-" + label
		_, err = h.Changeset.UpdateChangesetInfo(actorCtx, &corev1.UpdateChangesetInfoRequest{ChangesetId: cs.Id, Title: &title})
		wantCode(t, err, codes.PermissionDenied, label+" UpdateChangesetInfo")
		_, err = h.Changeset.SubmitChangeset(actorCtx, &corev1.SubmitChangesetRequest{ChangesetId: cs.Id, ExpectedCurrentPatchsetId: ps.Id})
		wantCode(t, err, codes.PermissionDenied, label+" SubmitChangeset")
		_, err = h.Changeset.AbandonChangeset(actorCtx, &corev1.AbandonChangesetRequest{ChangesetId: cs.Id})
		wantCode(t, err, codes.PermissionDenied, label+" AbandonChangeset")
		_, err = h.Changeset.HandoffChangeset(actorCtx, &corev1.HandoffChangesetRequest{ChangesetId: cs.Id, Username: "alice-writer"})
		wantCode(t, err, codes.PermissionDenied, label+" HandoffChangeset")
		_, err = h.Changeset.AddChangesetCollaborator(actorCtx, &corev1.AddChangesetCollaboratorRequest{ChangesetId: cs.Id, Username: "alice-writer"})
		wantCode(t, err, codes.PermissionDenied, label+" AddChangesetCollaborator")
	}

	t.Run("same_controller_writer_agent_succeeds_and_preserves_attribution", func(t *testing.T) {
		cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, homeRef, ref.CommitId, "agent work", "/acme/collab1.txt", "v1\n")

		// UpdateChangeset succeeds; preserves cs.Author and records acting agent + controller on patchset.
		ps2, err := pushEdit(aliceWriterCtx, aliceWriterCtx, homeRef, cs.Id, ps.Id, "/acme/collab1.txt", "v2 from sibling\n")
		if err != nil {
			t.Fatalf("same-controller writer UpdateChangeset: %v", err)
		}
		if ps2.GetAuthor() != "alice-writer" {
			t.Fatalf("ps2 author = %q, want alice-writer", ps2.GetAuthor())
		}
		if ps2.GetAttribution().GetActingSubjectId() != aliceWriter.SubjectId ||
			ps2.GetAttribution().GetControllerSubjectId() != aliceID ||
			ps2.GetAttribution().GetKeyId() == "" {
			t.Fatalf("ps2 attribution = %+v, want acting=%s controller=%s with key", ps2.GetAttribution(), aliceWriter.SubjectId, aliceID)
		}

		// UpdateChangesetInfo succeeds.
		newTitle := "updated by sibling writer"
		if _, err := h.Changeset.UpdateChangesetInfo(aliceWriterCtx, &corev1.UpdateChangesetInfoRequest{
			ChangesetId: cs.Id,
			Title:       &newTitle,
		}); err != nil {
			t.Fatalf("same-controller writer UpdateChangesetInfo: %v", err)
		}

		// Add/Remove collaborator succeeds.
		if _, err := h.Changeset.AddChangesetCollaborator(aliceWriterCtx, &corev1.AddChangesetCollaboratorRequest{
			ChangesetId: cs.Id,
			Username:    "alice-contrib",
		}); err != nil {
			t.Fatalf("same-controller writer AddChangesetCollaborator: %v", err)
		}
		if _, err := h.Changeset.RemoveChangesetCollaborator(aliceWriterCtx, &corev1.RemoveChangesetCollaboratorRequest{
			ChangesetId: cs.Id,
			Username:    "alice-contrib",
		}); err != nil {
			t.Fatalf("same-controller writer RemoveChangesetCollaborator: %v", err)
		}

		// SubmitChangeset succeeds and preserves cs.Author while attributing submission to acting agent.
		subRes, err := h.Changeset.SubmitChangeset(aliceWriterCtx, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.Id,
			ExpectedCurrentPatchsetId: ps2.Id,
		})
		if err != nil {
			t.Fatalf("same-controller writer SubmitChangeset: %v", err)
		}
		if subRes.GetAttribution().GetActingSubjectId() != aliceWriter.SubjectId ||
			subRes.GetAttribution().GetControllerSubjectId() != aliceID {
			t.Fatalf("submit attribution = %+v, want acting=%s controller=%s", subRes.GetAttribution(), aliceWriter.SubjectId, aliceID)
		}
		got, err := h.Changeset.GetChangeset(aliceCtx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
		if err != nil {
			t.Fatal(err)
		}
		if got.GetAuthor() != "alice-author" || (got.GetStatus() != "submitted" && got.GetStatus() != "pending_publish") {
			t.Fatalf("submitted cs author=%q status=%q, want alice-author/(submitted|pending_publish)", got.GetAuthor(), got.GetStatus())
		}

		// Explicit handoff to self preserves original author attribution.
		headRef, err := h.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
		if err != nil {
			t.Fatal(err)
		}
		csHandoff, _ := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, homeRef, headRef.CommitId, "handoff work", "/acme/collab2.txt", "v1\n")
		handed, err := h.Changeset.HandoffChangeset(aliceWriterCtx, &corev1.HandoffChangesetRequest{
			ChangesetId: csHandoff.Id,
			Username:    "alice-writer",
		})
		if err != nil {
			t.Fatalf("same-controller writer HandoffChangeset: %v", err)
		}
		if handed.GetAuthor() != "alice-writer" || handed.GetOriginalAuthor() != "alice-author" {
			t.Fatalf("after handoff author=%q original=%q, want alice-writer/alice-author", handed.GetAuthor(), handed.GetOriginalAuthor())
		}

		// AbandonChangeset succeeds on another draft changeset.
		csAbandon, _ := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, homeRef, headRef.CommitId, "abandon work", "/acme/collab3.txt", "v1\n")
		if _, err := h.Changeset.AbandonChangeset(aliceWriterCtx, &corev1.AbandonChangesetRequest{ChangesetId: csAbandon.Id}); err != nil {
			t.Fatalf("same-controller writer AbandonChangeset: %v", err)
		}

		// Slice-level writer grant (without account membership) works on that slice.
		csSub, psSub := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, subSlice.Ref, headRef.CommitId, "sub work", "/acme/sub/file.txt", "v1\n")
		if _, err := pushEdit(aliceSliceWriterCtx, aliceSliceWriterCtx, subSlice.Ref, csSub.Id, psSub.Id, "/acme/sub/file.txt", "v2\n"); err != nil {
			t.Fatalf("slice-level writer UpdateChangeset: %v", err)
		}
		if _, err := h.Changeset.AbandonChangeset(aliceSliceWriterCtx, &corev1.AbandonChangesetRequest{ChangesetId: csSub.Id}); err != nil {
			t.Fatalf("slice-level writer AbandonChangeset: %v", err)
		}

		// Empty agent-created stack accepts same-controller unrestricted writer AddStackEntry.
		agentStack, err := h.Stack.CreateStack(aliceAuthorCtx, &corev1.CreateStackRequest{
			AuthoringSlice: homeRef,
			BaseCommitId:   headRef.CommitId,
			Title:          "agent stack",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Stack.AddStackEntry(aliceWriterCtx, &corev1.AddStackEntryRequest{
			StackId: agentStack.Id,
			Title:   "sibling entry",
		}); err != nil {
			t.Fatalf("same-controller writer AddStackEntry: %v", err)
		}

		// Archived slice returns FailedPrecondition (not PermissionDenied) for same-controller writer.
		csArchived, _ := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, archivedSlice.Ref, headRef.CommitId, "old work", "/acme/old/f.txt", "v1\n")
		if _, err := mem.Slices.SetArchived(ctx, archivedSlice.Id, true); err != nil {
			t.Fatal(err)
		}
		_, err = h.Changeset.AbandonChangeset(aliceWriterCtx, &corev1.AbandonChangesetRequest{ChangesetId: csArchived.Id})
		wantCode(t, err, codes.FailedPrecondition, "archived slice same-controller writer AbandonChangeset")
	})

	t.Run("different_controller_and_unclaimed_agents_denied", func(t *testing.T) {
		headRef, err := h.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
		if err != nil {
			t.Fatal(err)
		}
		csAlice, psAlice := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, homeRef, headRef.CommitId, "alice agent", "/acme/diffctrl.txt", "v1\n")

		// Different-controller unrestricted writer agent is denied.
		assertAllMutationsDenied(t, "different-controller writer", bobWriterCtx, bobWriterCtx, homeRef, csAlice, psAlice, "/acme/diffctrl.txt")

		// Unclaimed writer agent cannot act on claimed agent's changeset.
		assertAllMutationsDenied(t, "unclaimed writer on claimed cs", unclaimedBCtx, unclaimedBCtx, homeRef, csAlice, psAlice, "/acme/diffctrl.txt")

		// Unclaimed author's changeset cannot be mutated by another unclaimed agent or a claimed agent.
		csUnclaimed, psUnclaimed := createStandaloneChangesetWithPatchsetForSlice(t, unclaimedACtx, h, homeRef, headRef.CommitId, "unclaimed cs", "/acme/unclaimed.txt", "v1\n")
		assertAllMutationsDenied(t, "unclaimed on unclaimed cs", unclaimedBCtx, unclaimedBCtx, homeRef, csUnclaimed, psUnclaimed, "/acme/unclaimed.txt")
		assertAllMutationsDenied(t, "claimed on unclaimed cs", aliceWriterCtx, aliceWriterCtx, homeRef, csUnclaimed, psUnclaimed, "/acme/unclaimed.txt")

		// Different-controller writer cannot mutate agent-created stack.
		agentStack, err := h.Stack.CreateStack(aliceAuthorCtx, &corev1.CreateStackRequest{
			AuthoringSlice: homeRef,
			BaseCommitId:   headRef.CommitId,
			Title:          "alice agent stack",
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.Stack.AddStackEntry(bobWriterCtx, &corev1.AddStackEntryRequest{StackId: agentStack.Id, Title: "intruder"})
		wantCode(t, err, codes.PermissionDenied, "different-controller writer AddStackEntry")
	})

	t.Run("same_controller_lower_role_and_non_member_agents_denied", func(t *testing.T) {
		headRef, err := h.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
		if err != nil {
			t.Fatal(err)
		}
		csPriv, psPriv := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, homeRef, headRef.CommitId, "priv cs", "/acme/roles-priv.txt", "v1\n")
		assertAllMutationsDenied(t, "same-controller contributor (private)", aliceContribCtx, aliceAuthorCtx, homeRef, csPriv, psPriv, "/acme/roles-priv.txt")
		assertAllMutationsDenied(t, "same-controller reader (private)", aliceReaderCtx, aliceAuthorCtx, homeRef, csPriv, psPriv, "/acme/roles-priv.txt")
		assertAllMutationsDenied(t, "same-controller non-member (private)", aliceNonMemberCtx, aliceAuthorCtx, homeRef, csPriv, psPriv, "/acme/roles-priv.txt")

		// On a public slice (where ActionPropose has public fallback), lower-role and non-member
		// same-controller agents must STILL be denied because explicit writer (ActionSubmit) is required.
		csPub, psPub := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, pubSlice.Ref, headRef.CommitId, "pub cs", "/acme/pub/roles.txt", "v1\n")
		assertAllMutationsDenied(t, "same-controller contributor (public)", aliceContribCtx, aliceAuthorCtx, pubSlice.Ref, csPub, psPub, "/acme/pub/roles.txt")
		assertAllMutationsDenied(t, "same-controller reader (public)", aliceReaderCtx, aliceAuthorCtx, pubSlice.Ref, csPub, psPub, "/acme/pub/roles.txt")
		assertAllMutationsDenied(t, "same-controller non-member (public)", aliceNonMemberCtx, aliceAuthorCtx, pubSlice.Ref, csPub, psPub, "/acme/pub/roles.txt")

		// Confirm explicit writer succeeds on public slice too.
		if _, err := pushEdit(aliceWriterCtx, aliceWriterCtx, pubSlice.Ref, csPub.Id, psPub.Id, "/acme/pub/roles.txt", "v2\n"); err != nil {
			t.Fatalf("same-controller writer on public slice: %v", err)
		}
	})

	t.Run("scoped_and_restricted_api_keys_denied", func(t *testing.T) {
		headRef, err := h.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
		if err != nil {
			t.Fatal(err)
		}
		cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, homeRef, headRef.CommitId, "key scope cs", "/acme/keyscope.txt", "v1\n")

		sliceScoped, err := h.Auth.CreateApiKey(aliceWriterCtx, &corev1.CreateApiKeyRequest{
			Name:   "slice-scoped",
			Slices: []string{"acme/home"},
		})
		if err != nil {
			t.Fatal(err)
		}
		roleWriterCapped, err := h.Auth.CreateApiKey(aliceWriterCtx, &corev1.CreateApiKeyRequest{
			Name:    "role-writer",
			MaxRole: "writer",
		})
		if err != nil {
			t.Fatal(err)
		}
		roleContribCapped, err := h.Auth.CreateApiKey(aliceWriterCtx, &corev1.CreateApiKeyRequest{
			Name:    "role-contrib",
			MaxRole: "contributor",
		})
		if err != nil {
			t.Fatal(err)
		}
		pathScoped, err := h.Auth.CreateApiKey(aliceWriterCtx, &corev1.CreateApiKeyRequest{
			Name:       "path-scoped",
			WritePaths: []string{"/acme/**"},
		})
		if err != nil {
			t.Fatal(err)
		}
		quotaCapped, err := h.Auth.CreateApiKey(aliceWriterCtx, &corev1.CreateApiKeyRequest{
			Name:          "quota-capped",
			MaxChangesets: 5,
		})
		if err != nil {
			t.Fatal(err)
		}

		restrictedCases := []struct {
			name   string
			secret string
		}{
			{"slice-scoped key", sliceScoped.Secret},
			{"role-writer key", roleWriterCapped.Secret},
			{"role-contributor key", roleContribCapped.Secret},
			{"write-path-scoped key", pathScoped.Secret},
			{"quota-capped key", quotaCapped.Secret},
		}
		for _, tc := range restrictedCases {
			kctx := authCtxForSecret(tc.secret)
			assertAllMutationsDenied(t, tc.name, kctx, aliceAuthorCtx, homeRef, cs, ps, "/acme/keyscope.txt")
		}

		// Explicit collaborator with a matching slice-scoped key still works (no regression).
		if _, err := h.Changeset.AddChangesetCollaborator(aliceAuthorCtx, &corev1.AddChangesetCollaboratorRequest{
			ChangesetId: cs.Id,
			Username:    "alice-writer",
		}); err != nil {
			t.Fatalf("AddChangesetCollaborator: %v", err)
		}
		if _, err := pushEdit(authCtxForSecret(sliceScoped.Secret), aliceWriterCtx, homeRef, cs.Id, ps.Id, "/acme/keyscope.txt", "explicit collab ok\n"); err != nil {
			t.Fatalf("explicit collaborator with slice-scoped key: %v", err)
		}
	})

	t.Run("human_authored_changeset_and_approval_invariants_preserved", func(t *testing.T) {
		headRef, err := h.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
		if err != nil {
			t.Fatal(err)
		}
		// Human controller authors a changeset: her own unrestricted writer agent MUST be denied.
		humanCS, humanPS := createStandaloneChangesetWithPatchsetForSlice(t, aliceCtx, h, homeRef, headRef.CommitId, "human work", "/acme/human.txt", "v1\n")
		assertAllMutationsDenied(t, "agent on own controller human cs", aliceWriterCtx, aliceWriterCtx, homeRef, humanCS, humanPS, "/acme/human.txt")

		// Human-created stack also denies agent mutations.
		humanStack, err := h.Stack.CreateStack(aliceCtx, &corev1.CreateStackRequest{
			AuthoringSlice: homeRef,
			BaseCommitId:   headRef.CommitId,
			Title:          "human stack",
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.Stack.AddStackEntry(aliceWriterCtx, &corev1.AddStackEntryRequest{StackId: humanStack.Id, Title: "agent intrude"})
		wantCode(t, err, codes.PermissionDenied, "agent AddStackEntry on human controller stack")

		// After an agent hands off its changeset to its human controller, neither agent owns it anymore.
		agentCS, agentPS := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, homeRef, headRef.CommitId, "hand to human", "/acme/handhuman.txt", "v1\n")
		if _, err := h.Changeset.HandoffChangeset(aliceAuthorCtx, &corev1.HandoffChangesetRequest{
			ChangesetId: agentCS.Id,
			Username:    "alice-ctrl",
		}); err != nil {
			t.Fatalf("HandoffChangeset to human: %v", err)
		}
		assertAllMutationsDenied(t, "previous agent after handoff to human", aliceAuthorCtx, aliceAuthorCtx, homeRef, agentCS, agentPS, "/acme/handhuman.txt")
		assertAllMutationsDenied(t, "sibling agent after handoff to human", aliceWriterCtx, aliceWriterCtx, homeRef, agentCS, agentPS, "/acme/handhuman.txt")

		// Same-controller sibling writer agent STILL cannot self-approve to satisfy required_approvals.
		gatedCS, gatedPS := createStandaloneChangesetWithPatchsetForSlice(t, aliceAuthorCtx, h, gatedSlice.Ref, headRef.CommitId, "gated work", "/acme/gated/file.txt", "v1\n")
		if _, err := h.Changeset.ApproveChangeset(aliceWriterCtx, &corev1.ApproveChangesetRequest{ChangesetId: gatedCS.Id}); err != nil {
			t.Fatalf("ApproveChangeset: %v", err)
		}
		_, err = h.Changeset.SubmitChangeset(aliceWriterCtx, &corev1.SubmitChangesetRequest{
			ChangesetId:               gatedCS.Id,
			ExpectedCurrentPatchsetId: gatedPS.Id,
		})
		wantCode(t, err, codes.FailedPrecondition, "same-controller agent approval must not satisfy required_approvals")
	})

	_ = aliceNonMember
}

func TestSameControllerAgentCannotManuallyPassRequiredCheck(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	h.Auth.AgentSignupEnabled = true

	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice_ci", "alice-ci@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, aliceID, "alice-ci"); err != nil {
		t.Fatal(err)
	}
	mem.AddAccountRole(aliceID, "acme", "admin")
	h.Auth.ClerkUsers = fakeClerkUsers{emails: map[string][]string{"clerk_alice_ci": {"alice-ci@example.com"}}}
	aliceCtx := authctx.WithSubjectID(ctx, aliceID)

	registerClaimed := func(username string) (*corev1.RegisterAgentResponse, context.Context) {
		t.Helper()
		reg, err := h.Auth.RegisterAgent(ctx, &corev1.RegisterAgentRequest{Username: username, OwnerEmail: "alice-ci@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Auth.AcceptClaim(aliceCtx, &corev1.AcceptClaimRequest{AgentSubjectId: reg.SubjectId}); err != nil {
			t.Fatal(err)
		}
		p, err := mem.Auth.AuthenticateToken(ctx, reg.ApiKey)
		if err != nil {
			t.Fatal(err)
		}
		mem.AddAccountRole(reg.SubjectId, "acme", "writer")
		return reg, authctx.WithPrincipal(ctx, *p)
	}

	_, authorCtx := registerClaimed("ci-author")
	_, siblingCtx := registerClaimed("ci-sibling")

	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	putV2CheckConfig(t, mem, "cmt_acme_cfg", "/acme/.gitslice/config.yaml", "version: 2\nchecks:\n  unit:\n    required: true\n    container:\n      image: alpine\n    run: \"echo ok\"\n")
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{SubjectID: aliceID, Account: "acme", Name: "ci-runner", Runtime: workflowRunnerRuntime})
	if err != nil {
		t.Fatal(err)
	}
	homeSlice, err := mem.Slices.Resolve(ctx, homeRef)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Runners.SetSliceRunnerPool(ctx, homeSlice.Id, []string{runner.Id}); err != nil {
		t.Fatal(err)
	}

	ref, err := h.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, _ := createStandaloneChangesetWithPatchsetForSlice(t, authorCtx, h, homeRef, ref.CommitId, "code change", "/acme/app.go", "package app\n")
	_, err = h.Check.ReportCheck(siblingCtx, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.Id,
		CheckKey:    "unit",
		Status:      "passed",
	})
	wantCode(t, err, codes.PermissionDenied, "same-controller sibling agent ReportCheck pass on required workflow-owned check")
}

func TestLookupControllerRelation(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	h.Auth.AgentSignupEnabled = true

	aliceID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_rel_alice", "rel-alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	bobID, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_rel_bob", "rel-bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	h.Auth.ClerkUsers = fakeClerkUsers{emails: map[string][]string{
		"clerk_rel_alice": {"rel-alice@example.com"},
		"clerk_rel_bob":   {"rel-bob@example.com"},
	}}
	aliceCtx := authctx.WithSubjectID(ctx, aliceID)
	bobCtx := authctx.WithSubjectID(ctx, bobID)

	reg := func(name, email string, claimer context.Context) string {
		r, err := h.Auth.RegisterAgent(ctx, &corev1.RegisterAgentRequest{Username: name, OwnerEmail: email})
		if err != nil {
			t.Fatal(err)
		}
		if claimer != nil {
			if _, err := h.Auth.AcceptClaim(claimer, &corev1.AcceptClaimRequest{AgentSubjectId: r.SubjectId}); err != nil {
				t.Fatal(err)
			}
		}
		return r.SubjectId
	}

	a1 := reg("rel-a1", "rel-alice@example.com", aliceCtx)
	a2 := reg("rel-a2", "rel-alice@example.com", aliceCtx)
	b1 := reg("rel-b1", "rel-bob@example.com", bobCtx)
	u1 := reg("rel-u1", "rel-alice@example.com", nil)
	u2 := reg("rel-u2", "rel-alice@example.com", nil)

	tests := []struct {
		name         string
		actor        string
		target       string
		wantCtrl     bool
		wantSameCtrl bool
	}{
		{"same subject", a1, a1, false, false},
		{"empty actor", "", a1, false, false},
		{"empty target", a1, "", false, false},
		{"missing target", a1, "subject_missing", false, false},
		{"human controls own agent", aliceID, a1, true, false},
		{"agent does not control own human", a1, aliceID, false, false},
		{"human and other human", aliceID, bobID, false, false},
		{"human and other human agent", aliceID, b1, false, false},
		{"same-controller claimed agents", a1, a2, false, true},
		{"different-controller claimed agents", a1, b1, false, false},
		{"unclaimed and unclaimed", u1, u2, false, false},
		{"claimed and unclaimed", a1, u1, false, false},
		{"unclaimed and claimed", u1, a1, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotCtrl, gotSame, err := lookupControllerRelation(ctx, mem.Auth, tc.actor, tc.target)
			if err != nil {
				t.Fatalf("lookupControllerRelation: %v", err)
			}
			if gotCtrl != tc.wantCtrl || gotSame != tc.wantSameCtrl {
				t.Fatalf("lookupControllerRelation(%q, %q) = (ctrl=%v, same=%v), want (ctrl=%v, same=%v)",
					tc.actor, tc.target, gotCtrl, gotSame, tc.wantCtrl, tc.wantSameCtrl)
			}
		})
	}
}
