package service

import (
	"context"
	"io"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeWatchStream struct {
	grpc.ServerStream
	ctx    context.Context
	events chan *corev1.WatchEvent
}

func (f *fakeWatchStream) Context() context.Context { return f.ctx }
func (f *fakeWatchStream) Send(ev *corev1.WatchEvent) error {
	select {
	case f.events <- ev:
		return nil
	case <-f.ctx.Done():
		return f.ctx.Err()
	}
}

type fakeConnectStream struct {
	grpc.ServerStream
	ctx  context.Context
	recv chan *corev1.RunnerMessage
	sent chan *corev1.ServerMessage
}

func (f *fakeConnectStream) Context() context.Context { return f.ctx }
func (f *fakeConnectStream) Send(msg *corev1.ServerMessage) error {
	select {
	case f.sent <- msg:
		return nil
	case <-f.ctx.Done():
		return f.ctx.Err()
	}
}
func (f *fakeConnectStream) Recv() (*corev1.RunnerMessage, error) {
	select {
	case msg, ok := <-f.recv:
		if !ok {
			return nil, io.EOF
		}
		return msg, nil
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

func seedWatchWorkflowRun(t *testing.T, ctx context.Context, wfStore storage.WorkflowV2Store, id, account, folder, wfID, csID, psID, phase string) storage.WorkflowRunRecord {
	t.Helper()
	revDigest := "sha256:watch_rev_" + id
	if err := wfStore.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest:   revDigest,
		AccountID:        account,
		WorkflowID:       wfID,
		CompiledSpecJSON: `{"id":"` + wfID + `","account":"` + account + `","folder":"` + folder + `","executor_kind":"bash","enabled":true}`,
	}); err != nil {
		t.Fatalf("PutRevision: %v", err)
	}
	evID := "wev_" + id
	if _, _, err := wfStore.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID:          evID,
		AccountID:   account,
		Kind:        "push",
		RootEventID: evID,
		TrustLevel:  "trusted",
		ChangesetID: csID,
		PatchsetID:  psID,
		CreatedAt:   time.Now().UTC(),
	}, wfID, "watch_test", "dedupe:"+id, time.Hour); err != nil {
		t.Fatalf("IngestDeduplicatedEvent: %v", err)
	}
	inv, _, err := wfStore.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_" + id,
		AccountID:      account,
		WorkflowID:     wfID,
		EventID:        evID,
		InvocationKey:  "inv:" + id,
		RevisionDigest: revDigest,
		AttemptsUsed:   1,
		MaxAttempts:    1,
		TrustLevel:     "trusted",
		Status:         "active",
	})
	if err != nil {
		t.Fatalf("CreateOrGetInvocation: %v", err)
	}
	initialPhase := phase
	initialEpoch := 1
	if phase == "running" {
		initialPhase = "queued"
		initialEpoch = 0
	}
	run := storage.WorkflowRunRecord{
		ID:              "wrun_" + id,
		AccountID:       account,
		WorkflowID:      wfID,
		InvocationID:    inv.ID,
		ParentScopeID:   "root",
		RootRunID:       "wrun_" + id,
		ScopeKey:        "root",
		IsRoot:          true,
		Attempt:         1,
		ExecutionEpoch:  initialEpoch,
		Folder:          folder,
		Action:          "bash",
		EventID:         evID,
		EventKind:       "push",
		ChangesetID:     csID,
		PatchsetID:      psID,
		Phase:           initialPhase,
		Conclusion:      "none",
		ExecutionTarget: "runner",
		TrustClass:      "pool",
		CreatedAt:       time.Now().UTC(),
	}
	if err := wfStore.CreateRootRun(ctx, run); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}
	if phase == "running" {
		claimed, _, err := wfStore.ClaimRunnerRun(ctx, run.ID, "rnr_watch", "rnr_watch/inst", "wls_"+id, 0, time.Minute, time.Minute)
		if err != nil {
			t.Fatalf("ClaimRunnerRun: %v", err)
		}
		return claimed
	}
	return run
}

