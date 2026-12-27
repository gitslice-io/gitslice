package notification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRunWatchSessionLogAfterSeqAndMultiPageGapRecovery(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")

	hub := NewWatchHubWithEvents(nil, mem.DomainEvents)
	autos := WrapAutomationStore(mem.Automations, hub)

	created, err := autos.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "ops/big-log",
		Folder:       "/acme/ops",
		Action:       "bash",
		EventID:      "ev_biglog",
		EventKind:    "manual",
		Status:       storage.AutomationRunRunning,
		Attempt:      1,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	runID := created[0].ID

	// Write 2,350 chunks (> 2x the 1,000-entry durable page limit) alternating stdout/stderr.
	const totalInitial = 2350
	for i := 1; i <= totalInitial; i++ {
		stream := "stdout"
		if i%3 == 0 {
			stream = "stderr"
		}
		if _, err := mem.Automations.AppendAutomationRunLog(ctx, runID, stream, fmt.Sprintf("chunk-%d\n", i)); err != nil {
			t.Fatalf("AppendAutomationRunLog %d: %v", i, err)
		}
	}

	// Reconnect with log_after_seq = 100 and IncludeSnapshot = false.
	// Must contiguously replay 101..2350 across 3 pages without losing any chunk.
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan *corev1.WatchEvent, 4096)
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(watchCtx, WatchDeps{
			Auth:         mem.Auth,
			Automations:  autos,
			DomainEvents: mem.DomainEvents,
			Watch:        hub,
		}, WatchSessionOptions{
			SubjectID:       "user_alice",
			LogRunIDs:       []string{runID},
			LogAfterSeq:     map[string]int64{runID: 100},
			IncludeSnapshot: false,
		}, chanEventSink{ctx: watchCtx, events: events})
	}()

	var got []*corev1.WatchEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.GetKind() == "snapshot" {
				goto afterReconnect
			}
			if ev.GetKind() == "run.log" {
				got = append(got, ev)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for log_after_seq catch-up; got %d chunks", len(got))
		}
	}
afterReconnect:
	wantCount := totalInitial - 100
	if len(got) != wantCount {
		t.Fatalf("replayed chunks = %d, want %d", len(got), wantCount)
	}
	for idx, ev := range got {
		wantSeq := int64(101 + idx)
		wantStream := "stdout"
		if wantSeq%3 == 0 {
			wantStream = "stderr"
		}
		if ev.GetLogOffset() != wantSeq {
			t.Fatalf("idx %d: offset = %d, want %d", idx, ev.GetLogOffset(), wantSeq)
		}
		if ev.GetLogChunk() != fmt.Sprintf("chunk-%d\n", wantSeq) {
			t.Fatalf("idx %d: chunk = %q, want chunk-%d", idx, ev.GetLogChunk(), wantSeq)
		}
		if ev.GetLogSourceRunId() != runID || ev.GetLogSourceKind() != "automation" || ev.GetLogSourceAttempt() != 1 {
			t.Fatalf("idx %d: unexpected source tags: run=%q kind=%q attempt=%d", idx, ev.GetLogSourceRunId(), ev.GetLogSourceKind(), ev.GetLogSourceAttempt())
		}
		if ev.GetLogStream() != wantStream {
			t.Fatalf("idx %d: stream = %q, want %q", idx, ev.GetLogStream(), wantStream)
		}
	}

	// Now simulate a >1,000-chunk live gap mid-stream: write 1,450 chunks silently
	// directly to storage, then publish live signal for chunk 3,801 (totalInitial + 1451).
	const silentGap = 1450
	for i := totalInitial + 1; i <= totalInitial+silentGap; i++ {
		if _, err := mem.Automations.AppendAutomationRunLog(ctx, runID, "stderr", fmt.Sprintf("gap-%d\n", i)); err != nil {
			t.Fatalf("AppendAutomationRunLog gap %d: %v", i, err)
		}
	}
	// Trigger live signal via wrapped store for chunk totalInitial+silentGap+1.
	finalSeq, err := autos.AppendAutomationRunLog(ctx, runID, "stdout", "after-gap\n")
	if err != nil {
		t.Fatalf("AppendAutomationRunLog after-gap: %v", err)
	}
	if finalSeq != int64(totalInitial+silentGap+1) {
		t.Fatalf("finalSeq = %d, want %d", finalSeq, totalInitial+silentGap+1)
	}

	var gapGot []*corev1.WatchEvent
	gapDeadline := time.After(5 * time.Second)
	for int64(len(gapGot)) < int64(silentGap+1) {
		select {
		case ev := <-events:
			if ev.GetKind() == "run.log" {
				gapGot = append(gapGot, ev)
			}
		case <-gapDeadline:
			t.Fatalf("timed out recovering mid-stream >1000 gap: got %d/%d", len(gapGot), silentGap+1)
		}
	}
	for idx, ev := range gapGot {
		wantSeq := int64(totalInitial + 1 + idx)
		if ev.GetLogOffset() != wantSeq {
			t.Fatalf("gap idx %d: offset = %d, want %d", idx, ev.GetLogOffset(), wantSeq)
		}
		if wantSeq == finalSeq && ev.GetLogStream() != "stdout" {
			t.Fatalf("final chunk stream = %q, want stdout", ev.GetLogStream())
		}
		if wantSeq < finalSeq && ev.GetLogStream() != "stderr" {
			t.Fatalf("gap chunk %d stream = %q, want stderr", wantSeq, ev.GetLogStream())
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunWatchSession returned error: %v", err)
	}
}

