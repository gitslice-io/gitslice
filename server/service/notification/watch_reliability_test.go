package notification

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type fakeDiffPerRefChangesetStore struct {
	storage.ChangesetStore
	storage.DerivedIndexStore
	storage.PerRefOutboxStore
	storage.DiffChangesetLoader
}

type fakeBatchSummaryCheckStore struct {
	storage.CheckStore
	storage.BatchCheckRunSummaryStore
}

func TestWatchWrappersPreserveDiffAndBatchSummaryInterfaces(t *testing.T) {
	mem := memory.New()
	hub := NewWatchHub(nil)

	wrappedCS := WrapChangesetStore(fakeDiffPerRefChangesetStore{ChangesetStore: mem.Changesets}, hub)
	if _, ok := wrappedCS.(storage.DiffChangesetLoader); !ok {
		t.Fatal("WrapChangesetStore lost storage.DiffChangesetLoader")
	}
	if _, ok := wrappedCS.(storage.DerivedIndexStore); !ok {
		t.Fatal("WrapChangesetStore lost storage.DerivedIndexStore")
	}
	if _, ok := wrappedCS.(storage.PerRefOutboxStore); !ok {
		t.Fatal("WrapChangesetStore lost storage.PerRefOutboxStore")
	}

	wrappedChecks := WrapCheckStore(fakeBatchSummaryCheckStore{CheckStore: mem.Checks}, hub)
	if _, ok := wrappedChecks.(storage.BatchCheckRunSummaryStore); !ok {
		t.Fatal("WrapCheckStore lost storage.BatchCheckRunSummaryStore")
	}
}

func TestRunWatchSessionMonotonicSeqCatchUpAndExpiredResync(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: ref,
		Title:          "seq catch-up test",
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}

	hub := NewWatchHubWithEvents(nil, mem.DomainEvents)
	deps := WatchDeps{
		Auth:          mem.Auth,
		Changesets:    mem.Changesets,
		Slices:        mem.Slices,
		Checks:        mem.Checks,
		Automations:   mem.Automations,
		Notifications: mem.Notifications,
		Agents:        mem.Agents,
		DomainEvents:  mem.DomainEvents,
		Watch:         hub,
	}

	// Emit initial event (seq 1) so we have a valid baseline cursor.
	hub.NotifySlice(ctx, "acme", "app", "issue.updated", "iss_baseline")
	// Emit three events AFTER seq:1 that should replay when connecting with since_cursor="seq:1".
	hub.NotifySlice(ctx, "acme", "app", "issue.updated", "iss_2")
	hub.NotifySlice(ctx, "acme", "app", "release.updated", "rel_3")
	hub.NotifyChangeset(ctx, cs.GetId(), "review.updated")
	n, _, err := mem.Notifications.CreateNotification(ctx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetApproved,
		Title:              "approved",
		DedupeKey:          "seq-catchup-1",
	})
	if err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}
	hub.NotifyNotificationKind(ctx, "user_alice", n.ID, "notification.created")

	watchCtx, cancel := context.WithCancel(ctx)
	sink := chanEventSink{ctx: watchCtx, events: make(chan *corev1.WatchEvent, 32)}
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(watchCtx, deps, WatchSessionOptions{
			SubjectID:    "user_alice",
			ChangesetIDs: []string{cs.GetId()},
			SliceRefs:    []*corev1.SliceRef{ref},
			IncludeInbox: true,
			SinceCursor:  "seq:1",
		}, sink)
	}()

	var got []*corev1.WatchEvent
	timeout := time.After(3 * time.Second)
	for {
		select {
		case ev := <-sink.events:
			got = append(got, ev)
			if ev.GetKind() == "snapshot" {
				goto collected
			}
		case <-timeout:
			t.Fatalf("timed out waiting for catch-up snapshot; received so far: %+v", got)
		}
	}
