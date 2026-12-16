package warmcache

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"gitslice.io/gitslice/cli/internal/transfer"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type countingWarmCacheServer struct {
	*fakeWarmCacheServer
	readBlobsCalls      atomic.Int32
	readBlobStreamCalls atomic.Int32
}

func (s *countingWarmCacheServer) ReadBlobs(_ context.Context, req *corev1.ReadBlobsRequest) (*corev1.ReadBlobsResponse, error) {
	s.readBlobsCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.ReadBlobsEntry, 0, len(req.GetContentHashes()))
	for _, h := range req.GetContentHashes() {
		data, ok := s.blobs[h]
		if !ok {
			return nil, status.Errorf(codes.NotFound, "blob %s not found", h)
		}
		out = append(out, &corev1.ReadBlobsEntry{
			ContentHash: h,
			Data:        append([]byte(nil), data...),
		})
	}
	return &corev1.ReadBlobsResponse{Blobs: out}, nil
}

func (s *countingWarmCacheServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	s.readBlobStreamCalls.Add(1)
	return s.fakeWarmCacheServer.ReadBlobStream(req, stream)
}

func startCountingWarmCacheServer(t *testing.T, srv *countingWarmCacheServer) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterCacheServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

type mockWarmEdgeServer struct {
	edgeSrv      *httptest.Server
	r2Srv        *httptest.Server
	blobs        map[string][]byte
	redirectIDs  map[string]bool
	mintStatus   int
	mintCalls    atomic.Int32
	blobGetCalls atomic.Int32
	batchCalls   atomic.Int32
	r2Calls      atomic.Int32
}

func newMockWarmEdgeServer(t *testing.T, blobs map[string][]byte) *mockWarmEdgeServer {
	t.Helper()
	m := &mockWarmEdgeServer{
		blobs:       blobs,
		redirectIDs: map[string]bool{},
		mintStatus:  http.StatusOK,
	}
	m.r2Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.r2Calls.Add(1)
		id := strings.TrimPrefix(r.URL.Path, "/presigned/")
		data, ok := m.blobs[id]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(m.r2Srv.Close)

	m.edgeSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/objects/token":
			m.mintCalls.Add(1)
			if m.mintStatus != http.StatusOK {
				http.Error(w, `{"error":"unavailable"}`, m.mintStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":       "gse1.warm.tok",
				"expires_at":  time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
				"ttl_seconds": 600,
			})
		case r.URL.Path == "/v1/objects/blobs:batch":
			m.batchCalls.Add(1)
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			buf := make([]byte, 0, 128)
			buf = append(buf, "GSB1"...)
			buf = binary.BigEndian.AppendUint32(buf, uint32(len(req.IDs)))
			for _, id := range req.IDs {
				buf = binary.BigEndian.AppendUint16(buf, uint16(len(id)))
				buf = append(buf, id...)
				if data, ok := m.blobs[id]; ok {
					buf = append(buf, 0)
					buf = binary.BigEndian.AppendUint32(buf, uint32(len(data)))
					buf = append(buf, data...)
				} else {
					buf = append(buf, 1)
					buf = binary.BigEndian.AppendUint32(buf, 0)
				}
			}
			w.Header().Set("Content-Type", "application/vnd.gitslice.batch.v1")
			if strings.Contains(r.Header.Get("Accept-Encoding"), "zstd") {
				if enc, err := zstd.NewWriter(nil); err == nil {
					compressed := enc.EncodeAll(buf, nil)
					_ = enc.Close()
					w.Header().Set("Content-Encoding", "zstd")
					_, _ = w.Write(compressed)
					return
				}
			}
			_, _ = w.Write(buf)
		case strings.HasPrefix(r.URL.Path, "/v1/objects/blobs/"):
			m.blobGetCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/v1/objects/blobs/")
			if m.redirectIDs[id] && r.URL.Query().Get("redirect") == "1" {
				http.Redirect(w, r, m.r2Srv.URL+"/presigned/"+id, http.StatusTemporaryRedirect)
				return
			}
			data, ok := m.blobs[id]
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(m.edgeSrv.Close)
	return m
}

