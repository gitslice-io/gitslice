package cli

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/internal/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeEagerSubmitServer struct {
	corev1.UnimplementedChangesetServiceServer

	cs          *corev1.Changeset
	newCommitID string
}

func (f *fakeEagerSubmitServer) GetChangeset(_ context.Context, _ *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return f.cs, nil
}

func (f *fakeEagerSubmitServer) SubmitChangeset(_ context.Context, req *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error) {
	f.cs.Status = "submitted"
	return &corev1.SubmitChangesetResponse{
		Status:         "submitted",
		CommitId:       f.newCommitID,
		TargetRef:      "refs/global/main",
		NewRefCommitId: f.newCommitID,
	}, nil
}

// Item 1: Eager gs cs submit builds BaseSnapshot from prior BaseSnapshot + submitted FileEdits,
// leaving unsubmitted local edits visible in gs status.
func TestEagerChangesetSubmitPreservesUnsubmittedLocalEditsInStatus(t *testing.T) {
	baseKeep := []byte("package payment\nconst Keep = 0\n")
	subKeep := []byte("package payment\nconst Keep = 1\n")
	baseRemoved := []byte("package payment\nconst Old = 1\n")
	subAdded := []byte("package payment\nconst Added = 1\n")
	dirtyAdded := []byte("package payment\nconst Added = 2\n")
	unsubmitted := []byte("package payment\nconst LocalOnly = true\n")

	baseKeepHash := objectid.RawContentHash(baseKeep)
	subKeepHash := objectid.RawContentHash(subKeep)
	baseRemovedHash := objectid.RawContentHash(baseRemoved)
	subAddedHash := objectid.RawContentHash(subAdded)

	cs := &corev1.Changeset{
		Id:                    "cs_eager_1",
		Status:                "draft",
		BaseCommitId:          "cmt_base",
		CurrentPatchsetId:     "ps_1",
		CurrentPatchsetNumber: 1,
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_1",
			ChangesetId:  "cs_eager_1",
			Number:       1,
			BaseCommitId: "cmt_base",
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/acme/payment/keep.go", ContentHash: subKeepHash, Mode: 0o100644},
				{Op: "upsert", Path: "/acme/payment/added.go", ContentHash: subAddedHash, Mode: 0o100644},
				{Op: "delete", Path: "/acme/payment/removed.go"},
			},
		}},
	}
	srv := &fakeEagerSubmitServer{cs: cs, newCommitID: "cmt_landed"}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gsrv, srv)
	t.Cleanup(gsrv.Stop)
	go func() { _ = gsrv.Serve(lis) }()

	r, wsDir, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{
		CurrentChangesetID: "cs_eager_1",
		CurrentPatchsetID:  "ps_1",
		BaseCommitID:       "cmt_base",
	}, map[string]BaseSnapshotFile{
		"/acme/payment/keep.go":    {Path: "/acme/payment/keep.go", RelPath: "acme/payment/keep.go", ContentHash: baseKeepHash, Mode: 0o100644},
		"/acme/payment/removed.go": {Path: "/acme/payment/removed.go", RelPath: "acme/payment/removed.go", ContentHash: baseRemovedHash, Mode: 0o100644},
	})

	pkgDir := filepath.Join(wsDir, "acme", "payment")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Working tree has: submitted keep.go, FURTHER modified added.go, deleted removed.go,
	// plus an unsubmitted file local_only.go.
	if err := os.WriteFile(filepath.Join(pkgDir, "keep.go"), subKeep, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "added.go"), dirtyAdded, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "local_only.go"), unsubmitted, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.runChangesetSubmit(context.Background(), commandOptions{Format: "text"}, "", false, 0); err != nil {
		t.Fatalf("runChangesetSubmit failed: %v", err)
	}

	snap, err := r.readBaseSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.CommitID != "cmt_landed" {
		t.Fatalf("BaseSnapshot.CommitID = %q, want cmt_landed", snap.CommitID)
	}
	if got := snap.Files["/acme/payment/keep.go"].ContentHash; got != subKeepHash {
		t.Fatalf("keep.go base hash = %q, want %q", got, subKeepHash)
	}
	if got := snap.Files["/acme/payment/added.go"].ContentHash; got != subAddedHash {
		t.Fatalf("added.go base hash = %q, want submitted hash %q (must not capture dirty edit)", got, subAddedHash)
	}
	if _, exists := snap.Files["/acme/payment/removed.go"]; exists {
		t.Fatal("removed.go should be deleted from post-submit BaseSnapshot")
	}
	if _, exists := snap.Files["/acme/payment/local_only.go"]; exists {
		t.Fatal("unsubmitted local_only.go must NOT be captured into post-submit BaseSnapshot")
	}

	ws, err := r.readWorkspaceConfig()
	if err != nil {
		t.Fatal(err)
	}
	current, err := r.scanWorkspaceFiles(ws, snap.Files)
	if err != nil {
		t.Fatal(err)
	}
	dirty := changedPathsFromSnapshot(snap, current)
	wantDirty := []string{"/acme/payment/added.go", "/acme/payment/local_only.go"}
	if strings.Join(dirty, ",") != strings.Join(wantDirty, ",") {
		t.Fatalf("dirty paths after submit = %v, want %v", dirty, wantDirty)
	}
}

