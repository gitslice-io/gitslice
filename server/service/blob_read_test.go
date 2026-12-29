package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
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
		Runners:     mem.Runners,
		Workflows:     mem.Workflows,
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

type storageNotFoundOnlyStore struct {
	ObjectStore
	missingKey string
}

func (s storageNotFoundOnlyStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if key == s.missingKey {
		return nil, fmt.Errorf("%w: missing in s3", storage.ErrNotFound)
	}
	return s.ObjectStore.Get(ctx, key, offset, length)
}

func TestBlobServiceReadBlobsTreatsStorageErrNotFoundAsMissing(t *testing.T) {
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	aliceSlice := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(aliceSlice, []string{"/acme/app"}, "private")
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	baseHandlers := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:     mem.Runners,
		Workflows:     mem.Workflows,
	}, mem.Objects, nil)

	up, err := baseHandlers.Blob.UploadBlobs(ctx, &corev1.UploadBlobsRequest{
		Slice: aliceSlice,
		Blobs: []*corev1.UploadBlobsEntry{
			{Data: []byte("present-payload")},
			{Data: []byte("vanished-payload")},
		},
	})
	if err != nil {
		t.Fatalf("UploadBlobs: %v", err)
	}
	presentHash := up.GetBlobs()[0].GetContentHash()
	vanishedHash := up.GetBlobs()[1].GetContentHash()

	recs, err := mem.Blobs.GetByContentHash(ctx, []string{vanishedHash})
	if err != nil || len(recs) != 1 {
		t.Fatalf("GetByContentHash: recs=%v err=%v", recs, err)
	}
	handlers := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:     mem.Runners,
		Workflows:     mem.Workflows,
	}, storageNotFoundOnlyStore{
		ObjectStore: mem.Objects,
		missingKey:  recs[0].StorageLocation,
	}, nil)

	resp, err := handlers.Blob.ReadBlobs(ctx, &corev1.ReadBlobsRequest{
		Slice:         aliceSlice,
		ContentHashes: []string{presentHash, vanishedHash},
	})
	if err != nil {
		t.Fatalf("ReadBlobs returned error instead of reporting missing hash: %v", err)
	}
	if len(resp.GetBlobs()) != 1 || resp.GetBlobs()[0].GetContentHash() != presentHash {
		t.Fatalf("ReadBlobs blobs = %v, want only %s", resp.GetBlobs(), presentHash)
	}
	if len(resp.GetMissingHashes()) != 1 || resp.GetMissingHashes()[0] != vanishedHash {
		t.Fatalf("ReadBlobs missing_hashes = %v, want [%s]", resp.GetMissingHashes(), vanishedHash)
	}
}
