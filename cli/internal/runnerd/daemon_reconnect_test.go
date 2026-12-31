package runnerd

import (
	"context"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestHandleAssignedRunEmitsRunningBeforeWaitingForCheckSlot(t *testing.T) {
	d := newTestCheckDaemon(t)
	d.Host.ServerAddr = "127.0.0.1:50051"
	d.CheckSlots = make(chan struct{}, 1)
	// Occupy the only local slot before dispatching a new run.
	d.CheckSlots <- struct{}{}
	defer func() { <-d.CheckSlots }()

	sq := newTestAgentSendQueue(16)
	d.SendQueue = sq
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.BaseCtx = runCtx

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.HandleAssignRuns(&corev1.AssignRuns{
			Runs: []*corev1.WorkflowRunAssignment{{
				RunId:          "run-queued-slot",
				ExecutionEpoch: 1,
				LeaseId:        "lease-queued-slot",
				WorkflowId:     "ci/test",
				Checkout:       "none",
				Command:        "echo hi",
			}},
		})
	}()

	// Even though CheckSlots is full, the daemon MUST emit Phase="running"
	// immediately so the 90-second server dispatch deadline does not expire.
	select {
	case msg := <-sq.Ch:
		upd := msg.GetRunUpdate()
		if upd == nil || upd.GetRunId() != "run-queued-slot" || upd.GetPhase() != "running" || upd.GetFinal() {
			t.Fatalf("first message = %+v, want non-final running update for run-queued-slot", msg)
		}
		if upd.GetLeaseId() != "lease-queued-slot" || upd.GetExecutionEpoch() != 1 {
			t.Fatalf("running update lease/epoch = (%q, %d), want (lease-queued-slot, 1)", upd.GetLeaseId(), upd.GetExecutionEpoch())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for immediate running ack while CheckSlots is full")
	}

	// Verify ActiveRunsSnapshot reports the in-flight run with epoch and lease_id,
	// and RegisterRunner + Heartbeat messages include it with active_runs_reported=true.
	active := d.ActiveRunsSnapshot()
	if len(active) != 1 || active[0].GetRunId() != "run-queued-slot" || active[0].GetExecutionEpoch() != 1 || active[0].GetLeaseId() != "lease-queued-slot" {
		t.Fatalf("ActiveRunsSnapshot = %+v, want 1 entry for run-queued-slot", active)
	}

	regMsg := d.registerDaemonMessage("t420", "runner", "inst-test", 2)
	reg := regMsg.GetRegister()
	if reg == nil || !reg.GetActiveRunsReported() || len(reg.GetActiveRuns()) != 1 || reg.GetActiveRuns()[0].GetRunId() != "run-queued-slot" {
		t.Fatalf("registerDaemonMessage = %+v, want active_runs_reported=true with run-queued-slot", regMsg)
	}

	// Ping response heartbeat must also carry active_runs + active_runs_reported=true.
	d.HandleServerMessage(runCtx, cancel, &corev1.ServerMessage{Payload: &corev1.ServerMessage_Ping{Ping: &corev1.Ping{}}})
	select {
	case msg := <-sq.Ch:
		hb := msg.GetHeartbeat()
		if hb == nil || !hb.GetActiveRunsReported() || len(hb.GetActiveRuns()) != 1 || hb.GetActiveRuns()[0].GetRunId() != "run-queued-slot" {
			t.Fatalf("ping heartbeat = %+v, want active_runs_reported=true with run-queued-slot", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ping heartbeat")
	}

	// Cancel the blocked run and ensure it exits cleanly with a canceled terminal update.
	d.HandleCancelAssignedRun(&corev1.CancelAssignedRun{
		RunId:          "run-queued-slot",
		ExecutionEpoch: 1,
		Reason:         "canceled",
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled assigned run to exit")
	}
	if len(d.ActiveRunsSnapshot()) != 0 {
		t.Fatalf("ActiveRunsSnapshot after cancel = %+v, want empty", d.ActiveRunsSnapshot())
	}
}
