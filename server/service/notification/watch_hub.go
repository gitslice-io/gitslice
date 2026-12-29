package notification

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/eventbus"
	"gitslice.io/gitslice/server/internal/pubsub"
	"gitslice.io/gitslice/server/storage"
)

// WatchSignal is a lightweight wakeup payload emitted by WatchHub subscribers.
type WatchSignal struct {
	Kind           string
	Account        string
	Slice          string
	EntityID       string
	RunID          string
	Seq            int64
	LogSeq         int64
	ExecutionEpoch int32
	Stream         string
	Chunk          string
	Force          bool
}

// RunLogSignal describes an incremental live log chunk for one WorkflowRun.
type RunLogSignal struct {
	Seq            int64
	ExecutionEpoch int32
	Stream         string // "stdout" or "stderr"
	Chunk          string
}

// WatchHub fans out lightweight wakeup signals locally via pubsub.Hub,
// records durable monotonic domain_events when configured, and bridges across
// replicas via clusterbus. Durable storage remains the source of truth.
type WatchHub struct {
	hub *pubsub.Hub[WatchSignal]
	bus clusterbus.Bus

	eventsMu sync.RWMutex
	events   *eventbus.Bus
}

// NewWatchHub returns a WatchHub optionally bridged to peer replicas through bus.
func NewWatchHub(bus clusterbus.Bus) *WatchHub {
	return &WatchHub{
		hub: pubsub.NewHub[WatchSignal](64),
		bus: bus,
	}
}

// NewWatchHubWithEvents returns a WatchHub backed by durable domain events and
// optionally bridged across replicas via bus.
func NewWatchHubWithEvents(bus clusterbus.Bus, domainEvents storage.DomainEventStore) *WatchHub {
	w := NewWatchHub(bus)
	w.SetDomainEvents(domainEvents)
	return w
}

// SetDomainEvents configures durable domain_events persistence for monotonic watch cursors.
func (w *WatchHub) SetDomainEvents(store storage.DomainEventStore) {
	if w == nil {
		return
	}
	w.eventsMu.Lock()
	if store == nil {
		w.events = nil
	} else {
		w.events = eventbus.New(store)
	}
	w.eventsMu.Unlock()
}

// EventBus returns the configured durable eventbus.Bus (may be nil).
func (w *WatchHub) EventBus() *eventbus.Bus {
	if w == nil {
		return nil
	}
	w.eventsMu.RLock()
	eb := w.events
	w.eventsMu.RUnlock()
	return eb
}

// DomainEvents returns the configured durable DomainEventStore (may be nil).
func (w *WatchHub) DomainEvents() storage.DomainEventStore {
	if eb := w.EventBus(); eb != nil {
		return eb.Store()
	}
	return nil
}

func (w *WatchHub) recordDomainEvent(ctx context.Context, ev eventbus.DomainEvent) int64 {
	eb := w.EventBus()
	if eb == nil {
		return 0
	}
	seq, err := eb.Record(ctx, ev)
	if err != nil {
		slog.Warn("domain event record failed", "kind", ev.Kind, "entity_id", ev.EntityID, "error", err)
		return 0
	}
	return seq
}

func watchTopicChangeset(changesetID string) string {
	return "cs:" + strings.TrimSpace(changesetID)
}

func watchTopicWorkflowRun(runID string) string {
	return "wrun:" + strings.TrimSpace(runID)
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

func watchTopicAccountWorkflows(account string) string {
	return "acctwf:" + strings.ToLower(strings.TrimSpace(account))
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

func decodeNotificationSignalRef(ref string) (kind, entityID string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "notification.created", ""
	}
	if k, id, ok := strings.Cut(ref, "|"); ok {
		k = strings.TrimSpace(k)
		if k == "" {
			k = "notification.created"
		}
		return k, strings.TrimSpace(id)
	}
	if ref == "notification.updated" || ref == "notification.created" {
		return ref, ""
	}
	return "notification.created", ref
}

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

// Subscribe registers a local channel for wakeups on topic.
func (w *WatchHub) Subscribe(topic string) (<-chan WatchSignal, func()) {
	if w == nil || w.hub == nil {
		return nil, func() {}
	}
	return w.hub.Subscribe(topic)
}

// NotifyChangeset wakes local and cross-replica watchers of changesetID.
func (w *WatchHub) NotifyChangeset(ctx context.Context, changesetID, kind string) {
	w.notifyChangeset(ctx, changesetID, kind, false)
}

// NotifyChangesetForced wakes local and cross-replica watchers of changesetID
// and forces watch sessions to emit changeset.updated even if the changeset row
// fingerprint did not change (for example, land queue state transitions).
func (w *WatchHub) NotifyChangesetForced(ctx context.Context, changesetID, kind string) {
	w.notifyChangeset(ctx, changesetID, kind, true)
}

func (w *WatchHub) notifyChangeset(ctx context.Context, changesetID, kind string, force bool) {
	if w == nil {
		return
	}
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return
	}
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "changeset.updated"
	}
	seq := w.recordDomainEvent(ctx, eventbus.DomainEvent{
		Kind:        kind,
		ChangesetID: changesetID,
		EntityID:    changesetID,
	})
	w.hub.Publish(watchTopicChangeset(changesetID), WatchSignal{
		Kind:     kind,
		EntityID: changesetID,
		Seq:      seq,
		Force:    force,
	})
	clusterKind := clusterbus.KindChangesetEvent
	ref := kind
	if kind == "check.updated" {
		clusterKind = clusterbus.KindCheckUpdated
	} else if force {
		ref = encodeSignalRef(kind, "force")
	}
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterKind,
		Target: changesetID,
		Ref:    ref,
	})
}

