package derived

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestKeySafetyAndValidation(t *testing.T) {
	validID := "sha256:" + strings.Repeat("ab", 32)

	key, err := CommitArtifactKey("fsnodes", 1, validID)
	if err != nil {
		t.Fatalf("CommitArtifactKey valid: %v", err)
	}
	want := "derived/fsnodes/v1/ab/ab/" + strings.Repeat("ab", 32) + ".json.zst"
	if key != want {
		t.Fatalf("CommitArtifactKey = %q, want %q", key, want)
	}
	if strings.Contains(key, ":") {
		t.Fatalf("CommitArtifactKey contains platform-unsafe colon: %q", key)
	}

	treeKey, err := TreeArtifactKey("fsnodes", 2, validID)
	if err != nil {
		t.Fatalf("TreeArtifactKey valid: %v", err)
	}
	wantTree := "derived/fsnodes/v2/trees/ab/ab/" + strings.Repeat("ab", 32) + ".json.zst"
	if treeKey != wantTree {
		t.Fatalf("TreeArtifactKey = %q, want %q", treeKey, wantTree)
	}

	nodeKey, err := SkeletonNodeKey(1, validID)
	if err != nil {
		t.Fatalf("SkeletonNodeKey valid: %v", err)
	}
	wantNode := "derived/skeleton_manifests/v1/nodes/ab/ab/" + strings.Repeat("ab", 32) + ".json.zst"
	if nodeKey != wantNode {
		t.Fatalf("SkeletonNodeKey = %q, want %q", nodeKey, wantNode)
	}

	badIDs := []string{
		"",
		"sha256:",
		"sha256:short",
		"sha256:../../etc/passwd",
		"sha256:" + strings.Repeat("AB", 32), // uppercase rejected
		"sha256:" + strings.Repeat("g", 64),  // non-hex rejected
		"md5:" + strings.Repeat("a", 64),
		strings.Repeat("a", 64),
		"../secret",
		"sha256:" + strings.Repeat("a", 63) + "/",
	}
	for _, bad := range badIDs {
		if _, err := CommitArtifactKey("fsnodes", 1, bad); !errors.Is(err, ErrInvalidID) {
			t.Errorf("CommitArtifactKey(%q) err = %v, want ErrInvalidID", bad, err)
		}
		if _, err := TreeArtifactKey("fsnodes", 1, bad); !errors.Is(err, ErrInvalidID) {
			t.Errorf("TreeArtifactKey(%q) err = %v, want ErrInvalidID", bad, err)
		}
		if _, err := SkeletonNodeKey(1, bad); !errors.Is(err, ErrInvalidID) {
			t.Errorf("SkeletonNodeKey(%q) err = %v, want ErrInvalidID", bad, err)
		}
	}

	badNames := []string{
		"",
		"../escape",
		"foo/bar",
		"foo\\bar",
		"UpperCase",
		"_leading_underscore",
		"-leading_dash",
		"has space",
		"has:colon",
		strings.Repeat("a", 65),
	}
	for _, name := range badNames {
		if _, err := CommitArtifactKey(name, 1, validID); !errors.Is(err, ErrInvalidName) {
			t.Errorf("CommitArtifactKey(name=%q) err = %v, want ErrInvalidName", name, err)
		}
	}

	for _, ver := range []int{0, -1, -100} {
		if _, err := CommitArtifactKey("fsnodes", ver, validID); !errors.Is(err, ErrInvalidVersion) {
			t.Errorf("CommitArtifactKey(version=%d) err = %v, want ErrInvalidVersion", ver, err)
		}
	}
}

type fakeCustomArtifact struct {
	CommitID string `json:"commit_id"`
	Version  int    `json:"version"`
	Tag      string `json:"tag"`
}

type fakeCustomDeriver struct {
	name    string
	version int
	tag     string
	calls   atomic.Int64
	gate    chan struct{} // if non-nil, Derive waits until closed
	started chan struct{} // if non-nil, closed once on first Derive entry
	once    sync.Once
}

func (d *fakeCustomDeriver) Name() string { return d.name }
func (d *fakeCustomDeriver) Version() int { return d.version }

