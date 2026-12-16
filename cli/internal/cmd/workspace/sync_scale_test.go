package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	wsmeta "gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type stubLazySyncServer struct {
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedBlobServiceServer

	headCommitID  string
	defHash       string
	commits       []*corev1.Commit
	deltaEntries  []*corev1.TreeEntry
	removedPaths  []string
	checkoutCalls atomic.Int32
	readFileCalls atomic.Int32
}

func (s *stubLazySyncServer) GetRef(_ context.Context, _ *corev1.GetRefRequest) (*corev1.Ref, error) {
	return &corev1.Ref{Name: "refs/global/main", CommitId: s.headCommitID}, nil
}

func (s *stubLazySyncServer) ListCommits(_ context.Context, _ *corev1.ListCommitsRequest) (*corev1.ListCommitsResponse, error) {
	return &corev1.ListCommitsResponse{Commits: s.commits}, nil
}

func (s *stubLazySyncServer) Checkout(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
	s.checkoutCalls.Add(1)
	isDelta := req.GetSinceCommitId() != "" && req.GetSinceDefinitionHash() == s.defHash
	if err := stream.Send(&corev1.CheckoutResponse{
		Part: &corev1.CheckoutResponse_Header{
			Header: &corev1.CheckoutHeader{
				CommitId: req.GetCommitId(),
				Delta:    isDelta,
			},
		},
	}); err != nil {
		return err
	}
	if len(s.deltaEntries) > 0 {
		if err := stream.Send(&corev1.CheckoutResponse{
			Part: &corev1.CheckoutResponse_Entries{
				Entries: &corev1.CheckoutEntries{Entries: s.deltaEntries},
			},
		}); err != nil {
			return err
		}
	}
	if len(s.removedPaths) > 0 {
		if err := stream.Send(&corev1.CheckoutResponse{
			Part: &corev1.CheckoutResponse_Removed{
				Removed: &corev1.CheckoutRemoved{Paths: s.removedPaths},
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *stubLazySyncServer) ReadFile(_ context.Context, _ *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error) {
	s.readFileCalls.Add(1)
	return &corev1.ReadFileResponse{}, nil
}

func startStubLazySyncConn(t *testing.T, srv *stubLazySyncServer) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(gs, srv)
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

type mockLazyTreeLoader struct {
	dirsByCommit map[string]map[string][]lazyfs.BaseEntry
}

func (l *mockLazyTreeLoader) ListDir(_ context.Context, commitID, dirPath string) ([]lazyfs.BaseEntry, error) {
	return append([]lazyfs.BaseEntry(nil), l.dirsByCommit[commitID][dirPath]...), nil
}

func TestLazyTreeSyncDetectsAndInvalidatesUnloadedDirectoryEdit(t *testing.T) {
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	gsDir := filepath.Join(wsDir, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ws := wsmeta.Config{
		Account:        "acme",
		Slice:          "app",
		BaseCommitID:   "c1",
		DefinitionHash: "def-1",
		IncludedPaths:  []string{"/acme/app"},
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "state.json"), wsmeta.State{BaseCommitID: "c1"}, 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed a full .gs/base_snapshot.bin with 2 files so we can verify --lazy-tree
	// sync NEVER truncates or overwrites it with a partial lazy manifest dump.
	initialSnap := wsmeta.BaseSnapshot{
		CommitID: "c1",
		Files: map[string]wsmeta.BaseSnapshotFile{
			"/acme/app/a.txt":                 {Path: "/acme/app/a.txt", RelPath: "acme/app/a.txt", ContentHash: "sha256:keep1", Mode: 0o100644, Size: 5},
			"/acme/app/unloaded/deep/file.go": {Path: "/acme/app/unloaded/deep/file.go", RelPath: "acme/app/unloaded/deep/file.go", ContentHash: "sha256:old", Mode: 0o100644, Size: 10},
		},
	}
	if err := wsmeta.WriteBaseSnapshot(wsDir, initialSnap); err != nil {
		t.Fatal(err)
	}
	origSnapBytes, err := os.ReadFile(filepath.Join(gsDir, "base_snapshot.bin"))
	if err != nil {
		t.Fatal(err)
	}

	loader := &mockLazyTreeLoader{
		dirsByCommit: map[string]map[string][]lazyfs.BaseEntry{
			"c1": {
				"/acme":              {{Path: "/acme/app", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}},
				"/acme/app":          {{Path: "/acme/app/unloaded", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}},
				"/acme/app/unloaded": {{Path: "/acme/app/unloaded/deep", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}},
				"/acme/app/unloaded/deep": {
					{Path: "/acme/app/unloaded/deep/file.go", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 10, ContentHash: "sha256:old"},
				},
			},
			"c2": {
				"/acme":              {{Path: "/acme/app", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}},
				"/acme/app":          {{Path: "/acme/app/unloaded", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}},
				"/acme/app/unloaded": {{Path: "/acme/app/unloaded/deep", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}},
				"/acme/app/unloaded/deep": {
					{Path: "/acme/app/unloaded/deep/file.go", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 12, ContentHash: "sha256:new"},
				},
			},
		},
	}
	rootEntries := []lazyfs.BaseEntry{{Path: "/acme", Kind: lazyfs.KindDir, Mode: lazyfs.ModeDir}}
	oldManifest, err := lazyfs.NewLazyManifest("c1", rootEntries, loader)
	if err != nil {
		t.Fatal(err)
	}
	newManifest, err := lazyfs.NewLazyManifest("c2", rootEntries, loader)
	if err != nil {
		t.Fatal(err)
	}

	srv := &stubLazySyncServer{
		headCommitID: "c2",
		defHash:      "def-1",
		commits: []*corev1.Commit{
			{
				Id:           "c2",
				ParentIds:    []string{"c1"},
				ChangedPaths: []string{"/acme/app/unloaded/deep/file.go"},
			},
		},
	}
	conn := startStubLazySyncConn(t, srv)
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	app := &stubApp{cwd: wsDir, home: homeDir, ws: ws}

	var invalidatedPaths []string
	var rebasedCommit string
	deps := Deps{
		ObjectCache: func() (*clientcache.ObjectCache, error) { return cache, nil },
		FetchEditsSnapshot: func(_ *LazyHandle) (*LazyEditsSnapshot, error) {
			return &LazyEditsSnapshot{BaseCommit: "c1"}, nil
		},
		ReportedEditsFromSnapshot: func(_ context.Context, _ *LazyHandle, _ wsmeta.Config, _ *LazyEditsSnapshot) (*worktree.Edits, error) {
			return &worktree.Edits{Files: map[string]worktree.WorkingFile{}}, nil
		},
		LazyListingAt: func(_ context.Context, _ *grpc.ClientConn, _ wsmeta.UserConfig, _ *LazyHandle, commitID string) (*lazyfs.Manifest, error) {
			if commitID == "c1" {
				return oldManifest, nil
			}
			return newManifest, nil
		},
		RebaseLazyWorkspace: func(_ *LazyHandle, nm *lazyfs.Manifest, _ func(lazyfs.Edit) mountd.Resolution) (mountd.ControlReply, error) {
			rebasedCommit = nm.CommitID()
			return mountd.ControlReply{BaseCommit: nm.CommitID()}, nil
		},
		CallMountDaemon: func(_ string, req mountd.ControlRequest) (mountd.ControlReply, error) {
			if req.Op == "invalidate" {
				invalidatedPaths = append(invalidatedPaths, req.Paths...)
			}
			return mountd.ControlReply{}, nil
		},
	}

	lazy := &LazyHandle{
		ID:         "0123456789abcdef",
		Root:       wsDir,
		Rec:        mountd.Record{ID: "0123456789abcdef", BaseCommit: "c1", DefinitionHash: "def-1", LazyTree: true},
		BaseCommit: "c1",
		LazyTree:   true,
	}

	repo := corev1.NewRepositoryServiceClient(conn)
	err = runLazyMovingSync(app, deps, context.Background(), context.Background(), clibase.Options{Format: "json"}, conn, wsmeta.UserConfig{ServerAddr: "bufnet"}, repo, ws, wsmeta.State{BaseCommitID: "c1"}, lazy, "c1", "c2", SyncMergeLine, false)
	if err != nil {
		t.Fatalf("runLazyMovingSync: %v", err)
	}
	if srv.checkoutCalls.Load() != 0 {
		t.Fatalf("Checkout called %d times on --lazy-tree sync, want 0", srv.checkoutCalls.Load())
	}

	var out SyncOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal SyncOutput: %v (raw=%s)", err, app.stdout.String())
	}
	if !slices.Contains(out.UpdatedPaths, "/acme/app/unloaded/deep/file.go") {
		t.Fatalf("UpdatedPaths = %v, want /acme/app/unloaded/deep/file.go", out.UpdatedPaths)
	}
	if rebasedCommit != "c2" {
		t.Fatalf("rebasedCommit = %q, want c2", rebasedCommit)
	}
	if !slices.Contains(invalidatedPaths, "/acme/app/unloaded/deep/file.go") || !slices.Contains(invalidatedPaths, "/acme/app/unloaded/deep") {
		t.Fatalf("CallMountDaemon invalidate paths = %v, want /acme/app/unloaded/deep/file.go and its parent dir", invalidatedPaths)
	}

	// Verify .gs/base_snapshot.bin was NEVER overwritten or truncated.
	afterSnapBytes, err := os.ReadFile(filepath.Join(gsDir, "base_snapshot.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(origSnapBytes, afterSnapBytes) {
		t.Fatal(".gs/base_snapshot.bin was modified/truncated during --lazy-tree sync")
	}
}

type spySyncDriver struct {
	remoteCalls atomic.Int32
	working     map[string]worktree.WorkingFile
}

func (d *spySyncDriver) IsLazy() bool { return false }
func (d *spySyncDriver) WorkingFiles(context.Context, *grpc.ClientConn, wsmeta.UserConfig, wsmeta.Config, wsmeta.BaseSnapshot) (map[string]worktree.WorkingFile, error) {
	return d.working, nil
}
func (d *spySyncDriver) RemoteFiles(context.Context, context.Context, *grpc.ClientConn, wsmeta.UserConfig, corev1.RepositoryServiceClient, wsmeta.Config, string) (map[string]worktree.RemoteFile, error) {
	d.remoteCalls.Add(1)
	return nil, nil
}
func (d *spySyncDriver) BackupUncommitted([]string) (string, error) { return "", nil }
func (d *spySyncDriver) ApplySyncPlan(context.Context, context.Context, corev1.RepositoryServiceClient, *clientcache.ObjectCache, wsmeta.Config, string, string, wsmeta.BaseSnapshot, map[string]worktree.WorkingFile, map[string]worktree.RemoteFile, worktree.SyncPlan, bool, bool) error {
	return nil
}
func (d *spySyncDriver) ApplyStackSnapshot(context.Context, *grpc.ClientConn, wsmeta.UserConfig, wsmeta.Config, *corev1.ChangesetStack, *wsmeta.State, string, wsmeta.BaseSnapshot) error {
	return nil
}

func TestEagerSyncNoOpSkipsRemoteWorkspaceFilesAndBaseSnapshotRewrite(t *testing.T) {
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	gsDir := filepath.Join(wsDir, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ws := wsmeta.Config{Account: "acme", Slice: "app", BaseCommitID: "c1", IncludedPaths: []string{"/acme/app"}}
	state := wsmeta.State{BaseCommitID: "c1"}
	if err := wsmeta.WriteJSONFile(filepath.Join(gsDir, "slice.json"), ws, 0o644); err != nil {
		t.Fatal(err)
	}
	base := wsmeta.BaseSnapshot{
		CommitID: "c1",
		Files: map[string]wsmeta.BaseSnapshotFile{
			"/acme/app/a.go": {Path: "/acme/app/a.go", RelPath: "acme/app/a.go", ContentHash: "sha256:aaa", Mode: 0o100644, Size: 10},
		},
	}
	if err := wsmeta.WriteBaseSnapshot(wsDir, base); err != nil {
		t.Fatal(err)
	}
	snapPath := filepath.Join(gsDir, "base_snapshot.bin")
	beforeStat, err := os.Stat(snapPath)
	if err != nil {
		t.Fatal(err)
	}

	app := &stubApp{cwd: wsDir, home: homeDir, ws: ws}

	var commitBaseCalls atomic.Int32
	deps := Deps{
		CommitWorkspaceBase: func(wsmeta.Config, wsmeta.State, wsmeta.BaseSnapshot, *wsmeta.ConflictState) error {
			commitBaseCalls.Add(1)
			return nil
		},
	}
	driver := &spySyncDriver{
		working: map[string]worktree.WorkingFile{
			"/acme/app/a.go": {BaseSnapshotFile: base.Files["/acme/app/a.go"]},
		},
	}

	if err := runWorkspaceSyncWithDriver(app, deps, context.Background(), context.Background(), clibase.Options{Format: "json"}, nil, wsmeta.UserConfig{}, nil, ws, state, base, "c1", "c1", SyncMergeLine, false, wsDir, driver); err != nil {
		t.Fatalf("runWorkspaceSyncWithDriver no-op: %v", err)
	}
	if driver.remoteCalls.Load() != 0 {
		t.Fatalf("RemoteFiles called %d times on no-op sync, want 0", driver.remoteCalls.Load())
	}
	if commitBaseCalls.Load() != 0 {
		t.Fatalf("CommitWorkspaceBase called %d times on no-op sync, want 0", commitBaseCalls.Load())
	}
	afterStat, err := os.Stat(snapPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterStat.ModTime().Equal(beforeStat.ModTime()) {
		t.Fatal("base_snapshot.bin was rewritten on no-op eager sync")
	}
	var out SyncOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if out.Status != "up_to_date" {
		t.Fatalf("Status = %q, want up_to_date", out.Status)
	}
}

func TestSummarizeChangesAndSyncPlanSkipLargeAndBinaryFiles(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wsDir := t.TempDir()

	// 1. Binary file with NUL byte in first 8 KiB.
	binOld, err := cache.PutBytes([]byte("ELF\x00old-binary"))
	if err != nil {
		t.Fatal(err)
	}
	binNewPath := filepath.Join(wsDir, "bin.dat")
	binNewData := []byte("ELF\x00new-binary")
	if err := os.WriteFile(binNewPath, binNewData, 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Declared >16 MiB file (not even materialized to 16 MiB on disk — proves
	// SummarizeChanges and sync_plan check size BEFORE calling cache.Read / ReadFile).
	largeHash := objectid.RawContentHash([]byte("placeholder"))
	base := wsmeta.BaseSnapshot{
		CommitID: "c1",
		Files: map[string]wsmeta.BaseSnapshotFile{
			"/acme/app/bin.dat":  {Path: "/acme/app/bin.dat", ContentHash: binOld.ContentHash, Mode: 0o100644, Size: binOld.Size},
			"/acme/app/huge.log": {Path: "/acme/app/huge.log", ContentHash: largeHash, Mode: 0o100644, Size: worktree.MaxTextConflictBytes + 1},
		},
	}
	current := map[string]worktree.WorkingFile{
		"/acme/app/bin.dat": {
			BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/acme/app/bin.dat", ContentHash: objectid.RawContentHash(binNewData), Mode: 0o100644, Size: int64(len(binNewData))},
			AbsPath:          binNewPath,
		},
		"/acme/app/huge.log": {
			BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/acme/app/huge.log", ContentHash: "sha256:local-huge", Mode: 0o100644, Size: worktree.MaxTextConflictBytes + 1024},
			AbsPath:          filepath.Join(wsDir, "nonexistent-huge.log"),
		},
	}
	edits := []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/bin.dat"},
		{Op: "upsert", Path: "/acme/app/huge.log"},
	}

	changes := SummarizeChanges(edits, base, current, cache)
	if len(changes) != 2 {
		t.Fatalf("len(changes) = %d, want 2", len(changes))
	}
	if !changes[0].Binary || changes[0].Counted {
		t.Fatalf("bin.dat change = %+v, want Binary=true Counted=false", changes[0])
	}
	if changes[1].Counted {
		t.Fatalf("huge.log change = %+v, want Counted=false (skipped >16 MiB)", changes[1])
	}

	// 3. 3-way conflict in sync_plan.go must reject >16 MiB and binary sides
	// BEFORE calling repo.ReadFile or reading local files into RAM.
	srv := &stubLazySyncServer{}
	conn := startStubLazySyncConn(t, srv)
	repo := corev1.NewRepositoryServiceClient(conn)
	remote := map[string]worktree.RemoteFile{
		"/acme/app/bin.dat": {
			BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/acme/app/bin.dat", ContentHash: "sha256:remote-bin", Mode: 0o100644, Size: 20},
		},
		"/acme/app/huge.log": {
			BaseSnapshotFile: wsmeta.BaseSnapshotFile{Path: "/acme/app/huge.log", ContentHash: "sha256:remote-huge", Mode: 0o100644, Size: worktree.MaxTextConflictBytes + 2048},
		},
	}
	plan := worktree.SyncPlan{
		LocalPaths: []string{"/acme/app/bin.dat", "/acme/app/huge.log"},
		Conflicts: []wsmeta.Conflict{
			{Path: "/acme/app/bin.dat", ConflictClass: "content"},
			{Path: "/acme/app/huge.log", ConflictClass: "content"},
		},
	}
	if err := ApplySyncMergeStrategyWithOptions(context.Background(), repo, cache, "c1", "c2", SyncMergeLine, false, base, current, remote, &plan); err != nil {
		t.Fatalf("ApplySyncMergeStrategyWithOptions: %v", err)
	}
	if len(plan.Conflicts) != 2 {
		t.Fatalf("expected both binary and >16 MiB conflicts to remain unresolved, got %d", len(plan.Conflicts))
	}
	if srv.readFileCalls.Load() != 0 {
		t.Fatalf("repo.ReadFile called %d times for binary/>16 MiB conflicts, want 0", srv.readFileCalls.Load())
	}
}
