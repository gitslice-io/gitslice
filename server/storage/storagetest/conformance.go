// Package storagetest provides a backend-agnostic conformance test suite for
// Gitslice storage implementations (in-memory, PostgreSQL, and future TiDB or
// Spanner backends).
package storagetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/ratelimit"
	"gitslice.io/gitslice/server/storage"
)

// ObjectWriter is the minimal object-store surface needed to stage blobs during
// storage conformance tests.
type ObjectWriter interface {
	Put(ctx context.Context, key string, r io.Reader) error
}

// Fixture holds a fresh, isolated storage backend plus pre-seeded account,
// subjects, and slice metadata used across conformance subtests.
type Fixture struct {
	Auth        storage.AuthStore
	Blobs       storage.BlobStore
	Changesets  storage.ChangesetStore
	Derived     storage.DerivedIndexStore
	Repository  storage.RepositoryStore
	Slices      storage.SliceStore
	Checks      storage.CheckStore
	Coordinator storage.LeaseCoordinator
	NewLimiter  func(prefix string, rps float64, burst int, ttl time.Duration) ratelimit.QuotaLimiter
	Objects     ObjectWriter

	AccountSlug string
	AuthorID    string
	ReviewerID  string
	SliceID     string
	SliceRef    *corev1.SliceRef
	PathPrefix  string
}

// RunContractSuite executes the cross-backend conformance suite against a fresh
// fixture per subtest.
func RunContractSuite(t *testing.T, newFixture func(t *testing.T) Fixture) {
	t.Run("DisjointSubmitsAndPublish", func(t *testing.T) {
		testDisjointSubmitsAndPublish(t, newFixture(t))
	})
	t.Run("OverlappingPathSubmitConflict", func(t *testing.T) {
		testOverlappingPathSubmitConflict(t, newFixture(t))
	})
	t.Run("OutboxAndDerivedIndexes", func(t *testing.T) {
		testOutboxAndDerivedIndexes(t, newFixture(t))
	})
	t.Run("CheckRunAttemptsAndLeaseClaims", func(t *testing.T) {
		testCheckRunAttemptsAndLeaseClaims(t, newFixture(t))
	})
	t.Run("SecretPathPrecedenceAndUniqueness", func(t *testing.T) {
		testSecretPathPrecedenceAndUniqueness(t, newFixture(t))
	})
	t.Run("GroupAndSliceMemberEffectiveRoles", func(t *testing.T) {
		testGroupAndSliceMemberEffectiveRoles(t, newFixture(t))
	})
	t.Run("PathIntentsLifecycle", func(t *testing.T) {
		testPathIntentsLifecycle(t, newFixture(t))
	})
	t.Run("WorkerLeaseCoordination", func(t *testing.T) {
		testWorkerLeaseCoordination(t, newFixture(t))
	})
	t.Run("DistributedRateLimiter", func(t *testing.T) {
		testDistributedRateLimiter(t, newFixture(t))
	})
}

func stageBlob(t *testing.T, ctx context.Context, f Fixture, data []byte) (blobID, contentHash string, size int64) {
	t.Helper()
	h := objectid.NewBlobHasher()
	if _, err := h.Write(data); err != nil {
		t.Fatalf("hash blob: %v", err)
	}
	blobID = h.BlobID()
	contentHash = h.RawContentHash()
	size = h.Size()
	storageKey := "blobs/" + contentHash
	if f.Objects != nil {
		if err := f.Objects.Put(ctx, storageKey, bytes.NewReader(data)); err != nil {
			t.Fatalf("put blob object: %v", err)
		}
	}
	if err := f.Blobs.Upsert(ctx, blobID, contentHash, size, storageKey); err != nil {
		t.Fatalf("upsert blob metadata: %v", err)
	}
	if err := f.Blobs.AssociateSlices(ctx, f.SliceID, []string{contentHash}); err != nil {
		t.Fatalf("associate blob slice: %v", err)
	}
	return blobID, contentHash, size
}

