package runnerd

import (
	"context"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeRunnerCacheServer struct {
	corev1.UnimplementedCacheServiceServer
	corev1.UnimplementedBlobServiceServer

	mu         sync.Mutex
	blobs      map[string][]byte
	snapshots  []*corev1.CacheSnapshot
	nextSnapID int
}

func newFakeRunnerCacheServer() *fakeRunnerCacheServer {
	return &fakeRunnerCacheServer{blobs: map[string][]byte{}}
}

func (s *fakeRunnerCacheServer) GetBlobStatus(_ context.Context, req *corev1.GetBlobStatusRequest) (*corev1.GetBlobStatusResponse, error) {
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

func (s *fakeRunnerCacheServer) UploadBlob(_ context.Context, req *corev1.UploadBlobRequest) (*corev1.UploadBlobResponse, error) {
	h := objectid.RawContentHash(req.GetData())
	s.mu.Lock()
	s.blobs[h] = append([]byte(nil), req.GetData()...)
	s.mu.Unlock()
	return &corev1.UploadBlobResponse{BlobId: objectid.BlobID(req.GetData()), ContentHash: h, Size: int64(len(req.GetData()))}, nil
}

func (s *fakeRunnerCacheServer) UploadBlobs(_ context.Context, req *corev1.UploadBlobsRequest) (*corev1.UploadBlobsResponse, error) {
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

func (s *fakeRunnerCacheServer) ReadBlobStream(req *corev1.ReadBlobStreamRequest, stream corev1.BlobService_ReadBlobStreamServer) error {
	s.mu.Lock()
	data, ok := s.blobs[req.GetContentHash()]
	s.mu.Unlock()
	if !ok {
		return status.Error(codes.NotFound, "blob not found")
	}
	return stream.Send(&corev1.ReadBlobChunk{Data: append([]byte(nil), data...), Offset: 0, ContentHash: req.GetContentHash()})
}

func (s *fakeRunnerCacheServer) CommitCacheSnapshot(_ context.Context, req *corev1.CommitCacheSnapshotRequest) (*corev1.CommitCacheSnapshotResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSnapID++
	snap := &corev1.CacheSnapshot{
		Id:          "csnap_" + string(rune('a'+s.nextSnapID)),
		Account:     req.GetSlice().GetAccount(),
		Slice:       req.GetSlice(),
		MountName:   req.GetMountName(),
		Key:         req.GetKey(),
		Scope:       req.GetScope(),
		RootTreeId:  req.GetRootTreeId(),
		TotalBytes:  req.GetTotalBytes(),
		FileCount:   req.GetFileCount(),
		ChangesetId: req.GetChangesetId(),
	}
	s.snapshots = append(s.snapshots, snap)
	return &corev1.CommitCacheSnapshotResponse{Snapshot: snap}, nil
}

func (s *fakeRunnerCacheServer) ResolveCache(_ context.Context, req *corev1.ResolveCacheRequest) (*corev1.ResolveCacheResponse, error) {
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

func startFakeRunnerWithCacheServer(t *testing.T, repo *fakeCheckRepo, cacheSrv *fakeRunnerCacheServer) (string, func()) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(gs, &fakeCheckRepoServer{repo: repo})
	corev1.RegisterCacheServiceServer(gs, cacheSrv)
	corev1.RegisterBlobServiceServer(gs, cacheSrv)
	go func() { _ = gs.Serve(lis) }()
	return lis.Addr().String(), func() { gs.Stop() }
}

func TestRunnerWarmCacheHydrationGreenWritebackAndDraftIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command assertions assume POSIX sh")
	}
	cacheYAML := `version: 2
cache:
  mounts:
    - name: build-out
      mount_path: target
      key: "build-{{os}}-{{arch}}-{{hash('lock.txt')}}"
      fallback_keys:
        - "build-{{os}}-{{arch}}-"
      write_on: [pass]
    - name: manual-only
      mount_path: manual-dir
      key: "manual-{{os}}-{{arch}}"
      write_on: [manual]
`
	repo := newFakeCheckRepo(
		map[string][]*corev1.TreeEntry{
			"/": {
				{Path: "/acme", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY},
			},
			"/acme": {
				{Path: "/acme/app", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY},
			},
			"/acme/app": {
				{Path: "/acme/app/.gitslice", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY},
				{Path: "/acme/app/lock.txt", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o644},
			},
			"/acme/app/.gitslice": {
				{Path: "/acme/app/.gitslice/config.yaml", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o644},
			},
		},
		map[string][]byte{
			"/acme/app/.gitslice/config.yaml": []byte(cacheYAML),
			"/acme/app/lock.txt":              []byte("lock-v1\n"),
		},
	)
	cacheSrv := newFakeRunnerCacheServer()
	addr, stop := startFakeRunnerWithCacheServer(t, repo, cacheSrv)
	defer stop()

	newDaemon := func() (*Daemon, *SendQueue) {
		sq := &SendQueue{Ch: make(chan *corev1.RunnerMessage, 64), Done: make(chan struct{})}
		d := newTestCheckDaemon(t)
		d.Host.ServerAddr = addr
		d.BaseCtx = context.Background()
		d.SendQueue = sq
		d.checkRuns = map[string]activeRunEntry{}
		return d, sq
	}

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}

	// 1. Main run (ChangesetId == ""): cold miss -> builds target/out.bin and manual-dir/m.bin -> PASSES.
	//    Must commit ONLY build-out (write_on: [pass]) to scope "main" (never manual-only, never secret env).
	d1, sq1 := newDaemon()
	d1.HandleAssignRuns(&corev1.AssignRuns{
		ServerAddr: addr,
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:            "run-main-1",
			ExecutionEpoch:   1,
			WorkflowId:       "build",
			Account:          "acme",
			Slice:            sliceRef,
			SliceId:          "sl_1",
			ResultTreeId:     "tree-1",
			WorkingDir:       "app",
			MaterializePaths: []string{"/app"},
			Env:              map[string]string{"API_SECRET": "top-secret-xyz"},
			SecretEnv:        []string{"API_SECRET"},
			Command:          "mkdir -p target manual-dir && printf main-v1 > target/out.bin && printf m1 > manual-dir/m.bin",
		}},
	})
	updates1 := collectCheckRunUpdates(sq1.Ch, "run-main-1")
	if updates1[len(updates1)-1].GetConclusion() != "success" {
		t.Fatalf("run-main-1 did not pass: %+v", updates1)
	}
	cacheSrv.mu.Lock()
	if len(cacheSrv.snapshots) != 1 {
		t.Fatalf("snapshots after main run 1 = %d, want 1 (only write_on: pass)", len(cacheSrv.snapshots))
	}
	snap1 := cacheSrv.snapshots[0]
	cacheSrv.mu.Unlock()
	if snap1.Scope != "main" || snap1.MountName != "build-out" || snap1.ChangesetId != "" {
		t.Fatalf("unexpected main snapshot: %+v", snap1)
	}
	if strings.Contains(snap1.Key, "top-secret-xyz") {
		t.Fatalf("secret leaked into cache key: %q", snap1.Key)
	}

	// 2. Second main run: hydrates target/out.bin == "main-v1" BEFORE check runs!
	//    Check does not modify target/ -> delta writeback skips redundant snapshot!
	d2, sq2 := newDaemon()
	d2.HandleAssignRuns(&corev1.AssignRuns{
		ServerAddr: addr,
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:            "run-main-2",
			ExecutionEpoch:   1,
			WorkflowId:       "build",
			Account:          "acme",
			Slice:            sliceRef,
			SliceId:          "sl_1",
			ResultTreeId:     "tree-1",
			WorkingDir:       "app",
			MaterializePaths: []string{"/app"},
			Command:          `test "$(cat target/out.bin)" = "main-v1"`,
		}},
	})
	updates2 := collectCheckRunUpdates(sq2.Ch, "run-main-2")
	if updates2[len(updates2)-1].GetConclusion() != "success" {
		t.Fatalf("run-main-2 did not observe hydrated main cache: %+v", updates2)
	}
	cacheSrv.mu.Lock()
	if len(cacheSrv.snapshots) != 1 {
		t.Fatalf("unchanged main run should not create duplicate snapshot, got %d", len(cacheSrv.snapshots))
	}
	cacheSrv.mu.Unlock()

	// 3. Draft run cs_draft_1: hydrates main fallback, mutates target/out.bin -> "draft1-v1", PASSES.
	//    Must commit ONLY to scope "draft:cs_draft_1" with ChangesetId="cs_draft_1" (NEVER "main").
	d3, sq3 := newDaemon()
	d3.HandleAssignRuns(&corev1.AssignRuns{
		ServerAddr: addr,
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:            "run-draft-1",
			ExecutionEpoch:   1,
			WorkflowId:       "build",
			Account:          "acme",
			ChangesetId:      "cs_draft_1",
			Slice:            sliceRef,
			SliceId:          "sl_1",
			ResultTreeId:     "tree-1",
			WorkingDir:       "app",
			MaterializePaths: []string{"/app"},
			Command:          `test "$(cat target/out.bin)" = "main-v1" && printf draft1-v1 > target/out.bin`,
		}},
	})
	updates3 := collectCheckRunUpdates(sq3.Ch, "run-draft-1")
	if updates3[len(updates3)-1].GetConclusion() != "success" {
		t.Fatalf("run-draft-1 did not pass: %+v", updates3)
	}
	cacheSrv.mu.Lock()
	if len(cacheSrv.snapshots) != 2 {
		t.Fatalf("snapshots after draft 1 = %d, want 2", len(cacheSrv.snapshots))
	}
	draftSnap := cacheSrv.snapshots[1]
	cacheSrv.mu.Unlock()
	if draftSnap.Scope != "draft:cs_draft_1" || draftSnap.ChangesetId != "cs_draft_1" {
		t.Fatalf("expected draft:cs_draft_1 snapshot, got %+v", draftSnap)
	}

	// 4. Draft run cs_draft_2: MUST read "main-v1" (NEVER sees draft:cs_draft_1!).
	//    Also FAILS (exit 1) after writing poison -> MUST NOT write back!
	d4, sq4 := newDaemon()
	d4.HandleAssignRuns(&corev1.AssignRuns{
		ServerAddr: addr,
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:            "run-draft-2-fail",
			ExecutionEpoch:   1,
			WorkflowId:       "build",
			Account:          "acme",
			ChangesetId:      "cs_draft_2",
			Slice:            sliceRef,
			SliceId:          "sl_1",
			ResultTreeId:     "tree-1",
			WorkingDir:       "app",
			MaterializePaths: []string{"/app"},
			Command:          `test "$(cat target/out.bin)" = "main-v1" && printf poison > target/out.bin && exit 1`,
		}},
	})
	updates4 := collectCheckRunUpdates(sq4.Ch, "run-draft-2-fail")
	if updates4[len(updates4)-1].GetConclusion() != "failure" {
		t.Fatalf("run-draft-2-fail expected failure, got %+v", updates4)
	}
	cacheSrv.mu.Lock()
	if len(cacheSrv.snapshots) != 2 {
		t.Fatalf("failed check must never write back cache snapshots, got %d", len(cacheSrv.snapshots))
	}
	cacheSrv.mu.Unlock()

	// 5. Draft cs_draft_1 rerun: sees its OWN "draft1-v1" snapshot!
	d5, sq5 := newDaemon()
	d5.HandleAssignRuns(&corev1.AssignRuns{
		ServerAddr: addr,
		Runs: []*corev1.WorkflowRunAssignment{{
			RunId:            "run-draft-1-rerun",
			ExecutionEpoch:   1,
			WorkflowId:       "build",
			Account:          "acme",
			ChangesetId:      "cs_draft_1",
			Slice:            sliceRef,
			SliceId:          "sl_1",
			ResultTreeId:     "tree-1",
			WorkingDir:       "app",
			MaterializePaths: []string{"/app"},
			Command:          `test "$(cat target/out.bin)" = "draft1-v1"`,
		}},
	})
	updates5 := collectCheckRunUpdates(sq5.Ch, "run-draft-1-rerun")
	if updates5[len(updates5)-1].GetConclusion() != "success" {
		t.Fatalf("run-draft-1-rerun did not observe own draft cache: %+v", updates5)
	}
}