func TestWatchEventsSnapshotLiveCheckWorkflowInboxAndHeartbeat(t *testing.T) {
	prevHB := notification.WatchHeartbeatInterval
	notification.WatchHeartbeatInterval = 30 * time.Millisecond
	t.Cleanup(func() { notification.WatchHeartbeatInterval = prevHB })

	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddAccountRole("user_bob", "acme", "writer")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     mem.Workflows,
		Notifications: mem.Notifications,
	}, mem.Objects, nil)

	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")
	headCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/acme/app/README.md", "hi\n")
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, headCommit, "feat: watch test", "/acme/app/README.md", "hello\n")

	ctx, cancel := context.WithCancel(alice)
	defer cancel()

	stream := &fakeWatchStream{ctx: ctx, events: make(chan *corev1.WatchEvent, 32)}
	done := make(chan error, 1)
	go func() {
		done <- h.Notification.WatchEvents(&corev1.WatchEventsRequest{
			ChangesetIds:     []string{cs.GetId()},
			AccountWorkflows: []string{"acme"},
			IncludeInbox:     true,
			IncludeSnapshot:  true,
		}, stream)
	}()

	waitFor := func(desc string, match func(*corev1.WatchEvent) bool) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-stream.events:
				if match(ev) {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}

	// 1. Initial snapshot completes.
	waitFor("snapshot marker", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	// 2. Keepalive heartbeat arrives during idle stretch.
	waitFor("heartbeat", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "heartbeat" })

	// 3. Check verdict creation and pass transition push live updates.
	if _, err := h.Check.ReportCheck(alice, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		CheckKey:    "app/test",
		Status:      "running",
		Summary:     "starting",
	}); err != nil {
		t.Fatalf("ReportCheck(running): %v", err)
	}
	waitFor("check running", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "check.updated" && ev.GetCheckVerdict().GetCheckKey() == "app/test" && ev.GetCheckVerdict().GetStatus() == "running"
	})
	if _, err := h.Check.ReportCheck(alice, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		CheckKey:    "app/test",
		Status:      "passed",
		Summary:     "all green",
	}); err != nil {
		t.Fatalf("ReportCheck(passed): %v", err)
	}
	waitFor("check passed", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "check.updated" && ev.GetCheckVerdict().GetCheckKey() == "app/test" && ev.GetCheckVerdict().GetStatus() == "passed"
	})

	// 4. Workflow run creation pushes live run.updated event.
	wfRun := seedWatchWorkflowRun(t, alice, h.Workflow.Workflows, "watch_deploy", "acme", "/acme/app", "app/deploy", cs.GetId(), ps.GetId(), "queued")
	waitFor("workflow run queued", func(ev *corev1.WatchEvent) bool {
		return (ev.GetKind() == "run.updated" || ev.GetKind() == "account.workflows.updated") && ev.GetWorkflowRun().GetId() == wfRun.ID
	})

	// 5. Bob approves Alice's changeset -> Alice receives both changeset.updated and notification.created.
	if _, err := h.Changeset.ApproveChangeset(bob, &corev1.ApproveChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("ApproveChangeset: %v", err)
	}
	waitFor("inbox notification", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "notification.created" && ev.GetNotification().GetKind() == storage.NotificationKindChangesetApproved
	})

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("WatchEvents returned error on cancel: %v", err)
	}
}

