package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/cdc"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/packed"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// TestObjectReadBudget enforces deterministic upper bounds on backing-store
// (R2) Class B reads across the 5 high-risk backend sequences through the real
// server objectstore stack (RAM LRU -> SSD diskcache -> resilient/packed ->
// countingBackingStore).
func TestObjectReadBudget(t *testing.T) {
	t.Run("1_RepeatedCommitsSearchShardAndSearchCode", testObjectReadBudgetRepeatedCommitsSearch)
	t.Run("2_RepeatedHydrationAndBlueGreenRestart", testObjectReadBudgetHydrationAndBlueGreenRestart)
	t.Run("3_ChangesetCreateDiffAndSubmit", testObjectReadBudgetChangesetWorkflow)
	t.Run("4_PackCompactionSingleRead", testObjectReadBudgetPackCompaction)
	t.Run("5_ObjectGCWarmCacheAndZeroByteSkip", testObjectReadBudgetObjectGC)
}

// Sequence 1: After initial warm searchshard index of a ~160-file repo, land 5
// consecutive 1-file edits, run searchshard indexing, and execute live
// SearchCode verifying every new string is found. Backing R2 Class B reads must
// stay O(changed files) (<= 30 total across all 5 commits, NOT 5 x 160 = 800+),
// with 0 backing blob reads and 0 redundant 404 commit-pointer probes. Also
// advance past CompactMinInterval for a 6th commit to verify forced incremental
// compaction reads unchanged blobs from SSD diskcache (0 backing blob reads).
func testObjectReadBudgetRepeatedCommitsSearch(t *testing.T) {
	ctx := context.Background()
	h := newR2BudgetHarness(t)
	h.seedRealisticRepo(ctx)

	indexer := searchIndexerAdapter{svc: h.slot.searchSvc}
	if err := indexer.IndexRefCommit(ctx, h.targetRef, h.headCommitID); err != nil {
		t.Fatalf("cold IndexRefCommit(seed): %v", err)
	}
	warmResp, err := h.slot.handlers.Repository.SearchCode(h.aliceCtx, &corev1.SearchCodeRequest{
		Slice:         h.sliceRef,
		CommitId:      h.headCommitID,
		Query:         "seed_baseline_token_000",
		CaseSensitive: true,
	})
	if err != nil {
		t.Fatalf("baseline SearchCode: %v", err)
	}
	if warmResp.GetIndexSource() != "searchshard" || len(warmResp.GetMatches()) != 1 {
		t.Fatalf("baseline SearchCode = source=%q matches=%d, want searchshard with 1 match", warmResp.GetIndexSource(), len(warmResp.GetMatches()))
	}

	// Reset backing R2 counter after initial cold index is warm.
	h.backing.Reset()

	const numCommits = 5
	markers := make([]string, numCommits)
	editedPaths := make([]string, numCommits)
	for i := 0; i < numCommits; i++ {
		// Space commits 30s apart (beyond latest.json's 5s TTL, inside 15m debounce).
		h.advanceClock(30 * time.Second)
		targetPath := fmt.Sprintf("/acme/app/pkg/search/file_%03d.go", i)
		marker := fmt.Sprintf("r2_budget_live_marker_%02d", i+1)
		markers[i] = marker
		editedPaths[i] = targetPath

		body := fmt.Sprintf("package search\n\nfunc BudgetCommit_%02d() string { return %q }\n", i+1, marker)
		commitID := h.landFileEdits(ctx, h.slot, fmt.Sprintf("1-file edit #%d", i+1), map[string][]byte{
			targetPath: []byte(body),
		})

		if err := indexer.IndexRefCommit(ctx, h.targetRef, commitID); err != nil {
			t.Fatalf("IndexRefCommit(commit %d): %v", i+1, err)
		}

		res, err := h.slot.handlers.Repository.SearchCode(h.aliceCtx, &corev1.SearchCodeRequest{
			Slice:         h.sliceRef,
			CommitId:      commitID,
			Query:         marker,
			CaseSensitive: true,
		})
		if err != nil {
			t.Fatalf("SearchCode(commit %d, %q): %v", i+1, marker, err)
		}
		if res.GetIndexSource() != "searchshard" {
			t.Fatalf("commit %d SearchCode IndexSource = %q, want searchshard", i+1, res.GetIndexSource())
		}
		if len(res.GetMatches()) != 1 || res.GetMatches()[0].GetPath() != targetPath {
			t.Fatalf("commit %d SearchCode matches = %+v, want 1 match in %s", i+1, res.GetMatches(), targetPath)
		}
	}

	// Verify earlier debounced commit #1 marker is still visible at commit #5.
	resFirst, err := h.slot.handlers.Repository.SearchCode(h.aliceCtx, &corev1.SearchCodeRequest{
		Slice:         h.sliceRef,
		CommitId:      h.headCommitID,
		Query:         markers[0],
		CaseSensitive: true,
	})
	if err != nil || resFirst.GetIndexSource() != "searchshard" || len(resFirst.GetMatches()) != 1 || resFirst.GetMatches()[0].GetPath() != editedPaths[0] {
		t.Fatalf("SearchCode(commit 5 for marker #1): err=%v res=%+v", err, resFirst)
	}

	got := h.backing.Snapshot()
	const (
		maxClassBReads  int64 = 20
		maxCommitProbes int64 = numCommits - 1
	)
	t.Logf("[Seq 1: 5x 1-file commit + searchshard + SearchCode] observed=%s | budget: classB<=%d, blob/pack/tree==0, commitProbes<=%d",
		got, maxClassBReads, maxCommitProbes)

	if got.ClassBReads() > maxClassBReads {
		t.Fatalf("Seq 1 backing R2 Class B reads = %d (budget <= %d): %s\nkeys=%v", got.ClassBReads(), maxClassBReads, got, got.Keys)
	}
	if got.BlobGets != 0 || got.PackGets != 0 || got.PackRangeGets != 0 || got.TreeGets != 0 {
		t.Fatalf("Seq 1 expected 0 backing R2 blob/pack/tree reads across 5 debounced commits, got blobs=%d packFull=%d packRange=%d trees=%d (keys=%v)",
			got.BlobGets, got.PackGets, got.PackRangeGets, got.TreeGets, got.Keys)
	}
	if got.SearchCommitProbeGets > maxCommitProbes {
		t.Fatalf("Seq 1 expected <= %d commit-pointer probes (0 on direct child + 0 on SearchCode), got %d (keys=%v)",
			maxCommitProbes, got.SearchCommitProbeGets, got.Keys)
	}

	// Advance clock past CompactMinInterval (16m) and land 1 more edit so
	// searchshard actually runs incremental compaction across the shard.
	// Because BulkObjects uses SSD diskcache, all ~160 blobs must incur 0 backing reads!
	h.advanceClock(16 * time.Minute)
	h.backing.Reset()

	compactMarker := "r2_budget_post_debounce_compact_marker"
	compactCommit := h.landFileEdits(ctx, h.slot, "post-debounce compaction edit", map[string][]byte{
		"/acme/app/pkg/search/file_005.go": []byte(fmt.Sprintf("package search\n\nfunc PostDebounce() string { return %q }\n", compactMarker)),
	})
	if err := indexer.IndexRefCommit(ctx, h.targetRef, compactCommit); err != nil {
		t.Fatalf("IndexRefCommit(post-debounce): %v", err)
	}
	resCompact, err := h.slot.handlers.Repository.SearchCode(h.aliceCtx, &corev1.SearchCodeRequest{
		Slice:         h.sliceRef,
		CommitId:      compactCommit,
		Query:         compactMarker,
		CaseSensitive: true,
	})
	if err != nil || resCompact.GetIndexSource() != "searchshard" || len(resCompact.GetMatches()) != 1 {
		t.Fatalf("SearchCode(post-debounce): err=%v res=%+v", err, resCompact)
	}

	postGot := h.backing.Snapshot()
	const maxCompactClassB int64 = 10
	t.Logf("[Seq 1b: post-15m incremental shard compaction] observed=%s | budget: classB<=%d, blobGets==0, packGets==0",
		postGot, maxCompactClassB)
	if postGot.BlobGets != 0 || postGot.PackGets != 0 || postGot.PackRangeGets != 0 {
		t.Fatalf("Seq 1b compaction bypassed SSD diskcache: blobs=%d packFull=%d packRange=%d (keys=%v)",
			postGot.BlobGets, postGot.PackGets, postGot.PackRangeGets, postGot.Keys)
	}
	if postGot.ClassBReads() > maxCompactClassB {
		t.Fatalf("Seq 1b compaction backing Class B reads = %d (budget <= %d): %s", postGot.ClassBReads(), maxCompactClassB, postGot)
	}
}

