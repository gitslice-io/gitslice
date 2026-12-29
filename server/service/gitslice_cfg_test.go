package service

import (
	"context"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestPatchsetApprovedForGitsliceSecretsCatchesDirectoryCopyAndRenameIntoGitslice(t *testing.T) {
	mem, h := newMemoryHandlers()
	ownerCtx := asUser(t, h, "owner_alice", "alice")
	writerCtx := asUser(t, h, "writer_bobby", "bobby")
	writerID, _ := authctx.SubjectID(writerCtx)
	ownerID, _ := authctx.SubjectID(ownerCtx)

	if _, err := h.Auth.CreateOrganization(ownerCtx, &corev1.CreateOrganizationRequest{Slug: "secorg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.InviteAccountMember(ownerCtx, &corev1.InviteAccountMemberRequest{
		Account: "secorg", Username: "bobby", Role: "writer",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Auth.RespondToInvitation(writerCtx, &corev1.RespondToInvitationRequest{
		Account: "secorg", Accept: true,
	}); err != nil {
		t.Fatal(err)
	}

	sliceRef := &corev1.SliceRef{Account: "secorg", Slice: "home"}
	slice, err := mem.Slices.Resolve(context.Background(), sliceRef)
	if err != nil {
		t.Fatal(err)
	}

	// Seed a directory /secorg/templates/bundle containing .gitslice/config.yaml,
	// and a plain directory /secorg/scripts/hooks containing run.sh.
	data := []byte("version: 2\nchecks: {}\n")
	hash := objectid.RawContentHash(data)
	mem.PutObject(objectstore.BlobKey(hash), data)
	mem.PutCommitWithFiles("commit_sec_seed", []storage.FileEntry{
		{Path: "/secorg/templates/bundle/.gitslice/config.yaml", BlobID: objectid.BlobID(data), ContentHash: hash, Mode: 0o100644, Size: int64(len(data))},
		{Path: "/secorg/scripts/hooks/run.sh", BlobID: objectid.BlobID(data), ContentHash: hash, Mode: 0o100755, Size: int64(len(data))},
	}, []string{"/secorg/templates/bundle/.gitslice/config.yaml"})
	if err := mem.Slices.SetSliceSecret(context.Background(), slice.GetId(), "DEPLOY_KEY", "secret-val", ownerID); err != nil {
		t.Fatal(err)
	}

	// 1. Directory copy where source has nested .gitslice/config.yaml remapped to /secorg/app/.gitslice/config.yaml:
	// writer_bobby (non-admin) MUST NOT get secrets until an account admin approves or allows!
	csCopy, err := mem.Changesets.Create(context.Background(), writerID, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   "commit_sec_seed",
		Title:          "copy bundle",
	})
	if err != nil {
		t.Fatal(err)
	}
	psCopy, err := mem.Changesets.AddPatchset(context.Background(), csCopy.Id, "", &corev1.Patchset{
		BaseCommitId: "commit_sec_seed",
		Author:       writerID,
		ChangedPaths: []string{"/secorg/app"},
		FileEdits: []*corev1.FileEdit{
			{Op: "copy", OldPath: "/secorg/templates/bundle", Path: "/secorg/app"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	touched, err := patchsetTouchedSensitiveCIPathAt(context.Background(), mem.Repository, "commit_sec_seed", psCopy)
	if err != nil || touched == "" {
		t.Fatalf("directory copy containing .gitslice subtree must be flagged sensitive (touched=%q, err=%v)", touched, err)
	}
	gotCopy, err := h.Changeset.GetChangeset(ownerCtx, &corev1.GetChangesetRequest{ChangesetId: csCopy.Id})
	if err != nil {
		t.Fatal(err)
	}
	if !gotCopy.GetCiApprovalStatus().GetSecretsApprovalRequired() || !gotCopy.GetCiApprovalStatus().GetSecretsRequireAccountAdmin() || gotCopy.GetCiApprovalStatus().GetSecretsApproved() {
		t.Fatalf("directory copy containing .gitslice subtree must withhold secrets for non-admin writer; ci_approval_status=%+v", gotCopy.GetCiApprovalStatus())
	}

	// Non-admin writer attempting AllowPatchsetSecrets on this directory copy must be rejected with PermissionDenied.
	_, err = h.Check.AllowPatchsetSecrets(writerCtx, &corev1.AllowPatchsetSecretsRequest{
		ChangesetId: csCopy.Id,
		PatchsetId:  psCopy.Id,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("writer AllowPatchsetSecrets on .gitslice dir copy code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}

	// Account owner approving/allowing grants secrets.
	if _, err := h.Check.AllowPatchsetSecrets(ownerCtx, &corev1.AllowPatchsetSecretsRequest{
		ChangesetId: csCopy.Id,
		PatchsetId:  psCopy.Id,
	}); err != nil {
		t.Fatal(err)
	}
	gotCopyAfter, err := h.Changeset.GetChangeset(ownerCtx, &corev1.GetChangesetRequest{ChangesetId: csCopy.Id})
	if err != nil {
		t.Fatal(err)
	}
	if !gotCopyAfter.GetCiApprovalStatus().GetSecretsApproved() {
		t.Fatalf("account owner secret allowance should approve .gitslice directory copy; ci_approval_status=%+v", gotCopyAfter.GetCiApprovalStatus())
	}

	// 2. Directory rename moving plain /secorg/scripts/hooks into /secorg/app/.gitslice/hooks:
	// writer_bobby MUST NOT get secrets without admin approval.
	csRen, err := mem.Changesets.Create(context.Background(), writerID, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   "commit_sec_seed",
		Title:          "rename into .gitslice",
	})
	if err != nil {
		t.Fatal(err)
	}
	psRen, err := mem.Changesets.AddPatchset(context.Background(), csRen.Id, "", &corev1.Patchset{
		BaseCommitId: "commit_sec_seed",
		Author:       writerID,
		ChangedPaths: []string{"/secorg/scripts/hooks"},
		FileEdits: []*corev1.FileEdit{
			{Op: "rename", OldPath: "/secorg/scripts/hooks", Path: "/secorg/app/.gitslice/hooks"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	touchedRen, err := patchsetTouchedSensitiveCIPathAt(context.Background(), mem.Repository, "commit_sec_seed", psRen)
	if err != nil || touchedRen == "" {
		t.Fatalf("directory rename into .gitslice must be flagged sensitive (touched=%q, err=%v)", touchedRen, err)
	}
	_, err = h.Check.AllowPatchsetSecrets(writerCtx, &corev1.AllowPatchsetSecretsRequest{
		ChangesetId: csRen.Id,
		PatchsetId:  psRen.Id,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("writer AllowPatchsetSecrets on .gitslice dir rename code = %v, want PermissionDenied (err=%v)", status.Code(err), err)
	}
}
