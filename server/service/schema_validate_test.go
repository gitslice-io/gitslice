package service

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func putTestBlob(t *testing.T, ctx context.Context, mem *memory.Stores, sliceID string, content []byte) (string, string) {
	t.Helper()
	blobID := objectid.BlobID(content)
	hash := objectid.RawContentHash(content)
	key := objectstore.BlobKey(hash)
	if err := mem.Objects.Put(ctx, key, bytes.NewReader(content)); err != nil {
		t.Fatalf("Objects.Put: %v", err)
	}
	if err := mem.Blobs.Upsert(ctx, blobID, hash, int64(len(content)), key); err != nil {
		t.Fatalf("Blobs.Upsert: %v", err)
	}
	if err := mem.Blobs.AssociateSlices(ctx, sliceID, []string{hash}); err != nil {
		t.Fatalf("AssociateSlices: %v", err)
	}
	return blobID, hash
}

func TestSubmitChangesetFileSchemaValidation(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	h := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Agents:     mem.Agents,
		Checks:     mem.Checks,
	}, mem.Objects, nil)

	alice := asUser(t, h, "ext_alice_sch", "alice_sch")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "schorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	sliceRef := &corev1.SliceRef{Account: "schorg", Slice: "docs"}
	sl, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/schorg/docs"},
		Visibility:    "private",
	})
	if err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	// Land .gitslice/schemas.yaml + JSON schema + one valid spec.md in one changeset.
	headRef, err := mem.Repository.GetRef(ctx, "refs/global/main")
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cfgBytes := []byte("version: 1\nrules:\n  - paths: [\"specs/**/*.md\"]\n    frontmatter_schema: .gitslice/schemas/spec.schema.json\n")
	schemaBytes := []byte(`{"type":"object","required":["title","status"],"properties":{"title":{"type":"string","minLength":3},"status":{"type":"string","enum":["draft","approved"]}}}`)
	goodSpec := []byte("---\ntitle: Payments\nstatus: approved\n---\n# Payments\n")

	cfgBlob, cfgHash := putTestBlob(t, ctx, mem, sl.GetId(), cfgBytes)
	schBlob, schHash := putTestBlob(t, ctx, mem, sl.GetId(), schemaBytes)
	goodBlob, goodHash := putTestBlob(t, ctx, mem, sl.GetId(), goodSpec)

	cs1, err := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   headRef.GetCommitId(),
		Title:          "Add schemas and valid spec",
	})
	if err != nil {
		t.Fatalf("CreateChangeset 1: %v", err)
	}
	ps1, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs1.GetId(),
		BaseCommitId: headRef.GetCommitId(),
		FileEdits: []*corev1.FileEdit{
			{Op: "add", Path: "/schorg/docs/.gitslice/schemas.yaml", BlobId: cfgBlob, ContentHash: cfgHash, Mode: 0o100644},
			{Op: "add", Path: "/schorg/docs/.gitslice/schemas/spec.schema.json", BlobId: schBlob, ContentHash: schHash, Mode: 0o100644},
			{Op: "add", Path: "/schorg/docs/specs/payments.md", BlobId: goodBlob, ContentHash: goodHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset 1: %v", err)
	}
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs1.GetId(),
		ExpectedCurrentPatchsetId: ps1.GetId(),
	}); err != nil {
		t.Fatalf("SubmitChangeset valid spec: %v", err)
	}
	_, _ = mem.Changesets.PublishPendingForRef(ctx, "refs/global/main", 16)

	// Now attempt to submit an invalid spec.md (status not in enum, title too short).
	head2, err := mem.Repository.GetRef(ctx, "refs/global/main")
	if err != nil {
		t.Fatalf("GetRef 2: %v", err)
	}
	badSpec := []byte("---\ntitle: X\nstatus: bogus\n---\n# Bad\n")
	badBlob, badHash := putTestBlob(t, ctx, mem, sl.GetId(), badSpec)
	cs2, err := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   head2.GetCommitId(),
		Title:          "Add invalid spec",
	})
	if err != nil {
		t.Fatalf("CreateChangeset 2: %v", err)
	}
	ps2, err := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs2.GetId(),
		BaseCommitId: head2.GetCommitId(),
		FileEdits: []*corev1.FileEdit{
			{Op: "add", Path: "/schorg/docs/specs/bad.md", BlobId: badBlob, ContentHash: badHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset 2: %v", err)
	}
	_, err = h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs2.GetId(),
		ExpectedCurrentPatchsetId: ps2.GetId(),
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "file schema validation failed") {
		t.Fatalf("SubmitChangeset invalid spec = %v, want FailedPrecondition mentioning file schema validation failed", err)
	}
}
