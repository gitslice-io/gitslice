package indexworker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/storage"
)

type testObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newTestObjectStore() *testObjectStore {
	return &testObjectStore{objects: make(map[string][]byte)}
}

func (s *testObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = append([]byte(nil), data...)
	return nil
}

func (s *testObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	end := int64(len(data))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data[offset:end]...))), nil
}

func (s *testObjectStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

type testCommitStore struct {
	mu      sync.RWMutex
	commits map[string]*corev1.Commit
}

func newTestCommitStore() *testCommitStore {
	return &testCommitStore{commits: make(map[string]*corev1.Commit)}
}

func (s *testCommitStore) GetCommit(_ context.Context, commitID string) (*corev1.Commit, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.commits[commitID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return c, nil
}

func makeTestCommit(t *testing.T, ctx context.Context, trees *treestore.Store, commits *testCommitStore, parentID, filePath, content string) *corev1.Commit {
	t.Helper()
	baseTree := treestore.EmptyRootID()
	var parents []string
	if parentID != "" {
		parent, err := commits.GetCommit(ctx, parentID)
		if err != nil {
			t.Fatal(err)
		}
		baseTree = parent.RootTreeId
		parents = []string{parentID}
	}
	data := []byte(content)
	rootID, err := trees.ApplyEdits(ctx, baseTree, []treestore.FileEdit{{
		Op:   "upsert",
		Path: filePath,
		File: &treestore.FileEntry{
			Path:        filePath,
			BlobID:      objectid.BlobID(data),
			ContentHash: objectid.RawContentHash(data),
			Mode:        0o100644,
			Size:        int64(len(data)),
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	commitID := objectid.CommitID(objectid.CommitObject{
		ParentIDs:  parents,
		RootTreeID: rootID,
		Author:     "worker-test",
		Message:    filePath,
		CreatedAt:  time.Now().UTC(),
	})
	c := &corev1.Commit{Id: commitID, ParentIds: parents, RootTreeId: rootID}
	commits.mu.Lock()
	commits.commits[commitID] = c
	commits.mu.Unlock()
	return c
}

func TestWorkerTriggersAsyncDerivedDataOnOutboxCommits(t *testing.T) {
	ctx := context.Background()
	objs := newTestObjectStore()
	trees := treestore.New(objs)
	commits := newTestCommitStore()

	c1 := makeTestCommit(t, ctx, trees, commits, "", "/acme/svc/a.go", "package svc\n")
	c2 := makeTestCommit(t, ctx, trees, commits, c1.Id, "/acme/svc/b.go", "package svc\nconst B = 2\n")

	mgr, err := derived.NewDefaultManager(derived.Config{
		Objects: objs,
		Commits: commits,
		Trees:   trees,
	})
	if err != nil {
		t.Fatal(err)
	}

	store := newFakeDerivedIndexStore()
	store.enqueue(storage.OutboxProcessResult{
		Processed: 2,
		CommitIDs: []string{c1.Id, c2.Id},
	}, nil)

	worker := New(store, 16, 5*time.Millisecond, 50*time.Millisecond)
	worker.SetDerivedManager(mgr)

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(runCtx)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not exit cleanly after cancel")
		}
	}()

	waitForProcessedCall(t, store.calls, time.Second)

	// Wait for background derivation of both commits across both built-in derivers.
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, ok1, err1 := mgr.TryGet(ctx, c1.Id, derived.FsnodesName)
		_, ok2, err2 := mgr.TryGet(ctx, c2.Id, derived.FsnodesName)
		_, ok3, err3 := mgr.TryGet(ctx, c1.Id, derived.SkeletonManifestsName)
		_, ok4, err4 := mgr.TryGet(ctx, c2.Id, derived.SkeletonManifestsName)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			t.Fatalf("TryGet errors: %v %v %v %v", err1, err2, err3, err4)
		}
		if ok1 && ok2 && ok3 && ok4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for async derivation: c1(fs=%v,sk=%v) c2(fs=%v,sk=%v)", ok1, ok3, ok2, ok4)
		}
		time.Sleep(5 * time.Millisecond)
	}

	summary, err := mgr.GetFsnode(ctx, c2.Id, "/acme/svc")
	if err != nil {
		t.Fatal(err)
	}
	if summary.TotalFiles != 2 {
		t.Fatalf("c2 /acme/svc TotalFiles = %d, want 2", summary.TotalFiles)
	}
}

type blockingDeriver struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *blockingDeriver) Name() string { return "slow_test" }
func (d *blockingDeriver) Version() int { return 1 }

