package service

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
)

func TestAPIKeyCapabilityLeasesWritePathsAndQuota(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newMemoryHandlers()

	owner, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_alice", "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, owner, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.CreateOrganization(ctx, "org", []string{owner}, owner); err != nil {
		t.Fatal(err)
	}
	slice, err := mem.Slices.Create(ctx, owner, &corev1.SliceRef{Account: "org", Slice: "app"}, []string{"/org/app"}, "private", 0)
	if err != nil {
		t.Fatal(err)
	}
	sliceRef := slice.GetRef()

	ownerCtx := authctx.WithSubjectID(ctx, owner)
	authCtxForSecret := func(secret string) context.Context {
		p, err := mem.Auth.AuthenticateToken(ctx, secret)
		if err != nil {
			t.Fatalf("AuthenticateToken: %v", err)
		}
		return authctx.WithPrincipal(ctx, *p)
	}

	uploadBlob := func(callCtx context.Context, data []byte) *corev1.UploadBlobResponse {
		t.Helper()
		b, err := handlers.Blob.UploadBlob(callCtx, &corev1.UploadBlobRequest{
			Data:  data,
			Slice: sliceRef,
		})
		if err != nil {
			t.Fatalf("UploadBlob: %v", err)
		}
		return b
	}
	createCS := func(callCtx context.Context, title string) *corev1.Changeset {
		t.Helper()
		cs, err := handlers.Changeset.CreateChangeset(callCtx, &corev1.CreateChangesetRequest{
			AuthoringSlice: sliceRef,
			Title:          title,
		})
		if err != nil {
			t.Fatalf("CreateChangeset(%q): %v", title, err)
		}
		return cs
	}

	// Seed baseline files under /org/app/src and /org/app/secret.
	seedSrcBlob := uploadBlob(ownerCtx, []byte("package src\n"))
	seedSecretBlob := uploadBlob(ownerCtx, []byte("top secret\n"))
	seedCS := createCS(ownerCtx, "seed files")
	seedPS, err := handlers.Changeset.UpdateChangeset(ownerCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: seedCS.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/org/app/src/a.go", BlobId: seedSrcBlob.BlobId, ContentHash: seedSrcBlob.ContentHash, Mode: 0o100644},
			{Op: "upsert", Path: "/org/app/secret/key.txt", BlobId: seedSecretBlob.BlobId, ContentHash: seedSecretBlob.ContentHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("seed UpdateChangeset: %v", err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ownerCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               seedCS.Id,
		ExpectedCurrentPatchsetId: seedPS.Id,
	}); err != nil {
		t.Fatalf("seed SubmitChangeset: %v", err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 16); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}

	// Validation: relative write_path without a single --slice must fail.
	if _, err := handlers.Auth.CreateApiKey(ownerCtx, &corev1.CreateApiKeyRequest{
		Name:       "bad-rel",
		WritePaths: []string{"src/**"},
	}); err == nil {
		t.Fatal("expected relative write_path without slice to fail")
	} else {
		wantCode(t, err, codes.InvalidArgument, "relative write_path without slice")
	}
	// Negative max_changesets must fail.
	if _, err := handlers.Auth.CreateApiKey(ownerCtx, &corev1.CreateApiKeyRequest{
		Name:          "bad-quota",
		MaxChangesets: -1,
	}); err == nil {
		t.Fatal("expected negative max_changesets to fail")
	} else {
		wantCode(t, err, codes.InvalidArgument, "negative max_changesets")
	}

	// Mint a path-scoped + quota-capped lease key using single-slice-relative glob.
	leaseResp, err := handlers.Auth.CreateApiKey(ownerCtx, &corev1.CreateApiKeyRequest{
		Name:             "task-lease",
		Slices:           []string{"org/app"},
		WritePaths:       []string{"src/**"},
		MaxChangesets:    2,
		MaxRole:          "writer",
		ExpiresInSeconds: 3600,
		Purpose:          "fix-auth",
	})
	if err != nil {
		t.Fatalf("CreateApiKey lease: %v", err)
	}
	if len(leaseResp.Key.WritePaths) != 1 || leaseResp.Key.WritePaths[0] != "/org/app/src/**" {
		t.Fatalf("lease WritePaths = %v, want [/org/app/src/**]", leaseResp.Key.WritePaths)
	}
	if leaseResp.Key.MaxChangesets != 2 || leaseResp.Key.ChangesetsUsed != 0 || leaseResp.Key.DelegatorSubjectId != owner {
		t.Fatalf("lease metadata = %+v", leaseResp.Key)
	}
	leaseCtx := authCtxForSecret(leaseResp.Secret)

	// 1) CreateChangeset #1 succeeds (changesets_used -> 1).
	cs1, err := handlers.Changeset.CreateChangeset(leaseCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "allowed change",
	})
	if err != nil {
		t.Fatalf("CreateChangeset #1: %v", err)
	}

	// UpdateChangeset with allowed path succeeds.
	newBlob := uploadBlob(leaseCtx, []byte("package src\n// updated\n"))
	if _, err := handlers.Changeset.UpdateChangeset(leaseCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: cs1.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/org/app/src/a.go", BlobId: newBlob.BlobId, ContentHash: newBlob.ContentHash, Mode: 0o100644},
		},
	}); err != nil {
		t.Fatalf("UpdateChangeset allowed path: %v", err)
	}

	// UpdateChangeset with disallowed path fails with PermissionDenied.
	if _, err := handlers.Changeset.UpdateChangeset(leaseCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: cs1.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/org/app/secret/key.txt", BlobId: newBlob.BlobId, ContentHash: newBlob.ContentHash, Mode: 0o100644},
		},
	}); err == nil {
		t.Fatal("expected disallowed path upsert to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "disallowed path upsert")
	}

	// Rename with OldPath outside glob and Path inside glob fails with PermissionDenied.
	if _, err := handlers.Changeset.UpdateChangeset(leaseCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: cs1.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "rename", OldPath: "/org/app/secret/key.txt", Path: "/org/app/src/stolen.txt"},
		},
	}); err == nil {
		t.Fatal("expected rename with OldPath outside glob to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "rename OldPath outside glob")
	}

	// Rename with OldPath inside glob and Path outside glob fails with PermissionDenied.
	if _, err := handlers.Changeset.UpdateChangeset(leaseCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: cs1.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "rename", OldPath: "/org/app/src/a.go", Path: "/org/app/secret/moved.go"},
		},
	}); err == nil {
		t.Fatal("expected rename with Path outside glob to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "rename Path outside glob")
	}

	// Copy with OldPath outside glob fails with PermissionDenied.
	if _, err := handlers.Changeset.UpdateChangeset(leaseCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: cs1.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "copy", OldPath: "/org/app/secret/key.txt", Path: "/org/app/src/copied.txt"},
		},
	}); err == nil {
		t.Fatal("expected copy with OldPath outside glob to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "copy OldPath outside glob")
	}

	// CopyPath / MovePath with disallowed source or destination fail with PermissionDenied.
	if _, err := handlers.Changeset.CopyPath(leaseCtx, &corev1.CopyPathRequest{
		Slice:           sliceRef,
		SourcePath:      "/org/app/secret/key.txt",
		DestinationPath: "/org/app/src/copied.txt",
	}); err == nil {
		t.Fatal("expected CopyPath with source outside glob to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "CopyPath source outside glob")
	}
	if _, err := handlers.Changeset.MovePath(leaseCtx, &corev1.MovePathRequest{
		Slice:           sliceRef,
		SourcePath:      "/org/app/src/a.go",
		DestinationPath: "/org/app/secret/moved.go",
	}); err == nil {
		t.Fatal("expected MovePath with destination outside glob to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "MovePath destination outside glob")
	}

	// Submitting an owner-authored changeset touching a path outside write_paths fails.
	ownerDraft := createCS(ownerCtx, "owner secret edit")
	ownerDraftPS, err := handlers.Changeset.UpdateChangeset(ownerCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: ownerDraft.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/org/app/secret/key.txt", BlobId: newBlob.BlobId, ContentHash: newBlob.ContentHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("ownerDraft UpdateChangeset: %v", err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(leaseCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               ownerDraft.Id,
		ExpectedCurrentPatchsetId: ownerDraftPS.Id,
	}); err == nil {
		t.Fatal("expected lease key to be blocked from submitting changeset outside write_paths")
	} else {
		wantCode(t, err, codes.PermissionDenied, "SubmitChangeset outside write_paths")
	}

	// Direct git import is blocked under path-scoped/quota-capped lease keys.
	if _, err := handlers.Repository.BeginGitImport(leaseCtx, &corev1.BeginGitImportRequest{
		AuthoringSlice: sliceRef,
		MountPath:      "/org/app/src",
		Source:         "https://example.com/repo.git",
	}); err == nil {
		t.Fatal("expected BeginGitImport to be rejected for lease key")
	} else {
		wantCode(t, err, codes.PermissionDenied, "BeginGitImport under lease key")
	}

	// Child-key attenuation:
	// Parent has remaining quota 1 (used 1/2) and write_paths [/org/app/src/**].
	// Attempt to widen write_paths must fail.
	if _, err := handlers.Auth.CreateApiKey(leaseCtx, &corev1.CreateApiKeyRequest{
		Name:       "child-wide-path",
		WritePaths: []string{"/org/app/**"},
	}); err == nil {
		t.Fatal("expected widening child write_paths to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "child widening write_paths")
	}
	// Attempt to exceed remaining quota (1) must fail.
	if _, err := handlers.Auth.CreateApiKey(leaseCtx, &corev1.CreateApiKeyRequest{
		Name:          "child-wide-quota",
		MaxChangesets: 2,
	}); err == nil {
		t.Fatal("expected child max_changesets > parent remaining to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "child widening max_changesets")
	}

	// Narrowing child succeeds and inherits remaining quota (1).
	childResp, err := handlers.Auth.CreateApiKey(leaseCtx, &corev1.CreateApiKeyRequest{
		Name:       "child-narrow",
		WritePaths: []string{"/org/app/src/*.go"},
	})
	if err != nil {
		t.Fatalf("child CreateApiKey: %v", err)
	}
	if childResp.Key.MaxChangesets != 1 || len(childResp.Key.WritePaths) != 1 || childResp.Key.WritePaths[0] != "/org/app/src/*.go" {
		t.Fatalf("child key metadata = %+v", childResp.Key)
	}
	childCtx := authCtxForSecret(childResp.Secret)

	// Child creates a stack and adds entry #2 via AddStackEntry (consumes child 1/1 and parent 2/2).
	stack, err := handlers.Stack.CreateStack(childCtx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		Title:          "child stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	if _, err := handlers.Stack.AddStackEntry(childCtx, &corev1.AddStackEntryRequest{
		StackId: stack.Id,
		Title:   "entry 1",
	}); err != nil {
		t.Fatalf("AddStackEntry #1: %v", err)
	}

	// Both child AND parent quotas are now exhausted: further AddStackEntry and CreateChangeset fail!
	if _, err := handlers.Stack.AddStackEntry(childCtx, &corev1.AddStackEntryRequest{
		StackId: stack.Id,
		Title:   "entry 2 over quota",
	}); err == nil {
		t.Fatal("expected AddStackEntry over child quota to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "AddStackEntry over child quota")
	}
	if _, err := handlers.Changeset.CreateChangeset(leaseCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "parent over quota",
	}); err == nil {
		t.Fatal("expected CreateChangeset over parent quota to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "CreateChangeset over parent quota")
	}
	// Parent with exhausted quota cannot mint a new child key.
	if _, err := handlers.Auth.CreateApiKey(leaseCtx, &corev1.CreateApiKeyRequest{
		Name: "child-after-exhaust",
	}); err == nil {
		t.Fatal("expected minting child from exhausted parent to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "minting child from exhausted parent")
	}

	// Verify ListApiKeys reflects changesets_used accurately.
	listed, err := handlers.Auth.ListApiKeys(ownerCtx, &corev1.ListApiKeysRequest{})
	if err != nil {
		t.Fatalf("ListApiKeys: %v", err)
	}
	foundParent, foundChild := false, false
	for _, k := range listed.Keys {
		if k.Id == leaseResp.Key.Id {
			foundParent = true
			if k.ChangesetsUsed != 2 || k.MaxChangesets != 2 {
				t.Fatalf("parent quota = %d/%d, want 2/2", k.ChangesetsUsed, k.MaxChangesets)
			}
		}
		if k.Id == childResp.Key.Id {
			foundChild = true
			if k.ChangesetsUsed != 1 || k.MaxChangesets != 1 {
				t.Fatalf("child quota = %d/%d, want 1/1", k.ChangesetsUsed, k.MaxChangesets)
			}
		}
	}
	if !foundParent || !foundChild {
		t.Fatalf("missing keys in ListApiKeys: parent=%v child=%v", foundParent, foundChild)
	}

	// Failed CreateChangeset refunds quota so valid call still succeeds.
	refundKey, err := handlers.Auth.CreateApiKey(ownerCtx, &corev1.CreateApiKeyRequest{
		Name:          "refund-test",
		Slices:        []string{"org/app"},
		MaxChangesets: 1,
	})
	if err != nil {
		t.Fatalf("CreateApiKey refund-test: %v", err)
	}
	refundCtx := authCtxForSecret(refundKey.Secret)
	refundStack, err := handlers.Stack.CreateStack(refundCtx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		Title:          "refund stack",
	})
	if err != nil {
		t.Fatalf("CreateStack refund: %v", err)
	}
	// Nonexistent ParentChangesetId fails inside Changesets.Create and must refund quota.
	if _, err := handlers.Changeset.CreateChangeset(refundCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice:    sliceRef,
		StackId:           refundStack.Id,
		ParentChangesetId: "cs_nonexistent",
		Title:             "bad parent",
	}); err == nil {
		t.Fatal("expected bad parent changeset to fail")
	}
	// Now valid CreateChangeset succeeds using the single refunded slot.
	if _, err := handlers.Changeset.CreateChangeset(refundCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "valid after refund",
	}); err != nil {
		t.Fatalf("CreateChangeset after refund: %v", err)
	}
	// Second valid CreateChangeset is now rejected.
	if _, err := handlers.Changeset.CreateChangeset(refundCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "second after refund",
	}); err == nil {
		t.Fatal("expected second CreateChangeset to exhaust quota")
	} else {
		wantCode(t, err, codes.PermissionDenied, "quota exhausted after single valid create")
	}
}

