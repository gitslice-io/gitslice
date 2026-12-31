package runnerd

import (
	"context"
	"fmt"

	"gitslice.io/gitslice/cli/internal/checkexec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func (d *Daemon) HandleServerMessage(ctx context.Context, cancel context.CancelFunc, msg *corev1.ServerMessage) {
	switch payload := msg.GetPayload().(type) {
	case *corev1.ServerMessage_Ping:
		if err := d.sendDaemonMessage(ctx, HeartbeatDaemonMessageWithActiveRuns(d.ActiveRunsSnapshot())); err != nil {
			cancel()
		}
	case *corev1.ServerMessage_AssignRuns:
		if d.EventsOnly {
			d.emitSetupFailureForAssignRuns(payload.AssignRuns, fmt.Errorf("runner is running in --events-only mode and does not execute workflow runs"))
			return
		}
		fmt.Fprintf(d.Host.stderr(), "runner received AssignRuns: runs=%d run_ids=%v\n", len(payload.AssignRuns.GetRuns()), AssignRunIDs(payload.AssignRuns))
		if d.Once && len(payload.AssignRuns.GetRuns()) > 0 {
			d.onceClaimed.Store(true)
		}
		d.beginWork()
		go func() {
			defer func() {
				d.endWork()
				if d.Once {
					d.scheduleOnceAckFallback()
				}
			}()
			d.HandleAssignRuns(payload.AssignRuns)
		}()
	case *corev1.ServerMessage_CancelRun:
		d.markActivity()
		d.HandleCancelAssignedRun(payload.CancelRun)
	case *corev1.ServerMessage_RunAck:
		d.markActivity()
		d.HandleWorkflowRunAck(payload.RunAck)
	case *corev1.ServerMessage_EventNotice:
		d.markActivity()
		d.HandleEventNotice(payload.EventNotice)
	case *corev1.ServerMessage_CliUpdateAvailable:
		if payload.CliUpdateAvailable != nil {
			d.notifyCLIUpdate(payload.CliUpdateAvailable.GetLatestVersion())
		}
	}
}

func (d *Daemon) resendPendingAll() {
	d.mu.Lock()
	checkOutboxes := make([]*CheckRunOutbox, 0, len(d.checkRunOutboxes))
	for _, outbox := range d.checkRunOutboxes {
		checkOutboxes = append(checkOutboxes, outbox)
	}
	d.mu.Unlock()
	for _, outbox := range checkOutboxes {
		outbox.OutMu.Lock()
		d.flushCheckRunPendingLocked(outbox)
		outbox.OutMu.Unlock()
	}
}

func (d *Daemon) sendDaemonMessage(ctx context.Context, msg *corev1.RunnerMessage) error {
	d.mu.Lock()
	sendQueue := d.SendQueue
	d.mu.Unlock()
	if sendQueue == nil {
		return context.Canceled
	}
	return sendQueue.Send(ctx, msg)
}

func (d *Daemon) registerDaemonMessage(name, runtimeName, instanceID string, concurrency int) *corev1.RunnerMessage {
	msg := RegisterDaemonMessageWithLabels(name, runtimeName, d.Host.Version, instanceID, concurrency, !checkexec.RequireContainerChecks(), d.Labels)
	if reg := msg.GetRegister(); reg != nil {
		reg.ActiveRuns = d.ActiveRunsSnapshot()
		reg.ActiveRunsReported = true
		if reg.GetMetadata() != nil {
			if len(d.AgentHarnesses) > 0 {
				reg.Metadata.AgentHarnesses = append([]string(nil), d.AgentHarnesses...)
			}
			if d.AgentSandbox != "" {
				reg.Metadata.AgentSandbox = d.AgentSandbox
			}
		}
	}
	return msg
}
