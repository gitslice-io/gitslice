package service

import (
	"context"
	"log/slog"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/clusterbus"
)

const (
	clusterSignalConcurrency = 16
	clusterSignalTimeout     = 15 * time.Second
)

func publishClusterSignal(ctx context.Context, bus clusterbus.Bus, sig clusterbus.Signal) {
	if bus == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := bus.Publish(pubCtx, sig); err != nil {
		slog.Warn("cluster bus publish failed", "kind", sig.Kind, "target", sig.Target, "error", err)
	}
}

// runClusterBus subscribes this replica's RunnerService and CheckDispatcher to
// peer signals on s.bus and runs the bus loop until ctx is canceled.
func (s *RunnerService) runClusterBus(ctx context.Context) {
	if s == nil || s.bus == nil {
		return
	}
	sem := make(chan struct{}, clusterSignalConcurrency)
	runAsync := func(fn func(context.Context)) {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		default:
			// Drop if local async handlers are saturated; periodic sweep and
			// durable storage replay remain authoritative.
			return
		}
		go func() {
			defer func() { <-sem }()
			sigCtx, cancel := context.WithTimeout(ctx, clusterSignalTimeout)
			defer cancel()
			fn(sigCtx)
		}()
	}

	unsub := s.bus.Subscribe(func(sig clusterbus.Signal) {
		switch sig.Kind {
		case clusterbus.KindCheckLog:
			if s.checkLogs != nil && sig.Target != "" {
				s.checkLogs.Publish(sig.Target, nil)
			}
		case clusterbus.KindDaemonCheckQueued:
			if s.hub == nil || s.dispatcher == nil || sig.Target == "" {
				return
			}
			if len(s.hub.Conns(sig.Target)) == 0 {
				return
			}
			daemonID := sig.Target
			runAsync(func(sigCtx context.Context) {
				s.dispatcher.dispatchQueued(sigCtx, daemonID)
			})
		case clusterbus.KindDaemonCheckCancel:
			if s.hub == nil || sig.Target == "" || sig.Ref == "" {
				return
			}
			for _, conn := range s.hub.Conns(sig.Target) {
				conn.TrySend(&corev1.ServerMessage{Payload: &corev1.ServerMessage_CancelCheck{CancelCheck: &corev1.CancelCheckRun{
					RunId: sig.Ref,
				}}})
			}
		case clusterbus.KindCommitPublished:
			if s.watch != nil {
				s.watch.HandleClusterSignal(sig)
			}
			if s.onCommitPublished != nil {
				s.onCommitPublished(sig.Target)
			}
		case clusterbus.KindChangesetEvent,
			clusterbus.KindAutomationRun,
			clusterbus.KindNotification,
			clusterbus.KindSliceEvent,
			clusterbus.KindRunnerEvent,
			clusterbus.KindAccountAutomationEvent,
			clusterbus.KindRunLog:
			if s.watch != nil {
				s.watch.HandleClusterSignal(sig)
			}
		case clusterbus.KindCLIReleaseReady:
			if sig.Target == "" {
				return
			}
			tag := sig.Target
			runAsync(func(sigCtx context.Context) {
				s.handleCLIReleaseReadySignal(sigCtx, tag)
			})
		case clusterbus.KindRunnerJobReady:
			if s.hub == nil || sig.Target == "" || sig.Ref == "" || len(s.hub.OnlineDaemonIDs()) == 0 {
				return
			}
			account := sig.Target
			runID, action, _ := strings.Cut(sig.Ref, "|")
			runAsync(func(sigCtx context.Context) {
				s.deliverRunnerJobReadyLocal(sigCtx, account, runID, action)
			})
		case clusterbus.KindCancelAutomationRun:
			if s.hub == nil || sig.Target == "" || sig.Ref == "" || len(s.hub.OnlineDaemonIDs()) == 0 {
				return
			}
			account := sig.Target
			runID, reason, _ := strings.Cut(sig.Ref, "|")
			runAsync(func(sigCtx context.Context) {
				s.deliverCancelAutomationRunLocal(sigCtx, account, runID, reason)
			})
		case clusterbus.KindBusReconnected:
			if s.checkLogs != nil {
				s.checkLogs.PublishAll(nil)
			}
			if s.watch != nil {
				s.watch.HandleClusterSignal(sig)
			}
			if s.onCommitPublished != nil {
				s.onCommitPublished("")
			}
			if s.hub != nil && s.dispatcher != nil {
				for _, daemonID := range s.hub.OnlineDaemonIDs() {
					daemonID := daemonID
					runAsync(func(sigCtx context.Context) {
						s.dispatcher.dispatchQueued(sigCtx, daemonID)
					})
				}
			}
		}
	})
	defer unsub()
	s.bus.Run(ctx)
}
