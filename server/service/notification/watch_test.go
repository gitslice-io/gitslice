package notification

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type chanEventSink struct {
	ctx    context.Context
	events chan *corev1.WatchEvent
}

func (s chanEventSink) Send(ev *corev1.WatchEvent) error {
	select {
	case s.events <- ev:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func TestWatchHubLocalAndClusterSignals(t *testing.T) {
	hub := NewWatchHub(nil)

	csCh, unsubCS := hub.Subscribe(watchTopicChangeset("cs_1"))
	defer unsubCS()
	runCh, unsubRun := hub.Subscribe(watchTopicAutomationRun("arun_1"))
	defer unsubRun()
	parentCh, unsubParent := hub.Subscribe(watchTopicAutomationRun("arun_parent"))
	defer unsubParent()
	subjCh, unsubSubj := hub.Subscribe(watchTopicSubject("user_alice"))
	defer unsubSubj()

	ctx := context.Background()
	hub.NotifyChangeset(ctx, "cs_1", "check.updated")
	if sig := <-csCh; sig.Kind != "check.updated" {
		t.Fatalf("cs signal = %+v, want check.updated", sig)
	}

	hub.NotifyAutomationRun(ctx, storage.AutomationRun{
		ID:          "arun_1",
		ParentRunID: "arun_parent",
		ChangesetID: "cs_1",
	})
	if sig := <-runCh; sig.Kind != "automation.updated" {
		t.Fatalf("run signal = %+v, want automation.updated", sig)
	}
	if sig := <-parentCh; sig.Kind != "automation.updated" {
		t.Fatalf("parent signal = %+v, want automation.updated", sig)
	}
	if sig := <-csCh; sig.Kind != "automation.updated" {
		t.Fatalf("cs automation signal = %+v, want automation.updated", sig)
	}

	hub.NotifyNotification(ctx, "user_alice", "notif_1")
	if sig := <-subjCh; sig.Kind != "notification.created" {
		t.Fatalf("subj signal = %+v, want notification.created", sig)
	}

	hub.HandleClusterSignal(clusterbus.Signal{Kind: clusterbus.KindCommitPublished})
	if sig := <-subjCh; sig.Kind != clusterbus.KindCommitPublished {
		t.Fatalf("cluster commit signal = %+v, want %s", sig, clusterbus.KindCommitPublished)
	}
}

type fakePerRefChangesetStore struct {
	storage.ChangesetStore
	storage.DerivedIndexStore
	storage.PerRefOutboxStore
}

func TestWatchStoreWrappersPublishWakeupsAndPreserveInterfaces(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	hub := NewWatchHub(nil)

	// Preserves optional DerivedIndexStore and PerRefOutboxStore interfaces when present.
	wrappedCS := WrapChangesetStore(fakePerRefChangesetStore{ChangesetStore: mem.Changesets}, hub)
	if _, ok := wrappedCS.(storage.DerivedIndexStore); !ok {
		t.Fatal("WrapChangesetStore lost storage.DerivedIndexStore")
	}
	if _, ok := wrappedCS.(storage.PerRefOutboxStore); !ok {
		t.Fatal("WrapChangesetStore lost storage.PerRefOutboxStore")
	}

	checks := WrapCheckStore(mem.Checks, hub)
	autos := WrapAutomationStore(mem.Automations, hub)
	notifs := WrapNotificationStore(mem.Notifications, hub)

	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "watch store test",
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}

	csCh, unsubCS := hub.Subscribe(watchTopicChangeset(cs.GetId()))
	defer unsubCS()

	_, head, err := mem.Repository.EnsureAccountRef(ctx, "acme")
	if err != nil {
		t.Fatalf("EnsureAccountRef: %v", err)
	}
	ps, err := wrappedCS.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: head,
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	if sig := <-csCh; sig.Kind != "changeset.updated" {
		t.Fatalf("changeset wakeup = %+v, want changeset.updated", sig)
	}

	if _, err := checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "unit",
		Status:      "queued",
	}); err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	if sig := <-csCh; sig.Kind != "check.updated" {
		t.Fatalf("check wakeup = %+v, want check.updated", sig)
	}

	created, err := autos.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "deploy",
		Folder:       "/acme",
		Action:       "bash",
		EventID:      "ev_1",
		EventKind:    "push",
		ChangesetID:  cs.GetId(),
		Status:       storage.AutomationRunQueued,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: %v (%d)", err, len(created))
	}
	if sig := <-csCh; sig.Kind != "automation.updated" {
		t.Fatalf("automation wakeup = %+v, want automation.updated", sig)
	}

	subjCh, unsubSubj := hub.Subscribe(watchTopicSubject("user_alice"))
	defer unsubSubj()
	if _, _, err := notifs.CreateNotification(ctx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetApproved,
		Title:              "approved",
		DedupeKey:          "dedupe-1",
	}); err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}
	if sig := <-subjCh; sig.Kind != "notification.created" {
		t.Fatalf("notification wakeup = %+v, want notification.created", sig)
	}
}