type fakeAtomicitySyncServer struct {
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedBlobServiceServer

	newCommit      string
	remoteContents map[string][]byte
	stack          *corev1.ChangesetStack
	failUpdate     bool
	failRestack    bool
}

func (f *fakeAtomicitySyncServer) GetRef(_ context.Context, req *corev1.GetRefRequest) (*corev1.Ref, error) {
	return &corev1.Ref{Name: req.RefName, CommitId: f.newCommit}, nil
}

func (f *fakeAtomicitySyncServer) ResolvePath(_ context.Context, req *corev1.ResolvePathRequest) (*corev1.ResolvePathResponse, error) {
	if req.Path == "/acme/payment" {
		return &corev1.ResolvePathResponse{
			Entry: &corev1.TreeEntry{Path: "/acme/payment", Name: "payment", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY},
		}, nil
	}
	data, ok := f.remoteContents[req.Path]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return &corev1.ResolvePathResponse{
		Entry: &corev1.TreeEntry{
			Path:        req.Path,
			Name:        filepath.Base(req.Path),
			Kind:        corev1.EntryKind_ENTRY_KIND_FILE,
			Mode:        0o100644,
			Size:        int64(len(data)),
			ContentHash: objectid.RawContentHash(data),
		},
	}, nil
}

func (f *fakeAtomicitySyncServer) ListDirectory(_ context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
	if req.Path != "/acme/payment" {
		return &corev1.ListDirectoryResponse{}, nil
	}
	entries := make([]*corev1.TreeEntry, 0, len(f.remoteContents))
	for p, data := range f.remoteContents {
		entries = append(entries, &corev1.TreeEntry{
			Path:        p,
			Name:        filepath.Base(p),
			Kind:        corev1.EntryKind_ENTRY_KIND_FILE,
			Mode:        0o100644,
			Size:        int64(len(data)),
			ContentHash: objectid.RawContentHash(data),
		})
	}
	return &corev1.ListDirectoryResponse{Entries: entries}, nil
}

func (f *fakeAtomicitySyncServer) ReadFile(_ context.Context, req *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error) {
	data, ok := f.remoteContents[req.Path]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return &corev1.ReadFileResponse{Data: data, ContentHash: objectid.RawContentHash(data)}, nil
}

func (f *fakeAtomicitySyncServer) ReadFiles(_ context.Context, req *corev1.ReadFilesRequest) (*corev1.ReadFilesResponse, error) {
	files := make([]*corev1.ReadFilesEntry, 0, len(req.Paths))
	for _, p := range req.Paths {
		data, ok := f.remoteContents[p]
		if !ok {
			continue
		}
		files = append(files, &corev1.ReadFilesEntry{Path: p, Data: data, ContentHash: objectid.RawContentHash(data)})
	}
	return &corev1.ReadFilesResponse{Files: files}, nil
}

func (f *fakeAtomicitySyncServer) GetBlobStatus(_ context.Context, _ *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	return &corev1.GetBlobStatusResponse{}, nil
}

func (f *fakeAtomicitySyncServer) UploadBlob(_ context.Context, req *corev1.UploadBlobRequest) (*corev1.UploadBlobResponse, error) {
	h := req.ContentHash
	if h == "" {
		h = objectid.RawContentHash(req.Data)
	}
	return &corev1.UploadBlobResponse{BlobId: "blob_" + h, ContentHash: h, Size: int64(len(req.Data))}, nil
}

