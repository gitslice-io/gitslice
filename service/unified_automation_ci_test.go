package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/automations"
	"gitslice.io/gitslice/internal/automationspec"
	"gitslice.io/gitslice/internal/checks"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestDaemonContainerBashDispatchAndLogFallback(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)
	handlers.Changeset.dispatcher.Automations = mem.Automations
	handlers.Automation.Automations = mem.Automations
	handlers.Automation.Engine = &automations.Engine{}
	handlers.Check.Automations = mem.Automations
	alice := subjectCtx("user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	ref, err := handlers.Repository.GetRef(alice, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, handlers, sliceRef, ref.CommitId, "unified ci", "/acme/payment/app.go", "package payment\n")
	slice, err := mem.Slices.Resolve(ctx, sliceRef)
	if err != nil {
		t.Fatal(err)
	}

	// Register an online automation daemon for the slice.
	daemonID := "agent_mac_ci"
	if _, err := mem.Slices.SetCIDaemons(ctx, slice.GetId(), []string{daemonID}); err != nil {
		t.Fatal(err)
	}
	if err := mem.Agents.ExposeDaemon(ctx, daemonID, slice.GetId(), "user_alice"); err != nil {
		t.Fatal(err)
	}
	conn := handlers.Agent.hub.RegisterDaemon(daemonID, storage.InstanceKey(daemonID, "p1"), 2)
	defer handlers.Agent.hub.UnregisterDaemon(conn)

	spec := automations.RunSpec{
		Name: "unit",
		Automation: automations.Automation{
			On:       []string{automations.EventChangesetCreated},
			Required: true,
			Checks:   []string{"unit"},
			Timeout:  15 * time.Minute,
			Action: automations.Action{
				Kind: automations.ActionBash,
				Bash: &automations.BashAction{
					Run:      "go test ./...",
					Checkout: automationspec.BashCheckoutFolder,
					Image:    "golang:1.24",
					Cache:    []automationspec.BashCacheSpec{{Paths: []string{"/cache/go-build"}}},
					Build: &checks.Build{
						Context:    ".",
						Dockerfile: "ci/Dockerfile",
						Inputs:     []string{"go.mod"},
					},
				},
			},
		},
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	createdRuns, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "payment/unit",
		Folder:       "/acme/payment",
		Action:       automations.ActionBash,
		EventID:      "evt_unified_1",
		EventKind:    automations.EventChangesetCreated,
		ChangesetID:  cs.GetId(),
		PatchsetID:   ps.GetId(),
		TargetRef:    automations.DefaultRef,
		Spec:         rawSpec,
		Status:       storage.AutomationRunQueued,
		MaxAttempts:  1,
	}})
	if err != nil || len(createdRuns) != 1 {
		t.Fatalf("CreateAutomationRuns() = %v, %v", createdRuns, err)
	}
	autoRun := createdRuns[0]

	// LaunchAutomationBash creates a linked CheckRun assigned to the daemon.
	created, err := handlers.Changeset.dispatcher.LaunchAutomationBash(ctx, autoRun, spec)
	if err != nil || created != 1 {
		t.Fatalf("LaunchAutomationBash() = %d, %v; want 1, nil", created, err)
	}
	checkRuns, err := mem.Checks.ListCheckRuns(ctx, cs.GetId(), ps.GetId())
	if err != nil || len(checkRuns) != 1 {
		t.Fatalf("ListCheckRuns() = %v, %v; want 1", checkRuns, err)
	}
	cr := checkRuns[0]
	if cr.GetCheckName() != "payment/unit" || cr.GetAutomationRunId() != autoRun.ID || cr.GetDaemonId() != daemonID {
		t.Fatalf("unexpected check run: %+v", cr)
	}

	// rebuildRunChecksMessage builds a RunChecks payload purely from the AutomationRun (no checks.yaml needed!).
	msg, err := handlers.Changeset.dispatcher.rebuildRunChecksMessage(ctx, checkRuns)
	if err != nil || msg == nil || len(msg.GetRunChecks().GetChecks()) != 1 {
		t.Fatalf("rebuildRunChecksMessage() = %+v, %v", msg, err)
	}
	protoSpec := msg.GetRunChecks().GetChecks()[0]
	if protoSpec.GetCommand() != "go test ./..." || protoSpec.GetImage() != "golang:1.24" {
		t.Fatalf("unexpected proto check spec: command=%q image=%q", protoSpec.GetCommand(), protoSpec.GetImage())
	}
	if len(protoSpec.GetCache()) != 1 || protoSpec.GetCache()[0] != "/cache/go-build" {
		t.Fatalf("unexpected proto caches: %+v", protoSpec.GetCache())
	}
	if protoSpec.GetWorkingDir() != "/payment" {
		t.Fatalf("WorkingDir = %q, want /payment", protoSpec.GetWorkingDir())
	}
	if len(protoSpec.GetMaterializePaths()) != 1 || protoSpec.GetMaterializePaths()[0] != "/payment" {
		t.Fatalf("MaterializePaths = %+v, want [/payment]", protoSpec.GetMaterializePaths())
	}

	// Check logs appended by agentd are visible via AutomationService.ListAutomationRunLogs.
	if _, err := mem.Checks.AppendCheckRunLog(ctx, cr.GetId(), 1, "stdout", "PASS ok payment\n"); err != nil {
		t.Fatal(err)
	}
	logResp, err := handlers.Automation.ListAutomationRunLogs(alice, &corev1.ListAutomationRunLogsRequest{RunId: autoRun.ID})
	if err != nil {
		t.Fatalf("ListAutomationRunLogs() error = %v", err)
	}
	if len(logResp.GetLogs()) != 1 || logResp.GetLogs()[0].GetChunk() != "PASS ok payment\n" {
		t.Fatalf("unexpected fallback logs: %+v", logResp.GetLogs())
	}
}