type flakyLogAutomationStore struct {
	storage.AutomationStore
	mu      sync.Mutex
	failLog bool
}

func (f *flakyLogAutomationStore) ListAutomationRunLogs(ctx context.Context, id string, afterSeq int64, limit int) ([]storage.AutomationRunLog, error) {
	f.mu.Lock()
	fail := f.failLog
	f.mu.Unlock()
	if fail {
		return nil, errors.New("transient storage error")
	}
	return f.AutomationStore.ListAutomationRunLogs(ctx, id, afterSeq, limit)
}

func TestHandleLogSignalNeverAdvancesOffsetPastUnrecoveredGap(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")

	runs, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "ops/flaky",
		Folder:       "/acme/ops",
		Action:       "bash",
		EventID:      "ev_flaky",
		EventKind:    "manual",
		Status:       storage.AutomationRunRunning,
		Attempt:      1,
	}})
	if err != nil {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	runID := runs[0].ID
	for i := 1; i <= 5; i++ {
		if _, err := mem.Automations.AppendAutomationRunLog(ctx, runID, "stdout", fmt.Sprintf("l%d\n", i)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	flaky := &flakyLogAutomationStore{AutomationStore: mem.Automations, failLog: true}
	var emitted []*corev1.WatchEvent
	st := &watchSessionState{
		deps: WatchDeps{Auth: mem.Auth, Automations: flaky},
		opts: WatchSessionOptions{SubjectID: "user_alice"},
		logByID: map[string]watchedLogRun{
			runID: {
				runID:        runID,
				isAutomation: true,
				account:      "acme",
				attempt:      1,
				lastAuthAt:   time.Now(),
				boundSource:  logSource{runID: runID, kind: logSourceKindAutomation, attempt: 1},
				sourceLocked: true,
			},
		},
		logOffsets: map[string]int64{runID: 1},
		sendEvent: func(ev *corev1.WatchEvent) error {
			emitted = append(emitted, ev)
			return nil
		},
	}

	// Signal for seq 5 arrives while durable read is failing -> must NOT emit 5 or advance offset past 1.
	if err := st.handleLogSignal(ctx, WatchSignal{
		Kind:          "run.log",
		RunID:         runID,
		SourceRunID:   runID,
		SourceKind:    logSourceKindAutomation,
		SourceAttempt: 1,
		Offset:        5,
		Stream:        "stdout",
		Chunk:         "l5\n",
	}); err != nil {
		t.Fatalf("handleLogSignal: %v", err)
	}
	if st.logOffsets[runID] != 1 || len(emitted) != 0 {
		t.Fatalf("offset advanced past unrecovered gap: offset=%d emitted=%d", st.logOffsets[runID], len(emitted))
	}

	// Once storage recovers, next wakeup recovers 2..5 contiguously.
	flaky.mu.Lock()
	flaky.failLog = false
	flaky.mu.Unlock()
	if err := st.tailLogRun(ctx, runID, false); err != nil {
		t.Fatalf("tailLogRun recovery: %v", err)
	}
	if st.logOffsets[runID] != 5 || len(emitted) != 4 {
		t.Fatalf("expected 4 recovered chunks (2..5), got offset=%d emitted=%d", st.logOffsets[runID], len(emitted))
	}
}

func TestWatchLogSourceIdentityAndLinkedCheckRetrySeparation(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")

	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: ref,
		Title:          "check retry log separation",
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}
	_, head, err := mem.Repository.EnsureAccountRef(ctx, "acme")
	if err != nil {
		t.Fatalf("EnsureAccountRef: %v", err)
	}
	ps, perr := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: head,
		Author:       "user_alice",
	})
	if perr != nil {
		t.Fatalf("AddPatchset: %v", perr)
	}
	psID := ps.GetId()

	hub := NewWatchHub(nil)
	checks := WrapCheckStore(mem.Checks, hub)
	autos := WrapAutomationStore(mem.Automations, hub)

	// 1. Daemon-backed automation run with linked CheckRun attempt 1 -> retry attempt 2.
	created, err := autos.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "app/ci",
		Folder:       "/acme/app",
		Action:       "bash",
		EventID:      "ev_ci_retry",
		EventKind:    "changeset.created",
		ChangesetID:  cs.GetId(),
		PatchsetID:   psID,
		Status:       storage.AutomationRunWaiting,
	}})
	if err != nil {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	autoRunID := created[0].ID

	cr1, err := checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      psID,
		CheckName:       "app/ci",
		AutomationRunID: autoRunID,
	})
	if err != nil {
		t.Fatalf("CreateCheckRun 1: %v", err)
	}
	if _, err := mem.Checks.AppendCheckRunLog(ctx, cr1.GetId(), 1, "stdout", "attempt1-line1\n"); err != nil {
		t.Fatalf("AppendCheckRunLog 1.1: %v", err)
	}
	if _, err := mem.Checks.AppendCheckRunLog(ctx, cr1.GetId(), 2, "stderr", "attempt1-err2\n"); err != nil {
		t.Fatalf("AppendCheckRunLog 1.2: %v", err)
	}

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan *corev1.WatchEvent, 64)
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(watchCtx, WatchDeps{
			Auth:        mem.Auth,
			Changesets:  mem.Changesets,
			Slices:      mem.Slices,
			Checks:      checks,
			Automations: autos,
			Watch:       hub,
		}, WatchSessionOptions{
			SubjectID:       "user_alice",
			LogRunIDs:       []string{autoRunID},
			IncludeSnapshot: true,
		}, chanEventSink{ctx: watchCtx, events: events})
	}()

	nextLog := func(desc string) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-events:
				if ev.GetKind() == "run.log" {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}

	ev1 := nextLog("attempt 1 line 1")
	if ev1.GetLogSourceRunId() != cr1.GetId() || ev1.GetLogSourceKind() != "check" || ev1.GetLogSourceAttempt() != 1 || ev1.GetLogOffset() != 1 || ev1.GetLogStream() != "stdout" {
		t.Fatalf("unexpected attempt 1 line 1: %+v", ev1)
	}
	ev2 := nextLog("attempt 1 err 2")
	if ev2.GetLogSourceRunId() != cr1.GetId() || ev2.GetLogSourceKind() != "check" || ev2.GetLogSourceAttempt() != 1 || ev2.GetLogOffset() != 2 || ev2.GetLogStream() != "stderr" {
		t.Fatalf("unexpected attempt 1 err 2: %+v", ev2)
	}

	// Retry creates attempt 2 check run with independent seq starting at 1.
	cr2, err := checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      psID,
		CheckName:       "app/ci",
		AutomationRunID: autoRunID,
	})
	if err != nil || cr2.GetAttempt() != 2 {
		t.Fatalf("CreateCheckRun 2: cr=%+v err=%v", cr2, err)
	}
	if _, err := mem.Checks.AppendCheckRunLog(ctx, cr2.GetId(), 1, "stdout", "attempt2-line1\n"); err != nil {
		t.Fatalf("AppendCheckRunLog 2.1: %v", err)
	}
	hub.NotifyRunLogWithSource(ctx, autoRunID, RunLogSignal{
		SourceRunID:   cr2.GetId(),
		SourceKind:    "check",
		SourceAttempt: cr2.GetAttempt(),
		Offset:        1,
		Stream:        "stdout",
		Chunk:         "attempt2-line1\n",
	})
	// Stale signal from attempt 1 must be ignored once switched to attempt 2.
	hub.NotifyRunLogWithSource(ctx, autoRunID, RunLogSignal{
		SourceRunID:   cr1.GetId(),
		SourceKind:    "check",
		SourceAttempt: 1,
		Offset:        3,
		Stream:        "stdout",
		Chunk:         "stale-attempt1-line3\n",
	})
	if _, err := mem.Checks.AppendCheckRunLog(ctx, cr2.GetId(), 2, "stderr", "attempt2-err2\n"); err != nil {
		t.Fatalf("AppendCheckRunLog 2.2: %v", err)
	}
	hub.NotifyRunLogWithSource(ctx, autoRunID, RunLogSignal{
		SourceRunID:   cr2.GetId(),
		SourceKind:    "check",
		SourceAttempt: cr2.GetAttempt(),
		Offset:        2,
		Stream:        "stderr",
		Chunk:         "attempt2-err2\n",
	})

	ev3 := nextLog("attempt 2 line 1")
	if ev3.GetLogSourceRunId() != cr2.GetId() || ev3.GetLogSourceKind() != "check" || ev3.GetLogSourceAttempt() != 2 || ev3.GetLogOffset() != 1 || ev3.GetLogChunk() != "attempt2-line1\n" {
		t.Fatalf("unexpected attempt 2 line 1: %+v", ev3)
	}
	ev4 := nextLog("attempt 2 err 2")
	if ev4.GetLogSourceRunId() != cr2.GetId() || ev4.GetLogSourceKind() != "check" || ev4.GetLogSourceAttempt() != 2 || ev4.GetLogOffset() != 2 || ev4.GetLogStream() != "stderr" || ev4.GetLogChunk() != "attempt2-err2\n" {
		t.Fatalf("unexpected attempt 2 err 2: %+v", ev4)
	}

	cancel()
	<-done

	// 2. Automation run that owns automation_run_logs AND has a linked check with higher seq:
	// reconnecting with log_after_seq > 0 must NOT blindly fall back to check_run_logs!
	created2, err := autos.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "app/worker-with-check",
		Folder:       "/acme/app",
		Action:       "worker",
		EventID:      "ev_worker_chk",
		EventKind:    "changeset.created",
		ChangesetID:  cs.GetId(),
		PatchsetID:   psID,
		Status:       storage.AutomationRunRunning,
		Attempt:      1,
	}})
	if err != nil {
		t.Fatalf("CreateAutomationRuns 2: %v", err)
	}
	workerRunID := created2[0].ID
	for i := 1; i <= 3; i++ {
		if _, err := mem.Automations.AppendAutomationRunLog(ctx, workerRunID, "stdout", fmt.Sprintf("auto-%d\n", i)); err != nil {
			t.Fatalf("append auto log %d: %v", i, err)
		}
	}
	linkedChk, err := checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.GetId(),
		PatchsetID:      psID,
		CheckName:       "app/worker-check",
		AutomationRunID: workerRunID,
	})
	if err != nil {
		t.Fatalf("CreateCheckRun linked: %v", err)
	}
	for i := 1; i <= 10; i++ {
		if _, err := mem.Checks.AppendCheckRunLog(ctx, linkedChk.GetId(), int64(i), "stdout", fmt.Sprintf("chk-%d\n", i)); err != nil {
			t.Fatalf("append check log %d: %v", i, err)
		}
	}

	watchCtx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	events2 := make(chan *corev1.WatchEvent, 32)
	done2 := make(chan error, 1)
	go func() {
		done2 <- RunWatchSession(watchCtx2, WatchDeps{
			Auth:        mem.Auth,
			Changesets:  mem.Changesets,
			Slices:      mem.Slices,
			Checks:      checks,
			Automations: autos,
			Watch:       hub,
		}, WatchSessionOptions{
			SubjectID:   "user_alice",
			LogRunIDs:   []string{workerRunID},
			LogAfterSeq: map[string]int64{workerRunID: 3},
		}, chanEventSink{ctx: watchCtx2, events: events2})
	}()

	deadline2 := time.After(3 * time.Second)
	for {
		select {
		case ev := <-events2:
			if ev.GetKind() == "run.log" {
				t.Fatalf("unexpected cross-source fallback log emitted after_seq=3: %+v", ev)
			}
			if ev.GetKind() == "snapshot" {
				goto doneFallbackCheck
			}
		case <-deadline2:
			t.Fatal("timed out waiting for catch-up snapshot")
		}
	}
