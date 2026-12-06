package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type publishCountingObjectStore struct {
	base treestore.ObjectStore
	gets atomic.Int64
	puts atomic.Int64
}

func (s *publishCountingObjectStore) Put(ctx context.Context, key string, r io.Reader) error {
	s.puts.Add(1)
	return s.base.Put(ctx, key, r)
}

func (s *publishCountingObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.gets.Add(1)
	return s.base.Get(ctx, key, offset, length)
}

func TestPublishPendingCoalescesPathHeadsWithoutIntermediateObjectReads(t *testing.T) {
	t.Parallel()
	ctx, store, objects := newPostgresTestStoreWithObjects(t)
	base := getTestRef(t, ctx, store)

	// Seed a shared directory so /acme/payment/swarm exists before the batch.
	seedBlob, seedHash := upsertTestBlobObject(t, ctx, store, objects, "seed\n")
	seedPS := createDraftPatchset(t, ctx, store, base.CommitId, "/acme/payment/swarm/seed.txt", seedBlob, seedHash)
	if _, err := store.Changesets().Submit(ctx, seedPS.ChangesetId, seedPS.Id); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Changesets().PublishPending(ctx, 16); err != nil || n != 1 {
		t.Fatalf("seed PublishPending = %d, %v; want 1, nil", n, err)
	}
	base = getTestRef(t, ctx, store)

	// Submit 16 disjoint files + 1 mkdir under /acme/payment/swarm.
	const batchCount = 16
	var lastChangesetID, lastPatchsetID string
	createdPaths := make([]string, 0, batchCount)
	for i := 0; i < batchCount; i++ {
		p := fmt.Sprintf("/acme/payment/swarm/agent-%02d.txt", i)
		createdPaths = append(createdPaths, p)
		blobID, hash := upsertTestBlobObject(t, ctx, store, objects, fmt.Sprintf("agent %d\n", i))
		ps := createDraftPatchset(t, ctx, store, base.CommitId, p, blobID, hash)
		if _, err := store.Changesets().Submit(ctx, ps.ChangesetId, ps.Id); err != nil {
			t.Fatalf("Submit(%d): %v", i, err)
		}
		lastChangesetID = ps.ChangesetId
		lastPatchsetID = ps.Id
	}
	mkdirPath := "/acme/payment/swarm/sub"
	mkdirPS := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op:   "mkdir",
		Path: mkdirPath,
	}})
	if _, err := store.Changesets().Submit(ctx, mkdirPS.ChangesetId, mkdirPS.Id); err != nil {
		t.Fatalf("Submit(mkdir): %v", err)
	}
	lastChangesetID = mkdirPS.ChangesetId
	lastPatchsetID = mkdirPS.Id

	// Swap in a fresh counting tree store (cold cache) so we can verify
	// PublishPending only reads the initial base tree ancestors (~4 GETs) and
	// performs ZERO object-store GETs for the 16 intermediate roots.
	counting := &publishCountingObjectStore{base: objects}
	store.SetTreeStore(treestore.New(counting))

	published, err := store.Changesets().PublishPending(ctx, 32)
	if err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	if published != batchCount+1 {
		t.Fatalf("published = %d, want %d", published, batchCount+1)
	}
	// Base tree walk needs at most 4 nodes (/, /acme, /acme/payment, /acme/payment/swarm).
	// Without coalescing, reading 16 intermediate roots would take 16 * 3 = 48+ GETs.
	if got := counting.gets.Load(); got > 6 {
		t.Fatalf("object store Get calls during coalesced publish = %d, want <= 6 (zero intermediate root reads)", got)
	}

	finalRef := getTestRef(t, ctx, store)
	finalCommit, err := store.Repository().GetCommit(ctx, finalRef.CommitId)
	if err != nil {
		t.Fatal(err)
	}

	// Verify directory path_heads match the final root tree and record the last writer.
	for _, dirPath := range []string{"/acme", "/acme/payment", "/acme/payment/swarm", mkdirPath} {
		treeEntry, err := store.Repository().getEntryFromTree(ctx, finalCommit.RootTreeId, dirPath)
		if err != nil {
			t.Fatalf("getEntryFromTree(%s): %v", dirPath, err)
		}
		wantHead := pathHeadFromTreeEntry(*treeEntry)
		var gotFingerprint string
		var gotExists bool
		var gotCSID, gotPSID sqlNullString
		err = store.db.QueryRowContext(ctx, `
			select exists, entry_fingerprint, accepted_changeset_id, accepted_patchset_id
			from path_heads
			where path = $1
		`, dirPath).Scan(&gotExists, &gotFingerprint, &gotCSID, &gotPSID)
		if err != nil {
			t.Fatalf("select path_heads(%s): %v", dirPath, err)
		}
		if !gotExists || gotFingerprint != wantHead.EntryFingerprint {
			t.Fatalf("path_heads(%s) = (exists=%v, fp=%s), want (true, %s)", dirPath, gotExists, gotFingerprint, wantHead.EntryFingerprint)
		}
		if gotCSID.String != lastChangesetID || gotPSID.String != lastPatchsetID {
			t.Fatalf("path_heads(%s) writer = (%s, %s), want (%s, %s)", dirPath, gotCSID.String, gotPSID.String, lastChangesetID, lastPatchsetID)
		}
	}

	// Verify all 16 files exist at HEAD and all 17 webhook events were inserted.
	for _, p := range createdPaths {
		if _, err := store.Repository().GetFile(ctx, finalRef.CommitId, p); err != nil {
			t.Fatalf("GetFile(%s): %v", p, err)
		}
	}
	var eventCount int
	if err := store.db.QueryRowContext(ctx, `
		select count(*)
		from webhook_events
		where kind = $1
	`, string(storage.EventChangesetSubmitted)).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount < batchCount+2 {
		t.Fatalf("submitted webhook_events count = %d, want >= %d", eventCount, batchCount+2)
	}
}

