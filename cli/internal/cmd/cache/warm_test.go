package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type fakeWarmRPCServer struct {
	corev1.UnimplementedCacheServiceServer
	corev1.UnimplementedBlobServiceServer

	mu         sync.Mutex
	blobs      map[string][]byte
	snapshots  []*corev1.CacheSnapshot
	nextSnapID int
}

func newFakeWarmRPCServer() *fakeWarmRPCServer {
	return &fakeWarmRPCServer{blobs: map[string][]byte{}}
}

func (s *fakeWarmRPCServer) GetBlobStatus(_ context.Context, req *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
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

func (s *fakeWarmRPCServer) UploadBlob(_ context.Context, req *corev1.UploadBlobRequest) (*corev1.UploadBlobResponse, error) {
	h := objectid.RawContentHash(req.GetData())
	s.mu.Lock()
	s.blobs[h] = append([]byte(nil), req.GetData()...)
	s.mu.Unlock()
	return &corev1.UploadBlobResponse{BlobId: objectid.BlobID(req.GetData()), ContentHash: h, Size: int64(len(req.GetData()))}, nil
}

func (s *fakeWarmRPCServer) UploadBlobs(_ context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*corev1.UploadBlobResponse, 0, len(req.GetBlobs()))
	for _, b := range req.GetBlobs() {
		h := objectid.RawContentHash(b.GetData())
		s.blobs[h] = append([]byte(nil), b.GetData()...)
		out = append(out, &corev1.UploadBlobResponse{BlobId: objectid.BlobID(b.GetData()), ContentHash: h, Size: int64(len(b.GetData()))})
	}
	return &corev1.UploadBlobsResponse{Blobs: out}, nil
}

func (s *fakeWarmRPCServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	s.mu.Lock()
	data, ok := s.blobs[req.GetContentHash()]
	s.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "blob not found")
	}
	return stream.Send(&corev1.ReadBlobChunk{Data: append([]byte(nil), data...), Offset: 0, ContentHash: req.GetContentHash()})
}

func (s *fakeWarmRPCServer) CommitCacheSnapshot(_ context.Context, req *corev1.CommitCacheSnapshotRequest) (*corev1.CommitCacheSnapshotResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSnapID++
	snap := &corev1.CacheSnapshot{
		Id:                "csnap_" + string(rune('0'+s.nextSnapID)),
		Account:           req.GetSlice().GetAccount(),
		Slice:             req.GetSlice(),
		MountName:         req.GetMountName(),
		Key:               req.GetKey(),
		Scope:             req.GetScope(),
		RootTreeId:        req.GetRootTreeId(),
		TotalBytes:        req.GetTotalBytes(),
		FileCount:         req.GetFileCount(),
		RetentionSeconds:  req.GetRetentionSeconds(),
		ExpiresAt:         "2026-12-19T00:00:00Z",
		CreatedByUsername: "alice",
		ChangesetId:       req.GetChangesetId(),
	}
	s.snapshots = append(s.snapshots, snap)
	return &corev1.CommitCacheSnapshotResponse{Snapshot: snap}, nil
}

func (s *fakeWarmRPCServer) ResolveCache(_ context.Context, req *corev1.ResolveCacheRequest) (*corev1.ResolveCacheResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	allowed := []string{"main"}
	if req.GetScope() != "" && req.GetScope() != "main" {
		allowed = []string{req.GetScope(), "main"}
	}
	for _, sc := range allowed {
		for i := len(s.snapshots) - 1; i >= 0; i-- {
			sn := s.snapshots[i]
			if sn.MountName == req.GetMountName() && sn.Scope == sc && sn.Key == req.GetKey() {
				return &corev1.ResolveCacheResponse{Hit: true, ExactMatch: true, MatchedKey: sn.Key, Snapshot: sn}, nil
			}
		}
	}
	for _, prefix := range req.GetFallbackKeys() {
		for _, sc := range allowed {
			for i := len(s.snapshots) - 1; i >= 0; i-- {
				sn := s.snapshots[i]
				if sn.MountName == req.GetMountName() && sn.Scope == sc && strings.HasPrefix(sn.Key, prefix) {
					return &corev1.ResolveCacheResponse{Hit: true, ExactMatch: false, MatchedKey: sn.Key, MatchedFallbackPrefix: prefix, Snapshot: sn}, nil
				}
			}
		}
	}
	return &corev1.ResolveCacheResponse{Hit: false}, nil
}

