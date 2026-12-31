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
	Runners     storage.RunnerStore
	Workflows   storage.WorkflowV2Store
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
	t.Run("WorkflowV2AttemptsClaimsAndVerdicts", func(t *testing.T) {
		testWorkflowV2AttemptsClaimsAndVerdicts(t, newFixture(t))
	})
	t.Run("SecretPathPrecedenceAndUniqueness", func(t *testing.T) {
		testSecretPathPrecedenceAndUniqueness(t, newFixture(t))
	})
	t.Run("GroupAndSliceMemberEffectiveRoles", func(t *testing.T) {
		testGroupAndSliceMemberEffectiveRoles(t, newFixture(t))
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

func testWorkflowV2AttemptsClaimsAndVerdicts(t *testing.T, f Fixture) {
	if f.Workflows == nil || f.Runners == nil {
		t.Skip("backend does not expose WorkflowV2Store/RunnerStore")
	}
	ctx := context.Background()
	ref, err := f.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, ps := createChangesetWithFile(t, ctx, f, ref.CommitId, f.PathPrefix+"/ci.txt", []byte("ci"))

	runnerA, err := f.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: f.AuthorID, Account: f.AccountSlug, Name: "runner-a", Runtime: "runner", Version: "2.0.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner(a): %v", err)
	}
	runnerB, err := f.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: f.AuthorID, Account: f.AccountSlug, Name: "runner-b", Runtime: "runner", Version: "2.0.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner(b): %v", err)
	}
	if err := f.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest: "sha256:conf_rev_1", AccountID: f.AccountSlug, WorkflowID: "ci/unit",
		CompiledSpecJSON: `{"id":"ci/unit"}`, AuthorityDigest: "sha256:conf_auth_1",
	}); err != nil {
		t.Fatalf("PutRevision: %v", err)
	}
	evID, _, err := f.Workflows.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "evt_conf_1", AccountID: f.AccountSlug, Kind: "changeset.created", ChangesetID: cs.Id, PatchsetID: ps.Id,
	}, "ci/unit", "event", "", 0)
	if err != nil {
		t.Fatalf("IngestDeduplicatedEvent: %v", err)
	}
	if _, _, err := f.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_conf_1", AccountID: f.AccountSlug, WorkflowID: "ci/unit", EventID: evID,
		RevisionDigest: "sha256:conf_rev_1", MaxAttempts: 3,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation: %v", err)
	}
	if err := f.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_conf_1", AccountID: f.AccountSlug, WorkflowID: "ci/unit", InvocationID: "inv_conf_1",
		ChangesetID: cs.Id, PatchsetID: ps.Id, ExecutionTarget: "runner", TrustClass: "pool",
	}); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}

	// Simultaneous runner claims must yield exactly 1 winner.
	var wins int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		rid := runnerA.Id
		if i%2 == 1 {
			rid = runnerB.Id
		}
		go func(idx int, runnerID string) {
			defer wg.Done()
			if _, _, cerr := f.Workflows.ClaimRunnerRun(ctx, "run_conf_1", runnerID, fmt.Sprintf("s%d", idx), fmt.Sprintf("l%d", idx), 0, 15*time.Second, 90*time.Second); cerr == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i, rid)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("expected exactly 1 simultaneous claim winner, got %d", wins)
	}
	if err := f.Workflows.AckDispatch(ctx, "run_conf_1", 1); err != nil {
		t.Fatalf("AckDispatch: %v", err)
	}
	exitZero := 0
	if _, err := f.Workflows.FinishRunAndPromoteStaged(ctx, "run_conf_1", 1, "success", "none", &exitZero); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged: %v", err)
	}
	runs, err := f.Workflows.ListRunnerRunsSince(ctx, []string{runnerA.Id, runnerB.Id}, time.Now().Add(-time.Hour), 50)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRunnerRunsSince = (%d, %v), want 1", len(runs), err)
	}

	// Verify ListActiveRunnerLeases, transactional ExpireLeaseIfStale revalidation,
	// and ReplaceRootRun canceling non-terminal superseded runs across all backends.
	if _, _, err := f.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_conf_lease", AccountID: f.AccountSlug, WorkflowID: "ci/unit", EventID: evID,
		InvocationKey: "inv_conf_lease", RevisionDigest: "sha256:conf_rev_1", MaxAttempts: 3,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation(inv_conf_lease): %v", err)
	}
	if err := f.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_conf_2", AccountID: f.AccountSlug, WorkflowID: "ci/unit", InvocationID: "inv_conf_lease",
		ChangesetID: cs.Id, PatchsetID: ps.Id, ExecutionTarget: "runner", TrustClass: "pool",
	}); err != nil {
		t.Fatalf("CreateRootRun(run_conf_2): %v", err)
	}
	if _, _, err := f.Workflows.ClaimRunnerRun(ctx, "run_conf_2", runnerA.Id, "sess-reconnect", "lease_conf_2", 0, 15*time.Second, 90*time.Second); err != nil {
		t.Fatalf("ClaimRunnerRun(run_conf_2): %v", err)
	}
	activeLeases, err := f.Workflows.ListActiveRunnerLeases(ctx, runnerA.Id, "sess-reconnect")
	if err != nil || len(activeLeases) != 1 || activeLeases[0].RunID != "run_conf_2" || activeLeases[0].LeaseID != "lease_conf_2" {
		t.Fatalf("ListActiveRunnerLeases = (%+v, %v), want 1 lease for run_conf_2", activeLeases, err)
	}
	// Fresh lease must NOT expire when ExpireLeaseIfStale revalidates expiry at now.
	if expired, err := f.Workflows.ExpireLeaseIfStale(ctx, "run_conf_2", 1, "dispatch_timeout", time.Now().UTC()); err != nil || expired {
		t.Fatalf("ExpireLeaseIfStale(fresh dispatch) = (%v, %v), want (false, nil)", expired, err)
	}
	// Acking dispatch transitions to acked, so dispatch_timeout must NOT expire even at future time.
	if err := f.Workflows.AckDispatch(ctx, "run_conf_2", 1); err != nil {
		t.Fatalf("AckDispatch(run_conf_2): %v", err)
	}
	if expired, err := f.Workflows.ExpireLeaseIfStale(ctx, "run_conf_2", 1, "dispatch_timeout", time.Now().UTC().Add(time.Hour)); err != nil || expired {
		t.Fatalf("ExpireLeaseIfStale(acked dispatch_timeout) = (%v, %v), want (false, nil)", expired, err)
	}
	// Lease past its TTL MUST expire via ExpireLeaseIfStale(lease_expired).
	if expired, err := f.Workflows.ExpireLeaseIfStale(ctx, "run_conf_2", 1, "lease_expired", time.Now().UTC().Add(time.Hour)); err != nil || !expired {
		t.Fatalf("ExpireLeaseIfStale(expired lease) = (%v, %v), want (true, nil)", expired, err)
	}
	activeAfterExpire, err := f.Workflows.ListActiveRunnerLeases(ctx, runnerA.Id, "sess-reconnect")
	if err != nil || len(activeAfterExpire) != 0 {
		t.Fatalf("ListActiveRunnerLeases after expire = (%+v, %v), want empty", activeAfterExpire, err)
	}

	// Superseded non-terminal root runs must be marked completed/canceled/superseded
	// so they leave the claimable queue.
	if _, _, err := f.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: "inv_conf_supersede", AccountID: f.AccountSlug, WorkflowID: "ci/unit", EventID: evID,
		InvocationKey: "inv_conf_supersede", RevisionDigest: "sha256:conf_rev_1", MaxAttempts: 3,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation(inv_conf_supersede): %v", err)
	}
	if err := f.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "run_conf_queued_old", AccountID: f.AccountSlug, WorkflowID: "ci/unit", InvocationID: "inv_conf_supersede",
		ChangesetID: cs.Id, PatchsetID: ps.Id, ExecutionTarget: "runner", TrustClass: "pool",
	}); err != nil {
		t.Fatalf("CreateRootRun(run_conf_queued_old): %v", err)
	}
	if _, err := f.Workflows.ReplaceRootRun(ctx, "inv_conf_supersede", "run_conf_queued_old", storage.WorkflowRunRecord{
		ID: "run_conf_queued_new", AccountID: f.AccountSlug, WorkflowID: "ci/unit", InvocationID: "inv_conf_supersede",
		ChangesetID: cs.Id, PatchsetID: ps.Id, ExecutionTarget: "runner", TrustClass: "pool", Attempt: 2,
	}, true); err != nil {
		t.Fatalf("ReplaceRootRun: %v", err)
	}
	oldRun, err := f.Workflows.GetRun(ctx, "run_conf_queued_old")
	if err != nil {
		t.Fatalf("GetRun(run_conf_queued_old): %v", err)
	}
	if oldRun.Phase != "completed" || oldRun.Conclusion != "canceled" || oldRun.Reason != "superseded" || oldRun.SupersededByRunID != "run_conf_queued_new" {
		t.Fatalf("superseded old run = %+v, want phase=completed conclusion=canceled reason=superseded superseded_by=run_conf_queued_new", oldRun)
	}
	claimable, err := f.Workflows.ListClaimableRunnerRuns(ctx, 50)
	if err != nil {
		t.Fatalf("ListClaimableRunnerRuns: %v", err)
	}
	for _, r := range claimable {
		if r.ID == "run_conf_queued_old" {
			t.Fatalf("superseded run %s must not remain in claimable queue", r.ID)
		}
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
