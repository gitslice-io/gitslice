package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cachecmd "gitslice.io/gitslice/cli/internal/cmd/cache"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeFastPathServer struct {
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedBlobServiceServer
	corev1.UnimplementedRepositoryServiceServer

	mu         sync.Mutex
	nextCS     int
	nextPS     int
	stacks     map[string]*corev1.ChangesetStack
	changesets map[string]*corev1.Changeset
	lastEdits  []*corev1.FileEdit
}

func newFakeFastPathServer() *fakeFastPathServer {
	return &fakeFastPathServer{
		stacks:     map[string]*corev1.ChangesetStack{},
		changesets: map[string]*corev1.Changeset{},
	}
}

func (s *fakeFastPathServer) CreateStack(_ context.Context, req *corev1.CreateStackRequest) (*corev1.ChangesetStack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := "stk_fast"
	st := &corev1.ChangesetStack{
		Id:           id,
		BaseCommitId: req.GetBaseCommitId(),
		Status:       "open",
	}
	s.stacks[id] = st
	return st, nil
}

func (s *fakeFastPathServer) GetStack(_ context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stacks[req.GetStackId()]
	if st == nil {
		return &corev1.ChangesetStack{Id: req.GetStackId()}, nil
	}
	return st, nil
}

func (s *fakeFastPathServer) AddStackEntry(_ context.Context, req *corev1.AddStackEntryRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextCS++
	id := "cs_fast_" + string(rune('0'+s.nextCS))
	cs := &corev1.Changeset{
		Id:                id,
		StackId:           req.GetStackId(),
		ParentChangesetId: req.GetParentChangesetId(),
		Status:            "draft",
		Title:             req.GetTitle(),
	}
	s.changesets[id] = cs
	if st := s.stacks[req.GetStackId()]; st != nil {
		st.Entries = append(st.Entries, &corev1.ChangesetStackEntry{
			ChangesetId:       id,
			ParentChangesetId: req.GetParentChangesetId(),
			Changeset:         cs,
		})
	}
	return cs, nil
}

func (s *fakeFastPathServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changesets[req.GetChangesetId()], nil
}

func (s *fakeFastPathServer) UpdateChangeset(_ context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextPS++
	ps := &corev1.Patchset{
		Id:           "ps_fast_" + string(rune('0'+s.nextPS)),
		Number:       int64(s.nextPS),
		FileEdits:    req.GetFileEdits(),
		ChangedPaths: changedPathsFromEdits(req.GetFileEdits()),
	}
	s.lastEdits = append([]*corev1.FileEdit(nil), req.GetFileEdits()...)
	if cs := s.changesets[req.GetChangesetId()]; cs != nil {
		cs.CurrentPatchsetId = ps.Id
		cs.Patchsets = append(cs.Patchsets, ps)
	}
	return ps, nil
}

func (s *fakeFastPathServer) Restack(_ context.Context, _ *corev1.RestackRequest) (*corev1.RestackResponse, error) {
	return &corev1.RestackResponse{}, nil
}

func (s *fakeFastPathServer) GetBlobStatus(_ context.Context, req *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	records := make([]*corev1.BlobRecord, 0, len(req.GetContentHashes()))
	for _, h := range req.GetContentHashes() {
		records = append(records, &corev1.BlobRecord{
			Id:          "blob_" + strings.TrimPrefix(h, "sha256:"),
			ContentHash: h,
			State:       "available",
		})
	}
	return &corev1.GetBlobStatusResponse{Blobs: records}, nil
}

func (s *fakeFastPathServer) ReadFile(_ context.Context, _ *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error) {
	return nil, status.Error(codes.NotFound, "not found")
}

func startFakeFastPathServer(t *testing.T) (string, *fakeFastPathServer) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	fake := newFakeFastPathServer()
	corev1.RegisterChangesetStackServiceServer(srv, fake)
	corev1.RegisterChangesetServiceServer(srv, fake)
	corev1.RegisterBlobServiceServer(srv, fake)
	corev1.RegisterRepositoryServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String(), fake
}

