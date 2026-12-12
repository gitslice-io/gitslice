package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newPhase3Handlers(t *testing.T) (*memory.Stores, *Handlers) {
	t.Helper()
	mem := memory.New()
	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Issues:        mem.Issues,
		Notifications: mem.Notifications,
		AgentPause:    mem.AgentPause,
		Automations:   mem.Automations,
	}, mem.Objects, nil)
	return mem, h
}

func TestIssueAtomicClaimConcurrencyAndForceRelease(t *testing.T) {
	ctx := context.Background()
	mem, h := newPhase3Handlers(t)

	alice := asUser(t, h, "ext_alice_p3", "alice_p3")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "swarmorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	sliceRef := &corev1.SliceRef{Account: "swarmorg", Slice: "work"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/swarmorg/work"},
		Visibility:    "private",
	}); err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}
	iss, err := h.Issue.CreateIssue(alice, &corev1.CreateIssueRequest{
		Slice: sliceRef,
		Title: "Fix race in worker",
	})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}

	// Provision 10 distinct writers who will race to claim issue #1 simultaneously.
	const workers = 10
	workerCtxs := make([]context.Context, workers)
	workerIDs := make([]string, workers)
	for i := 0; i < workers; i++ {
		wCtx := asUser(t, h, fmt.Sprintf("ext_agentw%d", i), fmt.Sprintf("agentw%d", i))
		wid, _ := authctx.SubjectID(wCtx)
		mem.AddAccountRole(wid, "swarmorg", "writer")
		workerCtxs[i] = wCtx
		workerIDs[i] = wid
	}

	var winners atomic.Int32
	var conflicts atomic.Int32
	var winnerIdx atomic.Int32
	winnerIdx.Store(-1)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			claimed, cerr := h.Issue.ClaimIssue(workerCtxs[idx], &corev1.ClaimIssueRequest{
				Slice:        sliceRef,
				Number:       iss.GetNumber(),
				LeaseSeconds: 300,
				RunId:        fmt.Sprintf("arun_%d", idx),
			})
			if cerr == nil && claimed != nil {
				winners.Add(1)
				winnerIdx.Store(int32(idx))
				return
			}
			if status.Code(cerr) == codes.FailedPrecondition {
				conflicts.Add(1)
				return
			}
			t.Errorf("worker %d unexpected err: %v", idx, cerr)
		}(i)
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("claim race: winners=%d conflicts=%d, want 1 and %d", winners.Load(), conflicts.Load(), workers-1)
	}

	w := int(winnerIdx.Load())
	loser := (w + 1) % workers

	// Winner can renew its claim.
	renewed, err := h.Issue.RenewIssueClaim(workerCtxs[w], &corev1.RenewIssueClaimRequest{
		Slice:        sliceRef,
		Number:       iss.GetNumber(),
		LeaseSeconds: 600,
		RunId:        fmt.Sprintf("arun_%d", w),
	})
	if err != nil || renewed.GetClaimedBySubjectId() != workerIDs[w] {
		t.Fatalf("RenewIssueClaim = (%v, %v), want holder %s", renewed, err, workerIDs[w])
	}

	// Non-holder cannot release without force.
	if _, err := h.Issue.ReleaseIssueClaim(workerCtxs[loser], &corev1.ReleaseIssueClaimRequest{
		Slice:  sliceRef,
		Number: iss.GetNumber(),
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("non-holder ReleaseIssueClaim = %v, want FailedPrecondition", err)
	}

	// Admin can force-release, after which loser can claim cleanly.
	released, err := h.Issue.ReleaseIssueClaim(alice, &corev1.ReleaseIssueClaimRequest{
		Slice:  sliceRef,
		Number: iss.GetNumber(),
		Force:  true,
	})
	if err != nil || released.GetClaimedBySubjectId() != "" {
		t.Fatalf("admin force ReleaseIssueClaim = (%v, %v), want unclaimed", released, err)
	}
	takeover, err := h.Issue.ClaimIssue(workerCtxs[loser], &corev1.ClaimIssueRequest{
		Slice:        sliceRef,
		Number:       iss.GetNumber(),
		LeaseSeconds: 300,
	})
	if err != nil || takeover.GetClaimedBySubjectId() != workerIDs[loser] {
		t.Fatalf("takeover ClaimIssue = (%v, %v), want holder %s", takeover, err, workerIDs[loser])
	}
	_ = ctx
}