func TestWatchEventsAndRunnerConnectAuthzIsolation(t *testing.T) {
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_runner", "runner")
	mem.AddPersonalAccount("user_outsider", "outsider")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "secret"}
	secretSlice := mem.PutSlice(sliceRef, []string{"/acme/secret"}, "private")

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:        mem.Runners,
		Workflows:        mem.Workflows,
		Notifications: mem.Notifications,
	}, mem.Objects, nil)

	alice := subjectCtx("user_alice")
	outsider := subjectCtx("user_outsider")
	runnerCtx := subjectCtx("user_runner")

	headCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/acme/secret/data.txt", "top-secret\n")
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, headCommit, "secret change", "/acme/secret/data.txt", "v2\n")

	// 1. Outsider calling WatchEvents directly gets PermissionDenied.
	outsiderStream := &fakeWatchStream{ctx: outsider, events: make(chan *corev1.WatchEvent, 4)}
	err := h.Notification.WatchEvents(&corev1.WatchEventsRequest{ChangesetIds: []string{cs.GetId()}}, outsiderStream)
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for outsider WatchEvents, got %v", err)
	}

	// 2. Connect a shared runner as user_runner (who has NO read access to acme:secret),
	// even if we explicitly expose that runner to acme:secret for CI execution!
	connCtx, cancelConn := context.WithCancel(runnerCtx)
	defer cancelConn()
	connStream := &fakeConnectStream{
		ctx:  connCtx,
		recv: make(chan *corev1.RunnerMessage, 8),
		sent: make(chan *corev1.ServerMessage, 16),
	}
	connDone := make(chan error, 1)
	go func() {
		connDone <- h.Runner.Connect(connStream)
	}()

	connStream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Register{
			Register: &corev1.RegisterRunner{Name: "shared-runner", Runtime: workflowRunnerRuntime},
		},
	}
	regMsg := <-connStream.sent
	runnerID := regMsg.GetRegistered().GetRunnerId()
	if runnerID == "" {
		t.Fatal("expected runner_id on registration")
	}
	if err := mem.Runners.ExposeRunner(alice, runnerID, secretSlice.GetId(), "user_alice"); err != nil {
		t.Fatalf("ExposeRunner: %v", err)
	}

	// Runner tries to subscribe to acme:secret's changeset AND its own inbox.
	connStream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_SubscribeEvents{
			SubscribeEvents: &corev1.SubscribeEvents{
				ChangesetIds: []string{cs.GetId()},
				IncludeInbox: true,
			},
		},
	}

	// Wait for the initial snapshot marker (from IncludeInbox), then trigger a check on acme:secret.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-connStream.sent:
			ev := msg.GetEventNotice()
			if ev == nil {
				continue
			}
			if ev.GetChangesetId() == cs.GetId() {
				t.Fatalf("SECURITY VIOLATION: shared runner received event for private changeset it cannot read: %+v", ev)
			}
			if ev.GetKind() == "snapshot" {
				goto snapshotSeen
			}
		case <-deadline:
			t.Fatal("timed out waiting for runner snapshot")
		}
	}
snapshotSeen:

	if _, err := h.Check.ReportCheck(alice, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		CheckKey:    "secret/test",
		Status:      "passed",
	}); err != nil {
		t.Fatalf("ReportCheck: %v", err)
	}

	// Also deliver an inbox notification to user_runner to confirm the runner DOES receive its own authorized events.
	if _, _, err := h.Notification.Notifications.CreateNotification(alice, storage.Notification{
		RecipientSubjectID: "user_runner",
		Kind:               storage.NotificationKindChangesetApproved,
		ActorSubjectID:     "user_alice",
		Title:              "runner inbox event",
		DedupeKey:          "runner-inbox-1",
	}); err != nil {
		t.Fatalf("CreateNotification: %v", err)
	}

	gotInbox := false
	deadline = time.After(2 * time.Second)
	for !gotInbox {
		select {
		case msg := <-connStream.sent:
			ev := msg.GetEventNotice()
			if ev == nil {
				continue
			}
			if ev.GetChangesetId() == cs.GetId() || ev.GetCheckVerdict() != nil || ev.GetWorkflowRun() != nil {
				t.Fatalf("SECURITY VIOLATION: shared runner received unauthorized check event: %+v", ev)
			}
			if ev.GetKind() == "notification.created" && ev.GetNotification().GetTitle() == "runner inbox event" {
				gotInbox = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for runner's authorized inbox event")
		}
	}

	cancelConn()
	<-connDone
}