func (d *fakeCustomDeriver) Derive(ctx context.Context, _ *Env, commit *corev1.Commit) (any, error) {
	d.calls.Add(1)
	if d.started != nil {
		d.once.Do(func() { close(d.started) })
	}
	if d.gate != nil {
		select {
		case <-d.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &fakeCustomArtifact{
		CommitID: commit.GetId(),
		Version:  d.version,
		Tag:      d.tag,
	}, nil
}

func (d *fakeCustomDeriver) Encode(value any) ([]byte, error) {
	return json.Marshal(value)
}

func (d *fakeCustomDeriver) Decode(data []byte) (any, error) {
	var a fakeCustomArtifact
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, err
	}
	return &a, nil
}

func TestManagerSingleflightDeduplicationAndCallerCancel(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	c1 := repo.commit(ctx, "", upsertFile("/acme/app/a.txt", "hello", 0o100644))

	mgr, err := NewManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	custom := &fakeCustomDeriver{
		name:    "custom_sf",
		version: 1,
		tag:     "v1-val",
		gate:    make(chan struct{}),
		started: make(chan struct{}),
	}
	if err := mgr.Register(custom); err != nil {
		t.Fatal(err)
	}

	const goroutines = 32
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	results := make(chan *fakeCustomArtifact, goroutines)

	// One caller cancels early while others wait on the shared singleflight load.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelErrCh := make(chan error, 1)
	go func() {
		_, err := mgr.DeriveOrGet(cancelCtx, c1.Id, "custom_sf")
		cancelErrCh <- err
	}()

	<-custom.started

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			val, err := mgr.DeriveOrGet(ctx, c1.Id, "custom_sf")
			if err != nil {
				errs <- err
				return
			}
			results <- val.(*fakeCustomArtifact)
		}()
	}

	// Cancel the first caller while derivation is still blocked; it must return
	// context.Canceled without aborting the shared derivation for the peers.
	cancel()
	select {
	case err := <-cancelErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled caller did not unblock promptly")
	}

	// Release the singleflight derivation.
	close(custom.gate)
	wg.Wait()
	close(errs)
	close(results)

	for err := range errs {
		t.Fatalf("concurrent DeriveOrGet failed: %v", err)
	}
	count := 0
	for res := range results {
		count++
		if res.CommitID != c1.Id || res.Tag != "v1-val" {
			t.Fatalf("unexpected artifact: %+v", res)
		}
	}
	if count != goroutines {
		t.Fatalf("got %d results, want %d", count, goroutines)
	}
	if got := custom.calls.Load(); got != 1 {
		t.Fatalf("Derive called %d times across %d concurrent readers, want 1", got, goroutines)
	}
	stats := mgr.Stats()
	if stats.CommitDerivations != 1 {
		t.Fatalf("CommitDerivations = %d, want 1", stats.CommitDerivations)
	}
}

