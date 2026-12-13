package notification

import (
	"context"
	"log/slog"
	"strings"

	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/pubsub"
	"gitslice.io/gitslice/server/storage"
)

// WatchSignal is a lightweight wakeup payload emitted by WatchHub subscribers.
type WatchSignal struct {
	Kind string
}

// WatchHub fans out lightweight wakeup signals locally via pubsub.Hub and
// across replicas via clusterbus. Durable storage remains the source of truth.
type WatchHub struct {
	hub *pubsub.Hub[WatchSignal]
	bus clusterbus.Bus
}

// NewWatchHub returns a WatchHub optionally bridged to peer replicas through bus.
func NewWatchHub(bus clusterbus.Bus) *WatchHub {
	return &WatchHub{
		hub: pubsub.NewHub[WatchSignal](64),
		bus: bus,
	}
}

func watchTopicChangeset(changesetID string) string {
	return "cs:" + strings.TrimSpace(changesetID)
}

func watchTopicAutomationRun(runID string) string {
	return "arun:" + strings.TrimSpace(runID)
}

func watchTopicSubject(subjectID string) string {
	return "subj:" + strings.TrimSpace(subjectID)
}

func publishClusterSignal(ctx context.Context, bus clusterbus.Bus, sig clusterbus.Signal) {
	if bus == nil {
		return
	}
	if err := bus.Publish(ctx, sig); err != nil {
		slog.Warn("cluster bus publish failed", "kind", sig.Kind, "target", sig.Target, "error", err)
	}
}

// Subscribe registers a local channel for wakeups on topic.
func (w *WatchHub) Subscribe(topic string) (<-chan WatchSignal, func()) {
	if w == nil || w.hub == nil {
		return nil, func() {}
	}
	return w.hub.Subscribe(topic)
}

// NotifyChangeset wakes local and cross-replica watchers of changesetID.
func (w *WatchHub) NotifyChangeset(ctx context.Context, changesetID, kind string) {
	if w == nil {
		return
	}
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return
	}
	w.hub.Publish(watchTopicChangeset(changesetID), WatchSignal{Kind: kind})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindChangesetEvent,
		Target: changesetID,
		Ref:    kind,
	})
}

// NotifyAutomationRun wakes local and cross-replica watchers of run, its parent
// step run (if any), and its associated changeset (if any).
func (w *WatchHub) NotifyAutomationRun(ctx context.Context, run storage.AutomationRun) {
	if w == nil {
		return
	}
	runID := strings.TrimSpace(run.ID)
	parentID := strings.TrimSpace(run.ParentRunID)
	csID := strings.TrimSpace(run.ChangesetID)
	if runID != "" {
		w.hub.Publish(watchTopicAutomationRun(runID), WatchSignal{Kind: "automation.updated"})
	}
	if parentID != "" && parentID != runID {
		w.hub.Publish(watchTopicAutomationRun(parentID), WatchSignal{Kind: "automation.updated"})
	}
	if csID != "" {
		w.hub.Publish(watchTopicChangeset(csID), WatchSignal{Kind: "automation.updated"})
	}
	if runID != "" {
		publishClusterSignal(ctx, w.bus, clusterbus.Signal{
			Kind:   clusterbus.KindAutomationRun,
			Target: runID,
			Ref:    csID,
		})
	}
	if parentID != "" && parentID != runID {
		publishClusterSignal(ctx, w.bus, clusterbus.Signal{
			Kind:   clusterbus.KindAutomationRun,
			Target: parentID,
			Ref:    csID,
		})
	}
}

// NotifyNotification wakes local and cross-replica inbox watchers for recipientSubjectID.
func (w *WatchHub) NotifyNotification(ctx context.Context, recipientSubjectID, notificationID string) {
	if w == nil {
		return
	}
	recipientSubjectID = strings.TrimSpace(recipientSubjectID)
	if recipientSubjectID == "" {
		return
	}
	w.hub.Publish(watchTopicSubject(recipientSubjectID), WatchSignal{Kind: "notification.created"})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindNotification,
		Target: recipientSubjectID,
		Ref:    strings.TrimSpace(notificationID),
	})
}

// NotifyAll wakes every active local watcher to resync from durable storage.
func (w *WatchHub) NotifyAll() {
	if w == nil || w.hub == nil {
		return
	}
	w.hub.PublishAll(WatchSignal{Kind: "resync"})
}

// HandleClusterSignal translates a peer clusterbus.Signal into local watch wakeups.
func (w *WatchHub) HandleClusterSignal(sig clusterbus.Signal) {
	if w == nil || w.hub == nil {
		return
	}
	switch sig.Kind {
	case clusterbus.KindChangesetEvent:
		if sig.Target != "" {
			w.hub.Publish(watchTopicChangeset(sig.Target), WatchSignal{Kind: sig.Ref})
		}
	case clusterbus.KindAutomationRun:
		if sig.Target != "" {
			w.hub.Publish(watchTopicAutomationRun(sig.Target), WatchSignal{Kind: "automation.updated"})
		}
		if sig.Ref != "" {
			w.hub.Publish(watchTopicChangeset(sig.Ref), WatchSignal{Kind: "automation.updated"})
		}
	case clusterbus.KindNotification:
		if sig.Target != "" {
			w.hub.Publish(watchTopicSubject(sig.Target), WatchSignal{Kind: "notification.created"})
		}
	case clusterbus.KindCommitPublished, clusterbus.KindBusReconnected:
		w.hub.PublishAll(WatchSignal{Kind: sig.Kind})
	}
}