func createChangesetWithFile(t *testing.T, ctx context.Context, f Fixture, baseCommitID, filePath string, content []byte) (*corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	blobID, contentHash, _ := stageBlob(t, ctx, f, content)
	cs, err := f.Changesets.Create(ctx, f.AuthorID, &corev1.CreateChangesetRequest{
		AuthoringSlice: f.SliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommitID,
		Title:          "conformance: " + filePath,
	})
	if err != nil {
		t.Fatalf("create changeset: %v", err)
	}
	ps, err := f.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: baseCommitID,
		Author:       f.AuthorID,
		ChangedPaths: []string{filePath},
		FileEdits: []*corev1.FileEdit{
			{
				Op:          "upsert",
				Path:        filePath,
				BlobId:      blobID,
				ContentHash: contentHash,
				Mode:        0o100644,
			},
		},
		PathBases: []*corev1.PathBase{
			{
				Path:             filePath,
				BaseCommitId:     baseCommitID,
				Exists:           false,
				EntryFingerprint: storage.MissingEntryFingerprint(),
				Check:            "entry_fingerprint",
			},
		},
		ReadSet:  []*corev1.PathSetEntry{{Path: filePath}},
		WriteSet: []*corev1.PathSetEntry{{Path: filePath}},
	})
	if err != nil {
		t.Fatalf("add patchset: %v", err)
	}
	return cs, ps
}

func testDisjointSubmitsAndPublish(t *testing.T, f Fixture) {
	ctx := context.Background()
	ref, err := f.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}

	pathA := f.PathPrefix + "/alpha.txt"
	pathB := f.PathPrefix + "/beta.txt"
	csA, psA := createChangesetWithFile(t, ctx, f, ref.CommitId, pathA, []byte("alpha-v1"))
	csB, psB := createChangesetWithFile(t, ctx, f, ref.CommitId, pathB, []byte("beta-v1"))

	// Concurrent submits on disjoint paths must both succeed without conflict.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = f.Changesets.Submit(ctx, csA.Id, psA.Id)
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = f.Changesets.Submit(ctx, csB.Id, psB.Id)
	}()
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("disjoint submit %d failed: %v", i, err)
		}
	}

	// Publish pending commits until queue is drained.
	for i := 0; i < 10; i++ {
		n, err := f.Changesets.PublishPending(ctx, 16)
		if err != nil {
			t.Fatalf("PublishPending: %v", err)
		}
		if n == 0 {
			break
		}
	}

	depth, err := f.Changesets.PendingPublishDepth(ctx)
	if err != nil {
		t.Fatalf("PendingPublishDepth: %v", err)
	}
	if depth != 0 {
		t.Fatalf("PendingPublishDepth = %d, want 0", depth)
	}

	newRef, err := f.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef after publish: %v", err)
	}
	if newRef.CommitId == ref.CommitId {
		t.Fatalf("expected %s to advance past %s", storage.DefaultTargetRef, ref.CommitId)
	}
	for _, p := range []string{pathA, pathB} {
		entry, err := f.Repository.GetFile(ctx, newRef.CommitId, p)
		if err != nil {
			t.Fatalf("GetFile(%s): %v", p, err)
		}
		if entry == nil || entry.Path != p {
			t.Fatalf("unexpected file entry for %s: %+v", p, entry)
		}
	}
}

func testOverlappingPathSubmitConflict(t *testing.T, f Fixture) {
	ctx := context.Background()
	ref, err := f.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	sharedPath := f.PathPrefix + "/shared.txt"
	cs1, ps1 := createChangesetWithFile(t, ctx, f, ref.CommitId, sharedPath, []byte("one"))
	cs2, ps2 := createChangesetWithFile(t, ctx, f, ref.CommitId, sharedPath, []byte("two"))

	if _, err := f.Changesets.Submit(ctx, cs1.Id, ps1.Id); err != nil {
		t.Fatalf("first submit failed: %v", err)
	}
	if _, err := f.Changesets.Submit(ctx, cs2.Id, ps2.Id); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("overlapping second submit error = %v, want ErrConflict", err)
	}
}