func TestManagerCacheHitObjectStoreReloadAndVersionBump(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	c1 := repo.commit(ctx, "", upsertFile("/acme/app/a.txt", "hello", 0o100644))

	mgr, err := NewManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	v1 := &fakeCustomDeriver{name: "summary", version: 1, tag: "v1-output"}
	if err := mgr.Register(v1); err != nil {
		t.Fatal(err)
	}

	// TryGet on cold state must miss without deriving.
	if val, ok, err := mgr.TryGet(ctx, c1.Id, "summary"); err != nil || ok || val != nil {
		t.Fatalf("cold TryGet = (%v, %v, %v), want (nil, false, nil)", val, ok, err)
	}

	// First DeriveOrGet computes and stores v1.
	val1, err := mgr.DeriveOrGet(ctx, c1.Id, "summary")
	if err != nil {
		t.Fatalf("DeriveOrGet v1: %v", err)
	}
	if got := val1.(*fakeCustomArtifact); got.Version != 1 || got.Tag != "v1-output" {
		t.Fatalf("got v1 artifact %+v", got)
	}
	if v1.calls.Load() != 1 {
		t.Fatalf("v1 calls = %d, want 1", v1.calls.Load())
	}

	// Second call hits in-memory LRU with zero ObjectStore reads.
	repo.objects.resetCounts()
	val1Cached, err := mgr.DeriveOrGet(ctx, c1.Id, "summary")
	if err != nil {
		t.Fatalf("DeriveOrGet v1 cached: %v", err)
	}
	if got := val1Cached.(*fakeCustomArtifact); got.Tag != "v1-output" {
		t.Fatalf("cached v1 artifact = %+v", got)
	}
	if gets := repo.objects.getCountPrefix("derived/"); gets != 0 {
		t.Fatalf("LRU hit issued %d ObjectStore reads, want 0", gets)
	}
	if mgr.Stats().CommitCacheHits < 1 {
		t.Fatalf("expected CommitCacheHits >= 1, got %+v", mgr.Stats())
	}

	// Cold Manager sharing the same ObjectStore reloads v1 without re-deriving.
	coldMgr, err := NewManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	v1Cold := &fakeCustomDeriver{name: "summary", version: 1, tag: "should-not-derive"}
	if err := coldMgr.Register(v1Cold); err != nil {
		t.Fatal(err)
	}
	reloaded, err := coldMgr.DeriveOrGet(ctx, c1.Id, "summary")
	if err != nil {
		t.Fatalf("cold DeriveOrGet v1: %v", err)
	}
	if got := reloaded.(*fakeCustomArtifact); got.Tag != "v1-output" {
		t.Fatalf("reloaded v1 = %+v, want v1-output", got)
	}
	if v1Cold.calls.Load() != 0 {
		t.Fatalf("cold Manager re-derived v1 (%d calls), want 0 (ObjectStore hit)", v1Cold.calls.Load())
	}
	if coldMgr.Stats().CommitObjectHits != 1 {
		t.Fatalf("CommitObjectHits = %d, want 1", coldMgr.Stats().CommitObjectHits)
	}

	// Bump deriver to v2 on the SAME Manager (sharing LRU AND ObjectStore).
	v2 := &fakeCustomDeriver{name: "summary", version: 2, tag: "v2-output"}
	if err := mgr.RegisterOrReplace(v2); err != nil {
		t.Fatal(err)
	}
	val2, err := mgr.DeriveOrGet(ctx, c1.Id, "summary")
	if err != nil {
		t.Fatalf("DeriveOrGet v2: %v", err)
	}
	if got := val2.(*fakeCustomArtifact); got.Version != 2 || got.Tag != "v2-output" {
		t.Fatalf("got v2 artifact %+v, want version=2 tag=v2-output", got)
	}
	if v2.calls.Load() != 1 {
		t.Fatalf("v2 calls = %d, want 1", v2.calls.Load())
	}

	// Verify v1 and v2 coexist immutably under distinct ObjectStore keys.
	k1, _ := CommitArtifactKey("summary", 1, c1.Id)
	k2, _ := CommitArtifactKey("summary", 2, c1.Id)
	if !repo.objects.hasKey(k1) || !repo.objects.hasKey(k2) {
		t.Fatalf("expected both %q and %q to exist in ObjectStore", k1, k2)
	}
	// A v1 Manager can still read v1 untouched.
	stillV1, ok, err := coldMgr.TryGet(ctx, c1.Id, "summary")
	if err != nil || !ok || stillV1.(*fakeCustomArtifact).Tag != "v1-output" {
		t.Fatalf("v1 artifact corrupted after v2 bump: (%v, %v, %v)", stillV1, ok, err)
	}
}

func TestManagerFilesystemStorePersistence(t *testing.T) {
	ctx := context.Background()
	fsStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	trees := treestore.New(fsStore)
	rootID, err := trees.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{
		upsertFile("/acme/svc/main.go", "package main\nfunc main(){}\n", 0o100644),
		upsertFile("/acme/svc/README.md", "# svc\n", 0o100644),
	})
	if err != nil {
		t.Fatal(err)
	}
	commits := newMemCommitStore()
	c1ID := objectid.CommitID(objectid.CommitObject{
		RootTreeID: rootID,
		Author:     "alice",
		Message:    "init",
		CreatedAt:  time.Unix(1700000001, 0).UTC(),
	})
	commits.add(&corev1.Commit{Id: c1ID, RootTreeId: rootID})

	mgr1, err := NewDefaultManager(Config{Objects: fsStore, Commits: commits})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr1.Backfill(ctx, []string{c1ID}, nil); err != nil {
		t.Fatalf("Backfill on filesystem store: %v", err)
	}

	// Cold restart over the same filesystem directory must load from disk with 0 derivations.
	mgr2, err := NewDefaultManager(Config{Objects: fsStore, Commits: commits})
	if err != nil {
		t.Fatal(err)
	}
	statsBefore := mgr2.Stats()
	fsnode, err := mgr2.GetFsnode(ctx, c1ID, "/acme/svc")
	if err != nil {
		t.Fatalf("GetFsnode after restart: %v", err)
	}
	if fsnode.TotalFiles != 2 || fsnode.TotalBytes != int64(len("package main\nfunc main(){}\n")+len("# svc\n")) {
		t.Fatalf("unexpected fsnode after restart: %+v", fsnode)
	}
	skel, err := mgr2.GetSkeletonManifest(ctx, c1ID, "/acme/svc")
	if err != nil {
		t.Fatalf("GetSkeletonManifest after restart: %v", err)
	}
	if len(skel.Entries) != 2 {
		t.Fatalf("unexpected skeleton entries after restart: %+v", skel.Entries)
	}
	statsAfter := mgr2.Stats()
	if statsAfter.CommitDerivations != statsBefore.CommitDerivations || statsAfter.TreeDerivations != statsBefore.TreeDerivations {
		t.Fatalf("cold restart re-derived instead of reading disk: before=%+v after=%+v", statsBefore, statsAfter)
	}
}