func (f *fakeAtomicitySyncServer) UploadBlobs(_ context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	out := &corev1.UploadBlobsResponse{}
	for _, b := range req.Blobs {
		h := b.ContentHash
		if h == "" {
			h = objectid.RawContentHash(b.Data)
		}
		out.Blobs = append(out.Blobs, &corev1.UploadBlobResponse{BlobId: "blob_" + h, ContentHash: h, Size: int64(len(b.Data))})
	}
	return out, nil
}

func (f *fakeAtomicitySyncServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	return &corev1.Changeset{Id: req.ChangesetId, Status: "draft", CurrentPatchsetId: "ps_1"}, nil
}

func (f *fakeAtomicitySyncServer) UpdateChangeset(_ context.Context, _ *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	if f.failUpdate {
		return nil, status.Error(codes.Internal, "simulated update failure")
	}
	return &corev1.Patchset{Id: "ps_2", Number: 2}, nil
}

func (f *fakeAtomicitySyncServer) GetStack(_ context.Context, _ *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	return f.stack, nil
}

func (f *fakeAtomicitySyncServer) Restack(_ context.Context, _ *corev1.RestackRequest) (*corev1.RestackResponse, error) {
	if f.failRestack {
		return nil, status.Error(codes.Internal, "simulated restack failure")
	}
	return &corev1.RestackResponse{StackId: f.stack.Id, Status: "clean"}, nil
}