func testOutboxAndDerivedIndexes(t *testing.T, f Fixture) {
	if f.Derived == nil {
		t.Skip("backend does not expose DerivedIndexStore")
	}
	ctx := context.Background()
	ref, err := f.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	filePath := f.PathPrefix + "/indexed.txt"
	cs, ps := createChangesetWithFile(t, ctx, f, ref.CommitId, filePath, []byte("indexed-body"))
	if _, err := f.Changesets.Submit(ctx, cs.Id, ps.Id); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if _, err := f.Changesets.PublishPending(ctx, 16); err != nil {
		t.Fatalf("PublishPending: %v", err)
	}
	if err := f.Derived.WaitForOutboxDrain(ctx); err != nil {
		t.Fatalf("WaitForOutboxDrain: %v", err)
	}
	depth, err := f.Derived.OutboxDepth(ctx)
	if err != nil {
		t.Fatalf("OutboxDepth: %v", err)
	}
	if depth != 0 {
		t.Fatalf("OutboxDepth = %d, want 0", depth)
	}

	page, err := f.Repository.ListCommitPageByPathPrefixes(ctx, storage.DefaultTargetRef, []string{f.PathPrefix}, 10, "")
	if err != nil {
		t.Fatalf("ListCommitPageByPathPrefixes: %v", err)
	}
	if len(page.Commits) == 0 {
		t.Fatalf("expected indexed commit for prefix %s", f.PathPrefix)
	}

	if err := f.Derived.RebuildDerivedIndexes(ctx, storage.DefaultTargetRef); err != nil {
		t.Fatalf("RebuildDerivedIndexes: %v", err)
	}
	rebuilt, err := f.Repository.ListCommitPageByPathPrefixes(ctx, storage.DefaultTargetRef, []string{f.PathPrefix}, 10, "")
	if err != nil {
		t.Fatalf("ListCommitPageByPathPrefixes after rebuild: %v", err)
	}
	if len(rebuilt.Commits) != len(page.Commits) {
		t.Fatalf("rebuilt commit count = %d, want %d", len(rebuilt.Commits), len(page.Commits))
	}
}

func testCheckRunAttemptsAndLeaseClaims(t *testing.T, f Fixture) {
	ctx := context.Background()
	ref, err := f.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, ps := createChangesetWithFile(t, ctx, f, ref.CommitId, f.PathPrefix+"/ci.txt", []byte("ci"))

	// Concurrent CreateCheckRun for the same (patchset, check_name) must produce
	// strictly distinct attempts 1..N without deadlocking or duplicating attempts.
	const workers = 4
	attempts := make([]int32, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			run, err := f.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
				ChangesetID: cs.Id,
				PatchsetID:  ps.Id,
				CheckName:   "unit-tests",
				DaemonID:    "daemon_ci_1",
				Status:      "queued",
			})
			if err != nil {
				errs[i] = err
				return
			}
			attempts[i] = run.Attempt
		}()
	}
	wg.Wait()

	seen := map[int32]bool{}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("CreateCheckRun worker %d failed: %v", i, errs[i])
		}
		if seen[attempts[i]] {
			t.Fatalf("duplicate check run attempt %d across concurrent creates: %v", attempts[i], attempts)
		}
		seen[attempts[i]] = true
	}

	// ClaimCheckRuns hands the latest active queued run to only one instance.
	claimedA, err := f.Checks.ClaimCheckRuns(ctx, "daemon_ci_1", "inst-a", 10, 30*time.Second)
	if err != nil {
		t.Fatalf("ClaimCheckRuns(inst-a): %v", err)
	}
	if len(claimedA) == 0 {
		t.Fatal("expected inst-a to claim at least one queued run")
	}
	claimedB, err := f.Checks.ClaimCheckRuns(ctx, "daemon_ci_1", "inst-b", 10, 30*time.Second)
	if err != nil {
		t.Fatalf("ClaimCheckRuns(inst-b): %v", err)
	}
	if len(claimedB) != 0 {
		t.Fatalf("expected inst-b to claim 0 already-claimed runs, got %d", len(claimedB))
	}

	if err := f.Checks.RenewCheckRunClaim(ctx, claimedA[0].Id, "inst-a", 45*time.Second); err != nil {
		t.Fatalf("RenewCheckRunClaim: %v", err)
	}
	if err := f.Checks.ReleaseCheckRunClaims(ctx, "inst-a"); err != nil {
		t.Fatalf("ReleaseCheckRunClaims: %v", err)
	}
	claimedB2, err := f.Checks.ClaimCheckRuns(ctx, "daemon_ci_1", "inst-b", 10, 30*time.Second)
	if err != nil {
		t.Fatalf("ClaimCheckRuns(inst-b after release): %v", err)
	}
	if len(claimedB2) == 0 {
		t.Fatal("expected inst-b to claim released run")
	}

	// Reuse this fixture to exercise ListDaemonCheckRunsSince with distinct daemon IDs
	// (avoids spinning up an extra database on slow DDL backends like TiDB).
	t.Run("DaemonCheckRunsSince", func(t *testing.T) {
		testDaemonCheckRunsSince(t, f, cs, ps)
	})
}

