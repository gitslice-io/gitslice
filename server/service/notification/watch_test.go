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

func TestWatchHubSliceRunnerAndRunLogSignals(t *testing.T) {
	hub := NewWatchHub(nil)

	sliceCh, unsubSlice := hub.Subscribe(watchTopicSlice("Acme", "App"))
	defer unsubSlice()
	runnerCh, unsubRunner := hub.Subscribe(watchTopicRunners("Acme"))
	defer unsubRunner()
	logCh, unsubLog := hub.Subscribe(watchTopicRunLog("arun_1"))
	defer unsubLog()

	ctx := context.Background()
	hub.NotifySlice(ctx, "Acme", "App", "issue.updated", "issue_7")
	if sig := <-sliceCh; sig.Kind != "issue.updated" || sig.Account != "acme" || sig.Slice != "app" || sig.EntityID != "issue_7" {
		t.Fatalf("slice signal = %+v", sig)
	}

	hub.NotifyRunner(ctx, "ACME", "daemon_9", "runner.updated")
	if sig := <-runnerCh; sig.Kind != "runner.updated" || sig.Account != "acme" || sig.EntityID != "daemon_9" {
		t.Fatalf("runner signal = %+v", sig)
	}

	hub.NotifyRunLog(ctx, "arun_1", 5, "compiling...\n")
	if sig := <-logCh; sig.Kind != "run.log" || sig.RunID != "arun_1" || sig.Offset != 5 || sig.Chunk != "compiling...\n" {
		t.Fatalf("run log signal = %+v", sig)
	}

	// Cross-replica clusterbus signals map cleanly into local WatchHub topics.
	hub.HandleClusterSignal(clusterbus.Signal{
		Kind:   clusterbus.KindSliceEvent,
		Target: "acme/app",
		Ref:    "release.updated|rel_3",
	})
	if sig := <-sliceCh; sig.Kind != "release.updated" || sig.Account != "acme" || sig.Slice != "app" || sig.EntityID != "rel_3" {
		t.Fatalf("cluster slice signal = %+v", sig)
	}

	hub.HandleClusterSignal(clusterbus.Signal{
		Kind:   clusterbus.KindRunnerEvent,
		Target: "acme",
		Ref:    "runner.updated|daemon_10",
	})
	if sig := <-runnerCh; sig.Kind != "runner.updated" || sig.Account != "acme" || sig.EntityID != "daemon_10" {
		t.Fatalf("cluster runner signal = %+v", sig)
	}

	hub.HandleClusterSignal(clusterbus.Signal{
		Kind:   clusterbus.KindRunLog,
		Target: "arun_1",
	})
	if sig := <-logCh; sig.Kind != "run.log" || sig.RunID != "arun_1" || sig.Chunk != "" {
		t.Fatalf("cluster run log signal = %+v", sig)
	}

	// Existing KindCheckLog bridges into WatchHub runlog topic as well.
	checkLogCh, unsubCheckLog := hub.Subscribe(watchTopicRunLog("chk_42"))
	defer unsubCheckLog()
	hub.HandleClusterSignal(clusterbus.Signal{
		Kind:   clusterbus.KindCheckLog,
		Target: "chk_42",
	})
	if sig := <-checkLogCh; sig.Kind != "run.log" || sig.RunID != "chk_42" || sig.Chunk != "" {
		t.Fatalf("cluster check log signal = %+v", sig)
	}
}