type sqlNullString struct {
	String string
	Valid  bool
}

func (ns *sqlNullString) Scan(value any) error {
	if value == nil {
		ns.String, ns.Valid = "", false
		return nil
	}
	switch v := value.(type) {
	case string:
		ns.String, ns.Valid = v, true
	case []byte:
		ns.String, ns.Valid = string(v), true
	default:
		return fmt.Errorf("unexpected type %T", value)
	}
	return nil
}

func TestConcurrentCreateAndSubmitDisjointFilesSameSlice(t *testing.T) {
	t.Parallel()
	ctx, store, objects := newPostgresTestStoreWithObjects(t)
	base := getTestRef(t, ctx, store)

	// Seed shared parent directory so all 64 workers contend on the same parent path.
	seedBlob, seedHash := upsertTestBlobObject(t, ctx, store, objects, "seed\n")
	seedPS := createDraftPatchset(t, ctx, store, base.CommitId, "/acme/payment/swarm/seed.txt", seedBlob, seedHash)
	if _, err := store.Changesets().Submit(ctx, seedPS.ChangesetId, seedPS.Id); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Changesets().PublishPending(ctx, 16); err != nil || n != 1 {
		t.Fatalf("seed PublishPending = %d, %v; want 1, nil", n, err)
	}
	base = getTestRef(t, ctx, store)

	const workers = 64
	blobIDs := make([]string, workers)
	hashes := make([]string, workers)
	for i := 0; i < workers; i++ {
		blobIDs[i], hashes[i] = upsertTestBlobObject(t, ctx, store, objects, fmt.Sprintf("worker %d payload\n", i))
	}

	var wg sync.WaitGroup
	errs := make([]error, workers)
	numbers := make([]int64, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			filePath := fmt.Sprintf("/acme/payment/swarm/w-%03d.txt", idx)
			cs, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
				AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
				TargetRef:      DefaultTargetRef,
				BaseCommitId:   base.CommitId,
				Title:          fmt.Sprintf("worker %d", idx),
			})
			if err != nil {
				errs[idx] = fmt.Errorf("create: %w", err)
				return
			}
			numbers[idx] = cs.Number
			ps, err := store.Changesets().AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
				BaseCommitId: base.CommitId,
				Author:       "user_alice",
				ChangedPaths: []string{filePath},
				FileEdits: []*corev1.FileEdit{{
					Op:          "upsert",
					Path:        filePath,
					BlobId:      blobIDs[idx],
					ContentHash: hashes[idx],
					Mode:        0o100644,
				}},
				PathBases: []*corev1.PathBase{
					{Path: "/acme", BaseCommitId: base.CommitId, Check: "ancestor_not_file"},
					{Path: "/acme/payment", BaseCommitId: base.CommitId, Check: "ancestor_not_file"},
					{Path: "/acme/payment/swarm", BaseCommitId: base.CommitId, Check: "ancestor_not_file"},
					{Path: filePath, BaseCommitId: base.CommitId, Exists: false, EntryFingerprint: MissingEntryFingerprint()},
				},
				ReadSet:  []*corev1.PathSetEntry{{Path: filePath}},
				WriteSet: []*corev1.PathSetEntry{{Path: filePath}},
				Kind:     "manual",
			})
			if err != nil {
				errs[idx] = fmt.Errorf("add patchset: %w", err)
				return
			}
			if _, err := store.Changesets().Submit(ctx, cs.Id, ps.Id); err != nil {
				errs[idx] = fmt.Errorf("submit: %w", err)
				return
			}
		}(i)
	}
	close(start)
	wg.Wait()

	seenNum := make(map[int64]bool, workers)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
		if seenNum[numbers[i]] {
			t.Fatalf("duplicate changeset number %d", numbers[i])
		}
		seenNum[numbers[i]] = true
	}

	totalPublished := 0
	for {
		n, err := store.Changesets().PublishPending(ctx, 128)
		if err != nil {
			t.Fatalf("PublishPending: %v", err)
		}
		totalPublished += n
		if n == 0 {
			break
		}
	}
	if totalPublished != workers {
		t.Fatalf("totalPublished = %d, want %d", totalPublished, workers)
	}

	finalRef := getTestRef(t, ctx, store)
	for i := 0; i < workers; i++ {
		p := fmt.Sprintf("/acme/payment/swarm/w-%03d.txt", i)
		if _, err := store.Repository().GetFile(ctx, finalRef.CommitId, p); err != nil {
			t.Fatalf("GetFile(%s): %v", p, err)
		}
	}
}

