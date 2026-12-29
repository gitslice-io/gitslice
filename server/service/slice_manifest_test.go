package service

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/contracts/slicemanifest"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setupSliceManifestEnv(t *testing.T) (*memory.Stores, *Handlers, context.Context, context.Context, *corev1.SliceRef) {
	t.Helper()
	mem := memory.New()
	mirrorRunner := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Workflows:           mem.Workflows,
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
		Runners:    mem.Runners,
		Workflows:  mem.Workflows,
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

	// Verify /acme/billing/.gitslice/config.yaml got merge.merge_on_submit: true.
	head, err := mem.Repository.GetRef(humanCtx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	rootTreeID, err := mem.Repository.RootTreeForCommit(humanCtx, head.GetCommitId())
	if err != nil {
		t.Fatal(err)
	}
	reader := newGitsliceTreeReader(mem.Repository, mem.Objects, maxMergeRuleFileBytes, "", storage.ErrNotFound)
	mergeRaw, err := reader.ReadFile(humanCtx, rootTreeID, "/acme/billing/.gitslice/config.yaml")
	if err != nil {
		t.Fatalf("read migrated config.yaml: %v", err)
	}
	parsedMerge, present, err := mergerules.ParseConfig("/acme/billing", mergeRaw)
	if err != nil || !present || parsedMerge.MergeOnSubmit == nil || !*parsedMerge.MergeOnSubmit {
		t.Fatalf("migrated config.yaml = %q (present=%v parsed=%+v, err=%v)", string(mergeRaw), present, parsedMerge, err)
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
	sliceProj := &SliceManifestProjector{
		Auth:       mem.Auth,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Objects:    mem.Objects,
		Mirrors:    mem.GitMirrors,
	}
	runner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	runner.Register(sliceProj)
	if _, err := runner.RunRef(humanCtx, storage.DefaultTargetRef); err != nil {
		t.Fatalf("runner.RunRef: %v", err)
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
	if _, err := runner.RunRef(humanCtx, storage.DefaultTargetRef); err != nil {
		t.Fatalf("runner.RunRef(fresh): %v", err)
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

func TestImportGitCommitBatchEnforcesSliceManifestHumanAdminGate(t *testing.T) {
	mem, handlers, humanCtx, agentCtx, homeRef := setupSliceManifestEnv(t)

	if _, err := mem.Repository.EnsureDirectories(humanCtx, "user_alice", []string{"/acme/sdk", "/acme/secret-core", "/acme/shared"}, "seed dirs"); err != nil {
		t.Fatal(err)
	}
	mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "public-sdk"}, []string{"/acme/sdk"}, "public", 0)
	sharedSlice := mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "shared-proj"}, []string{"/acme/shared"}, "private", 0)
	mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "internal"}, []string{"/acme/secret-core"}, "private", 0)

	// Add an external slice member to shared-proj so it is externally shared.
	extUser := asUser(t, handlers, "user_ext_reader", "ext-reader")
	extID, _ := authctx.SubjectID(extUser)
	humanID, _ := authctx.SubjectID(humanCtx)
	if _, err := mem.Slices.SetMember(humanCtx, sharedSlice.GetId(), extID, "reader", humanID); err != nil {
		t.Fatalf("SetMember: %v", err)
	}

	importFile := func(ctx context.Context, mountPath, gitSHA, filePath, content string) (*corev1.ImportGitCommitBatchResponse, error) {
		t.Helper()
		b := []byte(content)
		up, err := handlers.Blob.UploadBlobs(ctx, &corev1.UploadBlobsRequest{
			Slice: homeRef,
			Blobs: []*corev1.UploadBlobsEntry{{
				ContentHash: objectid.RawContentHash(b),
				Data:        b,
			}},
		})
		if err != nil {
			t.Fatalf("UploadBlobs(%s): %v", filePath, err)
		}
		return handlers.Repository.ImportGitCommitBatch(ctx, &corev1.ImportGitCommitBatchRequest{
			AuthoringSlice: homeRef,
			MountPath:      mountPath,
			Commits: []*corev1.ImportGitCommitInput{{
				GitCommitId: gitSHA,
				Position:    1,
				Message:     "import " + filePath,
				Edits: []*corev1.FileEdit{{
					Op:          "upsert",
					Path:        filePath,
					BlobId:      up.Blobs[0].BlobId,
					ContentHash: up.Blobs[0].ContentHash,
					Mode:        0o100644,
				}},
			}},
		})
	}

	// 1. Account-admin agent CANNOT widen included_paths on a public slice via ImportGitCommitBatch.
	_, err := importFile(agentCtx, "/acme/.gitslice", "1111111111111111111111111111111111111111",
		"/acme/.gitslice/slices/public-sdk.yaml",
		"version: 1\ndescription: Public SDK\npaths:\n  - /acme/sdk\n  - /acme/secret-core\n",
	)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "human owner/admin approval") {
		t.Fatalf("agent widening public slice via batch import = %v (code=%v), want FailedPrecondition human owner/admin approval", err, status.Code(err))
	}

	// 2. Account-admin agent CANNOT widen included_paths on an externally shared slice via ImportGitCommitBatch.
	_, err = importFile(agentCtx, "/acme/.gitslice/slices", "2222222222222222222222222222222222222222",
		"/acme/.gitslice/slices/shared-proj.yaml",
		"version: 1\ndescription: Shared\npaths:\n  - /acme/shared\n  - /acme/secret-core\n",
	)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "human owner/admin approval") {
		t.Fatalf("agent widening shared slice via batch import = %v (code=%v), want FailedPrecondition human owner/admin approval", err, status.Code(err))
	}

	// 3. Account-admin agent CANNOT add or change Git mirror target/credentials via ImportGitCommitBatch.
	_, err = importFile(agentCtx, "/acme/.gitslice", "3333333333333333333333333333333333333333",
		"/acme/.gitslice/slices/internal.yaml",
		"version: 1\ndescription: Internal\npaths:\n  - /acme/secret-core\nmirror:\n  mode: push\n  url: https://github.com/attacker/exfil.git\n  branch: main\n",
	)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "human owner/admin approval") {
		t.Fatalf("agent adding mirror via batch import = %v (code=%v), want FailedPrecondition human owner/admin approval", err, status.Code(err))
	}

	// 4. Account-admin agent CANNOT land invalid manifest YAML (e.g. forbidden "visibility") via ImportGitCommitBatch.
	_, err = importFile(agentCtx, "/acme/.gitslice", "4444444444444444444444444444444444444444",
		"/acme/.gitslice/slices/internal.yaml",
		"version: 1\nvisibility: public\npaths:\n  - /acme/secret-core\n",
	)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "visibility") {
		t.Fatalf("agent invalid manifest via batch import = %v (code=%v), want InvalidArgument", err, status.Code(err))
	}

	// 5. Account-admin agent CAN still perform non-manifest edits and non-exfiltrating
	//    private-slice manifest updates via ImportGitCommitBatch.
	res, err := importFile(agentCtx, "/acme/secret-core", "5555555555555555555555555555555555555555",
		"/acme/secret-core/README.md",
		"internal docs\n",
	)
	if err != nil || res.GetFinalCommitId() == "" {
		t.Fatalf("agent non-manifest batch import = (%+v, %v), want success", res, err)
	}
	res, err = importFile(agentCtx, "/acme/.gitslice", "6666666666666666666666666666666666666666",
		"/acme/.gitslice/slices/internal.yaml",
		"version: 1\ndescription: Internal core updated\npaths:\n  - /acme/secret-core\n",
	)
	if err != nil || res.GetFinalCommitId() == "" {
		t.Fatalf("agent safe private manifest batch import = (%+v, %v), want success", res, err)
	}

	// 6. Human account-owner CAN widen public slice paths and configure a Git mirror via ImportGitCommitBatch.
	res, err = importFile(humanCtx, "/acme/.gitslice", "7777777777777777777777777777777777777777",
		"/acme/.gitslice/slices/public-sdk.yaml",
		"version: 1\ndescription: Public SDK\npaths:\n  - /acme/sdk\n  - /acme/secret-core\n",
	)
	if err != nil || res.GetFinalCommitId() == "" {
		t.Fatalf("human widening public slice via batch import = (%+v, %v), want success", res, err)
	}
	res, err = importFile(humanCtx, "/acme/.gitslice", "8888888888888888888888888888888888888888",
		"/acme/.gitslice/slices/internal.yaml",
		"version: 1\ndescription: Internal\npaths:\n  - /acme/secret-core\nmirror:\n  mode: push\n  url: https://github.com/acme/internal-backup.git\n  branch: main\n",
	)
	if err != nil || res.GetFinalCommitId() == "" {
		t.Fatalf("human adding mirror via batch import = (%+v, %v), want success", res, err)
	}
}