doneFallbackCheck:
	cancel2()
	<-done2
}

func TestRunWatchSessionLiveAuthzRevocationDropsRevokedTargets(t *testing.T) {
	oldRec := WatchReconcileInterval
	oldReval := WatchAuthRevalidateInterval
	WatchReconcileInterval = 30 * time.Millisecond
	WatchAuthRevalidateInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		WatchReconcileInterval = oldRec
		WatchAuthRevalidateInterval = oldReval
	})

	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_bob", "bob")

	opsRef := &corev1.SliceRef{Account: "acme", Slice: "ops"}
	opsSlice := mem.PutSlice(opsRef, []string{"/acme/ops"}, "private")
	sharedRef := &corev1.SliceRef{Account: "acme", Slice: "shared"}
	sharedSlice := mem.PutSlice(sharedRef, []string{"/acme/shared"}, "private")

	// Grant bob reader access to both private slices (bob is NOT an account member).
	if _, err := mem.Slices.SetMember(ctx, opsSlice.GetId(), "user_bob", "reader", "user_alice"); err != nil {
		t.Fatalf("SetMember ops: %v", err)
	}
	if _, err := mem.Slices.SetMember(ctx, sharedSlice.GetId(), "user_bob", "reader", "user_alice"); err != nil {
		t.Fatalf("SetMember shared: %v", err)
	}

	hub := NewWatchHub(nil)
	autos := WrapAutomationStore(mem.Automations, hub)

	runs, err := autos.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			Account:      "acme",
			AutomationID: "ops/deploy",
			Folder:       "/acme/ops",
			Action:       "bash",
			EventID:      "ev_ops",
			EventKind:    "manual",
			Status:       storage.AutomationRunRunning,
			Attempt:      1,
		},
		{
			Account:      "acme",
			AutomationID: "shared/build",
			Folder:       "/acme/shared",
			Action:       "bash",
			EventID:      "ev_shared",
			EventKind:    "manual",
			Status:       storage.AutomationRunRunning,
			Attempt:      1,
		},
	})
	if err != nil || len(runs) != 2 {
		t.Fatalf("CreateAutomationRuns: %v", err)
	}
	opsRunID := runs[0].ID
	sharedRunID := runs[1].ID

	if _, err := autos.AppendAutomationRunLog(ctx, opsRunID, "stdout", "ops-before-revoke\n"); err != nil {
		t.Fatalf("append ops 1: %v", err)
	}
	if _, err := autos.AppendAutomationRunLog(ctx, sharedRunID, "stdout", "shared-before-revoke\n"); err != nil {
		t.Fatalf("append shared 1: %v", err)
	}

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan *corev1.WatchEvent, 128)
	done := make(chan error, 1)
	go func() {
		done <- RunWatchSession(watchCtx, WatchDeps{
			Auth:        mem.Auth,
			Slices:      mem.Slices,
			Automations: autos,
			Watch:       hub,
		}, WatchSessionOptions{
			SubjectID:          "user_bob",
			AutomationRunIDs:   []string{opsRunID, sharedRunID},
			LogRunIDs:          []string{opsRunID, sharedRunID},
			AccountAutomations: []string{"acme"},
			IncludeSnapshot:    true,
		}, chanEventSink{ctx: watchCtx, events: events})
	}()

	waitFor := func(desc string, match func(*corev1.WatchEvent) bool) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-events:
				if match(ev) {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}

	waitFor("initial snapshot", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	// Revoke bob's access to acme/ops while keeping acme/shared.
	if err := mem.Slices.RemoveMember(ctx, opsSlice.GetId(), "user_bob"); err != nil {
		t.Fatalf("RemoveMember ops: %v", err)
	}
	// Let reconcile / revalidation interval elapse.
	time.Sleep(80 * time.Millisecond)

	// Append secret log & transition status on revoked ops run, plus a log on still-authorized shared run.
	if _, err := autos.AppendAutomationRunLog(ctx, opsRunID, "stdout", "SECRET-AFTER-REVOKE\n"); err != nil {
		t.Fatalf("append ops after revoke: %v", err)
	}
	if _, err := autos.UpdateAutomationRun(ctx, opsRunID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{
		Status: storage.AutomationRunSucceeded,
	}); err != nil {
		t.Fatalf("update ops after revoke: %v", err)
	}
	if _, err := autos.AppendAutomationRunLog(ctx, sharedRunID, "stdout", "shared-after-revoke\n"); err != nil {
		t.Fatalf("append shared after revoke: %v", err)
	}

	// Verify shared run continues delivering while ZERO post-revoke ops events leak!
	sawSharedAfter := false
	deadline := time.After(3 * time.Second)
	for !sawSharedAfter {
		select {
		case ev := <-events:
			if ev.GetRunId() == opsRunID && (ev.GetLogChunk() == "SECRET-AFTER-REVOKE\n" || ev.GetAutomationRun().GetStatus() == storage.AutomationRunSucceeded) {
				t.Fatalf("revoked user received post-revocation event for ops run: %+v", ev)
			}
			if ev.GetKind() == "run.log" && ev.GetRunId() == sharedRunID && ev.GetLogChunk() == "shared-after-revoke\n" {
				sawSharedAfter = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for still-authorized shared run log")
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunWatchSession returned error: %v", err)
	}
}

func TestAccountAutomationsAuthzVisibilityAndClusterBusPropagation(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddPersonalAccount("user_outsider", "outsider")

	sharedRef := &corev1.SliceRef{Account: "acme", Slice: "shared"}
	sharedSlice := mem.PutSlice(sharedRef, []string{"/acme/shared"}, "private")
	opsRef := &corev1.SliceRef{Account: "acme", Slice: "ops"}
	mem.PutSlice(opsRef, []string{"/acme/ops"}, "private")
	if _, err := mem.Slices.SetMember(ctx, sharedSlice.GetId(), "user_bob", "reader", "user_alice"); err != nil {
		t.Fatalf("SetMember shared: %v", err)
	}

	// Cross-replica clusterbus network connecting podA -> podB.
	net := clusterbus.NewMemoryNetwork()
	busA := net.Node("pod-a")
	busB := net.Node("pod-b")
	hubA := NewWatchHubWithEvents(busA, mem.DomainEvents)
	hubB := NewWatchHubWithEvents(busB, mem.DomainEvents)
	unsubB := busB.Subscribe(hubB.HandleClusterSignal)
	defer unsubB()

	autosA := WrapAutomationStore(mem.Automations, hubA)

	// 1. Cap check (> 8 account_automations rejected with InvalidArgument).
	tooMany := []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8", "a9"}
	if err := RunWatchSession(ctx, WatchDeps{Auth: mem.Auth, Watch: hubB}, WatchSessionOptions{
		SubjectID:          "user_alice",
		AccountAutomations: tooMany,
	}, chanEventSink{ctx: ctx, events: make(chan *corev1.WatchEvent, 1)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("too many account_automations err = %v, want InvalidArgument", err)
	}

	// 2. Outsider rejected with PermissionDenied.
	if err := RunWatchSession(ctx, WatchDeps{Auth: mem.Auth, Slices: mem.Slices, Watch: hubB}, WatchSessionOptions{
		SubjectID:          "user_outsider",
		AccountAutomations: []string{"acme"},
	}, chanEventSink{ctx: ctx, events: make(chan *corev1.WatchEvent, 1)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("outsider account_automations err = %v, want PermissionDenied", err)
	}

	// 2b. Slice-scoped API key restricted to another account MUST fail closed
	// with PermissionDenied even though user_bob shares acme/shared.
	otherSlice := mem.PutSlice(&corev1.SliceRef{Account: "other", Slice: "app"}, []string{"/other/app"}, "private")
	if _, err := mem.Slices.SetMember(ctx, otherSlice.GetId(), "user_bob", "reader", "user_alice"); err != nil {
		t.Fatalf("SetMember other: %v", err)
	}
	scopedOtherCtx := authctx.WithPrincipal(ctx, authctx.Principal{
		SubjectID:     "user_bob",
		KeyID:         "key_other_only",
		HasSliceScope: true,
		SliceIDs:      []string{otherSlice.GetId()},
	})
	if err := RunWatchSession(scopedOtherCtx, WatchDeps{Auth: mem.Auth, Slices: mem.Slices, Watch: hubB}, WatchSessionOptions{
		SubjectID:          "user_bob",
		AccountAutomations: []string{"acme"},
	}, chanEventSink{ctx: scopedOtherCtx, events: make(chan *corev1.WatchEvent, 1)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-account slice-scoped key account_automations err = %v, want PermissionDenied", err)
	}

	// 3. Alice (account owner) and Bob (shared-slice reader) watch account_automations on podB.
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	aliceEvs := make(chan *corev1.WatchEvent, 32)
	bobEvs := make(chan *corev1.WatchEvent, 32)
	doneA := make(chan error, 1)
	doneB := make(chan error, 1)
	depsB := WatchDeps{
		Auth:         mem.Auth,
		Slices:       mem.Slices,
		Automations:  mem.Automations,
		DomainEvents: mem.DomainEvents,
		Watch:        hubB,
	}
	go func() {
		doneA <- RunWatchSession(watchCtx, depsB, WatchSessionOptions{
			SubjectID:          "user_alice",
			AccountAutomations: []string{"acme"},
			IncludeSnapshot:    true,
		}, chanEventSink{ctx: watchCtx, events: aliceEvs})
	}()
	go func() {
		doneB <- RunWatchSession(watchCtx, depsB, WatchSessionOptions{
			SubjectID:          "user_bob",
			AccountAutomations: []string{"acme"},
			IncludeSnapshot:    true,
		}, chanEventSink{ctx: watchCtx, events: bobEvs})
	}()

	waitKind := func(ch <-chan *corev1.WatchEvent, desc string, match func(*corev1.WatchEvent) bool) *corev1.WatchEvent {
		t.Helper()
		deadline := time.After(3 * time.Second)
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

	waitKind(aliceEvs, "alice snapshot", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })
	waitKind(bobEvs, "bob snapshot", func(ev *corev1.WatchEvent) bool { return ev.GetKind() == "snapshot" })

	// Create on podA:
	// (a) private /acme/ops top-level run -> Alice sees it over clusterbus; Bob MUST NOT!
	// (b) pipeline child run (parent_run_id != "") -> NEITHER sees it on account_automations!
	// (c) /acme/shared top-level run -> BOTH Alice and Bob see it over clusterbus!
	opsRuns, err := autosA.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "ops/secret-job",
		Folder:       "/acme/ops",
		Action:       "bash",
		EventID:      "ev_ops_acct",
		EventKind:    "manual",
		Status:       storage.AutomationRunQueued,
	}})
	if err != nil {
		t.Fatalf("create ops run: %v", err)
	}
	childRuns, err := autosA.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "shared/pipe",
		Folder:       "/acme/shared",
		Action:       "bash",
		EventID:      "ev_child_acct",
		EventKind:    "manual",
		ParentRunID:  opsRuns[0].ID,
		StepIndex:    1,
		StepID:       "s1",
		Status:       storage.AutomationRunQueued,
	}})
	if err != nil {
		t.Fatalf("create child run: %v", err)
	}
	sharedRuns, err := autosA.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "shared/deploy",
		Folder:       "/acme/shared",
		Action:       "bash",
		EventID:      "ev_shared_acct",
		EventKind:    "push",
		Status:       storage.AutomationRunQueued,
	}})
	if err != nil {
		t.Fatalf("create shared run: %v", err)
	}

	waitKind(aliceEvs, "alice ops run over clusterbus", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "account.automations.updated" && ev.GetRunId() == opsRuns[0].ID && ev.GetAccount() == "acme"
	})
	waitKind(aliceEvs, "alice shared run over clusterbus", func(ev *corev1.WatchEvent) bool {
		return ev.GetKind() == "account.automations.updated" && ev.GetRunId() == sharedRuns[0].ID
	})

	// Drain bob's events until shared run arrives; assert ZERO private ops or child runs leaked.
	bobDeadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-bobEvs:
			if ev.GetRunId() == opsRuns[0].ID {
				t.Fatalf("bob leaked private ops run on account_automations: %+v", ev)
			}
			if ev.GetRunId() == childRuns[0].ID {
				t.Fatalf("bob received pipeline child run on account_automations: %+v", ev)
			}
			if ev.GetKind() == "account.automations.updated" && ev.GetRunId() == sharedRuns[0].ID {
				goto doneAcctAuto
			}
		case <-bobDeadline:
			t.Fatal("timed out waiting for bob shared run on account_automations")
		}
	}
