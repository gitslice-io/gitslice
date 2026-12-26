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
	recv chan *corev1.DaemonMessage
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
func (f *fakeConnectStream) Recv() (*corev1.DaemonMessage, error) {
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

func TestWatchEventsSnapshotLiveCheckAutomationInboxAndHeartbeat(t *testing.T) {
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Automations:   mem.Automations,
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
			ChangesetIds:    []string{cs.GetId()},
			IncludeInbox:    true,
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

	// 1. Initial snapshot completes.
	waitFor("snapshot marker", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	// 2. Keepalive heartbeat arrives during idle stretch.
	waitFor("heartbeat", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "heartbeat" })

	// 3. Check run creation and pass transition push live updates.
	run, err := h.Check.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "app/test",
		Status:      "queued",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	waitFor("check queued", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "check.updated" && ev.GetCheckRun().GetId() == run.GetId() && ev.GetCheckRun().GetStatus() == "queued"
	})
	if _, err := h.Check.Checks.UpdateCheckRunStatus(alice, run.GetId(), "passed", 0, "all green"); err != nil {
		t.Fatalf("UpdateCheckRunStatus: %v", err)
	}
	waitFor("check passed", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "check.updated" && ev.GetCheckRun().GetId() == run.GetId() && ev.GetCheckRun().GetStatus() == "passed"
	})

	// 4. Automation run update pushes live automation.updated event.
	createdRuns, err := h.Automation.Automations.CreateAutomationRuns(alice, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "app/deploy",
		Folder:       "/acme/app",
		Action:       "bash",
		EventID:      "ev_1",
		EventKind:    "push",
		ChangesetID:  cs.GetId(),
		Status:       storage.AutomationRunQueued,
	}})
	if err != nil || len(createdRuns) != 1 {
		t.Fatalf("CreateAutomationRuns: %v (%d)", err, len(createdRuns))
	}
	waitFor("automation queued", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "automation.updated" && ev.GetAutomationRun().GetId() == createdRuns[0].ID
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

func TestStreamCheckRunEmitsKeepaliveHeartbeat(t *testing.T) {
	prevHB := checkLogHeartbeatInterval
	checkLogHeartbeatInterval = 25 * time.Millisecond
	t.Cleanup(func() { checkLogHeartbeatInterval = prevHB })

	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "private")

	h := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Agents:     mem.Agents,
		Checks:     mem.Checks,
	}, mem.Objects, nil)

	alice := subjectCtx("user_alice")
	headCommit := commitSliceFile(t, alice, h, mem, sliceRef, "/acme/app/a.txt", "1\n")
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, sliceRef, headCommit, "hb test", "/acme/app/a.txt", "2\n")

	run, err := h.Check.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "app/build",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}

	ctx, cancel := context.WithCancel(alice)
	defer cancel()
	logStream := &fakeCheckLogStream{ctx: ctx, logs: make(chan *corev1.CheckRunLog, 16)}
	done := make(chan error, 1)
	go func() {
		done <- h.Check.streamCheckRun(&corev1.StreamCheckRunRequest{RunId: run.GetId()}, logStream)
	}()

	select {
	case frame := <-logStream.logs:
		if frame.GetStream() != "heartbeat" || frame.GetChunk() != "" {
			t.Fatalf("expected heartbeat frame, got %+v", frame)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StreamCheckRun heartbeat frame")
	}

	// Mark run terminal -> StreamCheckRun closes cleanly.
	if _, err := h.Check.Checks.UpdateCheckRunStatus(alice, run.GetId(), "passed", 0, "done"); err != nil {
		t.Fatalf("UpdateCheckRunStatus: %v", err)
	}
	h.Check.checkLogs.Publish(run.GetId(), nil)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StreamCheckRun returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StreamCheckRun did not exit after run completed")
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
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

	// 2. Connect a shared runner daemon as user_runner (who has NO read access to acme:secret),
	// even if we explicitly expose that daemon to acme:secret for CI execution!
	connCtx, cancelConn := context.WithCancel(runnerCtx)
	defer cancelConn()
	connStream := &fakeConnectStream{
		ctx:  connCtx,
		recv: make(chan *corev1.DaemonMessage, 8),
		sent: make(chan *corev1.ServerMessage, 16),
	}
	connDone := make(chan error, 1)
	go func() {
		connDone <- h.Agent.Connect(connStream)
	}()

	connStream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_Register{
			Register: &corev1.RegisterDaemon{Name: "shared-runner", Runtime: "automation"},
		},
	}
	regMsg := <-connStream.sent
	daemonID := regMsg.GetRegistered().GetDaemonId()
	if daemonID == "" {
		t.Fatal("expected daemon_id on registration")
	}
	if err := mem.Agents.ExposeDaemon(alice, daemonID, secretSlice.GetId(), "user_alice"); err != nil {
		t.Fatalf("ExposeDaemon: %v", err)
	}

	// Runner tries to subscribe to acme:secret's changeset AND its own inbox.
	connStream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_SubscribeEvents{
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

	if _, err := h.Check.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "secret/test",
		Status:      "passed",
	}); err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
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
			if ev.GetChangesetId() == cs.GetId() || ev.GetCheckRun() != nil {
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Automations:   mem.Automations,
		Notifications: mem.Notifications,
	}
	podA := New(baseStores, mem.Objects, nil, Options{ClusterBus: busA})
	podB := New(baseStores, mem.Objects, nil, Options{ClusterBus: busB})

	busCtx, cancelBus := context.WithCancel(context.Background())
	defer cancelBus()
	go podA.Agent.runClusterBus(busCtx)
	go podB.Agent.runClusterBus(busCtx)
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

	// Mutate check run on podB -> podA's WatchEvents stream receives it via clusterbus!
	run, err := podB.Check.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "svc/ci",
		Status:      "passed",
	})
	if err != nil {
		t.Fatalf("podB CreateCheckRun: %v", err)
	}

	deadline = time.After(2 * time.Second)
	for {
		select {
		case ev := <-stream.events:
			if ev.GetKind() == "check.updated" && ev.GetCheckRun().GetId() == run.GetId() && ev.GetCheckRun().GetStatus() == "passed" {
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Automations:   mem.Automations,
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
	checkRun, err := podB.Check.Checks.CreateCheckRun(alice, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		CheckName:   "svc/build",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}

	watchCtx, cancelWatch := context.WithCancel(alice)
	defer cancelWatch()
	stream := &fakeWatchStream{ctx: watchCtx, events: make(chan *corev1.WatchEvent, 32)}
	done := make(chan error, 1)
	go func() {
		done <- podA.Notification.WatchEvents(&corev1.WatchEventsRequest{
			SliceRefs:       []*corev1.SliceRef{sliceRef},
			AccountRunners:  []string{"acme"},
			LogRunIds:       []string{checkRun.GetId()},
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

	// 2. Runner registers on podB -> podA receives runner.updated with populated AgentDaemon.
	runnerCtx, cancelRunner := context.WithCancel(alice)
	defer cancelRunner()
	connStream := &fakeConnectStream{
		ctx:  runnerCtx,
		recv: make(chan *corev1.DaemonMessage, 8),
		sent: make(chan *corev1.ServerMessage, 16),
	}
	connDone := make(chan error, 1)
	go func() {
		connDone <- podB.Runner.Connect(connStream)
	}()
	// Register under a personal/administered account: alice's personal account is "alice",
	// so also test runner event on acme via podB.watch.NotifyRunner after RegisterDaemon.
	connStream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_Register{
			Register: &corev1.RegisterDaemon{Name: "builder-1", Runtime: "automation", Version: "v0.6.0"},
		},
	}
	regMsg := <-connStream.sent
	if regMsg.GetRegistered().GetDaemonId() == "" {
		t.Fatal("expected registered daemon_id")
	}
	acmeDaemon, err := mem.Agents.RegisterDaemon(alice, storage.AgentDaemonInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "acme-builder",
		Runtime:   "automation",
		Version:   "v0.6.0",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon acme: %v", err)
	}
	podB.watch.NotifyRunner(alice, "acme", acmeDaemon.GetId(), "runner.updated")
	evRunner := waitFor("cross-replica runner.updated", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "runner.updated" && ev.GetRunner().GetId() == acmeDaemon.GetId()
	})
	if evRunner.GetRunner().GetName() != "acme-builder" || evRunner.GetRunner().GetStatus() != "online" {
		t.Fatalf("unexpected runner payload: %+v", evRunner.GetRunner())
	}

	// 3. Check run log written on podB reaches podA via clusterbus KindRunLog and tails storage.
	if _, err := podB.Check.Checks.AppendCheckRunLog(alice, checkRun.GetId(), 1, "stdout", "building...\n"); err != nil {
		t.Fatalf("AppendCheckRunLog: %v", err)
	}
	waitFor("cross-replica run.log", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "run.log" && ev.GetRunId() == checkRun.GetId() && ev.GetLogOffset() == 1 && ev.GetLogChunk() == "building...\n"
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
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Automations:   mem.Automations,
		Notifications: mem.Notifications,
	}, mem.Objects, nil)

	alice := subjectCtx("user_alice")
	runs, err := h.Automation.Automations.CreateAutomationRuns(alice, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "ci",
		Folder:       "/acme/app",
		Action:       "bash",
		EventID:      "ev_connect_sub",
		EventKind:    "push",
		Status:       storage.AutomationRunRunning,
	}})
	if err != nil || len(runs) != 1 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	runID := runs[0].ID

	connCtx, cancelConn := context.WithCancel(alice)
	defer cancelConn()
	connStream := &fakeConnectStream{
		ctx:  connCtx,
		recv: make(chan *corev1.DaemonMessage, 8),
		sent: make(chan *corev1.ServerMessage, 32),
	}
	connDone := make(chan error, 1)
	go func() {
		connDone <- h.Runner.Connect(connStream)
	}()

	connStream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_Register{
			Register: &corev1.RegisterDaemon{Name: "events-listener", Runtime: "events", Version: "v0.6.0"},
		},
	}
	regMsg := <-connStream.sent
	if regMsg.GetRegistered().GetDaemonId() == "" {
		t.Fatal("expected daemon_id")
	}

	// Subscribe to both authorized (acme/app, alice runners, runID) and unauthorized (outsider/priv, outsider runners).
	connStream.recv <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_SubscribeEvents{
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

	// Initial snapshot includes alice's connected events-listener daemon.
	waitEvent("alice runner snapshot", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "runner.updated" && ev.GetRunner().GetName() == "events-listener"
	})
	waitEvent("snapshot marker", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	// Emit both unauthorized outsider slice/runner events and authorized alice events.
	h.watch.NotifySlice(alice, "outsider", "priv", "issue.updated", "secret_1")
	h.watch.NotifyRunner(alice, "outsider", "daemon_secret", "runner.updated")
	h.watch.NotifySlice(alice, "acme", "app", "release.updated", "rel_1")
	if _, err := h.Automation.Automations.AppendAutomationRunLog(alice, runID, "stdout", "step ok\n"); err != nil {
		t.Fatalf("AppendAutomationRunLog: %v", err)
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