func testDaemonCheckRunsSince(t *testing.T, f Fixture, cs *corev1.Changeset, ps *corev1.Patchset) {
	ctx := context.Background()

	// Empty or whitespace-only daemon list returns nil without hitting errors.
	empty, err := f.Checks.ListDaemonCheckRunsSince(ctx, []string{"", "   "}, time.Now().Add(-time.Hour), 100)
	if err != nil {
		t.Fatalf("ListDaemonCheckRunsSince(empty): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected 0 runs for empty daemon list, got %d", len(empty))
	}

	// Create runs across three daemons:
	// - daemon_stats_a: 1 passed, 1 failed, 1 active running
	// - daemon_stats_b: 1 active queued
	// - daemon_stats_other: 1 passed (must be excluded)
	// Create a superseded "running" run on daemon_stats_a (attempt 1 running,
	// immediately superseded by attempt 2 passed) and verify ListDaemonCheckRunsSince
	// excludes the superseded active row rather than counting it as live running.
	supersededRunning, err := f.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "unit",
		DaemonID:    "daemon_stats_a",
		Provenance:  "ci",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun(superseded running): %v", err)
	}
	runPass, err := f.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "unit",
		DaemonID:    "daemon_stats_a",
		Provenance:  "ci",
		Status:      "queued",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun(pass): %v", err)
	}
	_ = supersededRunning
	if _, err := f.Checks.UpdateCheckRunStatus(ctx, runPass.Id, "running", 0, ""); err != nil {
		t.Fatalf("UpdateCheckRunStatus(running): %v", err)
	}
	if _, err := f.Checks.UpdateCheckRunStatus(ctx, runPass.Id, "passed", 0, "ok"); err != nil {
		t.Fatalf("UpdateCheckRunStatus(passed): %v", err)
	}

	runFail, err := f.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "lint",
		DaemonID:    "daemon_stats_a",
		Provenance:  "ci",
		Status:      "failed",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun(fail): %v", err)
	}
	runRunning, err := f.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "e2e",
		DaemonID:    "daemon_stats_a",
		Provenance:  "ci",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun(running): %v", err)
	}
	runQueued, err := f.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "build",
		DaemonID:    "daemon_stats_b",
		Provenance:  "ci",
		Status:      "queued",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun(queued): %v", err)
	}
	if _, err := f.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "other-check",
		DaemonID:    "daemon_stats_other",
		Provenance:  "ci",
		Status:      "passed",
	}); err != nil {
		t.Fatalf("CreateCheckRun(other): %v", err)
	}

	// Multi-daemon query (with duplicate daemon ID) returns all 4 runs for a & b, excluding other.
	got, err := f.Checks.ListDaemonCheckRunsSince(ctx, []string{"daemon_stats_a", "daemon_stats_b", "daemon_stats_a"}, time.Now().Add(-time.Hour), 100)
	if err != nil {
		t.Fatalf("ListDaemonCheckRunsSince(a,b): %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("ListDaemonCheckRunsSince(a,b) len = %d, want 4", len(got))
	}
	seenIDs := map[string]*corev1.CheckRun{}
	for _, r := range got {
		if r.DaemonId != "daemon_stats_a" && r.DaemonId != "daemon_stats_b" {
			t.Fatalf("unexpected daemon_id %q in result", r.DaemonId)
		}
		if r.CreatedAt == "" {
			t.Fatalf("expected CreatedAt on run %s", r.Id)
		}
		seenIDs[r.Id] = r
	}
	for _, wantID := range []string{runPass.Id, runFail.Id, runRunning.Id, runQueued.Id} {
		if seenIDs[wantID] == nil {
			t.Fatalf("missing expected run %s in ListDaemonCheckRunsSince output", wantID)
		}
	}
	if seenIDs[runPass.Id].StartedAt == "" || seenIDs[runPass.Id].FinishedAt == "" {
		t.Fatalf("expected StartedAt and FinishedAt on passed run, got %+v", seenIDs[runPass.Id])
	}

	// Future `since` filters out completed runs while retaining active (queued/running) runs.
	activeOnly, err := f.Checks.ListDaemonCheckRunsSince(ctx, []string{"daemon_stats_a", "daemon_stats_b"}, time.Now().Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("ListDaemonCheckRunsSince(future since): %v", err)
	}
	if len(activeOnly) != 2 {
		t.Fatalf("future since returned %d runs, want 2 active runs", len(activeOnly))
	}
	for _, r := range activeOnly {
		if r.Status != "queued" && r.Status != "running" {
			t.Fatalf("future since unexpectedly returned terminal run %s (%s)", r.Id, r.Status)
		}
	}

	// Limit caps returned rows.
	capped, err := f.Checks.ListDaemonCheckRunsSince(ctx, []string{"daemon_stats_a", "daemon_stats_b"}, time.Now().Add(-time.Hour), 2)
	if err != nil {
		t.Fatalf("ListDaemonCheckRunsSince(limit=2): %v", err)
	}
	if len(capped) != 2 {
		t.Fatalf("limit=2 returned %d runs, want 2", len(capped))
	}

	// Aggregation helper produces valid stats from backend rows.
	daemonARuns, err := f.Checks.ListDaemonCheckRunsSince(ctx, []string{"daemon_stats_a"}, time.Now().Add(-time.Hour), 100)
	if err != nil {
		t.Fatalf("ListDaemonCheckRunsSince(a): %v", err)
	}
	statsResp, err := storage.BuildDaemonStats(&corev1.AgentDaemon{Id: "daemon_stats_a"}, daemonARuns, "24h", time.Now().UTC(), 10)
	if err != nil {
		t.Fatalf("BuildDaemonStats: %v", err)
	}
	if s := statsResp.GetSummary(); s.GetTotalRuns() != 3 || s.GetPassedRuns() != 1 || s.GetFailedRuns() != 1 || s.GetRunningRuns() != 1 {
		t.Fatalf("unexpected BuildDaemonStats summary: %+v", s)
	}
}

