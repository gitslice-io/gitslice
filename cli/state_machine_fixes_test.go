package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cachecmd "gitslice.io/gitslice/cli/internal/cmd/cache"
	mountcmd "gitslice.io/gitslice/cli/internal/cmd/mount"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setupTestCLIWorkspace(t *testing.T, serverAddr string, state WorkspaceState, baseFiles map[string]BaseSnapshotFile) (Runner, string, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	wsDir := t.TempDir()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	r := Runner{Home: home, Dir: wsDir, Stdout: &stdout, Stderr: &stderr}
	if serverAddr != "" {
		if err := r.writeUserConfig(UserConfig{ServerAddr: serverAddr, Token: "secret-token", SubjectID: "user_alice"}); err != nil {
			t.Fatal(err)
		}
	}
	baseCommit := firstNonEmpty(state.BaseCommitID, "cmt_base")
	state.BaseCommitID = baseCommit
	if err := writeJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), WorkspaceConfig{
		Account:        "acme",
		Slice:          "payment",
		SliceID:        "slice_acme_payment",
		DefinitionHash: "sha256:def",
		IncludedPaths:  []string{"/acme/payment"},
		BaseCommitID:   baseCommit,
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(wsDir, ".gs", "state.json"), state, 0o644); err != nil {
		t.Fatal(err)
	}
	if baseFiles == nil {
		baseFiles = map[string]BaseSnapshotFile{}
	}
	if err := writeJSONFile(filepath.Join(wsDir, ".gs", "base_snapshot.json"), BaseSnapshot{
		CommitID: baseCommit,
		Files:    baseFiles,
	}, 0o644); err != nil {
		t.Fatal(err)
	}
	return r, wsDir, &stdout, &stderr
}

// A1: hasWorkspaceConflictMarkers must detect both sync and restack update markers.
func TestHasWorkspaceConflictMarkersDetectsUpdateMarkers(t *testing.T) {
	cases := []struct {
		name string
		data string
		want bool
	}{
		{"sync local", "<<<<<<< gitslice local\nfoo\n", true},
		{"sync base", "||||||| gitslice base\nfoo\n", true},
		{"sync remote", ">>>>>>> gitslice remote\n", true},
		{"update local", "<<<<<<< gitslice update local\nfoo\n", true},
		{"update base", "||||||| gitslice update base\nfoo\n", true},
		{"update remote", ">>>>>>> gitslice update remote\n", true},
		{"clean file", "package main\nfunc main() {}\n", false},
	}
	for _, tc := range cases {
		if got := hasWorkspaceConflictMarkers([]byte(tc.data)); got != tc.want {
			t.Errorf("%s: hasWorkspaceConflictMarkers = %v, want %v", tc.name, got, tc.want)
		}
	}
}

type fakeSyncRestackConflictServer struct {
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedBlobServiceServer

	stackBefore *corev1.ChangesetStack
	stackAfter  *corev1.ChangesetStack
	conflicted  *corev1.Changeset
	restacked   bool
	newCommit   string
}

func (f *fakeSyncRestackConflictServer) GetRef(ctx context.Context, req *corev1.GetRefRequest) (*corev1.Ref, error) {
	return &corev1.Ref{Name: req.RefName, CommitId: f.newCommit}, nil
}

func (f *fakeSyncRestackConflictServer) ResolvePath(ctx context.Context, req *corev1.ResolvePathRequest) (*corev1.ResolvePathResponse, error) {
	return nil, status.Error(codes.NotFound, "path not found")
}

func (f *fakeSyncRestackConflictServer) GetStack(ctx context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	if f.restacked {
		return f.stackAfter, nil
	}
	return f.stackBefore, nil
}

func (f *fakeSyncRestackConflictServer) Restack(ctx context.Context, req *corev1.RestackRequest) (*corev1.RestackResponse, error) {
	f.restacked = true
	return &corev1.RestackResponse{
		StackId: req.StackId,
		Status:  "conflicts",
		Entries: []*corev1.Changeset{f.conflicted},
	}, nil
}

func (f *fakeSyncRestackConflictServer) GetChangeset(ctx context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	if req.ChangesetId == f.conflicted.Id {
		return f.conflicted, nil
	}
	return fakeStackChangeset(req.ChangesetId, "ps_1"), nil
}

func (f *fakeSyncRestackConflictServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	return status.Error(codes.NotFound, "blob not found")
}

