package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"testing"

	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

type stubStatusBlobServer struct {
	corev1.UnimplementedBlobServiceServer
	blobs               map[string][]byte
	readBlobsUnimpl     bool
	readBlobsCalls      int
	readBlobStreamCalls int
}

func (s *stubStatusBlobServer) ReadBlobs(_ context.Context, req *corev1.ReadBlobsRequest) (*corev1.ReadBlobsResponse, error) {
	s.readBlobsCalls++
	if s.readBlobsUnimpl {
		return nil, grpcstatus.Error(codes.Unimplemented, "old server")
	}
	out := make([]*corev1.ReadBlobsEntry, 0, len(req.GetContentHashes()))
	for _, h := range req.GetContentHashes() {
		if data, ok := s.blobs[h]; ok {
			out = append(out, &corev1.ReadBlobsEntry{ContentHash: h, Data: data})
		}
	}
	return &corev1.ReadBlobsResponse{Blobs: out}, nil
}

func (s *stubStatusBlobServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	s.readBlobStreamCalls++
	data, ok := s.blobs[req.GetContentHash()]
	if !ok {
		return grpcstatus.Error(codes.NotFound, "missing")
	}
	return stream.Send(&corev1.ReadBlobChunk{Data: data, Offset: 0})
}

func contentHashHex(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func startStubBlobConn(t *testing.T, srv corev1.BlobServiceServer) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	corev1.RegisterBlobServiceServer(gsrv, srv)
	go func() { _ = gsrv.Serve(lis) }()
	t.Cleanup(func() {
		gsrv.Stop()
		_ = lis.Close()
	})
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestHydrateMissingStatusBaseBlobsBatchAndStreamFallback(t *testing.T) {
	raw := []byte("alpha\nbeta\ngamma\n")
	hash := contentHashHex(raw)

	for _, tc := range []struct {
		name            string
		readBlobsUnimpl bool
		wantStreamCalls int
	}{
		{name: "ReadBlobs batch", readBlobsUnimpl: false, wantStreamCalls: 0},
		{name: "ReadBlobStream fallback", readBlobsUnimpl: true, wantStreamCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache, err := clientcache.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			srv := &stubStatusBlobServer{
				blobs:           map[string][]byte{hash: raw},
				readBlobsUnimpl: tc.readBlobsUnimpl,
			}
			conn := startStubBlobConn(t, srv)
			base := wsmeta.BaseSnapshot{
				Files: map[string]wsmeta.BaseSnapshotFile{
					"/acme/app/file.go": {Path: "/acme/app/file.go", ContentHash: hash, Size: int64(len(raw))},
				},
			}
			changes := []PathChange{
				{Path: "/acme/app/file.go", Kind: "modified", Counted: false},
			}
			hydrated := hydrateMissingStatusBaseBlobs(context.Background(), conn, cache, &corev1.SliceRef{Account: "acme", Slice: "app"}, base, changes)
			if hydrated != 1 {
				t.Fatalf("hydrated = %d, want 1", hydrated)
			}
			if !cache.Exists(hash) {
				t.Fatalf("expected %s to be populated in cache", hash)
			}
			if srv.readBlobStreamCalls != tc.wantStreamCalls {
				t.Fatalf("readBlobStreamCalls = %d, want %d", srv.readBlobStreamCalls, tc.wantStreamCalls)
			}
		})
	}
}