func TestRunWatchSessionCapsAndStrictAuthzForNewTargets(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_outsider", "outsider")

	privRef := &corev1.SliceRef{Account: "acme", Slice: "secret"}
	mem.PutSlice(privRef, []string{"/acme/secret"}, "private")

	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: privRef,
		Title:          "private cs",
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}
	_, head, err := mem.Repository.EnsureAccountRef(ctx, "acme")
	if err != nil {
		t.Fatalf("EnsureAccountRef: %v", err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: head,
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	checkRun, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "secret/test",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	autoRuns, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "deploy",
		Folder:       "/acme/secret",
		Action:       "bash",
		EventID:      "ev_authz",
		EventKind:    "push",
		Status:       storage.AutomationRunRunning,
	}})
	if err != nil || len(autoRuns) != 1 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}

	hub := NewWatchHub(nil)
	deps := WatchDeps{
		Auth:        mem.Auth,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Checks:      mem.Checks,
		Automations: mem.Automations,
		Agents:      mem.Agents,
		Watch:       hub,
	}
	sink := chanEventSink{ctx: ctx, events: make(chan *corev1.WatchEvent, 8)}

	// Invalid since_cursor rejected.
	if err := RunWatchSession(ctx, deps, WatchSessionOptions{
		SubjectID:   "user_alice",
		SliceRefs:   []*corev1.SliceRef{privRef},
		SinceCursor: "not-a-timestamp",
	}, sink); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid since_cursor = %v, want InvalidArgument", err)
	}

	// Subscription caps enforced.
	tooManySlices := make([]*corev1.SliceRef, maxWatchSlices+1)
	for i := range tooManySlices {
		tooManySlices[i] = &corev1.SliceRef{Account: "acme", Slice: fmt.Sprintf("s%d", i)}
	}
	if err := RunWatchSession(ctx, deps, WatchSessionOptions{
		SubjectID: "user_alice",
		SliceRefs: tooManySlices,
	}, sink); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("too many slice_refs = %v, want InvalidArgument", err)
	}

	tooManyAccounts := make([]string, maxWatchAccountRunners+1)
	for i := range tooManyAccounts {
		tooManyAccounts[i] = fmt.Sprintf("acct-%d", i)
	}
	if err := RunWatchSession(ctx, deps, WatchSessionOptions{
		SubjectID:      "user_alice",
		AccountRunners: tooManyAccounts,
	}, sink); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("too many account_runners = %v, want InvalidArgument", err)
	}

	tooManyLogs := make([]string, maxWatchLogRuns+1)
	for i := range tooManyLogs {
		tooManyLogs[i] = fmt.Sprintf("arun_%d", i)
	}
	if err := RunWatchSession(ctx, deps, WatchSessionOptions{
		SubjectID: "user_alice",
		LogRunIDs: tooManyLogs,
	}, sink); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("too many log_run_ids = %v, want InvalidArgument", err)
	}

	// Outsider rejected on private slice_refs, account_runners, check log_run_ids, automation log_run_ids, and missing run.
	if err := RunWatchSession(ctx, deps, WatchSessionOptions{
		SubjectID: "user_outsider",
		SliceRefs: []*corev1.SliceRef{privRef},
	}, sink); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider slice_refs = %v, want PermissionDenied", err)
	}
	if err := RunWatchSession(ctx, deps, WatchSessionOptions{
		SubjectID:      "user_outsider",
		AccountRunners: []string{"acme"},
	}, sink); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider account_runners = %v, want PermissionDenied", err)
	}
	if err := RunWatchSession(ctx, deps, WatchSessionOptions{
		SubjectID: "user_outsider",
		LogRunIDs: []string{checkRun.GetId()},
	}, sink); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider check log_run_id = %v, want PermissionDenied", err)
	}
	if err := RunWatchSession(ctx, deps, WatchSessionOptions{
		SubjectID: "user_outsider",
		LogRunIDs: []string{autoRuns[0].ID},
	}, sink); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider automation log_run_id = %v, want PermissionDenied", err)
	}
	if err := RunWatchSession(ctx, deps, WatchSessionOptions{
		SubjectID: "user_alice",
		LogRunIDs: []string{"arun_does_not_exist"},
	}, sink); status.Code(err) != codes.NotFound {
		t.Fatalf("missing log_run_id = %v, want NotFound", err)
	}
}