func TestRunWatchSessionValidationAndFolderAuthCallback(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	hub := NewWatchHub(nil)

	sink := chanEventSink{ctx: ctx, events: make(chan *corev1.WatchEvent, 8)}

	if err := RunWatchSession(ctx, WatchDeps{}, WatchSessionOptions{SubjectID: "user_alice", IncludeInbox: true}, sink); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("nil hub = %v, want FailedPrecondition", err)
	}
	if err := RunWatchSession(ctx, WatchDeps{Watch: hub}, WatchSessionOptions{SubjectID: "user_alice"}, sink); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty targets = %v, want InvalidArgument", err)
	}

	tooMany := make([]string, maxWatchTargets+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("cs_%d", i)
	}
	if err := RunWatchSession(ctx, WatchDeps{Watch: hub}, WatchSessionOptions{
		SubjectID:    "user_alice",
		ChangesetIDs: tooMany,
	}, sink); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("too many targets = %v, want InvalidArgument", err)
	}

	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "deploy",
		Folder:       "/acme/restricted",
		Action:       "bash",
		EventID:      "ev_1",
		EventKind:    "push",
		Status:       storage.AutomationRunQueued,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}

	// Custom folder authorizer denies access even though user_alice owns the account.
	denyErr := status.Error(codes.PermissionDenied, "folder restricted")
	err = RunWatchSession(ctx, WatchDeps{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Watch:       hub,
		AuthorizeAutomationFolderRead: func(_ context.Context, subjectID, account, folder string) error {
			if subjectID == "user_alice" && account == "acme" && folder == "/acme/restricted" {
				return denyErr
			}
			return nil
		},
	}, WatchSessionOptions{
		SubjectID:        "user_alice",
		AutomationRunIDs: []string{created[0].ID},
	}, sink)
	if !errors.Is(err, denyErr) {
		t.Fatalf("expected custom folder authorizer error, got %v", err)
	}
}

func TestRunWatchSessionInboxOrderingAndHeartbeat(t *testing.T) {
	prevHB := WatchHeartbeatInterval
	WatchHeartbeatInterval = 25 * time.Millisecond
	t.Cleanup(func() { WatchHeartbeatInterval = prevHB })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	hub := NewWatchHub(nil)
	notifs := WrapNotificationStore(mem.Notifications, hub)

	n1, _, err := notifs.CreateNotification(ctx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetApproved,
		Title:              "first",
		DedupeKey:          "d1",
	})
	if err != nil {
		t.Fatalf("CreateNotification 1: %v", err)
	}
	if _, _, err := notifs.CreateNotification(ctx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetApproved,
		Title:              "second",
		DedupeKey:          "d2",
	}); err != nil {
		t.Fatalf("CreateNotification 2: %v", err)
	}
	// Mark first as read so initial snapshot emits only unread ("second").
	if _, err := notifs.MarkNotificationRead(ctx, "user_alice", n1.ID); err != nil {
		t.Fatalf("MarkNotificationRead: %v", err)
	}

	events := make(chan *corev1.WatchEvent, 16)
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(ctx, WatchDeps{
			Auth:          mem.Auth,
			Notifications: notifs,
			Watch:         hub,
		}, WatchSessionOptions{
			SubjectID:            "user_alice",
			IncludeInbox:         true,
			IncludeSnapshot:      true,
			IncludeInboxSnapshot: true,
			EmitHeartbeats:       true,
		}, chanEventSink{ctx: ctx, events: events})
	}()

	waitFor := func(desc string, match func(*corev1.WatchEvent) bool) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case ev := <-events:
				if match(ev) {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}

	ev := waitFor("unread snapshot notification", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "notification.created"
	})
	if ev.GetNotification().GetTitle() != "second" {
		t.Fatalf("snapshot notification title = %q, want second", ev.GetNotification().GetTitle())
	}
	waitFor("snapshot marker", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })
	waitFor("heartbeat", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "heartbeat" })

	// Creating a third notification wakes the live session immediately.
	if _, _, err := notifs.CreateNotification(ctx, storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetSubmitted,
		Title:              "third",
		DedupeKey:          "d3",
	}); err != nil {
		t.Fatalf("CreateNotification 3: %v", err)
	}
	waitFor("live notification", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "notification.created" && ev.GetNotification().GetTitle() == "third"
	})

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunWatchSession returned error on cancel: %v", err)
	}
}
