package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeServiceDiffChangesets struct {
	storage.ChangesetStore
	storage.DerivedIndexStore
	storage.PerRefOutboxStore
	storage.DiffChangesetLoader
}

type fakeServiceBatchChecks struct {
	storage.CheckStore
	storage.BatchCheckRunSummaryStore
}

func TestServiceNewPreservesOptionalStoreInterfaces(t *testing.T) {
	mem := memory.New()
	wrappedCS := events.WrapChangesets(fakeServiceDiffChangesets{ChangesetStore: mem.Changesets}, events.Discard)
	wrappedChecks := events.WrapChecks(fakeServiceBatchChecks{CheckStore: mem.Checks}, events.Discard)

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    wrappedCS,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Agents:        mem.Agents,
		Checks:        wrappedChecks,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Automations:   mem.Automations,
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
	if _, ok := h.Check.Checks.(storage.BatchCheckRunSummaryStore); !ok {
		t.Fatal("service.New stripped storage.BatchCheckRunSummaryStore from Checks")
	}
}

func TestAccountScopedRunnerJobReadyAndCancelAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_a", "alice")
	mem.AddPersonalAccount("user_b", "bob")
	mem.AddAccountRole("user_a", "orga", "owner")
	mem.AddAccountRole("user_b", "orgb", "owner")

	dA1, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{SubjectID: "user_a", Account: "orga", Name: "r-a1", Runtime: "automation"})
	if err != nil {
		t.Fatalf("RegisterDaemon dA1: %v", err)
	}
	dA2, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{SubjectID: "user_a", Account: "orga", Name: "r-a2", Runtime: "automation"})
	if err != nil {
		t.Fatalf("RegisterDaemon dA2: %v", err)
	}
	dB1, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{SubjectID: "user_b", Account: "orgb", Name: "r-b1", Runtime: "automation"})
	if err != nil {
		t.Fatalf("RegisterDaemon dB1: %v", err)
	}
	dB2, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{SubjectID: "user_b", Account: "orgb", Name: "r-b2", Runtime: "automation"})
	if err != nil {
		t.Fatalf("RegisterDaemon dB2: %v", err)
	}

	net := clusterbus.NewMemoryNetwork()
	stores := Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Automations:   mem.Automations,
	}
	h1 := New(stores, mem.Objects, nil, Options{ClusterBus: net.Node("node-1")})
	h2 := New(stores, mem.Objects, nil, Options{ClusterBus: net.Node("node-2")})

	busCtx, cancelBus := context.WithCancel(ctx)
	defer cancelBus()
	go h1.Runner.runClusterBus(busCtx)
	go h2.Runner.runClusterBus(busCtx)
	time.Sleep(25 * time.Millisecond)

	connA1 := h1.Runner.hub.RegisterDaemon(dA1.Id, "inst-a1", 2)
	connB1 := h1.Runner.hub.RegisterDaemon(dB1.Id, "inst-b1", 2)
	connA2 := h2.Runner.hub.RegisterDaemon(dA2.Id, "inst-a2", 2)
	connB2 := h2.Runner.hub.RegisterDaemon(dB2.Id, "inst-b2", 2)

	// Publish RunnerJobReady for orga on replica 1.
	h1.Runner.NotifyRunnerJobReady(ctx, storage.AutomationRun{
		ID:      "arun_orga_1",
		Account: "orga",
		Action:  "bash",
	})

	expectJob := func(name string, conn *runnerhub.DaemonConn, wantRunID string) {
		t.Helper()
		select {
		case msg := <-conn.Send:
			ready := msg.GetRunnerJobReady()
			if ready == nil || ready.GetRunId() != wantRunID || ready.GetAccount() != "orga" {
				t.Fatalf("%s received unexpected msg: %+v", name, msg)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s timed out waiting for RunnerJobReady", name)
		}
	}
	expectNone := func(name string, conn *runnerhub.DaemonConn) {
		t.Helper()
		select {
		case msg := <-conn.Send:
			t.Fatalf("cross-tenant leak! %s received unexpected msg: %+v", name, msg)
		case <-time.After(100 * time.Millisecond):
		}
	}

	expectJob("orga replica1", connA1, "arun_orga_1")
	expectJob("orga replica2", connA2, "arun_orga_1")
	expectNone("orgb replica1", connB1)
	expectNone("orgb replica2", connB2)

	// Publish CancelAutomationRun for orga on replica 1.
	h1.Runner.NotifyCancelAutomationRun(ctx, storage.AutomationRun{
		ID:      "arun_orga_1",
		Account: "orga",
	}, "user canceled")

	expectCancel := func(name string, conn *runnerhub.DaemonConn, wantRunID string) {
		t.Helper()
		select {
		case msg := <-conn.Send:
			c := msg.GetCancelAutomationRun()
			if c == nil || c.GetRunId() != wantRunID || c.GetReason() != "user canceled" {
				t.Fatalf("%s received unexpected cancel msg: %+v", name, msg)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s timed out waiting for CancelAutomationRun", name)
		}
	}
	expectCancel("orga replica1", connA1, "arun_orga_1")
	expectCancel("orga replica2", connA2, "arun_orga_1")
	expectNone("orgb replica1", connB1)
	expectNone("orgb replica2", connB2)
}

func TestDaemonEventSinkDoesNotSilentlyDrop(t *testing.T) {
	oldTimeout := daemonEventSendTimeout
	daemonEventSendTimeout = 30 * time.Millisecond
	t.Cleanup(func() { daemonEventSendTimeout = oldTimeout })

	// 1. Closed conn returns io.ErrClosedPipe.
	closedConn := &runnerhub.DaemonConn{
		Send: make(chan *corev1.ServerMessage, 1),
		Done: make(chan struct{}),
	}
	close(closedConn.Done)
	sinkClosed := daemonEventSink{ctx: context.Background(), conn: closedConn}
	if err := sinkClosed.Send(&corev1.WatchEvent{Kind: "changeset.updated"}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("closed conn Send = %v, want io.ErrClosedPipe", err)
	}

	// 2. Full buffer times out and returns ResourceExhausted (never nil!).
	fullConn := &runnerhub.DaemonConn{
		Send: make(chan *corev1.ServerMessage, 1),
		Done: make(chan struct{}),
	}
	fullConn.Send <- &corev1.ServerMessage{}
	sinkFull := daemonEventSink{ctx: context.Background(), conn: fullConn}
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Automations:   mem.Automations,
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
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
	if err := mem.Automations.SyncFolderInboundWebhooks(context.Background(), "hookfail", "/hookfail/ops", []storage.InboundWebhook{{
		Account:         "hookfail",
		Folder:          "/hookfail/ops",
		AutomationID:    "ops/triage",
		SecretName:      "HOOK_SEC",
		SignatureHeader: "X-Hub-Signature-256",
		SignatureScheme: automations.WebhookSchemeGitHubSHA256,
	}}); err != nil {
		t.Fatalf("SyncFolderInboundWebhooks: %v", err)
	}

	engine, _, runSvc := newAutomationTestServices(mem, "dispatch-secret")
	engine.SetEventEmitter(func(context.Context, storage.Event) error {
		return errors.New("database write failed")
	})

	body := []byte(`{"ok":true}`)
	mac := hmac.New(sha256.New, []byte("sec-123"))
	_, _ = mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/inbound-webhooks/hookfail/ops/triage", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", sig)
	runSvc.ServeInboundWebhookHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected HTTP 500 when EmitEvent fails, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestCancelCheckRunWakesLocalCheckLogsHubAndRevertedWakesWatch(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Automations:   mem.Automations,
	}, mem.Objects, nil)

	// 1. cancelCheckRun wakes local checkLogs subscribers.
	logCh, unsubLog := h.Check.checkLogs.Subscribe("run_cancel_1")
	defer unsubLog()
	h.Check.dispatcher.cancelCheckRun(&corev1.CheckRun{
		Id:       "run_cancel_1",
		DaemonId: "daemon_1",
	})
	select {
	case <-logCh:
	case <-time.After(time.Second):
		t.Fatal("cancelCheckRun did not wake local checkLogs hub")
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
	ctx  context.Context
	recv chan *corev1.DaemonMessage
	sent chan *corev1.ServerMessage
}