func TestWatchEventsCrossReplicaClusterBus(t *testing.T) {
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "svc"}
	mem.PutSlice(sliceRef, []string{"/acme/svc"}, "private")

	net := clusterbus.NewMemoryNetwork()
	busA := &notifyingBus{Bus: net.Node("pod-a"), subscribed: make(chan struct{})}
	busB := &notifyingBus{Bus: net.Node("pod-b"), subscribed: make(chan struct{})}

	baseStores := Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:        mem.Runners,
		Workflows:        mem.Workflows,
		Notifications: mem.Notifications,
	}
	podA := New(baseStores, mem.Objects, nil, Options{ClusterBus: busA})
	podB := New(baseStores, mem.Objects, nil, Options{ClusterBus: busB})

	busCtx, cancelBus := context.WithCancel(context.Background())
	defer cancelBus()
	go podA.Runner.runClusterBus(busCtx)
	go podB.Runner.runClusterBus(busCtx)
	<-busA.subscribed
	<-busB.subscribed

	alice := subjectCtx("user_alice")
	headCommit := commitSliceFile(t, alice, podA, mem, sliceRef, "/acme/svc/main.go", "package main\n")
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, podA, sliceRef, headCommit, "cross-replica watch", "/acme/svc/main.go", "package main // v2\n")

	watchCtx, cancelWatch := context.WithCancel(alice)
	defer cancelWatch()
	stream := &fakeWatchStream{ctx: watchCtx, events: make(chan *corev1.WatchEvent, 16)}
	done := make(chan error, 1)
	go func() {
		done <- podA.Notification.WatchEvents(&corev1.WatchEventsRequest{
			ChangesetIds:    []string{cs.GetId()},
			IncludeSnapshot: true,
		}, stream)
	}()

	// Wait for snapshot on podA.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-stream.events:
			if ev.GetKind() == "snapshot" {
				goto ready
			}
		case <-deadline:
			t.Fatal("timed out waiting for podA snapshot")
		}
	}
ready:

	// Report check verdict on podB -> podA's WatchEvents stream receives it via clusterbus!
	if _, err := podB.Check.ReportCheck(alice, &corev1.ReportExternalCheckRequest{
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		CheckKey:    "svc/ci",
		Status:      "passed",
	}); err != nil {
		t.Fatalf("podB ReportCheck: %v", err)
	}

	deadline = time.After(2 * time.Second)
	for {
		select {
		case ev := <-stream.events:
			if ev.GetKind() == "check.updated" && ev.GetCheckVerdict().GetCheckKey() == "svc/ci" && ev.GetCheckVerdict().GetStatus() == "passed" {
				cancelWatch()
				<-done
				return
			}
		case <-deadline:
			t.Fatal("podA WatchEvents did not receive check.updated from podB via clusterbus")
		}
	}
}

