package service

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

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

// runClusterBus subscribes this replica's RunnerService and WatchHub to peer
// signals on s.bus and runs until ctx is canceled.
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
		case clusterbus.KindWorkflowRunQueued:
			if s.hub == nil || s.Workflows == nil || sig.Ref == "" {
				return
			}
			runID := sig.Ref
			runAsync(func(sigCtx context.Context) {
				if run, err := s.Workflows.GetRun(sigCtx, runID); err == nil {
					s.tryAssignQueuedRunLocal(sigCtx, run)
				}
			})

		case clusterbus.KindWorkflowRunCancel:
			if s.hub == nil || sig.Target == "" || sig.Ref == "" {
				return
			}
			account := sig.Target
			parts := strings.SplitN(sig.Ref, "|", 3)
			runID := parts[0]
			epoch := 0
			reason := ""
			if len(parts) >= 2 {
				epoch, _ = strconv.Atoi(parts[1])
			}
			if len(parts) == 3 {
				reason = parts[2]
			}
			runAsync(func(sigCtx context.Context) {
				s.deliverCancelWorkflowRunLocal(sigCtx, account, runID, epoch, reason)
			})

		case clusterbus.KindCommitPublished:
			if s.watch != nil {
				s.watch.HandleClusterSignal(sig)
			}
			if s.onCommitPublished != nil {
				s.onCommitPublished(sig.Target)
			}

		case clusterbus.KindChangesetEvent,
			clusterbus.KindWorkflowRunUpdated,
			clusterbus.KindWorkflowRunLog,
			clusterbus.KindCheckUpdated,
			clusterbus.KindNotification,
			clusterbus.KindSliceEvent,
			clusterbus.KindRunnerEvent,
			clusterbus.KindAccountWorkflowEvent:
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

		case clusterbus.KindBusReconnected:
			if s.watch != nil {
				s.watch.HandleClusterSignal(sig)
			}
			if s.onCommitPublished != nil {
				s.onCommitPublished("")
			}
			if s.hub != nil {
				for _, runnerID := range s.hub.OnlineDaemonIDs() {
					runnerID := runnerID
					for _, conn := range s.hub.Conns(runnerID) {
						conn := conn
						runAsync(func(sigCtx context.Context) {
							s.dispatchQueuedForRunner(sigCtx, runnerID, conn)
						})
					}
				}
			}
		}
	})
	defer unsub()
	s.bus.Run(ctx)
}