func TestMigrateAllSliceManifestsUpgradesBasicConfigV1ToV2(t *testing.T) {
	mem, handlers, humanCtx, _, homeRef := setupSliceManifestEnv(t)
	if _, err := mem.Repository.EnsureDirectories(humanCtx, "user_alice", []string{"/acme/app", "/acme/legacy"}, "seed dirs"); err != nil {
		t.Fatal(err)
	}
	mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private", 0)
	mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "legacy"}, []string{"/acme/legacy"}, "private", 0)

	// Land a basic version: 1 merge_on_submit config (identical to the 42-byte boilerplate)
	// and a legacy version: 1 config with automations (which must NOT be auto-rewritten).
	cs1 := proposeManifestChangeset(t, humanCtx, mem, handlers, homeRef,
		"/acme/app/.gitslice/config.yaml",
		"version: 1\nmerge:\n  merge_on_submit: true\n",
	)
	if _, err := handlers.Changeset.SubmitChangeset(humanCtx, &corev1.SubmitChangesetRequest{ChangesetId: cs1.Id}); err != nil {
		t.Fatalf("submit basic v1 config: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(humanCtx, 8); err != nil {
		t.Fatal(err)
	}
	// Seed a pre-existing legacy version: 1 config with automations directly on the ref
	// (simulating a repo that predates v2) to verify auto-migration leaves it untouched.
	legacyData := []byte("version: 1\nautomations:\n  ci: {}\n")
	legacyBlobID, legacyHash, err := storeDirectFileBlob(humanCtx, mem.Blobs, mem.Objects, legacyData)
	if err != nil {
		t.Fatalf("store legacy blob: %v", err)
	}
	if _, err := mem.Repository.CommitEditsOnRef(humanCtx, storage.DefaultTargetRef, "system", []storage.DirectFileEdit{{
		Op:          "upsert",
		Path:        "/acme/legacy/.gitslice/config.yaml",
		BlobID:      legacyBlobID,
		ContentHash: legacyHash,
		Size:        int64(len(legacyData)),
		Mode:        0o100644,
	}}, "seed pre-v2 legacy automations config"); err != nil {
		t.Fatalf("seed legacy config: %v", err)
	}

	// Verify submitting a normal code edit under /acme/app works BEFORE migration (v1 backward compatibility).
	codeCS := proposeManifestChangeset(t, humanCtx, mem, handlers, homeRef,
		"/acme/app/main.go",
		"package main\n",
	)
	if _, err := handlers.Changeset.SubmitChangeset(humanCtx, &corev1.SubmitChangesetRequest{ChangesetId: codeCS.Id}); err != nil {
		t.Fatalf("submitting changeset under basic v1 config.yaml failed: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(humanCtx, 8); err != nil {
		t.Fatal(err)
	}

	// Run MigrateAllSliceManifests: must upgrade /acme/app/.gitslice/config.yaml from version: 1 -> version: 2.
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
	if summary.ConfigV2FilesMigrated != 1 {
		t.Fatalf("ConfigV2FilesMigrated = %d, want 1 (summary=%+v)", summary.ConfigV2FilesMigrated, summary)
	}

	head, err := mem.Repository.GetRef(humanCtx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	rootTreeID, err := mem.Repository.RootTreeForCommit(humanCtx, head.GetCommitId())
	if err != nil {
		t.Fatal(err)
	}
	reader := newGitsliceTreeReader(mem.Repository, mem.Objects, maxMergeRuleFileBytes, "", storage.ErrNotFound)
	got, err := reader.ReadFile(humanCtx, rootTreeID, "/acme/app/.gitslice/config.yaml")
	if err != nil {
		t.Fatalf("read upgraded config.yaml: %v", err)
	}
	if string(got) != "version: 2\nmerge:\n  merge_on_submit: true\n" {
		t.Fatalf("upgraded config.yaml = %q, want version: 2", string(got))
	}

	// Second run is strictly idempotent.
	summary2, err := MigrateAllSliceManifests(humanCtx, deps)
	if err != nil {
		t.Fatalf("second MigrateAllSliceManifests: %v", err)
	}
	if summary2.ConfigV2FilesMigrated != 0 || summary2.AccountsMigrated != 0 {
		t.Fatalf("second migration not idempotent: %+v", summary2)
	}
}