func seedWarmCacheSnapshot(t *testing.T, srv *countingWarmCacheServer, sliceRef *corev1.SliceRef, mount cachecfg.Mount, entries []cachecfg.SnapshotManifestEntry) (string, []byte) {
	t.Helper()
	manifest := cachecfg.SnapshotManifest{
		Format:  cachecfg.SnapshotManifestFormat,
		Entries: entries,
	}
	manifestBytes, err := cachecfg.EncodeSnapshotManifest(manifest)
	if err != nil {
		t.Fatalf("EncodeSnapshotManifest: %v", err)
	}
	manifestHash := objectid.RawContentHash(manifestBytes)
	srv.blobs[manifestHash] = manifestBytes
	srv.snapshots = append(srv.snapshots, &corev1.CacheSnapshot{
		Id:         "csnap_edge_1",
		Account:    sliceRef.GetAccount(),
		Slice:      sliceRef,
		MountName:  mount.Name,
		Key:        "deps-static",
		Scope:      ScopeMain,
		RootTreeId: manifestHash,
		FileCount:  int64(len(entries)),
	})
	return manifestHash, manifestBytes
}

func TestHydrateMount_EdgeHappyPathManifestChunksAndLargeRedirect(t *testing.T) {
	t.Setenv("GS_DISABLE_EDGE_READ", "")
	srv := &countingWarmCacheServer{fakeWarmCacheServer: newFakeWarmCacheServer()}
	conn := startCountingWarmCacheServer(t, srv)

	rawSmall := []byte("small cache artifact")
	chunk1 := []byte("fastcdc-chunk-one-")
	chunk2 := []byte("fastcdc-chunk-two")
	chunkedFull := append(append([]byte(nil), chunk1...), chunk2...)
	largeData := bytes.Repeat([]byte("W"), int(transfer.StreamThresholdBytes)+2048)

	rawHash := objectid.RawContentHash(rawSmall)
	c1Hash := objectid.RawContentHash(chunk1)
	c2Hash := objectid.RawContentHash(chunk2)
	chunkedHash := objectid.RawContentHash(chunkedFull)
	largeHash := objectid.RawContentHash(largeData)

	srv.blobs[rawHash] = rawSmall
	srv.blobs[c1Hash] = chunk1
	srv.blobs[c2Hash] = chunk2
	srv.blobs[largeHash] = largeData

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mount := cachecfg.Mount{
		Name:      "deps",
		MountPath: ".cache/deps",
		Key:       "deps-static",
	}
	manifestHash, manifestBytes := seedWarmCacheSnapshot(t, srv, sliceRef, mount, []cachecfg.SnapshotManifestEntry{
		{Path: "small.txt", Kind: cachecfg.SnapshotEntryFile, Mode: 0o644, Size: int64(len(rawSmall)), ContentHash: rawHash},
		{
			Path:        "chunked.bin",
			Kind:        cachecfg.SnapshotEntryFile,
			Mode:        0o644,
			Size:        int64(len(chunkedFull)),
			ContentHash: chunkedHash,
			Chunks: []cachecfg.SnapshotManifestChunk{
				{ContentHash: c1Hash, Size: int64(len(chunk1))},
				{ContentHash: c2Hash, Size: int64(len(chunk2))},
			},
		},
		{Path: "large.bin", Kind: cachecfg.SnapshotEntryFile, Mode: 0o644, Size: int64(len(largeData)), ContentHash: largeHash},
	})

	edgeBlobs := map[string][]byte{
		manifestHash: manifestBytes,
		rawHash:      rawSmall,
		c1Hash:       chunk1,
		c2Hash:       chunk2,
		largeHash:    largeData,
	}
	mock := newMockWarmEdgeServer(t, edgeBlobs)
	mock.redirectIDs[largeHash] = true

	edgeClient, err := transfer.NewEdgeClient(transfer.EdgeConfig{
		EdgeURL:  mock.edgeSrv.URL,
		Token:    "tok",
		SliceRef: sliceRef,
	})
	if err != nil || edgeClient == nil {
		t.Fatalf("NewEdgeClient: (%v, %v)", edgeClient, err)
	}

	wsRoot := t.TempDir()
	objCache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res, err := HydrateMount(context.Background(), Clients{
		Cache:       corev1.NewCacheServiceClient(conn),
		Blob:        corev1.NewBlobServiceClient(conn),
		ObjectCache: objCache,
		Edge:        edgeClient,
	}, wsRoot, ConfigLocation{BaseDir: wsRoot}, mount, sliceRef, ScopeMain, MountOptions{Workers: 2})
	if err != nil {
		t.Fatalf("HydrateMount: %v", err)
	}
	if !res.Hit || res.FilesHydrated != 3 {
		t.Fatalf("unexpected MountResult: %+v", res)
	}
	if srv.readBlobsCalls.Load() != 0 || srv.readBlobStreamCalls.Load() != 0 {
		t.Fatalf("expected 0 gRPC blob calls on edge happy path, got ReadBlobs=%d ReadBlobStream=%d",
			srv.readBlobsCalls.Load(), srv.readBlobStreamCalls.Load())
	}
	if mock.r2Calls.Load() != 1 || mock.batchCalls.Load() != 1 {
		t.Fatalf("expected 1 R2 redirect + 1 batch call, got r2=%d batch=%d", mock.r2Calls.Load(), mock.batchCalls.Load())
	}

	gotSmall, err := os.ReadFile(filepath.Join(wsRoot, ".cache/deps/small.txt"))
	if err != nil || !bytes.Equal(gotSmall, rawSmall) {
		t.Fatalf("small.txt mismatch: err=%v", err)
	}
	gotChunked, err := os.ReadFile(filepath.Join(wsRoot, ".cache/deps/chunked.bin"))
	if err != nil || !bytes.Equal(gotChunked, chunkedFull) {
		t.Fatalf("chunked.bin mismatch: err=%v", err)
	}
	gotLarge, err := os.ReadFile(filepath.Join(wsRoot, ".cache/deps/large.bin"))
	if err != nil || !bytes.Equal(gotLarge, largeData) {
		t.Fatalf("large.bin mismatch: err=%v len=%d", err, len(gotLarge))
	}
}