doneAcctAuto:
	cancel()
	<-doneA
	<-doneB
}

func TestOperationalAutomationNotificationsRulesAndDedupe(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddPersonalAccount("user_maintainer", "maint")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddAccountRole("user_bob", "acme", "writer")
	mem.AddAccountRole("user_maintainer", "acme", "writer")
	opsSlice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "ops"}, []string{"/acme/ops"}, "private")
	if _, err := mem.Slices.SetMember(ctx, opsSlice.GetId(), "user_maintainer", "admin", "user_alice"); err != nil {
		t.Fatalf("SetMember maintainer: %v", err)
	}

	deps := AutomationNotificationDeps{
		Auth:          mem.Auth,
		Slices:        mem.Slices,
		Automations:   mem.Automations,
		Notifications: mem.Notifications,
	}

	// 1. Manual run failure & success -> delivered to triggering actor bob (bypassing self-suppression!).
	bobPayload, _ := json.Marshal(map[string]any{"sender": map[string]any{"subject_id": "user_bob", "username": "bob", "kind": "human"}})
	manualFail := storage.AutomationRun{
		ID:           "arun_manual_fail",
		Account:      "acme",
		AutomationID: "ops/restart",
		Folder:       "/acme/ops",
		EventKind:    automations.EventManual,
		TriggeredBy:  "bob",
		Payload:      bobPayload,
		Status:       storage.AutomationRunFailed,
		Error:        "exit status 1",
	}
	NotifyAutomationRunFinished(ctx, deps, manualFail)
	// Duplicate call must be idempotent via DedupeKey.
	NotifyAutomationRunFinished(ctx, deps, manualFail)

	manualOK := storage.AutomationRun{
		ID:           "arun_manual_ok",
		Account:      "acme",
		AutomationID: "ops/restart",
		Folder:       "/acme/ops",
		EventKind:    automations.EventManual,
		TriggeredBy:  "bob",
		Payload:      bobPayload,
		Status:       storage.AutomationRunSucceeded,
	}
	NotifyAutomationRunFinished(ctx, deps, manualOK)

	bobNotifs, _, err := mem.Notifications.ListNotifications(ctx, "user_bob", false, 20)
	if err != nil {
		t.Fatalf("ListNotifications bob: %v", err)
	}
	if len(bobNotifs) != 2 {
		t.Fatalf("bob got %d notifications, want 2 (1 failed + 1 succeeded): %+v", len(bobNotifs), bobNotifs)
	}
	sawFail, sawOK := false, false
	for _, n := range bobNotifs {
		if n.Kind == storage.NotificationKindAutomationRunFailed && n.Href == "/runs/arun_manual_fail" {
			if !strings.Contains(n.Body, "run_id=arun_manual_fail") || !strings.Contains(n.Body, "automation_id=ops/restart") || !strings.Contains(n.Body, "status=failed") || !strings.Contains(n.Body, "event_kind=manual") {
				t.Fatalf("manual fail body missing metadata: %q", n.Body)
			}
			sawFail = true
		}
		if n.Kind == storage.NotificationKindAutomationRunSucceeded && n.Href == "/runs/arun_manual_ok" {
			sawOK = true
		}
	}
	if !sawFail || !sawOK {
		t.Fatalf("bob missing expected manual notifications: sawFail=%v sawOK=%v", sawFail, sawOK)
	}

	// 2. Scheduled run: first failure -> notify workflow maintainer (NOT every account admin!),
	// repeated same-day failures -> suppressed, next-day failure -> 1 deduplicated reminder,
	// subsequent success -> 1 recovery notification, second green success -> silent!
	createSchedRun := func(eventID, st string, ts time.Time) storage.AutomationRun {
		runs, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
			Account:      "acme",
			AutomationID: "ops/nightly-backup",
			Folder:       "/acme/ops",
			Action:       "bash",
			EventID:      eventID,
			EventKind:    automations.EventSchedule,
			Status:       storage.AutomationRunRunning,
		}})
		if err != nil || len(runs) != 1 {
			t.Fatalf("CreateAutomationRuns %s: %v", eventID, err)
		}
		updated, err := mem.Automations.UpdateAutomationRun(ctx, runs[0].ID, []string{storage.AutomationRunRunning}, storage.AutomationRunUpdate{
			Status: st,
			Error:  "backup error",
		})
		if err != nil {
			t.Fatalf("UpdateAutomationRun %s: %v", eventID, err)
		}
		if !ts.IsZero() {
			if ts.After(updated.CreatedAt) {
				updated.CreatedAt = ts
			}
			updated.FinishedAt = ts
		}
		return *updated
	}

	// First scheduled failure: must notify maintainer (NOT alice, who is not a slice admin of acme/ops).
	schedFail1 := createSchedRun("ev_sched_1", storage.AutomationRunFailed, time.Time{})
	NotifyAutomationRunFinished(ctx, deps, schedFail1)

	// Second & third consecutive failures same UTC day -> suppressed!
	// Anchor FinishedAt to schedFail1.FinishedAt so the test never crosses UTC midnight near 23:xx UTC.
	sameDayTime := schedFail1.FinishedAt
	schedFail2 := createSchedRun("ev_sched_2", storage.AutomationRunFailed, sameDayTime)
	NotifyAutomationRunFinished(ctx, deps, schedFail2)
	schedFail3 := createSchedRun("ev_sched_3", storage.AutomationRunFailed, sameDayTime)
	NotifyAutomationRunFinished(ctx, deps, schedFail3)

	maintNotifs, _, _ := mem.Notifications.ListNotifications(ctx, "user_maintainer", false, 20)
	if len(maintNotifs) != 1 || maintNotifs[0].Kind != storage.NotificationKindAutomationRunFailed {
		t.Fatalf("expected exactly 1 first-failure notification for maintainer, got %d: %+v", len(maintNotifs), maintNotifs)
	}
	aliceNotifs, _, _ := mem.Notifications.ListNotifications(ctx, "user_alice", false, 20)
	if len(aliceNotifs) != 0 {
		t.Fatalf("account owner alice should not be spammed when narrow slice maintainer exists, got %+v", aliceNotifs)
	}

	// Subsequent UTC day ongoing failure (>=24h later, anchored at 12:00 UTC so +1h never crosses midnight)
	// -> 1 reminder, second call same day deduped!
	nextDayNoon := sameDayTime.UTC().Truncate(24 * time.Hour).Add(48*time.Hour + 12*time.Hour)
	schedFailNextDay := createSchedRun("ev_sched_4", storage.AutomationRunFailed, nextDayNoon)
	NotifyAutomationRunFinished(ctx, deps, schedFailNextDay)
	schedFailNextDay2 := createSchedRun("ev_sched_5", storage.AutomationRunFailed, nextDayNoon.Add(time.Hour))
	NotifyAutomationRunFinished(ctx, deps, schedFailNextDay2)
	maintNotifs, _, _ = mem.Notifications.ListNotifications(ctx, "user_maintainer", false, 20)
	if len(maintNotifs) != 2 {
		t.Fatalf("expected 2 notifications (1 first failure + 1 daily reminder), got %d: %+v", len(maintNotifs), maintNotifs)
	}

	// Recovery on next scheduled success -> emits automation.run.recovered ONCE!
	schedRecover := createSchedRun("ev_sched_6", storage.AutomationRunSucceeded, nextDayNoon.Add(2*time.Hour))
	NotifyAutomationRunFinished(ctx, deps, schedRecover)
	NotifyAutomationRunFinished(ctx, deps, schedRecover) // deduped!
	// Subsequent green scheduled run -> silent!
	schedGreen := createSchedRun("ev_sched_7", storage.AutomationRunSucceeded, nextDayNoon.Add(3*time.Hour))
	NotifyAutomationRunFinished(ctx, deps, schedGreen)

	maintNotifs, _, _ = mem.Notifications.ListNotifications(ctx, "user_maintainer", false, 20)
	if len(maintNotifs) != 3 {
		t.Fatalf("expected 3 notifications (first fail, daily reminder, recovery), got %d: %+v", len(maintNotifs), maintNotifs)
	}
	if maintNotifs[0].Kind != storage.NotificationKindAutomationRunRecovered || maintNotifs[0].Href != "/runs/"+schedRecover.ID {
		t.Fatalf("latest maintainer notification = %+v, want automation.run.recovered for %s", maintNotifs[0], schedRecover.ID)
	}

	// 3. Push deploy failure -> notifies maintainer + triggering actor (bob); green push is silent.
	pushFail := storage.AutomationRun{
		ID:           "arun_push_fail",
		Account:      "acme",
		AutomationID: "ops/deploy-vm",
		Folder:       "/acme/ops",
		EventKind:    automations.EventPush,
		Payload:      bobPayload,
		Status:       storage.AutomationRunFailed,
		Error:        "deploy exited 2",
	}
	NotifyAutomationRunFinished(ctx, deps, pushFail)
	pushOK := storage.AutomationRun{
		ID:           "arun_push_ok",
		Account:      "acme",
		AutomationID: "ops/deploy-vm",
		Folder:       "/acme/ops",
		EventKind:    automations.EventPush,
		Payload:      bobPayload,
		Status:       storage.AutomationRunSucceeded,
	}
	NotifyAutomationRunFinished(ctx, deps, pushOK)

	bobNotifs, _, _ = mem.Notifications.ListNotifications(ctx, "user_bob", false, 20)
	if len(bobNotifs) != 3 || bobNotifs[0].Href != "/runs/arun_push_fail" {
		t.Fatalf("expected bob to receive push failure (total 3), got %d: %+v", len(bobNotifs), bobNotifs)
	}
	maintNotifs, _, _ = mem.Notifications.ListNotifications(ctx, "user_maintainer", false, 20)
	if len(maintNotifs) != 4 || maintNotifs[0].Href != "/runs/arun_push_fail" {
		t.Fatalf("expected maintainer to receive push failure (total 4), got %d: %+v", len(maintNotifs), maintNotifs)
	}

	// 4. Skipped runs: CI changeset.*, preview run, pipeline child, canceled/superseded -> ZERO notifications.
	beforeBob := len(bobNotifs)
	beforeMaint := len(maintNotifs)
	for _, skipped := range []storage.AutomationRun{
		{ID: "arun_ci", Account: "acme", AutomationID: "ops/ci", Folder: "/acme/ops", EventKind: automations.EventChangesetUpdated, Payload: bobPayload, Status: storage.AutomationRunFailed},
		{ID: "arun_preview", Account: "acme", AutomationID: "ops/restart", Folder: "/acme/ops", EventKind: automations.EventManual, Payload: bobPayload, IsPreview: true, Status: storage.AutomationRunFailed},
		{ID: "arun_child", Account: "acme", AutomationID: "ops/pipe", Folder: "/acme/ops", EventKind: automations.EventManual, Payload: bobPayload, ParentRunID: "arun_parent", Status: storage.AutomationRunFailed},
		{ID: "arun_canceled", Account: "acme", AutomationID: "ops/restart", Folder: "/acme/ops", EventKind: automations.EventManual, Payload: bobPayload, Status: storage.AutomationRunCanceled},
	} {
		NotifyAutomationRunFinished(ctx, deps, skipped)
	}
	bobAfter, _, _ := mem.Notifications.ListNotifications(ctx, "user_bob", false, 20)
	maintAfter, _, _ := mem.Notifications.ListNotifications(ctx, "user_maintainer", false, 20)
	if len(bobAfter) != beforeBob || len(maintAfter) != beforeMaint {
		t.Fatalf("skipped runs unexpectedly emitted notifications: bob %d->%d, maint %d->%d", beforeBob, len(bobAfter), beforeMaint, len(maintAfter))
	}
}