func testSecretPathPrecedenceAndUniqueness(t *testing.T, f Fixture) {
	ctx := context.Background()
	rootPath := "/" + f.AccountSlug
	subPath := f.PathPrefix + "/service"

	if _, err := f.Slices.CreateSecret(ctx, f.AccountSlug, "API_TOKEN", "root-val", []string{rootPath}, f.AuthorID); err != nil {
		t.Fatalf("CreateSecret(root): %v", err)
	}
	if _, err := f.Slices.CreateSecret(ctx, f.AccountSlug, "API_TOKEN", "sub-val", []string{subPath}, f.AuthorID); err != nil {
		t.Fatalf("CreateSecret(sub): %v", err)
	}
	// Duplicate name on the same path must fail with ErrConflict.
	if _, err := f.Slices.CreateSecret(ctx, f.AccountSlug, "API_TOKEN", "dup-val", []string{subPath}, f.AuthorID); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("duplicate path secret error = %v, want ErrConflict", err)
	}

	// Longest-prefix precedence: subPath resolves sub-val, sibling resolves root-val.
	valsSub, err := f.Slices.SecretValuesAt(ctx, subPath+"/deep")
	if err != nil {
		t.Fatalf("SecretValuesAt(sub): %v", err)
	}
	if valsSub["API_TOKEN"] != "sub-val" {
		t.Fatalf("SecretValuesAt(sub)[API_TOKEN] = %q, want sub-val", valsSub["API_TOKEN"])
	}
	valsOther, err := f.Slices.SecretValuesAt(ctx, f.PathPrefix+"/other")
	if err != nil {
		t.Fatalf("SecretValuesAt(other): %v", err)
	}
	if valsOther["API_TOKEN"] != "root-val" {
		t.Fatalf("SecretValuesAt(other)[API_TOKEN] = %q, want root-val", valsOther["API_TOKEN"])
	}
}

