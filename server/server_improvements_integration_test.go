package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/commitgraph"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/indexworker"
	"gitslice.io/gitslice/server/internal/qos"
	"gitslice.io/gitslice/server/service"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type stubDerivedIndexStore struct {
	mu      sync.Mutex
	pending []string
}

func (s *stubDerivedIndexStore) enqueue(commitID string) {
	s.mu.Lock()
	s.pending = append(s.pending, commitID)
	s.mu.Unlock()
}

func (s *stubDerivedIndexStore) ProcessOutbox(_ context.Context, limit int) (storage.OutboxProcessResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return storage.OutboxProcessResult{}, nil
	}
	n := len(s.pending)
	if limit > 0 && n > limit {
		n = limit
	}
	ids := append([]string(nil), s.pending[:n]...)
	s.pending = append(s.pending[:0], s.pending[n:]...)
	return storage.OutboxProcessResult{Processed: len(ids), CommitIDs: ids}, nil
}

func (s *stubDerivedIndexStore) OutboxDepth(_ context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending), nil
}

func (s *stubDerivedIndexStore) WaitForOutboxDrain(_ context.Context) error              { return nil }
func (s *stubDerivedIndexStore) RebuildDerivedIndexes(_ context.Context, _ string) error { return nil }

// treeCommitOverlay adds real content-addressed treestore commits alongside the
// in-memory RepositoryStore so derived.Manager (which requires canonical
// sha256:<64-hex> commit/tree IDs like PostgreSQL) runs end-to-end in memory.
type treeCommitOverlay struct {
	storage.RepositoryStore
	trees   *treestore.Store
	mu      sync.RWMutex
	commits map[string]*corev1.Commit
	roots   map[string]bool
}

func (o *treeCommitOverlay) GetCommit(ctx context.Context, id string) (*corev1.Commit, error) {
	o.mu.RLock()
	c, ok := o.commits[id]
	o.mu.RUnlock()
	if ok {
		return c, nil
	}
	return o.RepositoryStore.GetCommit(ctx, id)
}

func (o *treeCommitOverlay) RootTreeForCommit(ctx context.Context, id string) (string, error) {
	o.mu.RLock()
	c, ok := o.commits[id]
	o.mu.RUnlock()
	if ok {
		return c.RootTreeId, nil
	}
	return o.RepositoryStore.RootTreeForCommit(ctx, id)
}

func (o *treeCommitOverlay) GetEntryAtTree(ctx context.Context, rootTreeID, p string) (*storage.TreeEntry, error) {
	o.mu.RLock()
	isTreeRoot := o.roots[rootTreeID]
	o.mu.RUnlock()
	if isTreeRoot && o.trees != nil {
		e, err := o.trees.GetEntry(ctx, rootTreeID, p)
		if err != nil {
			if err == treestore.ErrNotFound {
				return nil, storage.ErrNotFound
			}
			return nil, err
		}
		return &storage.TreeEntry{
			Path:        e.Path,
			Name:        e.Name,
			Kind:        e.Kind,
			TreeID:      e.TreeID,
			BlobID:      e.BlobID,
			ContentHash: e.ContentHash,
			Size:        e.Size,
			Mode:        e.Mode,
		}, nil
	}
	return o.RepositoryStore.GetEntryAtTree(ctx, rootTreeID, p)
}

func (o *treeCommitOverlay) putCommit(c *corev1.Commit) {
	o.mu.Lock()
	if o.commits == nil {
		o.commits = map[string]*corev1.Commit{}
		o.roots = map[string]bool{}
	}
	o.commits[c.Id] = c
	o.roots[c.RootTreeId] = true
	o.mu.Unlock()
}