type blockingCommitCacheServer struct {
	*fakeRunnerCacheServer
	commitStarted chan struct{}
	commitRelease chan struct{}
}

func (s *blockingCommitCacheServer) CommitCacheSnapshot(ctx context.Context, req *corev1.CommitCacheSnapshotRequest) (*corev1.CommitCacheSnapshotResponse, error) {
	if s.commitStarted != nil {
		select {
		case s.commitStarted <- struct{}{}:
		default:
		}
	}
	if s.commitRelease != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.commitRelease:
		}
	}
	return s.fakeRunnerCacheServer.CommitCacheSnapshot(ctx, req)
}

func TestWarmCacheWritebackReleasesCheckSlotAndDeduplicatesConcurrentPushes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command assertions assume POSIX sh")
	}
	cacheYAML := `version: 2
cache:
  mounts:
    - name: build-out
      mount_path: target
      key: "build-{{os}}-{{arch}}"
      write_on: [pass]
`
	repo := newFakeCheckRepo(
		map[string][]*corev1.TreeEntry{
			"/":                   {{Path: "/acme", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY}},
			"/acme":               {{Path: "/acme/app", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY}},
			"/acme/app":           {{Path: "/acme/app/.gitslice", Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY}},
			"/acme/app/.gitslice": {{Path: "/acme/app/.gitslice/config.yaml", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Mode: 0o644}},
		},
		map[string][]byte{
			"/acme/app/.gitslice/config.yaml": []byte(cacheYAML),
		},
	)
	baseCacheSrv := newFakeRunnerCacheServer()
	cacheSrv := &blockingCommitCacheServer{
		fakeRunnerCacheServer: baseCacheSrv,
		commitStarted:         make(chan struct{}, 4),
		commitRelease:         make(chan struct{}),
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer()
	corev1.RegisterRepositoryServiceServer(gs, &fakeCheckRepoServer{repo: repo})
	corev1.RegisterCacheServiceServer(gs, cacheSrv)
	corev1.RegisterBlobServiceServer(gs, cacheSrv)
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()
	addr := lis.Addr().String()

	sq := &SendQueue{Ch: make(chan *corev1.RunnerMessage, 64), Done: make(chan struct{})}
	d := newTestCheckDaemon(t)
	d.Host.ServerAddr = addr
	d.BaseCtx = context.Background()
	d.SendQueue = sq
	d.checkRuns = map[string]activeRunEntry{}
	d.CheckSlots = make(chan struct{}, 1)

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Run 2 checks through a single CheckSlot: check 2 must start and pass
		// while check 1's slow warm-cache writeback is still blocked, and check 2's
		// duplicate writeback for the same (slice, mount, scope) must be skipped.
		d.HandleAssignRuns(&corev1.AssignRuns{
			ServerAddr: addr,
			Runs: []*corev1.WorkflowRunAssignment{
				{
					RunId:            "run-wb-1",
					ExecutionEpoch:   1,
					WorkflowId:       "build-1",
					Account:          "acme",
					Slice:            sliceRef,
					SliceId:          "sl_1",
					ResultTreeId:     "tree-1",
					WorkingDir:       "app",
					MaterializePaths: []string{"/app"},
					Command:          "mkdir -p target && printf one > target/out.bin",
				},
				{
					RunId:            "run-wb-2",
					ExecutionEpoch:   1,
					WorkflowId:       "build-2",
					Account:          "acme",
					Slice:            sliceRef,
					SliceId:          "sl_1",
					ResultTreeId:     "tree-1",
					WorkingDir:       "app",
					MaterializePaths: []string{"/app"},
					Command:          "mkdir -p target && printf two > target/out.bin",
				},
			},
		})
	}()

	// Wait until check 1's writeback is blocked in CommitCacheSnapshot.
	select {
	case <-cacheSrv.commitStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first warm cache writeback to start")
	}

	// Verify check 2 finishes and emits its terminal success update WHILE check 1's
	// writeback is STILL blocked (proving CheckSlots was released before writeback!).
	deadline := time.After(5 * time.Second)
	run2Passed := false
	for !run2Passed {
		select {
		case msg := <-sq.Ch:
			u := msg.GetRunUpdate()
			if u != nil && u.GetRunId() == "run-wb-2" && u.GetFinal() && u.GetConclusion() == "success" {
				run2Passed = true
			}
		case <-deadline:
			close(cacheSrv.commitRelease)
			t.Fatal("check 2 was blocked by check 1's warm-cache writeback")
		}
	}

	close(cacheSrv.commitRelease)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("HandleRunChecks did not return after writeback unblocked")
	}

	baseCacheSrv.mu.Lock()
	gotSnapshots := len(baseCacheSrv.snapshots)
	baseCacheSrv.mu.Unlock()
	if gotSnapshots != 1 {
		t.Fatalf("committed snapshots for duplicate concurrent (slice, mount, scope) = %d, want 1", gotSnapshots)
	}
}