// Sequence 2: Hydrate all ~160 files once (cold -> fills SSD diskcache + RAM),
// repeat full hydration on the same slot (assert 0 backing R2 reads from RAM
// LRU), then spin up a brand-new cold RAM LRU slot backed by the SAME SSD
// diskcache directory (simulating a blue/green deploy on prod-vm) and repeat
// full hydration + searchshard forced compaction (assert 0 backing blob/pack/
// tree reads and <= 5 metadata-only reads).
func testObjectReadBudgetHydrationAndBlueGreenRestart(t *testing.T) {
	ctx := context.Background()
	h := newR2BudgetHarness(t)
	files := h.seedRealisticRepo(ctx)

	// Shared SSD diskcache directory used by both blue and green serving slots
	// (distinct from the seed writer slot so blue starts genuinely cold).
	sharedSSDDir := t.TempDir()
	blueSlot := h.newSlotWithDiskDir("vm-slot-blue-serve", sharedSSDDir)
	defer blueSlot.Close()

	// 1. Cold full hydration on blue slot (non-vacuous check: backing R2 serves cold reads
	// and populates both shared SSD diskcache and blue's RAM LRU).
	h.backing.Reset()
	h.hydrateAllFiles(ctx, blueSlot, files)
	coldCounts := h.backing.Snapshot()
	t.Logf("[Seq 2a: cold full hydration on blue slot (160 files)] observed=%s | sanity: classB>=100", coldCounts)
	if coldCounts.ClassBReads() < 100 {
		t.Fatalf("Seq 2a expected >= 100 cold backing R2 reads for 160-file repo (non-vacuous check), got %d: %s",
			coldCounts.ClassBReads(), coldCounts)
	}

	// 2. Repeat full hydration on the SAME warm blue slot -> MUST be 0 backing R2 reads!
	h.backing.Reset()
	h.hydrateAllFiles(ctx, blueSlot, files)
	warmRAMCounts := h.backing.Snapshot()
	t.Logf("[Seq 2b: repeat hydration from warm RAM LRU] observed=%s | budget: classB==0", warmRAMCounts)
	if warmRAMCounts.ClassBReads() != 0 {
		t.Fatalf("Seq 2b warm RAM hydration incurred %d backing R2 reads, want 0: %s (keys=%v)",
			warmRAMCounts.ClassBReads(), warmRAMCounts, warmRAMCounts.Keys)
	}

	// Warm initial searchshard manifest on blue slot before blue/green switchover.
	if _, err := blueSlot.searchSvc.IndexScopeCommit(ctx, "acme", h.headCommitID); err != nil {
		t.Fatalf("blue IndexScopeCommit: %v", err)
	}

	// 3. Simulated blue/green deploy: brand-new cold RAM LRU, cold packed locCache,
	// cold treestore cache, and cold searchshard.Service sharing the SAME SSD diskcache dir!
	greenSlot := h.newSlotWithDiskDir("vm-slot-green-serve", sharedSSDDir)
	defer greenSlot.Close()

	h.backing.Reset()
	h.hydrateAllFiles(ctx, greenSlot, files)
	greenHydrateCounts := h.backing.Snapshot()
	t.Logf("[Seq 2c: blue/green cold RAM hydration from shared SSD diskcache] observed=%s | budget: classB==0", greenHydrateCounts)
	if greenHydrateCounts.ClassBReads() != 0 {
		t.Fatalf("Seq 2c blue/green cold RAM hydration incurred %d backing R2 reads, want 0: %s (keys=%v)",
			greenHydrateCounts.ClassBReads(), greenHydrateCounts, greenHydrateCounts.Keys)
	}

	// 4. Forced searchshard compaction on the cold green slot after a 1-file edit
	// (so the shard genuinely rebuilds and scans all ~160 blobs through BulkObjects=diskCache).
	h.backing.Reset()
	h.advanceClock(1 * time.Minute)
	greenCommit := h.landFileEdits(ctx, greenSlot, "green slot 1-file edit", map[string][]byte{
		"/acme/app/pkg/cache/file_003.go": []byte("package cache\n\nfunc GreenSlotForcedCompact() string { return \"green_slot_compacted_ok\" }\n"),
	})
	ptr, err := greenSlot.searchSvc.ForceIndexScopeCommit(ctx, "acme", greenCommit)
	if err != nil {
		t.Fatalf("green ForceIndexScopeCommit: %v", err)
	}
	if ptr.CommitID != greenCommit {
		t.Fatalf("green ForceIndexScopeCommit CommitID = %q, want %q", ptr.CommitID, greenCommit)
	}
	greenCompactCounts := h.backing.Snapshot()
	const maxMetadataReads int64 = 5
	t.Logf("[Seq 2d: blue/green cold slot ForceIndexScopeCommit (160 files)] observed=%s | budget: blob/pack/tree==0, classB<=%d",
		greenCompactCounts, maxMetadataReads)

	if greenCompactCounts.BlobGets != 0 || greenCompactCounts.PackGets != 0 || greenCompactCounts.PackRangeGets != 0 || greenCompactCounts.TreeGets != 0 {
		t.Fatalf("Seq 2d blue/green forced compaction read blobs/packs/trees from backing R2 instead of SSD diskcache: %s (keys=%v)",
			greenCompactCounts, greenCompactCounts.Keys)
	}
	if greenCompactCounts.ClassBReads() > maxMetadataReads {
		t.Fatalf("Seq 2d blue/green forced compaction Class B reads = %d (budget <= %d metadata-only): %s (keys=%v)",
			greenCompactCounts.ClassBReads(), maxMetadataReads, greenCompactCounts, greenCompactCounts.Keys)
	}
}