collected:
	cancel()
	<-done

	sawIssue := false
	sawRelease := false
	sawReview := false
	sawNotif := false
	for _, ev := range got {
		if ev.GetCursor() == "" || ev.GetCursor()[:4] != "seq:" {
			t.Fatalf("expected seq:<N> cursor on %s, got %q", ev.GetKind(), ev.GetCursor())
		}
		switch ev.GetKind() {
		case "issue.updated":
			if ev.GetEntityId() == "iss_2" {
				sawIssue = true
			}
		case "release.updated":
			if ev.GetEntityId() == "rel_3" {
				sawRelease = true
			}
		case "review.updated":
			if ev.GetChangesetId() == cs.GetId() {
				sawReview = true
			}
		case "notification.created":
			if ev.GetEntityId() == n.ID {
				sawNotif = true
			}
		}
	}
	if !sawIssue || !sawRelease || !sawReview || !sawNotif {
		t.Fatalf("missing replayed events: issue=%v release=%v review=%v notif=%v (all=%+v)", sawIssue, sawRelease, sawReview, sawNotif, got)
	}

	// Prune events up to now + record a fresh event so seq:1 falls behind earliestRetainedSeq.
	if err := mem.DomainEvents.PruneDomainEvents(ctx, time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatalf("PruneDomainEvents: %v", err)
	}
	hub.NotifySlice(ctx, "acme", "app", "mirror.updated", "")

	watchCtx2, cancel2 := context.WithCancel(ctx)
	sink2 := chanEventSink{ctx: watchCtx2, events: make(chan *corev1.WatchEvent, 16)}
	done2 := make(chan error, 1)
	go func() {
		done2 <- RunWatchSession(watchCtx2, deps, WatchSessionOptions{
			SubjectID:   "user_alice",
			SliceRefs:   []*corev1.SliceRef{ref},
			SinceCursor: "seq:1",
		}, sink2)
	}()

	sawResync := false
	timeout2 := time.After(3 * time.Second)
	for {
		select {
		case ev := <-sink2.events:
			if ev.GetKind() == "resync" {
				sawResync = true
			}
			if ev.GetKind() == "snapshot" {
				goto collected2
			}
		case <-timeout2:
			t.Fatal("timed out waiting for expired cursor resync")
		}
	}
collected2:
	cancel2()
	<-done2
	if !sawResync {
		t.Fatal("expected resync event when since_cursor fell behind earliest retained seq")
	}
}

func TestRunWatchSessionBusReconnectedAndPeriodicReconcileAndReadUpdate(t *testing.T) {
	oldRec := WatchReconcileInterval
	WatchReconcileInterval = 30 * time.Millisecond
	t.Cleanup(func() { WatchReconcileInterval = oldRec })

	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")

	hub := NewWatchHubWithEvents(nil, mem.DomainEvents)
	svc := &Service{
		Auth:          mem.Auth,
		Changesets:    mem.Changesets,
		Slices:        mem.Slices,
		Notifications: mem.Notifications,
		Agents:        mem.Agents,
		DomainEvents:  mem.DomainEvents,
		Watch:         hub,
	}

	n, _, err := mem.Notifications.CreateNotification(ctx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetApproved,
		Title:              "initial unread",
		DedupeKey:          "read-track-1",
	})
	if err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sink := chanEventSink{ctx: watchCtx, events: make(chan *corev1.WatchEvent, 32)}
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(watchCtx, svc.watchDeps(), WatchSessionOptions{
			SubjectID:            "user_alice",
			SliceRefs:            []*corev1.SliceRef{ref},
			IncludeInbox:         true,
			IncludeSnapshot:      true,
			IncludeInboxSnapshot: true,
			EmitHeartbeats:       false, // Verify WatchReconcileInterval works even without heartbeats!
		}, sink)
	}()

	waitKind := func(want string) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-sink.events:
				if ev.GetKind() == want {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for event kind %q", want)
			}
		}
	}
	waitKind("snapshot")

	// 1. KindBusReconnected must emit explicit "resync".
	hub.HandleClusterSignal(clusterbus.Signal{Kind: clusterbus.KindBusReconnected})
	waitKind("resync")

	// 2. Direct storage write without WatchHub wakeup must still be picked up by periodic safety-net reconcile!
	if _, err := mem.Notifications.MarkNotificationRead(ctx, "user_alice", n.ID); err != nil {
		t.Fatalf("MarkNotificationRead: %v", err)
	}
	upd := waitKind("notification.updated")
	if upd.GetNotification() == nil || !upd.GetNotification().GetRead() {
		t.Fatalf("expected read notification payload on notification.updated, got %+v", upd)
	}

	cancel()
	<-done
}