// A2: Stack gs sync with restack conflicts persists .gs/conflicts.json and materializes markers.
func TestWorkspaceSyncRestackConflictRecordsAndMaterializes(t *testing.T) {
	rootCS := fakeStackChangeset("cs_root", "ps_root_1")
	childBefore := fakeStackChangeset("cs_child", "ps_child_1")
	childAfter := &corev1.Changeset{
		Id:                    "cs_child",
		StackId:               "stk_1",
		BaseCommitId:          "cmt_new",
		TargetRef:             "refs/global/main",
		Status:                "draft",
		CurrentPatchsetId:     "ps_child_2",
		CurrentPatchsetNumber: 2,
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_child_2",
			ChangesetId:  "cs_child",
			Number:       2,
			BaseCommitId: "cmt_new",
			BaseKind:     "patchset",
			Conflicts: []*corev1.PatchsetConflict{{
				Path:          "/acme/payment/conflict.go",
				ConflictClass: "restack",
			}},
		}},
	}
	srv := &fakeSyncRestackConflictServer{
		newCommit:  "cmt_new",
		conflicted: childAfter,
		stackBefore: &corev1.ChangesetStack{
			Id:            "stk_1",
			BaseCommitId:  "cmt_base",
			Status:        "open",
			RootEntryId:   "cs_root",
			ActiveEntryId: "cs_root",
			Entries: []*corev1.ChangesetStackEntry{
				{StackId: "stk_1", ChangesetId: "cs_root", Changeset: rootCS},
				{StackId: "stk_1", ChangesetId: "cs_child", ParentChangesetId: "cs_root", Changeset: childBefore},
			},
		},
		stackAfter: &corev1.ChangesetStack{
			Id:            "stk_1",
			BaseCommitId:  "cmt_new",
			Status:        "open",
			RootEntryId:   "cs_root",
			ActiveEntryId: "cs_child",
			Entries: []*corev1.ChangesetStackEntry{
				{StackId: "stk_1", ChangesetId: "cs_root", Changeset: rootCS},
				{StackId: "stk_1", ChangesetId: "cs_child", ParentChangesetId: "cs_root", Changeset: childAfter},
			},
		},
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	corev1.RegisterChangesetStackServiceServer(gsrv, srv)
	corev1.RegisterChangesetServiceServer(gsrv, srv)
	corev1.RegisterRepositoryServiceServer(gsrv, srv)
	corev1.RegisterBlobServiceServer(gsrv, srv)
	t.Cleanup(gsrv.Stop)
	go func() { _ = gsrv.Serve(lis) }()

	r, wsDir, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{
		ActiveStackID:      "stk_1",
		CurrentChangesetID: "cs_root",
		CurrentPatchsetID:  "ps_root_1",
		BaseCommitID:       "cmt_base",
	}, nil)

	err = r.Run(context.Background(), []string{"sync"})
	if !isUserErrorCode(err, "sync_conflicts") {
		t.Fatalf("sync err = %v, want sync_conflicts", err)
	}
	state, err := r.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if state.CurrentChangesetID != "cs_child" || state.CurrentPatchsetID != "ps_child_2" || state.BaseCommitID != "cmt_new" {
		t.Fatalf("state = %+v, want cs_child/ps_child_2/cmt_new", state)
	}
	cState, has, err := r.readWorkspaceConflictState()
	if err != nil || !has {
		t.Fatalf("conflicts.json missing after sync restack conflict: has=%v err=%v", has, err)
	}
	if cState.ChangesetID != "cs_child" || cState.PatchsetID != "ps_child_2" || len(cState.Conflicts) != 1 {
		t.Fatalf("unexpected conflict state: %+v", cState)
	}
	data, err := os.ReadFile(filepath.Join(wsDir, "acme", "payment", "conflict.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !hasWorkspaceConflictMarkers(data) {
		t.Fatalf("expected conflict markers in conflict.go, got:\n%s", string(data))
	}
}

type fakeUpdateService struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedBlobServiceServer

	cs                  *corev1.Changeset
	stack               *corev1.ChangesetStack
	returnedPatchsetID  string
	returnedPatchsetNum int64
	failUpdateInfo      bool
	abandonedID         string
}

func (f *fakeUpdateService) GetChangeset(ctx context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return f.cs, nil
}

func (f *fakeUpdateService) GetStack(ctx context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	return f.stack, nil
}

func (f *fakeUpdateService) UpdateChangeset(ctx context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	return &corev1.Patchset{
		Id:          f.returnedPatchsetID,
		ChangesetId: req.ChangesetId,
		Number:      f.returnedPatchsetNum,
	}, nil
}

func (f *fakeUpdateService) UpdateChangesetInfo(ctx context.Context, req *corev1.UpdateChangesetInfoRequest) (*corev1.Changeset, error) {
	if f.failUpdateInfo {
		return nil, status.Error(codes.Internal, "retitle failed")
	}
	return f.cs, nil
}