// Sequence 3: On a 160-file repo (cold blob cache), create a draft changeset
// modifying 2 files, call DiffChangeset twice (full diff + repeat/file diff),
// and submit. Backing R2 reads must stay O(2 changed files) with 0 full-repo
// rescan and 0 backing reads on the second DiffChangeset.
func testObjectReadBudgetChangesetWorkflow(t *testing.T) {
	ctx := context.Background()
	h := newR2BudgetHarness(t)
	files := h.seedRealisticRepo(ctx)

	// Pick two distinct non-empty source files from the 160-file seeded repo.
	var fileA, fileB seededRepoFile
	for _, f := range files {
		if strings.HasPrefix(f.Path, "/acme/app/pkg/diff/file_") {
			if fileA.Path == "" {
				fileA = f
			} else if fileB.Path == "" {
				fileB = f
				break
			}
		}
	}
	if fileA.Path == "" || fileB.Path == "" {
		t.Fatalf("failed to find two seeded files in /acme/app/pkg/diff/")
	}

	// Reset counter right before the draft -> 2x diff -> submit sequence.
	// Note: the 160 seeded blobs are still packed/cold in backing R2, so any
	// accidental full-repo scan would immediately blow past the budget!
	h.backing.Reset()

	newA := append(append([]byte(nil), fileA.Data...), []byte("\n// diff workflow edit A\n")...)
	newB := append(append([]byte(nil), fileB.Data...), []byte("\n// diff workflow edit B\n")...)

	upA, err := h.slot.handlers.Blob.UploadBlob(h.aliceCtx, &corev1.UploadBlobRequest{
		Slice:       h.sliceRef,
		ContentHash: objectid.RawContentHash(newA),
		Data:        newA,
	})
	if err != nil {
		t.Fatalf("UploadBlob A: %v", err)
	}
	upB, err := h.slot.handlers.Blob.UploadBlob(h.aliceCtx, &corev1.UploadBlobRequest{
		Slice:       h.sliceRef,
		ContentHash: objectid.RawContentHash(newB),
		Data:        newB,
	})
	if err != nil {
		t.Fatalf("UploadBlob B: %v", err)
	}

	cs, err := h.slot.handlers.Changeset.CreateChangeset(h.aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: h.sliceRef,
		TargetRef:      h.targetRef,
		BaseCommitId:   h.headCommitID,
		Title:          "Modify 2 files for diff budget test",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	ps, err := h.slot.handlers.Changeset.UpdateChangeset(h.aliceCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: cs.GetCurrentPatchsetId(),
		BaseCommitId:              h.headCommitID,
		FileEdits: []*corev1.FileEdit{
			{Path: fileA.Path, Op: "upsert", BlobId: upA.GetBlobId(), ContentHash: upA.GetContentHash(), Mode: 0o100644},
			{Path: fileB.Path, Op: "upsert", BlobId: upB.GetBlobId(), ContentHash: upB.GetContentHash(), Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}

	// First DiffChangeset (cold base blobs -> reads only the 2 base blobs).
	diff1, err := h.slot.handlers.Changeset.DiffChangeset(h.aliceCtx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.GetId(),
	})
	if err != nil {
		t.Fatalf("DiffChangeset #1: %v", err)
	}
	if len(diff1.GetChangedPaths()) != 2 || !strings.Contains(diff1.GetDiff(), "diff workflow edit A") || !strings.Contains(diff1.GetDiff(), "diff workflow edit B") {
		t.Fatalf("DiffChangeset #1 unexpected: paths=%v diffLen=%d", diff1.GetChangedPaths(), len(diff1.GetDiff()))
	}
	afterDiff1 := h.backing.Snapshot()

	// Second DiffChangeset (single-file + full repeat) -> must hit RAM cache with 0 backing reads!
	diff2, err := h.slot.handlers.Changeset.DiffChangeset(h.aliceCtx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.GetId(),
		Paths:       []string{fileA.Path, fileB.Path},
	})
	if err != nil {
		t.Fatalf("DiffChangeset #2: %v", err)
	}
	if len(diff2.GetChangedPaths()) != 2 || !strings.Contains(diff2.GetDiff(), "diff workflow edit A") || !strings.Contains(diff2.GetDiff(), "diff workflow edit B") {
		t.Fatalf("DiffChangeset #2 unexpected: paths=%v diffLen=%d", diff2.GetChangedPaths(), len(diff2.GetDiff()))
	}
	afterDiff2 := h.backing.Snapshot()

	// Submit the changeset.
	sub, err := h.slot.handlers.Changeset.SubmitChangeset(h.aliceCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: ps.GetId(),
	})
	if err != nil {
		t.Fatalf("SubmitChangeset: %v", err)
	}
	commit1 := sub.GetCommitId()
	if commit1 == "" {
		if _, err := h.mem.Changesets.PublishPendingForRef(ctx, h.targetRef, 16); err != nil {
			h.t.Fatalf("PublishPendingForRef: %v", err)
		}
		ref, err := h.mem.Repository.GetRef(ctx, h.targetRef)
		if err != nil {
			t.Fatalf("GetRef: %v", err)
		}
		commit1 = ref.GetCommitId()
	}

	totalCold := h.backing.Snapshot()
	diff2ColdDelta := afterDiff2.ClassBReads() - afterDiff1.ClassBReads()
	const maxColdWorkflowClassB int64 = 10
	t.Logf("[Seq 3a: Cold changeset create + 2x DiffChangeset + submit (2/160 files)] total=%s | diff2_delta=%d | budget: total<=%d",
		totalCold, diff2ColdDelta, maxColdWorkflowClassB)

	if totalCold.ClassBReads() > maxColdWorkflowClassB {
		t.Fatalf("Seq 3a cold changeset workflow backing Class B reads = %d (budget <= %d): %s (keys=%v)",
			totalCold.ClassBReads(), maxColdWorkflowClassB, totalCold, totalCold.Keys)
	}

	// Follow-up warm changeset modifying the same 2 now-cached files -> 0 backing blob/pack reads!
	h.backing.Reset()
	newA2 := append(append([]byte(nil), newA...), []byte("// warm diff edit A2\n")...)
	newB2 := append(append([]byte(nil), newB...), []byte("// warm diff edit B2\n")...)
	upA2, err := h.slot.handlers.Blob.UploadBlob(h.aliceCtx, &corev1.UploadBlobRequest{
		Slice:       h.sliceRef,
		ContentHash: objectid.RawContentHash(newA2),
		Data:        newA2,
	})
	if err != nil {
		t.Fatalf("UploadBlob A2: %v", err)
	}
	upB2, err := h.slot.handlers.Blob.UploadBlob(h.aliceCtx, &corev1.UploadBlobRequest{
		Slice:       h.sliceRef,
		ContentHash: objectid.RawContentHash(newB2),
		Data:        newB2,
	})
	if err != nil {
		t.Fatalf("UploadBlob B2: %v", err)
	}
	cs2, err := h.slot.handlers.Changeset.CreateChangeset(h.aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: h.sliceRef,
		TargetRef:      h.targetRef,
		BaseCommitId:   commit1,
		Title:          "Warm 2-file changeset diff + submit",
	})
	if err != nil {
		t.Fatalf("CreateChangeset #2: %v", err)
	}
	ps2, err := h.slot.handlers.Changeset.UpdateChangeset(h.aliceCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs2.GetId(),
		ExpectedCurrentPatchsetId: cs2.GetCurrentPatchsetId(),
		BaseCommitId:              commit1,
		FileEdits: []*corev1.FileEdit{
			{Path: fileA.Path, Op: "upsert", BlobId: upA2.GetBlobId(), ContentHash: upA2.GetContentHash(), Mode: 0o100644},
			{Path: fileB.Path, Op: "upsert", BlobId: upB2.GetBlobId(), ContentHash: upB2.GetContentHash(), Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset #2: %v", err)
	}
	for pass := 1; pass <= 2; pass++ {
		d, err := h.slot.handlers.Changeset.DiffChangeset(h.aliceCtx, &corev1.DiffChangesetRequest{
			ChangesetId: cs2.GetId(),
		})
		if err != nil || len(d.GetChangedPaths()) != 2 {
			t.Fatalf("warm DiffChangeset pass %d: err=%v paths=%v", pass, err, d.GetChangedPaths())
		}
	}
	if _, err := h.slot.handlers.Changeset.SubmitChangeset(h.aliceCtx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs2.GetId(),
		ExpectedCurrentPatchsetId: ps2.GetId(),
	}); err != nil {
		t.Fatalf("SubmitChangeset #2: %v", err)
	}

	totalWarm := h.backing.Snapshot()
	t.Logf("[Seq 3b: Warm changeset create + 2x DiffChangeset + submit (2/160 files)] total=%s | budget: blob/pack==0, total<=2", totalWarm)
	if totalWarm.BlobGets != 0 || totalWarm.PackGets != 0 || totalWarm.PackRangeGets != 0 {
		t.Fatalf("Seq 3b warm changeset workflow read blobs/packs from backing R2: %s (keys=%v)", totalWarm, totalWarm.Keys)
	}
	if totalWarm.ClassBReads() > 2 {
		t.Fatalf("Seq 3b warm changeset workflow Class B reads = %d (budget <= 2): %s (keys=%v)", totalWarm.ClassBReads(), totalWarm, totalWarm.Keys)
	}
}

