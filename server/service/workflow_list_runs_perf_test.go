package service

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type countingListRunsChangesetStore struct {
	storage.ChangesetStore
	getCalls                  atomic.Int64
	authoringSlicesByIDsCalls atomic.Int64
}

func (s *countingListRunsChangesetStore) Get(ctx context.Context, changesetID string) (*corev1.Changeset, error) {
	s.getCalls.Add(1)
	return s.ChangesetStore.Get(ctx, changesetID)
}

func (s *countingListRunsChangesetStore) AuthoringSlicesByIDs(ctx context.Context, changesetIDs []string) (map[string]*corev1.SliceRef, error) {
	s.authoringSlicesByIDsCalls.Add(1)
	return s.ChangesetStore.AuthoringSlicesByIDs(ctx, changesetIDs)
}

type countingListRunsSliceStore struct {
	storage.SliceStore
	resolveCalls        atomic.Int64
	resolveRetiredCalls atomic.Int64
	getCalls            atomic.Int64
	coveringCalls       atomic.Int64
}

func (s *countingListRunsSliceStore) Resolve(ctx context.Context, ref *corev1.SliceRef) (*corev1.Slice, error) {
	s.resolveCalls.Add(1)
	return s.SliceStore.Resolve(ctx, ref)
}

func (s *countingListRunsSliceStore) ResolveRetired(ctx context.Context, ref *corev1.SliceRef) (*corev1.Slice, error) {
	s.resolveRetiredCalls.Add(1)
	return s.SliceStore.ResolveRetired(ctx, ref)
}

func (s *countingListRunsSliceStore) Get(ctx context.Context, sliceID string) (*corev1.Slice, error) {
	s.getCalls.Add(1)
	return s.SliceStore.Get(ctx, sliceID)
}

func (s *countingListRunsSliceStore) CoveringIDsByPath(ctx context.Context, paths []string) (map[string][]string, error) {
	s.coveringCalls.Add(1)
	return s.SliceStore.CoveringIDsByPath(ctx, paths)
}

type countingListRunsWorkflowStore struct {
	storage.WorkflowV2Store
	getInvocationCalls      atomic.Int64
	getInvocationsBatchCall atomic.Int64
	listRunOutputsCalls     atomic.Int64
	listRunOutputsBatchCall atomic.Int64
	listChildRunsCalls      atomic.Int64
	listChildRunsBatchCall  atomic.Int64
}

func (s *countingListRunsWorkflowStore) GetInvocation(ctx context.Context, invocationID string) (storage.WorkflowInvocationRecord, error) {
	s.getInvocationCalls.Add(1)
	return s.WorkflowV2Store.GetInvocation(ctx, invocationID)
}

func (s *countingListRunsWorkflowStore) GetInvocationsByIDs(ctx context.Context, invocationIDs []string) (map[string]storage.WorkflowInvocationRecord, error) {
	s.getInvocationsBatchCall.Add(1)
	return s.WorkflowV2Store.GetInvocationsByIDs(ctx, invocationIDs)
}

func (s *countingListRunsWorkflowStore) ListRunOutputs(ctx context.Context, runID string) (map[string]string, error) {
	s.listRunOutputsCalls.Add(1)
	return s.WorkflowV2Store.ListRunOutputs(ctx, runID)
}

func (s *countingListRunsWorkflowStore) ListRunOutputsByRunIDs(ctx context.Context, runIDs []string) (map[string]map[string]string, error) {
	s.listRunOutputsBatchCall.Add(1)
	return s.WorkflowV2Store.ListRunOutputsByRunIDs(ctx, runIDs)
}

func (s *countingListRunsWorkflowStore) ListChildRuns(ctx context.Context, parentRunID string) ([]storage.WorkflowRunRecord, error) {
	s.listChildRunsCalls.Add(1)
	return s.WorkflowV2Store.ListChildRuns(ctx, parentRunID)
}

func (s *countingListRunsWorkflowStore) ListChildRunsByParentIDs(ctx context.Context, parentRunIDs []string) (map[string][]storage.WorkflowRunRecord, error) {
	s.listChildRunsBatchCall.Add(1)
	return s.WorkflowV2Store.ListChildRunsByParentIDs(ctx, parentRunIDs)
}