func TestWatchEventsCrossReplicaSliceRunnerAndLogs(t *testing.T) {
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "svc"}
	mem.PutSlice(sliceRef, []string{"/acme/svc"}, "private")

	net := clusterbus.NewMemoryNetwork()
	busA := &notifyingBus{Bus: net.Node("pod-a"), subscribed: make(chan struct{})}
	busB := &notifyingBus{Bus: net.Node("pod-b"), subscribed: make(chan struct{})}

	baseStores := Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:        mem.Runners,
		Workflows:        mem.Workflows,
		Notifications: mem.Notifications,
	}
	podA := New(baseStores, mem.Objects, nil, Options{ClusterBus: busA})
	podB := New(baseStores, mem.Objects, nil, Options{ClusterBus: busB})

	busCtx, cancelBus := context.WithCancel(context.Background())
	defer cancelBus()
	go podA.Runner.runClusterBus(busCtx)
	go podB.Runner.runClusterBus(busCtx)
	<-busA.subscribed
	<-busB.subscribed

	alice := subjectCtx("user_alice")
	headCommit := commitSliceFile(t, alice, podA, mem, sliceRef, "/acme/svc/main.go", "package main\n")
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, podA, sliceRef, headCommit, "cross-replica live", "/acme/svc/main.go", "package main // v2\n")
	wfRun := seedWatchWorkflowRun(t, alice, podB.Workflow.Workflows, "cross_build", "acme", "/acme/svc", "svc/build", cs.GetId(), ps.GetId(), "running")

	watchCtx, cancelWatch := context.WithCancel(alice)
	defer cancelWatch()
	stream := &fakeWatchStream{ctx: watchCtx, events: make(chan *corev1.WatchEvent, 32)}
	done := make(chan error, 1)
	go func() {
		done <- podA.Notification.WatchEvents(&corev1.WatchEventsRequest{
			SliceRefs:       []*corev1.SliceRef{sliceRef},
			AccountRunners:  []string{"acme"},
			LogRunIds:       []string{wfRun.ID},
			IncludeSnapshot: true,
		}, stream)
	}()

	waitFor := func(desc string, match func(*corev1.WatchEvent) bool) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-stream.events:
				if match(ev) {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}

	waitFor("podA snapshot", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	// 1. Slice event emitted on podB reaches podA via clusterbus.
	podB.watch.NotifySlice(alice, "acme", "svc", "issue.updated", "issue_77")
	evSlice := waitFor("cross-replica slice event", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "issue.updated" && ev.GetEntityId() == "issue_77"
	})
	if evSlice.GetSlice().GetAccount() != "acme" || evSlice.GetSlice().GetSlice() != "svc" {
		t.Fatalf("unexpected slice event: %+v", evSlice)
	}

	// 2. Runner registers on podB -> podA receives runner.updated with populated Runner.
	runnerCtx, cancelRunner := context.WithCancel(alice)
	defer cancelRunner()
	connStream := &fakeConnectStream{
		ctx:  runnerCtx,
		recv: make(chan *corev1.RunnerMessage, 8),
		sent: make(chan *corev1.ServerMessage, 16),
	}
	connDone := make(chan error, 1)
	go func() {
		connDone <- podB.Runner.Connect(connStream)
	}()
	// Register under a personal/administered account: alice's personal account is "alice",
	// so also test runner event on acme via podB.watch.NotifyRunner after RegisterRunner.
	connStream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Register{
			Register: &corev1.RegisterRunner{Name: "builder-1", Runtime: workflowRunnerRuntime, Version: "v0.6.0"},
		},
	}
	regMsg := <-connStream.sent
	if regMsg.GetRegistered().GetRunnerId() == "" {
		t.Fatal("expected registered runner_id")
	}
	acmeRunner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "acme-builder",
		Runtime:   workflowRunnerRuntime,
		Version:   "v0.6.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner acme: %v", err)
	}
	podB.watch.NotifyRunner(alice, "acme", acmeRunner.GetId(), "runner.updated")
	evRunner := waitFor("cross-replica runner.updated", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "runner.updated" && ev.GetRunner().GetId() == acmeRunner.GetId()
	})
	if evRunner.GetRunner().GetName() != "acme-builder" || evRunner.GetRunner().GetStatus() != "online" {
		t.Fatalf("unexpected runner payload: %+v", evRunner.GetRunner())
	}

	// 3. Workflow run log written on podB reaches podA via clusterbus KindWorkflowRunLog and tails storage.
	if _, _, err := podB.Workflow.Workflows.AppendRunLog(alice, wfRun.ID, 1, 1, "stdout", "building...\n"); err != nil {
		t.Fatalf("AppendRunLog: %v", err)
	}
	waitFor("cross-replica run.log", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "run.log" && ev.GetRunId() == wfRun.ID && ev.GetLogSeq() == 1 && ev.GetLogChunk() == "building...\n"
	})

	cancelRunner()
	<-connDone
	cancelWatch()
	if err := <-done; err != nil {
		t.Fatalf("WatchEvents error: %v", err)
	}
}