func TestAPIKeyWritePathsBlocksDirectoryExpansionAndCollaboratorBypass(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newMemoryHandlers()

	owner, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_owner", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, owner, "owner"); err != nil {
		t.Fatal(err)
	}
	collab, err := mem.Auth.EnsureExternalSubject(ctx, storage.ProviderClerk, "clerk_collab", "collab@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Auth.ChooseUsername(ctx, collab, "collab"); err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.CreateOrganization(ctx, "orgdir", []string{owner}, owner); err != nil {
		t.Fatal(err)
	}
	if err := mem.Auth.SetAccountMemberRole(ctx, "orgdir", collab, "writer"); err != nil {
		t.Fatal(err)
	}
	slice, err := mem.Slices.Create(ctx, owner, &corev1.SliceRef{Account: "orgdir", Slice: "repo"}, []string{"/orgdir/repo"}, "private", 0)
	if err != nil {
		t.Fatal(err)
	}
	sliceRef := slice.GetRef()

	ownerCtx := authctx.WithSubjectID(ctx, owner)
	authCtxForSecret := func(secret string) context.Context {
		p, err := mem.Auth.AuthenticateToken(ctx, secret)
		if err != nil {
			t.Fatalf("AuthenticateToken: %v", err)
		}
		return authctx.WithPrincipal(ctx, *p)
	}

	uploadBlob := func(callCtx context.Context, data []byte) *corev1.UploadBlobResponse {
		t.Helper()
		b, err := handlers.Blob.UploadBlob(callCtx, &corev1.UploadBlobRequest{Data: data, Slice: sliceRef})
		if err != nil {
			t.Fatalf("UploadBlob: %v", err)
		}
		return b
	}

	// Seed a top-level file and a nested protected directory /orgdir/repo/secret/key.txt.
	readmeBlob := uploadBlob(ownerCtx, []byte("# repo\n"))
	secretBlob := uploadBlob(ownerCtx, []byte("prod-key\n"))
	seedCS, err := handlers.Changeset.CreateChangeset(ownerCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "seed",
	})
	if err != nil {
		t.Fatal(err)
	}
	seedPS, err := handlers.Changeset.UpdateChangeset(ownerCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: seedCS.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/orgdir/repo/README.md", BlobId: readmeBlob.BlobId, ContentHash: readmeBlob.ContentHash, Mode: 0o100644},
			{Op: "upsert", Path: "/orgdir/repo/secret/key.txt", BlobId: secretBlob.BlobId, ContentHash: secretBlob.ContentHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ownerCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               seedCS.Id,
		ExpectedCurrentPatchsetId: seedPS.Id,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 16); err != nil {
		t.Fatal(err)
	}

	// Mint a lease limited to single-level files in /orgdir/repo ("/*"), which
	// matches "/orgdir/repo/README.md" and lexically matches "/orgdir/repo/secret",
	// but MUST NOT allow deleting, renaming, or copying "/orgdir/repo/secret/key.txt".
	rootOnlyKey, err := handlers.Auth.CreateApiKey(ownerCtx, &corev1.CreateApiKeyRequest{
		Name:       "root-files-only",
		Slices:     []string{"orgdir/repo"},
		WritePaths: []string{"*"},
		MaxRole:    "writer",
	})
	if err != nil {
		t.Fatalf("CreateApiKey: %v", err)
	}
	rootOnlyCtx := authCtxForSecret(rootOnlyKey.Secret)

	cs, err := handlers.Changeset.CreateChangeset(rootOnlyCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "dir traversal attempts",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Editing a single-level file inside /orgdir/repo/* still succeeds.
	newReadme := uploadBlob(rootOnlyCtx, []byte("# updated\n"))
	if _, err := handlers.Changeset.UpdateChangeset(rootOnlyCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: cs.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/orgdir/repo/README.md", BlobId: newReadme.BlobId, ContentHash: newReadme.ContentHash, Mode: 0o100644},
		},
	}); err != nil {
		t.Fatalf("single-level upsert should succeed: %v", err)
	}

	// Directory delete of /orgdir/repo/secret must be rejected because /orgdir/repo/secret/key.txt is outside write_paths.
	if _, err := handlers.Changeset.UpdateChangeset(rootOnlyCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: cs.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "delete", Path: "/orgdir/repo/secret"},
		},
	}); err == nil {
		t.Fatal("expected directory delete outside write_paths to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "directory delete outside write_paths")
	}

	// Directory rename and copy of /orgdir/repo/secret must also be rejected.
	if _, err := handlers.Changeset.UpdateChangeset(rootOnlyCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: cs.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "rename", OldPath: "/orgdir/repo/secret", Path: "/orgdir/repo/moved"},
		},
	}); err == nil {
		t.Fatal("expected directory rename outside write_paths to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "directory rename outside write_paths")
	}
	if _, err := handlers.Changeset.UpdateChangeset(rootOnlyCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: cs.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "copy", OldPath: "/orgdir/repo/secret", Path: "/orgdir/repo/copied"},
		},
	}); err == nil {
		t.Fatal("expected directory copy outside write_paths to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "directory copy outside write_paths")
	}

	// An owner-authored changeset deleting /orgdir/repo/secret cannot be submitted,
	// handed off, or have collaborators mutated by the restricted lease key.
	ownerDirDelCS, err := handlers.Changeset.CreateChangeset(ownerCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "owner dir delete",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerDirDelPS, err := handlers.Changeset.UpdateChangeset(ownerCtx, &corev1.UpdateChangesetRequest{
		ChangesetId: ownerDirDelCS.Id,
		FileEdits: []*corev1.FileEdit{
			{Op: "delete", Path: "/orgdir/repo/secret"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(rootOnlyCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               ownerDirDelCS.Id,
		ExpectedCurrentPatchsetId: ownerDirDelPS.Id,
	}); err == nil {
		t.Fatal("expected SubmitChangeset on owner directory delete to fail under write_paths lease")
	} else {
		wantCode(t, err, codes.PermissionDenied, "SubmitChangeset directory delete outside write_paths")
	}
	if _, err := handlers.Changeset.AddChangesetCollaborator(rootOnlyCtx, &corev1.AddChangesetCollaboratorRequest{
		ChangesetId: ownerDirDelCS.Id,
		Username:    "collab",
	}); err == nil {
		t.Fatal("expected AddChangesetCollaborator on out-of-scope changeset to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "AddChangesetCollaborator outside write_paths")
	}
	if _, err := handlers.Changeset.HandoffChangeset(rootOnlyCtx, &corev1.HandoffChangesetRequest{
		ChangesetId: ownerDirDelCS.Id,
		Username:    "collab",
	}); err == nil {
		t.Fatal("expected HandoffChangeset on out-of-scope changeset to fail")
	} else {
		wantCode(t, err, codes.PermissionDenied, "HandoffChangeset outside write_paths")
	}
}
