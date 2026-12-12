package warmcache

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type perfBlobCacheServer struct {
	*fakeWarmCacheServer
	readBlobsEnabled     atomic.Bool
	readBlobsCalls       atomic.Int32
	failUploadAttemptsMu sync.Mutex
	failUploadAttempts   int
	failReadAttemptsMu   sync.Mutex
	failReadAttempts     int
}

func (s *perfBlobCacheServer) UploadBlobs(ctx context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	s.failUploadAttemptsMu.Lock()
	if s.failUploadAttempts > 0 {
		s.failUploadAttempts--
		s.failUploadAttemptsMu.Unlock()
		return nil, io.EOF
	}
	s.failUploadAttemptsMu.Unlock()
	return s.fakeWarmCacheServer.UploadBlobs(ctx, req)
}

func (s *perfBlobCacheServer) ReadBlobs(_ context.Context, req *corev1.ReadBlobsRequest) (*corev1.ReadBlobsResponse, error) {
	if !s.readBlobsEnabled.Load() {
		return nil, status.Error(codes.Unimplemented, "ReadBlobs not implemented")
	}
	s.failReadAttemptsMu.Lock()
	if s.failReadAttempts > 0 {
		s.failReadAttempts--
		s.failReadAttemptsMu.Unlock()
		return nil, status.Error(codes.Unavailable, "transient proxy reset")
	}
	s.failReadAttemptsMu.Unlock()
	s.readBlobsCalls.Add(1)

	s.mu.Lock()
	defer s.mu.Unlock()
	var entries []*corev1.ReadBlobsEntry
	var missing []string
	for _, h := range req.GetContentHashes() {
		data, ok := s.blobs[h]
		if !ok {
			missing = append(missing, h)
			continue
		}
		entries = append(entries, &corev1.ReadBlobsEntry{
			ContentHash: h,
			Data:        append([]byte(nil), data...),
		})
	}
	return &corev1.ReadBlobsResponse{Blobs: entries, MissingHashes: missing}, nil
}

func startPerfWarmCacheGRPC(t *testing.T, srv *perfBlobCacheServer) (Clients, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterBlobServiceServer(gs, srv)
	corev1.RegisterCacheServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		gs.Stop()
		t.Fatalf("dial: %v", err)
	}
	cleanup := func() {
		_ = conn.Close()
		gs.Stop()
		_ = lis.Close()
	}
	return Clients{
		Cache: corev1.NewCacheServiceClient(conn),
		Blob:  corev1.NewBlobServiceClient(conn),
	}, cleanup
}

func mustNewTestObjectCache(t *testing.T) *clientcache.ObjectCache {
	t.Helper()
	c, err := clientcache.New(filepath.Join(t.TempDir(), "objcache"))
	if err != nil {
		t.Fatalf("clientcache.New: %v", err)
	}
	return c
}