func (f *reliabilityConnectStream) Context() context.Context           { return f.ctx }
func (f *reliabilityConnectStream) Send(m *corev1.ServerMessage) error { f.sent <- m; return nil }
func (f *reliabilityConnectStream) Recv() (*corev1.DaemonMessage, error) {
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Automations:   mem.Automations,
	}, mem.Objects, nil)

	streamCtx, cancel := context.WithCancel(authctx.WithSubjectID(ctx, "user_alice"))
	defer cancel()
	stream := &reliabilityConnectStream{
		ctx:  streamCtx,
		recv: make(chan *corev1.DaemonMessage, 8),
		sent: make(chan *corev1.ServerMessage, 64),
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- h.Runner.connectStream(stream)
	}()

	// 1. Register events-only daemon.
	stream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_Register{Register: &corev1.RegisterDaemon{
			Name:    "local-events",
			Runtime: eventsDaemonRuntime,
		}},
	}
	select {
	case msg := <-stream.sent:
		if msg.GetRegistered() == nil {
			t.Fatalf("expected DaemonRegistered, got %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DaemonRegistered")
	}

	// 2. Subscribe to inbox only -> wait for snapshot (sets lastCursor = seq:N).
	stream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_SubscribeEvents{SubscribeEvents: &corev1.SubscribeEvents{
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
	// Wait briefly or insert directly into underlying store so it must be caught via lastCursor!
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

	stream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_SubscribeEvents{SubscribeEvents: &corev1.SubscribeEvents{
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

func TestAutomationEngineLogsAndChecksWakeWatchHub(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
		Issues:      mem.Issues,
	}, automations.Options{})

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Automations:   mem.Automations,
	}, mem.Objects, nil, Options{
		AutomationEngine: engine,
	})

	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "build",
		Folder:       "/acme/app",
		Action:       "bash",
		EventID:      "ev_log_1",
		EventKind:    "push",
		Status:       storage.AutomationRunRunning,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	runID := created[0].ID

	logCh, unsub := h.watch.Subscribe("runlog:" + runID)
	defer unsub()

	// Append via AutomationRunService (which goes through WatchHub-wrapped Automations)
	// AND verify WatchHub received the log signal.
	if _, err := h.AutomationRun.Automations.AppendAutomationRunLog(ctx, runID, "stdout", "hello world\n"); err != nil {
		t.Fatalf("AppendAutomationRunLog: %v", err)
	}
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Automations:   mem.Automations,
	}, mem.Objects, nil)

	streamCtx, cancel := context.WithCancel(authctx.WithSubjectID(ctx, "user_alice"))
	defer cancel()
	stream := &reliabilityConnectStream{
		ctx:  streamCtx,
		recv: make(chan *corev1.DaemonMessage, 8),
		sent: make(chan *corev1.ServerMessage, 16),
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- h.Runner.connectStream(stream)
	}()

	stream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_Register{Register: &corev1.RegisterDaemon{
			Name:    "local-events-invalid",
			Runtime: eventsDaemonRuntime,
		}},
	}
	select {
	case msg := <-stream.sent:
		if msg.GetRegistered() == nil {
			t.Fatalf("expected DaemonRegistered, got %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DaemonRegistered")
	}

	// Send SubscribeEvents with an invalid cursor: must return immediately
	// without entering the backpressure retry/resync loop.
	stream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_SubscribeEvents{SubscribeEvents: &corev1.SubscribeEvents{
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
			t.Fatalf("connectStream exit: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("connectStream did not shut down cleanly after invalid SubscribeEvents")
	}
}
