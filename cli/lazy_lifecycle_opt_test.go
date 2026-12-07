package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/cli/internal/cmd/checkpoint"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type lifecycleOptServer struct {
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedBlobServiceServer

	mu sync.Mutex

	refCommit       string
	commits         map[string]*corev1.Commit
	checkoutEntries map[string][]*corev1.TreeEntry
	stacks          map[string]*corev1.ChangesetStack
	changesets      map[string]*corev1.Changeset
	blobs           map[string][]byte

	getStackCalls   int
	checkoutCalls   int
	checkoutCommits []string
	failHeadCO      bool
}

func newLifecycleOptServer() *lifecycleOptServer {
	return &lifecycleOptServer{
		commits:         map[string]*corev1.Commit{},
		checkoutEntries: map[string][]*corev1.TreeEntry{},
		stacks:          map[string]*corev1.ChangesetStack{},
		changesets:      map[string]*corev1.Changeset{},
		blobs:           map[string][]byte{},
	}
}

func (s *lifecycleOptServer) GetRef(_ context.Context, _ *corev1.GetRefRequest) (*corev1.Ref, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &corev1.Ref{Name: model.DefaultTargetRef, CommitId: s.refCommit}, nil
}

func (s *lifecycleOptServer) GetCommit(_ context.Context, req *corev1.GetCommitRequest) (*corev1.Commit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.commits[req.GetCommitId()]; ok {
		return c, nil
	}
	return nil, status.Error(codes.NotFound, "commit not found")
}

func (s *lifecycleOptServer) Checkout(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
	s.mu.Lock()
	s.checkoutCalls++
	s.checkoutCommits = append(s.checkoutCommits, req.GetCommitId())
	if s.failHeadCO && req.GetCommitId() == "" {
		s.mu.Unlock()
		return status.Error(codes.FailedPrecondition, "unexpected Checkout for HEAD")
	}
	commitID := req.GetCommitId()
	if commitID == "" {
		commitID = s.refCommit
	}
	entries, ok := s.checkoutEntries[commitID]
	s.mu.Unlock()
	if !ok {
		return status.Errorf(codes.NotFound, "no checkout listing for %q", commitID)
	}
	if err := stream.Send(&corev1.CheckoutResponse{
		Part: &corev1.CheckoutResponse_Header{
			Header: &corev1.CheckoutHeader{
				CommitId: commitID,
				Slice: &corev1.Slice{
					Id:             "slice_acme_app",
					Ref:            &corev1.SliceRef{Account: "acme", Slice: "app"},
					DefinitionHash: "def-1",
					Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
				},
			},
		},
	}); err != nil {
		return err
	}
	return stream.Send(&corev1.CheckoutResponse{
		Part: &corev1.CheckoutResponse_Entries{
			Entries: &corev1.CheckoutEntries{Entries: entries},
		},
	})
}

func (s *lifecycleOptServer) GetStack(_ context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.getStackCalls++
	if st, ok := s.stacks[req.GetStackId()]; ok {
		return st, nil
	}
	return nil, status.Error(codes.NotFound, "stack not found")
}

func (s *lifecycleOptServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cs, ok := s.changesets[req.GetChangesetId()]; ok {
		return cs, nil
	}
	return nil, status.Error(codes.NotFound, "changeset not found")
}

func (s *lifecycleOptServer) GetBlobStatus(_ context.Context, req *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var records []*corev1.BlobRecord
	for _, h := range req.GetContentHashes() {
		if data, ok := s.blobs[h]; ok {
			records = append(records, &corev1.BlobRecord{
				Id:          "blob_" + strings.TrimPrefix(h, "sha256:"),
				ContentHash: h,
				Size:        int64(len(data)),
				State:       "available",
			})
		}
	}
	return &corev1.GetBlobStatusResponse{Blobs: records}, nil
}

func (s *lifecycleOptServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	s.mu.Lock()
	data, ok := s.blobs[req.GetContentHash()]
	s.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "blob not found")
	}
	return stream.Send(&corev1.ReadBlobChunk{Data: data})
}