func TestDaemonCheckRunUpdateSettlesLinkedAutomationRunSynchronously(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)
	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		Checks:      mem.Checks,
		Automations: mem.Automations,
	}, automations.Options{})
	handlers.setAutomationEngine(engine)
	alice := subjectCtx("user_alice")

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	ref, err := handlers.Repository.GetRef(alice, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, alice, handlers, sliceRef, ref.CommitId, "failing check", "/acme/payment/app.go", "package payment\n")
	slice, err := mem.Slices.Resolve(ctx, sliceRef)
	if err != nil {
		t.Fatal(err)
	}

	daemonID := "agent_sync_settle"
	if _, err := mem.Slices.SetCIDaemons(ctx, slice.GetId(), []string{daemonID}); err != nil {
		t.Fatal(err)
	}
	if err := mem.Agents.ExposeDaemon(ctx, daemonID, slice.GetId(), "user_alice"); err != nil {
		t.Fatal(err)
	}
	conn := handlers.Agent.hub.RegisterDaemon(daemonID, storage.InstanceKey(daemonID, "p1"), 2)
	defer handlers.Agent.hub.UnregisterDaemon(conn)

	spec := automations.RunSpec{
		Name: "unit",
		Automation: automations.Automation{
			On:       []string{automations.EventChangesetCreated},
			Required: true,
			Checks:   []string{"unit"},
			Timeout:  15 * time.Minute,
			Action: automations.Action{
				Kind: automations.ActionBash,
				Bash: &automations.BashAction{Run: "exit 1"},
			},
		},
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	createdRuns, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{{
		Account:      "acme",
		AutomationID: "payment/unit",
		Folder:       "/acme/payment",
		Action:       automations.ActionBash,
		EventID:      "evt_sync_settle",
		EventKind:    automations.EventChangesetCreated,
		ChangesetID:  cs.GetId(),
		PatchsetID:   ps.GetId(),
		TargetRef:    automations.DefaultRef,
		Spec:         rawSpec,
		Status:       storage.AutomationRunWaiting,
		MaxAttempts:  1,
	}})
	if err != nil || len(createdRuns) != 1 {
		t.Fatalf("CreateAutomationRuns() = %v, %v", createdRuns, err)
	}
	autoRun := createdRuns[0]

	created, err := handlers.Changeset.dispatcher.LaunchAutomationBash(ctx, autoRun, spec)
	if err != nil || created != 1 {
		t.Fatalf("LaunchAutomationBash() = %d, %v; want 1, nil", created, err)
	}
	checkRuns, err := mem.Checks.ListCheckRuns(ctx, cs.GetId(), ps.GetId())
	if err != nil || len(checkRuns) != 1 {
		t.Fatalf("ListCheckRuns() = %v, %v; want 1", checkRuns, err)
	}
	cr := checkRuns[0]

	// Subscribe to check log notifications (mirroring StreamCheckRun / gs create --submit)
	// and verify the parent automation_run is ALREADY failed before the watcher wakes,
	// even with no background events.Dispatcher running.
	ch, unsub := handlers.Agent.checkLogs.Subscribe(cr.GetId())
	defer unsub()

	watcherSawStatus := make(chan string, 1)
	go func() {
		<-ch
		got, getErr := mem.Automations.GetAutomationRun(ctx, autoRun.ID)
		if getErr != nil {
			watcherSawStatus <- "error:" + getErr.Error()
			return
		}
		watcherSawStatus <- got.Status
	}()

	handlers.Agent.handleCheckRunUpdate(ctx, daemonID, conn, &corev1.CheckRunUpdate{
		RunId:    cr.GetId(),
		Status:   "failed",
		ExitCode: 1,
		Summary:  "exit 1",
		Final:    true,
	})

	gotStatus := <-watcherSawStatus
	if gotStatus != storage.AutomationRunFailed {
		t.Fatalf("automation_run status when check log watcher woke = %q, want %q", gotStatus, storage.AutomationRunFailed)
	}
}