type failingThenOkSink struct {
	mu       sync.Mutex
	failNext bool
	sent     []*corev1.WatchEvent
}

func (f *failingThenOkSink) Send(ev *corev1.WatchEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		f.failNext = false
		return errors.New("injected send error")
	}
	f.sent = append(f.sent, ev)
	return nil
}

func TestWatchReconcileDoesNotAdvanceSeenOnSendError(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: ref,
		Title:          "no advance on send fail",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	sink := &failingThenOkSink{failNext: true}
	st := &watchSessionState{
		deps: WatchDeps{
			Auth:       mem.Auth,
			Changesets: mem.Changesets,
			Slices:     mem.Slices,
		},
		opts: WatchSessionOptions{
			SubjectID:       "user_alice",
			IncludeSnapshot: true,
		},
		csIDs:       []string{cs.GetId()},
		csSet:       map[string]bool{cs.GetId(): true},
		sendEvent:   sink.Send,
		seenChecks:  map[string]checkFingerprint{},
		seenRuns:    map[string]autoRunFingerprint{},
		seenCS:      map[string]changesetFingerprint{},
		seenNotifs:  map[string]string{},
		seenRunners: map[string]string{},
		logOffsets:  map[string]int64{},
		forceCS:     map[string]bool{},
	}

	// First reconcile fails on Send -> seenCS must stay empty.
	if err := st.reconcile(ctx, false); err == nil {
		t.Fatal("expected reconcile to return send error")
	}
	if _, seen := st.seenCS[cs.GetId()]; seen {
		t.Fatal("seenCS was erroneously advanced despite Send error")
	}

	// Retry succeeds -> emits changeset.updated and now records seenCS.
	if err := st.reconcile(ctx, false); err != nil {
		t.Fatalf("reconcile retry: %v", err)
	}
	if len(sink.sent) != 1 || sink.sent[0].GetKind() != "changeset.updated" {
		t.Fatalf("expected changeset.updated on retry, got %+v", sink.sent)
	}
	if _, seen := st.seenCS[cs.GetId()]; !seen {
		t.Fatal("seenCS should be populated after successful Send")
	}
}

