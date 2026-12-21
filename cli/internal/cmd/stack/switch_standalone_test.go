package stack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeSwitchServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedBlobServiceServer
	corev1.UnimplementedRepositoryServiceServer

	mu         sync.Mutex
	changesets map[string]*corev1.Changeset
	stacks     map[string]*corev1.ChangesetStack
	blobs      map[string][]byte
}

func newFakeSwitchServer() *fakeSwitchServer {
	return &fakeSwitchServer{
		changesets: map[string]*corev1.Changeset{},
		stacks:     map[string]*corev1.ChangesetStack{},
		blobs:      map[string][]byte{},
	}
}

func (s *fakeSwitchServer) putBlob(content string) string {
	sum := sha256.Sum256([]byte(content))
	hash := "sha256:" + hex.EncodeToString(sum[:])
	s.mu.Lock()
	s.blobs[hash] = []byte(content)
	s.mu.Unlock()
	return hash
}

func (s *fakeSwitchServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sel := strings.TrimSpace(req.GetChangesetId())
	for id, cs := range s.changesets {
		if id == sel || strings.HasPrefix(id, sel) || strings.HasPrefix(strings.TrimPrefix(id, "cs_"), strings.TrimPrefix(sel, "cs_")) {
			return cs, nil
		}
	}
	return nil, grpcstatus.Errorf(codes.NotFound, "changeset %s not found", sel)
}

func (s *fakeSwitchServer) GetStack(_ context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.stacks[req.GetStackId()]
	if !ok {
		return nil, grpcstatus.Errorf(codes.NotFound, "stack %s not found", req.GetStackId())
	}
	return st, nil
}

func (s *fakeSwitchServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	s.mu.Lock()
	data, ok := s.blobs[req.GetContentHash()]
	s.mu.Unlock()
	if !ok {
		return grpcstatus.Errorf(codes.NotFound, "blob %s not found", req.GetContentHash())
	}
	return stream.Send(&corev1.ReadBlobChunk{Data: data})
}

func startFakeSwitchGRPC(t *testing.T, srv *fakeSwitchServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gs, srv)
	corev1.RegisterChangesetStackServiceServer(gs, srv)
	corev1.RegisterBlobServiceServer(gs, srv)
	corev1.RegisterRepositoryServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

type switchTestApp struct {
	cwd    string
	home   string
	addr   string
	wsCfg  workspace.Config
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func (a *switchTestApp) Stdin() io.Reader                  { return strings.NewReader("") }
func (a *switchTestApp) Stdout() io.Writer                 { return &a.stdout }
func (a *switchTestApp) Stderr() io.Writer                 { return &a.stderr }
func (a *switchTestApp) Cwd() string                       { return a.cwd }
func (a *switchTestApp) HomeDir() string                   { return a.home }
func (a *switchTestApp) UserConfigPath() string            { return filepath.Join(a.home, "config.json") }
func (a *switchTestApp) Version() string                   { return "test" }
func (a *switchTestApp) Getenv(string) string              { return "" }
func (a *switchTestApp) ColorEnabled(clibase.Options) bool { return false }
func (a *switchTestApp) ReadUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{ServerAddr: a.addr, Token: "tok"}, nil
}
func (a *switchTestApp) ReadPartialUserConfig() (workspace.UserConfig, error) {
	return workspace.UserConfig{ServerAddr: a.addr, Token: "tok"}, nil
}
func (a *switchTestApp) WriteUserConfig(workspace.UserConfig) error { return nil }
func (a *switchTestApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return a.wsCfg, nil
}
func (a *switchTestApp) ResolveCommitLogPath(raw string) (string, error) { return raw, nil }
func (a *switchTestApp) WithSession(context.Context, func(clibase.Session) error) error {
	return nil
}
func (a *switchTestApp) DialServer(_ context.Context, addr string) (*grpc.ClientConn, error) {
	return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
}
func (a *switchTestApp) WriteJSONOutput(opts clibase.Options, v any) error {
	return clibase.WriteJSONOutput(&a.stdout, opts, v)
}

