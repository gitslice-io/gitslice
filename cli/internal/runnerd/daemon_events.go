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
		if err := d.sendDaemonMessage(ctx, HeartbeatDaemonMessage()); err != nil {
			cancel()
		}
	case *corev1.ServerMessage_RunChecks:
		if d.EventsOnly {
			d.emitSetupFailureForRunChecks(payload.RunChecks, fmt.Errorf("runner is running in --events-only mode and does not execute CI checks"))
			return
		}
		fmt.Fprintf(d.Host.stderr(), "runner received RunChecks: checks=%d run_ids=%v\n", len(payload.RunChecks.GetChecks()), RunCheckIDs(payload.RunChecks))
		if d.Once && len(payload.RunChecks.GetChecks()) > 0 {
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
			d.HandleRunChecks(payload.RunChecks)
		}()
	case *corev1.ServerMessage_CancelCheck:
		d.markActivity()
		d.HandleCancelCheckRun(payload.CancelCheck)
	case *corev1.ServerMessage_CheckAck:
		d.markActivity()
		d.HandleCheckRunAck(payload.CheckAck)
	case *corev1.ServerMessage_EventNotice:
		d.markActivity()
		d.HandleEventNotice(payload.EventNotice)
	case *corev1.ServerMessage_RunnerJobReady:
		d.markActivity()
		if d.OnRunnerJobReady != nil && payload.RunnerJobReady != nil {
			go d.OnRunnerJobReady(payload.RunnerJobReady)
		}
	case *corev1.ServerMessage_CancelAutomationRun:
		d.markActivity()
		if d.OnCancelAutomationRun != nil && payload.CancelAutomationRun != nil {
			go d.OnCancelAutomationRun(payload.CancelAutomationRun)
		}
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

func (d *Daemon) sendDaemonMessage(ctx context.Context, msg *corev1.DaemonMessage) error {
	d.mu.Lock()
	sendQueue := d.SendQueue
	d.mu.Unlock()
	if sendQueue == nil {
		return context.Canceled
	}
	return sendQueue.Send(ctx, msg)
}

func (d *Daemon) registerDaemonMessage(name, runtimeName, instanceID string, concurrency int) *corev1.DaemonMessage {
	msg := RegisterDaemonMessageWithLabels(name, runtimeName, d.Host.Version, instanceID, concurrency, !checkexec.RequireContainerChecks(), d.Labels)
	if reg := msg.GetRegister(); reg != nil && reg.GetMetadata() != nil {
		if len(d.AgentHarnesses) > 0 {
			reg.Metadata.AgentHarnesses = append([]string(nil), d.AgentHarnesses...)
		}
		if d.AgentSandbox != "" {
			reg.Metadata.AgentSandbox = d.AgentSandbox
		}
	}
	return msg
}