func testGroupAndSliceMemberEffectiveRoles(t *testing.T, f Fixture) {
	ctx := context.Background()
	grp, err := f.Auth.CreateGroup(ctx, f.AccountSlug, "reviewers", "core reviewers", f.AuthorID)
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if _, err := f.Auth.CreateGroup(ctx, f.AccountSlug, "reviewers", "duplicate", f.AuthorID); !errors.Is(err, storage.ErrConflict) && !errors.Is(err, storage.ErrAlreadyExists) {
		t.Fatalf("duplicate CreateGroup error = %v, want ErrConflict/ErrAlreadyExists", err)
	}
	if _, err := f.Auth.AddGroupMember(ctx, f.AccountSlug, grp.Name, f.ReviewerID, f.AuthorID); err != nil {
		t.Fatalf("AddGroupMember: %v", err)
	}
	if _, err := f.Slices.SetGroupMember(ctx, f.SliceID, grp.ID, "reader", f.AuthorID); err != nil {
		t.Fatalf("SetGroupMember: %v", err)
	}
	if _, err := f.Slices.SetMember(ctx, f.SliceID, f.ReviewerID, "writer", f.AuthorID); err != nil {
		t.Fatalf("SetMember: %v", err)
	}

	shared, err := f.Slices.ListShared(ctx, f.ReviewerID)
	if err != nil {
		t.Fatalf("ListShared: %v", err)
	}
	found := false
	for _, s := range shared {
		if s.Slice != nil && s.Slice.Id == f.SliceID {
			found = true
			// writer outranks reader.
			if s.Role != "writer" {
				t.Fatalf("effective role = %q, want writer", s.Role)
			}
		}
	}
	if !found {
		t.Fatalf("expected slice %s in ListShared for %s", f.SliceID, f.ReviewerID)
	}

	members, err := f.Slices.ListMembers(ctx, f.SliceID)
	if err != nil {
		t.Fatalf("ListMembers: %v", err)
	}
	if len(members) == 0 {
		t.Fatal("expected at least 1 direct slice member")
	}
	groups, err := f.Auth.ListGroups(ctx, f.AccountSlug)
	if err != nil {
		t.Fatalf("ListGroups: %v", err)
	}
	if len(groups) != 1 || len(groups[0].Members) != 1 {
		t.Fatalf("unexpected ListGroups result: %+v", groups)
	}
}

