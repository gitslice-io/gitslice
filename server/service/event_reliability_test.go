package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeServiceDiffChangesets struct {
	storage.ChangesetStore
	storage.DerivedIndexStore
	storage.PerRefOutboxStore
	storage.DiffChangesetLoader
}

func TestServiceNewPreservesOptionalStoreInterfaces(t *testing.T) {
	mem := memory.New()
	wrappedCS := events.WrapChangesets(fakeServiceDiffChangesets{ChangesetStore: mem.Changesets}, events.Discard)
	wrappedWF := events.WrapWorkflows(mem.Workflows, events.Discard)

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    wrappedCS,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     wrappedWF,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
	}, mem.Objects, nil)

	if _, ok := h.Changeset.Changesets.(storage.DiffChangesetLoader); !ok {
		t.Fatal("service.New stripped storage.DiffChangesetLoader from Changesets")
	}
	if _, ok := h.Changeset.Changesets.(storage.DerivedIndexStore); !ok {
		t.Fatal("service.New stripped storage.DerivedIndexStore from Changesets")
	}
	if _, ok := h.Changeset.Changesets.(storage.PerRefOutboxStore); !ok {
		t.Fatal("service.New stripped storage.PerRefOutboxStore from Changesets")
	}
}

func TestAccountScopedRunnerJobReadyAndCancelAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_a", "alice")
	mem.AddPersonalAccount("user_b", "bob")
	mem.AddAccountRole("user_a", "orga", "owner")
	mem.AddAccountRole("user_b", "orgb", "owner")

	rA1, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{SubjectID: "user_a", Account: "orga", Name: "r-a1", Runtime: workflowRunnerRuntime})
	if err != nil {
		t.Fatalf("RegisterRunner rA1: %v", err)
	}
	rA2, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{SubjectID: "user_a", Account: "orga", Name: "r-a2", Runtime: workflowRunnerRuntime})
	if err != nil {
		t.Fatalf("RegisterRunner rA2: %v", err)
	}
	rB1, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{SubjectID: "user_b", Account: "orgb", Name: "r-b1", Runtime: workflowRunnerRuntime})
	if err != nil {
		t.Fatalf("RegisterRunner rB1: %v", err)
	}
	rB2, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{SubjectID: "user_b", Account: "orgb", Name: "r-b2", Runtime: workflowRunnerRuntime})
	if err != nil {
		t.Fatalf("RegisterRunner rB2: %v", err)
	}

	net := clusterbus.NewMemoryNetwork()
	stores := Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
	}
	engine1 := NewWorkflowEngine(WorkflowEngineStores{Auth: mem.Auth, Workflows: mem.Workflows, Slices: mem.Slices, Runners: mem.Runners, Repository: mem.Repository, Objects: mem.Objects}, WorkflowEngineOptions{})
	engine2 := NewWorkflowEngine(WorkflowEngineStores{Auth: mem.Auth, Workflows: mem.Workflows, Slices: mem.Slices, Runners: mem.Runners, Repository: mem.Repository, Objects: mem.Objects}, WorkflowEngineOptions{})
	h1 := New(stores, mem.Objects, nil, Options{ClusterBus: net.Node("node-1"), WorkflowEngine: engine1})
	h2 := New(stores, mem.Objects, nil, Options{ClusterBus: net.Node("node-2"), WorkflowEngine: engine2})

	busCtx, cancelBus := context.WithCancel(ctx)
	defer cancelBus()
	go h1.Runner.runClusterBus(busCtx)
	go h2.Runner.runClusterBus(busCtx)
	time.Sleep(25 * time.Millisecond)

	// Connect orgb runners on both replicas, and orga runner ONLY on replica 2 first
	// so NotifyWorkflowRunReady on replica 1 must broadcast across clusterbus without leaking to orgb!
	connB1 := h1.Runner.hub.RegisterDaemon(rB1.Id, "inst-b1", 2)
	connA2 := h2.Runner.hub.RegisterDaemon(rA2.Id, "inst-a2", 2)
	connB2 := h2.Runner.hub.RegisterDaemon(rB2.Id, "inst-b2", 2)

	wf := workflowspec.CompiledWorkflow{
		ID:           "job",
		LocalName:    "job",
		Account:      "orga",
		Folder:       "/orga",
		Enabled:      true,
		ExecutorKind: workflowspec.ExecutorBash,
		RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool},
		Bash:         &workflowspec.BashSpec{Run: "echo ok"},
	}
	revDigest := workflowspec.ComputeRevisionDigest(&wf)
	wf.RevisionDigest = revDigest
	specBytes, _ := json.Marshal(wf)
	if err := mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest:   revDigest,
		AccountID:        "orga",
		WorkflowID:       "job",
		CompiledSpecJSON: string(specBytes),
		CreatedAt:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("PutRevision: %v", err)
	}
	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_orga_1",
		AccountID:      "orga",
		WorkflowID:     "job",
		RevisionDigest: revDigest,
		EventID:        "wev_orga_1",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation: %v", err)
	}
	runRecord := storage.WorkflowRunRecord{
		ID:              "wrun_orga_1",
		InvocationID:    "winv_orga_1",
		AccountID:       "orga",
		WorkflowID:      "job",
		Folder:          "/orga",
		Action:          "bash",
		ExecutionTarget: "runner",
		TrustClass:      string(workflowspec.TrustClassPool),
		Phase:           "queued",
	}
	if err := mem.Workflows.CreateRootRun(ctx, runRecord); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}

	h1.Runner.NotifyWorkflowRunReady(ctx, runRecord)

	expectNone := func(name string, conn *runnerhub.DaemonConn) {
		t.Helper()
		select {
		case msg := <-conn.Send:
			t.Fatalf("cross-tenant leak! %s received unexpected msg: %+v", name, msg)
		case <-time.After(100 * time.Millisecond):
		}
	}

	select {
	case msg := <-connA2.Send:
		ar := msg.GetAssignRuns()
		if ar == nil || len(ar.GetRuns()) != 1 || ar.GetRuns()[0].GetRunId() != "wrun_orga_1" || ar.GetRuns()[0].GetAccount() != "orga" {
			t.Fatalf("orga replica2 received unexpected msg: %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("orga replica2 timed out waiting for AssignRuns")
	}
	expectNone("orgb replica1", connB1)
	expectNone("orgb replica2", connB2)

	// Connect orga runner on replica 1 too, then cancel from replica 1:
	// CancelAssignedRun must reach orga on BOTH replicas and NEVER orgb.
	connA1 := h1.Runner.hub.RegisterDaemon(rA1.Id, "inst-a1", 2)
	h1.Runner.NotifyCancelWorkflowRun(ctx, "orga", "wrun_orga_1", 1, "user canceled")

	expectCancel := func(name string, conn *runnerhub.DaemonConn, wantRunID string) {
		t.Helper()
		select {
		case msg := <-conn.Send:
			c := msg.GetCancelRun()
			if c == nil || c.GetRunId() != wantRunID || c.GetReason() != "user canceled" {
				t.Fatalf("%s received unexpected cancel msg: %+v", name, msg)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s timed out waiting for CancelAssignedRun", name)
		}
	}
	expectCancel("orga replica1", connA1, "wrun_orga_1")
	expectCancel("orga replica2", connA2, "wrun_orga_1")
	expectNone("orgb replica1", connB1)
	expectNone("orgb replica2", connB2)
}

func TestDaemonEventSinkDoesNotSilentlyDrop(t *testing.T) {
	oldTimeout := runnerEventSendTimeout
	runnerEventSendTimeout = 30 * time.Millisecond
	t.Cleanup(func() { runnerEventSendTimeout = oldTimeout })

	// 1. Closed conn returns io.ErrClosedPipe.
	closedConn := &runnerhub.DaemonConn{
		Send: make(chan *corev1.ServerMessage, 1),
		Done: make(chan struct{}),
	}
	close(closedConn.Done)
	sinkClosed := runnerEventSink{ctx: context.Background(), conn: closedConn}
	if err := sinkClosed.Send(&corev1.WatchEvent{Kind: "changeset.updated"}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("closed conn Send = %v, want io.ErrClosedPipe", err)
	}

	// 2. Full buffer times out and returns ResourceExhausted (never nil!).
	fullConn := &runnerhub.DaemonConn{
		Send: make(chan *corev1.ServerMessage, 1),
		Done: make(chan struct{}),
	}
	fullConn.Send <- &corev1.ServerMessage{}
	sinkFull := runnerEventSink{ctx: context.Background(), conn: fullConn}
	if err := sinkFull.Send(&corev1.WatchEvent{Kind: "changeset.updated"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("full conn Send = %v, want ResourceExhausted", err)
	}
}

func TestReplyReviewThreadNotifiesParticipantsAndNoDuplicateWatchEvents(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_author", "author")
	mem.AddPersonalAccount("user_rev1", "rev1")
	mem.AddPersonalAccount("user_rev2", "rev2")
	mem.AddAccountRole("user_author", "acme", "owner")
	mem.AddAccountRole("user_rev1", "acme", "writer")
	mem.AddAccountRole("user_rev2", "acme", "writer")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
	}, mem.Objects, nil)

	authorCtx := authctx.WithSubjectID(ctx, "user_author")
	rev1Ctx := authctx.WithSubjectID(ctx, "user_rev1")
	rev2Ctx := authctx.WithSubjectID(ctx, "user_rev2")

	cs, err := h.Changeset.CreateChangeset(authorCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: ref,
		Title:          "thread participants test",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}

	csCh, unsub := h.watch.Subscribe("cs:" + cs.GetId())
	defer unsub()

	// rev1 opens a thread.
	th, err := h.Changeset.CreateReviewThread(rev1Ctx, &corev1.CreateReviewThreadRequest{
		ChangesetId: cs.GetId(),
		Path:        "/acme/app/main.go",
		Body:        "nit: rename var",
	})
	if err != nil {
		t.Fatalf("CreateReviewThread: %v", err)
	}
	// Exactly ONE review.updated on cs topic (no duplicate emission!).
	select {
	case sig := <-csCh:
		if sig.Kind != "review.updated" {
			t.Fatalf("expected review.updated, got %+v", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("missing review.updated on CreateReviewThread")
	}
	select {
	case dup := <-csCh:
		t.Fatalf("unexpected duplicate signal on CreateReviewThread: %+v", dup)
	case <-time.After(50 * time.Millisecond):
	}

	// rev2 replies on the thread -> should notify author AND rev1 (thread creator), excluding rev2!
	if _, err := h.Changeset.ReplyReviewThread(rev2Ctx, &corev1.ReplyReviewThreadRequest{
		ChangesetId: cs.GetId(),
		ThreadId:    th.GetId(),
		Body:        "agreed with rev1",
	}); err != nil {
		t.Fatalf("ReplyReviewThread(rev2): %v", err)
	}
	rev1Notifs, _, err := mem.Notifications.ListNotifications(ctx, "user_rev1", false, 10)
	if err != nil || len(rev1Notifs) != 1 {
		t.Fatalf("expected rev1 to receive reply notification, got %+v (err=%v)", rev1Notifs, err)
	}
	rev2Notifs, _, err := mem.Notifications.ListNotifications(ctx, "user_rev2", false, 10)
	if err != nil || len(rev2Notifs) != 0 {
		t.Fatalf("expected rev2 (reply author) NOT to receive self-notification, got %+v", rev2Notifs)
	}

	// author replies -> should notify BOTH rev1 and rev2!
	if _, err := h.Changeset.ReplyReviewThread(authorCtx, &corev1.ReplyReviewThreadRequest{
		ChangesetId: cs.GetId(),
		ThreadId:    th.GetId(),
		Body:        "fixed in next patchset",
	}); err != nil {
		t.Fatalf("ReplyReviewThread(author): %v", err)
	}
	rev1Notifs, _, _ = mem.Notifications.ListNotifications(ctx, "user_rev1", false, 10)
	rev2Notifs, _, _ = mem.Notifications.ListNotifications(ctx, "user_rev2", false, 10)
	if len(rev1Notifs) != 2 || len(rev2Notifs) != 1 {
		t.Fatalf("expected rev1=2 and rev2=1 notifications, got rev1=%d rev2=%d", len(rev1Notifs), len(rev2Notifs))
	}
}

func TestInvitationMutationsWakeRecipientInbox(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_owner", "owner")
	mem.AddPersonalAccount("user_bob", "bob")
	if err := mem.Auth.CreateOrganization(ctx, "invorg", []string{"user_owner"}, "user_owner"); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
	}, mem.Objects, nil)

	ownerCtx := authctx.WithSubjectID(ctx, "user_owner")
	bobCtx := authctx.WithSubjectID(ctx, "user_bob")

	bobCh, unsub := h.watch.Subscribe("subj:user_bob")
	defer unsub()

	if _, err := h.Auth.InviteAccountMember(ownerCtx, &corev1.InviteAccountMemberRequest{
		Account:  "invorg",
		Username: "bob",
		Role:     "writer",
	}); err != nil {
		t.Fatalf("InviteAccountMember: %v", err)
	}
	select {
	case sig := <-bobCh:
		if sig.Kind != "notification.updated" {
			t.Fatalf("invite signal = %+v, want notification.updated", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("expected inbox wakeup on InviteAccountMember")
	}

	if _, err := h.Auth.CancelAccountInvitation(ownerCtx, &corev1.CancelAccountInvitationRequest{
		Account:  "invorg",
		Username: "bob",
	}); err != nil {
		t.Fatalf("CancelAccountInvitation: %v", err)
	}
	select {
	case sig := <-bobCh:
		if sig.Kind != "notification.updated" {
			t.Fatalf("cancel invite signal = %+v, want notification.updated", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("expected inbox wakeup on CancelAccountInvitation")
	}

	// Re-invite and respond -> wakes inbox again.
	if _, err := h.Auth.InviteAccountMember(ownerCtx, &corev1.InviteAccountMemberRequest{
		Account:  "invorg",
		Username: "bob",
		Role:     "writer",
	}); err != nil {
		t.Fatalf("InviteAccountMember(2): %v", err)
	}
	<-bobCh
	if _, err := h.Auth.RespondToInvitation(bobCtx, &corev1.RespondToInvitationRequest{
		Account: "invorg",
		Accept:  true,
	}); err != nil {
		t.Fatalf("RespondToInvitation: %v", err)
	}
	select {
	case sig := <-bobCh:
		if sig.Kind != "notification.updated" {
			t.Fatalf("respond invite signal = %+v, want notification.updated", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("expected inbox wakeup on RespondToInvitation")
	}
}

type failingIngestWorkflowStore struct {
	storage.WorkflowV2Store
	err error
}

func (f *failingIngestWorkflowStore) IngestDeduplicatedEvent(_ context.Context, _ storage.WorkflowEventRecord, _, _, _ string, _ time.Duration) (string, bool, error) {
	return "", false, f.err
}

func TestInboundWebhookFailsClosedOnAppendEventError(t *testing.T) {
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "owner_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "hookfail"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "hookfail",
		Name:    "HOOK_SEC",
		Value:   "sec-123",
		Scope:   &corev1.SecretScope{Paths: []string{"/hookfail/ops"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	if err := mem.Workflows.ReplaceAccountCatalog(context.Background(), "hookfail", storage.WorkflowCatalogSnapshot{
		InboundWebhooks: []storage.WorkflowInboundWebhookRecord{{
			AccountID:       "hookfail",
			WorkflowID:      "ops/triage",
			Folder:          "/hookfail/ops",
			SecretName:      "HOOK_SEC",
			SignatureHeader: "X-Hub-Signature-256",
			SignatureScheme: "github-sha256",
		}},
	}); err != nil {
		t.Fatalf("ReplaceAccountCatalog: %v", err)
	}

	h.WorkflowRun.Workflows = &failingIngestWorkflowStore{
		WorkflowV2Store: mem.Workflows,
		err:             errors.New("database write failed"),
	}

	body := []byte(`{"ok":true}`)
	mac := hmac.New(sha256.New, []byte("sec-123"))
	_, _ = mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/hookfail/ops/triage", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", sig)
	h.WorkflowRun.ServeInboundWebhookHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected HTTP 500 when IngestDeduplicatedEvent fails, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestCancelWorkflowRunAndRevertedChangesetWakeWatchHub(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")
	alice := authctx.WithSubjectID(ctx, "user_alice")

	// 1. CancelRun wakes local WatchHub subscribers on wrun:<runID>.
	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_cancel_watch",
		AccountID:      "acme",
		WorkflowID:     "app/build",
		RevisionDigest: "sha256:rev_cancel_watch",
		EventID:        "wev_cancel_watch",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation: %v", err)
	}
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:              "wrun_cancel_watch",
		InvocationID:    "winv_cancel_watch",
		AccountID:       "acme",
		WorkflowID:      "app/build",
		Folder:          "/acme/app",
		Action:          "bash",
		ExecutionTarget: "runner",
		TrustClass:      "pool",
		Phase:           "queued",
	}); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}

	runCh, unsubRun := h.watch.Subscribe("wrun:wrun_cancel_watch")
	defer unsubRun()
	if _, err := h.Workflow.CancelRun(alice, &corev1.CancelRunRequest{RunId: "wrun_cancel_watch"}); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	select {
	case sig := <-runCh:
		if sig.Kind != "run.updated" || sig.RunID != "wrun_cancel_watch" {
			t.Fatalf("cancel watch signal = %+v, want run.updated for wrun_cancel_watch", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("CancelRun did not wake local WatchHub wrun topic")
	}

	// 2. NotifyChangesetsReverted wakes WatchHub for reverted changeset and its slice.
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: ref,
		Title:          "revert notify test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	csCh, unsubCS := h.watch.Subscribe("cs:" + cs.GetId())
	defer unsubCS()
	sliceCh, unsubSlice := h.watch.Subscribe("slice:acme/app")
	defer unsubSlice()

	h.NotifyChangesetsReverted(ctx, []string{cs.GetId()})
	select {
	case sig := <-csCh:
		if sig.Kind != "changeset.updated" {
			t.Fatalf("revert cs signal = %+v, want changeset.updated", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("NotifyChangesetsReverted did not wake changeset topic")
	}
	select {
	case sig := <-sliceCh:
		if sig.Kind != "changeset.updated" || sig.EntityID != cs.GetId() {
			t.Fatalf("revert slice signal = %+v, want changeset.updated for %s", sig, cs.GetId())
		}
	case <-time.After(time.Second):
		t.Fatal("NotifyChangesetsReverted did not wake slice topic")
	}
}

type reliabilityConnectStream struct {
	grpc.ServerStream
	ctx  context.Context
	recv chan *corev1.RunnerMessage
	sent chan *corev1.ServerMessage
}

func (f *reliabilityConnectStream) Context() context.Context           { return f.ctx }
func (f *reliabilityConnectStream) Send(m *corev1.ServerMessage) error { f.sent <- m; return nil }
func (f *reliabilityConnectStream) Recv() (*corev1.RunnerMessage, error) {
	select {
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	case m, ok := <-f.recv:
		if !ok {
			return nil, io.EOF
		}
		return m, nil
	}
}

func TestConnectSubscribeEventsCarriesLastCursorAcrossResubscribe(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: ref,
		Title:          "resubscribe cursor test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
	}, mem.Objects, nil)

	streamCtx, cancel := context.WithCancel(authctx.WithSubjectID(ctx, "user_alice"))
	defer cancel()
	stream := &reliabilityConnectStream{
		ctx:  streamCtx,
		recv: make(chan *corev1.RunnerMessage, 8),
		sent: make(chan *corev1.ServerMessage, 64),
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- h.Runner.Connect(stream)
	}()

	// 1. Register events-only runner.
	stream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Register{Register: &corev1.RegisterRunner{
			Name:    "local-events",
			Runtime: eventsRunnerRuntime,
		}},
	}
	select {
	case msg := <-stream.sent:
		if msg.GetRegistered() == nil {
			t.Fatalf("expected RunnerRegistered, got %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunnerRegistered")
	}

	// 2. Subscribe to inbox only -> wait for snapshot (sets lastCursor = seq:N).
	stream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_SubscribeEvents{SubscribeEvents: &corev1.SubscribeEvents{
			IncludeInbox: true,
		}},
	}
	waitEvent := func(pred func(*corev1.WatchEvent) bool, desc string) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case msg := <-stream.sent:
				if ev := msg.GetEventNotice(); ev != nil && pred(ev) {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}
	waitEvent(func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" }, "initial snapshot")

	// 3. Deliver notification #1 so lastCursor advances on a live notification.
	n1, _, err := h.Notification.Notifications.CreateNotification(ctx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetApproved,
		Title:              "notif 1",
		DedupeKey:          "resub-1",
	})
	if err != nil {
		t.Fatalf("CreateNotification(1): %v", err)
	}
	ev1 := waitEvent(func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "notification.created" && ev.GetEntityId() == n1.ID
	}, "notif 1")
	if ev1.GetCursor() == "" {
		t.Fatal("expected non-empty cursor on notif 1")
	}

	// 4. Create notification #2 right before sending a replacement SubscribeEvents
	// (with empty SinceCursor) that adds cs.GetId() alongside IncludeInbox.
	n2, _, err := mem.Notifications.CreateNotification(ctx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetSubmitted,
		Title:              "notif 2 during resubscribe",
		DedupeKey:          "resub-2",
	})
	if err != nil {
		t.Fatalf("CreateNotification(2): %v", err)
	}
	if _, err := mem.DomainEvents.AppendDomainEvent(ctx, storage.DomainEvent{
		Kind:               "notification.created",
		RecipientSubjectID: "user_alice",
		EntityID:           n2.ID,
	}); err != nil {
		t.Fatalf("AppendDomainEvent(2): %v", err)
	}

	stream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_SubscribeEvents{SubscribeEvents: &corev1.SubscribeEvents{
			IncludeInbox: true,
			ChangesetIds: []string{cs.GetId()},
			SinceCursor:  "", // empty -> server must seed from lastEventCursor!
		}},
	}
	waitEvent(func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "notification.created" && ev.GetEntityId() == n2.ID
	}, "notif 2 replayed via carried lastCursor")

	close(stream.recv)
	<-errCh
}

func TestWorkflowEngineLogsAndChecksWakeWatchHub(t *testing.T) {
	ctx := context.Background()
	mem, h := newMemoryHandlers()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")

	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "log-runner",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	conn := h.Runner.hub.RegisterDaemon(runner.Id, "inst-log-1", 2)
	defer h.Runner.hub.UnregisterDaemon(conn)

	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_log_1",
		AccountID:      "acme",
		WorkflowID:     "app/build",
		RevisionDigest: "sha256:rev_log_1",
		EventID:        "ev_log_1",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation: %v", err)
	}
	const runID = "wrun_log_1"
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:              runID,
		InvocationID:    "winv_log_1",
		AccountID:       "acme",
		WorkflowID:      "app/build",
		Folder:          "/acme/app",
		Action:          "bash",
		EventID:         "ev_log_1",
		EventKind:       "push",
		ExecutionTarget: "runner",
		TrustClass:      "pool",
		Phase:           "queued",
	}); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}
	claimed, _, err := mem.Workflows.ClaimRunnerRun(ctx, runID, runner.Id, "sess_log_1", "wls_log_1", 0, time.Minute, 5*time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun: %v", err)
	}

	logCh, unsub := h.watch.Subscribe("runlog:" + runID)
	defer unsub()

	// Runner log update persists the chunk AND wakes WatchHub on runlog:<runID>.
	h.Runner.handleWorkflowRunUpdate(ctx, runner.Id, conn, &corev1.WorkflowRunUpdate{
		RunId:          runID,
		ExecutionEpoch: int32(claimed.ExecutionEpoch),
		ClientSeq:      1,
		Stream:         "stdout",
		LogChunk:       "hello world\n",
	})
	select {
	case sig := <-logCh:
		if sig.Kind != "run.log" || sig.Chunk != "hello world\n" {
			t.Fatalf("unexpected log signal: %+v", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("expected run.log wakeup on WatchHub")
	}

	// Verify Handlers.Close completes cleanly.
	if err := h.Close(ctx); err != nil {
		t.Fatalf("Handlers.Close: %v", err)
	}
}

func TestConnectSubscribeEventsInvalidCursorDoesNotSpin(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
	}, mem.Objects, nil)

	streamCtx, cancel := context.WithCancel(authctx.WithSubjectID(ctx, "user_alice"))
	defer cancel()
	stream := &reliabilityConnectStream{
		ctx:  streamCtx,
		recv: make(chan *corev1.RunnerMessage, 8),
		sent: make(chan *corev1.ServerMessage, 16),
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- h.Runner.Connect(stream)
	}()

	stream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Register{Register: &corev1.RegisterRunner{
			Name:    "local-events-invalid",
			Runtime: eventsRunnerRuntime,
		}},
	}
	select {
	case msg := <-stream.sent:
		if msg.GetRegistered() == nil {
			t.Fatalf("expected RunnerRegistered, got %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunnerRegistered")
	}

	// Send SubscribeEvents with an invalid cursor: must return immediately
	// without entering the backpressure retry/resync loop.
	stream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_SubscribeEvents{SubscribeEvents: &corev1.SubscribeEvents{
			IncludeInbox: true,
			SinceCursor:  "not-a-valid-cursor",
		}},
	}
	select {
	case msg := <-stream.sent:
		if ev := msg.GetEventNotice(); ev != nil {
			t.Fatalf("unexpected event/resync emitted for invalid SubscribeEvents cursor: %+v", ev)
		}
	case <-time.After(400 * time.Millisecond):
		// Good: no retry/resync emitted after the 250ms backoff window.
	}

	close(stream.recv)
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Connect exit: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Connect did not shut down cleanly after invalid SubscribeEvents")
	}
}