func TestRunnerConnectUnifiedSubscribeEventsTopicsAndAuthz(t *testing.T) {
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_outsider", "outsider")

	aliceSlice := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(aliceSlice, []string{"/acme/app"}, "private")
	outsiderSlice := &corev1.SliceRef{Account: "outsider", Slice: "priv"}
	mem.PutSlice(outsiderSlice, []string{"/outsider/priv"}, "private")

	h := New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:        mem.Runners,
		Workflows:        mem.Workflows,
		Notifications: mem.Notifications,
	}, mem.Objects, nil)

	alice := subjectCtx("user_alice")
	wfRun := seedWatchWorkflowRun(t, alice, h.Workflow.Workflows, "connect_sub", "acme", "/acme/app", "app/ci", "", "", "running")
	runID := wfRun.ID

	connCtx, cancelConn := context.WithCancel(alice)
	defer cancelConn()
	connStream := &fakeConnectStream{
		ctx:  connCtx,
		recv: make(chan *corev1.RunnerMessage, 8),
		sent: make(chan *corev1.ServerMessage, 32),
	}
	connDone := make(chan error, 1)
	go func() {
		connDone <- h.Runner.Connect(connStream)
	}()

	connStream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Register{
			Register: &corev1.RegisterRunner{Name: "events-listener", Runtime: "events", Version: "v0.6.0"},
		},
	}
	regMsg := <-connStream.sent
	if regMsg.GetRegistered().GetRunnerId() == "" {
		t.Fatal("expected runner_id")
	}

	// Subscribe to both authorized (acme/app, alice runners, runID) and unauthorized (outsider/priv, outsider runners).
	connStream.recv <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_SubscribeEvents{
			SubscribeEvents: &corev1.SubscribeEvents{
				SliceRefs:      []*corev1.SliceRef{aliceSlice, outsiderSlice},
				AccountRunners: []string{"alice", "outsider"},
				LogRunIds:      []string{runID},
			},
		},
	}

	waitEvent := func(desc string, match func(*corev1.WatchEvent) bool) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case msg := <-connStream.sent:
				ev := msg.GetEventNotice()
				if ev == nil {
					continue
				}
				if ev.GetAccount() == "outsider" || ev.GetSlice().GetAccount() == "outsider" {
					t.Fatalf("SECURITY VIOLATION: received unauthorized outsider event over Connect: %+v", ev)
				}
				if match(ev) {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}

	// Initial snapshot includes alice's connected events-listener runner.
	waitEvent("alice runner snapshot", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "runner.updated" && ev.GetRunner().GetName() == "events-listener"
	})
	waitEvent("snapshot marker", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	// Emit both unauthorized outsider slice/runner events and authorized alice events.
	h.watch.NotifySlice(alice, "outsider", "priv", "issue.updated", "secret_1")
	h.watch.NotifyRunner(alice, "outsider", "runner_secret", "runner.updated")
	h.watch.NotifySlice(alice, "acme", "app", "release.updated", "rel_1")
	if _, _, err := h.Workflow.Workflows.AppendRunLog(alice, runID, 1, 1, "stdout", "step ok\n"); err != nil {
		t.Fatalf("AppendRunLog: %v", err)
	}

	var sawRelease, sawLog bool
	deadline := time.After(3 * time.Second)
	for !sawRelease || !sawLog {
		select {
		case msg := <-connStream.sent:
			ev := msg.GetEventNotice()
			if ev == nil {
				continue
			}
			if ev.GetAccount() == "outsider" || ev.GetSlice().GetAccount() == "outsider" {
				t.Fatalf("SECURITY VIOLATION: received unauthorized outsider event over Connect: %+v", ev)
			}
			if ev.GetKind() == "release.updated" && ev.GetEntityId() == "rel_1" {
				sawRelease = true
			}
			if ev.GetKind() == "run.log" && ev.GetRunId() == runID && ev.GetLogChunk() == "step ok\n" {
				sawLog = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for authorized Connect events: sawRelease=%v sawLog=%v", sawRelease, sawLog)
		}
	}

	cancelConn()
	<-connDone
}
