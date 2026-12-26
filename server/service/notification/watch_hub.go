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
	Kind     string
	Account  string
	Slice    string
	EntityID string
	RunID    string
	Offset   int64
	Chunk    string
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

func normalizeSliceKey(account, slice string) (string, string, string) {
	acct := strings.ToLower(strings.TrimSpace(account))
	sl := strings.ToLower(strings.TrimSpace(slice))
	if acct == "" || sl == "" {
		return "", "", ""
	}
	return acct, sl, acct + "/" + sl
}

func watchTopicSlice(account, slice string) string {
	_, _, key := normalizeSliceKey(account, slice)
	return "slice:" + key
}

func watchTopicRunners(account string) string {
	return "runners:" + strings.ToLower(strings.TrimSpace(account))
}

func watchTopicRunLog(runID string) string {
	return "runlog:" + strings.TrimSpace(runID)
}

func encodeSignalRef(kind, entityID string) string {
	kind = strings.TrimSpace(kind)
	entityID = strings.TrimSpace(entityID)
	if entityID == "" {
		return kind
	}
	return kind + "|" + entityID
}

func decodeSignalRef(ref, defaultKind string) (kind, entityID string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return defaultKind, ""
	}
	if k, id, ok := strings.Cut(ref, "|"); ok {
		k = strings.TrimSpace(k)
		if k == "" {
			k = defaultKind
		}
		return k, strings.TrimSpace(id)
	}
	return ref, ""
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

// NotifySlice wakes local and cross-replica watchers of slice <account>/<slice>
// for slice-scoped events (e.g. "changeset.updated", "review.updated",
// "issue.updated", "release.updated", "mirror.updated", "automation.updated").
func (w *WatchHub) NotifySlice(ctx context.Context, account, slice, kind, entityID string) {
	if w == nil {
		return
	}
	acct, sl, key := normalizeSliceKey(account, slice)
	if key == "" {
		return
	}
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "slice.updated"
	}
	entityID = strings.TrimSpace(entityID)
	w.hub.Publish("slice:"+key, WatchSignal{
		Kind:     kind,
		Account:  acct,
		Slice:    sl,
		EntityID: entityID,
	})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindSliceEvent,
		Target: key,
		Ref:    encodeSignalRef(kind, entityID),
	})
}

// NotifyRunner wakes local and cross-replica watchers of runners under account
// when daemonID registers, changes status, or updates metadata/cache/labels.
func (w *WatchHub) NotifyRunner(ctx context.Context, account, daemonID, kind string) {
	if w == nil {
		return
	}
	acct := strings.ToLower(strings.TrimSpace(account))
	if acct == "" {
		return
	}
	daemonID = strings.TrimSpace(daemonID)
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "runner.updated"
	}
	w.hub.Publish(watchTopicRunners(acct), WatchSignal{
		Kind:     kind,
		Account:  acct,
		EntityID: daemonID,
	})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindRunnerEvent,
		Target: acct,
		Ref:    encodeSignalRef(kind, daemonID),
	})
}

// NotifyRunLog delivers an incremental log chunk locally and wakes peer
// replicas via a compact clusterbus signal (carrying only runID) so remote
// watchers tail new log chunks from durable storage.
func (w *WatchHub) NotifyRunLog(ctx context.Context, runID string, offset int64, chunk string) {
	if w == nil {
		return
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return
	}
	w.hub.Publish(watchTopicRunLog(runID), WatchSignal{
		Kind:   "run.log",
		RunID:  runID,
		Offset: offset,
		Chunk:  chunk,
	})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindRunLog,
		Target: runID,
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
	case clusterbus.KindSliceEvent:
		if acct, sl, ok := strings.Cut(strings.TrimSpace(sig.Target), "/"); ok {
			acct, sl, key := normalizeSliceKey(acct, sl)
			if key != "" {
				kind, entityID := decodeSignalRef(sig.Ref, "slice.updated")
				w.hub.Publish("slice:"+key, WatchSignal{
					Kind:     kind,
					Account:  acct,
					Slice:    sl,
					EntityID: entityID,
				})
			}
		}
	case clusterbus.KindRunnerEvent:
		if acct := strings.ToLower(strings.TrimSpace(sig.Target)); acct != "" {
			kind, daemonID := decodeSignalRef(sig.Ref, "runner.updated")
			w.hub.Publish(watchTopicRunners(acct), WatchSignal{
				Kind:     kind,
				Account:  acct,
				EntityID: daemonID,
			})
		}
	case clusterbus.KindRunLog, clusterbus.KindCheckLog:
		if runID := strings.TrimSpace(sig.Target); runID != "" {
			w.hub.Publish(watchTopicRunLog(runID), WatchSignal{
				Kind:  "run.log",
				RunID: runID,
			})
		}
	case clusterbus.KindCommitPublished, clusterbus.KindBusReconnected:
		w.hub.PublishAll(WatchSignal{Kind: sig.Kind})
	}
}