func (f *fakeUpdateService) Restack(ctx context.Context, req *corev1.RestackRequest) (*corev1.RestackResponse, error) {
	return &corev1.RestackResponse{StackId: req.StackId, Status: "clean"}, nil
}

func (f *fakeUpdateService) AbandonChangeset(ctx context.Context, req *corev1.AbandonChangesetRequest) (*corev1.Empty, error) {
	f.abandonedID = req.ChangesetId
	return &corev1.Empty{}, nil
}

func (f *fakeUpdateService) GetBlobStatus(ctx context.Context, req *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	return &corev1.GetBlobStatusResponse{}, nil
}

func (f *fakeUpdateService) UploadBlob(ctx context.Context, req *corev1.UploadBlobRequest) (*corev1.UploadBlobResponse, error) {
	hash := req.ContentHash
	if hash == "" {
		hash = objectid.RawContentHash(req.Data)
	}
	return &corev1.UploadBlobResponse{BlobId: "blob_" + hash, ContentHash: hash, Size: int64(len(req.Data))}, nil
}

func (f *fakeUpdateService) UploadBlobs(ctx context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	res := &corev1.UploadBlobsResponse{}
	for _, b := range req.Blobs {
		hash := b.ContentHash
		if hash == "" {
			hash = objectid.RawContentHash(b.Data)
		}
		res.Blobs = append(res.Blobs, &corev1.UploadBlobResponse{BlobId: "blob_" + hash, ContentHash: hash, Size: int64(len(b.Data))})
	}
	return res, nil
}

