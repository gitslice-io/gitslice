package warmcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type fakeWarmCacheServer struct {
	corev1.UnimplementedCacheServiceServer
	corev1.UnimplementedBlobServiceServer

	mu         sync.Mutex
	blobs      map[string][]byte
	snapshots  []*corev1.CacheSnapshot
	nextSnapID int
	corrupt    map[string]bool
}

func newFakeWarmCacheServer() *fakeWarmCacheServer {
	return &fakeWarmCacheServer{
		blobs:   map[string][]byte{},
		corrupt: map[string]bool{},
	}
}

func (s *fakeWarmCacheServer) GetBlobStatus(_ context.Context, req *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.BlobRecord, 0, len(req.GetContentHashes()))
	for _, h := range req.GetContentHashes() {
		if data, ok := s.blobs[h]; ok {
			out = append(out, &corev1.BlobRecord{ContentHash: h, Size: int64(len(data)), State: "available"})
		} else {
			out = append(out, &corev1.BlobRecord{ContentHash: h, State: "missing"})
		}
	}
	return &corev1.GetBlobStatusResponse{Blobs: out}, nil
}

func (s *fakeWarmCacheServer) UploadBlob(_ context.Context, req *corev1.UploadBlobRequest) (*corev1.UploadBlobResponse, error) {
	h := objectid.RawContentHash(req.GetData())
	if req.GetContentHash() != "" && req.GetContentHash() != h {
		return nil, status.Error(codes.InvalidArgument, "hash mismatch")
	}
	s.mu.Lock()
	s.blobs[h] = append([]byte(nil), req.GetData()...)
	s.mu.Unlock()
	return &corev1.UploadBlobResponse{BlobId: objectid.BlobID(req.GetData()), ContentHash: h, Size: int64(len(req.GetData()))}, nil
}

func (s *fakeWarmCacheServer) UploadBlobs(_ context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.UploadBlobResponse, 0, len(req.GetBlobs()))
	for _, b := range req.GetBlobs() {
		h := objectid.RawContentHash(b.GetData())
		if b.GetContentHash() != "" && b.GetContentHash() != h {
			return nil, status.Error(codes.InvalidArgument, "hash mismatch")
		}
		s.blobs[h] = append([]byte(nil), b.GetData()...)
		out = append(out, &corev1.UploadBlobResponse{BlobId: objectid.BlobID(b.GetData()), ContentHash: h, Size: int64(len(b.GetData()))})
	}
	return &corev1.UploadBlobsResponse{Blobs: out}, nil
}

func (s *fakeWarmCacheServer) UploadBlobStream(stream corev1.BlobService_UploadBlobStreamServer) error {
	var buf bytes.Buffer
	var expected string
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if init := msg.GetInit(); init != nil {
			expected = init.GetContentHash()
		}
		if data := msg.GetData(); len(data) > 0 {
			buf.Write(data)
		}
	}
	h := objectid.RawContentHash(buf.Bytes())
	if expected != "" && expected != h {
		return status.Error(codes.InvalidArgument, "hash mismatch")
	}
	s.mu.Lock()
	s.blobs[h] = append([]byte(nil), buf.Bytes()...)
	s.mu.Unlock()
	return stream.SendAndClose(&corev1.UploadBlobResponse{BlobId: objectid.BlobID(buf.Bytes()), ContentHash: h, Size: int64(buf.Len())})
}

func (s *fakeWarmCacheServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	s.mu.Lock()
	data, ok := s.blobs[req.GetContentHash()]
	tamper := s.corrupt[req.GetContentHash()]
	s.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "blob not found")
	}
	payload := append([]byte(nil), data...)
	if tamper {
		payload = append(payload, '!')
	}
	return stream.Send(&corev1.ReadBlobChunk{Data: payload, Offset: 0, ContentHash: req.GetContentHash()})
}