func TestFingerprintFixesAndRunnerDeletion(t *testing.T) {
	// Changeset fingerprint detects approval subject swap (same count) and submitBlockedReason.
	csA := &corev1.Changeset{
		Id:        "cs_1",
		Status:    "draft",
		Approvals: []*corev1.ChangesetApproval{{PatchsetId: "ps_1", SubjectId: "user_bob"}},
	}
	csB := &corev1.Changeset{
		Id:        "cs_1",
		Status:    "draft",
		Approvals: []*corev1.ChangesetApproval{{PatchsetId: "ps_1", SubjectId: "user_carol"}},
	}
	if fingerprintChangeset(csA) == fingerprintChangeset(csB) {
		t.Fatal("changesetFingerprint failed to distinguish different approver subjects with same count")
	}
	csC := &corev1.Changeset{
		Id:                  "cs_1",
		Status:              "draft",
		Approvals:           csA.Approvals,
		SubmitBlockedReason: "missing check",
	}
	if fingerprintChangeset(csA) == fingerprintChangeset(csC) {
		t.Fatal("changesetFingerprint failed to distinguish submitBlockedReason")
	}

	// Check fingerprint detects startedAt, daemonId, detailsUrl, annotations.
	cr1 := &corev1.CheckRun{Id: "cr_1", Status: "running"}
	cr2 := &corev1.CheckRun{Id: "cr_1", Status: "running", DaemonId: "d_1", StartedAt: "2026-01-01T00:00:00Z"}
	if fingerprintCheck(cr1) == fingerprintCheck(cr2) {
		t.Fatal("checkFingerprint failed to distinguish daemonId/startedAt")
	}

	// AutoRun fingerprint detects outputs change.
	ar1 := storage.AutomationRun{ID: "ar_1", Status: "running", Outputs: map[string]string{"k": "v1"}}
	ar2 := storage.AutomationRun{ID: "ar_1", Status: "running", Outputs: map[string]string{"k": "v2"}}
	if fingerprintAutoRun(ar1) == fingerprintAutoRun(ar2) {
		t.Fatal("autoRunFingerprint failed to distinguish outputs change")
	}

	// Runner deletion emits runner.updated and removes deleted key from seenRunners.
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")

	var current []*corev1.AgentDaemon
	current = []*corev1.AgentDaemon{{Id: "d_1", Account: "acme", Name: "r1", Status: "online"}}
	sink := &failingThenOkSink{}
	st := &watchSessionState{
		deps: WatchDeps{
			Auth: mem.Auth,
			ListAccountRunners: func(context.Context, string, string) ([]*corev1.AgentDaemon, error) {
				return current, nil
			},
		},
		opts:        WatchSessionOptions{SubjectID: "user_alice", IncludeSnapshot: true},
		sendEvent:   sink.Send,
		seenRunners: map[string]string{},
	}
	if err := st.reconcileAccountRunners(ctx, "acme", "", "runner.updated", true, false); err != nil {
		t.Fatalf("reconcileAccountRunners(initial): %v", err)
	}
	if _, ok := st.seenRunners["acme/d_1"]; !ok {
		t.Fatal("expected acme/d_1 in seenRunners")
	}
	sink.sent = nil
	current = nil // runner deleted!
	if err := st.reconcileAccountRunners(ctx, "acme", "", "runner.updated", false, false); err != nil {
		t.Fatalf("reconcileAccountRunners(after delete): %v", err)
	}
	if _, ok := st.seenRunners["acme/d_1"]; ok {
		t.Fatal("deleted runner acme/d_1 remained in seenRunners")
	}
	if len(sink.sent) != 1 || sink.sent[0].GetKind() != "runner.updated" || sink.sent[0].GetEntityId() != "d_1" {
		t.Fatalf("expected runner.updated for deleted runner d_1, got %+v", sink.sent)
	}
}

type failingGetAutomationRunStore struct {
	storage.AutomationStore
	err error
}

func (f failingGetAutomationRunStore) GetAutomationRun(ctx context.Context, id string) (*storage.AutomationRun, error) {
	return nil, f.err
}

func TestWatchReconcileCheckRunFailsClosedOnAuthorizeError(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "public")
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: ref,
		Title:          "check fail closed",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: cs.GetBaseCommitId(),
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	cr, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      ps.GetId(),
		CheckName:       "private-check",
		Status:          "running",
		Provenance:      "automation",
		AutomationRunID: "arun_private",
		DaemonID:        "daemon_secret",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, cr.GetId(), "failed", 1, "sensitive private failure summary"); err != nil {
		t.Fatalf("UpdateCheckRunStatus: %v", err)
	}

	sink := &failingThenOkSink{}
	st := &watchSessionState{
		deps: WatchDeps{
			Auth:        mem.Auth,
			Changesets:  mem.Changesets,
			Slices:      mem.Slices,
			Checks:      mem.Checks,
			Automations: failingGetAutomationRunStore{AutomationStore: mem.Automations, err: errors.New("db timeout")},
		},
		opts: WatchSessionOptions{
			SubjectID:       "",
			IncludeSnapshot: true,
		},
		csIDs:       []string{cs.GetId()},
		csSet:       map[string]bool{cs.GetId(): true},
		sendEvent:   sink.Send,
		seenChecks:  map[string]checkFingerprint{},
		seenRuns:    map[string]autoRunFingerprint{},
		seenCS:      map[string]changesetFingerprint{},
		seenNotifs:  map[string]string{},
		seenRunners: map[string]string{},
		logOffsets:  map[string]int64{},
		forceCS:     map[string]bool{},
	}

	if err := st.reconcile(ctx, true); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	for _, ev := range sink.sent {
		if ev.GetKind() == "check.updated" {
			t.Fatalf("expected check.updated to fail closed when AuthorizeCheckRun errors, but emitted: %+v", ev.GetCheckRun())
		}
	}
	if _, seen := st.seenChecks[cr.GetId()]; seen {
		t.Fatal("seenChecks should not advance when AuthorizeCheckRun fails")
	}
}
