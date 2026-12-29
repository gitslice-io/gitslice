package notification

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/eventbus"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type recordingSink struct {
	mu     sync.Mutex
	events []*corev1.WatchEvent
	ch     chan *corev1.WatchEvent
}

func newRecordingSink() *recordingSink {
	return &recordingSink{ch: make(chan *corev1.WatchEvent, 256)}
}

func (s *recordingSink) Send(ev *corev1.WatchEvent) error {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	select {
	case s.ch <- ev:
	default:
	}
	return nil
}

func (s *recordingSink) waitEvent(t *testing.T, timeout time.Duration, pred func(*corev1.WatchEvent) bool) *corev1.WatchEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-s.ch:
			if pred(ev) {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for matching watch event")
			return nil
		}
	}
}

func seedNotificationWorkflowRun(t *testing.T, mem *memory.Stores, account, wfID, folder, runID, csID, psID, eventKind, triggeredBy string) storage.WorkflowRunRecord {
	t.Helper()
	ctx := context.Background()
	revDigest := "sha256:rev_" + runID
	_ = mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest:   revDigest,
		AccountID:        account,
		WorkflowID:       wfID,
		CompiledSpecJSON: `{}`,
		AuthorityDigest:  "sha256:auth_" + runID,
	})
	evID, _, err := mem.Workflows.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "evt_" + runID, AccountID: account, Kind: eventKind, RootEventID: "evt_" + runID, TrustLevel: "trusted",
	}, "", "", "", 0)
	if err != nil {
		t.Fatalf("IngestDeduplicatedEvent: %v", err)
	}
	invID := "inv_" + runID
	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID: invID, AccountID: account, WorkflowID: wfID, EventID: evID, RevisionDigest: revDigest, InvocationKey: runID, TrustLevel: "trusted", MaxAttempts: 1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation: %v", err)
	}
	run := storage.WorkflowRunRecord{
		ID:              runID,
		InvocationID:    invID,
		AccountID:       account,
		WorkflowID:      wfID,
		Folder:          folder,
		Action:          "bash",
		EventID:         evID,
		EventKind:       eventKind,
		ChangesetID:     csID,
		PatchsetID:      psID,
		TriggeredBy:     triggeredBy,
		ExecutionTarget: "hosted",
		TrustClass:      "hosted",
	}
	if err := mem.Workflows.CreateRootRun(ctx, run); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}
	if _, _, err := mem.Workflows.StartHostedRun(ctx, runID, "lease_"+runID, 0, time.Minute); err != nil {
		t.Fatalf("StartHostedRun: %v", err)
	}
	got, err := mem.Workflows.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	return got
}

func TestWatchSessionWorkflowLogsGapAndFrameSplitting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	hub := NewWatchHubWithEvents(nil, mem.DomainEvents)
	wfs := WrapWorkflowStore(mem.Workflows, hub)

	run := seedNotificationWorkflowRun(t, mem, "acme", "app/ci", "/acme/app", "wrun_log_1", "", "", "push", "user_alice")
	// Append 3 normal chunks plus one 130 KiB chunk to verify 64 KiB frame splitting.
	if _, _, err := wfs.AppendRunLog(ctx, run.ID, 1, 0, "stdout", "line-1\n"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := wfs.AppendRunLog(ctx, run.ID, 1, 0, "stderr", "line-2\n"); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", maxWatchLogFrameBytes*2+10)
	if _, _, err := wfs.AppendRunLog(ctx, run.ID, 1, 0, "stdout", big); err != nil {
		t.Fatal(err)
	}

	sink := newRecordingSink()
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(ctx, WatchDeps{
			Auth:         mem.Auth,
			Changesets:   mem.Changesets,
			Slices:       mem.Slices,
			Workflows:    wfs,
			DomainEvents: mem.DomainEvents,
			Watch:        hub,
		}, WatchSessionOptions{
			SubjectID:       "user_alice",
			LogRunIDs:       []string{run.ID},
			LogAfterSeq:     map[string]int64{run.ID: 1},
			IncludeSnapshot: true,
		}, sink)
	}()

	// Should receive seq=2 and split frames for seq=3 (3 frames <= 64 KiB each), then snapshot.
	snap := sink.waitEvent(t, 3*time.Second, func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })
	if snap == nil {
		t.Fatal("missing snapshot")
	}
	sink.mu.Lock()
	var seq2Seen bool
	var seq3Bytes int
	var seq3Frames int
	for _, ev := range sink.events {
		if ev.GetKind() != "run.log" {
			continue
		}
		if len(ev.GetLogChunk()) > maxWatchLogFrameBytes {
			t.Fatalf("run.log frame exceeded 64 KiB: %d", len(ev.GetLogChunk()))
		}
		switch ev.GetLogSeq() {
		case 1:
			t.Fatalf("unexpected seq=1 despite log_after_seq=1")
		case 2:
			seq2Seen = true
			if ev.GetLogStream() != "stderr" || ev.GetLogExecutionEpoch() != 1 {
				t.Fatalf("unexpected seq=2 event: %+v", ev)
			}
		case 3:
			seq3Frames++
			seq3Bytes += len(ev.GetLogChunk())
		}
	}
	sink.mu.Unlock()
	if !seq2Seen || seq3Frames != 3 || seq3Bytes != len(big) {
		t.Fatalf("seq2Seen=%v seq3Frames=%d seq3Bytes=%d want (true, 3, %d)", seq2Seen, seq3Frames, seq3Bytes, len(big))
	}

	// Live append delivers seq=4 immediately.
	if _, _, err := wfs.AppendRunLog(ctx, run.ID, 1, 0, "stdout", "live-4\n"); err != nil {
		t.Fatal(err)
	}
	ev4 := sink.waitEvent(t, 3*time.Second, func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "run.log" && ev.GetLogSeq() == 4
	})
	if ev4.GetLogChunk() != "live-4\n" {
		t.Fatalf("seq=4 chunk = %q", ev4.GetLogChunk())
	}
	cancel()
	<-done
}

