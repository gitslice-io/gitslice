package transfer

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeBlobStream struct {
	grpc.ClientStream
	chunks [][]byte
	idx    int
}

func (s *fakeBlobStream) Recv() (*corev1.ReadBlobChunk, error) {
	if s.idx >= len(s.chunks) {
		return nil, io.EOF
	}
	c := s.chunks[s.idx]
	s.idx++
	return &corev1.ReadBlobChunk{Data: c}, nil
}

type fakeParallelBlobClient struct {
	corev1.BlobServiceClient
	blobs        map[string][]byte
	delay        time.Duration
	inFlight     atomic.Int32
	peakInFlight atomic.Int32
	streamCalls  atomic.Int32
}

func (c *fakeParallelBlobClient) ReadBlobStream(_ context.Context, req *corev1.ReadBlobStreamRequest, _ ...grpc.CallOption) (corev1.BlobService_ReadBlobStreamClient, error) {
	c.streamCalls.Add(1)
	cur := c.inFlight.Add(1)
	for {
		peak := c.peakInFlight.Load()
		if cur <= peak || c.peakInFlight.CompareAndSwap(peak, cur) {
			break
		}
	}
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	c.inFlight.Add(-1)

	data, ok := c.blobs[req.GetContentHash()]
	if !ok {
		return nil, grpcstatus.Error(codes.NotFound, "missing blob")
	}
	return &fakeBlobStream{chunks: [][]byte{data}}, nil
}

func TestFetchFilesToCacheParallelLargeDownloads(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("clientcache.New: %v", err)
	}
	blobs := make(map[string][]byte)
	targets := make([]RemoteReadTarget, 0, 8)
	for i := 0; i < 8; i++ {
		data := []byte{byte('a' + i), 'l', 'a', 'r', 'g', 'e'}
		h := objectid.RawContentHash(data)
		blobs[h] = data
		targets = append(targets, RemoteReadTarget{
			Path:        "/large/" + string(rune('a'+i)),
			ContentHash: h,
			Size:        StreamThresholdBytes + 1024,
		})
	}
	bc := &fakeParallelBlobClient{
		blobs: blobs,
		delay: 40 * time.Millisecond,
	}
	tm := NewManager(nil, bc, &corev1.SliceRef{Account: "acme", Slice: "app"}, cache)
	res, err := tm.FetchFilesToCache(context.Background(), FetchRequest{
		CommitID: "c1",
		Targets:  targets,
	})
	if err != nil {
		t.Fatalf("FetchFilesToCache: %v", err)
	}
	if res.FetchedFiles != 8 {
		t.Fatalf("FetchedFiles = %d, want 8", res.FetchedFiles)
	}
	if peak := bc.peakInFlight.Load(); peak < 2 {
		t.Fatalf("expected parallel >4 MiB downloads (peak in-flight >= 2), got %d", peak)
	}
	for h := range blobs {
		if !cache.Exists(h) {
			t.Fatalf("expected blob %s to be cached", h)
		}
	}
}

func TestFetchSingleTargetStreamsToCache(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatalf("clientcache.New: %v", err)
	}
	payload := []byte("streamed single target payload")
	hash := objectid.RawContentHash(payload)
	bc := &fakeParallelBlobClient{
		blobs: map[string][]byte{hash: payload},
	}
	tm := NewManager(nil, bc, &corev1.SliceRef{Account: "acme", Slice: "app"}, cache)
	got, ok, err := tm.FetchSingleTarget(context.Background(), "c1", "", RemoteReadTarget{
		Path:        "/file.bin",
		ContentHash: hash,
		Size:        int64(len(payload)),
	})
	if err != nil || !ok {
		t.Fatalf("FetchSingleTarget = (ok=%v, err=%v), want (true, nil)", ok, err)
	}
	if string(got) != string(payload) {
		t.Fatalf("FetchSingleTarget data = %q, want %q", got, payload)
	}
	if !cache.Exists(hash) {
		t.Fatal("expected blob to be stored in ObjectCache")
	}
	if bc.streamCalls.Load() != 1 {
		t.Fatalf("ReadBlobStream calls = %d, want 1", bc.streamCalls.Load())
	}
}
