package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestBlameFileSingleflightDedupAndCancellation(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	content := []byte("line1\nline2\n")
	hash := objectid.RawContentHash(content)
	mem.PutObject(objectstore.BlobKey(hash), content)
	mem.PutCommitWithFiles("c1_blame_sf", []storage.FileEntry{{
		Path:        "/acme/payment/file.txt",
		BlobID:      objectid.BlobID(content),
		ContentHash: hash,
		Mode:        0o100644,
		Size:        int64(len(content)),
	}}, []string{"/acme/payment/file.txt"})

	gate := &blockingBlobObjectStore{
		ObjectStore: mem.Objects,
		firstStart:  make(chan struct{}),
		release:     make(chan struct{}),
	}
	handlers.Repository.ObjectStore = gate
	t.Cleanup(func() { handlers.Repository.ObjectStore = mem.Objects })

	req := &corev1.BlameFileRequest{
		Path:  "/acme/payment/file.txt",
		Slice: sliceRef,
	}

	var wg sync.WaitGroup
	resps := make([]*corev1.BlameFileResponse, 2)
	errs := make([]error, 2)
	wg.Add(2)
	for i := 0; i < 2; i++ {
		i := i
		go func() {
			defer wg.Done()
			resps[i], errs[i] = handlers.Repository.BlameFile(ctx, req)
		}()
	}

	select {
	case <-gate.firstStart:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for blame flight to start")
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancelDone := make(chan error, 1)
	go func() {
		_, err := handlers.Repository.BlameFile(cancelCtx, req)
		cancelDone <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-cancelDone:
		if status.Code(err) != codes.Canceled {
			t.Fatalf("canceled caller err = %v, want codes.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled blame caller did not return promptly")
	}

	close(gate.release)
	wg.Wait()
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("caller %d err = %v", i, errs[i])
		}
		if resps[i].LineCount != 2 || len(resps[i].Ranges) != 1 {
			t.Fatalf("caller %d resp = %+v, want 2 lines / 1 range", i, resps[i])
		}
	}
	if got := gate.blobGets.Load(); got != 1 {
		t.Fatalf("blobGets = %d, want 1 (singleflight dedup)", got)
	}
}