func TestWatchSessionAccountWorkflowsAndClusterBusAndRevocation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sharedSl := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "shared"}, []string{"/acme/shared"}, "private")
	_, _ = mem.Slices.SetMember(ctx, sharedSl.GetId(), "user_bob", "writer", "user_alice")

	net := clusterbus.NewMemoryNetwork()
	busA := net.Node("node_a")
	busB := net.Node("node_b")
	hubA := NewWatchHubWithEvents(busA, mem.DomainEvents)
	hubB := NewWatchHubWithEvents(busB, mem.DomainEvents)
	unsub := busB.Subscribe(hubB.HandleClusterSignal)
	defer unsub()

	wfsA := WrapWorkflowStore(mem.Workflows, hubA)
	// Unauthorized outsider cannot subscribe to account_workflows.
	mem.AddPersonalAccount("user_eve", "eve")
	err := RunWatchSession(ctx, WatchDeps{
		Auth:      mem.Auth,
		Slices:    mem.Slices,
		Workflows: mem.Workflows,
		Watch:     hubB,
	}, WatchSessionOptions{
		SubjectID:        "user_eve",
		AccountWorkflows: []string{"acme"},
	}, newRecordingSink())
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for outsider, got %v", err)
	}

	sink := newRecordingSink()
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(ctx, WatchDeps{
			Auth:         mem.Auth,
			Slices:       mem.Slices,
			Workflows:    mem.Workflows,
			DomainEvents: mem.DomainEvents,
			Watch:        hubB,
		}, WatchSessionOptions{
			SubjectID:        "user_alice",
			AccountWorkflows: []string{"acme"},
			IncludeSnapshot:  true,
		}, sink)
	}()

	sink.waitEvent(t, 3*time.Second, func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	// Creating a run on replica A wakes watcher on replica B via clusterbus!
	_ = mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{RevisionDigest: "sha256:cb1", AccountID: "acme", WorkflowID: "shared/deploy"})
	evID, _, _ := mem.Workflows.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{ID: "evt_cb1", AccountID: "acme", Kind: "push", RootEventID: "evt_cb1", TrustLevel: "trusted"}, "", "", "", 0)
	_, _, _ = mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{ID: "inv_cb1", AccountID: "acme", WorkflowID: "shared/deploy", EventID: evID, RevisionDigest: "sha256:cb1", InvocationKey: "cb1", MaxAttempts: 1})
	if err := wfsA.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID: "wrun_cb1", InvocationID: "inv_cb1", AccountID: "acme", WorkflowID: "shared/deploy", Folder: "/acme/shared", Action: "bash", ExecutionTarget: "hosted", TrustClass: "hosted",
	}); err != nil {
		t.Fatal(err)
	}
	ev := sink.waitEvent(t, 3*time.Second, func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "account.workflows.updated" && ev.GetRunId() == "wrun_cb1"
	})
	if ev.GetWorkflowRun().GetWorkflowId() != "shared/deploy" {
		t.Fatalf("unexpected workflow_run event: %+v", ev.GetWorkflowRun())
	}

	cancel()
	<-done
}