func setupSwitchWorkspace(t *testing.T, addr string, baseFiles map[string]string, state workspace.State) (*switchTestApp, Deps, string) {
	t.Helper()
	root := t.TempDir()
	home := t.TempDir()
	cacheDir := t.TempDir()
	gsDir := filepath.Join(root, ".gs")
	if err := os.MkdirAll(filepath.Join(root, "acme", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsCfg := workspace.Config{
		Account:       "acme",
		Slice:         "app",
		BaseCommitID:  state.BaseCommitID,
		IncludedPaths: []string{"/acme/app"},
	}
	snapFiles := map[string]workspace.BaseSnapshotFile{}
	for globalPath, content := range baseFiles {
		rel, err := worktree.RelPath(wsCfg, globalPath)
		if err != nil {
			t.Fatal(err)
		}
		fullPath := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		snapFiles[globalPath] = workspace.BaseSnapshotFile{
			Path:        globalPath,
			RelPath:     rel,
			ContentHash: "sha256:" + hex.EncodeToString(sum[:]),
			Mode:        0o100644,
			Size:        int64(len(content)),
		}
	}
	if err := workspace.WriteJSONFile(filepath.Join(gsDir, "slice.json"), wsCfg, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteJSONFile(filepath.Join(gsDir, "state.json"), state, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := workspace.WriteBaseSnapshot(root, workspace.BaseSnapshot{CommitID: state.BaseCommitID, Files: snapFiles}); err != nil {
		t.Fatal(err)
	}
	cache, err := clientcache.New(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	app := &switchTestApp{cwd: root, home: home, addr: addr, wsCfg: wsCfg}
	deps := Deps{
		ObjectCache: func() (*clientcache.ObjectCache, error) {
			return cache, nil
		},
	}
	return app, deps, root
}

func TestRunSwitch_NoActiveStack_StandaloneDraft(t *testing.T) {
	srv := newFakeSwitchServer()
	baseContent := "package app\n// base\n"
	updatedContent := "package app\n// standalone edit\n"
	newContent := "package app\n// brand new file\n"
	updatedHash := srv.putBlob(updatedContent)
	newHash := srv.putBlob(newContent)

	cs := &corev1.Changeset{
		Id:                    "cs_standalone1234",
		Status:                "draft",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:          "cmt_base_1",
		CurrentPatchsetId:     "ps_standalone_1",
		CurrentPatchsetNumber: 1,
		Patchsets: []*corev1.Patchset{
			{
				Id:           "ps_standalone_1",
				Number:       1,
				BaseCommitId: "cmt_base_1",
				FileEdits: []*corev1.FileEdit{
					{Op: "modify", Path: "/acme/app/main.go", ContentHash: updatedHash, Mode: 0o100644},
					{Op: "add", Path: "/acme/app/extra.go", ContentHash: newHash, Mode: 0o100644},
				},
			},
		},
	}
	srv.changesets[cs.Id] = cs

	addr := startFakeSwitchGRPC(t, srv)
	app, deps, root := setupSwitchWorkspace(t, addr, map[string]string{
		"/acme/app/main.go": baseContent,
	}, workspace.State{BaseCommitID: "cmt_base_1"})

	// Seed a stale conflicts file to verify RunSwitch clears it.
	if err := workspace.WriteJSONFile(filepath.Join(root, ".gs", "conflicts.json"), workspace.ConflictState{
		Conflicts: []workspace.Conflict{{Path: "/acme/app/main.go"}},
	}, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RunSwitch(app, deps, context.Background(), clibase.Options{Format: "json"}, "cs_standalone1234"); err != nil {
		t.Fatalf("RunSwitch standalone draft failed: %v", err)
	}

	// Verify materialized files on disk.
	gotMain, err := os.ReadFile(filepath.Join(root, "acme", "app", "main.go"))
	if err != nil || string(gotMain) != updatedContent {
		t.Fatalf("main.go = (%q, %v), want %q", string(gotMain), err, updatedContent)
	}
	gotExtra, err := os.ReadFile(filepath.Join(root, "acme", "app", "extra.go"))
	if err != nil || string(gotExtra) != newContent {
		t.Fatalf("extra.go = (%q, %v), want %q", string(gotExtra), err, newContent)
	}

	// Verify .gs/state.json updated and conflicts.json removed.
	var gotState workspace.State
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &gotState); err != nil {
		t.Fatal(err)
	}
	if gotState.ActiveStackID != "" || gotState.CurrentChangesetID != cs.Id || gotState.CurrentPatchsetID != "ps_standalone_1" {
		t.Fatalf("unexpected state.json: %+v", gotState)
	}
	if _, err := os.Stat(filepath.Join(root, ".gs", "conflicts.json")); !os.IsNotExist(err) {
		t.Fatalf("expected conflicts.json to be cleared, stat err = %v", err)
	}

	var out SwitchOutput
	if err := json.Unmarshal(app.stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode json: %v\nraw: %s", err, app.stdout.String())
	}
	if out.ChangesetID != cs.Id || out.PatchsetID != "ps_standalone_1" || out.PatchsetNumber != 1 || out.StackID != "" {
		t.Fatalf("unexpected SwitchOutput: %+v", out)
	}
}

func TestRunSwitch_NoActiveStack_StackedDraft(t *testing.T) {
	srv := newFakeSwitchServer()
	parentContent := "package app\n// parent\n"
	childContent := "package app\n// child\n"
	parentHash := srv.putBlob(parentContent)
	childHash := srv.putBlob(childContent)

	parentCS := &corev1.Changeset{
		Id:                    "cs_parent1111",
		Status:                "draft",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:          "cmt_base_1",
		StackId:               "stk_remote_1",
		CurrentPatchsetId:     "ps_parent_1",
		CurrentPatchsetNumber: 1,
		Patchsets: []*corev1.Patchset{
			{
				Id:           "ps_parent_1",
				Number:       1,
				BaseCommitId: "cmt_base_1",
				FileEdits:    []*corev1.FileEdit{{Op: "add", Path: "/acme/app/parent.go", ContentHash: parentHash, Mode: 0o100644}},
			},
		},
	}
	childCS := &corev1.Changeset{
		Id:                    "cs_child2222",
		Status:                "draft",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:          "cmt_base_1",
		StackId:               "stk_remote_1",
		ParentChangesetId:     parentCS.Id,
		CurrentPatchsetId:     "ps_child_1",
		CurrentPatchsetNumber: 1,
		Patchsets: []*corev1.Patchset{
			{
				Id:           "ps_child_1",
				Number:       1,
				BaseCommitId: "cmt_base_1",
				FileEdits:    []*corev1.FileEdit{{Op: "add", Path: "/acme/app/child.go", ContentHash: childHash, Mode: 0o100644}},
			},
		},
	}
	srv.changesets[parentCS.Id] = parentCS
	srv.changesets[childCS.Id] = childCS
	srv.stacks["stk_remote_1"] = &corev1.ChangesetStack{
		Id:           "stk_remote_1",
		Status:       "open",
		BaseCommitId: "cmt_base_1",
		RootEntryId:  parentCS.Id,
		Entries: []*corev1.ChangesetStackEntry{
			{ChangesetId: parentCS.Id, Changeset: parentCS},
			{ChangesetId: childCS.Id, ParentChangesetId: parentCS.Id, Changeset: childCS},
		},
	}

	addr := startFakeSwitchGRPC(t, srv)
	app, deps, root := setupSwitchWorkspace(t, addr, map[string]string{}, workspace.State{BaseCommitID: "cmt_base_1"})

	if err := RunSwitch(app, deps, context.Background(), clibase.Options{Format: "text"}, childCS.Id); err != nil {
		t.Fatalf("RunSwitch stacked draft failed: %v", err)
	}

	// Both parent and child files must be materialized.
	if got, err := os.ReadFile(filepath.Join(root, "acme", "app", "parent.go")); err != nil || string(got) != parentContent {
		t.Fatalf("parent.go = (%q, %v), want %q", string(got), err, parentContent)
	}
	if got, err := os.ReadFile(filepath.Join(root, "acme", "app", "child.go")); err != nil || string(got) != childContent {
		t.Fatalf("child.go = (%q, %v), want %q", string(got), err, childContent)
	}

	var gotState workspace.State
	if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &gotState); err != nil {
		t.Fatal(err)
	}
	if gotState.ActiveStackID != "stk_remote_1" || gotState.CurrentChangesetID != childCS.Id || gotState.CurrentPatchsetID != "ps_child_1" {
		t.Fatalf("unexpected state.json: %+v", gotState)
	}
}

func TestRunSwitch_CrossStackAndLazyWorkspace(t *testing.T) {
	srv := newFakeSwitchServer()
	aHash := srv.putBlob("package app\n// A\n")
	bHash := srv.putBlob("package app\n// B\n")

	csA := &corev1.Changeset{
		Id:                    "cs_stackA001",
		Status:                "draft",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:          "cmt_base_1",
		StackId:               "stk_A",
		CurrentPatchsetId:     "ps_A_1",
		CurrentPatchsetNumber: 1,
		Patchsets: []*corev1.Patchset{
			{Id: "ps_A_1", Number: 1, BaseCommitId: "cmt_base_1", FileEdits: []*corev1.FileEdit{{Op: "add", Path: "/acme/app/a.go", ContentHash: aHash, Mode: 0o100644}}},
		},
	}
	csB := &corev1.Changeset{
		Id:                    "cs_stackB002",
		Status:                "draft",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:          "cmt_base_1",
		StackId:               "stk_B",
		CurrentPatchsetId:     "ps_B_1",
		CurrentPatchsetNumber: 1,
		Patchsets: []*corev1.Patchset{
			{Id: "ps_B_1", Number: 1, BaseCommitId: "cmt_base_1", FileEdits: []*corev1.FileEdit{{Op: "add", Path: "/acme/app/b.go", ContentHash: bHash, Mode: 0o100644}}},
		},
	}
	srv.changesets[csA.Id] = csA
	srv.changesets[csB.Id] = csB
	srv.stacks["stk_A"] = &corev1.ChangesetStack{
		Id:           "stk_A",
		Status:       "open",
		BaseCommitId: "cmt_base_1",
		RootEntryId:  csA.Id,
		Entries:      []*corev1.ChangesetStackEntry{{ChangesetId: csA.Id, Changeset: csA}},
	}
	srv.stacks["stk_B"] = &corev1.ChangesetStack{
		Id:           "stk_B",
		Status:       "open",
		BaseCommitId: "cmt_base_1",
		RootEntryId:  csB.Id,
		Entries:      []*corev1.ChangesetStackEntry{{ChangesetId: csB.Id, Changeset: csB}},
	}

	addr := startFakeSwitchGRPC(t, srv)

	t.Run("cross-stack switch in eager workspace", func(t *testing.T) {
		app, deps, root := setupSwitchWorkspace(t, addr, map[string]string{}, workspace.State{
			BaseCommitID:       "cmt_base_1",
			ActiveStackID:      "stk_A",
			CurrentChangesetID: csA.Id,
			CurrentPatchsetID:  "ps_A_1",
		})
		// Place csA's file on disk so workspace is clean relative to csA.
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "a.go"), []byte("package app\n// A\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RunSwitch(app, deps, context.Background(), clibase.Options{Format: "text"}, csB.Id); err != nil {
			t.Fatalf("cross-stack RunSwitch failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "acme", "app", "a.go")); !os.IsNotExist(err) {
			t.Fatalf("expected old stack file a.go to be removed, err=%v", err)
		}
		if got, err := os.ReadFile(filepath.Join(root, "acme", "app", "b.go")); err != nil || string(got) != "package app\n// B\n" {
			t.Fatalf("b.go = (%q, %v)", string(got), err)
		}
		var gotState workspace.State
		if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &gotState); err != nil {
			t.Fatal(err)
		}
		if gotState.ActiveStackID != "stk_B" || gotState.CurrentChangesetID != csB.Id || gotState.CurrentPatchsetID != "ps_B_1" {
			t.Fatalf("unexpected state after cross-stack switch: %+v", gotState)
		}
	})

	t.Run("no-active-stack switch in lazy workspace", func(t *testing.T) {
		app, deps, root := setupSwitchWorkspace(t, addr, map[string]string{}, workspace.State{
			BaseCommitID: "cmt_base_1",
		})
		var (
			reportedAncestors []*corev1.FileEdit
			diffEdits         []*corev1.FileEdit
			switched          bool
		)
		deps.CurrentLazyWorkspace = func() (*LazyHandle, error) {
			return &LazyHandle{BaseCommit: "cmt_base_1"}, nil
		}
		deps.FetchEditsSnapshotAllowOffline = func(*LazyHandle) (*LazyEditsSnapshot, error) {
			return &LazyEditsSnapshot{LiveMount: true}, nil
		}
		deps.ReportedEditsAgainstAncestors = func(_ context.Context, _ *LazyHandle, _ workspace.Config, _ *LazyEditsSnapshot, ancestors []*corev1.FileEdit) (worktree.Edits, error) {
			reportedAncestors = ancestors
			return worktree.Edits{}, nil
		}
		deps.LazyFileEditsDiff = func(_ context.Context, _ *grpc.ClientConn, _ workspace.UserConfig, _ workspace.Config, _ *LazyHandle, _ *lazyfs.Manifest, edits []*corev1.FileEdit) (map[string]*lazyfs.BaseEntry, error) {
			diffEdits = edits
			return map[string]*lazyfs.BaseEntry{}, nil
		}
		deps.SwitchLazyWorkspaceWithDiff = func(_ context.Context, _ *LazyHandle, _ workspace.Config, _ *lazyfs.Manifest, _ map[string]*lazyfs.BaseEntry, _ LazySwitchOptions) error {
			switched = true
			return nil
		}

		if err := RunSwitch(app, deps, context.Background(), clibase.Options{Format: "text"}, csB.Id); err != nil {
			t.Fatalf("lazy RunSwitch failed: %v", err)
		}
		if len(reportedAncestors) != 0 {
			t.Fatalf("expected empty ancestors when switching from no active changeset, got %d", len(reportedAncestors))
		}
		if !switched || len(diffEdits) != 1 || diffEdits[0].GetPath() != "/acme/app/b.go" {
			t.Fatalf("expected lazy switch with b.go edit, switched=%v diffEdits=%+v", switched, diffEdits)
		}
		var gotState workspace.State
		if err := workspace.ReadJSONFile(filepath.Join(root, ".gs", "state.json"), &gotState); err != nil {
			t.Fatal(err)
		}
		if gotState.ActiveStackID != "stk_B" || gotState.CurrentChangesetID != csB.Id {
			t.Fatalf("unexpected lazy state: %+v", gotState)
		}
	})
}

func TestRunSwitch_NoActiveStack_ValidationAndErrors(t *testing.T) {
	srv := newFakeSwitchServer()
	fileHash := srv.putBlob("package app\n// draft\n")

	srv.changesets["cs_draft_ok"] = &corev1.Changeset{
		Id:                    "cs_draft_ok",
		Status:                "draft",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:          "cmt_base_1",
		CurrentPatchsetId:     "ps_ok_1",
		CurrentPatchsetNumber: 1,
		Patchsets:             []*corev1.Patchset{{Id: "ps_ok_1", Number: 1, BaseCommitId: "cmt_base_1", FileEdits: []*corev1.FileEdit{{Op: "add", Path: "/acme/app/ok.go", ContentHash: fileHash, Mode: 0o100644}}}},
	}
	srv.changesets["cs_submitted"] = &corev1.Changeset{
		Id:             "cs_submitted",
		Status:         "submitted",
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:   "cmt_base_1",
	}
	srv.changesets["cs_other_slice"] = &corev1.Changeset{
		Id:             "cs_other_slice",
		Status:         "draft",
		AuthoringSlice: &corev1.SliceRef{Account: "other", Slice: "repo"},
		BaseCommitId:   "cmt_base_1",
	}
	srv.changesets["cs_stale_base"] = &corev1.Changeset{
		Id:                    "cs_stale_base",
		Status:                "draft",
		AuthoringSlice:        &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:          "cmt_other_base_99",
		CurrentPatchsetId:     "ps_stale_1",
		CurrentPatchsetNumber: 1,
		Patchsets:             []*corev1.Patchset{{Id: "ps_stale_1", Number: 1, BaseCommitId: "cmt_other_base_99"}},
	}

	addr := startFakeSwitchGRPC(t, srv)

	t.Run("rejects dirty workspace against base snapshot", func(t *testing.T) {
		app, deps, root := setupSwitchWorkspace(t, addr, map[string]string{}, workspace.State{BaseCommitID: "cmt_base_1"})
		if err := os.WriteFile(filepath.Join(root, "acme", "app", "dirty.go"), []byte("dirty"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := RunSwitch(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_draft_ok")
		if !clibase.IsUserErrorCode(err, "workspace_dirty") {
			t.Fatalf("expected workspace_dirty, got %v", err)
		}
	})

	t.Run("rejects non-draft changeset", func(t *testing.T) {
		app, deps, _ := setupSwitchWorkspace(t, addr, map[string]string{}, workspace.State{BaseCommitID: "cmt_base_1"})
		err := RunSwitch(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_submitted")
		if !clibase.IsUserErrorCode(err, "invalid_changeset_status") {
			t.Fatalf("expected invalid_changeset_status, got %v", err)
		}
	})

	t.Run("rejects slice mismatch", func(t *testing.T) {
		app, deps, _ := setupSwitchWorkspace(t, addr, map[string]string{}, workspace.State{BaseCommitID: "cmt_base_1"})
		err := RunSwitch(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_other_slice")
		if !clibase.IsUserErrorCode(err, "slice_mismatch") {
			t.Fatalf("expected slice_mismatch, got %v", err)
		}
	})

	t.Run("surfaces clean hint on base commit mismatch", func(t *testing.T) {
		app, deps, _ := setupSwitchWorkspace(t, addr, map[string]string{}, workspace.State{BaseCommitID: "cmt_base_1"})
		err := RunSwitch(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_stale_base")
		if !clibase.IsUserErrorCode(err, "workspace_base_mismatch") {
			t.Fatalf("expected workspace_base_mismatch, got %v", err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "gs sync") || !strings.Contains(msg, "gs init --changeset") {
			t.Fatalf("expected clean hint with gs sync and gs init --changeset, got: %s", msg)
		}
	})

	t.Run("unknown changeset returns stack_entry_not_found", func(t *testing.T) {
		app, deps, _ := setupSwitchWorkspace(t, addr, map[string]string{}, workspace.State{BaseCommitID: "cmt_base_1"})
		err := RunSwitch(app, deps, context.Background(), clibase.Options{Format: "text"}, "cs_missing_9999")
		if !clibase.IsUserErrorCode(err, "stack_entry_not_found") {
			t.Fatalf("expected stack_entry_not_found, got %v", err)
		}
	})
}