// Item 2: Mid-sync UpdateChangeset / Restack failure must leave both disk and .gs/ at oldBase.
func TestWorkspaceSyncLeavesDiskUnchangedWhenSyncRPCFails(t *testing.T) {
	oldKeep := []byte("package payment\nconst Keep = \"old\"\n")
	newKeep := []byte("package payment\nconst Keep = \"new\"\n")
	oldDel := []byte("package payment\nconst Deleted = true\n")
	remoteAdd := []byte("package payment\nconst Added = true\n")
	localEdit := []byte("package payment\nconst Local = true\n")

	t.Run("active standalone changeset UpdateChangeset fails", func(t *testing.T) {
		srv := &fakeAtomicitySyncServer{
			newCommit: "sha256:new_head",
			remoteContents: map[string][]byte{
				"/acme/payment/keep.go":       newKeep,
				"/acme/payment/remote_add.go": remoteAdd,
			},
			failUpdate: true,
		}
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		gsrv := grpc.NewServer()
		corev1.RegisterRepositoryServiceServer(gsrv, srv)
		corev1.RegisterChangesetServiceServer(gsrv, srv)
		corev1.RegisterBlobServiceServer(gsrv, srv)
		t.Cleanup(gsrv.Stop)
		go func() { _ = gsrv.Serve(lis) }()

		r, wsDir, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{
			CurrentChangesetID: "cs_1",
			CurrentPatchsetID:  "ps_1",
			BaseCommitID:       "sha256:old_head",
		}, map[string]BaseSnapshotFile{
			"/acme/payment/keep.go":       {Path: "/acme/payment/keep.go", RelPath: "acme/payment/keep.go", ContentHash: objectid.RawContentHash(oldKeep), Mode: 0o100644},
			"/acme/payment/remote_del.go": {Path: "/acme/payment/remote_del.go", RelPath: "acme/payment/remote_del.go", ContentHash: objectid.RawContentHash(oldDel), Mode: 0o100644},
		})
		pkgDir := filepath.Join(wsDir, "acme", "payment")
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "keep.go"), oldKeep, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "remote_del.go"), oldDel, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "local.go"), localEdit, 0o644); err != nil {
			t.Fatal(err)
		}

		if err := r.runWorkspaceSync(context.Background(), commandOptions{Format: "text"}, defaultWorkspaceSyncMergeStrategy); err == nil {
			t.Fatal("expected runWorkspaceSync to fail when UpdateChangeset fails")
		}
		// Disk must still be at old_head.
		if got, err := os.ReadFile(filepath.Join(pkgDir, "keep.go")); err != nil || string(got) != string(oldKeep) {
			t.Fatalf("keep.go mutated despite UpdateChangeset failure: %q, err=%v", string(got), err)
		}
		if got, err := os.ReadFile(filepath.Join(pkgDir, "remote_del.go")); err != nil || string(got) != string(oldDel) {
			t.Fatalf("remote_del.go removed despite UpdateChangeset failure: %q, err=%v", string(got), err)
		}
		if _, err := os.Stat(filepath.Join(pkgDir, "remote_add.go")); !os.IsNotExist(err) {
			t.Fatalf("remote_add.go created despite UpdateChangeset failure: err=%v", err)
		}
		after, err := r.openWorkspaceMetadataStore()
		if err != nil {
			t.Fatal(err)
		}
		if after.State.BaseCommitID != "sha256:old_head" || after.Snapshot.CommitID != "sha256:old_head" {
			t.Fatalf(".gs/ metadata advanced despite failure: state=%q snap=%q", after.State.BaseCommitID, after.Snapshot.CommitID)
		}
	})

	t.Run("active stack Restack fails", func(t *testing.T) {
		rootCS := fakeStackChangeset("cs_root", "ps_root_1")
		srv := &fakeAtomicitySyncServer{
			newCommit: "sha256:new_head",
			remoteContents: map[string][]byte{
				"/acme/payment/keep.go":       newKeep,
				"/acme/payment/remote_add.go": remoteAdd,
			},
			stack: &corev1.ChangesetStack{
				Id:           "stk_1",
				BaseCommitId: "sha256:old_head",
				Status:       "open",
				RootEntryId:  "cs_root",
				Entries:      []*corev1.ChangesetStackEntry{{StackId: "stk_1", ChangesetId: "cs_root", Changeset: rootCS}},
			},
			failRestack: true,
		}
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		gsrv := grpc.NewServer()
		corev1.RegisterRepositoryServiceServer(gsrv, srv)
		corev1.RegisterChangesetServiceServer(gsrv, srv)
		corev1.RegisterChangesetStackServiceServer(gsrv, srv)
		corev1.RegisterBlobServiceServer(gsrv, srv)
		t.Cleanup(gsrv.Stop)
		go func() { _ = gsrv.Serve(lis) }()

		r, wsDir, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{
			ActiveStackID:      "stk_1",
			CurrentChangesetID: "cs_root",
			CurrentPatchsetID:  "ps_root_1",
			BaseCommitID:       "sha256:old_head",
		}, map[string]BaseSnapshotFile{
			"/acme/payment/keep.go": {Path: "/acme/payment/keep.go", RelPath: "acme/payment/keep.go", ContentHash: objectid.RawContentHash(oldKeep), Mode: 0o100644},
		})
		pkgDir := filepath.Join(wsDir, "acme", "payment")
		if err := os.MkdirAll(pkgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkgDir, "keep.go"), oldKeep, 0o644); err != nil {
			t.Fatal(err)
		}

		if err := r.runWorkspaceSync(context.Background(), commandOptions{Format: "text"}, defaultWorkspaceSyncMergeStrategy); err == nil {
			t.Fatal("expected runWorkspaceSync to fail when Restack fails")
		}
		if got, err := os.ReadFile(filepath.Join(pkgDir, "keep.go")); err != nil || string(got) != string(oldKeep) {
			t.Fatalf("keep.go mutated despite Restack failure: %q, err=%v", string(got), err)
		}
		if _, err := os.Stat(filepath.Join(pkgDir, "remote_add.go")); !os.IsNotExist(err) {
			t.Fatalf("remote_add.go created despite Restack failure: err=%v", err)
		}
		after, err := r.openWorkspaceMetadataStore()
		if err != nil {
			t.Fatal(err)
		}
		if after.State.BaseCommitID != "sha256:old_head" || after.Snapshot.CommitID != "sha256:old_head" {
			t.Fatalf(".gs/ metadata advanced despite Restack failure: state=%q snap=%q", after.State.BaseCommitID, after.Snapshot.CommitID)
		}
	})
}

type fakeCaptureCreateStackServer struct {
	corev1.UnimplementedChangesetServiceServer
	corev1.UnimplementedChangesetStackServiceServer
	corev1.UnimplementedBlobServiceServer

	mu            sync.Mutex
	nextCS        int
	nextPS        int
	nextStack     int
	changesets    map[string]*corev1.Changeset
	stacks        map[string]*corev1.ChangesetStack
	createStackID string
}

func newFakeCaptureCreateStackServer() *fakeCaptureCreateStackServer {
	return &fakeCaptureCreateStackServer{
		changesets: map[string]*corev1.Changeset{},
		stacks:     map[string]*corev1.ChangesetStack{},
	}
}

func (f *fakeCaptureCreateStackServer) CreateStack(_ context.Context, req *corev1.CreateStackRequest) (*corev1.ChangesetStack, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextStack++
	id := fmt.Sprintf("stk_%d", f.nextStack)
	st := &corev1.ChangesetStack{Id: id, BaseCommitId: req.BaseCommitId, Status: "open"}
	f.stacks[id] = st
	return st, nil
}