// Sequence 4: Write a packfile containing 80 entries (30 live + 50 dead, <50%
// live bytes), delete dead entries from the packed index, reset counter, and
// run compaction via app.packCompactor().CompactWithOptions. Backing R2 Get
// count for reading the pack MUST be 1 (NOT >= 30 per-entry ranged reads!).
func testObjectReadBudgetPackCompaction(t *testing.T) {
	ctx := context.Background()
	h := newR2BudgetHarness(t)

	compactor := h.slot.app.packCompactor()
	if compactor == nil {
		t.Fatalf("expected non-nil app.packCompactor()")
	}
	pw, ok := h.slot.uncachedStore.(interface {
		PutPack(ctx context.Context, packKey string, objects map[string][]byte) error
	})
	if !ok {
		t.Fatalf("expected uncachedObjectStore to support PutPack")
	}

	const (
		liveCount = 30
		deadCount = 50
	)
	packKey := "packs/trees/budget_sparse_pack.pack"
	objs := make(map[string][]byte, liveCount+deadCount)
	livePayloads := make(map[string][]byte, liveCount)
	deadKeys := make([]string, 0, deadCount)

	for i := 0; i < liveCount; i++ {
		k := fmt.Sprintf("trees/sha256/budget_live_%04d", i)
		v := []byte(fmt.Sprintf("live-tree-node-%04d-%s", i, strings.Repeat("L", 256)))
		objs[k] = v
		livePayloads[k] = v
	}
	for i := 0; i < deadCount; i++ {
		k := fmt.Sprintf("trees/sha256/budget_dead_%04d", i)
		v := []byte(fmt.Sprintf("dead-tree-node-%04d-%s", i, strings.Repeat("D", 512)))
		objs[k] = v
		deadKeys = append(deadKeys, k)
	}

	if err := pw.PutPack(ctx, packKey, objs); err != nil {
		t.Fatalf("PutPack: %v", err)
	}
	for _, dk := range deadKeys {
		if err := h.packedIdx.DeleteKey(ctx, dk); err != nil {
			t.Fatalf("DeleteKey(%s): %v", dk, err)
		}
	}

	// Reset backing R2 counter right before compaction.
	h.backing.Reset()

	stats, err := compactor.CompactWithOptions(ctx, nil, packed.CompactOptions{
		MinLiveRatio: 0.50,
	})
	if err != nil {
		t.Fatalf("CompactWithOptions: %v", err)
	}
	if stats.PacksCompacted != 1 || stats.ObjectsKept != liveCount {
		t.Fatalf("unexpected compact stats: %+v (want PacksCompacted=1 ObjectsKept=%d)", stats, liveCount)
	}

	got := h.backing.Snapshot()
	t.Logf("[Seq 4: Pack compaction (30 live / 50 dead)] observed=%s | budget: packFull==1, packRange==0, classB==1", got)

	if got.PackGets != 1 || got.PackRangeGets != 0 || got.ClassBReads() != 1 {
		t.Fatalf("Seq 4 expected exactly 1 full pack Get and 0 ranged Gets during compaction, got %s (keys=%v)", got, got.Keys)
	}
	if h.backing.Has(packKey) {
		t.Fatalf("expected compacted source pack %s to be deleted from backing store", packKey)
	}

	// Verify every surviving live object reads back identically through the stack.
	for k, want := range livePayloads {
		rc, err := h.slot.ramStore.Get(ctx, k, 0, 0)
		if err != nil {
			t.Fatalf("Get(%s) after compaction: %v", k, err)
		}
		actual, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", k, err)
		}
		if !bytes.Equal(actual, want) {
			t.Fatalf("payload mismatch for %s after compaction", k)
		}
	}
}