func startLifecycleOptServer(t *testing.T, srv *lifecycleOptServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(g, srv)
	corev1.RegisterChangesetServiceServer(g, srv)
	corev1.RegisterChangesetStackServiceServer(g, srv)
	corev1.RegisterBlobServiceServer(g, srv)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(func() {
		g.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

type statefulLazyFixture struct {
	r            Runner
	stdout       *bytes.Buffer
	stderr       *bytes.Buffer
	ws           WorkspaceConfig
	mountRoot    string
	id           string
	manifestPath string
	cache        *clientcache.ObjectCache

	mu       sync.Mutex
	manifest *lazyfs.Manifest
	digest   string
	layer    *lazyfs.FS
	opCounts map[string]int
	lastDiff map[string]*lazyfs.BaseEntry
	lastKeep []string
}

func (f *statefulLazyFixture) opCount(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opCounts[op]
}

func (f *statefulLazyFixture) resetCounts() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opCounts = map[string]int{}
}

func setupStatefulLazyFixture(t *testing.T, serverAddr, baseCommit string, files map[string]string) *statefulLazyFixture {
	t.Helper()
	runDir := shortTempDir(t, "gsrun-")
	mountRoot := t.TempDir()
	home := t.TempDir()
	var stdout, stderr bytes.Buffer
	r := Runner{
		Home:     home,
		Dir:      mountRoot,
		Stdout:   &stdout,
		Stderr:   &stderr,
		Insecure: true,
		Env:      map[string]string{"XDG_RUNTIME_DIR": runDir},
	}
	if serverAddr == "" {
		serverAddr = "127.0.0.1:1"
	}
	if err := r.writeUserConfig(UserConfig{ServerAddr: serverAddr, Token: "test-token", SubjectID: "user_alice"}); err != nil {
		t.Fatal(err)
	}
	cache, err := r.objectCache()
	if err != nil {
		t.Fatal(err)
	}
	id, err := newMountID()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.mountStateDir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	entries := make([]lazyfs.BaseEntry, 0, len(files))
	for p, content := range files {
		obj, err := cache.PutBytes([]byte(content))
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, lazyfs.BaseEntry{
			Path:        p,
			Kind:        lazyfs.KindFile,
			Mode:        0o100644,
			Size:        int64(len(content)),
			ContentHash: obj.ContentHash,
		})
	}
	manifestPath := r.mountManifestPath(id, baseCommit)
	if err := writeManifest(manifestPath, entries); err != nil {
		t.Fatal(err)
	}
	rec := mountRecord{
		ID:             id,
		Account:        "acme",
		Slice:          "app",
		MountPath:      mountRoot,
		ServerAddr:     serverAddr,
		BaseCommit:     baseCommit,
		Files:          len(entries),
		SliceID:        "slice_acme_app",
		DefinitionHash: "def-1",
		IncludedPaths:  []string{"/acme/app"},
	}
	if err := r.writeMountRecord(rec); err != nil {
		t.Fatal(err)
	}
	manifest, err := r.loadMountManifest(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.writeLazyWorkspaceState(rec, manifest); err != nil {
		t.Fatal(err)
	}
	copyGsDirToMountRoot(t, r.mountGsDir(id), mountRoot)

	localDir := filepath.Join(r.mountStateDir(id), "local")
	layer, err := lazyfs.Open(localDir, manifest, cacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}

	fx := &statefulLazyFixture{
		r:            r,
		stdout:       &stdout,
		stderr:       &stderr,
		ws:           WorkspaceConfig{Account: "acme", Slice: "app", SliceID: "slice_acme_app", DefinitionHash: "def-1", IncludedPaths: []string{"/acme/app"}, BaseCommitID: baseCommit},
		mountRoot:    mountRoot,
		id:           id,
		manifestPath: manifestPath,
		cache:        cache,
		manifest:     manifest,
		digest:       manifestDigest(manifest),
		layer:        layer,
		opCounts:     map[string]int{},
	}

	listener, closeListener := r.listenMountControl(id)
	if listener == nil {
		t.Fatal("listenMountControl returned nil")
	}
	go serveMountControl(listener, func(req mountControlRequest) mountControlReply {
		fx.mu.Lock()
		defer fx.mu.Unlock()
		fx.opCounts[req.Op]++
		reply := mountControlReply{PID: os.Getpid(), BaseCommit: fx.manifest.CommitID()}
		switch req.Op {
		case "edits":
			edits, err := fx.layer.Edits()
			if err != nil {
				reply.Error = err.Error()
				return reply
			}
			reply.Edits = edits
			populateReplyBaseFiles(&reply, fx.manifest, fx.digest, edits)
		case "rebase":
			newBase := fx.manifest
			if req.Commit != "" && req.Commit != fx.manifest.CommitID() {
				m, err := readManifest(r.mountManifestPath(id, req.Commit), req.Commit)
				if err != nil {
					reply.Error = err.Error()
					return reply
				}
				newBase = m
			}
			res, err := fx.layer.Rebase(context.Background(), newBase, func(_ context.Context, c lazyfs.MergeCase) (lazyfs.MergeResult, error) {
				choice, ok := req.Resolutions[c.Path]
				if !ok || c.Ours == nil || choice.Ours != editFingerprint(*c.Ours) {
					return lazyfs.MergeResult{}, lazyfs.ErrChanged
				}
				return choice.Result(), nil
			})
			if err != nil {
				reply.Error = err.Error()
				return reply
			}
			fx.manifest = newBase
			fx.digest = manifestDigest(newBase)
			rec.BaseCommit = newBase.CommitID()
			rec.Files = manifestFileCount(newBase)
			_ = r.writeMountRecord(rec)
			reply.BaseCommit = newBase.CommitID()
			reply.Changed = len(res.Changed)
			reply.Conflicts = res.Conflicts
		case "switch":
			newBase := fx.manifest
			if req.Commit != "" && req.Commit != fx.manifest.CommitID() {
				m, err := readManifest(r.mountManifestPath(id, req.Commit), req.Commit)
				if err != nil {
					reply.Error = err.Error()
					return reply
				}
				newBase = m
			}
			fx.lastDiff = req.Diff
			fx.lastKeep = append([]string(nil), req.Keep...)
			changed, err := fx.layer.Switch(newBase, req.Diff, req.Keep, req.Expect)
			if err != nil {
				reply.Error = err.Error()
				return reply
			}
			fx.manifest = newBase
			fx.digest = manifestDigest(newBase)
			rec.BaseCommit = newBase.CommitID()
			rec.Files = manifestFileCount(newBase)
			_ = r.writeMountRecord(rec)
			reply.BaseCommit = newBase.CommitID()
			reply.Changed = len(changed)
		}
		return reply
	})
	t.Cleanup(func() {
		closeListener()
		_ = layer.Close()
	})
	return fx
}

func copyGsDirToMountRoot(t *testing.T, gsDir, mountRoot string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(mountRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(gsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(gsDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mountRoot, ".gs", entry.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLazySyncNoOpFastPathSkipsRebaseManifestAndBaseSnapshot(t *testing.T) {
	ctx := context.Background()
	srv := newLifecycleOptServer()
	srv.refCommit = "commit-1"
	addr := startLifecycleOptServer(t, srv)

	fx := setupStatefulLazyFixture(t, addr, "commit-1", map[string]string{
		"/acme/app/main.go":    "package main\n",
		"/acme/app/.gitignore": "*.log\n",
	})
	if err := os.MkdirAll(filepath.Join(fx.mountRoot, "acme", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.mountRoot, "acme", "app", ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.WriteFile("/acme/app/main.go", []byte("package main // edited\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.WriteFile("/acme/app/debug.log", []byte("ignored\n"), 0o100644); err != nil {
		t.Fatal(err)
	}

	// Corrupt .gs/base_snapshot.json and delete manifest-commit-1 on disk so any
	// code path reading either file fails immediately.
	baseSnapPath := filepath.Join(fx.mountRoot, ".gs", "base_snapshot.json")
	if err := os.WriteFile(baseSnapPath, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fx.manifestPath); err != nil {
		t.Fatal(err)
	}

	fx.resetCounts()
	fx.stdout.Reset()
	if err := fx.r.runWorkspaceSync(ctx, commandOptions{Format: "json"}, defaultWorkspaceSyncMergeStrategy); err != nil {
		t.Fatalf("lazy no-op sync --json failed: %v", err)
	}
	var out workspaceSyncOutput
	if err := json.Unmarshal(fx.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal sync json: %v\n%s", err, fx.stdout.String())
	}
	if out.Status != "up_to_date" || out.PreviousBaseCommitID != "commit-1" || out.NewBaseCommitID != "commit-1" {
		t.Fatalf("unexpected sync output: %+v", out)
	}
	if !reflect.DeepEqual(out.LocalPaths, []string{"/acme/app/main.go"}) || out.LocalPathCount != 1 {
		t.Fatalf("local paths = %v (%d), want [/acme/app/main.go]", out.LocalPaths, out.LocalPathCount)
	}
	if out.UpdatedPathCount != 0 || out.ConflictCount != 0 || out.MergeStrategy != workspaceSyncMergeLine {
		t.Fatalf("unexpected sync counts/strategy: %+v", out)
	}
	if got := fx.opCount("edits"); got != 1 {
		t.Fatalf("edits IPC count = %d, want 1", got)
	}
	if got := fx.opCount("rebase"); got != 0 {
		t.Fatalf("rebase IPC count = %d, want 0", got)
	}
	if srv.checkoutCalls != 0 {
		t.Fatalf("Checkout RPC calls = %d, want 0", srv.checkoutCalls)
	}
	// Verify base_snapshot.json was never touched.
	if raw, err := os.ReadFile(baseSnapPath); err != nil || string(raw) != "{corrupt" {
		t.Fatalf("expected base_snapshot.json untouched, got %q (err=%v)", string(raw), err)
	}

	// Quiet mode returns nil on up_to_date without rebase.
	fx.resetCounts()
	fx.stdout.Reset()
	if err := fx.r.runWorkspaceSync(ctx, commandOptions{Quiet: true}, defaultWorkspaceSyncMergeStrategy); err != nil {
		t.Fatalf("lazy no-op sync --quiet failed: %v", err)
	}
	if fx.opCount("rebase") != 0 || fx.opCount("edits") != 1 {
		t.Fatalf("quiet no-op IPC counts: edits=%d rebase=%d, want 1, 0", fx.opCount("edits"), fx.opCount("rebase"))
	}
}

func TestLazySyncMovingFastPathSingleEditsIPCAndAccuratePlan(t *testing.T) {
	ctx := context.Background()
	srv := newLifecycleOptServer()
	srv.refCommit = "commit-2"
	addr := startLifecycleOptServer(t, srv)

	fx := setupStatefulLazyFixture(t, addr, "commit-1", map[string]string{
		"/acme/app/local.go":   "package app // base\n",
		"/acme/app/remote.go":  "package app // v1\n",
		"/acme/app/deleted.go": "package app // gone\n",
		"/acme/app/same.go":    "package app // same\n",
	})
	if err := fx.layer.WriteFile("/acme/app/local.go", []byte("package app // local edit\n"), 0o100644); err != nil {
		t.Fatal(err)
	}

	// Populate commit-2 listing on server.
	putHash := func(content string) (string, int64) {
		obj, err := fx.cache.PutBytes([]byte(content))
		if err != nil {
			t.Fatal(err)
		}
		return obj.ContentHash, obj.Size
	}
	localHash, localSize := putHash("package app // base\n")
	remoteHash, remoteSize := putHash("package app // v2\n")
	sameHash, sameSize := putHash("package app // same\n")
	addedHash, addedSize := putHash("package app // added\n")
	srv.checkoutEntries["commit-2"] = []*corev1.TreeEntry{
		{Path: "/acme/app/local.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: localSize, ContentHash: localHash},
		{Path: "/acme/app/remote.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: remoteSize, ContentHash: remoteHash},
		{Path: "/acme/app/same.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: sameSize, ContentHash: sameHash},
		{Path: "/acme/app/added.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: addedSize, ContentHash: addedHash},
	}

	// Corrupt .gs/base_snapshot.json so we prove moving lazy sync doesn't read it.
	if err := os.WriteFile(filepath.Join(fx.mountRoot, ".gs", "base_snapshot.json"), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}

	fx.resetCounts()
	fx.stdout.Reset()
	if err := fx.r.runWorkspaceSync(ctx, commandOptions{Format: "json"}, defaultWorkspaceSyncMergeStrategy); err != nil {
		t.Fatalf("moving lazy sync failed: %v", err)
	}
	var out workspaceSyncOutput
	if err := json.Unmarshal(fx.stdout.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal moving sync json: %v\n%s", err, fx.stdout.String())
	}
	if out.Status != "synced" || out.NewBaseCommitID != "commit-2" {
		t.Fatalf("unexpected moving sync output: %+v", out)
	}
	wantUpdated := []string{"/acme/app/added.go", "/acme/app/deleted.go", "/acme/app/remote.go"}
	if !reflect.DeepEqual(out.UpdatedPaths, wantUpdated) {
		t.Fatalf("updated_paths = %v, want %v", out.UpdatedPaths, wantUpdated)
	}
	if !reflect.DeepEqual(out.LocalPaths, []string{"/acme/app/local.go"}) {
		t.Fatalf("local_paths = %v, want [/acme/app/local.go]", out.LocalPaths)
	}
	if got := fx.opCount("edits"); got != 1 {
		t.Fatalf("moving lazy sync edits IPC count = %d, want 1", got)
	}
	if got := fx.opCount("rebase"); got != 1 {
		t.Fatalf("moving lazy sync rebase IPC count = %d, want 1", got)
	}
	// Verify base_snapshot.json was cleanly rewritten to commit-2.
	snap, err := fx.r.readBaseSnapshot()
	if err != nil {
		t.Fatalf("readBaseSnapshot after moving sync: %v", err)
	}
	if snap.CommitID != "commit-2" || len(snap.Files) != 4 {
		t.Fatalf("unexpected post-sync base snapshot: commit=%q len=%d", snap.CommitID, len(snap.Files))
	}
}

func TestLandLazyWorkspaceLocalManifestPatchAndFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("clean fast-forward patches manifest locally without Checkout", func(t *testing.T) {
		srv := newLifecycleOptServer()
		srv.commits["commit-2"] = &corev1.Commit{
			Id:        "commit-2",
			ParentIds: []string{"commit-1"},
		}
		addr := startLifecycleOptServer(t, srv)

		fx := setupStatefulLazyFixture(t, addr, "commit-1", map[string]string{
			"/acme/app/a.go":           "package app // v1\n",
			"/acme/app/b.go":           "package app // b\n",
			"/acme/app/old.go":         "package app // old\n",
			"/acme/app/unsubmitted.go": "package app // base\n",
		})
		// Apply submitted edits + one unsubmitted edit in local layer.
		if err := fx.layer.WriteFile("/acme/app/a.go", []byte("package app // v2\n"), 0o100644); err != nil {
			t.Fatal(err)
		}
		if err := fx.layer.Remove("/acme/app/old.go"); err != nil {
			t.Fatal(err)
		}
		if err := fx.layer.WriteFile("/acme/app/new.go", []byte("package app // new\n"), 0o100755); err != nil {
			t.Fatal(err)
		}
		if err := fx.layer.WriteFile("/acme/app/unsubmitted.go", []byte("package app // wip\n"), 0o100644); err != nil {
			t.Fatal(err)
		}

		objA, err := fx.cache.PutBytes([]byte("package app // v2\n"))
		if err != nil {
			t.Fatal(err)
		}
		objNew, err := fx.cache.PutBytes([]byte("package app // new\n"))
		if err != nil {
			t.Fatal(err)
		}
		landed := &corev1.Patchset{
			Id:           "ps_1",
			BaseCommitId: "commit-1",
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/acme/app/a.go", ContentHash: objA.ContentHash, Mode: 0o100644},
				{Op: "delete", Path: "/acme/app/old.go"},
				{Op: "upsert", Path: "/acme/app/new.go", ContentHash: objNew.ContentHash, Mode: 0o100755},
			},
		}

		conn, err := fx.r.dialServer(ctx, addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		lw, err := fx.r.currentLazyWorkspace()
		if err != nil {
			t.Fatal(err)
		}

		fx.resetCounts()
		if err := fx.r.landLazyWorkspace(ctx, conn, UserConfig{ServerAddr: addr, Token: "test-token"}, fx.ws, lw, landed, "commit-2", WorkspaceState{BaseCommitID: "commit-1"}); err != nil {
			t.Fatalf("landLazyWorkspace fast-forward failed: %v", err)
		}
		if srv.checkoutCalls != 0 {
			t.Fatalf("Checkout called %d times on clean fast-forward, want 0", srv.checkoutCalls)
		}
		if got := fx.opCount("edits"); got != 1 {
			t.Fatalf("edits IPC count = %d, want 1", got)
		}
		if got := fx.opCount("rebase"); got != 1 {
			t.Fatalf("rebase IPC count = %d, want 1", got)
		}
		if fx.manifest.CommitID() != "commit-2" {
			t.Fatalf("daemon base commit = %q, want commit-2", fx.manifest.CommitID())
		}
		if e, ok := fx.manifest.Lookup("/acme/app/a.go"); !ok || e.ContentHash != objA.ContentHash || e.Size != objA.Size {
			t.Fatalf("patched a.go entry = %+v (ok=%v)", e, ok)
		}
		if e, ok := fx.manifest.Lookup("/acme/app/new.go"); !ok || e.ContentHash != objNew.ContentHash || e.Mode != lazyfs.ModeExecutable || e.Size != objNew.Size {
			t.Fatalf("patched new.go entry = %+v (ok=%v)", e, ok)
		}
		if _, ok := fx.manifest.Lookup("/acme/app/old.go"); ok {
			t.Fatal("deleted old.go still present in patched manifest")
		}
		// Carried edits should have left the local layer; unsubmitted.go must remain.
		edits, err := fx.layer.Edits()
		if err != nil {
			t.Fatal(err)
		}
		if len(edits) != 1 || edits[0].Path != "/acme/app/unsubmitted.go" {
			t.Fatalf("remaining local edits = %+v, want only /acme/app/unsubmitted.go", edits)
		}
	})

	t.Run("non-fast-forward concurrent commit falls back to Checkout", func(t *testing.T) {
		srv := newLifecycleOptServer()
		srv.commits["commit-3"] = &corev1.Commit{
			Id:        "commit-3",
			ParentIds: []string{"commit-2"}, // concurrent commit landed between commit-1 and commit-3
		}
		addr := startLifecycleOptServer(t, srv)

		fx := setupStatefulLazyFixture(t, addr, "commit-1", map[string]string{
			"/acme/app/a.go": "package app // v1\n",
		})
		objA2, _ := fx.cache.PutBytes([]byte("package app // v2\n"))
		objConcurrent, _ := fx.cache.PutBytes([]byte("package app // concurrent\n"))
		srv.checkoutEntries["commit-3"] = []*corev1.TreeEntry{
			{Path: "/acme/app/a.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: objA2.Size, ContentHash: objA2.ContentHash},
			{Path: "/acme/app/concurrent.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: objConcurrent.Size, ContentHash: objConcurrent.ContentHash},
		}

		conn, err := fx.r.dialServer(ctx, addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		lw, err := fx.r.currentLazyWorkspace()
		if err != nil {
			t.Fatal(err)
		}
		landed := &corev1.Patchset{
			Id:           "ps_1",
			BaseCommitId: "commit-1",
			FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/a.go", ContentHash: objA2.ContentHash, Mode: 0o100644}},
		}
		if err := fx.r.landLazyWorkspace(ctx, conn, UserConfig{ServerAddr: addr, Token: "test-token"}, fx.ws, lw, landed, "commit-3", WorkspaceState{BaseCommitID: "commit-1"}); err != nil {
			t.Fatalf("landLazyWorkspace fallback failed: %v", err)
		}
		if srv.checkoutCalls != 1 {
			t.Fatalf("Checkout calls = %d, want 1 on non-fast-forward", srv.checkoutCalls)
		}
		if _, ok := fx.manifest.Lookup("/acme/app/concurrent.go"); !ok {
			t.Fatal("fallback manifest missing concurrent.go")
		}
	})

	t.Run("server SubmitMergeKind falls back to Checkout", func(t *testing.T) {
		srv := newLifecycleOptServer()
		srv.commits["commit-2"] = &corev1.Commit{Id: "commit-2", ParentIds: []string{"commit-1"}}
		addr := startLifecycleOptServer(t, srv)

		fx := setupStatefulLazyFixture(t, addr, "commit-1", map[string]string{
			"/acme/app/a.go": "package app // v1\n",
		})
		objA2, _ := fx.cache.PutBytes([]byte("package app // merged\n"))
		srv.checkoutEntries["commit-2"] = []*corev1.TreeEntry{
			{Path: "/acme/app/a.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: objA2.Size, ContentHash: objA2.ContentHash},
		}

		conn, err := fx.r.dialServer(ctx, addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		lw, err := fx.r.currentLazyWorkspace()
		if err != nil {
			t.Fatal(err)
		}
		landed := &corev1.Patchset{
			Id:           "ps_merge",
			Kind:         model.SubmitMergeKind,
			BaseCommitId: "commit-1",
			FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/a.go", ContentHash: objA2.ContentHash, Mode: 0o100644}},
		}
		if err := fx.r.landLazyWorkspace(ctx, conn, UserConfig{ServerAddr: addr, Token: "test-token"}, fx.ws, lw, landed, "commit-2", WorkspaceState{BaseCommitID: "commit-1"}); err != nil {
			t.Fatalf("landLazyWorkspace merge fallback failed: %v", err)
		}
		if srv.checkoutCalls != 1 {
			t.Fatalf("Checkout calls = %d, want 1 on SubmitMergeKind", srv.checkoutCalls)
		}
	})
}

func TestLazyRewindOKEditsMinimalIPCsAndSingleCheckpointScan(t *testing.T) {
	ctx := context.Background()
	fx := setupStatefulLazyFixture(t, "", "commit-1", map[string]string{
		"/acme/app/main.go":    "package main // base\n",
		"/acme/app/del.go":     "package main // del\n",
		"/acme/app/keep.go":    "package main // keep\n",
		"/acme/app/.gitignore": "*.log\n",
	})
	if err := os.MkdirAll(filepath.Join(fx.mountRoot, "acme", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.mountRoot, "acme", "app", ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create checkpoint 1: modify main.go, delete del.go, add added.txt.
	if err := fx.layer.WriteFile("/acme/app/main.go", []byte("package main // cp1\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.Remove("/acme/app/del.go"); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.WriteFile("/acme/app/added.txt", []byte("added in cp1\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	if err := fx.r.runCheckpoint(ctx, commandOptions{Quiet: true}, "cp1"); err != nil {
		t.Fatalf("runCheckpoint cp1 failed: %v", err)
	}

	// Mutate workspace to v2 + ignored debug.log.
	if err := fx.layer.WriteFile("/acme/app/main.go", []byte("package main // v2\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.Restore("/acme/app/del.go"); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.Remove("/acme/app/added.txt"); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.WriteFile("/acme/app/debug.log", []byte("ignored log\n"), 0o100644); err != nil {
		t.Fatal(err)
	}

	// Delete manifest-commit-1 and corrupt base_snapshot.json to prove same-base
	// O(k) rewind reads neither file when blobs are cached!
	if err := os.Remove(fx.manifestPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.mountRoot, ".gs", "base_snapshot.json"), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}

	var dirScans atomic.Int32
	restoreHook := checkpoint.SetReadCheckpointsDirHookForTest(func() { dirScans.Add(1) })
	t.Cleanup(restoreHook)

	// 1. Explicit selector rewind: gs rewind 1
	fx.resetCounts()
	dirScans.Store(0)
	fx.stdout.Reset()
	if err := fx.r.runRewind(ctx, commandOptions{Format: "json"}, "1"); err != nil {
		t.Fatalf("runRewind 1 failed: %v", err)
	}
	if got := fx.opCount("edits"); got != 1 {
		t.Fatalf("rewind 1 edits IPC count = %d, want 1", got)
	}
	if got := fx.opCount("switch"); got != 1 {
		t.Fatalf("rewind 1 switch IPC count = %d, want 1", got)
	}
	if got := dirScans.Load(); got != 1 {
		t.Fatalf("rewind 1 checkpoints dir scans = %d, want 1", got)
	}
	data, err := fx.layer.ReadFile(ctx, "/acme/app/main.go")
	if err != nil || string(data) != "package main // cp1\n" {
		t.Fatalf("after rewind 1 main.go = (%q, %v)", string(data), err)
	}
	if _, err := fx.layer.ReadFile(ctx, "/acme/app/del.go"); err == nil {
		t.Fatal("after rewind 1 del.go should be deleted")
	}
	if data, err := fx.layer.ReadFile(ctx, "/acme/app/added.txt"); err != nil || string(data) != "added in cp1\n" {
		t.Fatalf("after rewind 1 added.txt = (%q, %v)", string(data), err)
	}
	if data, err := fx.layer.ReadFile(ctx, "/acme/app/debug.log"); err != nil || string(data) != "ignored log\n" {
		t.Fatalf("after rewind 1 ignored debug.log should be kept, got (%q, %v)", string(data), err)
	}

	// 2. Implicit selector rewind (gs rewind): puts workspace back to auto-checkpointed v2!
	fx.resetCounts()
	dirScans.Store(0)
	fx.stdout.Reset()
	if err := fx.r.runRewind(ctx, commandOptions{Format: "json"}, ""); err != nil {
		t.Fatalf("runRewind (implicit) failed: %v", err)
	}
	if got := fx.opCount("edits"); got != 1 {
		t.Fatalf("implicit rewind edits IPC count = %d, want 1", got)
	}
	if got := fx.opCount("switch"); got != 1 {
		t.Fatalf("implicit rewind switch IPC count = %d, want 1", got)
	}
	if got := dirScans.Load(); got != 1 {
		t.Fatalf("implicit rewind checkpoints dir scans = %d, want 1", got)
	}
	if data, err := fx.layer.ReadFile(ctx, "/acme/app/main.go"); err != nil || string(data) != "package main // v2\n" {
		t.Fatalf("after implicit rewind main.go = (%q, %v)", string(data), err)
	}
	if data, err := fx.layer.ReadFile(ctx, "/acme/app/del.go"); err != nil || string(data) != "package main // del\n" {
		t.Fatalf("after implicit rewind del.go = (%q, %v)", string(data), err)
	}
	if _, err := fx.layer.ReadFile(ctx, "/acme/app/added.txt"); err == nil {
		t.Fatal("after implicit rewind added.txt should be absent")
	}
	if data, err := fx.layer.ReadFile(ctx, "/acme/app/debug.log"); err != nil || string(data) != "ignored log\n" {
		t.Fatalf("after implicit rewind ignored debug.log should be kept, got (%q, %v)", string(data), err)
	}
}

func TestLazyCrossBaseCheckpointDiffMatchesSnapshotDiff(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	r := Runner{Home: home, Dir: home}
	cache, err := r.objectCache()
	if err != nil {
		t.Fatal(err)
	}
	put := func(p, content string, mode uint32) lazyfs.BaseEntry {
		obj, err := cache.PutBytes([]byte(content))
		if err != nil {
			t.Fatal(err)
		}
		return lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindFile, Mode: mode, Size: obj.Size, ContentHash: obj.ContentHash}
	}
	srcManifest, err := lazyfs.NewManifest("commit-1", []lazyfs.BaseEntry{
		put("/acme/app/shared.go", "shared\n", 0o100644),
		put("/acme/app/changed_in_dst.go", "old\n", 0o100644),
		put("/acme/app/only_in_src.go", "src\n", 0o100644),
		put("/acme/app/edited.go", "base_edit\n", 0o100644),
		put("/acme/app/deleted_by_cp.go", "gone\n", 0o100644),
	})
	if err != nil {
		t.Fatal(err)
	}
	dstManifest, err := lazyfs.NewManifest("commit-2", []lazyfs.BaseEntry{
		put("/acme/app/shared.go", "shared\n", 0o100644),
		put("/acme/app/changed_in_dst.go", "new\n", 0o100644),
		put("/acme/app/only_in_dst.go", "dst\n", 0o100644),
		put("/acme/app/edited.go", "dst_edit\n", 0o100644),
		put("/acme/app/deleted_by_cp.go", "gone\n", 0o100644),
	})
	if err != nil {
		t.Fatal(err)
	}
	editedObj, _ := cache.PutBytes([]byte("cp_edited\n"))
	addedObj, _ := cache.PutBytes([]byte("cp_added\n"))
	linkObj, _ := cache.PutBytes([]byte("shared.go"))
	cp := checkpointRecord{
		Number:     1,
		BaseCommit: "commit-1",
		Edits: []checkpointEdit{
			{Op: "upsert", Path: "/acme/app/edited.go", ContentHash: editedObj.ContentHash, Mode: 0o100755},
			{Op: "upsert", Path: "/acme/app/added_by_cp.go", ContentHash: addedObj.ContentHash, Mode: 0o100644},
			{Op: "upsert", Path: "/acme/app/link", ContentHash: linkObj.ContentHash, Mode: lazyfs.ModeSymlink},
			{Op: "delete", Path: "/acme/app/deleted_by_cp.go"},
		},
	}

	ws := WorkspaceConfig{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}
	snap, err := checkpointSnapshot(srcManifest, cp)
	if err != nil {
		t.Fatal(err)
	}
	wantDiff, err := r.lazySnapshotDiff(ctx, nil, UserConfig{}, ws, dstManifest, snap)
	if err != nil {
		t.Fatalf("lazySnapshotDiff: %v", err)
	}
	gotDiff, err := r.lazyCrossBaseCheckpointDiff(ctx, nil, UserConfig{}, ws, srcManifest, dstManifest, cp.Edits)
	if err != nil {
		t.Fatalf("lazyCrossBaseCheckpointDiff: %v", err)
	}
	if !reflect.DeepEqual(gotDiff, wantDiff) {
		t.Fatalf("cross-base diff mismatch:\ngot:  %#v\nwant: %#v", gotDiff, wantDiff)
	}
}

func TestLazyForkMountsDirectlyAtCheckpointBaseWithoutHeadCheckout(t *testing.T) {
	ctx := context.Background()

	// Helper to install a fake forkMountRunner that simulates attaching the
	// prepared workspaceID by exposing .gs and starting a live lazyfs control socket.
	installStubForkMount := func(t *testing.T, r Runner) (mountedIDs *[]string, sliceArgs *[]string, layers map[string]*lazyfs.FS) {
		t.Helper()
		layers = map[string]*lazyfs.FS{}
		var ids, slices []string
		restoreFork := checkpoint.SetForkMountRunnerForTest(func(_ context.Context, _ commandOptions, sliceArg, dirArg, workspaceID string) error {
			runner := r
			ids = append(ids, workspaceID)
			slices = append(slices, sliceArg)
			rec, err := runner.readMountRecord(workspaceID)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(dirArg, 0o755); err != nil {
				return err
			}
			copyGsDirToMountRoot(t, runner.mountGsDir(rec.ID), dirArg)
			manifest, err := runner.loadMountManifest(rec)
			if err != nil {
				return err
			}
			cache, err := runner.objectCache()
			if err != nil {
				return err
			}
			localDir := filepath.Join(runner.mountStateDir(rec.ID), "local")
			layer, err := lazyfs.Open(localDir, manifest, cacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
			if err != nil {
				return err
			}
			layers[rec.ID] = layer
			digest := manifestDigest(manifest)
			lis, closeLis := runner.listenMountControl(rec.ID)
			go serveMountControl(lis, func(req mountControlRequest) mountControlReply {
				reply := mountControlReply{PID: os.Getpid(), BaseCommit: manifest.CommitID()}
				switch req.Op {
				case "edits":
					edits, err := layer.Edits()
					if err != nil {
						reply.Error = err.Error()
						return reply
					}
					reply.Edits = edits
					populateReplyBaseFiles(&reply, manifest, digest, edits)
				case "switch":
					changed, err := layer.Switch(manifest, req.Diff, req.Keep, req.Expect)
					if err != nil {
						reply.Error = err.Error()
						return reply
					}
					reply.Changed = len(changed)
				}
				return reply
			})
			t.Cleanup(func() {
				closeLis()
				_ = layer.Close()
			})
			return nil
		})
		t.Cleanup(restoreFork)
		return &ids, &slices, layers
	}

	t.Run("reuses local manifest-<cp.BaseCommit> with zero Checkout RPCs", func(t *testing.T) {
		srv := newLifecycleOptServer()
		srv.refCommit = "commit-2"
		srv.failHeadCO = true
		addr := startLifecycleOptServer(t, srv)

		fx := setupStatefulLazyFixture(t, addr, "commit-1", map[string]string{
			"/acme/app/main.go": "package main // base-1\n",
		})
		// Take checkpoint 1 on commit-1.
		if err := fx.layer.WriteFile("/acme/app/main.go", []byte("package main // cp1\n"), 0o100644); err != nil {
			t.Fatal(err)
		}
		if err := fx.r.runCheckpoint(ctx, commandOptions{Quiet: true}, "on commit-1"); err != nil {
			t.Fatal(err)
		}
		// Advance source workspace to commit-2 while keeping manifest-commit-1 on disk!
		obj2, _ := fx.cache.PutBytes([]byte("package main // base-2\n"))
		srv.checkoutEntries["commit-2"] = []*corev1.TreeEntry{
			{Path: "/acme/app/main.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: obj2.Size, ContentHash: obj2.ContentHash},
		}
		if err := fx.r.runWorkspaceSync(ctx, commandOptions{Format: "json"}, workspaceSyncMergeTheirs); err != nil {
			t.Fatalf("advance source to commit-2: %v", err)
		}
		srv.checkoutCalls = 0
		srv.checkoutCommits = nil

		mountedIDs, sliceArgs, layers := installStubForkMount(t, fx.r)
		forkDir := filepath.Join(t.TempDir(), "fork-local")
		fx.stdout.Reset()
		if err := fx.r.runFork(ctx, commandOptions{Format: "json"}, "1", forkDir); err != nil {
			t.Fatalf("runFork (local manifest) failed: %v", err)
		}
		if srv.checkoutCalls != 0 {
			t.Fatalf("Checkout called %d times (%v), want 0 when local manifest exists", srv.checkoutCalls, srv.checkoutCommits)
		}
		if len(*mountedIDs) != 1 || (*mountedIDs)[0] == "" || (*sliceArgs)[0] != "" {
			t.Fatalf("forkMountRunner called with ids=%v slices=%v, want pre-created workspaceID and empty sliceArg", *mountedIDs, *sliceArgs)
		}
		rec, err := fx.r.readMountRecord((*mountedIDs)[0])
		if err != nil {
			t.Fatal(err)
		}
		if rec.BaseCommit != "commit-1" {
			t.Fatalf("forked mount record BaseCommit = %q, want commit-1", rec.BaseCommit)
		}
		forkRunner := fx.r
		forkRunner.Dir = forkDir
		ws, err := forkRunner.readWorkspaceConfig()
		if err != nil || ws.BaseCommitID != "commit-1" {
			t.Fatalf("forked slice.json BaseCommitID = %q (err=%v), want commit-1", ws.BaseCommitID, err)
		}
		data, err := layers[rec.ID].ReadFile(ctx, "/acme/app/main.go")
		if err != nil || string(data) != "package main // cp1\n" {
			t.Fatalf("forked main.go = (%q, %v), want cp1 content", string(data), err)
		}
	})

	t.Run("fetches listing directly at cp.BaseCommit when local manifest is missing", func(t *testing.T) {
		srv := newLifecycleOptServer()
		srv.refCommit = "commit-2"
		srv.failHeadCO = true // Any Checkout(CommitId=="") for HEAD fails hard!
		addr := startLifecycleOptServer(t, srv)

		fx := setupStatefulLazyFixture(t, addr, "commit-1", map[string]string{
			"/acme/app/main.go": "package main // base-1\n",
		})
		if err := fx.layer.WriteFile("/acme/app/main.go", []byte("package main // cp1\n"), 0o100644); err != nil {
			t.Fatal(err)
		}
		if err := fx.r.runCheckpoint(ctx, commandOptions{Quiet: true}, "on commit-1"); err != nil {
			t.Fatal(err)
		}
		obj1, _ := fx.cache.PutBytes([]byte("package main // base-1\n"))
		srv.checkoutEntries["commit-1"] = []*corev1.TreeEntry{
			{Path: "/acme/app/main.go", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o100644, Size: obj1.Size, ContentHash: obj1.ContentHash},
		}
		// Remove local manifest-commit-1 to force remote Checkout at cp.BaseCommit.
		if err := os.Remove(fx.manifestPath); err != nil {
			t.Fatal(err)
		}

		mountedIDs, _, layers := installStubForkMount(t, fx.r)
		forkDir := filepath.Join(t.TempDir(), "fork-remote")
		fx.stdout.Reset()
		if err := fx.r.runFork(ctx, commandOptions{Format: "json"}, "1", forkDir); err != nil {
			t.Fatalf("runFork (remote manifest at cp.BaseCommit) failed: %v", err)
		}
		if srv.checkoutCalls != 1 || !reflect.DeepEqual(srv.checkoutCommits, []string{"commit-1"}) {
			t.Fatalf("Checkout calls = %d (%v), want 1 at [commit-1]", srv.checkoutCalls, srv.checkoutCommits)
		}
		rec, err := fx.r.readMountRecord((*mountedIDs)[0])
		if err != nil {
			t.Fatal(err)
		}
		if rec.BaseCommit != "commit-1" {
			t.Fatalf("forked BaseCommit = %q, want commit-1", rec.BaseCommit)
		}
		data, err := layers[rec.ID].ReadFile(ctx, "/acme/app/main.go")
		if err != nil || string(data) != "package main // cp1\n" {
			t.Fatalf("forked main.go = (%q, %v), want cp1 content", string(data), err)
		}
	})
}

func TestStackSwitchUpDownTopBottomSingleGetStackAndSingleBaseSnapshot(t *testing.T) {
	ctx := context.Background()

	buildThreeEntryStack := func(cache *clientcache.ObjectCache, srv *lifecycleOptServer) (*corev1.ChangesetStack, map[string]string) {
		put := func(content string) string {
			obj, err := cache.PutBytes([]byte(content))
			if err != nil {
				t.Fatal(err)
			}
			srv.blobs[obj.ContentHash] = []byte(content)
			return obj.ContentHash
		}
		hRoot := put("package app // root\n")
		hMid := put("package app // mid\n")
		hTop := put("package app // top\n")

		csRoot := &corev1.Changeset{
			Id:                "cs_root",
			StackId:           "stk_1",
			Status:            "draft",
			CurrentPatchsetId: "ps_root",
			Patchsets: []*corev1.Patchset{{
				Id:        "ps_root",
				FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/a.go", ContentHash: hRoot, Mode: 0o100644}},
			}},
		}
		csMid := &corev1.Changeset{
			Id:                "cs_mid",
			StackId:           "stk_1",
			ParentChangesetId: "cs_root",
			Status:            "draft",
			CurrentPatchsetId: "ps_mid",
			Patchsets: []*corev1.Patchset{{
				Id:        "ps_mid",
				FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/b.go", ContentHash: hMid, Mode: 0o100644}},
			}},
		}
		csTop := &corev1.Changeset{
			Id:                "cs_top",
			StackId:           "stk_1",
			ParentChangesetId: "cs_mid",
			Status:            "draft",
			CurrentPatchsetId: "ps_top",
			Patchsets: []*corev1.Patchset{{
				Id:        "ps_top",
				FileEdits: []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/c.go", ContentHash: hTop, Mode: 0o100644}},
			}},
		}
		stack := &corev1.ChangesetStack{
			Id:           "stk_1",
			BaseCommitId: "commit-1",
			RootEntryId:  "cs_root",
			Status:       "open",
			Entries: []*corev1.ChangesetStackEntry{
				{ChangesetId: "cs_root", Changeset: csRoot},
				{ChangesetId: "cs_mid", ParentChangesetId: "cs_root", Changeset: csMid},
				{ChangesetId: "cs_top", ParentChangesetId: "cs_mid", Changeset: csTop},
			},
		}
		srv.stacks["stk_1"] = stack
		return stack, map[string]string{"root": hRoot, "mid": hMid, "top": hTop}
	}

	t.Run("eager workspace calls GetStack once and reads base_snapshot.json once", func(t *testing.T) {
		srv := newLifecycleOptServer()
		addr := startLifecycleOptServer(t, srv)

		wsDir := t.TempDir()
		home := t.TempDir()
		var stdout, stderr bytes.Buffer
		r := Runner{Home: home, Dir: wsDir, Stdout: &stdout, Stderr: &stderr, Insecure: true}
		if err := r.writeUserConfig(UserConfig{ServerAddr: addr, Token: "test-token", SubjectID: "user_alice"}); err != nil {
			t.Fatal(err)
		}
		cache, err := r.objectCache()
		if err != nil {
			t.Fatal(err)
		}
		buildThreeEntryStack(cache, srv)

		baseObj, _ := cache.PutBytes([]byte("package app // base\n"))
		if err := os.MkdirAll(filepath.Join(wsDir, "acme", "app"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "acme", "app", "a.go"), []byte("package app // root\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "acme", "app", "base.go"), []byte("package app // base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := writeJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), WorkspaceConfig{
			Account:       "acme",
			Slice:         "app",
			IncludedPaths: []string{"/acme/app"},
			BaseCommitID:  "commit-1",
		}, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := writeJSONFile(filepath.Join(wsDir, ".gs", "state.json"), WorkspaceState{
			ActiveStackID:      "stk_1",
			CurrentChangesetID: "cs_root",
			CurrentPatchsetID:  "ps_root",
			BaseCommitID:       "commit-1",
		}, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := writeJSONFile(filepath.Join(wsDir, ".gs", "base_snapshot.json"), BaseSnapshot{
			CommitID: "commit-1",
			Files: map[string]BaseSnapshotFile{
				"/acme/app/base.go": {Path: "/acme/app/base.go", RelPath: "acme/app/base.go", ContentHash: baseObj.ContentHash, Mode: 0o100644, Size: baseObj.Size},
			},
		}, 0o644); err != nil {
			t.Fatal(err)
		}

		var snapReads atomic.Int32
		prevRead := readStackBaseSnapshot
		readStackBaseSnapshot = func(runner Runner) (BaseSnapshot, error) {
			snapReads.Add(1)
			return runner.readBaseSnapshot()
		}
		t.Cleanup(func() { readStackBaseSnapshot = prevRead })

		steps := []struct {
			name   string
			run    func() error
			wantID string
		}{
			{"up to mid", func() error { return r.runStackUp(ctx, commandOptions{Quiet: true}, "") }, "cs_mid"},
			{"top", func() error { return r.runStackTop(ctx, commandOptions{Quiet: true}) }, "cs_top"},
			{"down to mid", func() error { return r.runStackDown(ctx, commandOptions{Quiet: true}, 1) }, "cs_mid"},
			{"bottom", func() error { return r.runStackBottom(ctx, commandOptions{Quiet: true}) }, "cs_root"},
			{"switch to top", func() error { return r.runStackSwitch(ctx, commandOptions{Quiet: true}, "cs_top") }, "cs_top"},
		}
		for _, step := range steps {
			srv.getStackCalls = 0
			snapReads.Store(0)
			if err := step.run(); err != nil {
				t.Fatalf("%s failed: %v", step.name, err)
			}
			if srv.getStackCalls != 1 {
				t.Fatalf("%s called GetStack %d times, want 1", step.name, srv.getStackCalls)
			}
			if snapReads.Load() != 1 {
				t.Fatalf("%s read base_snapshot.json %d times, want 1", step.name, snapReads.Load())
			}
			st, err := r.readWorkspaceState()
			if err != nil || st.CurrentChangesetID != step.wantID {
				t.Fatalf("%s active changeset = %q (err=%v), want %q", step.name, st.CurrentChangesetID, err, step.wantID)
			}
		}
	})

	t.Run("lazy workspace calls GetStack once, skips base_snapshot.json, and uses O(k) switch", func(t *testing.T) {
		srv := newLifecycleOptServer()
		addr := startLifecycleOptServer(t, srv)

		fx := setupStatefulLazyFixture(t, addr, "commit-1", map[string]string{
			"/acme/app/base.go": "package app // base\n",
		})
		buildThreeEntryStack(fx.cache, srv)

		// Put workspace on cs_root.
		if err := fx.layer.WriteFile("/acme/app/a.go", []byte("package app // root\n"), 0o100644); err != nil {
			t.Fatal(err)
		}
		if err := fx.r.writeWorkspaceState(WorkspaceState{
			ActiveStackID:      "stk_1",
			CurrentChangesetID: "cs_root",
			CurrentPatchsetID:  "ps_root",
			BaseCommitID:       "commit-1",
		}); err != nil {
			t.Fatal(err)
		}
		// Corrupt base_snapshot.json to prove lazy switch NEVER reads it!
		if err := os.WriteFile(filepath.Join(fx.mountRoot, ".gs", "base_snapshot.json"), []byte("{corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}

		var snapReads atomic.Int32
		prevRead := readStackBaseSnapshot
		readStackBaseSnapshot = func(runner Runner) (BaseSnapshot, error) {
			snapReads.Add(1)
			return runner.readBaseSnapshot()
		}
		t.Cleanup(func() { readStackBaseSnapshot = prevRead })

		steps := []struct {
			name     string
			run      func() error
			wantID   string
			wantFile string
			wantBody string
		}{
			{"up to mid", func() error { return fx.r.runStackUp(ctx, commandOptions{Quiet: true}, "") }, "cs_mid", "/acme/app/b.go", "package app // mid\n"},
			{"top", func() error { return fx.r.runStackTop(ctx, commandOptions{Quiet: true}) }, "cs_top", "/acme/app/c.go", "package app // top\n"},
			{"down to mid", func() error { return fx.r.runStackDown(ctx, commandOptions{Quiet: true}, 1) }, "cs_mid", "/acme/app/b.go", "package app // mid\n"},
			{"bottom", func() error { return fx.r.runStackBottom(ctx, commandOptions{Quiet: true}) }, "cs_root", "/acme/app/a.go", "package app // root\n"},
			{"switch to top", func() error { return fx.r.runStackSwitch(ctx, commandOptions{Quiet: true}, "cs_top") }, "cs_top", "/acme/app/c.go", "package app // top\n"},
		}
		for _, step := range steps {
			srv.getStackCalls = 0
			snapReads.Store(0)
			fx.resetCounts()
			if err := step.run(); err != nil {
				t.Fatalf("lazy %s failed: %v", step.name, err)
			}
			if srv.getStackCalls != 1 {
				t.Fatalf("lazy %s called GetStack %d times, want 1", step.name, srv.getStackCalls)
			}
			if snapReads.Load() != 0 {
				t.Fatalf("lazy %s read base_snapshot.json %d times, want 0", step.name, snapReads.Load())
			}
			if got := fx.opCount("edits"); got != 1 {
				t.Fatalf("lazy %s edits IPC count = %d, want 1", step.name, got)
			}
			if got := fx.opCount("switch"); got != 1 {
				t.Fatalf("lazy %s switch IPC count = %d, want 1", step.name, got)
			}
			data, err := fx.layer.ReadFile(ctx, step.wantFile)
			if err != nil || string(data) != step.wantBody {
				t.Fatalf("lazy %s file %s = (%q, %v), want %q", step.name, step.wantFile, string(data), err, step.wantBody)
			}
		}
	})
}