type listRunsPerfFixture struct {
	mem          *memory.Stores
	handlers     *Handlers
	aliceCtx     context.Context
	homeScopeCtx context.Context
	csSpy        *countingListRunsChangesetStore
	sliceSpy     *countingListRunsSliceStore
	wfSpy        *countingListRunsWorkflowStore
	runnerSpy    *countingRunnerStore
}

func setupListRunsPerfFixture(tb testing.TB) *listRunsPerfFixture {
	tb.Helper()
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.AddAccount("user_bob", "bob")
	homeSlice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "home"}, []string{"/acme"}, "private")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "sub"}, []string{"/acme/sub"}, "private")

	r1, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "t420",
		Runtime:   "container",
	})
	if err != nil {
		tb.Fatalf("RegisterRunner r1: %v", err)
	}
	r2, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "worker-2",
		Runtime:   "container",
	})
	if err != nil {
		tb.Fatalf("RegisterRunner r2: %v", err)
	}

	aliceCtx := authctx.WithSubjectID(ctx, "user_alice")
	homeScopeCtx := authctx.WithPrincipal(ctx, authctx.Principal{
		SubjectID:     "user_alice",
		KeyID:         "key_home_scoped",
		HasSliceScope: true,
		SliceIDs:      []string{homeSlice.GetId()},
	})

	// Seed 4 changesets on acme/home and 4 changesets on acme/sub.
	var homeCSIDs, subCSIDs []string
	for i := 0; i < 4; i++ {
		cs, err := mem.Changesets.Create(aliceCtx, "user_alice", &corev1.CreateChangesetRequest{
			AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "home"},
			TargetRef:      storage.DefaultTargetRef,
			Title:          fmt.Sprintf("home cs %d", i),
		})
		if err != nil {
			tb.Fatalf("Create home cs %d: %v", i, err)
		}
		homeCSIDs = append(homeCSIDs, cs.GetId())
	}
	for i := 0; i < 4; i++ {
		cs, err := mem.Changesets.Create(aliceCtx, "user_alice", &corev1.CreateChangesetRequest{
			AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "sub"},
			TargetRef:      storage.DefaultTargetRef,
			Title:          fmt.Sprintf("sub cs %d", i),
		})
		if err != nil {
			tb.Fatalf("Create sub cs %d: %v", i, err)
		}
		subCSIDs = append(subCSIDs, cs.GetId())
	}

	baseTime := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	runSeq := 0
	seedRootRun := func(folder, csID, runnerID string, isPreview, withChild bool) {
		runSeq++
		invID := fmt.Sprintf("winv_perf_%03d", runSeq)
		runID := fmt.Sprintf("wrun_perf_%03d", runSeq)
		created := baseTime.Add(time.Duration(runSeq) * time.Second)
		if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
			ID:            invID,
			AccountID:     "acme",
			WorkflowID:    fmt.Sprintf("wf-%d", runSeq%5),
			EventID:       fmt.Sprintf("wev_perf_%03d", runSeq),
			InvocationKey: fmt.Sprintf("ik_perf_%03d", runSeq),
			MaxAttempts:   2,
			IsPreview:     isPreview,
			Status:        "completed",
			CreatedAt:     created,
			UpdatedAt:     created,
		}); err != nil {
			tb.Fatalf("CreateOrGetInvocation %s: %v", invID, err)
		}
		phase := "completed"
		conclusion := "success"
		if withChild {
			phase = "waiting"
			conclusion = "none"
		}
		if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID:               runID,
			AccountID:        "acme",
			WorkflowID:       fmt.Sprintf("wf-%d", runSeq%5),
			InvocationID:     invID,
			RootRunID:        runID,
			ScopeKey:         "root",
			IsRoot:           true,
			Attempt:          1,
			ExecutionEpoch:   1,
			Folder:           folder,
			EventKind:        "changeset.updated",
			ChangesetID:      csID,
			Phase:            phase,
			Conclusion:       conclusion,
			ExecutionTarget:  "runner",
			AssignedRunnerID: runnerID,
			CreatedAt:        created,
			UpdatedAt:        created,
		}); err != nil {
			tb.Fatalf("CreateRootRun %s: %v", runID, err)
		}
		if withChild {
			childID := fmt.Sprintf("wrun_child_%03d", runSeq)
			if err := mem.Workflows.CreateChildRun(ctx, runID, storage.WorkflowRunRecord{
				ID:             childID,
				AccountID:      "acme",
				WorkflowID:     fmt.Sprintf("wf-%d", runSeq%5),
				InvocationID:   invID,
				ParentRunID:    runID,
				ParentScopeID:  "root",
				RootRunID:      runID,
				ScopeKey:       "step:build",
				StepKey:        "build",
				StepIndex:      0,
				IsRoot:         false,
				Attempt:        1,
				ExecutionEpoch: 1,
				Folder:         folder,
				ChangesetID:    csID,
				Phase:          "completed",
				Conclusion:     "success",
				CreatedAt:      created.Add(time.Millisecond),
				UpdatedAt:      created.Add(time.Millisecond),
			}); err != nil {
				tb.Fatalf("CreateChildRun %s: %v", childID, err)
			}
		}
	}

	// 20 runs on acme/home changesets (5 per CS), 20 runs on acme/sub changesets (5 per CS),
	// and 10 non-changeset runs across /acme and /acme/sub = 50 runs + 1 output run = 51 total.
	for i := 0; i < 5; i++ {
		for idx, csID := range homeCSIDs {
			runnerID := r1.GetId()
			if (i+idx)%2 == 1 {
				runnerID = r2.GetId()
			}
			folder := "/acme"
			if idx%2 == 1 {
				folder = "/acme/sub"
			}
			seedRootRun(folder, csID, runnerID, i == 4 && idx == 0, i == 4 && idx == 1)
		}
		for idx, csID := range subCSIDs {
			runnerID := r1.GetId()
			folder := "/acme/sub"
			if idx%2 == 0 {
				folder = "/acme"
			}
			seedRootRun(folder, csID, runnerID, false, false)
		}
	}
	for i := 0; i < 10; i++ {
		folder := "/acme"
		if i%2 == 1 {
			folder = "/acme/sub"
		}
		seedRootRun(folder, "", r1.GetId(), false, false)
	}

	// Seed one active run with a real output so output batch hydration is verified end-to-end.
	runSeq++
	outInvID := fmt.Sprintf("winv_perf_%03d", runSeq)
	outRunID := fmt.Sprintf("wrun_perf_%03d", runSeq)
	outTime := baseTime.Add(time.Duration(runSeq) * time.Second)
	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:            outInvID,
		AccountID:     "acme",
		WorkflowID:    "wf-out",
		EventID:       "wev_perf_out",
		InvocationKey: "ik_perf_out",
		MaxAttempts:   2,
		Status:        "running",
		CreatedAt:     outTime,
		UpdatedAt:     outTime,
	}); err != nil {
		tb.Fatalf("CreateOrGetInvocation out: %v", err)
	}
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:               outRunID,
		AccountID:        "acme",
		WorkflowID:       "wf-out",
		InvocationID:     outInvID,
		RootRunID:        outRunID,
		ScopeKey:         "root",
		IsRoot:           true,
		Attempt:          1,
		Folder:           "/acme",
		EventKind:        "manual",
		Phase:            "queued",
		ExecutionTarget:  "hosted",
		AssignedRunnerID: r1.GetId(),
		CreatedAt:        outTime,
		UpdatedAt:        outTime,
	}); err != nil {
		tb.Fatalf("CreateRootRun out: %v", err)
	}
	started, _, err := mem.Workflows.StartHostedRun(ctx, outRunID, "lease_out", 999, time.Minute)
	if err != nil {
		tb.Fatalf("StartHostedRun out: %v", err)
	}
	if err := mem.Workflows.SetRunOutput(ctx, outRunID, started.ExecutionEpoch, "artifact", "ok"); err != nil {
		tb.Fatalf("SetRunOutput: %v", err)
	}

	csSpy := &countingListRunsChangesetStore{ChangesetStore: mem.Changesets}
	sliceSpy := &countingListRunsSliceStore{SliceStore: mem.Slices}
	wfSpy := &countingListRunsWorkflowStore{WorkflowV2Store: mem.Workflows}
	runnerSpy := &countingRunnerStore{RunnerStore: mem.Runners}

	handlers := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    csSpy,
		Repository:    mem.Repository,
		Slices:        sliceSpy,
		Runners:       runnerSpy,
		Workflows:     wfSpy,
		Issues:        mem.Issues,
		Caches:        mem.Caches,
		Releases:      mem.Releases,
		CodeIntel:     mem.CodeIntel,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Projectors:    mem.Projectors,
	}, mem.Objects, nil)

	return &listRunsPerfFixture{
		mem:          mem,
		handlers:     handlers,
		aliceCtx:     aliceCtx,
		homeScopeCtx: homeScopeCtx,
		csSpy:        csSpy,
		sliceSpy:     sliceSpy,
		wfSpy:        wfSpy,
		runnerSpy:    runnerSpy,
	}
}

