package service

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/gitmirror"
	"gitslice.io/gitslice/internal/mergerules"
	"gitslice.io/gitslice/internal/slicemanifest"
	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func setupSliceManifestEnv(t *testing.T) (*memory.Stores, *Handlers, context.Context, context.Context, *corev1.SliceRef) {
	t.Helper()
	mem := memory.New()
	mirrorRunner := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Checks:              mem.Checks,
		Events:              mem.Events,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
	}
	handlers := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Agents:     mem.Agents,
		Checks:     mem.Checks,
	}, mem.Objects, nil, Options{
		GitMirrors:         mirrorRunner,
		AgentSignupEnabled: true,
		ClerkUsers: fakeClerkUsers{emails: map[string][]string{
			"clerk_alice": {"alice@example.com"},
		}},
	})

	bg := context.Background()
	humanID, err := mem.Auth.EnsureExternalSubject(bg, storage.ProviderClerk, "clerk_alice", "alice@example.com")
	if err != nil {
		t.Fatalf("EnsureExternalSubject: %v", err)
	}
	mem.AddAccountRole(humanID, "acme", "owner")
	reg, err := handlers.Auth.RegisterAgent(bg, &corev1.RegisterAgentRequest{
		Username:   "acme-claimed-bot",
		OwnerEmail: "alice@example.com",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	agentID := reg.GetSubjectId()
	mem.AddAccountRole(agentID, "acme", "admin")

	humanCtx := authctx.WithSubjectID(bg, humanID)
	if _, err := handlers.Auth.AcceptClaim(humanCtx, &corev1.AcceptClaimRequest{AgentSubjectId: agentID}); err != nil {
		t.Fatalf("AcceptClaim: %v", err)
	}
	agentCtx := authctx.WithSubjectID(bg, agentID)

	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	mem.PutSliceWithSubmitSettings(homeRef, []string{"/acme"}, "private", 0)
	return mem, handlers, humanCtx, agentCtx, homeRef
}

func proposeManifestChangeset(t *testing.T, ctx context.Context, mem *memory.Stores, handlers *Handlers, homeRef *corev1.SliceRef, manifestPath, content string) *corev1.Changeset {
	t.Helper()
	head, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, _ := createDraftWithEditsForHotMergeTest(t, ctx, handlers, homeRef, head.GetCommitId(), map[string]string{
		manifestPath: content,
	}, "update "+manifestPath)
	return cs
}

func TestSliceManifestSecurityGates(t *testing.T) {
	mem, handlers, humanCtx, agentCtx, homeRef := setupSliceManifestEnv(t)

	// Seed a public slice /acme/public-sdk and a private slice /acme/internal.
	if _, err := mem.Repository.EnsureDirectories(humanCtx, "user_alice", []string{"/acme/sdk", "/acme/secret-core"}, "seed dirs"); err != nil {
		t.Fatal(err)
	}
	mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "public-sdk"}, []string{"/acme/sdk"}, "public", 0)
	mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "internal"}, []string{"/acme/secret-core"}, "private", 0)

	// 1. Invalid manifest YAML (unknown field "visibility") is rejected on submit.
	badCS := proposeManifestChangeset(t, humanCtx, mem, handlers, homeRef,
		"/acme/.gitslice/slices/internal.yaml",
		"version: 1\nvisibility: public\npaths:\n  - /acme/secret-core\n",
	)
	if _, err := handlers.Changeset.SubmitChangeset(humanCtx, &corev1.SubmitChangesetRequest{ChangesetId: badCS.Id}); err == nil || !strings.Contains(err.Error(), "visibility") {
		t.Fatalf("invalid manifest submit err = %v, want unknown field error", err)
	}

	// 2. Claimed agent CAN edit description on a private slice without human approval.
	descCS := proposeManifestChangeset(t, agentCtx, mem, handlers, homeRef,
		"/acme/.gitslice/slices/internal.yaml",
		"version: 1\ndescription: Internal core library\npaths:\n  - /acme/secret-core\n",
	)
	if _, err := handlers.Changeset.SubmitChangeset(agentCtx, &corev1.SubmitChangesetRequest{ChangesetId: descCS.Id}); err != nil {
		t.Fatalf("claimed agent editing private slice description failed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(humanCtx, 8); err != nil {
		t.Fatal(err)
	}

	// 3. Claimed agent CANNOT widen paths on a PUBLIC slice without human admin approval.
	widenCS := proposeManifestChangeset(t, agentCtx, mem, handlers, homeRef,
		"/acme/.gitslice/slices/public-sdk.yaml",
		"version: 1\ndescription: Public SDK\npaths:\n  - /acme/sdk\n  - /acme/secret-core\n",
	)
	if _, err := handlers.Changeset.SubmitChangeset(agentCtx, &corev1.SubmitChangesetRequest{ChangesetId: widenCS.Id}); err == nil || !strings.Contains(err.Error(), "human owner/admin approval") {
		t.Fatalf("claimed agent widening public slice err = %v, want human approval block", err)
	}
	// Once human owner approves, submit succeeds.
	if _, err := handlers.Changeset.ApproveChangeset(humanCtx, &corev1.ApproveChangesetRequest{ChangesetId: widenCS.Id}); err != nil {
		t.Fatalf("ApproveChangeset: %v", err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(agentCtx, &corev1.SubmitChangesetRequest{ChangesetId: widenCS.Id}); err != nil {
		t.Fatalf("widening public slice after human approval failed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(humanCtx, 8); err != nil {
		t.Fatal(err)
	}

	// 4. Claimed agent CANNOT add/change mirror URL without human admin approval.
	mirrorCS := proposeManifestChangeset(t, agentCtx, mem, handlers, homeRef,
		"/acme/.gitslice/slices/internal.yaml",
		"version: 1\ndescription: Internal\npaths:\n  - /acme/secret-core\nmirror:\n  mode: push\n  url: https://github.com/acme/internal-backup.git\n  branch: main\n",
	)
	if _, err := handlers.Changeset.SubmitChangeset(agentCtx, &corev1.SubmitChangesetRequest{ChangesetId: mirrorCS.Id}); err == nil || !strings.Contains(err.Error(), "human owner/admin approval") {
		t.Fatalf("claimed agent adding mirror err = %v, want human approval block", err)
	}
	if _, err := handlers.Changeset.ApproveChangeset(humanCtx, &corev1.ApproveChangesetRequest{ChangesetId: mirrorCS.Id}); err != nil {
		t.Fatalf("ApproveChangeset(mirror): %v", err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(agentCtx, &corev1.SubmitChangesetRequest{ChangesetId: mirrorCS.Id}); err != nil {
		t.Fatalf("adding mirror after human approval failed: %v", err)
	}
}

func TestSliceManifestProjectorAndMigration(t *testing.T) {
	mem, handlers, humanCtx, _, homeRef := setupSliceManifestEnv(t)
	if _, err := mem.Repository.EnsureDirectories(humanCtx, "user_alice", []string{"/acme/billing", "/acme/shared", "/acme/fresh"}, "seed dirs"); err != nil {
		t.Fatal(err)
	}
	billing := mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "billing"}, []string{"/acme/billing"}, "public", 0)
	if _, err := mem.Slices.SetDescription(humanCtx, billing.Id, "Old desc"); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Slices.SetMergeOnSubmit(humanCtx, billing.Id, true); err != nil {
		t.Fatal(err)
	}

	// 1. Run idempotent migration across all existing slices (home + billing).
	deps := SliceManifestMigrationDeps{
		Auth:       mem.Auth,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Blobs:      mem.Blobs,
		Objects:    mem.Objects,
		Mirrors:    mem.GitMirrors,
	}
	summary, err := MigrateAllSliceManifests(humanCtx, deps)
	if err != nil {
		t.Fatalf("MigrateAllSliceManifests: %v", err)
	}
	if summary.ManifestsWritten != 3 || summary.MergeFilesUpdated != 1 || summary.AccountsMigrated != 2 {
		t.Fatalf("first migration summary = %+v, want manifests=3 merge=1 accounts=2", summary)
	}

	// Verify /acme/billing/.gitslice/merge.yaml got merge_on_submit: true.
	head, err := mem.Repository.GetRef(humanCtx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	rootTreeID, err := mem.Repository.RootTreeForCommit(humanCtx, head.GetCommitId())
	if err != nil {
		t.Fatal(err)
	}
	reader := newGitsliceTreeReader(mem.Repository, mem.Objects, maxMergeRuleFileBytes, "", storage.ErrNotFound)
	mergeRaw, err := reader.ReadFile(humanCtx, rootTreeID, "/acme/billing/.gitslice/merge.yaml")
	if err != nil {
		t.Fatalf("read migrated merge.yaml: %v", err)
	}
	parsedMerge, err := mergerules.Parse("/acme/billing", mergeRaw)
	if err != nil || parsedMerge.MergeOnSubmit == nil || !*parsedMerge.MergeOnSubmit {
		t.Fatalf("migrated merge.yaml = %q (parsed=%+v, err=%v)", string(mergeRaw), parsedMerge, err)
	}

	// Running migration a second time must be a complete no-op.
	summary2, err := MigrateAllSliceManifests(humanCtx, deps)
	if err != nil {
		t.Fatalf("second MigrateAllSliceManifests: %v", err)
	}
	if summary2.ManifestsWritten != 0 || summary2.MergeFilesUpdated != 0 || summary2.AccountsMigrated != 0 || summary2.SlicesSkipped != 3 {
		t.Fatalf("second migration summary = %+v, want 0 writes and 3 skipped", summary2)
	}

	// 2. Land updated billing.yaml via changeset and run SliceManifestProjector.
	updateCS := proposeManifestChangeset(t, humanCtx, mem, handlers, homeRef,
		"/acme/.gitslice/slices/billing.yaml",
		"version: 1\ndescription: Billing + shared money\npaths:\n  - /acme/billing\n  - /acme/shared\nmirror:\n  mode: push\n  url: https://github.com/acme/billing.git\n  branch: main\n",
	)
	if _, err := handlers.Changeset.SubmitChangeset(humanCtx, &corev1.SubmitChangesetRequest{ChangesetId: updateCS.Id}); err != nil {
		t.Fatalf("submit billing manifest update: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(humanCtx, 8); err != nil {
		t.Fatal(err)
	}
	landedHead, err := mem.Repository.GetRef(humanCtx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	projector := &SliceManifestProjector{
		Auth:       mem.Auth,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Objects:    mem.Objects,
		Mirrors:    mem.GitMirrors,
	}
	if err := projector.FanOut(humanCtx, storage.Event{
		Kind:           storage.EventChangesetSubmitted,
		CommitID:       landedHead.GetCommitId(),
		ActorSubjectID: "user_alice",
	}); err != nil {
		t.Fatalf("projector.FanOut: %v", err)
	}

	updated, err := mem.Slices.Resolve(humanCtx, &corev1.SliceRef{Account: "acme", Slice: "billing"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetDescription() != "Billing + shared money" {
		t.Fatalf("projected description = %q", updated.GetDescription())
	}
	if updated.GetDefinition().GetVisibility() != "public" {
		t.Fatalf("projector clobbered visibility = %q, want public", updated.GetDefinition().GetVisibility())
	}
	if want := []string{"/acme/billing", "/acme/shared"}; !reflect.DeepEqual(updated.GetDefinition().GetIncludedPaths(), want) {
		t.Fatalf("projected paths = %v, want %v", updated.GetDefinition().GetIncludedPaths(), want)
	}
	mirror, err := mem.GitMirrors.GetGitMirror(humanCtx, updated.Id)
	if err != nil || mirror.URL != "https://github.com/acme/billing.git" {
		t.Fatalf("projected mirror = (%+v, %v)", mirror, err)
	}

	// 3. Landing a brand-new slice manifest auto-provisions the slice as private.
	newCS := proposeManifestChangeset(t, humanCtx, mem, handlers, homeRef,
		"/acme/.gitslice/slices/fresh.yaml",
		"version: 1\ndescription: Brand new slice\npaths:\n  - /acme/fresh\n",
	)
	if _, err := handlers.Changeset.SubmitChangeset(humanCtx, &corev1.SubmitChangesetRequest{ChangesetId: newCS.Id}); err != nil {
		t.Fatalf("submit fresh manifest: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(humanCtx, 8); err != nil {
		t.Fatal(err)
	}
	freshHead, err := mem.Repository.GetRef(humanCtx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	if err := projector.FanOut(humanCtx, storage.Event{
		Kind:           storage.EventChangesetSubmitted,
		CommitID:       freshHead.GetCommitId(),
		ActorSubjectID: "user_alice",
	}); err != nil {
		t.Fatalf("projector.FanOut(fresh): %v", err)
	}
	fresh, err := mem.Slices.Resolve(humanCtx, &corev1.SliceRef{Account: "acme", Slice: "fresh"})
	if err != nil {
		t.Fatalf("auto-provisioned slice not found: %v", err)
	}
	if fresh.GetDefinition().GetVisibility() != "private" || fresh.GetDescription() != "Brand new slice" {
		t.Fatalf("fresh slice = %+v, want private + description", fresh)
	}

	// 4. CreateSlice -> RenameSlice -> DeleteSlice keeps manifest file in sync.
	created, err := handlers.Slice.CreateSlice(humanCtx, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "temp"},
		IncludedPaths: []string{"/acme/tempdir"},
		Visibility:    "private",
		Description:   "Temp slice",
	})
	if err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}
	checkFileExists := func(p string, wantExists bool) {
		t.Helper()
		ref, err := mem.Repository.GetRef(humanCtx, storage.DefaultTargetRef)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := mem.Repository.RootTreeForCommit(humanCtx, ref.GetCommitId())
		if err != nil {
			t.Fatal(err)
		}
		_, err = mem.Repository.GetFileAtTree(humanCtx, rt, p)
		if wantExists && err != nil {
			t.Fatalf("expected %s to exist: %v", p, err)
		}
		if !wantExists && err == nil {
			t.Fatalf("expected %s to be deleted, but it still exists", p)
		}
	}
	checkFileExists(slicemanifest.ManifestPath("acme", "temp"), true)

	if _, err := handlers.Slice.RenameSlice(humanCtx, &corev1.RenameSliceRequest{
		Slice:   created.Ref,
		NewName: "temp-renamed",
	}); err != nil {
		t.Fatalf("RenameSlice: %v", err)
	}
	checkFileExists(slicemanifest.ManifestPath("acme", "temp"), false)
	checkFileExists(slicemanifest.ManifestPath("acme", "temp-renamed"), true)

	if _, err := handlers.Slice.DeleteSlice(humanCtx, &corev1.DeleteSliceRequest{SliceId: created.Id}); err != nil {
		t.Fatalf("DeleteSlice: %v", err)
	}
	checkFileExists(slicemanifest.ManifestPath("acme", "temp-renamed"), false)
}