func TestRunWatchSessionSliceRunnerLogsAndSinceCursorCatchUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")

	hub := NewWatchHub(nil)
	autos := WrapAutomationStore(mem.Automations, hub)
	notifs := WrapNotificationStore(mem.Notifications, hub)

	daemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "mac-mini",
		Runtime:   "automation",
		Version:   "v0.5.0",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}
	runs, err := autos.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "build",
		Folder:       "/acme/app",
		Action:       "bash",
		EventID:      "ev_log",
		EventKind:    "push",
		Status:       storage.AutomationRunRunning,
	}})
	if err != nil || len(runs) != 1 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	runID := runs[0].ID
	if _, err := autos.AppendAutomationRunLog(ctx, runID, "stdout", "line 1\n"); err != nil {
		t.Fatalf("AppendAutomationRunLog 1: %v", err)
	}

	events := make(chan *corev1.WatchEvent, 32)
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(ctx, WatchDeps{
			Auth:          mem.Auth,
			Slices:        mem.Slices,
			Automations:   autos,
			Notifications: notifs,
			Agents:        mem.Agents,
			Watch:         hub,
		}, WatchSessionOptions{
			SubjectID:       "user_alice",
			SliceRefs:       []*corev1.SliceRef{sliceRef},
			AccountRunners:  []string{"acme"},
			LogRunIDs:       []string{runID},
			IncludeSnapshot: true,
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

	// Snapshot includes current runner, existing log chunk, and snapshot marker — all with monotonic cursors.
	evRunnerSnap := waitFor("runner snapshot", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "runner.updated" && ev.GetRunner().GetId() == daemon.GetId()
	})
	evLogSnap := waitFor("log snapshot", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "run.log" && ev.GetRunId() == runID && ev.GetLogOffset() == 1 && ev.GetLogChunk() == "line 1\n"
	})
	evSnap := waitFor("snapshot marker", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "snapshot"
	})
	if evRunnerSnap.GetCursor() == "" || evLogSnap.GetCursor() == "" || evSnap.GetCursor() == "" {
		t.Fatalf("expected non-empty cursors: runner=%q log=%q snap=%q", evRunnerSnap.GetCursor(), evLogSnap.GetCursor(), evSnap.GetCursor())
	}
	if !(evRunnerSnap.GetCursor() < evLogSnap.GetCursor() && evLogSnap.GetCursor() < evSnap.GetCursor()) {
		t.Fatalf("expected strictly monotonic cursors: %q < %q < %q", evRunnerSnap.GetCursor(), evLogSnap.GetCursor(), evSnap.GetCursor())
	}

	// Live slice event kinds deliver slice, account, and entity_id.
	for _, tc := range []struct {
		kind     string
		entityID string
	}{
		{"review.updated", "thread_1"},
		{"issue.updated", "42"},
		{"release.updated", "rel_9"},
		{"mirror.updated", "mir_1"},
	} {
		hub.NotifySlice(ctx, "acme", "app", tc.kind, tc.entityID)
		ev := waitFor("slice "+tc.kind, func(ev *corev1.WatchEvent) bool {
			return ev.GetKind() == tc.kind && ev.GetEntityId() == tc.entityID
		})
		if ev.GetSlice().GetAccount() != "acme" || ev.GetSlice().GetSlice() != "app" || ev.GetAccount() != "acme" {
			t.Fatalf("slice event metadata = %+v", ev)
		}
	}

	// Live runner update populates WatchEvent.runner.
	if err := mem.Agents.SetDaemonStatus(ctx, daemon.GetId(), "offline"); err != nil {
		t.Fatalf("SetDaemonStatus: %v", err)
	}
	hub.NotifyRunner(ctx, "acme", daemon.GetId(), "runner.updated")
	evRunnerLive := waitFor("live runner offline", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "runner.updated" && ev.GetRunner().GetStatus() == "offline"
	})
	if evRunnerLive.GetAccount() != "acme" || evRunnerLive.GetEntityId() != daemon.GetId() {
		t.Fatalf("runner live event = %+v", evRunnerLive)
	}

	// Live log append via WrapAutomationStore streams incremental chunk at offset 2.
	if _, err := autos.AppendAutomationRunLog(ctx, runID, "stdout", "line 2\n"); err != nil {
		t.Fatalf("AppendAutomationRunLog 2: %v", err)
	}
	waitFor("live run.log line 2", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "run.log" && ev.GetRunId() == runID && ev.GetLogOffset() == 2 && ev.GetLogChunk() == "line 2\n"
	})

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunWatchSession returned error: %v", err)
	}

	// Reconnect with since_cursor from evSnap: create a new notification and log line AFTER evSnap.Cursor,
	// verify catch-up emits ONLY items after since_cursor (not line 1).
	time.Sleep(5 * time.Millisecond)
	if _, err := autos.AppendAutomationRunLog(context.Background(), runID, "stdout", "line 3\n"); err != nil {
		t.Fatalf("AppendAutomationRunLog 3: %v", err)
	}
	if _, _, err := notifs.CreateNotification(context.Background(), storage.Notification{
		RecipientSubjectID: "user_alice",
		Kind:               storage.NotificationKindChangesetApproved,
		Title:              "after-cursor",
		DedupeKey:          "after-cursor-1",
	}); err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	events2 := make(chan *corev1.WatchEvent, 16)
	done2 := make(chan error, 1)
	go func() {
		done2 <- RunWatchSession(ctx2, WatchDeps{
			Auth:          mem.Auth,
			Automations:   autos,
			Notifications: notifs,
			Watch:         hub,
		}, WatchSessionOptions{
			SubjectID:    "user_alice",
			IncludeInbox: true,
			LogRunIDs:    []string{runID},
			SinceCursor:  evSnap.GetCursor(),
		}, chanEventSink{ctx: ctx2, events: events2})
	}()

	var sawLine3, sawNotif, sawCatchUpSnap bool
	deadline := time.After(2 * time.Second)
	for !sawCatchUpSnap {
		select {
		case ev := <-events2:
			if ev.GetKind() == "run.log" && ev.GetLogOffset() == 1 {
				t.Fatalf("since_cursor catch-up unexpectedly re-emitted old line 1: %+v", ev)
			}
			if ev.GetKind() == "run.log" && ev.GetLogOffset() == 3 && ev.GetLogChunk() == "line 3\n" {
				sawLine3 = true
			}
			if ev.GetKind() == "notification.created" && ev.GetNotification().GetTitle() == "after-cursor" {
				sawNotif = true
			}
			if ev.GetKind() == "snapshot" {
				sawCatchUpSnap = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for since_cursor catch-up")
		}
	}
	if !sawLine3 || !sawNotif {
		t.Fatalf("catch-up missing expected events: sawLine3=%v sawNotif=%v", sawLine3, sawNotif)
	}
	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("second RunWatchSession error: %v", err)
	}
}