func TestManagerBackfillDeduplicatesAndHonorsCancel(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	c1 := repo.commit(ctx, "", upsertFile("/acme/app/a.txt", "1", 0o100644))
	c2 := repo.commit(ctx, c1.Id, upsertFile("/acme/app/b.txt", "22", 0o100644))

	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	// Duplicate commit IDs and deriver names are deduplicated cleanly.
	if err := mgr.Backfill(ctx, []string{c1.Id, c1.Id, c2.Id}, []string{FsnodesName, FsnodesName, SkeletonManifestsName}); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if got := mgr.Stats().CommitDerivations; got != 4 {
		t.Fatalf("CommitDerivations = %d, want 4 (2 commits x 2 derivers)", got)
	}

	if err := mgr.Backfill(ctx, []string{c1.Id}, []string{"nonexistent"}); !errors.Is(err, ErrUnknownDeriver) {
		t.Fatalf("Backfill unknown deriver err = %v, want ErrUnknownDeriver", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := mgr.Backfill(canceledCtx, []string{c1.Id}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Backfill canceled err = %v, want context.Canceled", err)
	}
}

func TestManagerDetectsCorruptTreeCycle(t *testing.T) {
	ctx := context.Background()
	objs := newMemObjectStore()
	commits := newMemCommitStore()

	// Synthesize a corrupted cyclic tree: treeA -> treeB -> treeA.
	treeA := "sha256:" + strings.Repeat("1", 64)
	treeB := "sha256:" + strings.Repeat("2", 64)
	nodeA := fmt.Sprintf(`{"version":"gitslice.tree.v1","entries":[{"name":"b","kind":"directory","tree_id":%q}]}`, treeB)
	nodeB := fmt.Sprintf(`{"version":"gitslice.tree.v1","entries":[{"name":"a","kind":"directory","tree_id":%q}]}`, treeA)
	_ = objs.Put(ctx, treestore.Key(treeA), bytes.NewBufferString(nodeA))
	_ = objs.Put(ctx, treestore.Key(treeB), bytes.NewBufferString(nodeB))

	cID := "sha256:" + strings.Repeat("3", 64)
	commits.add(&corev1.Commit{Id: cID, RootTreeId: treeA})

	mgr, err := NewDefaultManager(Config{Objects: objs, Commits: commits})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.DeriveOrGet(ctx, cID, FsnodesName); !errors.Is(err, ErrCycleDetected) {
		t.Fatalf("cyclic fsnodes derivation err = %v, want ErrCycleDetected", err)
	}
	if _, err := mgr.DeriveOrGet(ctx, cID, SkeletonManifestsName); !errors.Is(err, ErrCycleDetected) {
		t.Fatalf("cyclic skeleton derivation err = %v, want ErrCycleDetected", err)
	}
	// Invalid commit ID rejected before touching store.
	if _, err := mgr.DeriveOrGet(ctx, "../bad", FsnodesName); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("invalid commit ID err = %v, want storage.ErrInvalid", err)
	}
}

func TestManagerCloseCancelsAndDrainsDetachedDerivation(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	c1 := repo.commit(ctx, "", upsertFile("/acme/app/a.txt", "hello", 0o100644))

	mgr, err := NewManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	gate := make(chan struct{})
	d := &fakeCustomDeriver{name: "custom", version: 1, tag: "v1", started: started, gate: gate}
	if err := mgr.Register(d); err != nil {
		t.Fatal(err)
	}

	callerCtx, cancelCaller := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, deriveErr := mgr.DeriveOrGet(callerCtx, c1.Id, "custom")
		errCh <- deriveErr
	}()

	<-started
	cancelCaller()
	select {
	case deriveErr := <-errCh:
		if !errors.Is(deriveErr, context.Canceled) {
			t.Fatalf("caller err = %v, want context.Canceled", deriveErr)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled caller did not return promptly")
	}

	// Close must cancel the detached singleflight derivation (even though gate
	// is still open) and return promptly after draining it.
	done := make(chan struct{})
	go func() {
		mgr.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(gate)
		t.Fatal("Manager.Close did not cancel and drain detached derivation")
	}
	// Nothing should have been persisted to object store after cancel.
	key, err := CommitArtifactKey("custom", 1, c1.Id)
	if err != nil {
		t.Fatal(err)
	}
	if repo.objects.hasKey(key) {
		t.Fatalf("canceled derivation wrote object %q", key)
	}
}