func TestHydrateMount_EdgePartialHitAndCircuitBreakerFallback(t *testing.T) {
	t.Setenv("GS_DISABLE_EDGE_READ", "")

	t.Run("partial hit falls back to gRPC ReadBlobs", func(t *testing.T) {
		srv := &countingWarmCacheServer{fakeWarmCacheServer: newFakeWarmCacheServer()}
		conn := startCountingWarmCacheServer(t, srv)

		aData := []byte("alpha-on-edge")
		bData := []byte("beta-only-on-grpc")
		aHash := objectid.RawContentHash(aData)
		bHash := objectid.RawContentHash(bData)
		srv.blobs[aHash] = aData
		srv.blobs[bHash] = bData

		sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
		mount := cachecfg.Mount{Name: "deps", MountPath: ".cache/deps", Key: "deps-static"}
		manifestHash, manifestBytes := seedWarmCacheSnapshot(t, srv, sliceRef, mount, []cachecfg.SnapshotManifestEntry{
			{Path: "a.txt", Kind: cachecfg.SnapshotEntryFile, Mode: 0o644, Size: int64(len(aData)), ContentHash: aHash},
			{Path: "b.txt", Kind: cachecfg.SnapshotEntryFile, Mode: 0o644, Size: int64(len(bData)), ContentHash: bHash},
		})

		mock := newMockWarmEdgeServer(t, map[string][]byte{
			manifestHash: manifestBytes,
			aHash:        aData,
		})
		edgeClient, err := transfer.NewEdgeClient(transfer.EdgeConfig{
			EdgeURL:  mock.edgeSrv.URL,
			Token:    "tok",
			SliceRef: sliceRef,
		})
		if err != nil {
			t.Fatal(err)
		}

		wsRoot := t.TempDir()
		objCache, _ := clientcache.New(t.TempDir())
		res, err := HydrateMount(context.Background(), Clients{
			Cache:       corev1.NewCacheServiceClient(conn),
			Blob:        corev1.NewBlobServiceClient(conn),
			ObjectCache: objCache,
			Edge:        edgeClient,
		}, wsRoot, ConfigLocation{BaseDir: wsRoot}, mount, sliceRef, ScopeMain, MountOptions{Workers: 1})
		if err != nil {
			t.Fatalf("HydrateMount: %v", err)
		}
		if !res.Hit || res.FilesHydrated != 2 {
			t.Fatalf("unexpected result: %+v", res)
		}
		if srv.readBlobStreamCalls.Load() != 0 {
			t.Fatalf("expected manifest from edge (0 ReadBlobStream), got %d", srv.readBlobStreamCalls.Load())
		}
		if srv.readBlobsCalls.Load() != 1 {
			t.Fatalf("expected 1 ReadBlobs fallback for missing blob, got %d", srv.readBlobsCalls.Load())
		}
		gotB, err := os.ReadFile(filepath.Join(wsRoot, ".cache/deps/b.txt"))
		if err != nil || !bytes.Equal(gotB, bData) {
			t.Fatalf("b.txt mismatch: err=%v", err)
		}
	})

	t.Run("503 circuit breaker skips repeated mint calls", func(t *testing.T) {
		srv := &countingWarmCacheServer{fakeWarmCacheServer: newFakeWarmCacheServer()}
		conn := startCountingWarmCacheServer(t, srv)

		aData := []byte("alpha-grpc-only")
		aHash := objectid.RawContentHash(aData)
		srv.blobs[aHash] = aData

		sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
		mount := cachecfg.Mount{Name: "deps", MountPath: ".cache/deps", Key: "deps-static"}
		seedWarmCacheSnapshot(t, srv, sliceRef, mount, []cachecfg.SnapshotManifestEntry{
			{Path: "a.txt", Kind: cachecfg.SnapshotEntryFile, Mode: 0o644, Size: int64(len(aData)), ContentHash: aHash},
		})

		mock := newMockWarmEdgeServer(t, nil)
		mock.mintStatus = http.StatusServiceUnavailable
		edgeClient, err := transfer.NewEdgeClient(transfer.EdgeConfig{
			EdgeURL:  mock.edgeSrv.URL,
			Token:    "tok",
			SliceRef: sliceRef,
		})
		if err != nil {
			t.Fatal(err)
		}

		wsRoot := t.TempDir()
		objCache, _ := clientcache.New(t.TempDir())
		res, err := HydrateMount(context.Background(), Clients{
			Cache:       corev1.NewCacheServiceClient(conn),
			Blob:        corev1.NewBlobServiceClient(conn),
			ObjectCache: objCache,
			Edge:        edgeClient,
		}, wsRoot, ConfigLocation{BaseDir: wsRoot}, mount, sliceRef, ScopeMain, MountOptions{Workers: 1})
		if err != nil {
			t.Fatalf("HydrateMount: %v", err)
		}
		if !res.Hit || res.FilesHydrated != 1 {
			t.Fatalf("unexpected result: %+v", res)
		}
		// Manifest fetch hit 503 on MintToken and tripped edgeDisabled, so the
		// subsequent batch download must NOT hit /v1/objects/token a second time.
		if mock.mintCalls.Load() != 1 {
			t.Fatalf("expected 1 MintToken attempt before circuit breaker tripped, got %d", mock.mintCalls.Load())
		}
		if srv.readBlobStreamCalls.Load() != 1 || srv.readBlobsCalls.Load() != 1 {
			t.Fatalf("expected gRPC fallback (stream=1, readBlobs=1), got (%d, %d)",
				srv.readBlobStreamCalls.Load(), srv.readBlobsCalls.Load())
		}
	})
}