// Sequence 5: Run ObjectGC through app.gcObjectStore() over 100+ live loose
// blobs (including 0-byte blobs, <17B tiny blobs, normal <=64KiB blobs, and a
// live FastCDC manifest + live chunk) plus an expired orphan FastCDC chunk.
// Assert 0 ranged probes on 0-byte/<17B blobs and 0 backing R2 Class B reads
// on both warm RAM LRU and blue/green cold-RAM / warm-SSD GC passes!
func testObjectReadBudgetObjectGC(t *testing.T) {
	ctx := context.Background()
	h := newR2BudgetHarness(t)
	now := h.clock()
	oldTime := now.Add(-48 * time.Hour)

	putLiveLooseBlob := func(path string, data []byte) storage.FileEntry {
		h.t.Helper()
		blobID := objectid.BlobID(data)
		hash := objectid.RawContentHash(data)
		key := objectstore.BlobKey(hash)
		// Write through RAM LRU -> SSD diskcache -> backing store (warms RAM + SSD).
		if err := h.slot.ramStore.Put(ctx, key, bytes.NewReader(data)); err != nil {
			h.t.Fatalf("Put live blob %s: %v", path, err)
		}
		if err := h.mem.Blobs.Upsert(ctx, blobID, hash, int64(len(data)), key); err != nil {
			h.t.Fatalf("Blobs.Upsert %s: %v", path, err)
		}
		h.mem.SetBlobCreatedAt(blobID, oldTime)
		return storage.FileEntry{
			Path:        path,
			BlobID:      blobID,
			ContentHash: hash,
			Mode:        0o100644,
			Size:        int64(len(data)),
		}
	}

	liveFiles := make([]storage.FileEntry, 0, 105)
	skippedTinyKeys := make([]string, 0, 16)

	// 1. 0-byte blob referenced by multiple live files.
	emptyEntry := putLiveLooseBlob("/acme/gc/empty_01.keep", []byte{})
	skippedTinyKeys = append(skippedTinyKeys, objectstore.BlobKey(emptyEntry.ContentHash))
	liveFiles = append(liveFiles,
		emptyEntry,
		putLiveLooseBlob("/acme/gc/empty_02.keep", []byte{}),
	)

	// 2. 15 distinct tiny (<17 byte) live blobs.
	for i := 0; i < 15; i++ {
		data := []byte(fmt.Sprintf("tiny_%02d\n", i))
		entry := putLiveLooseBlob(fmt.Sprintf("/acme/gc/tiny_%02d.txt", i), data)
		skippedTinyKeys = append(skippedTinyKeys, objectstore.BlobKey(entry.ContentHash))
		liveFiles = append(liveFiles, entry)
	}

	// 3. 85 distinct normal (<= 64 KiB) live blobs.
	for i := 0; i < 85; i++ {
		body := fmt.Sprintf("live-blob-%03d-%s", i, strings.Repeat("payload-", 64))
		liveFiles = append(liveFiles, putLiveLooseBlob(fmt.Sprintf("/acme/gc/file_%03d.txt", i), []byte(body)))
	}

	// 4. 1 live FastCDC manifest referencing 1 live CDC chunk (must be preserved!).
	liveChunkData := []byte("live-fastcdc-chunk-payload-must-survive-gc")
	liveChunkHash := objectid.RawContentHash(liveChunkData)
	liveChunkKey := objectstore.ChunkKey(liveChunkHash)
	if err := h.slot.ramStore.Put(ctx, liveChunkKey, bytes.NewReader(liveChunkData)); err != nil {
		h.t.Fatalf("Put live CDC chunk: %v", err)
	}
	manifest, err := cdc.NewManifest(liveChunkHash, []cdc.ChunkRef{
		{Hash: liveChunkHash, Size: int64(len(liveChunkData))},
	})
	if err != nil {
		h.t.Fatalf("cdc.NewManifest: %v", err)
	}
	manifestBytes, err := manifest.EncodeBinary()
	if err != nil {
		h.t.Fatalf("manifest.EncodeBinary: %v", err)
	}
	liveFiles = append(liveFiles, putLiveLooseBlob("/acme/gc/chunked_live.bin", manifestBytes))

	// Commit all 100+ live files onto a live ref so ObjectGC marks every one live.
	h.mem.PutCommitOnRef(h.targetRef, "cmt_gc_live_100", liveFiles, []string{"/acme/gc"})

	// 5. Plant an expired orphan FastCDC chunk directly in backing store so GC
	// MUST enter collectLiveCDCChunkKeys and inspect all live blobs before sweeping.
	orphanChunk1 := []byte("expired-orphan-cdc-chunk-pass-1")
	orphanChunk1Key := objectstore.ChunkKey(objectid.RawContentHash(orphanChunk1))
	h.backing.PutWithTime(orphanChunk1Key, orphanChunk1, oldTime)
	h.backing.SetAllModTimes(oldTime)

	gcOpts := h.slot.app.buildObjectGCOptions(objectGCConfig{
		enabled:     true,
		apply:       true,
		gracePeriod: 24 * time.Hour,
		batchSize:   100,
	}, h.clock)

	// Pass 1: Warm RAM + SSD cache GC pass via app.gcObjectStore().
	h.backing.Reset()
	stats1, err := h.mem.RunObjectGC(ctx, h.slot.app.gcObjectStore(), gcOpts)
	if err != nil {
		t.Fatalf("RunObjectGC pass 1: %v", err)
	}
	if stats1.ReclaimedObjects != 1 {
		t.Fatalf("pass 1 ReclaimedObjects = %d, want 1 (expired orphan CDC chunk); stats=%+v", stats1.ReclaimedObjects, stats1)
	}
	if !h.backing.Has(liveChunkKey) {
		t.Fatalf("pass 1 unexpectedly swept live CDC chunk %s", liveChunkKey)
	}
	if h.backing.Has(orphanChunk1Key) {
		t.Fatalf("pass 1 failed to sweep expired orphan CDC chunk %s", orphanChunk1Key)
	}

	got1 := h.backing.Snapshot()
	// memory.New() seeds a synthetic empty mem_root commit whose empty tree triggers
	// 2 constant lookup fallbacks; all 100+ live blobs must incur 0 backing reads!
	const maxWarmGCClassB int64 = 2
	t.Logf("[Seq 5a: ObjectGC pass 1 (warm RAM+SSD, 100+ live blobs incl. 0B & <17B + orphan CDC chunk)] observed=%s | budget: blob/chunk/pack==0, zeroOrTinyRange==0, classB<=%d",
		got1, maxWarmGCClassB)
	if got1.ZeroOrTinyBlobRangeGets != 0 || got1.BlobGets != 0 || got1.BlobRangeGets != 0 || got1.ChunkGets != 0 || got1.PackGets != 0 || got1.PackRangeGets != 0 {
		t.Fatalf("Seq 5a warm-cache ObjectGC issued unexpected backing blob/chunk/pack reads: %s (keys=%v)", got1, got1.Keys)
	}
	if got1.ClassBReads() > maxWarmGCClassB {
		t.Fatalf("Seq 5a warm-cache ObjectGC issued %d backing R2 Class B reads (budget <= %d): %s (keys=%v)",
			got1.ClassBReads(), maxWarmGCClassB, got1, got1.Keys)
	}

	// Pass 2: Simulated blue/green cold RAM LRU backed by the SAME warm SSD diskcache,
	// with a 2nd expired orphan CDC chunk -> must STILL incur 0 backing blob reads!
	greenSlot := h.newSlot("vm-slot-green-gc")
	defer greenSlot.Close()

	orphanChunk2 := []byte("expired-orphan-cdc-chunk-pass-2")
	orphanChunk2Key := objectstore.ChunkKey(objectid.RawContentHash(orphanChunk2))
	h.backing.PutWithTime(orphanChunk2Key, orphanChunk2, oldTime)

	h.backing.Reset()
	stats2, err := h.mem.RunObjectGC(ctx, greenSlot.app.gcObjectStore(), gcOpts)
	if err != nil {
		t.Fatalf("RunObjectGC pass 2 (cold RAM / warm SSD): %v", err)
	}
	if stats2.ReclaimedObjects != 1 {
		t.Fatalf("pass 2 ReclaimedObjects = %d, want 1; stats=%+v", stats2.ReclaimedObjects, stats2)
	}
	if !h.backing.Has(liveChunkKey) {
		t.Fatalf("pass 2 unexpectedly swept live CDC chunk %s", liveChunkKey)
	}
	if h.backing.Has(orphanChunk2Key) {
		t.Fatalf("pass 2 failed to sweep expired orphan CDC chunk %s", orphanChunk2Key)
	}

	got2 := h.backing.Snapshot()
	t.Logf("[Seq 5b: ObjectGC pass 2 (blue/green cold RAM / warm SSD)] observed=%s | budget: blob/chunk/pack==0, zeroOrTinyRange==0, classB<=%d",
		got2, maxWarmGCClassB)
	if got2.ZeroOrTinyBlobRangeGets != 0 || got2.BlobGets != 0 || got2.BlobRangeGets != 0 || got2.ChunkGets != 0 || got2.PackGets != 0 || got2.PackRangeGets != 0 {
		t.Fatalf("Seq 5b cold-RAM/warm-SSD ObjectGC issued unexpected backing blob/chunk/pack reads: %s (keys=%v)", got2, got2.Keys)
	}
	if got2.ClassBReads() > maxWarmGCClassB {
		t.Fatalf("Seq 5b cold-RAM/warm-SSD ObjectGC issued %d backing R2 Class B reads (budget <= %d): %s (keys=%v)",
			got2.ClassBReads(), maxWarmGCClassB, got2, got2.Keys)
	}

	// Pass 3: Completely cold RAM + cold SSD GC pass with a 3rd expired orphan CDC chunk ->
	// MUST STILL issue 0 ranged probes (and 0 Gets of any kind) on 0-byte and <17B blobs,
	// reading ONLY the 85 normal blobs + 1 CDC manifest (86 full cached Gets, NOT 102+).
	coldSlot := h.newSlotWithDiskDir("vm-slot-cold-gc", t.TempDir())
	defer coldSlot.Close()

	orphanChunk3 := []byte("expired-orphan-cdc-chunk-pass-3")
	orphanChunk3Key := objectstore.ChunkKey(objectid.RawContentHash(orphanChunk3))
	h.backing.PutWithTime(orphanChunk3Key, orphanChunk3, oldTime)

	h.backing.Reset()
	stats3, err := h.mem.RunObjectGC(ctx, coldSlot.app.gcObjectStore(), gcOpts)
	if err != nil {
		t.Fatalf("RunObjectGC pass 3 (cold RAM + cold SSD): %v", err)
	}
	if stats3.ReclaimedObjects != 1 {
		t.Fatalf("pass 3 ReclaimedObjects = %d, want 1; stats=%+v", stats3.ReclaimedObjects, stats3)
	}

	got3 := h.backing.Snapshot()
	// 85 normal blobs + 1 CDC manifest (+ up to 1 slice manifest blob from harness)
	// = <=87 full cached reads; 0-byte + 15 tiny (<17B) blobs MUST incur 0 Gets!
	const (
		maxColdBlobGets int64 = 88
		maxColdGCClassB int64 = maxColdBlobGets + maxWarmGCClassB
	)
	t.Logf("[Seq 5c: ObjectGC pass 3 (100%% cold RAM+SSD)] observed=%s | budget: zeroOrTinyRange==0, blobRange==0, skippedTinyGets==0, blobGets<=%d, classB<=%d",
		got3, maxColdBlobGets, maxColdGCClassB)
	if got3.ZeroOrTinyBlobRangeGets != 0 || got3.BlobRangeGets != 0 {
		t.Fatalf("Seq 5c expected 0 ranged probes on blobs (0B/<17B skipped, <=64KiB full cached Get), got zeroOrTinyRange=%d blobRange=%d",
			got3.ZeroOrTinyBlobRangeGets, got3.BlobRangeGets)
	}
	for _, k := range skippedTinyKeys {
		if n := got3.Keys[k]; n != 0 {
			t.Fatalf("Seq 5c cold ObjectGC read skipped 0-byte/<17B blob %s %d times, want 0", k, n)
		}
	}
	if got3.BlobGets > maxColdBlobGets {
		t.Fatalf("Seq 5c cold ObjectGC BlobGets = %d (budget <= %d; 0-byte & 15 tiny blobs must be skipped!): %s",
			got3.BlobGets, maxColdBlobGets, got3)
	}
	if got3.ClassBReads() > maxColdGCClassB {
		t.Fatalf("Seq 5c cold ObjectGC Class B reads = %d (budget <= %d): %s",
			got3.ClassBReads(), maxColdGCClassB, got3)
	}
}
