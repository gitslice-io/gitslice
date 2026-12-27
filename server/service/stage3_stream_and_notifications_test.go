package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestStage3Pipeline20StepsWithSkippedStepsAndTerminalNotification(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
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
		Automations:   mem.Automations,
		DomainEvents:  mem.DomainEvents,
	}, nil, nil, Options{AutomationEngine: engine})

	// Build a 20-step pipeline:
	// - Steps 1..5: if: success -> succeed
	// - Step 6: if: success -> fails
	// - Steps 7..15: if: success -> skipped (never create child runs!)
	// - Step 16: if: failure -> runs & succeeds
	// - Steps 17..19: if: success -> skipped
	// - Step 20: if: always -> runs & succeeds
	steps := make([]automations.StepSpec, 0, 20)
	for i := 1; i <= 20; i++ {
		cond := automations.StepIfSuccess
		if i == 16 {
			cond = automations.StepIfFailure
		} else if i == 20 {
			cond = automations.StepIfAlways
		}
		steps = append(steps, automations.StepSpec{
			ID:   fmt.Sprintf("step_%02d", i),
			Name: fmt.Sprintf("Step %d", i),
			If:   cond,
			Action: automations.Action{
				Kind: automations.ActionBash,
				Bash: &automations.BashAction{Run: "echo ok", RunsOn: []string{"ci"}},
			},
		})
	}
	specBytes, err := json.Marshal(automations.RunSpec{
		Name: "full-pipeline",
		Automation: automations.Automation{
			On: []string{automations.EventManual},
			Action: automations.Action{
				Kind:  automations.ActionSteps,
				Steps: steps,
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	payloadBytes, _ := json.Marshal(map[string]any{
		"sender": map[string]any{"subject_id": "user_alice", "username": "alice", "kind": "human"},
	})

	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "app/full-pipeline",
		Folder:       "/acme/app",
		Action:       automations.ActionSteps,
		EventID:      "ev_pipe_20",
		EventKind:    automations.EventManual,
		TriggeredBy:  "alice",
		Spec:         specBytes,
		Payload:      payloadBytes,
		Status:       storage.AutomationRunQueued,
		MaxAttempts:  1,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("create parent pipeline: %v", err)
	}
	parentID := created[0].ID

	// Kick off step 1 via Drain.
	engine.Drain(ctx)

	// Drive sequential execution through all materialized steps (1..6, 16, 20).
	for iter := 0; iter < 25; iter++ {
		parent, err := mem.Automations.GetAutomationRun(ctx, parentID)
		if err != nil {
			t.Fatalf("GetAutomationRun parent: %v", err)
		}
		if storage.AutomationRunFinal(parent.Status) {
			break
		}
		children, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
			ParentRunID: parentID,
			Limit:       30,
		})
		if err != nil {
			t.Fatalf("list children: %v", err)
		}
		progressed := false
		for _, ch := range children {
			if storage.AutomationRunFinal(ch.Status) {
				continue
			}
			targetStatus := storage.AutomationRunSucceeded
			targetErr := ""
			if ch.StepIndex == 6 {
				targetStatus = storage.AutomationRunFailed
				targetErr = "step 6 failed"
			}
			updated, uerr := mem.Automations.UpdateAutomationRun(ctx, ch.ID, storage.AutomationRunOpen, storage.AutomationRunUpdate{
				Status: targetStatus,
				Error:  targetErr,
			})
			if uerr != nil {
				t.Fatalf("finish child step %d: %v", ch.StepIndex, uerr)
			}
			engine.OnRunFinished(ctx, *updated)
			progressed = true
		}
		if !progressed {
			t.Fatalf("pipeline stalled at iter %d with status=%s children=%d", iter, parent.Status, len(children))
		}
	}

	// Verify GetAutomationRun returns all 20 declared steps including skipped steps.
	aliceCtx := authctx.WithSubjectID(ctx, "user_alice")
	got, err := h.Automation.GetAutomationRun(aliceCtx, &corev1.GetAutomationRunRequest{RunId: parentID})
	if err != nil {
		t.Fatalf("GetAutomationRun: %v", err)
	}
	if got.GetStatus() != storage.AutomationRunFailed {
		t.Fatalf("parent status = %q, want failed", got.GetStatus())
	}
	gotSteps := got.GetPipelineSteps()
	if len(gotSteps) != 20 {
		t.Fatalf("pipeline_steps count = %d, want 20", len(gotSteps))
	}
	for _, st := range gotSteps {
		idx := st.GetIndex()
		switch {
		case idx >= 1 && idx <= 5:
			if st.GetStatus() != "succeeded" || st.GetChildRunId() == "" {
				t.Fatalf("step %d = %+v, want succeeded with child_run_id", idx, st)
			}
		case idx == 6:
			if st.GetStatus() != "failed" || st.GetChildRunId() == "" {
				t.Fatalf("step 6 = %+v, want failed with child_run_id", st)
			}
		case (idx >= 7 && idx <= 15) || (idx >= 17 && idx <= 19):
			if st.GetStatus() != "skipped" || st.GetChildRunId() != "" || st.GetSkipReason() == "" {
				t.Fatalf("step %d = %+v, want skipped with empty child_run_id and non-empty skip_reason", idx, st)
			}
		case idx == 16, idx == 20:
			if st.GetStatus() != "succeeded" || st.GetChildRunId() == "" {
				t.Fatalf("step %d = %+v, want succeeded with child_run_id", idx, st)
			}
		}
	}

	// Verify pipeline parent terminal transition fired operational notification for alice
	// (and ZERO notifications were emitted for any of the 8 child step runs!).
	notifs, _, err := mem.Notifications.ListNotifications(ctx, "user_alice", false, 20)
	if err != nil {
		t.Fatalf("ListNotifications alice: %v", err)
	}
	if len(notifs) != 1 {
		t.Fatalf("expected exactly 1 operational notification for parent pipeline (zero for children), got %d: %+v", len(notifs), notifs)
	}
	if notifs[0].Kind != storage.NotificationKindAutomationRunFailed || notifs[0].Href != "/runs/"+parentID {
		t.Fatalf("unexpected pipeline notification: %+v", notifs[0])
	}
}