func (s *fakeWarmRPCServer) ListCacheSnapshots(_ context.Context, req *corev1.ListCacheSnapshotsRequest) (*corev1.ListCacheSnapshotsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*corev1.CacheSnapshot
	for _, sn := range s.snapshots {
		if req.GetMountName() != "" && sn.MountName != req.GetMountName() {
			continue
		}
		if req.GetScope() != "" && sn.Scope != req.GetScope() {
			continue
		}
		out = append(out, sn)
	}
	return &corev1.ListCacheSnapshotsResponse{Snapshots: out}, nil
}

func (s *fakeWarmRPCServer) DeleteCacheSnapshot(_ context.Context, req *corev1.DeleteCacheSnapshotRequest) (*corev1.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, sn := range s.snapshots {
		if sn.Id == req.GetSnapshotId() {
			s.snapshots = append(s.snapshots[:i], s.snapshots[i+1:]...)
			return &corev1.Empty{}, nil
		}
	}
	return nil, status.Error(codes.NotFound, "snapshot not found")
}

type warmTestSession struct {
	ctx   context.Context
	conn  *grpc.ClientConn
	slice *corev1.SliceRef
}

func (s *warmTestSession) Config() workspace.UserConfig                { return workspace.UserConfig{} }
func (s *warmTestSession) Conn() *grpc.ClientConn                      { return s.conn }
func (s *warmTestSession) Ctx() context.Context                        { return s.ctx }
func (s *warmTestSession) AuthCtx(ctx context.Context) context.Context { return ctx }
func (s *warmTestSession) DefaultAccount() (string, error)             { return s.slice.Account, nil }
func (s *warmTestSession) ResolveAccount(raw string) (string, error)   { return raw, nil }
func (s *warmTestSession) ActiveAccount() (string, error)              { return s.slice.Account, nil }
func (s *warmTestSession) PersonalAccountSlug() (string, error)        { return s.slice.Account, nil }
func (s *warmTestSession) ResolveSliceRef(value string, _ bool) (*corev1.SliceRef, error) {
	if value != "" {
		return clibase.ParseSliceRef(value)
	}
	return s.slice, nil
}
func (s *warmTestSession) ResolveOptionalSliceRef(value string) (*corev1.SliceRef, error) {
	return s.ResolveSliceRef(value, true)
}
func (s *warmTestSession) GetChangeset(string) (*corev1.Changeset, error)     { return nil, nil }
func (s *warmTestSession) Auth() corev1.AuthServiceClient                     { return nil }
func (s *warmTestSession) Slice() corev1.SliceServiceClient                   { return nil }
func (s *warmTestSession) Changeset() corev1.ChangesetServiceClient           { return nil }
func (s *warmTestSession) ChangesetStack() corev1.ChangesetStackServiceClient { return nil }
func (s *warmTestSession) Repository() corev1.RepositoryServiceClient         { return nil }
func (s *warmTestSession) Blob() corev1.BlobServiceClient                     { return corev1.NewBlobServiceClient(s.conn) }
func (s *warmTestSession) Runner() corev1.RunnerServiceClient                 { return nil }
func (s *warmTestSession) Check() corev1.CheckServiceClient                   { return nil }
func (s *warmTestSession) Secret() corev1.SecretServiceClient                 { return nil }
func (s *warmTestSession) Automation() corev1.AutomationServiceClient         { return nil }
func (s *warmTestSession) Notification() corev1.NotificationServiceClient     { return nil }
func (s *warmTestSession) Issue() corev1.IssueServiceClient                   { return nil }
func (s *warmTestSession) Decision() corev1.DecisionServiceClient             { return nil }

type warmTestApp struct {
	stubApp
	ws   workspace.Config
	conn *grpc.ClientConn
}

func (a *warmTestApp) ReadWorkspaceConfig() (workspace.Config, error) { return a.ws, nil }
func (a *warmTestApp) WithSession(ctx context.Context, fn func(clibase.Session) error) error {
	return fn(&warmTestSession{
		ctx:   ctx,
		conn:  a.conn,
		slice: &corev1.SliceRef{Account: a.ws.Account, Slice: a.ws.Slice},
	})
}