func TestConcurrentChildUpsertAndParentDeleteSerializeSafely(t *testing.T) {
	t.Parallel()
	ctx, store, objects := newPostgresTestStoreWithObjects(t)

	for round := 0; round < 5; round++ {
		base := getTestRef(t, ctx, store)
		dirPath := fmt.Sprintf("/acme/payment/race-%d", round)
		seedPath := dirPath + "/seed.txt"
		seedBlob, seedHash := upsertTestBlobObject(t, ctx, store, objects, fmt.Sprintf("seed %d\n", round))
		seedPS := createDraftPatchset(t, ctx, store, base.CommitId, seedPath, seedBlob, seedHash)
		if _, err := store.Changesets().Submit(ctx, seedPS.ChangesetId, seedPS.Id); err != nil {
			t.Fatal(err)
		}
		if n, err := store.Changesets().PublishPending(ctx, 16); err != nil || n != 1 {
			t.Fatalf("round %d seed publish = %d, %v", round, n, err)
		}
		base = getTestRef(t, ctx, store)
		baseCommit, err := store.Repository().GetCommit(ctx, base.CommitId)
		if err != nil {
			t.Fatal(err)
		}
		dirEntry, err := store.Repository().getEntryFromTree(ctx, baseCommit.RootTreeId, dirPath)
		if err != nil {
			t.Fatal(err)
		}
		dirHead := pathHeadFromTreeEntry(*dirEntry)

		childPath := dirPath + "/child.txt"
		childBlob, childHash := upsertTestBlobObject(t, ctx, store, objects, fmt.Sprintf("child %d\n", round))
		childCS, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
			AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
			TargetRef:      DefaultTargetRef,
			BaseCommitId:   base.CommitId,
			Title:          "child upsert",
		})
		if err != nil {
			t.Fatal(err)
		}
		childPS, err := store.Changesets().AddPatchset(ctx, childCS.Id, "", &corev1.Patchset{
			BaseCommitId: base.CommitId,
			Author:       "user_alice",
			ChangedPaths: []string{childPath},
			FileEdits: []*corev1.FileEdit{{
				Op:          "upsert",
				Path:        childPath,
				BlobId:      childBlob,
				ContentHash: childHash,
				Mode:        0o100644,
			}},
			PathBases: []*corev1.PathBase{
				{Path: "/acme", BaseCommitId: base.CommitId, Check: "ancestor_not_file"},
				{Path: "/acme/payment", BaseCommitId: base.CommitId, Check: "ancestor_not_file"},
				{Path: dirPath, BaseCommitId: base.CommitId, Check: "ancestor_dir_exists"},
				{Path: childPath, BaseCommitId: base.CommitId, Exists: false, EntryFingerprint: MissingEntryFingerprint()},
			},
			ReadSet:  []*corev1.PathSetEntry{{Path: childPath}},
			WriteSet: []*corev1.PathSetEntry{{Path: childPath}},
			Kind:     "manual",
		})
		if err != nil {
			t.Fatal(err)
		}

		delCS, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
			AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
			TargetRef:      DefaultTargetRef,
			BaseCommitId:   base.CommitId,
			Title:          "dir delete",
		})
		if err != nil {
			t.Fatal(err)
		}
		delPS, err := store.Changesets().AddPatchset(ctx, delCS.Id, "", &corev1.Patchset{
			BaseCommitId: base.CommitId,
			Author:       "user_alice",
			ChangedPaths: []string{dirPath},
			FileEdits:    []*corev1.FileEdit{{Op: "delete", Path: dirPath}},
			PathBases: []*corev1.PathBase{{
				Path:             dirPath,
				BaseCommitId:     base.CommitId,
				Exists:           true,
				EntryFingerprint: dirHead.EntryFingerprint,
			}},
			ReadSet:  []*corev1.PathSetEntry{{Path: dirPath}},
			WriteSet: []*corev1.PathSetEntry{{Path: dirPath}},
			Kind:     "manual",
		})
		if err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var childErr, delErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, childErr = store.Changesets().Submit(ctx, childCS.Id, childPS.Id)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, delErr = store.Changesets().Submit(ctx, delCS.Id, delPS.Id)
		}()
		close(start)
		wg.Wait()

		// At least one must succeed, and if delete succeeded first, child MUST be blocked.
		if childErr != nil {
			if _, ok := storage.SubmitBlockCodeOf(childErr); !ok && !errors.Is(childErr, ErrConflict) {
				t.Fatalf("round %d unexpected childErr = %v", round, childErr)
			}
		}
		if delErr != nil {
			if _, ok := storage.SubmitBlockCodeOf(delErr); !ok && !errors.Is(delErr, ErrConflict) {
				t.Fatalf("round %d unexpected delErr = %v", round, delErr)
			}
		}
		if childErr != nil && delErr != nil {
			t.Fatalf("round %d both failed: child=%v del=%v", round, childErr, delErr)
		}

		for {
			n, err := store.Changesets().PublishPending(ctx, 16)
			if err != nil {
				t.Fatalf("round %d PublishPending: %v", round, err)
			}
			if n == 0 {
				break
			}
		}

		// Verify path_heads matches the final HEAD tree for both dirPath and childPath.
		finalRef := getTestRef(t, ctx, store)
		finalCommit, err := store.Repository().GetCommit(ctx, finalRef.CommitId)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{dirPath, childPath} {
			treeEntry, treeErr := store.Repository().getEntryFromTree(ctx, finalCommit.RootTreeId, p)
			wantExists := treeErr == nil
			if treeErr != nil && !errors.Is(treeErr, ErrNotFound) {
				t.Fatalf("round %d getEntryFromTree(%s): %v", round, p, treeErr)
			}
			var gotExists bool
			if err := store.db.QueryRowContext(ctx, `select exists from path_heads where path = $1`, p).Scan(&gotExists); err != nil {
				t.Fatalf("round %d path_heads(%s): %v", round, p, err)
			}
			if gotExists != wantExists {
				t.Fatalf("round %d path_heads(%s).exists = %v, tree exists = %v (entry=%v)", round, p, gotExists, wantExists, treeEntry)
			}
		}
	}
}