func TestStage3HandlersPreservesExistingOnRunFinishedCleanupAndComposesNotifications(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "ops"}, []string{"/acme/ops"}, "private")

	// Create an ephemeral API key that CleanupAutomationAgentRunWithWatch must revoke on completion.
	keyRec, _, _, _, err := mem.Auth.CreateAPIKey(ctx, storage.CreateAPIKeyInput{
		ActorID: "user_alice",
		Name:    "ephemeral-agent-key",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{})

	_ = New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    mem.Changesets,
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Agents:        mem.Agents,
		Checks:        mem.Checks,
		Notifications: mem.Notifications,
		Automations:   mem.Automations,
		DomainEvents:  mem.DomainEvents,
	}, nil, nil, Options{AutomationEngine: engine})

	stateJSON, _ := json.Marshal(agentRunEphemeralKeyState{
		EphemeralKeyID:      keyRec.ID,
		EphemeralKeyActor:   "user_alice",
		EphemeralKeyAccount: "",
	})
	payloadJSON, _ := json.Marshal(map[string]any{
		"sender": map[string]any{"subject_id": "user_alice", "username": "alice", "kind": "human"},
	})
	finished := storage.AutomationRun{
		ID:           "arun_agent_cleanup",
		Account:      "acme",
		AutomationID: "ops/triage-agent",
		Folder:       "/acme/ops",
		Action:       automations.ActionAgent,
		EventKind:    automations.EventManual,
		TriggeredBy:  "alice",
		State:        stateJSON,
		Payload:      payloadJSON,
		Status:       storage.AutomationRunSucceeded,
	}

	engine.OnRunFinished(ctx, finished)

	// 1. Existing agent ephemeral key cleanup MUST have executed.
	_, _, keys, err := mem.Auth.ListAPIKeys(ctx, "user_alice", "")
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	for _, k := range keys {
		if k.ID == keyRec.ID && k.RevokedAt.IsZero() {
			t.Fatalf("existing OnRunFinished cleanup was overwritten: ephemeral key %s not revoked", keyRec.ID)
		}
	}

	// 2. Composed operational notification MUST ALSO have executed.
	notifs, _, err := mem.Notifications.ListNotifications(ctx, "user_alice", false, 10)
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	if len(notifs) != 1 || notifs[0].Kind != storage.NotificationKindAutomationRunSucceeded || notifs[0].Href != "/runs/arun_agent_cleanup" {
		t.Fatalf("expected composed manual success notification, got %+v", notifs)
	}
}