func (d *blockingDeriver) Derive(ctx context.Context, _ *derived.Env, c *corev1.Commit) (any, error) {
	d.once.Do(func() { close(d.started) })
	select {
	case <-d.release:
		return c.GetId(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (d *blockingDeriver) Encode(v any) ([]byte, error) { return json.Marshal(v) }
func (d *blockingDeriver) Decode(data []byte) (any, error) {
	var s string
	return s, json.Unmarshal(data, &s)
}

func TestWorkerSlowDerivationNeverBlocksOutboxProcessing(t *testing.T) {
	ctx := context.Background()
	objs := newTestObjectStore()
	trees := treestore.New(objs)
	commits := newTestCommitStore()

	c1 := makeTestCommit(t, ctx, trees, commits, "", "/acme/svc/a.go", "a")
	c2 := makeTestCommit(t, ctx, trees, commits, c1.Id, "/acme/svc/b.go", "b")

	mgr, err := derived.NewManager(derived.Config{Objects: objs, Commits: commits, Trees: trees})
	if err != nil {
		t.Fatal(err)
	}
	slow := &blockingDeriver{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	if err := mgr.Register(slow); err != nil {
		t.Fatal(err)
	}

	store := newFakeDerivedIndexStore()
	store.enqueue(storage.OutboxProcessResult{Processed: 1, CommitIDs: []string{c1.Id}}, nil)
	store.enqueue(storage.OutboxProcessResult{Processed: 1, CommitIDs: []string{c2.Id}}, nil)

	worker := New(store, 1, 5*time.Millisecond, 50*time.Millisecond)
	worker.SetDerivedManager(mgr, "slow_test")

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(runCtx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// First outbox batch completes and starts slow derivation of c1.
	waitForProcessedCall(t, store.calls, time.Second)
	select {
	case <-slow.started:
	case <-time.After(time.Second):
		t.Fatal("slow deriver did not start")
	}

	// Second outbox batch MUST still process immediately while c1 derivation is blocked!
	waitForProcessedCall(t, store.calls, time.Second)

	// Unblock slow derivation and confirm both commits finish.
	close(slow.release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, ok1, _ := mgr.TryGet(ctx, c1.Id, "slow_test")
		_, ok2, _ := mgr.TryGet(ctx, c2.Id, "slow_test")
		if ok1 && ok2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for slow derivation completion: ok1=%v ok2=%v", ok1, ok2)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type fakeSearchIndexer struct {
	mu      sync.Mutex
	commits []string
	doneCh  chan string
}

func (f *fakeSearchIndexer) IndexCommit(_ context.Context, commitID string) error {
	f.mu.Lock()
	f.commits = append(f.commits, commitID)
	f.mu.Unlock()
	select {
	case f.doneCh <- commitID:
	default:
	}
	return nil
}

func TestWorkerSearchIndexerRunsAsynchronouslyOnOutboxBatch(t *testing.T) {
	ctx := context.Background()
	store := newFakeDerivedIndexStore()
	store.enqueue(storage.OutboxProcessResult{
		Processed: 2,
		CommitIDs: []string{"sha256:aaa1", "sha256:bbb2"},
	}, nil)

	idx := &fakeSearchIndexer{doneCh: make(chan string, 4)}
	worker := New(store, 16, 5*time.Millisecond, 50*time.Millisecond)
	worker.SetSearchIndexer(idx)

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(runCtx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case got := <-idx.doneCh:
		if got != "sha256:bbb2" {
			t.Fatalf("expected latest commit sha256:bbb2 to be indexed, got %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async SearchIndexer invocation")
	}
}