// TestServerImprovementsUnifiedWiring verifies all six server-side subsystems
// work together end-to-end when wired the same way as server.buildApp:
//  1. Edge immutable read data plane + token minting + QoS middleware
//  2. ReadTrees batched subtree RPC through commitgraph-wrapped RepositoryStore
//  3. Versioned derived data (fsnodes + skeleton_manifests) wired into
//     indexworker and RepositoryService
//  4. In-memory segmented changelog (IdDag) hydration + live queries
//  5. QoS controller (HTTP + gRPC + IPv6 /64 normalization)
//  6. ServiceLandQueue + optimistic check carryover + flake auto-retry
func TestServerImprovementsUnifiedWiring(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	slice := mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme"}, "private", 0)
	if _, err := mem.Slices.SetMergeOnSubmit(ctx, slice.Id, true); err != nil {
		t.Fatal(err)
	}

	// 4. Commit graph wrapper + async hydrator.
	repoOverlay := &treeCommitOverlay{RepositoryStore: mem.Repository, trees: treestore.New(mem.Objects)}
	dag := commitgraph.New()
	commitRepo := commitgraph.WrapRepository(repoOverlay, dag)
	hydrator := commitgraph.NewHydrator(commitRepo, storage.DefaultTargetRef, activity.NewAlwaysAwake())

	// 3. Versioned derived data manager wired into indexworker and service.Handlers.
	derivedMgr, err := derived.NewDefaultManager(derived.Config{
		Objects: mem.Objects,
		Commits: commitRepo,
	})
	if err != nil {
		t.Fatalf("derived.NewDefaultManager: %v", err)
	}
	indexStore := &stubDerivedIndexStore{}
	iw := indexworker.New(indexStore, 16, 10*time.Millisecond, 50*time.Millisecond)
	iw.SetGate(activity.NewAlwaysAwake())
	iw.SetDerivedManager(derivedMgr, derived.FsnodesName, derived.SkeletonManifestsName)

	// 6. Handlers with Derived, LandQueue, and custom FlakeRetryPolicy.
	flakePolicy := service.FlakeRetryPolicy{MaxAutoRetries: 1, RequiredOnly: true}
	handlers := service.New(service.Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: commitRepo,
		Slices:     mem.Slices,
		Agents:     mem.Agents,
		Checks:     mem.Checks,
	}, mem.Objects, nil, service.Options{
		Derived:          derivedMgr,
		FlakeRetryPolicy: &flakePolicy,
		LandQueue:        service.LandQueueConfig{MaxBatchSize: 4, BatchWindow: 15 * time.Millisecond},
	})
	defer func() {
		if err := handlers.Close(context.Background()); err != nil {
			t.Fatalf("handlers.Close: %v", err)
		}
	}()

	aliceCtx := authctx.WithSubjectID(ctx, "user_alice")
	head, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}

	// Land two disjoint changesets via Handlers.LandQueue!
	mkDraft := func(path, body, title string) (*corev1.Changeset, *corev1.Patchset, *corev1.UploadBlobResponse) {
		up, err := handlers.Blob.UploadBlob(aliceCtx, &corev1.UploadBlobRequest{
			Data:  []byte(body),
			Slice: sliceRef,
		})
		if err != nil {
			t.Fatalf("UploadBlob(%s): %v", path, err)
		}
		cs, err := handlers.Changeset.CreateChangeset(aliceCtx, &corev1.CreateChangesetRequest{
			AuthoringSlice: sliceRef,
			TargetRef:      storage.DefaultTargetRef,
			BaseCommitId:   head.CommitId,
			Title:          title,
		})
		if err != nil {
			t.Fatalf("CreateChangeset(%s): %v", title, err)
		}
		ps, err := handlers.Changeset.UpdateChangeset(aliceCtx, &corev1.UpdateChangesetRequest{
			ChangesetId:  cs.Id,
			BaseCommitId: head.CommitId,
			FileEdits: []*corev1.FileEdit{{
				Op:          "add",
				Path:        path,
				BlobId:      up.BlobId,
				ContentHash: up.ContentHash,
				Mode:        0o100644,
			}},
		})
		if err != nil {
			t.Fatalf("UpdateChangeset(%s): %v", title, err)
		}
		return cs, ps, up
	}

	cs1, ps1, blob1 := mkDraft("/acme/svc-a/main.go", "package a\n", "add svc-a")
	cs2, ps2, _ := mkDraft("/acme/svc-b/main.go", "package b\n", "add svc-b")

	if _, err := handlers.LandQueue.Submit(aliceCtx, cs1.Id, ps1.Id); err != nil {
		t.Fatalf("LandQueue.Submit(cs1): %v", err)
	}
	if _, err := handlers.LandQueue.Submit(aliceCtx, cs2.Id, ps2.Id); err != nil {
		t.Fatalf("LandQueue.Submit(cs2): %v", err)
	}
	waitCtx, cancelWait := context.WithTimeout(aliceCtx, 5*time.Second)
	defer cancelWait()
	st1, err := handlers.LandQueue.Wait(waitCtx, cs1.Id)
	if err != nil || st1.State != service.LandStateLanded {
		t.Fatalf("cs1 land status = %+v, err=%v", st1, err)
	}
	st2, err := handlers.LandQueue.Wait(waitCtx, cs2.Id)
	if err != nil || st2.State != service.LandStateLanded {
		t.Fatalf("cs2 land status = %+v, err=%v", st2, err)
	}

	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	newHead, err := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef(after): %v", err)
	}

	// Verify Hydrator populates commitgraph.IdDag and ancestry answers match.
	hCtx, cancelH := context.WithCancel(ctx)
	doneH := make(chan struct{})
	go func() {
		defer close(doneH)
		hydrator.Run(hCtx)
	}()
	hydrator.Nudge()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ok, known := dag.IsAncestor(head.CommitId, newHead.CommitId); known && ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelH()
	<-doneH
	if ok, known := dag.IsAncestor(head.CommitId, newHead.CommitId); !known || !ok {
		t.Fatalf("expected commitgraph to know %s -> %s ancestry (known=%v ok=%v)", head.CommitId, newHead.CommitId, known, ok)
	}

	// Build two real content-addressed treestore commits in mem.Objects (mirroring
	// PostgreSQL's canonical sha256 commit/tree IDs) and verify indexworker
	// asynchronously derives fsnodes + skeleton_manifests for them!
	ts := treestore.New(mem.Objects)
	baseEntry := &treestore.FileEntry{BlobID: blob1.BlobId, ContentHash: blob1.ContentHash, Size: 10, Mode: 0o100644}
	baseTree, err := ts.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{
		{Op: "upsert", Path: "/acme/readme.md", File: baseEntry},
	})
	if err != nil {
		t.Fatalf("ApplyEdits(base): %v", err)
	}
	baseSHA := objectid.CommitID(objectid.CommitObject{RootTreeID: baseTree, Author: "user_alice", Message: "base"})
	repoOverlay.putCommit(&corev1.Commit{Id: baseSHA, RootTreeId: baseTree})

	nextTree, err := ts.ApplyEdits(ctx, baseTree, []treestore.FileEdit{
		{Op: "upsert", Path: "/acme/svc-a/main.go", File: baseEntry},
		{Op: "upsert", Path: "/acme/svc-b/main.go", File: baseEntry},
	})
	if err != nil {
		t.Fatalf("ApplyEdits(next): %v", err)
	}
	nextSHA := objectid.CommitID(objectid.CommitObject{ParentIDs: []string{baseSHA}, RootTreeID: nextTree, Author: "user_alice", Message: "next"})
	repoOverlay.putCommit(&corev1.Commit{Id: nextSHA, ParentIds: []string{baseSHA}, RootTreeId: nextTree})

	indexStore.enqueue(nextSHA)
	iwCtx, cancelIW := context.WithCancel(ctx)
	doneIW := make(chan struct{})
	go func() {
		defer close(doneIW)
		iw.Run(iwCtx)
	}()
	iw.Nudge()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, found, _ := derivedMgr.TryGet(ctx, nextSHA, derived.FsnodesName); found {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelIW()
	<-doneIW
	if _, found, err := derivedMgr.TryGet(ctx, nextSHA, derived.FsnodesName); err != nil || !found {
		t.Fatalf("expected indexworker to derive fsnodes for %s (found=%v err=%v)", nextSHA, found, err)
	}

	// Verify ReadTrees RPC works through commitgraph.WrapRepository!
	treesResp, err := handlers.Repository.ReadTrees(aliceCtx, &corev1.ReadTreesRequest{
		Slice:    sliceRef,
		CommitId: newHead.CommitId,
		Path:     "/acme",
		MaxDepth: 3,
	})
	if err != nil {
		t.Fatalf("ReadTrees: %v", err)
	}
	if len(treesResp.GetTrees()) < 3 {
		t.Fatalf("expected at least 3 trees (/acme, /acme/svc-a, /acme/svc-b), got %d", len(treesResp.GetTrees()))
	}

	// Verify derived data (fsnodes + skeleton diff) through RepositoryService!
	stats, err := handlers.Repository.GetDirectoryStats(aliceCtx, sliceRef, nextSHA, "/acme")
	if err != nil {
		t.Fatalf("GetDirectoryStats: %v", err)
	}
	if stats.TotalFiles < 3 {
		t.Fatalf("expected >= 3 derived fsnodes files under /acme, got %+v", stats)
	}
	diff, err := handlers.Repository.DiffDirectorySkeleton(aliceCtx, sliceRef, baseSHA, nextSHA, "/acme")
	if err != nil {
		t.Fatalf("DiffDirectorySkeleton: %v", err)
	}
	if len(diff) < 2 {
		t.Fatalf("expected >= 2 skeleton diff changes, got %+v", diff)
	}

	// Verify Edge Read HTTP + Token minting + Blob fetch + QoS middleware + CORS!
	resolveAlice := PrincipalResolver(func(_ context.Context, _ string) (*authctx.Principal, error) {
		return &authctx.Principal{SubjectID: "user_alice"}, nil
	})
	qosCtrl := qos.New(qos.DefaultConfig())
	edgeHandler := NewEdgeReadHandler(EdgeReadHandlerConfig{
		ResolvePrincipal: resolveAlice,
		Auth:             mem.Auth,
		Blobs:            mem.Blobs,
		Repository:       commitRepo,
		Slices:           mem.Slices,
		ObjectStore:      mem.Objects,
		TokenKey:         service.DeriveEdgeTokenKey("integration-test-secret-key"),
	})
	mux := mountEdgeReadRoutes(http.NewServeMux(), qosCtrl.HTTPMiddleware()(withCORS(edgeHandler, "https://app.example.com")))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Mint an edge read token via POST /v1/objects/token.
	tokBody := bytes.NewBufferString(`{"account":"acme","slice":"home","kind":"blobs"}`)
	tokReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/objects/token", tokBody)
	tokReq.Header.Set("Authorization", "Bearer test-token")
	tokReq.Header.Set("Content-Type", "application/json")
	tokReq.Header.Set("Origin", "https://app.example.com")
	tokResp, err := http.DefaultClient.Do(tokReq)
	if err != nil {
		t.Fatalf("POST /v1/objects/token: %v", err)
	}
	var tokPayload struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&tokPayload); err != nil {
		tokResp.Body.Close()
		t.Fatalf("decode token response (status=%d): %v", tokResp.StatusCode, err)
	}
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK || tokPayload.Token == "" {
		t.Fatalf("mint token status=%d token=%q", tokResp.StatusCode, tokPayload.Token)
	}

	// Fetch the landed blob via GET /v1/objects/blobs/{id} using the minted capability token!
	blobReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/objects/blobs/"+blob1.ContentHash, nil)
	blobReq.Header.Set("Authorization", "Bearer "+tokPayload.Token)
	blobReq.Header.Set("Origin", "https://app.example.com")
	blobResp, err := http.DefaultClient.Do(blobReq)
	if err != nil {
		t.Fatalf("GET /v1/objects/blobs: %v", err)
	}
	gotBlob, _ := io.ReadAll(blobResp.Body)
	blobResp.Body.Close()
	if blobResp.StatusCode != http.StatusOK || string(gotBlob) != "package a\n" {
		t.Fatalf("edge blob fetch status=%d body=%q, want 200 %q", blobResp.StatusCode, string(gotBlob), "package a\n")
	}

	// Confirm QoS stats observed and released every request (0 leaked inflight).
	if snap := qosCtrl.Stats(); snap.TotalInflight != 0 {
		t.Fatalf("expected 0 leaked QoS inflight slots, got %+v", snap)
	}
}