func TestStage3NotifyAutomationRunSlicesBroadcastsToTargetSlice(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "ops"}, []string{"/acme/ops"}, "private")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "checkout"}, []string{"/acme/services/checkout"}, "private")

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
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
		Automations:   mem.Automations,
		DomainEvents:  mem.DomainEvents,
	}, nil, nil, Options{AutomationEngine: engine})

	// Subscribe to WatchEvents for the disjoint target slice acme/checkout.
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := &collectWatchEventsStream{ctx: authctx.WithSubjectID(watchCtx, "user_alice"), events: make(chan *corev1.WatchEvent, 16)}
	done := make(chan error, 1)
	go func() {
		done <- h.Notification.WatchEvents(&corev1.WatchEventsRequest{
			SliceRefs:       []*corev1.SliceRef{{Account: "acme", Slice: "checkout"}},
			IncludeSnapshot: true,
		}, stream)
	}()

	waitKind := func(match func(*corev1.WatchEvent) bool) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-stream.events:
				if match(ev) {
					return ev
				}
			case <-deadline:
				t.Fatal("timed out waiting for watch event")
			}
		}
	}
	waitKind(func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	specBytes, _ := json.Marshal(automations.RunSpec{
		Name: "deploy-checkout",
		Automation: automations.Automation{
			Slice: "acme/checkout",
		},
	})
	runs, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "ops/deploy-checkout",
		Folder:       "/acme/ops",
		Action:       automations.ActionBash,
		EventID:      "ev_target_slice",
		EventKind:    automations.EventPush,
		Spec:         specBytes,
		Status:       storage.AutomationRunQueued,
	}})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	notifyAutomationRunSlices(ctx, mem.Slices, mem.Changesets, h.watch, runs[0])

	ev := waitKind(func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "automation.updated" && ev.GetRunId() == runs[0].ID
	})
	if ev.GetSlice().GetAccount() != "acme" || ev.GetSlice().GetSlice() != "checkout" {
		t.Fatalf("expected automation.updated broadcast to target_slice acme/checkout, got %+v", ev.GetSlice())
	}

	cancel()
	<-done
}

