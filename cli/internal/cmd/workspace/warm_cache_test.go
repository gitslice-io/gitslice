package workspace

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type fakeInitWarmServer struct {
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedCacheServiceServer
	corev1.UnimplementedBlobServiceServer

	mu       sync.Mutex
	files    map[string][]byte
	blobs    map[string][]byte
	snapshot *corev1.CacheSnapshot
}

func (s *fakeInitWarmServer) Checkout(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
	if err := stream.Send(&corev1.CheckoutResponse{
		Part: &corev1.CheckoutResponse_Header{
			Header: &corev1.CheckoutHeader{
				Slice: &corev1.Slice{
					Id:             "sl_1",
					Ref:            req.GetSlice(),
					DefinitionHash: "defhash1",
					Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
				},
				CommitId: "sha256:" + strings.Repeat("1", 64),
			},
		},
	}); err != nil {
		return err
	}
	var entries []*corev1.TreeEntry
	var contents []*corev1.CheckoutContent
	for p, data := range s.files {
		h := objectid.RawContentHash(data)
		entries = append(entries, &corev1.TreeEntry{
			Path:        p,
			Kind:        corev1.EntryKind_ENTRY_KIND_FILE,
			ContentHash: h,
			Size:        int64(len(data)),
			Mode:        0o644,
		})
		contents = append(contents, &corev1.CheckoutContent{
			ContentHash: h,
			Data:        data,
		})
	}
	if err := stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Entries{Entries: &corev1.CheckoutEntries{Entries: entries}}}); err != nil {
		return err
	}
	return stream.Send(&corev1.CheckoutResponse{Part: &corev1.CheckoutResponse_Contents{Contents: &corev1.CheckoutContents{Contents: contents}}})
}

func (s *fakeInitWarmServer) ResolvePath(context.Context, *corev1.ResolvePathRequest) (*corev1.ResolvePathResponse, error) {
	return nil, status.Error(codes.NotFound, "not found")
}

func (s *fakeInitWarmServer) ResolveCache(_ context.Context, req *corev1.ResolveCacheRequest) (*corev1.ResolveCacheResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapshot == nil || s.snapshot.MountName != req.GetMountName() {
		return &corev1.ResolveCacheResponse{Hit: false}, nil
	}
	return &corev1.ResolveCacheResponse{
		Hit:        true,
		ExactMatch: true,
		MatchedKey: s.snapshot.Key,
		Snapshot:   s.snapshot,
	}, nil
}

func (s *fakeInitWarmServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	s.mu.Lock()
	data, ok := s.blobs[req.GetContentHash()]
	s.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "blob not found")
	}
	return stream.Send(&corev1.ReadBlobChunk{Data: data, Offset: 0, ContentHash: req.GetContentHash()})
}

type initWarmTestApp struct {
	stubApp
	addr string
}

func (a *initWarmTestApp) ReadUserConfig() (wsmeta.UserConfig, error) {
	return wsmeta.UserConfig{ServerAddr: a.addr}, nil
}

func (a *initWarmTestApp) DialServer(_ context.Context, addr string) (*grpc.ClientConn, error) {
	return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
}

func TestInitWarmCacheHydratesOnHitAndSucceedsOnMiss(t *testing.T) {
	artifactData := []byte("precompiled-rlib-content")
	artifactHash := objectid.RawContentHash(artifactData)
	manifestBytes, err := cachecfg.EncodeSnapshotManifest(cachecfg.SnapshotManifest{
		Entries: []cachecfg.SnapshotManifestEntry{{
			Path:        "debug/libapp.rlib",
			Kind:        cachecfg.SnapshotEntryFile,
			ContentHash: artifactHash,
			Mode:        0o644,
			Size:        int64(len(artifactData)),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifestHash := objectid.RawContentHash(manifestBytes)

	cacheYAML := `version: 1
mounts:
  - name: cargo-target
    mount_path: target
    key: "rust-{{os}}-{{arch}}-{{hash('Cargo.lock')}}"
    fallback_keys:
      - "rust-{{os}}-{{arch}}-"
`

	srv := &fakeInitWarmServer{
		files: map[string][]byte{
			"/acme/app/.gitslice/cache.yaml": []byte(cacheYAML),
			"/acme/app/Cargo.lock":           []byte("lock-v1\n"),
		},
		blobs: map[string][]byte{
			artifactHash: artifactData,
			manifestHash: manifestBytes,
		},
		snapshot: &corev1.CacheSnapshot{
			Id:         "csnap_warm1",
			MountName:  "cargo-target",
			Key:        "rust-linux-amd64-exact",
			Scope:      "main",
			RootTreeId: manifestHash,
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(gs, srv)
	corev1.RegisterCacheServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()

	cacheDir := filepath.Join(t.TempDir(), "objcache")
	objCache, err := clientcache.New(cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Warm cache HIT via `gs init --warm-cache --json`.
	dirHit := t.TempDir()
	appHit := &initWarmTestApp{
		stubApp: stubApp{cwd: dirHit, home: t.TempDir()},
		addr:    lis.Addr().String(),
	}
	deps := Deps{
		ObjectCache: func() (*clientcache.ObjectCache, error) { return objCache, nil },
	}
	opts := clibase.Options{Format: "json"}
	if err := RunInitWithOptions(appHit, deps, context.Background(), opts, "acme:app", InitOptions{WarmCache: true}); err != nil {
		t.Fatalf("RunInitWithOptions hit: %v", err)
	}
	gotArtifact, err := os.ReadFile(filepath.Join(dirHit, "acme", "app", "target", "debug", "libapp.rlib"))
	if err != nil || string(gotArtifact) != string(artifactData) {
		t.Fatalf("hydrated warm cache artifact = %q, err=%v", gotArtifact, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(appHit.stdout.Bytes(), &payload); err != nil {
		t.Fatalf("decode init json: %v\n%s", err, appHit.stdout.String())
	}
	wc, ok := payload["warm_cache"].(map[string]any)
	if !ok || wc["hits"].(float64) != 1 || wc["misses"].(float64) != 0 {
		t.Fatalf("unexpected warm_cache json payload: %#v", payload["warm_cache"])
	}

	// 2. Warm cache MISS via `gs init --warm-cache` succeeds best-effort with clear output.
	srv.mu.Lock()
	srv.snapshot = nil
	srv.mu.Unlock()

	dirMiss := t.TempDir()
	appMiss := &initWarmTestApp{
		stubApp: stubApp{cwd: dirMiss, home: t.TempDir()},
		addr:    lis.Addr().String(),
	}
	if err := RunInitWithOptions(appMiss, deps, context.Background(), clibase.Options{Format: "text"}, "acme:app", InitOptions{WarmCache: true}); err != nil {
		t.Fatalf("RunInitWithOptions miss should succeed best-effort: %v", err)
	}
	if !strings.Contains(appMiss.stdout.String(), "warm cache cargo-target (acme/app/target): miss (cold build)") {
		t.Fatalf("expected clear miss message in stdout, got:\n%s", appMiss.stdout.String())
	}
}