func TestWatchSessionSeqCursorAndCheckVerdictsAndRunners(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	sl := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")
	hub := NewWatchHubWithEvents(nil, mem.DomainEvents)
	wfs := WrapWorkflowStore(mem.Workflows, hub)

	ref, _ := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sl.GetRef(),
		BaseCommitId:   ref.GetCommitId(),
		Title:          "watch check verdict",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: ref.GetCommitId(),
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	subj, err := mem.Workflows.CreateOrGetValidationSubject(ctx, storage.ValidationSubjectRecord{
		ID: "subj_w1", AccountID: "acme", SliceID: sl.GetId(), SubjectKind: "patchset",
		SubjectKey: cs.GetId() + ":" + ps.GetId(), ChangesetID: cs.GetId(), PatchsetID: ps.GetId(),
		ActiveGeneration: 1, ActiveRequirementSetID: "reqset_w1", Status: "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Workflows.CreateRequirementSet(ctx, storage.CheckRequirementSetRecord{
		ID: "reqset_w1", SubjectID: subj.ID, PolicyCommitID: ref.GetCommitId(), PolicyDigest: "d1", EvaluationGeneration: 1, EvaluationStatus: "ok",
	}, []storage.CheckRequirementRecord{{
		RequirementSetID: "reqset_w1", CheckKey: "app/test", ProducerMode: "external", Required: true, Applicability: "applicable",
	}}); err != nil {
		t.Fatal(err)
	}
	r1, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{SubjectID: "user_alice", Account: "acme", Name: "r1", Runtime: "bash", Version: "1.0"})
	if err != nil {
		t.Fatal(err)
	}

	sink := newRecordingSink()
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(ctx, WatchDeps{
			Auth:         mem.Auth,
			Changesets:   mem.Changesets,
			Slices:       mem.Slices,
			Workflows:    wfs,
			Runners:      mem.Runners,
			DomainEvents: mem.DomainEvents,
			Watch:        hub,
		}, WatchSessionOptions{
			SubjectID:       "user_alice",
			ChangesetIDs:    []string{cs.GetId()},
			AccountRunners:  []string{"acme"},
			IncludeSnapshot: true,
		}, sink)
	}()

	sink.waitEvent(t, 3*time.Second, func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "runner.updated" && ev.GetRunner().GetId() == r1.GetId()
	})
	sink.waitEvent(t, 3*time.Second, func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	if _, err := wfs.RecordCheckEvidenceAndVerdict(ctx, storage.CheckEvidenceRecord{
		ID: "ev_w1", SubjectID: subj.ID, RequirementSetID: "reqset_w1", CheckKey: "app/test",
		EvidenceKind: "external_attestation", ReportedStatus: "passed", ActorSubjectID: "user_alice",
	}, false); err != nil {
		t.Fatal(err)
	}
	verdictEv := sink.waitEvent(t, 3*time.Second, func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "check.updated" && ev.GetCheckVerdict().GetCheckKey() == "app/test"
	})
	if verdictEv.GetCheckVerdict().GetStatus() != "passed" || !strings.HasPrefix(verdictEv.GetCursor(), eventbus.SeqCursorPrefix) {
		t.Fatalf("unexpected verdict event: %+v", verdictEv)
	}
	cancel()
	<-done
}

func TestOperationalWorkflowNotificationsRulesAndDedupe(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	deps := WorkflowNotificationDeps{
		Auth:          mem.Auth,
		Slices:        mem.Slices,
		Workflows:     mem.Workflows,
		Notifications: mem.Notifications,
	}

	// 1. Manual run failure notifies triggering actor (bypassing self-suppression).
	runManual := seedNotificationWorkflowRun(t, mem, "acme", "ops/deploy", "/acme/ops", "wrun_m1", "", "", "manual", "user_alice")
	exit1 := 1
	_, _ = mem.Workflows.FinishRunAndPromoteStaged(ctx, runManual.ID, 1, "failure", "exit_code", &exit1)
	runManual, _ = mem.Workflows.GetRun(ctx, runManual.ID)
	NotifyWorkflowRunFinished(ctx, deps, runManual)
	NotifyWorkflowRunFinished(ctx, deps, runManual) // deduped!

	items, _, err := mem.Notifications.ListNotifications(ctx, "user_alice", false, 20)
	if err != nil || len(items) != 1 || items[0].Kind != storage.NotificationKindWorkflowRunFailed {
		t.Fatalf("manual failure notifications = %+v, err=%v", items, err)
	}

	// 2. Scheduled first failure notifies account owner; recovery emits recovered notification.
	runSchedFail := seedNotificationWorkflowRun(t, mem, "acme", "ops/nightly", "/acme/ops", "wrun_s1", "", "", storage.EventSchedule, "")
	_, _ = mem.Workflows.FinishRunAndPromoteStaged(ctx, runSchedFail.ID, 1, "failure", "exit_code", &exit1)
	runSchedFail, _ = mem.Workflows.GetRun(ctx, runSchedFail.ID)
	NotifyWorkflowRunFinished(ctx, deps, runSchedFail)

	time.Sleep(2 * time.Millisecond)
	runSchedOK := seedNotificationWorkflowRun(t, mem, "acme", "ops/nightly", "/acme/ops", "wrun_s2", "", "", storage.EventSchedule, "")
	exit0 := 0
	_, _ = mem.Workflows.FinishRunAndPromoteStaged(ctx, runSchedOK.ID, 1, "success", "none", &exit0)
	runSchedOK, _ = mem.Workflows.GetRun(ctx, runSchedOK.ID)
	NotifyWorkflowRunFinished(ctx, deps, runSchedOK)

	items, _, err = mem.Notifications.ListNotifications(ctx, "user_alice", false, 20)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, n := range items {
		kinds[n.Kind]++
	}
	if kinds[storage.NotificationKindWorkflowRunFailed] != 2 || kinds[storage.NotificationKindWorkflowRunRecovered] != 1 {
		t.Fatalf("unexpected scheduled notification kinds = %v (all=%+v)", kinds, items)
	}
	_ = fmt.Sprintf("verified %d notifications", len(items))
}