type liveLazyFixture struct {
	r            Runner
	stdout       *bytes.Buffer
	stderr       *bytes.Buffer
	ws           WorkspaceConfig
	mountRoot    string
	id           string
	manifestPath string
	entries      []lazyfs.BaseEntry
	manifest     *lazyfs.Manifest
	layer        *lazyfs.FS
	cache        *clientcache.ObjectCache
}

func setupLiveLazyFixture(t *testing.T, serverAddr string, files map[string]string) *liveLazyFixture {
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
	if serverAddr != "" {
		if err := r.writeUserConfig(UserConfig{ServerAddr: serverAddr, Token: "test-token"}); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := r.writeUserConfig(UserConfig{ServerAddr: "127.0.0.1:1", Token: "test-token"}); err != nil {
			t.Fatal(err)
		}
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

	var entries []lazyfs.BaseEntry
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
	manifestPath := r.mountManifestPath(id, "commit-1")
	if err := writeManifest(manifestPath, entries); err != nil {
		t.Fatal(err)
	}
	rec := mountRecord{
		ID:            id,
		Account:       "acme",
		Slice:         "app",
		MountPath:     mountRoot,
		BaseCommit:    "commit-1",
		Files:         len(entries),
		IncludedPaths: []string{"/acme/app"},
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
	// Expose .gs inside mountRoot as FUSE's synthetic .gs directory does.
	if err := os.MkdirAll(filepath.Join(mountRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	gsEntries, err := os.ReadDir(r.mountGsDir(id))
	if err != nil {
		t.Fatal(err)
	}
	for _, ge := range gsEntries {
		data, err := os.ReadFile(filepath.Join(r.mountGsDir(id), ge.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mountRoot, ".gs", ge.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	localDir := filepath.Join(r.mountStateDir(id), "local")
	layer, err := lazyfs.Open(localDir, manifest, cacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}

	digest := manifestDigest(manifest)
	listener, closeListener := r.listenMountControl(id)
	if listener == nil {
		t.Fatal("listenMountControl returned nil")
	}
	go serveMountControl(listener, func(req mountControlRequest) mountControlReply {
		reply := mountControlReply{PID: os.Getpid(), BaseCommit: manifest.CommitID()}
		if req.Op == "edits" {
			edits, err := layer.Edits()
			if err != nil {
				reply.Error = err.Error()
				return reply
			}
			reply.Edits = edits
			populateReplyBaseFiles(&reply, manifest, digest, edits)
		}
		return reply
	})
	t.Cleanup(func() {
		closeListener()
		_ = layer.Close()
	})

	ws := WorkspaceConfig{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
		BaseCommitID:  "commit-1",
	}
	return &liveLazyFixture{
		r:            r,
		stdout:       &stdout,
		stderr:       &stderr,
		ws:           ws,
		mountRoot:    mountRoot,
		id:           id,
		manifestPath: manifestPath,
		entries:      entries,
		manifest:     manifest,
		layer:        layer,
		cache:        cache,
	}
}

func TestLazyEverydayCommandsAvoidBaseSnapshotAndManifest(t *testing.T) {
	ctx := context.Background()
	addr, fake := startFakeFastPathServer(t)
	fx := setupLiveLazyFixture(t, addr, map[string]string{
		"/acme/app/main.go":    "package main\nfunc main() {}\n",
		"/acme/app/lib/a.go":   "package lib\n",
		"/acme/app/.gitignore": "*.log\n",
	})

	// Mirror .gitignore for ReadFile through mountRoot.
	if err := os.MkdirAll(filepath.Join(fx.mountRoot, "acme", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.mountRoot, "acme", "app", ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Apply local layer edits: modify main.go, delete lib/a.go, add added.txt, add ignored debug.log.
	if err := fx.layer.WriteFile("/acme/app/main.go", []byte("package main\nfunc main() { println(1) }\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.Remove("/acme/app/lib/a.go"); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.WriteFile("/acme/app/added.txt", []byte("hello\nworld\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.WriteFile("/acme/app/debug.log", []byte("ignored\n"), 0o100644); err != nil {
		t.Fatal(err)
	}

	// Corrupt .gs/base_snapshot.json AND delete manifest-commit-1 on disk.
	// Any code path attempting to read either file fails hard!
	if err := os.WriteFile(filepath.Join(fx.mountRoot, ".gs", "base_snapshot.json"), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fx.manifestPath); err != nil {
		t.Fatal(err)
	}

	// 1. gs status --local --json
	fx.stdout.Reset()
	if err := fx.r.runStatus(ctx, commandOptions{Format: "json"}, true, false); err != nil {
		t.Fatalf("runStatus without base_snapshot/manifest failed: %v", err)
	}
	var stOut statusOutput
	if err := json.Unmarshal(fx.stdout.Bytes(), &stOut); err != nil {
		t.Fatalf("unmarshal status output: %v\n%s", err, fx.stdout.String())
	}
	wantPaths := []string{"/acme/app/added.txt", "/acme/app/lib/a.go", "/acme/app/main.go"}
	if !reflect.DeepEqual(stOut.ChangedPaths, wantPaths) {
		t.Fatalf("status changed_paths = %v, want %v", stOut.ChangedPaths, wantPaths)
	}
	kindByPath := map[string]string{}
	for _, c := range stOut.Changes {
		kindByPath[c.Path] = c.Kind
	}
	if kindByPath["/acme/app/added.txt"] != "added" || kindByPath["/acme/app/lib/a.go"] != "deleted" || kindByPath["/acme/app/main.go"] != "modified" {
		t.Fatalf("unexpected change kinds: %+v", kindByPath)
	}
	if stOut.LinesAdded == 0 || stOut.LinesRemoved == 0 {
		t.Fatalf("expected non-zero line counts from cached base + direct localPath, got +%d -%d", stOut.LinesAdded, stOut.LinesRemoved)
	}

	// 2. gs diff --name-only, --stat, and full unified diff
	fx.stdout.Reset()
	if err := fx.r.runWorkspaceDiff(ctx, commandOptions{}, nil, true, false, diffContextOption{}); err != nil {
		t.Fatalf("runWorkspaceDiff --name-only failed: %v", err)
	}
	if got := strings.TrimSpace(fx.stdout.String()); got != strings.Join(wantPaths, "\n") {
		t.Fatalf("diff --name-only = %q, want %q", got, strings.Join(wantPaths, "\n"))
	}

	fx.stdout.Reset()
	if err := fx.r.runWorkspaceDiff(ctx, commandOptions{}, nil, false, true, diffContextOption{}); err != nil {
		t.Fatalf("runWorkspaceDiff --stat failed: %v", err)
	}
	if !strings.Contains(fx.stdout.String(), "3 changed path(s)") {
		t.Fatalf("diff --stat output = %q", fx.stdout.String())
	}

	fx.stdout.Reset()
	if err := fx.r.runWorkspaceDiff(ctx, commandOptions{}, nil, false, false, diffContextOption{}); err != nil {
		t.Fatalf("runWorkspaceDiff full diff failed: %v", err)
	}
	if !strings.Contains(fx.stdout.String(), "+func main() { println(1) }") || !strings.Contains(fx.stdout.String(), "+hello") {
		t.Fatalf("full diff missing expected hunks:\n%s", fx.stdout.String())
	}

	// 3. snapshotEdits (used by gs cs capture, gs cs update, gs ci)
	snapEdits, _, err := fx.r.snapshotEdits(ctx, nil, UserConfig{}, fx.ws, false)
	if err != nil {
		t.Fatalf("snapshotEdits without base_snapshot/manifest failed: %v", err)
	}
	if got := changedPathsFromEdits(snapEdits); !reflect.DeepEqual(got, wantPaths) {
		t.Fatalf("snapshotEdits paths = %v, want %v", got, wantPaths)
	}

	// 4. gs create (no active stack -> root changeset)
	fx.stdout.Reset()
	if err := fx.r.runStackCreate(ctx, commandOptions{}, "root change", "", "", false, false, false, createSubmitOptions{}, emptyChangesetOptions{}, reviewOptions{}); err != nil {
		t.Fatalf("runStackCreate without base_snapshot/manifest failed: %v", err)
	}
	if got := changedPathsFromEdits(fake.lastEdits); !reflect.DeepEqual(got, wantPaths) {
		t.Fatalf("created changeset edits = %v, want %v", got, wantPaths)
	}

	// 5. gs modify on the root changeset
	if err := fx.layer.WriteFile("/acme/app/added.txt", []byte("hello\nworld\nv2\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	fx.stdout.Reset()
	if err := fx.r.runStackModify(ctx, commandOptions{}, "", true, false); err != nil {
		t.Fatalf("runStackModify without base_snapshot/manifest failed: %v", err)
	}
	if got := changedPathsFromEdits(fake.lastEdits); !reflect.DeepEqual(got, wantPaths) {
		t.Fatalf("modified changeset edits = %v, want %v", got, wantPaths)
	}

	// 6. Stacked child changeset (all ancestor paths still present in local layer -> zero manifest AND zero base_snapshot reads!)
	if err := fx.layer.WriteFile("/acme/app/child.txt", []byte("child\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	fx.stdout.Reset()
	if err := fx.r.runStackCreate(ctx, commandOptions{}, "child change", "", "", false, false, false, createSubmitOptions{}, emptyChangesetOptions{}, reviewOptions{}); err != nil {
		t.Fatalf("stacked runStackCreate without base_snapshot/manifest failed: %v", err)
	}
	if got := changedPathsFromEdits(fake.lastEdits); !reflect.DeepEqual(got, []string{"/acme/app/child.txt"}) {
		t.Fatalf("child changeset edits = %v, want [/acme/app/child.txt]", got)
	}

	// Status on child changeset should only show child.txt (still without base_snapshot.json or manifest!).
	fx.stdout.Reset()
	if err := fx.r.runStatus(ctx, commandOptions{Format: "json"}, false, false); err != nil {
		t.Fatalf("stacked runStatus without base_snapshot/manifest failed: %v", err)
	}
	stOut = statusOutput{}
	if err := json.Unmarshal(fx.stdout.Bytes(), &stOut); err != nil {
		t.Fatalf("unmarshal stacked status output: %v", err)
	}
	if !reflect.DeepEqual(stOut.ChangedPaths, []string{"/acme/app/child.txt"}) {
		t.Fatalf("stacked status changed_paths = %v, want [/acme/app/child.txt]", stOut.ChangedPaths)
	}

	// 7. Stacked child changeset where a parent-modified path is reverted back to commit-1
	// (disappears from layer.Edits()): restoring manifest on disk (while keeping base_snapshot.json corrupt)
	// must emit main.go as changed against the parent changeset.
	if err := writeManifest(fx.manifestPath, fx.entries); err != nil {
		t.Fatal(err)
	}
	if err := fx.layer.Restore("/acme/app/main.go"); err != nil {
		t.Fatal(err)
	}
	fx.stdout.Reset()
	if err := fx.r.runStatus(ctx, commandOptions{Format: "json"}, false, false); err != nil {
		t.Fatalf("stacked runStatus after revert failed: %v", err)
	}
	stOut = statusOutput{}
	if err := json.Unmarshal(fx.stdout.Bytes(), &stOut); err != nil {
		t.Fatalf("unmarshal reverted stacked status: %v", err)
	}
	if !reflect.DeepEqual(stOut.ChangedPaths, []string{"/acme/app/child.txt", "/acme/app/main.go"}) {
		t.Fatalf("reverted stacked status changed_paths = %v, want [/acme/app/child.txt /acme/app/main.go]", stOut.ChangedPaths)
	}
}

func TestOverlayEditSourceDirectLocalPathReads(t *testing.T) {
	ctx := context.Background()
	fx := setupLiveLazyFixture(t, "", map[string]string{
		"/acme/app/main.go":        "package main\n",
		"/acme/app/docs/readme.md": "# docs\n",
	})

	// Modify main.go locally (has state.localPath != ""), do NOT write it into mountRoot.
	if err := fx.layer.WriteFile("/acme/app/main.go", []byte("package main // direct local\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	// Rename docs/readme.md -> guide/readme.md without modifying its content (state.localPath == "").
	if err := fx.layer.Rename("/acme/app/docs", "/acme/app/guide"); err != nil {
		t.Fatal(err)
	}
	// Create symlink (mode 0120000 -> AbsPath == "").
	if err := fx.layer.Symlink("main.go", "/acme/app/link"); err != nil {
		t.Fatal(err)
	}

	_, src, isLazy, err := fx.r.lazyLayerEditSourceFor(fx.ws, nil)
	if err != nil || !isLazy {
		t.Fatalf("lazyLayerEditSourceFor = (%v, %v)", isLazy, err)
	}
	found, err := src.Edits(ctx, BaseSnapshot{}, 1)
	if err != nil {
		t.Fatalf("src.edits: %v", err)
	}

	// 1. Locally modified file must point directly to local/files/... (outside mountRoot),
	//    and readWorkingFile must read it directly without touching mountRoot.
	mainWF, ok := found.Files["/acme/app/main.go"]
	if !ok {
		t.Fatal("missing workingFile for /acme/app/main.go")
	}
	if mainWF.AbsPath == "" || strings.HasPrefix(mainWF.AbsPath, fx.mountRoot+string(filepath.Separator)) {
		t.Fatalf("expected direct localPath outside mountRoot, got %q (mountRoot=%q)", mainWF.AbsPath, fx.mountRoot)
	}
	data, err := readWorkingFile(mainWF, fx.cache)
	if err != nil {
		t.Fatalf("readWorkingFile(mainWF) failed: %v", err)
	}
	if string(data) != "package main // direct local\n" {
		t.Fatalf("readWorkingFile(mainWF) = %q, want %q", string(data), "package main // direct local\n")
	}

	// 2. Renamed base file with no local copy must still point through mountRoot so FUSE fetches on demand.
	movedWF, ok := found.Files["/acme/app/guide/readme.md"]
	if !ok {
		t.Fatal("missing workingFile for /acme/app/guide/readme.md")
	}
	wantMovedAbs := filepath.Join(fx.mountRoot, "acme", "app", "guide", "readme.md")
	if movedWF.AbsPath != wantMovedAbs {
		t.Fatalf("moved base file AbsPath = %q, want %q", movedWF.AbsPath, wantMovedAbs)
	}

	// 3. Symlink must have empty AbsPath and read from cache.
	linkWF, ok := found.Files["/acme/app/link"]
	if !ok {
		t.Fatal("missing workingFile for /acme/app/link")
	}
	if linkWF.AbsPath != "" {
		t.Fatalf("symlink AbsPath = %q, want empty", linkWF.AbsPath)
	}
	linkData, err := readWorkingFile(linkWF, fx.cache)
	if err != nil || string(linkData) != "main.go" {
		t.Fatalf("readWorkingFile(link) = (%q, %v), want (%q, nil)", string(linkData), err, "main.go")
	}
}

func TestOverlayEditSourceIgnoreAndTrackedInManifest(t *testing.T) {
	ctx := context.Background()
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := WorkspaceConfig{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}}

	put := func(p, content string) (lazyfs.BaseEntry, BaseSnapshotFile) {
		obj, err := cache.PutBytes([]byte(content))
		if err != nil {
			t.Fatal(err)
		}
		return lazyfs.BaseEntry{
				Path:        p,
				Kind:        lazyfs.KindFile,
				Mode:        0o100644,
				Size:        int64(len(content)),
				ContentHash: obj.ContentHash,
			}, BaseSnapshotFile{
				Path:        p,
				RelPath:     strings.TrimPrefix(p, "/"),
				ContentHash: obj.ContentHash,
				Mode:        0o100644,
				Size:        int64(len(content)),
			}
	}

	eGitignore, bGitignore := put("/acme/app/.gitignore", "*.log\nbuild/\n")
	eTrackedLog, bTrackedLog := put("/acme/app/tracked.log", "old log\n")
	eMain, bMain := put("/acme/app/main.go", "package main\n")

	manifest, err := lazyfs.NewManifest("commit-1", []lazyfs.BaseEntry{eGitignore, eTrackedLog, eMain})
	if err != nil {
		t.Fatal(err)
	}
	base := BaseSnapshot{
		CommitID: "commit-1",
		Files: map[string]BaseSnapshotFile{
			eGitignore.Path:  bGitignore,
			eTrackedLog.Path: bTrackedLog,
			eMain.Path:       bMain,
		},
	}
	layer, err := lazyfs.Open(t.TempDir(), manifest, cacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	// Modify tracked.log (matches *.log, MUST be kept), add untracked debug.log (MUST be ignored),
	// add untracked build/out.o (MUST be ignored), add untracked keep.txt (MUST be kept).
	if err := layer.WriteFile("/acme/app/tracked.log", []byte("new log\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	if err := layer.WriteFile("/acme/app/debug.log", []byte("ignored\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	if err := mkdirAll(layer, "/acme/app/build"); err != nil {
		t.Fatal(err)
	}
	if err := layer.WriteFile("/acme/app/build/out.o", []byte("ignored\n"), 0o100644); err != nil {
		t.Fatal(err)
	}
	if err := layer.WriteFile("/acme/app/keep.txt", []byte("keep\n"), 0o100644); err != nil {
		t.Fatal(err)
	}

	// Compare against layer base (both useLayerBase=false and useLayerBase=true).
	for _, useLayerBase := range []bool{false, true} {
		found, err := overlayEditSource{FS: layer, WS: ws, UseLayerBase: useLayerBase}.Edits(ctx, base, 1)
		if err != nil {
			t.Fatalf("useLayerBase=%v edits: %v", useLayerBase, err)
		}
		got := changedPathsFromEdits(found.Edits)
		want := []string{"/acme/app/keep.txt", "/acme/app/tracked.log"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("useLayerBase=%v paths = %v, want %v", useLayerBase, got, want)
		}
	}

	// Compare against a parent changeset that deleted tracked.log: tracked.log is still in manifest,
	// so it must NOT be silently dropped by *.log when comparing against the parent changeset.
	parentBase := BaseSnapshot{
		CommitID: "commit-1",
		Files: map[string]BaseSnapshotFile{
			eGitignore.Path: bGitignore,
			eMain.Path:      bMain,
		},
	}
	explicitFound, err := overlayEditSource{FS: layer, WS: ws}.Edits(ctx, parentBase, 1)
	if err != nil {
		t.Fatalf("explicit parentBase edits: %v", err)
	}
	sparseFound, err := overlayEditSource{
		FS:            layer,
		WS:            ws,
		UseLayerBase:  true,
		AncestorEdits: []*corev1.FileEdit{{Op: "delete", Path: "/acme/app/tracked.log"}},
	}.Edits(ctx, BaseSnapshot{}, 1)
	if err != nil {
		t.Fatalf("sparse ancestorEdits edits: %v", err)
	}
	if describeEdits(explicitFound.Edits) != describeEdits(sparseFound.Edits) {
		t.Fatalf("sparse vs explicit edits mismatch:\nexplicit:\n%s\nsparse:\n%s",
			describeEdits(explicitFound.Edits), describeEdits(sparseFound.Edits))
	}
	if got := changedPathsFromEdits(sparseFound.Edits); !reflect.DeepEqual(got, []string{"/acme/app/keep.txt", "/acme/app/tracked.log"}) {
		t.Fatalf("parent-deleted tracked.log paths = %v", got)
	}
}

func TestPruneObjectCacheLazyCachePins(t *testing.T) {
	home := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", cacheDir)

	r := Runner{Home: home, Dir: home, Stdout: io.Discard, Stderr: io.Discard}
	cache, err := clientcache.New(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	obj1, err := cache.PutBytes([]byte("pinned-object-payload-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	obj2, err := cache.PutBytes([]byte("stale-object-payload-a-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	obj3, err := cache.PutBytes([]byte("stale-object-payload-b-0123456789"))
	if err != nil {
		t.Fatal(err)
	}

	// Pin obj1 via a lazy workspace local index.
	id := "0123456789abcdef"
	localDir := filepath.Join(r.mountStateDir(id), "local")
	base, err := lazyfs.NewManifest("commit-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	fsLayer, err := lazyfs.Open(localDir, base, mountd.CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fsLayer.Switch(base, map[string]*lazyfs.BaseEntry{
		"/pinned.txt": {Path: "/pinned.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: obj1.Size, ContentHash: obj1.ContentHash},
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := fsLayer.Close(); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	restoreHook := cachecmd.SetCachePinsHookForTest(func() { calls.Add(1) })
	t.Cleanup(restoreHook)

	// 1. Under MaxBytes: cachePins() MUST NOT be called.
	if _, _, err := cachecmd.PruneObjectCache(r.asApp(), r.cacheDeps(), 1<<20, false); err != nil {
		t.Fatalf("pruneObjectCache under limit: %v", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("cachePins() called %d times when cache is under MaxBytes, want 0", got)
	}

	// 2. Over MaxBytes, but all objects are fresh (newer than cacheMinAge): cachePins() MUST NOT be called.
	if _, _, err := cachecmd.PruneObjectCache(r.asApp(), r.cacheDeps(), 1, false); err != nil {
		t.Fatalf("pruneObjectCache fresh objects: %v", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("cachePins() called %d times when all objects are newer than cacheMinAge, want 0", got)
	}

	// 3. Age all three objects past cacheMinAge and prune over limit: cachePins() MUST be called
	//    exactly ONCE (via sync.Once) across all 3 candidates; obj1 stays, obj2 & obj3 are evicted.
	oldTime := time.Now().Add(-24 * time.Hour)
	for _, h := range []string{obj1.ContentHash, obj2.ContentHash, obj3.ContentHash} {
		p, err := cache.Path(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := cachecmd.PruneObjectCache(r.asApp(), r.cacheDeps(), 1, false); err != nil {
		t.Fatalf("pruneObjectCache stale objects: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("cachePins() called %d times for 3 stale candidates, want 1", got)
	}
	if !cache.Exists(obj1.ContentHash) {
		t.Fatal("pinned object was evicted")
	}
	if cache.Exists(obj2.ContentHash) || cache.Exists(obj3.ContentHash) {
		t.Fatal("unpinned stale objects should have been pruned")
	}
}

func TestReviewLazyEditsShortCircuitsAndChecksManifest(t *testing.T) {
	fx := setupLiveLazyFixture(t, "", map[string]string{
		"/acme/app/main.go": "package main\n",
	})
	if err := os.WriteFile(filepath.Join(fx.mountRoot, ".gs", "base_snapshot.json"), []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}

	view, _, _, err := fx.r.lazyLayerEditSourceFor(fx.ws, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Fewer than reviewMinNewDirFiles normal added files: succeeds even without manifest on disk.
	if err := os.Remove(fx.manifestPath); err != nil {
		t.Fatal(err)
	}
	smallFound := workspaceEdits{
		Edits:     upsertEdits(manyFiles("/acme/app/small", reviewMinNewDirFiles-1)...),
		BaseFiles: map[string]BaseSnapshotFile{},
	}
	if err := fx.r.reviewLazyEdits(commandOptions{}, fx.ws, view, nil, reviewOptions{})(smallFound); err != nil {
		t.Fatalf("small lazy additions failed: %v", err)
	}

	// 2. Repeated slice path with manifest restored (base_snapshot.json still corrupt!): refuses with repeated_slice_path.
	if err := writeManifest(fx.manifestPath, fx.entries); err != nil {
		t.Fatal(err)
	}
	fx.stderr.Reset()
	repeatedFound := workspaceEdits{
		Edits:     upsertEdits(manyFiles("/acme/app/acme/app/src", 3)...),
		BaseFiles: map[string]BaseSnapshotFile{},
	}
	err = fx.r.reviewLazyEdits(commandOptions{}, fx.ws, view, nil, reviewOptions{})(repeatedFound)
	if !isUserErrorCode(err, "repeated_slice_path") {
		t.Fatalf("repeated slice path err = %v, want repeated_slice_path", err)
	}
	if !strings.Contains(fx.stderr.String(), "/acme/app/acme: 3 file(s) added (repeats the slice path)") {
		t.Fatalf("stderr = %q", fx.stderr.String())
	}

	// 3. Large new directory addition with base_snapshot.json still corrupt: reports the new directory.
	fx.stderr.Reset()
	largeFound := workspaceEdits{
		Edits:     upsertEdits(manyFiles("/acme/app/vendor", 150)...),
		BaseFiles: map[string]BaseSnapshotFile{},
	}
	if err := fx.r.reviewLazyEdits(commandOptions{}, fx.ws, view, nil, reviewOptions{})(largeFound); err != nil {
		t.Fatalf("large non-interactive lazy additions failed: %v", err)
	}
	if !strings.Contains(fx.stderr.String(), "/acme/app/vendor: 150 file(s) added") {
		t.Fatalf("stderr = %q", fx.stderr.String())
	}
}

func TestDropIgnoredLazyEditsShortCircuitAndTrackedManifestLookup(t *testing.T) {
	r := Runner{Home: t.TempDir()}
	rec := mountRecord{ID: "0123456789abcdef", BaseCommit: "commit-1"}

	// Empty edits short-circuits even when slice.json doesn't exist.
	if got := r.dropIgnoredLazyEdits(rec, nil, nil); len(got) != 0 {
		t.Fatalf("empty edits returned %v, want empty", got)
	}

	gsDir := r.mountGsDir(rec.ID)
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(gsDir, "slice.json"), WorkspaceConfig{
		Account:       "acme",
		Slice:         "app",
		IncludedPaths: []string{"/acme/app"},
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeManifest(r.mountManifestPath(rec.ID, "commit-1"), []lazyfs.BaseEntry{
		{Path: "/acme/app/tracked.log", Kind: lazyfs.KindFile, Mode: 0o100644, ContentHash: "sha256:aaa"},
	}); err != nil {
		t.Fatal(err)
	}

	edits := []lazyfs.Edit{
		{Op: "upsert", Path: "/acme/app/tracked.log"},
		{Op: "upsert", Path: "/acme/app/untracked.log"},
		{Op: "upsert", Path: "/acme/app/main.go"},
	}
	got := r.dropIgnoredLazyEdits(rec, edits, func(rel string) []byte {
		if rel == "acme/app/.gitignore" {
			return []byte("*.log\n")
		}
		return nil
	})
	var paths []string
	for _, e := range got {
		paths = append(paths, e.Path)
	}
	want := []string{"/acme/app/tracked.log", "/acme/app/main.go"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("kept %v, want %v", paths, want)
	}
}

func TestUserConfigCacheReloadsOnChange(t *testing.T) {
	home := t.TempDir()
	r := Runner{Home: home, Env: map[string]string{}}
	if err := r.writeUserConfig(UserConfig{ServerAddr: "127.0.0.1:9000", Token: "tok-1"}); err != nil {
		t.Fatal(err)
	}
	cache := r.newUserConfigCache()
	cfg1, err := cache.Get()
	if err != nil || cfg1.Token != "tok-1" {
		t.Fatalf("first get = (%+v, %v), want tok-1", cfg1, err)
	}
	// Cached hit returns tok-1.
	cfg2, err := cache.Get()
	if err != nil || cfg2.Token != "tok-1" {
		t.Fatalf("cached get = (%+v, %v), want tok-1", cfg2, err)
	}
	// Rewriting config.json (atomic rename -> new inode) must reload tok-2 immediately.
	if err := r.writeUserConfig(UserConfig{ServerAddr: "127.0.0.1:9000", Token: "tok-2"}); err != nil {
		t.Fatal(err)
	}
	cfg3, err := cache.Get()
	if err != nil || cfg3.Token != "tok-2" {
		t.Fatalf("reloaded get = (%+v, %v), want tok-2", cfg3, err)
	}
	// GS_TOKEN env override must also invalidate cached config.
	r.Env["GS_TOKEN"] = "env-tok-3"
	cfg4, err := cache.Get()
	if err != nil || cfg4.Token != "env-tok-3" {
		t.Fatalf("env override get = (%+v, %v), want env-tok-3", cfg4, err)
	}
}
