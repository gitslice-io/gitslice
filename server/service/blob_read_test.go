package service

import (
	"bytes"
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestBlobServiceReadBlobsBatchAndACL(t *testing.T) {
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	aliceSlice := &corev1.SliceRef{Account: "acme", Slice: "app"}
	otherSlice := &corev1.SliceRef{Account: "acme", Slice: "other"}
	mem.PutSlice(aliceSlice, []string{"/acme/app"}, "private")
	mem.PutSlice(otherSlice, []string{"/acme/other"}, "private")
	handlers := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Agents:     mem.Agents,
		Checks:     mem.Checks,
	}, mem.Objects, nil)
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	payloadA := []byte("chunk-alpha-payload")
	payloadB := []byte("chunk-beta-payload")
	up, err := handlers.Blob.UploadBlobs(ctx, &corev1.UploadBlobsRequest{
		Slice: aliceSlice,
		Blobs: []*corev1.UploadBlobsEntry{
			{Data: payloadA},
			{Data: payloadB},
		},
	})
	if err != nil {
		t.Fatalf("UploadBlobs: %v", err)
	}
	hashA := up.GetBlobs()[0].GetContentHash()
	hashB := up.GetBlobs()[1].GetContentHash()
	missingHash := "sha256:0000000000000000000000000000000000000000000000000000000000000000"

	resp, err := handlers.Blob.ReadBlobs(ctx, &corev1.ReadBlobsRequest{
		Slice:         aliceSlice,
		ContentHashes: []string{hashA, hashB, hashA, missingHash},
	})
	if err != nil {
		t.Fatalf("ReadBlobs: %v", err)
	}
	if len(resp.GetBlobs()) != 2 {
		t.Fatalf("ReadBlobs blobs len = %d, want 2", len(resp.GetBlobs()))
	}
	if !bytes.Equal(resp.GetBlobs()[0].GetData(), payloadA) || !bytes.Equal(resp.GetBlobs()[1].GetData(), payloadB) {
		t.Fatalf("ReadBlobs returned unexpected payloads")
	}
	if len(resp.GetMissingHashes()) != 1 || resp.GetMissingHashes()[0] != missingHash {
		t.Fatalf("ReadBlobs missing_hashes = %v, want [%s]", resp.GetMissingHashes(), missingHash)
	}

	// Cross-slice isolation: otherSlice cannot read aliceSlice's blobs.
	cross, err := handlers.Blob.ReadBlobs(ctx, &corev1.ReadBlobsRequest{
		Slice:         otherSlice,
		ContentHashes: []string{hashA, hashB},
	})
	if err != nil {
		t.Fatalf("ReadBlobs cross-slice: %v", err)
	}
	if len(cross.GetBlobs()) != 0 || len(cross.GetMissingHashes()) != 2 {
		t.Fatalf("cross-slice ReadBlobs leaked blobs: got=%d missing=%d", len(cross.GetBlobs()), len(cross.GetMissingHashes()))
	}

	// Unauthenticated request rejected.
	if _, err := handlers.Blob.ReadBlobs(context.Background(), &corev1.ReadBlobsRequest{
		Slice:         aliceSlice,
		ContentHashes: []string{hashA},
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated ReadBlobs err = %v, want Unauthenticated", err)
	}
}