func (f *fakeCaptureCreateStackServer) AddStackEntry(_ context.Context, req *corev1.AddStackEntryRequest) (*corev1.Changeset, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextCS++
	cs := &corev1.Changeset{
		Id:      fmt.Sprintf("cs_%d", f.nextCS),
		StackId: req.StackId,
		Title:   req.Title,
		Status:  "draft",
	}
	f.changesets[cs.Id] = cs
	if st, ok := f.stacks[req.StackId]; ok {
		st.Entries = append(st.Entries, &corev1.ChangesetStackEntry{
			StackId:           req.StackId,
			ChangesetId:       cs.Id,
			ParentChangesetId: req.ParentChangesetId,
			Changeset:         cs,
		})
	}
	return cs, nil
}

func (f *fakeCaptureCreateStackServer) GetStack(_ context.Context, req *corev1.GetStackRequest) (*corev1.ChangesetStack, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.stacks[req.StackId]
	if !ok {
		return nil, status.Error(codes.NotFound, "stack not found")
	}
	return st, nil
}

func (f *fakeCaptureCreateStackServer) CreateChangeset(_ context.Context, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextCS++
	cs := &corev1.Changeset{
		Id:           fmt.Sprintf("cs_%d", f.nextCS),
		StackId:      f.createStackID,
		Title:        req.Title,
		BaseCommitId: req.BaseCommitId,
		Status:       "draft",
	}
	f.changesets[cs.Id] = cs
	return cs, nil
}

func (f *fakeCaptureCreateStackServer) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cs, ok := f.changesets[req.ChangesetId]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return cs, nil
}

func (f *fakeCaptureCreateStackServer) UpdateChangeset(_ context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextPS++
	ps := &corev1.Patchset{
		Id:           fmt.Sprintf("ps_%d", f.nextPS),
		ChangesetId:  req.ChangesetId,
		Number:       int64(f.nextPS),
		BaseCommitId: req.BaseCommitId,
		FileEdits:    req.FileEdits,
	}
	if cs, ok := f.changesets[req.ChangesetId]; ok {
		cs.CurrentPatchsetId = ps.Id
		cs.CurrentPatchsetNumber = ps.Number
		cs.Patchsets = append(cs.Patchsets, ps)
	}
	return ps, nil
}

func (f *fakeCaptureCreateStackServer) GetBlobStatus(_ context.Context, _ *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
	return &corev1.GetBlobStatusResponse{}, nil
}

func (f *fakeCaptureCreateStackServer) UploadBlob(_ context.Context, req *corev1.UploadBlobRequest) (*corev1.UploadBlobResponse, error) {
	h := req.ContentHash
	if h == "" {
		h = objectid.RawContentHash(req.Data)
	}
	return &corev1.UploadBlobResponse{BlobId: "blob_" + h, ContentHash: h, Size: int64(len(req.Data))}, nil
}

func (f *fakeCaptureCreateStackServer) UploadBlobs(_ context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
	out := &corev1.UploadBlobsResponse{}
	for _, b := range req.Blobs {
		h := b.ContentHash
		if h == "" {
			h = objectid.RawContentHash(b.Data)
		}
		out.Blobs = append(out.Blobs, &corev1.UploadBlobResponse{BlobId: "blob_" + h, ContentHash: h, Size: int64(len(b.Data))})
	}
	return out, nil
}