func (s *fakeWarmCacheServer) CommitCacheSnapshot(_ context.Context, req *corev1.CommitCacheSnapshotRequest) (*corev1.CommitCacheSnapshotResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSnapID++
	snap := &corev1.CacheSnapshot{
		Id:               "csnap_" + string(rune('a'+s.nextSnapID)),
		Account:          req.GetSlice().GetAccount(),
		Slice:            req.GetSlice(),
		MountName:        req.GetMountName(),
		Key:              req.GetKey(),
		Scope:            req.GetScope(),
		RootTreeId:       req.GetRootTreeId(),
		TotalBytes:       req.GetTotalBytes(),
		FileCount:        req.GetFileCount(),
		RetentionSeconds: req.GetRetentionSeconds(),
		ChangesetId:      req.GetChangesetId(),
	}
	s.snapshots = append(s.snapshots, snap)
	return &corev1.CommitCacheSnapshotResponse{Snapshot: snap}, nil
}

func (s *fakeWarmCacheServer) ResolveCache(_ context.Context, req *corev1.ResolveCacheRequest) (*corev1.ResolveCacheResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	allowedScopes := []string{ScopeMain}
	if req.GetScope() != "" && req.GetScope() != ScopeMain {
		allowedScopes = []string{req.GetScope(), ScopeMain}
	}
	// Exact match across allowed scopes in priority order (newest first).
	for _, sc := range allowedScopes {
		for i := len(s.snapshots) - 1; i >= 0; i-- {
			sn := s.snapshots[i]
			if sn.MountName == req.GetMountName() && sn.Scope == sc && sn.Key == req.GetKey() {
				return &corev1.ResolveCacheResponse{
					Hit:        true,
					ExactMatch: true,
					MatchedKey: sn.Key,
					Snapshot:   sn,
				}, nil
			}
		}
	}
	// Fallback prefix match across allowed scopes.
	for _, prefix := range req.GetFallbackKeys() {
		for _, sc := range allowedScopes {
			for i := len(s.snapshots) - 1; i >= 0; i-- {
				sn := s.snapshots[i]
				if sn.MountName == req.GetMountName() && sn.Scope == sc && strings.HasPrefix(sn.Key, prefix) {
					return &corev1.ResolveCacheResponse{
						Hit:                   true,
						ExactMatch:            false,
						MatchedKey:            sn.Key,
						MatchedFallbackPrefix: prefix,
						Snapshot:              sn,
					}, nil
				}
			}
		}
	}
	return &corev1.ResolveCacheResponse{Hit: false}, nil
}

func startFakeWarmCacheClients(t *testing.T, srv *fakeWarmCacheServer) (Clients, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterCacheServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		gs.Stop()
		t.Fatalf("dial: %v", err)
	}
	objCache, err := clientcache.New(filepath.Join(t.TempDir(), "objcache"))
	if err != nil {
		conn.Close()
		gs.Stop()
		t.Fatalf("clientcache.New: %v", err)
	}
	return Clients{
			Cache:       corev1.NewCacheServiceClient(conn),
			Blob:        corev1.NewBlobServiceClient(conn),
			ObjectCache: objCache,
		}, func() {
			conn.Close()
			gs.Stop()
		}
}