// NotifyWorkflowRun wakes local and cross-replica watchers of run, its parent
// step run (if any), its associated changeset (if any), and account_workflows watchers.
func (w *WatchHub) NotifyWorkflowRun(ctx context.Context, run storage.WorkflowRunRecord) {
	if w == nil {
		return
	}
	runID := strings.TrimSpace(run.ID)
	parentID := strings.TrimSpace(run.ParentRunID)
	csID := strings.TrimSpace(run.ChangesetID)
	var seq int64
	if runID != "" || csID != "" {
		seq = w.recordDomainEvent(ctx, eventbus.DomainEvent{
			Kind:        "run.updated",
			Account:     run.AccountID,
			ChangesetID: csID,
			RunID:       runID,
			EntityID:    runID,
		})
	}
	sig := WatchSignal{
		Kind:     "run.updated",
		Account:  run.AccountID,
		RunID:    runID,
		EntityID: runID,
		Seq:      seq,
	}
	if runID != "" {
		w.hub.Publish(watchTopicWorkflowRun(runID), sig)
	}
	if parentID != "" && parentID != runID {
		w.hub.Publish(watchTopicWorkflowRun(parentID), sig)
	}
	if csID != "" {
		w.hub.Publish(watchTopicChangeset(csID), sig)
	}
	if runID != "" {
		publishClusterSignal(ctx, w.bus, clusterbus.Signal{
			Kind:   clusterbus.KindWorkflowRunUpdated,
			Target: runID,
			Ref:    csID,
		})
	}
	if parentID != "" && parentID != runID {
		publishClusterSignal(ctx, w.bus, clusterbus.Signal{
			Kind:   clusterbus.KindWorkflowRunUpdated,
			Target: parentID,
			Ref:    csID,
		})
	}
	if acct := strings.ToLower(strings.TrimSpace(run.AccountID)); acct != "" && runID != "" && parentID == "" {
		w.hub.Publish(watchTopicAccountWorkflows(acct), WatchSignal{
			Kind:     "account.workflows.updated",
			Account:  acct,
			RunID:    runID,
			EntityID: runID,
			Seq:      seq,
		})
		publishClusterSignal(ctx, w.bus, clusterbus.Signal{
			Kind:   clusterbus.KindAccountWorkflowEvent,
			Target: acct,
			Ref:    encodeSignalRef("account.workflows.updated", runID),
		})
	}
}

// NotifyNotification wakes local and cross-replica inbox watchers for recipientSubjectID.
func (w *WatchHub) NotifyNotification(ctx context.Context, recipientSubjectID, notificationID string) {
	w.NotifyNotificationKind(ctx, recipientSubjectID, notificationID, "notification.created")
}

// NotifyNotificationKind wakes local and cross-replica inbox watchers for recipientSubjectID.
func (w *WatchHub) NotifyNotificationKind(ctx context.Context, recipientSubjectID, notificationID, kind string) {
	if w == nil {
		return
	}
	recipientSubjectID = strings.TrimSpace(recipientSubjectID)
	if recipientSubjectID == "" {
		return
	}
	notificationID = strings.TrimSpace(notificationID)
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "notification.created"
	}
	seq := w.recordDomainEvent(ctx, eventbus.DomainEvent{
		Kind:               kind,
		EntityID:           notificationID,
		RecipientSubjectID: recipientSubjectID,
	})
	w.hub.Publish(watchTopicSubject(recipientSubjectID), WatchSignal{
		Kind:     kind,
		EntityID: notificationID,
		Seq:      seq,
	})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindNotification,
		Target: recipientSubjectID,
		Ref:    encodeSignalRef(kind, notificationID),
	})
}