// Item 3: gs cs capture creates/records ActiveStackID and gs cs create syncs ActiveStackID
// cleanly without breaking gs modify / gs create after submit or legacy rejectPreStackWorkspaceState.
func TestChangesetCaptureAndCreateActiveStackIDCompatibility(t *testing.T) {
	srv := newFakeCaptureCreateStackServer()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	corev1.RegisterChangesetServiceServer(gsrv, srv)
	corev1.RegisterChangesetStackServiceServer(gsrv, srv)
	corev1.RegisterBlobServiceServer(gsrv, srv)
	t.Cleanup(gsrv.Stop)
	go func() { _ = gsrv.Serve(lis) }()

	// 1. gs cs capture creates a stack, persists ActiveStackID, and allows gs modify.
	rCap, wsCap, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{BaseCommitID: "cmt_base"}, nil)
	capFile := filepath.Join(wsCap, "acme", "payment", "cap.go")
	if err := os.MkdirAll(filepath.Dir(capFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(capFile, []byte("package payment\nconst Cap = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	capRes, err := rCap.captureChangeset(context.Background(), commandOptions{Format: "text"}, "agent cap", true)
	if err != nil {
		t.Fatalf("captureChangeset failed: %v", err)
	}
	if capRes.Outcome != captureCaptured {
		t.Fatalf("capture outcome = %q, want captured", capRes.Outcome)
	}
	st, err := rCap.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveStackID == "" || st.CurrentChangesetID == "" {
		t.Fatalf("captureChangeset state = %+v, want non-empty ActiveStackID and CurrentChangesetID", st)
	}
	if err := os.WriteFile(capFile, []byte("package payment\nconst Cap = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rCap.runStackModify(context.Background(), commandOptions{Format: "text"}, "", true, false); err != nil {
		t.Fatalf("gs modify after gs cs capture failed: %v", err)
	}

	// 2. gs cs create clears any stale ActiveStackID, allows gs modify, and after submit allows gs create.
	rCreate, wsCreate, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{
		ActiveStackID: "stk_stale",
		BaseCommitID:  "cmt_base",
	}, nil)
	createFile := filepath.Join(wsCreate, "acme", "payment", "standalone.go")
	if err := os.MkdirAll(filepath.Dir(createFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(createFile, []byte("package payment\nconst S = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rCreate.runChangesetCreate(context.Background(), commandOptions{Format: "text"}, "standalone", emptyChangesetOptions{}, reviewOptions{yes: true}); err != nil {
		t.Fatalf("runChangesetCreate failed: %v", err)
	}
	st, err = rCreate.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveStackID != "" {
		t.Fatalf("runChangesetCreate left stale ActiveStackID = %q, want empty", st.ActiveStackID)
	}
	if err := os.WriteFile(createFile, []byte("package payment\nconst S = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rCreate.runStackModify(context.Background(), commandOptions{Format: "text"}, "", true, false); err != nil {
		t.Fatalf("gs modify after gs cs create failed: %v", err)
	}
	// Mark standalone changeset submitted on server; gs create must now start a fresh stack.
	srv.mu.Lock()
	srv.changesets[st.CurrentChangesetID].Status = "submitted"
	srv.mu.Unlock()
	if err := rCreate.runStackCreate(context.Background(), commandOptions{Format: "text"}, "follow-up", "", "", false, false, true, createSubmitOptions{}, emptyChangesetOptions{}, reviewOptions{yes: true}); err != nil {
		t.Fatalf("gs create after submitted gs cs create failed: %v", err)
	}
	st, err = rCreate.readWorkspaceState()
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveStackID == "" {
		t.Fatalf("expected new ActiveStackID after gs create, got %+v", st)
	}
}

// Item 4: gs sync after a stacked changeset landed and was subsequently reverted on main
// removes files added by the landed changeset and restores modified/deleted files cleanly.
func TestWorkspaceSyncReconcilesLandedAndRevertedStackFiles(t *testing.T) {
	keepV0 := []byte("package payment\nconst Keep = 0\n")
	keepV1 := []byte("package payment\nconst Keep = 1\n")
	deletedV0 := []byte("package payment\nconst Deleted = 0\n")
	addedV1 := []byte("package payment\nconst Added = 1\n")
	laterV1 := []byte("package payment\nconst Later = 1\n")

	landedCS := &corev1.Changeset{
		Id:                    "cs_landed",
		StackId:               "stk_closed",
		Status:                "submitted",
		BaseCommitId:          "cmt_0",
		CurrentPatchsetId:     "ps_landed",
		CurrentPatchsetNumber: 1,
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_landed",
			ChangesetId:  "cs_landed",
			Number:       1,
			BaseCommitId: "cmt_0",
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/acme/payment/keep.go", ContentHash: objectid.RawContentHash(keepV1), Mode: 0o100644},
				{Op: "upsert", Path: "/acme/payment/added.go", ContentHash: objectid.RawContentHash(addedV1), Mode: 0o100644},
				{Op: "delete", Path: "/acme/payment/deleted.go"},
			},
		}},
	}
	srv := &fakeAtomicitySyncServer{
		// Main reverted cs_landed (back to keepV0 + deletedV0, no added.go) and added later.go.
		newCommit: "cmt_reverted",
		remoteContents: map[string][]byte{
			"/acme/payment/keep.go":    keepV0,
			"/acme/payment/deleted.go": deletedV0,
			"/acme/payment/later.go":   laterV1,
		},
		stack: &corev1.ChangesetStack{
			Id:           "stk_closed",
			BaseCommitId: "cmt_landed",
			Status:       "closed",
			RootEntryId:  "cs_landed",
			Entries: []*corev1.ChangesetStackEntry{{
				StackId:     "stk_closed",
				ChangesetId: "cs_landed",
				Changeset:   landedCS,
			}},
		},
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(gsrv, srv)
	corev1.RegisterChangesetServiceServer(gsrv, srv)
	corev1.RegisterChangesetStackServiceServer(gsrv, srv)
	corev1.RegisterBlobServiceServer(gsrv, srv)
	t.Cleanup(gsrv.Stop)
	go func() { _ = gsrv.Serve(lis) }()

	r, wsDir, _, _ := setupTestCLIWorkspace(t, lis.Addr().String(), WorkspaceState{
		ActiveStackID:      "stk_closed",
		CurrentChangesetID: "cs_landed",
		CurrentPatchsetID:  "ps_landed",
		BaseCommitID:       "cmt_0",
	}, map[string]BaseSnapshotFile{
		"/acme/payment/keep.go":    {Path: "/acme/payment/keep.go", RelPath: "acme/payment/keep.go", ContentHash: objectid.RawContentHash(keepV0), Mode: 0o100644},
		"/acme/payment/deleted.go": {Path: "/acme/payment/deleted.go", RelPath: "acme/payment/deleted.go", ContentHash: objectid.RawContentHash(deletedV0), Mode: 0o100644},
	})
	pkgDir := filepath.Join(wsDir, "acme", "payment")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Working tree reflects landedCS applied on top of cmt_0.
	if err := os.WriteFile(filepath.Join(pkgDir, "keep.go"), keepV1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "added.go"), addedV1, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.runWorkspaceSync(context.Background(), commandOptions{Format: "text"}, defaultWorkspaceSyncMergeStrategy); err != nil {
		t.Fatalf("runWorkspaceSync after landed+reverted stack failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(pkgDir, "added.go")); !os.IsNotExist(err) {
		t.Fatalf("reverted file added.go still exists on disk: err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(pkgDir, "keep.go")); err != nil || string(got) != string(keepV0) {
		t.Fatalf("keep.go = %q (err=%v), want reverted %q", string(got), err, string(keepV0))
	}
	if got, err := os.ReadFile(filepath.Join(pkgDir, "deleted.go")); err != nil || string(got) != string(deletedV0) {
		t.Fatalf("deleted.go = %q (err=%v), want restored %q", string(got), err, string(deletedV0))
	}
	if got, err := os.ReadFile(filepath.Join(pkgDir, "later.go")); err != nil || string(got) != string(laterV1) {
		t.Fatalf("later.go = %q (err=%v), want %q", string(got), err, string(laterV1))
	}

	after, err := r.openWorkspaceMetadataStore()
	if err != nil {
		t.Fatal(err)
	}
	if after.State.ActiveStackID != "" || after.State.CurrentChangesetID != "" || after.State.BaseCommitID != "cmt_reverted" {
		t.Fatalf("unexpected state after landed+reverted sync: %+v", after.State)
	}
	current, err := r.scanWorkspaceFiles(after.Config, after.Snapshot.Files)
	if err != nil {
		t.Fatal(err)
	}
	if dirty := changedPathsFromSnapshot(after.Snapshot, current); len(dirty) != 0 {
		t.Fatalf("expected clean workspace after landed+reverted sync, got dirty paths: %v", dirty)
	}
}

// Item 6a: Checkpoint allocation uses O_CREATE|O_EXCL retry loop so concurrent writes never clobber.
func TestWriteExclusiveCheckpointFileConcurrentAllocations(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "checkpoints")
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	numbers := make(chan int, n)
	for i := 0; i < n; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			cp := checkpointRecord{
				CreatedAt:  "2026-11-29T00:00:00Z",
				Message:    fmt.Sprintf("cp-%d", i),
				BaseCommit: "cmt_1",
			}
			if err := writeExclusiveCheckpointFile(dir, 1, &cp); err != nil {
				errs <- err
				return
			}
			numbers <- cp.Number
		}()
	}
	wg.Wait()
	close(errs)
	close(numbers)
	for err := range errs {
		t.Fatalf("concurrent writeExclusiveCheckpointFile failed: %v", err)
	}
	seen := map[int]bool{}
	for num := range numbers {
		if seen[num] {
			t.Fatalf("duplicate checkpoint number allocated: %d", num)
		}
		seen[num] = true
	}
	if len(seen) != n {
		t.Fatalf("allocated %d unique numbers, want %d", len(seen), n)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != n {
		t.Fatalf("found %d checkpoint files, want %d", len(entries), n)
	}
}

type fakeFailingHydrateInitServer struct {
	corev1.UnimplementedSliceServiceServer
	corev1.UnimplementedRepositoryServiceServer
	corev1.UnimplementedBlobServiceServer
}

func (f *fakeFailingHydrateInitServer) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	return &corev1.Slice{
		Id:             "slice_1",
		Ref:            req.Ref,
		DefinitionHash: "sha256:def",
		Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
	}, nil
}

func (f *fakeFailingHydrateInitServer) Checkout(req *corev1.CheckoutRequest, stream corev1.RepositoryService_CheckoutServer) error {
	if err := stream.Send(&corev1.CheckoutResponse{
		Part: &corev1.CheckoutResponse_Header{
			Header: &corev1.CheckoutHeader{
				Slice: &corev1.Slice{
					Id:             "slice_1",
					Ref:            req.Slice,
					DefinitionHash: "sha256:def",
					Definition:     &corev1.SliceDefinition{IncludedPaths: []string{"/acme/app"}},
				},
				CommitId: "cmt_init_1",
			},
		},
	}); err != nil {
		return err
	}
	return stream.Send(&corev1.CheckoutResponse{
		Part: &corev1.CheckoutResponse_Entries{
			Entries: &corev1.CheckoutEntries{
				Entries: []*corev1.TreeEntry{{
					Path:        "/acme/app/missing.go",
					Name:        "missing.go",
					Kind:        corev1.EntryKind_ENTRY_KIND_FILE,
					Mode:        0o100644,
					Size:        12,
					ContentHash: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				}},
			},
		},
	})
}

func (f *fakeFailingHydrateInitServer) ReadFile(_ context.Context, _ *corev1.ReadFileRequest) (*corev1.ReadFileResponse, error) {
	return nil, status.Error(codes.Internal, "simulated hydration read failure")
}

func (f *fakeFailingHydrateInitServer) ReadFiles(_ context.Context, _ *corev1.ReadFilesRequest) (*corev1.ReadFilesResponse, error) {
	return nil, status.Error(codes.Internal, "simulated hydration read failure")
}

func (f *fakeFailingHydrateInitServer) ReadBlobStream(_ *corev1.ReadBlobStreamRequest, _ corev1.BlobService_ReadBlobStreamServer) error {
	return status.Error(codes.Internal, "simulated hydration blob failure")
}

// Item 6b: Failed gs init during hydration cleans up .gs/ and partial files so retry is not blocked.
func TestRunWorkspaceInitCleansUpOnHydrationFailure(t *testing.T) {
	srv := &fakeFailingHydrateInitServer{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gsrv := grpc.NewServer()
	corev1.RegisterSliceServiceServer(gsrv, srv)
	corev1.RegisterRepositoryServiceServer(gsrv, srv)
	corev1.RegisterBlobServiceServer(gsrv, srv)
	t.Cleanup(gsrv.Stop)
	go func() { _ = gsrv.Serve(lis) }()

	home := t.TempDir()
	initDir := t.TempDir()
	t.Setenv("GS_CLIENT_CACHE_DIR", t.TempDir())
	r := Runner{Home: home, Dir: initDir, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if err := r.writeUserConfig(UserConfig{ServerAddr: lis.Addr().String(), Token: "tok_init", SubjectID: "user_alice"}); err != nil {
		t.Fatal(err)
	}

	if err := r.runWorkspaceInit(context.Background(), commandOptions{Format: "text"}, "acme:app", ""); err == nil {
		t.Fatal("expected runWorkspaceInit to fail on hydration error")
	}
	if _, err := r.workspaceRoot(); !isUserErrorCode(err, "not_in_workspace") {
		t.Fatalf("workspaceRoot after failed init = %v, want not_in_workspace", err)
	}
	entries, err := os.ReadDir(initDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty initDir after failed hydration, got %d leftover entries", len(entries))
	}
	if err := r.requireEmptyWorkspaceInitDir(); err != nil {
		t.Fatalf("retry blocked after failed init: %v", err)
	}
}