func (f *listRunsPerfFixture) resetCounters() {
	f.csSpy.getCalls.Store(0)
	f.csSpy.authoringSlicesByIDsCalls.Store(0)
	f.sliceSpy.resolveCalls.Store(0)
	f.sliceSpy.resolveRetiredCalls.Store(0)
	f.sliceSpy.getCalls.Store(0)
	f.sliceSpy.coveringCalls.Store(0)
	f.wfSpy.getInvocationCalls.Store(0)
	f.wfSpy.getInvocationsBatchCall.Store(0)
	f.wfSpy.listRunOutputsCalls.Store(0)
	f.wfSpy.listRunOutputsBatchCall.Store(0)
	f.wfSpy.listChildRunsCalls.Store(0)
	f.wfSpy.listChildRunsBatchCall.Store(0)
	f.runnerSpy.getRunnerCalls = 0
	f.runnerSpy.getRunnersByIDsCall = 0
}

func TestWorkflowServiceListRunsAvoidsNPlusOneQueries(t *testing.T) {
	f := setupListRunsPerfFixture(t)

	t.Run("slice-scoped token mixed changeset runs", func(t *testing.T) {
		f.resetCounters()
		resp, err := f.handlers.Workflow.ListRuns(f.homeScopeCtx, &corev1.ListRunsRequest{
			Account: "acme",
			Limit:   50,
		})
		if err != nil {
			t.Fatalf("ListRuns(homeScope): %v", err)
		}
		// 50 most recent runs = 1 outRun + 10 non-changeset runs (all covered by /acme) +
		// 19 home CS runs + 20 sub CS runs (denied for home-scoped key) = 30 visible runs.
		if len(resp.GetRuns()) != 30 {
			t.Fatalf("len(runs) = %d, want 30", len(resp.GetRuns()))
		}
		if got := f.csSpy.getCalls.Load(); got != 0 {
			t.Errorf("Changesets.Get calls = %d, want 0 (must not hydrate full changesets)", got)
		}
		if got := f.csSpy.authoringSlicesByIDsCalls.Load(); got != 1 {
			t.Errorf("Changesets.AuthoringSlicesByIDs calls = %d, want 1", got)
		}
		if got := f.sliceSpy.resolveCalls.Load(); got > 2 {
			t.Errorf("Slices.Resolve calls = %d, want <= 2 (one per unique authoring slice)", got)
		}
		if got := f.sliceSpy.coveringCalls.Load(); got > 1 {
			t.Errorf("Slices.CoveringIDsByPath calls = %d, want <= 1 (batched across folders)", got)
		}
		if got := f.sliceSpy.getCalls.Load(); got > 2 {
			t.Errorf("Slices.Get calls = %d, want <= 2 (memoized per covering slice)", got)
		}
		if got := f.wfSpy.getInvocationCalls.Load(); got != 0 {
			t.Errorf("Workflows.GetInvocation calls = %d, want 0 (must batch)", got)
		}
		if got := f.wfSpy.getInvocationsBatchCall.Load(); got != 1 {
			t.Errorf("Workflows.GetInvocationsByIDs calls = %d, want 1", got)
		}
		if got := f.wfSpy.listRunOutputsCalls.Load(); got != 0 {
			t.Errorf("Workflows.ListRunOutputs calls = %d, want 0 (must batch)", got)
		}
		if got := f.wfSpy.listRunOutputsBatchCall.Load(); got != 1 {
			t.Errorf("Workflows.ListRunOutputsByRunIDs calls = %d, want 1", got)
		}
		if got := f.wfSpy.listChildRunsCalls.Load(); got != 0 {
			t.Errorf("Workflows.ListChildRuns calls = %d, want 0 (must batch)", got)
		}
		if got := f.wfSpy.listChildRunsBatchCall.Load(); got != 1 {
			t.Errorf("Workflows.ListChildRunsByParentIDs calls = %d, want 1", got)
		}
		if f.runnerSpy.getRunnerCalls != 0 || f.runnerSpy.getRunnersByIDsCall != 1 {
			t.Errorf("Runner lookups: GetRunner=%d GetRunnersByIDs=%d, want 0 and 1", f.runnerSpy.getRunnerCalls, f.runnerSpy.getRunnersByIDsCall)
		}

		// Verify enriched fields were hydrated properly on the visible runs.
		var sawOutput, sawRunnerName, sawChildStep, sawPreview bool
		for _, r := range resp.GetRuns() {
			if r.GetOutputs()["artifact"] == "ok" {
				sawOutput = true
			}
			if r.GetAssignedRunnerName() == "t420" || r.GetAssignedRunnerName() == "worker-2" {
				sawRunnerName = true
			}
			if len(r.GetPipelineSteps()) == 1 && r.GetPipelineSteps()[0].GetId() == "build" {
				sawChildStep = true
			}
			if r.GetIsPreview() {
				sawPreview = true
			}
		}
		if !sawOutput {
			t.Errorf("expected batched run outputs to include artifact=ok")
		}
		if !sawRunnerName {
			t.Errorf("expected batched runner name hydration")
		}
		if !sawChildStep {
			t.Errorf("expected batched child pipeline step hydration")
		}
		if !sawPreview {
			t.Errorf("expected batched invocation is_preview hydration")
		}
	})

	t.Run("account member mixed changeset runs", func(t *testing.T) {
		f.resetCounters()
		resp, err := f.handlers.Workflow.ListRuns(f.aliceCtx, &corev1.ListRunsRequest{
			Account: "acme",
			Limit:   50,
		})
		if err != nil {
			t.Fatalf("ListRuns(alice): %v", err)
		}
		if len(resp.GetRuns()) != 50 {
			t.Fatalf("len(runs) = %d, want 50", len(resp.GetRuns()))
		}
		if got := f.csSpy.getCalls.Load(); got != 0 {
			t.Errorf("Changesets.Get calls = %d, want 0", got)
		}
		if got := f.csSpy.authoringSlicesByIDsCalls.Load(); got != 1 {
			t.Errorf("Changesets.AuthoringSlicesByIDs calls = %d, want 1", got)
		}
		if got := f.sliceSpy.resolveCalls.Load(); got > 2 {
			t.Errorf("Slices.Resolve calls = %d, want <= 2", got)
		}
		if got := f.sliceSpy.coveringCalls.Load(); got != 0 {
			t.Errorf("Slices.CoveringIDsByPath calls = %d, want 0 for account member", got)
		}
		if got := f.wfSpy.getInvocationCalls.Load(); got != 0 {
			t.Errorf("Workflows.GetInvocation calls = %d, want 0", got)
		}
		if got := f.wfSpy.getInvocationsBatchCall.Load(); got != 1 {
			t.Errorf("Workflows.GetInvocationsByIDs calls = %d, want 1", got)
		}
		if got := f.wfSpy.listRunOutputsCalls.Load(); got != 0 {
			t.Errorf("Workflows.ListRunOutputs calls = %d, want 0", got)
		}
		if got := f.wfSpy.listRunOutputsBatchCall.Load(); got != 1 {
			t.Errorf("Workflows.ListRunOutputsByRunIDs calls = %d, want 1", got)
		}
		if got := f.wfSpy.listChildRunsCalls.Load(); got != 0 {
			t.Errorf("Workflows.ListChildRuns calls = %d, want 0", got)
		}
		if got := f.wfSpy.listChildRunsBatchCall.Load(); got != 1 {
			t.Errorf("Workflows.ListChildRunsByParentIDs calls = %d, want 1", got)
		}
		if f.runnerSpy.getRunnerCalls != 0 || f.runnerSpy.getRunnersByIDsCall != 1 {
			t.Errorf("Runner lookups: GetRunner=%d GetRunnersByIDs=%d, want 0 and 1", f.runnerSpy.getRunnerCalls, f.runnerSpy.getRunnersByIDsCall)
		}
	})
}