func TestRunWatchSessionReviewUpdatedAndChangesetInfoEdits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")

	hub := NewWatchHub(nil)
	csStore := WrapChangesetStore(mem.Changesets, hub)
	cs, err := csStore.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		Title:          "initial title",
		Description:    "initial desc",
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}

	deps := WatchDeps{
		Auth:       mem.Auth,
		Changesets: csStore,
		Slices:     mem.Slices,
		Watch:      hub,
	}

	csEvents := make(chan *corev1.WatchEvent, 16)
	sliceEvents := make(chan *corev1.WatchEvent, 16)
	doneCS := make(chan error, 1)
	doneSlice := make(chan error, 1)
	go func() {
		doneCS <- RunWatchSession(ctx, deps, WatchSessionOptions{
			SubjectID:       "user_alice",
			ChangesetIDs:    []string{cs.GetId()},
			IncludeSnapshot: true,
		}, chanEventSink{ctx: ctx, events: csEvents})
	}()
	go func() {
		doneSlice <- RunWatchSession(ctx, deps, WatchSessionOptions{
			SubjectID:       "user_alice",
			SliceRefs:       []*corev1.SliceRef{sliceRef},
			IncludeSnapshot: true,
		}, chanEventSink{ctx: ctx, events: sliceEvents})
	}()

	waitOn := func(ch <-chan *corev1.WatchEvent, desc string, match func(*corev1.WatchEvent) bool) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case ev := <-ch:
				if match(ev) {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}

	waitOn(csEvents, "cs snapshot", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })
	waitOn(sliceEvents, "slice snapshot", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	// 1. review.updated reaches BOTH changeset_ids-only and slice_refs watchers with ChangesetId == cs.GetId().
	hub.NotifyChangeset(ctx, cs.GetId(), "review.updated")
	hub.NotifySlice(ctx, "acme", "app", "review.updated", cs.GetId())

	evCSReview := waitOn(csEvents, "cs review.updated", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "review.updated"
	})
	if evCSReview.GetChangesetId() != cs.GetId() || evCSReview.GetEntityId() != cs.GetId() || evCSReview.GetSlice().GetSlice() != "app" {
		t.Fatalf("cs review.updated = %+v, want ChangesetId=%q EntityId=%q slice=acme/app", evCSReview, cs.GetId(), cs.GetId())
	}

	evSliceReview := waitOn(sliceEvents, "slice review.updated", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "review.updated"
	})
	if evSliceReview.GetChangesetId() != cs.GetId() || evSliceReview.GetEntityId() != cs.GetId() {
		t.Fatalf("slice review.updated = %+v, want ChangesetId=%q EntityId=%q", evSliceReview, cs.GetId(), cs.GetId())
	}

	// 2. Changeset title/description edit triggers changeset.updated on changeset_ids watcher.
	newTitle := "renamed title"
	newDesc := "updated description"
	if _, err := csStore.UpdateInfo(ctx, cs.GetId(), &newTitle, &newDesc); err != nil {
		t.Fatalf("UpdateInfo: %v", err)
	}
	hub.NotifyChangeset(ctx, cs.GetId(), "changeset.updated")
	evEdit := waitOn(csEvents, "cs info edit", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "changeset.updated" && ev.GetChangeset().GetTitle() == newTitle
	})
	if evEdit.GetChangeset().GetDescription() != newDesc {
		t.Fatalf("edited changeset description = %q, want %q", evEdit.GetChangeset().GetDescription(), newDesc)
	}

	cancel()
	if err := <-doneCS; err != nil {
		t.Fatalf("doneCS error: %v", err)
	}
	if err := <-doneSlice; err != nil {
		t.Fatalf("doneSlice error: %v", err)
	}
}