func TestCacheMountPushListDeleteEndToEnd(t *testing.T) {
	srv := newFakeWarmRPCServer()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterCacheServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Seed workspace with .gs/slice.json, .gitslice/cache.yaml, Cargo.lock, and target/
	wsRoot := t.TempDir()
	appDir := filepath.Join(wsRoot, "acme", "app")
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appDir, ".gitslice"), 0o755); err != nil {
		t.Fatal(err)
	}
	wsCfg := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
	}
	if err := workspace.WriteJSONFile(filepath.Join(wsRoot, ".gs", "slice.json"), wsCfg, 0o644); err != nil {
		t.Fatal(err)
	}
	cacheYAML := `version: 1
mounts:
  - name: cargo-target
    mount_path: target
    key: "rust-{{os}}-{{arch}}-{{hash('Cargo.lock')}}"
    fallback_keys:
      - "rust-{{os}}-{{arch}}-"
    write_on: [pass, manual]
  - name: ci-only
    mount_path: ci-cache
    key: "ci-{{os}}-{{arch}}"
    write_on: [pass]
`
	if err := os.WriteFile(filepath.Join(appDir, ".gitslice", "cache.yaml"), []byte(cacheYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "Cargo.lock"), []byte("lock-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appDir, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "target", "artifact.o"), []byte("compiled-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appDir, "ci-cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "ci-cache", "ci.bin"), []byte("ci-only-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := &warmTestApp{
		stubApp: stubApp{
			cwd:  wsRoot,
			home: t.TempDir(),
			env:  map[string]string{"GITSLICE_CACHE_DIR": filepath.Join(t.TempDir(), "objcache")},
		},
		ws:   wsCfg,
		conn: conn,
	}

	// 1. `gs cache push --json` pushes cargo-target and skips ci-only (write_on: [pass]).
	opts := &clibase.Options{Format: "json"}
	cmd := NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"push"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs cache push: %v", err)
	}
	var pushOut PushOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &pushOut); err != nil {
		t.Fatalf("decode push json: %v\n%s", err, app.stdout.String())
	}
	if pushOut.Pushed != 1 || pushOut.Skipped != 1 {
		t.Fatalf("pushOut = %+v, want Pushed=1 Skipped=1", pushOut)
	}
	snapID := pushOut.Mounts[0].SnapshotID

	// 2. `gs cache push --name ci-only --force --changeset cs_42 --json` pushes ci-only to draft:cs_42.
	app.stdout.Reset()
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"push", "--name", "ci-only", "--force", "--changeset", "cs_42"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs cache push --force: %v", err)
	}
	var forceOut PushOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &forceOut); err != nil {
		t.Fatalf("decode force push json: %v", err)
	}
	if forceOut.Scope != "draft:cs_42" || forceOut.Pushed != 1 {
		t.Fatalf("forceOut = %+v, want scope=draft:cs_42 pushed=1", forceOut)
	}

	// 3. `gs cache list --json` returns both snapshots.
	app.stdout.Reset()
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"list"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs cache list: %v", err)
	}
	var listOut ListOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &listOut); err != nil {
		t.Fatalf("decode list json: %v", err)
	}
	if len(listOut.Snapshots) != 2 {
		t.Fatalf("list snapshots = %d, want 2", len(listOut.Snapshots))
	}

	// 4. Delete local target/ and run `gs cache mount --name cargo-target --json` -> hydrates artifact.o!
	if err := os.RemoveAll(filepath.Join(appDir, "target")); err != nil {
		t.Fatal(err)
	}
	app.stdout.Reset()
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"mount", "--name", "cargo-target"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs cache mount: %v", err)
	}
	var mountOut MountOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &mountOut); err != nil {
		t.Fatalf("decode mount json: %v", err)
	}
	if mountOut.Hits != 1 || mountOut.Misses != 0 {
		t.Fatalf("mountOut = %+v, want Hits=1 Misses=0", mountOut)
	}
	got, err := os.ReadFile(filepath.Join(appDir, "target", "artifact.o"))
	if err != nil || string(got) != "compiled-bytes" {
		t.Fatalf("hydrated target/artifact.o = %q, err=%v", got, err)
	}

	// 5. `gs cache delete <snapID> --json` removes snapshot.
	app.stdout.Reset()
	cmd = NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"delete", snapID})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs cache delete: %v", err)
	}
	var delOut DeleteOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &delOut); err != nil {
		t.Fatalf("decode delete json: %v", err)
	}
	if !delOut.Deleted || delOut.SnapshotID != snapID {
		t.Fatalf("delOut = %+v", delOut)
	}
}

func TestCacheListTextOutput(t *testing.T) {
	var buf bytes.Buffer
	_ = buf
	srv := newFakeWarmRPCServer()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	corev1.RegisterCacheServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	app := &warmTestApp{
		stubApp: stubApp{cwd: t.TempDir(), home: t.TempDir()},
		ws:      workspace.Config{Account: "acme", Slice: "app"},
		conn:    conn,
	}
	opts := &clibase.Options{Format: "text"}
	cmd := NewCommand(app, opts, Deps{})
	cmd.SetArgs([]string{"list"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("gs cache list text: %v", err)
	}
	if !strings.Contains(app.stdout.String(), "no warm build-cache snapshots found") {
		t.Fatalf("unexpected text output: %q", app.stdout.String())
	}
}