// A3: runStackModify conflict guard, clearing conflicts, persisting patchset before UpdateChangesetInfo,
// and runChangesetUpdate clearing conflicts on idempotent early return.
func TestModifyAndChangesetUpdateConflictLifecycle(t *testing.T) {
	cs := fakeStackChangeset("cs_1", "ps_1")
	stack := &corev1.ChangesetStack{
		Id:           "stk_1",
		BaseCommitId: "cmt_base",
		RootEntryId:  "cs_1",
		Entries:      []*corev1.ChangesetStackEntry{{StackId: "stk_1", ChangesetId: "cs_1", Changeset: cs}},
	}
	svc := &fakeUpdateService{cs: cs, stack: stack, returnedPatchsetID: "ps_2", returnedPatchsetNum: 2}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gsrv, svc)
	corev1.RegisterChangesetStackServiceServer(gsrv, svc)
	corev1.RegisterBlobServiceServer(gsrv, svc)
	t.Cleanup(gsrv.Stop)
	go func() { _ = gsrv.Serve(lis) }()

	r, wsDir, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{
		ActiveStackID:      "stk_1",
		CurrentChangesetID: "cs_1",
		CurrentPatchsetID:  "ps_1",
		BaseCommitID:       "cmt_base",
	}, nil)

	conflictPath := filepath.Join(wsDir, "acme", "payment", "a.go")
	if err := os.MkdirAll(filepath.Dir(conflictPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// Write restack update conflict markers.
	if err := os.WriteFile(conflictPath, []byte("<<<<<<< gitslice update local\nx\n=======\ny\n>>>>>>> gitslice update remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	conflictState := WorkspaceConflictState{
		ChangesetID: "cs_1",
		PatchsetID:  "ps_1",
		Conflicts:   []WorkspaceConflict{{Path: "/acme/payment/a.go", ConflictClass: "restack"}},
	}
	if err := r.writeWorkspaceConflictState(conflictState); err != nil {
		t.Fatal(err)
	}

	// 1. gs modify must block while restack update conflict markers remain.
	if err := r.runStackModify(context.Background(), commandOptions{}, "", true, false); !isUserErrorCode(err, "unresolved_conflicts") {
		t.Fatalf("runStackModify with markers = %v, want unresolved_conflicts", err)
	}

	// 2. Resolve markers, then fail UpdateChangesetInfo (--message): CurrentPatchsetID must STILL be persisted and conflicts cleared!
	if err := os.WriteFile(conflictPath, []byte("resolved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc.failUpdateInfo = true
	if err := r.runStackModify(context.Background(), commandOptions{}, "new title", true, false); err == nil || !strings.Contains(err.Error(), "retitle failed") {
		t.Fatalf("expected UpdateChangesetInfo failure, got: %v", err)
	}
	state, err := r.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if state.CurrentPatchsetID != "ps_2" {
		t.Fatalf("CurrentPatchsetID = %q after UpdateChangesetInfo failure, want ps_2", state.CurrentPatchsetID)
	}
	if _, has, err := r.readWorkspaceConflictState(); err != nil || has {
		t.Fatalf("conflicts.json not cleared after runStackModify UpdateChangeset: has=%v err=%v", has, err)
	}

	// 3. runChangesetUpdate idempotent early return (patchset.Id == previousPatchsetID) must also clear conflicts.json!
	if err := r.writeWorkspaceConflictState(WorkspaceConflictState{
		ChangesetID: "cs_1",
		PatchsetID:  "ps_2",
		Conflicts:   []WorkspaceConflict{{Path: "/acme/payment/a.go", ConflictClass: "content"}},
	}); err != nil {
		t.Fatal(err)
	}
	svc.returnedPatchsetID = "ps_2"
	if err := r.runChangesetUpdate(context.Background(), commandOptions{}); err != nil {
		t.Fatalf("runChangesetUpdate idempotent failed: %v", err)
	}
	if _, has, err := r.readWorkspaceConflictState(); err != nil || has {
		t.Fatalf("conflicts.json not cleared on idempotent runChangesetUpdate: has=%v err=%v", has, err)
	}
}

// A3: runStackSubmit and runStackSubmitActivePath reject unresolved conflicts.
func TestStackSubmitRejectsUnresolvedConflicts(t *testing.T) {
	submitSrv := newFakeStackSubmitServer()
	serverAddr := startFakeStackSubmitServer(t, submitSrv)
	r, _, _, _ := setupTestCLIWorkspace(t, serverAddr, WorkspaceState{
		ActiveStackID:      "stk_1",
		CurrentChangesetID: "cs_root",
		CurrentPatchsetID:  "ps_root_1",
		BaseCommitID:       "cmt_base",
	}, nil)
	if err := r.writeWorkspaceConflictState(WorkspaceConflictState{
		ChangesetID: "cs_root",
		PatchsetID:  "ps_root_1",
		Conflicts:   []WorkspaceConflict{{Path: "/acme/payment/a.go", ConflictClass: "restack"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Active-path submit (gs submit).
	if err := r.runStackSubmit(context.Background(), commandOptions{}, "", false, "", false, 0); !isUserErrorCode(err, "unresolved_conflicts") {
		t.Fatalf("active-path runStackSubmit = %v, want unresolved_conflicts", err)
	}
	// Whole-stack submit (gs submit --stack).
	if err := r.runStackSubmit(context.Background(), commandOptions{}, "", true, "", false, 0); !isUserErrorCode(err, "unresolved_conflicts") {
		t.Fatalf("--stack runStackSubmit = %v, want unresolved_conflicts", err)
	}
	// Subtree submit (gs submit --subtree cs_root).
	if err := r.runStackSubmit(context.Background(), commandOptions{}, "", false, "cs_root", false, 0); !isUserErrorCode(err, "unresolved_conflicts") {
		t.Fatalf("--subtree runStackSubmit = %v, want unresolved_conflicts", err)
	}
	if submitSrv.submitReq != nil {
		t.Fatal("SubmitStack RPC should not have been called when unresolved conflicts exist")
	}
}

// A4: Dirty check enforced in switch/move/detach even when CurrentChangesetID == "",
// and conflict cleanup on switch/abandon/restore.
func TestDirtyCheckWhenNoCurrentChangesetAndConflictClearing(t *testing.T) {
	moveSrv := newFakeStackMoveServer()
	moveAddr := startFakeStackMoveServer(t, moveSrv)

	r, wsDir, _, _ := setupTestCLIWorkspace(t, moveAddr, WorkspaceState{
		ActiveStackID:      "stk_1",
		CurrentChangesetID: "", // e.g., after gs cs abandon
		CurrentPatchsetID:  "",
		BaseCommitID:       "cmt_base",
	}, nil)

	// Create uncommitted local edit.
	dirtyFile := filepath.Join(wsDir, "acme", "payment", "uncommitted.txt")
	if err := os.MkdirAll(filepath.Dir(dirtyFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dirtyFile, []byte("precious local work"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.runStackSwitch(context.Background(), commandOptions{}, "cs_root"); !isUserErrorCode(err, "workspace_dirty") {
		t.Fatalf("runStackSwitch with empty CurrentChangesetID = %v, want workspace_dirty", err)
	}
	if err := r.runStackMove(context.Background(), commandOptions{}, "cs_moved", "cs_parent", 1); !isUserErrorCode(err, "workspace_dirty") {
		t.Fatalf("runStackMove with empty CurrentChangesetID = %v, want workspace_dirty", err)
	}
	// Verify uncommitted file was NOT destroyed.
	if data, err := os.ReadFile(dirtyFile); err != nil || string(data) != "precious local work" {
		t.Fatalf("uncommitted file lost: %q, %v", data, err)
	}

	// Detach also rejects dirty working tree when CurrentChangesetID == "".
	detachSrv := newFakeStackDetachServer()
	detachAddr := startFakeStackDetachServer(t, detachSrv)
	rDetach, wsDetach, _, _ := setupTestCLIWorkspace(t, detachAddr, WorkspaceState{
		ActiveStackID:      "stk_source",
		CurrentChangesetID: "",
		BaseCommitID:       "cmt_base",
	}, nil)
	dirtyDetach := filepath.Join(wsDetach, "acme", "payment", "uncommitted.txt")
	if err := os.MkdirAll(filepath.Dir(dirtyDetach), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dirtyDetach, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rDetach.runStackDetach(context.Background(), commandOptions{}, "cs_child", ""); !isUserErrorCode(err, "workspace_dirty") {
		t.Fatalf("runStackDetach with empty CurrentChangesetID = %v, want workspace_dirty", err)
	}

	// Clean working tree -> runStackSwitch clears conflicts.json.
	if err := os.Remove(dirtyFile); err != nil {
		t.Fatal(err)
	}
	if err := r.writeWorkspaceConflictState(WorkspaceConflictState{
		ChangesetID: "cs_moved",
		Conflicts:   []WorkspaceConflict{{Path: "/acme/payment/a.go"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.runStackSwitch(context.Background(), commandOptions{}, "cs_root"); err != nil {
		t.Fatalf("runStackSwitch clean failed: %v", err)
	}
	if _, has, err := r.readWorkspaceConflictState(); err != nil || has {
		t.Fatalf("conflicts.json not cleared on runStackSwitch: has=%v err=%v", has, err)
	}

	// runChangesetAbandon clears conflicts.json when abandoning the conflicted changeset.
	cs := fakeStackChangeset("cs_root", "ps_root_1")
	svc := &fakeUpdateService{cs: cs}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gsrv, svc)
	t.Cleanup(gsrv.Stop)
	go func() { _ = gsrv.Serve(lis) }()

	rAbandon, _, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{
		ActiveStackID:      "stk_1",
		CurrentChangesetID: "cs_root",
		CurrentPatchsetID:  "ps_root_1",
		BaseCommitID:       "cmt_base",
	}, nil)
	if err := rAbandon.writeWorkspaceConflictState(WorkspaceConflictState{
		ChangesetID: "cs_root",
		Conflicts:   []WorkspaceConflict{{Path: "/acme/payment/a.go"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := rAbandon.runChangesetAbandon(context.Background(), commandOptions{}, "cs_root", "nope"); err != nil {
		t.Fatalf("runChangesetAbandon failed: %v", err)
	}
	if _, has, err := rAbandon.readWorkspaceConflictState(); err != nil || has {
		t.Fatalf("conflicts.json not cleared on runChangesetAbandon: has=%v err=%v", has, err)
	}
}

type fakeRestackFailureServer struct {
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedBlobServiceServer

	failGetStack bool
	conflicts    []*corev1.PatchsetConflict
	stack        *corev1.ChangesetStack
}

func (f *fakeRestackFailureServer) Restack(ctx context.Context, req *corev1.RestackRequest) (*corev1.RestackResponse, error) {
	cs := &corev1.Changeset{
		Id:                "cs_child",
		StackId:           req.StackId,
		CurrentPatchsetId: "ps_child_2",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_child_2",
			ChangesetId:  "cs_child",
			Number:       2,
			BaseCommitId: "cmt_base",
			Conflicts:    f.conflicts,
		}},
	}
	return &corev1.RestackResponse{StackId: req.StackId, Status: "ok", Entries: []*corev1.Changeset{cs}}, nil
}

func (f *fakeRestackFailureServer) GetStack(ctx context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	if f.failGetStack {
		return nil, status.Error(codes.Unavailable, "stack service unavailable")
	}
	return f.stack, nil
}

func (f *fakeRestackFailureServer) ReparentStackEntry(ctx context.Context, req *corev1.ReparentStackEntryRequest) (*corev1.ChangesetStack, error) {
	return f.stack, nil
}

func (f *fakeRestackFailureServer) DetachStackEntry(ctx context.Context, req *corev1.DetachStackEntryRequest) (*corev1.DetachStackEntryResponse, error) {
	return &corev1.DetachStackEntryResponse{DetachedStack: f.stack}, nil
}

func (f *fakeRestackFailureServer) GetChangeset(ctx context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return fakeStackChangeset(req.ChangesetId, "ps_1"), nil
}

func (f *fakeRestackFailureServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	return status.Error(codes.NotFound, "not found")
}

// A4: runStackRestack persists conflicts only after GetStack+materialization succeed,
// clears conflicts when clean, and runStackMove/Detach record restack conflicts.
func TestRestackMoveDetachConflictRecordingAndOrdering(t *testing.T) {
	rootCS := fakeStackChangeset("cs_root", "ps_root_1")
	childCS := fakeStackChangeset("cs_child", "ps_child_2")
	stack := &corev1.ChangesetStack{
		Id:           "stk_1",
		BaseCommitId: "cmt_base",
		RootEntryId:  "cs_root",
		Entries: []*corev1.ChangesetStackEntry{
			{StackId: "stk_1", ChangesetId: "cs_root", Changeset: rootCS},
			{StackId: "stk_1", ChangesetId: "cs_child", ParentChangesetId: "cs_root", Changeset: childCS},
		},
	}
	svc := &fakeRestackFailureServer{
		failGetStack: true,
		conflicts:    []*corev1.PatchsetConflict{{Path: "/acme/payment/c.go", ConflictClass: "restack"}},
		stack:        stack,
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	corev1.RegisterChangesetStackServiceServer(gsrv, svc)
	corev1.RegisterChangesetServiceServer(gsrv, svc)
	corev1.RegisterBlobServiceServer(gsrv, svc)
	t.Cleanup(gsrv.Stop)
	go func() { _ = gsrv.Serve(lis) }()

	r, wsDir, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{
		ActiveStackID:      "stk_1",
		CurrentChangesetID: "cs_root",
		CurrentPatchsetID:  "ps_root_1",
		BaseCommitID:       "cmt_base",
	}, nil)

	// 1. If GetStack fails during runStackRestack, conflicts.json must NOT be written.
	if err := r.runStackRestack(context.Background(), commandOptions{}, "", false, false); err == nil {
		t.Fatal("expected runStackRestack to fail when GetStack fails")
	}
	if _, has, err := r.readWorkspaceConflictState(); err != nil || has {
		t.Fatalf("conflicts.json was written despite GetStack failure: has=%v err=%v", has, err)
	}

	// 2. When restack succeeds with no conflicts, stale conflicts.json must be cleared.
	if err := r.writeWorkspaceConflictState(WorkspaceConflictState{
		ChangesetID: "cs_child",
		Conflicts:   []WorkspaceConflict{{Path: "/acme/payment/c.go"}},
	}); err != nil {
		t.Fatal(err)
	}
	svc.failGetStack = false
	svc.conflicts = nil
	if err := r.runStackRestack(context.Background(), commandOptions{}, "", false, false); err != nil {
		t.Fatalf("clean runStackRestack failed: %v", err)
	}
	if _, has, err := r.readWorkspaceConflictState(); err != nil || has {
		t.Fatalf("stale conflicts.json was not cleared by clean runStackRestack: has=%v err=%v", has, err)
	}

	// 3. runStackMove with restack conflict records conflicts.json and writes markers.
	svc.conflicts = []*corev1.PatchsetConflict{{Path: "/acme/payment/c.go", ConflictClass: "restack"}}
	if err := r.runStackMove(context.Background(), commandOptions{}, "cs_child", "root", 1); err != nil {
		t.Fatalf("runStackMove with conflict failed: %v", err)
	}
	cState, has, err := r.readWorkspaceConflictState()
	if err != nil || !has || cState.ChangesetID != "cs_child" {
		t.Fatalf("runStackMove did not record conflict: has=%v state=%+v err=%v", has, cState, err)
	}
	data, err := os.ReadFile(filepath.Join(wsDir, "acme", "payment", "c.go"))
	if err != nil || !hasWorkspaceConflictMarkers(data) {
		t.Fatalf("runStackMove did not materialize conflict markers: data=%q err=%v", data, err)
	}
}

// A4: runRestore --all clears .gs/conflicts.json.
func TestRunRestoreAllClearsConflicts(t *testing.T) {
	home := shortTempDir(t, "gshome-")
	wsDir := t.TempDir()
	id := "0123456789abcdef"

	var stdout, stderr bytes.Buffer
	r := Runner{Home: home, Dir: wsDir, Stdout: &stdout, Stderr: &stderr}
	if err := os.MkdirAll(filepath.Join(wsDir, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(wsDir, ".gs", "slice.json"), WorkspaceConfig{Account: "acme", Slice: "app"}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(wsDir, ".gs", "lazy.json"), lazyMarker{ID: id}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.writeWorkspaceConflictState(WorkspaceConflictState{
		ChangesetID: "cs_1",
		Conflicts:   []WorkspaceConflict{{Path: "/acme/app/a.go"}},
	}); err != nil {
		t.Fatal(err)
	}

	listener, cleanup := r.listenMountControl(id)
	if listener == nil {
		t.Fatal("listenMountControl returned nil")
	}
	defer cleanup()
	go mountd.ServeMountControl(listener, func(req mountControlRequest) mountControlReply {
		return mountControlReply{PID: os.Getpid(), Changed: 1}
	})

	if err := r.runRestore(context.Background(), commandOptions{}, nil, true); err != nil {
		t.Fatalf("runRestore --all failed: %v", err)
	}
	if _, has, err := r.readWorkspaceConflictState(); err != nil || has {
		t.Fatalf("conflicts.json not cleared after gs restore --all: has=%v err=%v", has, err)
	}
}

// A6: runMount / mountRecordFor refuses relocating a live mount, preserves mount.json on failure,
// and never force-unmounts an unrelated mount at dir.
func TestRunMountRefusesRelocatingLiveMountAndUnrelatedMount(t *testing.T) {
	home := t.TempDir()
	r := Runner{Home: home, Dir: home, Stdout: io.Discard, Stderr: io.Discard}
	id := "0123456789abcdef"
	oldDir := filepath.Join(t.TempDir(), "old-mnt")
	newDir := filepath.Join(t.TempDir(), "new-mnt")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	origRec := mountRecord{
		ID:         id,
		Account:    "acme",
		Slice:      "app",
		MountPath:  oldDir,
		BaseCommit: "cmt_1",
	}
	if err := r.writeMountRecord(origRec); err != nil {
		t.Fatal(err)
	}

	origIsMounted := mountcmd.IsMounted
	origForceUnmount := mountcmd.ForceUnmount
	t.Cleanup(func() {
		mountcmd.IsMounted = origIsMounted
		mountcmd.ForceUnmount = origForceUnmount
	})

	var forceUnmountCalls []string
	mountcmd.ForceUnmount = func(dir string) error {
		forceUnmountCalls = append(forceUnmountCalls, dir)
		return nil
	}

	// 1. Live mount at oldDir: --workspace <id> newDir must refuse and leave mount.json untouched!
	mountcmd.IsMounted = func(dir string) bool { return dir == oldDir }
	err := r.runMount(context.Background(), commandOptions{}, "", newDir, id, false, false, nil, nil, "")
	if !isUserErrorCode(err, "already_mounted") {
		t.Fatalf("relocating live mount err = %v, want already_mounted", err)
	}
	gotRec, err := r.readMountRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if gotRec.MountPath != oldDir {
		t.Fatalf("mount.json mutated on refused relocate: got %q, want %q", gotRec.MountPath, oldDir)
	}

	// 2. Unrelated mount at newDir (oldDir not mounted): must refuse with already_mounted,
	// NOT call forceUnmount(newDir), and leave mount.json untouched!
	mountcmd.IsMounted = func(dir string) bool { return dir == newDir }
	err = r.runMount(context.Background(), commandOptions{}, "", newDir, id, false, false, nil, nil, "")
	if !isUserErrorCode(err, "already_mounted") {
		t.Fatalf("mounting over unrelated mount err = %v, want already_mounted", err)
	}
	if len(forceUnmountCalls) != 0 {
		t.Fatalf("forceUnmount called on unrelated mount: %v", forceUnmountCalls)
	}
	gotRec, err = r.readMountRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if gotRec.MountPath != oldDir {
		t.Fatalf("mount.json mutated when newDir had unrelated mount: got %q, want %q", gotRec.MountPath, oldDir)
	}
}

// A7: cachePins pins active entryRef hashes from lazy workspace local/index so prune cannot evict them.
func TestCachePinsProtectsActiveEntryRefsInLocalIndex(t *testing.T) {
	home := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", cacheDir)

	r := Runner{Home: home, Dir: home, Stdout: io.Discard, Stderr: io.Discard}
	cache, err := clientcache.New(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	pinnedObj, err := cache.PutBytes([]byte("rewound-file-content-must-stay-pinned"))
	if err != nil {
		t.Fatal(err)
	}
	evictObj, err := cache.PutBytes([]byte("unpinned-old-object-can-be-pruned"))
	if err != nil {
		t.Fatal(err)
	}
	// Age both cache objects past cacheMinAge so only pins keep pinnedObj alive.
	oldTime := time.Now().Add(-24 * time.Hour)
	for _, h := range []string{pinnedObj.ContentHash, evictObj.ContentHash} {
		p, err := cache.Path(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	id := "0123456789abcdef"
	localDir := filepath.Join(r.mountStateDir(id), "local")
	base, err := lazyfs.NewManifest("commit-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := lazyfs.Open(localDir, base, mountd.CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	diff := map[string]*lazyfs.BaseEntry{
		"/rewound.txt": {Path: "/rewound.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: pinnedObj.Size, ContentHash: pinnedObj.ContentHash},
	}
	if _, err := fs.Switch(base, diff, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}

	pins := cachecmd.CachePins(r.asApp(), r.cacheDeps())
	if !pins[pinnedObj.ContentHash] {
		t.Fatalf("cachePins missing active entryRef hash %s (pins=%v)", pinnedObj.ContentHash, pins)
	}
	if pins[evictObj.ContentHash] {
		t.Fatalf("cachePins unexpectedly pinned %s", evictObj.ContentHash)
	}
	// Prune down to 1 byte: pinnedObj must survive, evictObj must be removed.
	if _, _, err := cachecmd.PruneObjectCache(r.asApp(), r.cacheDeps(), 1, false); err != nil {
		t.Fatalf("pruneObjectCache: %v", err)
	}
	if !cache.Exists(pinnedObj.ContentHash) {
		t.Fatal("active entryRef hash was evicted by cache prune")
	}
	if cache.Exists(evictObj.ContentHash) {
		t.Fatal("unpinned old object should have been pruned")
	}
}

// A8: writeCachedDependencyTree uses unique atomic temp files under concurrent writes.
func TestWriteCachedDependencyTreeConcurrentAtomic(t *testing.T) {
	r, wsDir, _, _ := setupTestCLIWorkspace(t, "", WorkspaceState{BaseCommitID: "cmt_base"}, nil)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.writeCachedDependencyTree(&corev1.ChangesetStack{
				Id:           "stk_1",
				BaseCommitId: "cmt_base",
			})
		}()
	}
	wg.Wait()
	got := r.readCachedDependencyTree("stk_1")
	if got == nil || got.Id != "stk_1" {
		t.Fatalf("readCachedDependencyTree = %+v, want stk_1", got)
	}
	entries, err := os.ReadDir(filepath.Join(wsDir, ".gs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file in .gs: %q", e.Name())
		}
	}
}

// A5: Verify commitWorkspaceBase overwrites existing lazy .gs metadata (unlike writeLazyWorkspaceState)
// when runFork switches to an older checkpoint base.
func TestCommitWorkspaceBaseOverwritesExistingLazyMetadata(t *testing.T) {
	home := t.TempDir()
	wsDir := t.TempDir()
	id := "0123456789abcdef"
	r := Runner{Home: home, Dir: wsDir, Stdout: io.Discard, Stderr: io.Discard}

	newBase, err := lazyfs.NewManifest("commit-new", []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 3, ContentHash: "sha256:new"},
	})
	if err != nil {
		t.Fatal(err)
	}
	oldBase, err := lazyfs.NewManifest("commit-old", []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 3, ContentHash: "sha256:old"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate mount initializing .gs under wsDir.
	rec := mountRecord{ID: id, Account: "acme", Slice: "app", MountPath: wsDir, BaseCommit: "commit-new"}
	if err := r.writeLazyWorkspaceState(rec, newBase); err != nil {
		t.Fatal(err)
	}
	// Symlink wsDir/.gs -> mountGsDir(id) just like FUSE loopback exposes /.gs.
	if err := os.Symlink(r.mountGsDir(id), filepath.Join(wsDir, ".gs")); err != nil {
		t.Fatal(err)
	}
	ws, err := r.readWorkspaceConfig()
	if err != nil {
		t.Fatal(err)
	}
	// Now commit the older base (as runFork does after switchLazyWorkspace).
	if err := r.commitWorkspaceBase(ws, WorkspaceState{BaseCommitID: oldBase.CommitID()}, manifestSnapshot(oldBase)); err != nil {
		t.Fatalf("commitWorkspaceBase: %v", err)
	}
	gotWS, err := r.readWorkspaceConfig()
	if err != nil {
		t.Fatal(err)
	}
	gotState, err := r.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	gotSnap, err := r.readBaseSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if gotWS.BaseCommitID != "commit-old" || gotState.BaseCommitID != "commit-old" || gotSnap.CommitID != "commit-old" {
		t.Fatalf("lazy .gs metadata not updated to older base: ws=%q state=%q snap=%q", gotWS.BaseCommitID, gotState.BaseCommitID, gotSnap.CommitID)
	}
	if gotSnap.Files["/a.txt"].ContentHash != "sha256:old" {
		t.Fatalf("base_snapshot.json content hash = %q, want sha256:old", gotSnap.Files["/a.txt"].ContentHash)
	}
}