func TestPushAndHydrateRoundTripWithDedupModesSymlinksAndStaleCleanup(t *testing.T) {
	ctx := context.Background()
	srv := newFakeWarmCacheServer()
	clients, cleanup := startFakeWarmCacheClients(t, srv)
	defer cleanup()

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}

	// Workspace A: source + Cargo.lock + build artifacts in target/
	wsA := t.TempDir()
	appDirA := filepath.Join(wsA, "acme", "app")
	if err := os.MkdirAll(filepath.Join(appDirA, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	cacheYAML := `version: 1
mounts:
  - name: cargo-target
    mount_path: target
    key: "rust-{{os}}-{{arch}}-{{hash('Cargo.lock')}}"
    fallback_keys:
      - "rust-{{os}}-{{arch}}-"
    retention: 7d
    max_snapshots: 5
    write_on: [pass, manual]
`
	if err := os.WriteFile(filepath.Join(appDirA, ".gitslice", "cache.yaml"), []byte(cacheYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDirA, "Cargo.lock"), []byte("lock-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	targetA := filepath.Join(appDirA, "target")
	if err := os.MkdirAll(filepath.Join(targetA, "debug", "deps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(targetA, "empty-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetA, "debug", "app"), []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetA, "debug", "deps", "libfoo.rlib"), []byte("rlib-bytes-1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink("app", filepath.Join(targetA, "debug", "app-link")); err != nil {
			t.Fatal(err)
		}
		// Add an external symlink that MUST be ignored during push so it cannot poison cache.
		if err := os.Symlink("/etc/hosts", filepath.Join(targetA, "debug", "escape-link")); err != nil {
			t.Fatal(err)
		}
	}

	locsA, err := DiscoverConfigs(wsA, []string{"acme/app"})
	if err != nil || len(locsA) != 1 {
		t.Fatalf("DiscoverConfigs = %+v, err=%v", locsA, err)
	}
	mountsA, err := SelectMounts(locsA, "cargo-target")
	if err != nil || len(mountsA) != 1 {
		t.Fatalf("SelectMounts = %+v, err=%v", mountsA, err)
	}

	// Ensure secret env vars never appear in expanded cache keys.
	t.Setenv("MY_BUILD_SECRET", "super-secret-token")
	sum := sha256.Sum256([]byte("lock-v1\n"))
	wantKey := "rust-linux-amd64-" + hex.EncodeToString(sum[:])

	pushRes, err := PushMount(ctx, clients, wsA, mountsA[0].Location, mountsA[0].Mount, sliceRef, ScopeMain, PushOptions{
		OS:      "linux",
		Arch:    "amd64",
		Trigger: cachecfg.WriteOnManual,
	})
	if err != nil {
		t.Fatalf("PushMount: %v", err)
	}
	if pushRes.Key != wantKey || strings.Contains(pushRes.Key, "super-secret-token") {
		t.Fatalf("unexpected push key %q, want %q", pushRes.Key, wantKey)
	}
	if pushRes.UploadedBlobs != 3 { // 2 files + 1 manifest
		t.Fatalf("UploadedBlobs = %d, want 3", pushRes.UploadedBlobs)
	}

	// Pushing unchanged mount with BaseRootTreeID skips cleanly.
	skipRes, err := PushMount(ctx, clients, wsA, mountsA[0].Location, mountsA[0].Mount, sliceRef, ScopeMain, PushOptions{
		OS:             "linux",
		Arch:           "amd64",
		Trigger:        cachecfg.WriteOnPass,
		BaseRootTreeID: pushRes.RootTreeID,
	})
	if err != nil {
		t.Fatalf("PushMount unchanged: %v", err)
	}
	if !skipRes.Skipped || skipRes.SkippedReason != "unchanged" {
		t.Fatalf("expected unchanged skip, got %+v", skipRes)
	}

	// Workspace B: fresh workspace with a stale leftover file in target/.
	wsB := t.TempDir()
	appDirB := filepath.Join(wsB, "acme", "app")
	if err := os.MkdirAll(filepath.Join(appDirB, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDirB, ".gitslice", "cache.yaml"), []byte(cacheYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDirB, "Cargo.lock"), []byte("lock-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appDirB, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDirB, "target", "stale.o"), []byte("old-junk"), 0o644); err != nil {
		t.Fatal(err)
	}

	locsB, err := DiscoverConfigs(wsB, []string{"acme/app"})
	if err != nil || len(locsB) != 1 {
		t.Fatalf("DiscoverConfigs B: %+v, err=%v", locsB, err)
	}
	// Use a fresh empty ObjectCache for B so downloads are exercised end-to-end.
	clientsB := clients
	clientsB.ObjectCache, err = clientcache.New(filepath.Join(t.TempDir(), "objcache-b"))
	if err != nil {
		t.Fatal(err)
	}

	mountRes, err := HydrateMount(ctx, clientsB, wsB, locsB[0], locsB[0].File.Mounts[0], sliceRef, ScopeMain, MountOptions{
		OS:   "linux",
		Arch: "amd64",
	})
	if err != nil {
		t.Fatalf("HydrateMount: %v", err)
	}
	if !mountRes.Hit || !mountRes.ExactMatch || mountRes.SnapshotID != pushRes.SnapshotID {
		t.Fatalf("unexpected mountRes: %+v", mountRes)
	}

	// Verify hydrated files, executable mode, empty dir, relative symlink, no escape symlink, no stale file.
	gotBin, err := os.ReadFile(filepath.Join(appDirB, "target", "debug", "app"))
	if err != nil || string(gotBin) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("hydrated bin = %q, err=%v", gotBin, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(appDirB, "target", "debug", "app"))
		if err != nil || info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("expected executable permission preserved, mode=%v err=%v", info.Mode(), err)
		}
		linkTarget, err := os.Readlink(filepath.Join(appDirB, "target", "debug", "app-link"))
		if err != nil || linkTarget != "app" {
			t.Fatalf("hydrated symlink = %q, err=%v", linkTarget, err)
		}
		if _, err := os.Lstat(filepath.Join(appDirB, "target", "debug", "escape-link")); !os.IsNotExist(err) {
			t.Fatalf("escape-link must not be present in hydrated mount, err=%v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(appDirB, "target", "stale.o")); !os.IsNotExist(err) {
		t.Fatalf("stale.o should have been removed during hydration, err=%v", err)
	}
	if info, err := os.Stat(filepath.Join(appDirB, "target", "empty-dir")); err != nil || !info.IsDir() {
		t.Fatalf("empty-dir not preserved: err=%v", err)
	}

	// Fallback prefix test: edit Cargo.lock in B and hydrate again -> should hit fallback prefix.
	if err := os.WriteFile(filepath.Join(appDirB, "Cargo.lock"), []byte("lock-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fbRes, err := HydrateMount(ctx, clientsB, wsB, locsB[0], locsB[0].File.Mounts[0], sliceRef, ScopeMain, MountOptions{
		OS:   "linux",
		Arch: "amd64",
	})
	if err != nil {
		t.Fatalf("HydrateMount fallback: %v", err)
	}
	if !fbRes.Hit || fbRes.ExactMatch || fbRes.MatchedFallbackPrefix != "rust-linux-amd64-" {
		t.Fatalf("expected fallback hit, got %+v", fbRes)
	}

	// Modify 1 file in B and push under draft scope -> deduplicates unchanged file!
	if err := os.WriteFile(filepath.Join(appDirB, "target", "debug", "deps", "libfoo.rlib"), []byte("rlib-bytes-2"), 0o644); err != nil {
		t.Fatal(err)
	}
	draftPush, err := PushMount(ctx, clientsB, wsB, locsB[0], locsB[0].File.Mounts[0], sliceRef, "draft:cs_123", PushOptions{
		OS:          "linux",
		Arch:        "amd64",
		ChangesetID: "cs_123",
		Trigger:     cachecfg.WriteOnPass,
	})
	if err != nil {
		t.Fatalf("PushMount draft: %v", err)
	}
	if draftPush.DeduplicatedBlobs != 1 || draftPush.UploadedBlobs != 2 { // 1 unchanged file deduped; 1 modified file + 1 manifest uploaded
		t.Fatalf("expected 1 deduped + 2 uploaded blobs, got %+v", draftPush)
	}
}

func TestHydrateRejectsTamperedBlobAndSymlinkMountPath(t *testing.T) {
	ctx := context.Background()
	srv := newFakeWarmCacheServer()
	clients, cleanup := startFakeWarmCacheClients(t, srv)
	defer cleanup()

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: 1
mounts:
  - name: build
    mount_path: dist
    key: "node-{{os}}-{{arch}}"
`
	if err := os.WriteFile(filepath.Join(ws, ".gitslice", "cache.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "dist", "bundle.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	locs, err := DiscoverConfigs(ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	pushRes, err := PushMount(ctx, clients, ws, locs[0], locs[0].File.Mounts[0], sliceRef, ScopeMain, PushOptions{OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}

	// Tamper with the bundle blob on server -> HydrateMount must fail integrity check!
	bundleHash := objectid.RawContentHash([]byte("console.log(1)"))
	srv.mu.Lock()
	srv.corrupt[bundleHash] = true
	srv.mu.Unlock()

	ws2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws2, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws2, ".gitslice", "cache.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	locs2, _ := DiscoverConfigs(ws2, nil)
	freshClients := clients
	freshClients.ObjectCache, _ = clientcache.New(filepath.Join(t.TempDir(), "fresh-cache"))
	if _, err := HydrateMount(ctx, freshClients, ws2, locs2[0], locs2[0].File.Mounts[0], sliceRef, ScopeMain, MountOptions{OS: "linux", Arch: "amd64"}); err == nil || !strings.Contains(err.Error(), "integrity mismatch") {
		t.Fatalf("expected blob integrity mismatch error, got %v (pushRes=%+v)", err, pushRes)
	}

	// Symlinked mount_path inside workspace must be rejected!
	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(ws2, "dist")); err != nil {
			t.Fatal(err)
		}
		if _, err := HydrateMount(ctx, freshClients, ws2, locs2[0], locs2[0].File.Mounts[0], sliceRef, ScopeMain, MountOptions{OS: "linux", Arch: "amd64"}); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink mount_path rejection, got %v", err)
		}
	}
}

func TestHydrateMountThroughSymlinkedWorkspaceRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinked workspace root test requires POSIX symlinks")
	}
	ctx := context.Background()
	srv := newFakeWarmCacheServer()
	clients, cleanup := startFakeWarmCacheClients(t, srv)
	defer cleanup()

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	cfgYAML := `version: 1
mounts:
  - name: build
    mount_path: target
    key: "go-{{os}}-{{arch}}"
`
	// Push a snapshot from workspace A.
	wsA := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsA, "acme", "app", ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, "acme", "app", ".gitslice", "cache.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsA, "acme", "app", "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, "acme", "app", "target", "cache.a"), []byte("warm-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	locsA, err := DiscoverConfigs(wsA, []string{"acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PushMount(ctx, clients, wsA, locsA[0], locsA[0].File.Mounts[0], sliceRef, ScopeMain, PushOptions{OS: "darwin", Arch: "arm64"}); err != nil {
		t.Fatalf("PushMount: %v", err)
	}

	// Hydrate into workspace B addressed through a symlinked parent path (simulating macOS /var -> /private/var).
	realParent := t.TempDir()
	realWS := filepath.Join(realParent, "real-ws")
	if err := os.MkdirAll(filepath.Join(realWS, "acme", "app", ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realWS, "acme", "app", ".gitslice", "cache.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	linkParent := t.TempDir()
	symlinkWS := filepath.Join(linkParent, "linked-ws")
	if err := os.Symlink(realWS, symlinkWS); err != nil {
		t.Fatal(err)
	}

	locsB, err := DiscoverConfigs(symlinkWS, []string{"acme/app"})
	if err != nil || len(locsB) != 1 {
		t.Fatalf("DiscoverConfigs via symlinked root: locs=%+v err=%v", locsB, err)
	}
	res, err := HydrateMount(ctx, clients, symlinkWS, locsB[0], locsB[0].File.Mounts[0], sliceRef, ScopeMain, MountOptions{OS: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("HydrateMount via symlinked workspace root failed: %v", err)
	}
	if !res.Hit || res.FilesHydrated != 1 {
		t.Fatalf("unexpected hydrate result: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(realWS, "acme", "app", "target", "cache.a"))
	if err != nil || string(got) != "warm-bytes" {
		t.Fatalf("hydrated file via symlinked root = %q, err=%v", got, err)
	}
}

func TestDiscoverConfigsUnifiedConfigPrecedenceAndFallback(t *testing.T) {
	wsDir := t.TempDir()
	cfgDir := filepath.Join(wsDir, ".gitslice")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyYAML := `version: 1
mounts:
  - name: legacy-mount
    mount_path: target
    key: "legacy-{{os}}-{{arch}}"
`
	unifiedYAML := `version: 1
cache:
  mounts:
    - name: unified-mount
      mount_path: target
      key: "unified-{{os}}-{{arch}}"
`
	if err := os.WriteFile(filepath.Join(cfgDir, "cache.yaml"), []byte(legacyYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(unifiedYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	locs, err := DiscoverConfigs(wsDir, nil)
	if err != nil {
		t.Fatalf("DiscoverConfigs unified: %v", err)
	}
	if len(locs) != 1 || filepath.Base(locs[0].ConfigPath) != "config.yaml" || locs[0].File.Mounts[0].Name != "unified-mount" {
		t.Fatalf("expected unified config.yaml to win, got %+v", locs)
	}

	// config.yaml without cache section falls back to legacy cache.yaml.
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("version: 1\nmerge:\n  rules: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	locs, err = DiscoverConfigs(wsDir, nil)
	if err != nil {
		t.Fatalf("DiscoverConfigs fallback: %v", err)
	}
	if len(locs) != 1 || filepath.Base(locs[0].ConfigPath) != "cache.yaml" || locs[0].File.Mounts[0].Name != "legacy-mount" {
		t.Fatalf("expected fallback to legacy cache.yaml, got %+v", locs)
	}
}