func TestPushAndHydrateFastCDCChunkingDedupReadBlobsAndMtime(t *testing.T) {
	ctx := context.Background()
	srv := &perfBlobCacheServer{fakeWarmCacheServer: newFakeWarmCacheServer()}
	srv.readBlobsEnabled.Store(true)
	srv.failUploadAttempts = 1
	srv.failReadAttempts = 1

	clients, cleanup := startPerfWarmCacheGRPC(t, srv)
	defer cleanup()

	ws1 := t.TempDir()
	mountDir1 := filepath.Join(ws1, "target")
	if err := os.MkdirAll(filepath.Join(mountDir1, "debug"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws1, "Cargo.lock"), []byte("lock-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a 1 MiB incompressible binary (>= 256 KiB FastCDC threshold) and a small metadata file.
	rng := rand.New(rand.NewSource(42))
	binData := make([]byte, 1<<20)
	_, _ = rng.Read(binData)
	binPath1 := filepath.Join(mountDir1, "debug", "app-bin")
	if err := os.WriteFile(binPath1, binData, 0o755); err != nil {
		t.Fatal(err)
	}
	wantMtime := time.Date(2026, 12, 10, 15, 30, 0, 123456000, time.UTC)
	if err := os.Chtimes(binPath1, wantMtime, wantMtime); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mountDir1, "debug", "app.d"), []byte("dep: src/main.rs\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	loc := ConfigLocation{BaseDir: ws1, RelDir: "."}
	mount := cachecfg.Mount{
		Name:         "cargo-target",
		MountPath:    "target",
		Key:          "rust-{{os}}-{{arch}}-{{hash('Cargo.lock')}}",
		Retention:    24 * time.Hour,
		MaxSnapshots: 5,
		WriteOn:      []cachecfg.WriteOn{cachecfg.WriteOnManual},
	}
	sliceRef := &corev1.SliceRef{Account: "sunny-labs", Slice: "river-pilot"}

	// Push #1 (exercises transient EOF retry + FastCDC chunking).
	c1 := clients
	c1.ObjectCache = mustNewTestObjectCache(t)
	push1, err := PushMount(ctx, c1, ws1, loc, mount, sliceRef, ScopeMain, PushOptions{OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatalf("PushMount #1: %v", err)
	}
	if push1.ChunkedFiles != 1 {
		t.Fatalf("push1.ChunkedFiles = %d, want 1", push1.ChunkedFiles)
	}
	if push1.UploadedBlobs < 5 {
		t.Fatalf("expected FastCDC chunks to be uploaded separately, got uploaded_blobs=%d", push1.UploadedBlobs)
	}

	// Verify manifest recorded Chunks and MtimeUnixNano.
	srv.mu.Lock()
	manifestBytes := srv.blobs[push1.RootTreeID]
	srv.mu.Unlock()
	decoded, err := cachecfg.DecodeSnapshotManifest(manifestBytes)
	if err != nil {
		t.Fatalf("DecodeSnapshotManifest: %v", err)
	}
	var binEntry cachecfg.SnapshotManifestEntry
	for _, e := range decoded.Entries {
		if e.Path == "debug/app-bin" {
			binEntry = e
		}
	}
	if len(binEntry.Chunks) < 4 {
		t.Fatalf("expected >= 4 FastCDC chunks for 1 MiB binary, got %d", len(binEntry.Chunks))
	}
	if binEntry.MtimeUnixNano != wantMtime.UnixNano() {
		t.Fatalf("manifest MtimeUnixNano = %d, want %d", binEntry.MtimeUnixNano, wantMtime.UnixNano())
	}

	// Edit 1 KiB in the middle of the 1 MiB binary and push #2 -> verify sub-file chunk dedup!
	binDataV2 := append([]byte(nil), binData...)
	for i := 512 * 1024; i < 513*1024; i++ {
		binDataV2[i] ^= 0xff
	}
	if err := os.WriteFile(binPath1, binDataV2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(binPath1, wantMtime, wantMtime); err != nil {
		t.Fatal(err)
	}
	push2, err := PushMount(ctx, c1, ws1, loc, mount, sliceRef, ScopeMain, PushOptions{OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatalf("PushMount #2: %v", err)
	}
	if push2.DeduplicatedBlobs < len(binEntry.Chunks)/2 {
		t.Fatalf("expected high FastCDC chunk dedup on 1 KiB edit, got dedup=%d uploaded=%d", push2.DeduplicatedBlobs, push2.UploadedBlobs)
	}
	if push2.UploadedBytes >= int64(len(binDataV2))/2 {
		t.Fatalf("expected uploaded_bytes << file size, got uploaded_bytes=%d for 1 MiB binary", push2.UploadedBytes)
	}

	// Hydrate into fresh workspace with cold local ObjectCache using batched ReadBlobs (with transient Unavailable retry).
	ws2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws2, "Cargo.lock"), []byte("lock-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c2 := clients
	c2.ObjectCache = mustNewTestObjectCache(t)
	loc2 := ConfigLocation{BaseDir: ws2, RelDir: "."}
	mountRes, err := HydrateMount(ctx, c2, ws2, loc2, mount, sliceRef, ScopeMain, MountOptions{OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatalf("HydrateMount (ReadBlobs): %v", err)
	}
	if !mountRes.Hit || mountRes.FilesHydrated != 2 {
		t.Fatalf("unexpected mountRes: %+v", mountRes)
	}
	if srv.readBlobsCalls.Load() == 0 {
		t.Fatalf("expected HydrateMount to call ReadBlobs batch RPC")
	}
	gotBin, err := os.ReadFile(filepath.Join(ws2, "target", "debug", "app-bin"))
	if err != nil {
		t.Fatalf("read hydrated bin: %v", err)
	}
	if !bytes.Equal(gotBin, binDataV2) {
		t.Fatalf("hydrated chunked binary content mismatch (got hash %s want %s)", objectid.RawContentHash(gotBin), objectid.RawContentHash(binDataV2))
	}
	gotInfo, err := os.Stat(filepath.Join(ws2, "target", "debug", "app-bin"))
	if err != nil {
		t.Fatal(err)
	}
	if gotInfo.ModTime().UTC().Truncate(time.Millisecond) != wantMtime.Truncate(time.Millisecond) {
		t.Fatalf("hydrated mtime = %v, want %v", gotInfo.ModTime().UTC(), wantMtime)
	}

	// Hydrate into another fresh workspace with ReadBlobs disabled -> verifies ReadBlobStream fallback!
	srv.readBlobsEnabled.Store(false)
	ws3 := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws3, "Cargo.lock"), []byte("lock-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c3 := clients
	c3.ObjectCache = mustNewTestObjectCache(t)
	loc3 := ConfigLocation{BaseDir: ws3, RelDir: "."}
	if _, err := HydrateMount(ctx, c3, ws3, loc3, mount, sliceRef, ScopeMain, MountOptions{OS: "linux", Arch: "amd64"}); err != nil {
		t.Fatalf("HydrateMount (ReadBlobStream fallback): %v", err)
	}
	gotBin3, err := os.ReadFile(filepath.Join(ws3, "target", "debug", "app-bin"))
	if err != nil || !bytes.Equal(gotBin3, binDataV2) {
		t.Fatalf("fallback hydrated binary mismatch: err=%v", err)
	}
}