// NotifySlice wakes local and cross-replica watchers of slice <account>/<slice>.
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
	dev := eventbus.DomainEvent{
		Kind:     kind,
		Account:  acct,
		SliceKey: key,
		EntityID: entityID,
	}
	switch kind {
	case "changeset.updated", "review.updated":
		dev.ChangesetID = entityID
	case "run.updated":
		dev.RunID = entityID
	}
	seq := w.recordDomainEvent(ctx, dev)
	w.hub.Publish("slice:"+key, WatchSignal{
		Kind:     kind,
		Account:  acct,
		Slice:    sl,
		EntityID: entityID,
		Seq:      seq,
	})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindSliceEvent,
		Target: key,
		Ref:    encodeSignalRef(kind, entityID),
	})
}

// NotifyRunner wakes local and cross-replica watchers of runners under account.
func (w *WatchHub) NotifyRunner(ctx context.Context, account, runnerID, kind string) {
	if w == nil {
		return
	}
	acct := strings.ToLower(strings.TrimSpace(account))
	if acct == "" {
		return
	}
	runnerID = strings.TrimSpace(runnerID)
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "runner.updated"
	}
	seq := w.recordDomainEvent(ctx, eventbus.DomainEvent{
		Kind:     kind,
		Account:  acct,
		EntityID: runnerID,
	})
	w.hub.Publish(watchTopicRunners(acct), WatchSignal{
		Kind:     kind,
		Account:  acct,
		EntityID: runnerID,
		Seq:      seq,
	})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindRunnerEvent,
		Target: acct,
		Ref:    encodeSignalRef(kind, runnerID),
	})
}

// NotifyRunLog delivers an incremental log chunk locally and wakes peer replicas.
func (w *WatchHub) NotifyRunLog(ctx context.Context, runID string, sig RunLogSignal) {
	if w == nil {
		return
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return
	}
	w.hub.Publish(watchTopicRunLog(runID), WatchSignal{
		Kind:           "run.log",
		RunID:          runID,
		LogSeq:         sig.Seq,
		ExecutionEpoch: sig.ExecutionEpoch,
		Stream:         normalizeLogStream(sig.Stream),
		Chunk:          sig.Chunk,
	})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindWorkflowRunLog,
		Target: runID,
	})
}

func normalizeLogStream(stream string) string {
	if strings.EqualFold(strings.TrimSpace(stream), "stderr") {
		return "stderr"
	}
	return "stdout"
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
	case clusterbus.KindChangesetEvent, clusterbus.KindCheckUpdated:
		if sig.Target != "" {
			defaultKind := "changeset.updated"
			if sig.Kind == clusterbus.KindCheckUpdated {
				defaultKind = "check.updated"
			}
			kind, flag := decodeSignalRef(sig.Ref, defaultKind)
			w.hub.Publish(watchTopicChangeset(sig.Target), WatchSignal{
				Kind:     kind,
				EntityID: sig.Target,
				Force:    flag == "force",
			})
		}
	case clusterbus.KindWorkflowRunUpdated:
		if sig.Target != "" {
			w.hub.Publish(watchTopicWorkflowRun(sig.Target), WatchSignal{Kind: "run.updated", RunID: sig.Target, EntityID: sig.Target})
		}
		if sig.Ref != "" {
			w.hub.Publish(watchTopicChangeset(sig.Ref), WatchSignal{Kind: "run.updated", RunID: sig.Target, EntityID: sig.Target})
		}
	case clusterbus.KindNotification:
		if sig.Target != "" {
			kind, entityID := decodeNotificationSignalRef(sig.Ref)
			w.hub.Publish(watchTopicSubject(sig.Target), WatchSignal{Kind: kind, EntityID: entityID})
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
			kind, runnerID := decodeSignalRef(sig.Ref, "runner.updated")
			w.hub.Publish(watchTopicRunners(acct), WatchSignal{
				Kind:     kind,
				Account:  acct,
				EntityID: runnerID,
			})
		}
	case clusterbus.KindAccountWorkflowEvent:
		if acct := strings.ToLower(strings.TrimSpace(sig.Target)); acct != "" {
			kind, runID := decodeSignalRef(sig.Ref, "account.workflows.updated")
			w.hub.Publish(watchTopicAccountWorkflows(acct), WatchSignal{
				Kind:     kind,
				Account:  acct,
				RunID:    runID,
				EntityID: runID,
			})
		}
	case clusterbus.KindWorkflowRunLog:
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