func TestAuthorizeWorkflowRunsAuthzParityAndRedaction(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.AddAccount("user_bob", "bob")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "public"}, []string{"/acme/public"}, "public")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "ops"}, []string{"/acme/ops"}, "private")
	retiredSlice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "legacy"}, []string{"/acme/legacy"}, "public")

	aliceCtx := authctx.WithSubjectID(ctx, "user_alice")
	bobCtx := authctx.WithSubjectID(ctx, "user_bob")

	pubCS, err := mem.Changesets.Create(aliceCtx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "public"},
		TargetRef:      storage.DefaultTargetRef,
		Title:          "public cs",
	})
	if err != nil {
		t.Fatalf("Create pubCS: %v", err)
	}
	retiredCS, err := mem.Changesets.Create(aliceCtx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "legacy"},
		TargetRef:      storage.DefaultTargetRef,
		Title:          "retired slice cs",
	})
	if err != nil {
		t.Fatalf("Create retiredCS: %v", err)
	}
	if err := mem.Changesets.Abandon(ctx, retiredCS.GetId()); err != nil {
		t.Fatalf("Abandon retiredCS: %v", err)
	}
	if err := mem.Slices.Retire(ctx, retiredSlice.GetId()); err != nil {
		t.Fatalf("Retire legacy slice: %v", err)
	}

	r1, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "secret-runner",
		Runtime:   "container",
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}

	now := time.Now().UTC()
	seedRun := func(id, folder, csID string) storage.WorkflowRunRecord {
		invID := "inv_" + id
		_, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
			ID:            invID,
			AccountID:     "acme",
			WorkflowID:    "wf-" + id,
			EventID:       "ev_" + id,
			InvocationKey: "ik_" + id,
			MaxAttempts:   1,
			Status:        "completed",
			CreatedAt:     now,
			UpdatedAt:     now,
		})
		if err != nil {
			t.Fatalf("CreateOrGetInvocation %s: %v", id, err)
		}
		rec := storage.WorkflowRunRecord{
			ID:               id,
			AccountID:        "acme",
			WorkflowID:       "wf-" + id,
			InvocationID:     invID,
			RootRunID:        id,
			ScopeKey:         "root",
			IsRoot:           true,
			Attempt:          1,
			Folder:           folder,
			EventKind:        "changeset.updated",
			ChangesetID:      csID,
			Phase:            "completed",
			Conclusion:       "success",
			ExecutionTarget:  "runner",
			AssignedRunnerID: r1.GetId(),
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := mem.Workflows.CreateRootRun(ctx, rec); err != nil {
			t.Fatalf("CreateRootRun %s: %v", id, err)
		}
		now = now.Add(time.Second)
		return rec
	}

	// 1. Public changeset triggering workflow in private /acme/ops -> outsider sees redacted summary only.
	runPubInPrivate := seedRun("wrun_pub_priv", "/acme/ops", pubCS.GetId())
	// 2. Public changeset triggering workflow in public /acme/public -> outsider sees details, cannot cancel/rerun.
	runPubInPublic := seedRun("wrun_pub_pub", "/acme/public", pubCS.GetId())
	// 3. Retired public slice changeset in public folder -> alice (account admin) sees details, cannot cancel/rerun because retired slice rejects ActionUseSecrets.
	runRetired := seedRun("wrun_retired", "/acme/public", retiredCS.GetId())
	// 4. Non-changeset run on public folder -> outsider bob denied (requires ActionUseSecrets on public slices), alice allowed.
	runNonCSPublic := seedRun("wrun_noncs_pub", "/acme/public", "")
	// 5. Run referencing a missing changeset -> denied for everyone.
	runMissingCS := seedRun("wrun_missing_cs", "/acme/public", "cs_does_not_exist")

	csSpy := &countingListRunsChangesetStore{ChangesetStore: mem.Changesets}
	wfSpy := &countingListRunsWorkflowStore{WorkflowV2Store: mem.Workflows}
	runnerSpy := &countingRunnerStore{RunnerStore: mem.Runners}
	handlers := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: csSpy,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:    runnerSpy,
		Workflows:  wfSpy,
	}, mem.Objects, nil)

	ra := svckit.RunAuthorizer{
		Auth:       mem.Auth,
		Changesets: csSpy,
		Slices:     mem.Slices,
		Workflows:  wfSpy,
	}

	// Single-run AuthorizeWorkflowRun must also avoid full Changesets.Get hydration.
	csSpy.getCalls.Store(0)
	csSpy.authoringSlicesByIDsCalls.Store(0)
	singleAccess, err := ra.AuthorizeWorkflowRun(aliceCtx, "user_alice", runPubInPublic)
	if err != nil || !singleAccess.ViewDetails || !singleAccess.Cancel || singleAccess.AuthzTier != svckit.AuthzTierAdminSecurity {
		t.Fatalf("AuthorizeWorkflowRun(alice, pub) = (%+v, %v)", singleAccess, err)
	}
	if csSpy.getCalls.Load() != 0 || csSpy.authoringSlicesByIDsCalls.Load() != 1 {
		t.Fatalf("single AuthorizeWorkflowRun lookups: Get=%d AuthoringSlicesByIDs=%d, want 0 and 1", csSpy.getCalls.Load(), csSpy.authoringSlicesByIDsCalls.Load())
	}

	// Verify retired slice read-only semantics (ActionRead falls back to ResolveRetired, ActionUseSecrets does not).
	retiredAccess, err := ra.AuthorizeWorkflowRun(aliceCtx, "user_alice", runRetired)
	if err != nil {
		t.Fatalf("AuthorizeWorkflowRun(alice, retired): %v", err)
	}
	if !retiredAccess.ViewSummary || !retiredAccess.ViewDetails || retiredAccess.Cancel || retiredAccess.Rerun {
		t.Fatalf("retiredAccess = %+v, want ViewSummary=true ViewDetails=true Cancel=false Rerun=false", retiredAccess)
	}

	// Verify outsider bob's ListRuns visibility, redaction, and denial of non-changeset public runs.
	csSpy.getCalls.Store(0)
	bobResp, err := handlers.Workflow.ListRuns(bobCtx, &corev1.ListRunsRequest{Account: "acme", Limit: 20})
	if err != nil {
		t.Fatalf("ListRuns(bob): %v", err)
	}
	byID := map[string]*corev1.WorkflowRun{}
	for _, r := range bobResp.GetRuns() {
		byID[r.GetId()] = r
	}
	if _, ok := byID[runNonCSPublic.ID]; ok {
		t.Errorf("outsider bob must not see non-changeset run %s on public folder", runNonCSPublic.ID)
	}
	if _, ok := byID[runMissingCS.ID]; ok {
		t.Errorf("outsider bob must not see run %s with missing changeset", runMissingCS.ID)
	}
	privSummary := byID[runPubInPrivate.ID]
	if privSummary == nil {
		t.Fatalf("outsider bob should see redacted summary for %s", runPubInPrivate.ID)
	}
	if privSummary.GetAuthzTier() != svckit.AuthzTierPublicMetadata {
		t.Errorf("privSummary.AuthzTier = %q, want %q", privSummary.GetAuthzTier(), svckit.AuthzTierPublicMetadata)
	}
	if privSummary.GetAssignedRunnerId() != "" || privSummary.GetAssignedRunnerName() != "" {
		t.Errorf("privSummary runner fields leaked: id=%q name=%q", privSummary.GetAssignedRunnerId(), privSummary.GetAssignedRunnerName())
	}
	if privSummary.GetAllowedActions().GetReadLogs() || privSummary.GetAllowedActions().GetCancel() {
		t.Errorf("privSummary allowed actions leaked: %+v", privSummary.GetAllowedActions())
	}
	pubDetails := byID[runPubInPublic.ID]
	if pubDetails == nil || pubDetails.GetAuthzTier() != svckit.AuthzTierAuthorizedDetails || pubDetails.GetAssignedRunnerName() != "secret-runner" {
		t.Errorf("pubDetails = %+v, want authorized_details with runner name", pubDetails)
	}
	if pubDetails.GetAllowedActions().GetCancel() || pubDetails.GetAllowedActions().GetRerun() {
		t.Errorf("outsider bob must not be able to cancel/rerun %s: %+v", runPubInPublic.ID, pubDetails.GetAllowedActions())
	}
	if csSpy.getCalls.Load() != 0 {
		t.Errorf("Changesets.Get calls during bob ListRuns = %d, want 0", csSpy.getCalls.Load())
	}
}

func BenchmarkWorkflowServiceListRunsMixedChangesets(b *testing.B) {
	f := setupListRunsPerfFixture(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := f.handlers.Workflow.ListRuns(f.homeScopeCtx, &corev1.ListRunsRequest{
			Account: "acme",
			Limit:   50,
		})
		if err != nil || len(resp.GetRuns()) != 30 {
			b.Fatalf("ListRuns = (%d, %v), want 30", len(resp.GetRuns()), err)
		}
	}
}