func TestStage3SubscribeEventsPropagatesLogAfterSeqAndAccountAutomations(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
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
		Automations:   mem.Automations,
		DomainEvents:  mem.DomainEvents,
	}, nil, nil, Options{AutomationEngine: engine})

	runs, err := h.Automation.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "app/build",
		Folder:       "/acme/app",
		Action:       automations.ActionBash,
		EventID:      "ev_sub_relay",
		EventKind:    automations.EventManual,
		Status:       storage.AutomationRunRunning,
		Attempt:      1,
	}})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	runID := runs[0].ID
	for i := 1; i <= 4; i++ {
		if _, err := mem.Automations.AppendAutomationRunLog(ctx, runID, "stdout", fmt.Sprintf("relay-%d\n", i)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	connCtx, cancel := context.WithCancel(authctx.WithSubjectID(ctx, "user_alice"))
	defer cancel()
	stream := newStage3RunnerConnectStream(connCtx)
	done := make(chan error, 1)
	go func() {
		done <- h.Runner.Connect(stream)
	}()

	stream.in <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_Register{
			Register: &corev1.RegisterDaemon{
				Name:    "events-relay",
				Runtime: "events",
				Version: "v1.0.0",
			},
		},
	}
	// Wait for DaemonRegistered.
	select {
	case msg := <-stream.out:
		if msg.GetRegistered() == nil {
			t.Fatalf("expected DaemonRegistered, got %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DaemonRegistered")
	}

	// Subscribe with log_after_seq = 2 and account_automations = ["acme"].
	stream.in <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_SubscribeEvents{
			SubscribeEvents: &corev1.SubscribeEvents{
				AccountAutomations: []string{"acme"},
				LogRunIds:          []string{runID},
				LogAfterSeq:        map[string]int64{runID: 2},
			},
		},
	}

	var gotLogs []int64
	sawAcctAuto := false
	deadline := time.After(3 * time.Second)
	for !sawAcctAuto || len(gotLogs) < 2 {
		select {
		case msg := <-stream.out:
			ev := msg.GetEventNotice()
			if ev == nil {
				continue
			}
			if ev.GetKind() == "run.log" && ev.GetRunId() == runID {
				gotLogs = append(gotLogs, ev.GetLogOffset())
				if ev.GetLogOffset() <= 2 {
					t.Fatalf("SubscribeEvents re-emitted log seq <= log_after_seq(2): %+v", ev)
				}
				if ev.GetLogSourceKind() != "automation" || ev.GetLogSourceRunId() != runID || ev.GetLogStream() != "stdout" {
					t.Fatalf("unexpected SubscribeEvents log source metadata: %+v", ev)
				}
			}
			if ev.GetKind() == "account.automations.updated" && ev.GetRunId() == runID {
				sawAcctAuto = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SubscribeEvents notices: sawAcctAuto=%v gotLogs=%v", sawAcctAuto, gotLogs)
		}
	}
	if len(gotLogs) != 2 || gotLogs[0] != 3 || gotLogs[1] != 4 {
		t.Fatalf("expected resumed log offsets [3, 4], got %v", gotLogs)
	}

	// Verify ListAutomationRunLogs does NOT fall back to linked check logs on after_seq > 0.
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{AuthoringSlice: ref, Title: "logs rpc"})
	if err != nil {
		t.Fatalf("create cs: %v", err)
	}
	_, head, err := mem.Repository.EnsureAccountRef(ctx, "acme")
	if err != nil {
		t.Fatalf("EnsureAccountRef: %v", err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{BaseCommitId: head, Author: "user_alice"})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	psID := ps.GetId()
	ciRuns, _ := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "app/check",
		Folder:       "/acme/app",
		Action:       "worker",
		EventID:      "ev_rpc_logs",
		EventKind:    "changeset.created",
		ChangesetID:  cs.GetId(),
		PatchsetID:   psID,
		Status:       storage.AutomationRunRunning,
	}})
	_, _ = mem.Automations.AppendAutomationRunLog(ctx, ciRuns[0].ID, "stderr", "auto-1\n")
	chk, _ := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      psID,
		CheckName:       "app/check",
		AutomationRunID: ciRuns[0].ID,
	})
	_, _ = mem.Checks.AppendCheckRunLog(ctx, chk.GetId(), 1, "stderr", "chk-1\n")
	_, _ = mem.Checks.AppendCheckRunLog(ctx, chk.GetId(), 2, "stderr", "chk-2\n")

	// Caught up on automation logs (after_seq=1) -> must NOT fall back to check log seq 2!
	resp, err := h.Automation.ListAutomationRunLogs(authctx.WithSubjectID(ctx, "user_alice"), &corev1.ListAutomationRunLogsRequest{
		RunId:    ciRuns[0].ID,
		AfterSeq: 1,
	})
	if err != nil {
		t.Fatalf("ListAutomationRunLogs: %v", err)
	}
	if len(resp.GetLogs()) != 0 {
		t.Fatalf("ListAutomationRunLogs unexpectedly fell back to check logs after_seq=1: %+v", resp.GetLogs())
	}

	cancel()
	close(stream.in)
	<-done
}