func testPathIntentsLifecycle(t *testing.T, f Fixture) {
	ctx := context.Background()
	now := time.Now().UTC()
	intent, err := f.Changesets.CreatePathIntent(ctx, storage.PathIntent{
		SliceID:   f.SliceID,
		SubjectID: f.AuthorID,
		Pattern:   f.PathPrefix + "/intent/**",
		Message:   "working on module",
		ExpiresAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreatePathIntent: %v", err)
	}
	list, err := f.Changesets.ListPathIntents(ctx, f.SliceID, now)
	if err != nil {
		t.Fatalf("ListPathIntents: %v", err)
	}
	if len(list) != 1 || list[0].ID != intent.ID {
		t.Fatalf("unexpected ListPathIntents: %+v", list)
	}

	// Expired intent is filtered out when queried after ExpiresAt.
	expiredList, err := f.Changesets.ListPathIntents(ctx, f.SliceID, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("ListPathIntents(expired): %v", err)
	}
	if len(expiredList) != 0 {
		t.Fatalf("expected 0 expired intents, got %d", len(expiredList))
	}

	if err := f.Changesets.DeletePathIntent(ctx, intent.ID); err != nil {
		t.Fatalf("DeletePathIntent: %v", err)
	}
}

func testWorkerLeaseCoordination(t *testing.T, f Fixture) {
	if f.Coordinator == nil {
		t.Skip("backend does not expose LeaseCoordinator")
	}
	ctx := context.Background()
	leaseName := fmt.Sprintf("conformance-lease-%d", time.Now().UnixNano())

	ok, err := f.Coordinator.TryAcquireLease(ctx, leaseName, "node-a", 150*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease(node-a) = (%v, %v), want (true, nil)", ok, err)
	}
	// Contending node must be denied while lease is active.
	ok, err = f.Coordinator.TryAcquireLease(ctx, leaseName, "node-b", 150*time.Millisecond)
	if err != nil || ok {
		t.Fatalf("TryAcquireLease(node-b while held) = (%v, %v), want (false, nil)", ok, err)
	}
	// Same owner may renew.
	ok, err = f.Coordinator.TryAcquireLease(ctx, leaseName, "node-a", 150*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease(node-a renew) = (%v, %v), want (true, nil)", ok, err)
	}
	// After TTL expires, node-b may take over.
	time.Sleep(220 * time.Millisecond)
	ok, err = f.Coordinator.TryAcquireLease(ctx, leaseName, "node-b", 5*time.Second)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease(node-b after expiry) = (%v, %v), want (true, nil)", ok, err)
	}
	// Releasing by non-owner must not drop node-b's lease.
	if err := f.Coordinator.ReleaseLease(ctx, leaseName, "node-a"); err != nil {
		t.Fatalf("ReleaseLease(non-owner): %v", err)
	}
	ok, err = f.Coordinator.TryAcquireLease(ctx, leaseName, "node-a", 5*time.Second)
	if err != nil || ok {
		t.Fatalf("non-owner release broke lease: (%v, %v)", ok, err)
	}
	// Owner release allows immediate takeover.
	if err := f.Coordinator.ReleaseLease(ctx, leaseName, "node-b"); err != nil {
		t.Fatalf("ReleaseLease(node-b): %v", err)
	}
	ok, err = f.Coordinator.TryAcquireLease(ctx, leaseName, "node-a", 5*time.Second)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease(node-a after release) = (%v, %v), want (true, nil)", ok, err)
	}
}

func testDistributedRateLimiter(t *testing.T, f Fixture) {
	if f.NewLimiter == nil {
		t.Skip("backend does not expose NewRateLimiter")
	}
	limiter := f.NewLimiter("conformance", 10, 2, 5*time.Second)
	key := fmt.Sprintf("subj-%d", time.Now().UnixNano())

	if !limiter.Peek(key) {
		t.Fatal("expected initial Peek to be true")
	}
	if !limiter.Allow(key) {
		t.Fatal("expected 1st Allow to succeed")
	}
	if !limiter.Allow(key) {
		t.Fatal("expected 2nd Allow (burst=2) to succeed")
	}
	if limiter.Allow(key) {
		t.Fatal("expected 3rd immediate Allow to be throttled")
	}
	if limiter.Peek(key) {
		t.Fatal("expected Peek to be false when bucket is empty")
	}

	// Wait for at least 1 token to refill (10 rps => 100ms/token).
	time.Sleep(150 * time.Millisecond)
	if !limiter.Peek(key) {
		t.Fatal("expected Peek to be true after refill")
	}
	if !limiter.Allow(key) {
		t.Fatal("expected Allow to succeed after refill")
	}
}