func TestCompareAndSwapFileAndAgentKillSwitch(t *testing.T) {
	ctx := context.Background()
	mem, h := newPhase3Handlers(t)

	alice := asUser(t, h, "ext_alice_cas", "alice_cas")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "casorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	sliceRef := &corev1.SliceRef{Account: "casorg", Slice: "state"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/casorg/state"},
		Visibility:    "private",
	}); err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	// Register an agent subject with writer access on casorg.
	agentReg, err := mem.Auth.RegisterAgent(ctx, storage.RegisterAgentInput{Username: "casbot", OwnerEmail: "alice@example.com"})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	mem.AddAccountRole(agentReg.SubjectID, "casorg", "writer")
	agentCtx := authctx.WithPrincipal(ctx, authctx.Principal{
		SubjectID:   agentReg.SubjectID,
		SubjectKind: "agent",
	})

	ledgerPath := "/casorg/state/ledger.json"

	// 1. Create-only CAS (expected_blob_id == "") succeeds.
	res1, err := h.Repository.CompareAndSwapFile(agentCtx, &corev1.CompareAndSwapFileRequest{
		Slice:   sliceRef,
		Path:    ledgerPath,
		Content: []byte(`{"seq":1}`),
		Message: "init ledger",
	})
	if err != nil || res1.GetCommitId() == "" || res1.GetBlobId() == "" {
		t.Fatalf("initial CompareAndSwapFile = (%v, %v)", res1, err)
	}

	// 2. Duplicate create-only fails with FailedPrecondition.
	if _, err := h.Repository.CompareAndSwapFile(agentCtx, &corev1.CompareAndSwapFileRequest{
		Slice:   sliceRef,
		Path:    ledgerPath,
		Content: []byte(`{"seq":99}`),
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("duplicate create CAS = %v, want FailedPrecondition", err)
	}

	// 3. Wrong expected_blob_id fails with FailedPrecondition.
	if _, err := h.Repository.CompareAndSwapFile(agentCtx, &corev1.CompareAndSwapFileRequest{
		Slice:          sliceRef,
		Path:           ledgerPath,
		ExpectedBlobId: "blob_wrong",
		Content:        []byte(`{"seq":2}`),
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("stale CAS = %v, want FailedPrecondition", err)
	}

	// 4. Matching expected_blob_id updates atomically.
	res2, err := h.Repository.CompareAndSwapFile(agentCtx, &corev1.CompareAndSwapFileRequest{
		Slice:          sliceRef,
		Path:           ledgerPath,
		ExpectedBlobId: res1.GetBlobId(),
		Content:        []byte(`{"seq":2}`),
	})
	if err != nil || res2.GetBlobId() == res1.GetBlobId() {
		t.Fatalf("update CAS = (%v, %v)", res2, err)
	}

	// 5. Emergency Kill-Switch: non-admin cannot toggle pause state.
	if _, err := h.Slice.SetAgentPauseState(agentCtx, &corev1.SetAgentPauseStateRequest{
		Account:            "casorg",
		AutomationsPaused:  true,
		AgentSubmitsPaused: true,
		Reason:             "unauthorized",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-admin SetAgentPauseState = %v, want PermissionDenied", err)
	}

	// 6. Admin engages kill-switch on casorg.
	paused, err := h.Slice.SetAgentPauseState(alice, &corev1.SetAgentPauseStateRequest{
		Account:            "casorg",
		AutomationsPaused:  true,
		AgentSubmitsPaused: true,
		Reason:             "incident-42",
	})
	if err != nil || !paused.GetAutomationsPaused() || !paused.GetAgentSubmitsPaused() {
		t.Fatalf("admin SetAgentPauseState = (%v, %v)", paused, err)
	}

	// 7. Autonomous agent CAS write is BLOCKED with FailedPrecondition containing reason.
	if _, err := h.Repository.CompareAndSwapFile(agentCtx, &corev1.CompareAndSwapFileRequest{
		Slice:          sliceRef,
		Path:           ledgerPath,
		ExpectedBlobId: res2.GetBlobId(),
		Content:        []byte(`{"seq":3}`),
	}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "incident-42") {
		t.Fatalf("agent CAS while paused = %v, want FailedPrecondition mentioning incident-42", err)
	}

	// 8. Human operator (alice) is STILL UNBLOCKED for emergency fixes!
	res3, err := h.Repository.CompareAndSwapFile(alice, &corev1.CompareAndSwapFileRequest{
		Slice:          sliceRef,
		Path:           ledgerPath,
		ExpectedBlobId: res2.GetBlobId(),
		Content:        []byte(`{"seq":3,"human_hotfix":true}`),
	})
	if err != nil || res3.GetCommitId() == "" {
		t.Fatalf("human emergency CAS while paused = (%v, %v), want success", res3, err)
	}

	// 9. Admin resumes autonomous agents; agent CAS succeeds again.
	if _, err := h.Slice.SetAgentPauseState(alice, &corev1.SetAgentPauseStateRequest{
		Account:            "casorg",
		AutomationsPaused:  false,
		AgentSubmitsPaused: false,
	}); err != nil {
		t.Fatalf("resume SetAgentPauseState: %v", err)
	}
	res4, err := h.Repository.CompareAndSwapFile(agentCtx, &corev1.CompareAndSwapFileRequest{
		Slice:          sliceRef,
		Path:           ledgerPath,
		ExpectedBlobId: res3.GetBlobId(),
		Content:        []byte(`{"seq":4}`),
	})
	if err != nil || res4.GetCommitId() == "" {
		t.Fatalf("agent CAS after resume = (%v, %v), want success", res4, err)
	}
}