func TestStage3DaemonLogCursorTrackerResetsOnCheckAttemptChange(t *testing.T) {
	tracker := newDaemonLogCursorTracker(map[string]int64{"arun_1": 10})

	// Attempt 1 delivers up to seq 100.
	tracker.Record(&corev1.WatchEvent{
		Kind:             "run.log",
		RunId:            "arun_1",
		LogOffset:        100,
		LogSourceRunId:   "run_chk_1",
		LogSourceKind:    "check",
		LogSourceAttempt: 1,
	})
	// Out-of-order lower offset within the same attempt does not move cursor backward.
	tracker.Record(&corev1.WatchEvent{
		Kind:             "run.log",
		RunId:            "arun_1",
		LogOffset:        50,
		LogSourceRunId:   "run_chk_1",
		LogSourceKind:    "check",
		LogSourceAttempt: 1,
	})
	if snap := tracker.Snapshot(); snap["arun_1"] != 100 {
		t.Fatalf("attempt 1 snapshot = %v, want 100", snap["arun_1"])
	}

	// Linked check retries to attempt 2 (run_chk_2) and delivers seq 1..3 ->
	// cursor MUST reset to 3 so a backpressure retry never skips 4..100!
	for seq := int64(1); seq <= 3; seq++ {
		tracker.Record(&corev1.WatchEvent{
			Kind:             "run.log",
			RunId:            "arun_1",
			LogOffset:        seq,
			LogSourceRunId:   "run_chk_2",
			LogSourceKind:    "check",
			LogSourceAttempt: 2,
		})
	}
	if snap := tracker.Snapshot(); snap["arun_1"] != 3 {
		t.Fatalf("attempt 2 snapshot = %v, want 3 (must reset on attempt change)", snap["arun_1"])
	}

	// Stale signal from attempt 1 must NOT clobber attempt 2's cursor.
	tracker.Record(&corev1.WatchEvent{
		Kind:             "run.log",
		RunId:            "arun_1",
		LogOffset:        105,
		LogSourceRunId:   "run_chk_1",
		LogSourceKind:    "check",
		LogSourceAttempt: 1,
	})
	if snap := tracker.Snapshot(); snap["arun_1"] != 3 {
		t.Fatalf("stale attempt 1 clobbered attempt 2 cursor: got %v, want 3", snap["arun_1"])
	}
}

type collectWatchEventsStream struct {
	corev1.NotificationService_WatchEventsServer
	ctx    context.Context
	events chan *corev1.WatchEvent
}

func (s *collectWatchEventsStream) Context() context.Context { return s.ctx }
func (s *collectWatchEventsStream) Send(ev *corev1.WatchEvent) error {
	select {
	case s.events <- ev:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

type stage3RunnerConnectStream struct {
	corev1.RunnerService_ConnectServer
	ctx context.Context
	in  chan *corev1.DaemonMessage
	out chan *corev1.ServerMessage
}

func newStage3RunnerConnectStream(ctx context.Context) *stage3RunnerConnectStream {
	return &stage3RunnerConnectStream{
		ctx: ctx,
		in:  make(chan *corev1.DaemonMessage, 16),
		out: make(chan *corev1.ServerMessage, 64),
	}
}

func (s *stage3RunnerConnectStream) Context() context.Context { return s.ctx }
func (s *stage3RunnerConnectStream) Send(msg *corev1.ServerMessage) error {
	select {
	case s.out <- msg:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}
func (s *stage3RunnerConnectStream) Recv() (*corev1.DaemonMessage, error) {
	select {
	case msg, ok := <-s.in:
		if !ok {
			return nil, fmt.Errorf("%w", context.Canceled)
		}
		return msg, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

var _ = strings.Contains
