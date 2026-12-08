package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/pubsub"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// maxWatchTargets bounds the number of explicit changesets + automation runs
	// a single WatchEvents stream or SubscribeEvents request may watch.
	maxWatchTargets = 64

	// watchInboxFetchLimit is how many recent notifications a live inbox watcher
	// inspects per wakeup to detect newly created items.
	watchInboxFetchLimit = 50
)

var (
	// watchHeartbeatInterval controls how often WatchEvents emits a keepalive
	// heartbeat frame so Cloudflare and other edge proxies never close idle
	// server streams with HTTP 524 (design/44). Variable for deterministic tests.
	watchHeartbeatInterval = 20 * time.Second

	// checkLogHeartbeatInterval controls how often CheckService.StreamCheckRun
	// emits a keepalive frame during silent build/test stretches (design/44).
	checkLogHeartbeatInterval = 20 * time.Second
)

type watchSignal struct {
	Kind string
}

// watchHub fans out lightweight wakeup signals locally via pubsub.Hub and
// across replicas via clusterbus. Durable storage remains the source of truth.
type watchHub struct {
	hub *pubsub.Hub[watchSignal]
	bus clusterbus.Bus
}

func newWatchHub(bus clusterbus.Bus) *watchHub {
	return &watchHub{
		hub: pubsub.NewHub[watchSignal](64),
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

func (w *watchHub) Subscribe(topic string) (<-chan watchSignal, func()) {
	if w == nil || w.hub == nil {
		return nil, func() {}
	}
	return w.hub.Subscribe(topic)
}

func (w *watchHub) NotifyChangeset(ctx context.Context, changesetID, kind string) {
	if w == nil {
		return
	}
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return
	}
	w.hub.Publish(watchTopicChangeset(changesetID), watchSignal{Kind: kind})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindChangesetEvent,
		Target: changesetID,
		Ref:    kind,
	})
}

func (w *watchHub) NotifyAutomationRun(ctx context.Context, run storage.AutomationRun) {
	if w == nil {
		return
	}
	runID := strings.TrimSpace(run.ID)
	parentID := strings.TrimSpace(run.ParentRunID)
	csID := strings.TrimSpace(run.ChangesetID)
	if runID != "" {
		w.hub.Publish(watchTopicAutomationRun(runID), watchSignal{Kind: "automation.updated"})
	}
	if parentID != "" && parentID != runID {
		w.hub.Publish(watchTopicAutomationRun(parentID), watchSignal{Kind: "automation.updated"})
	}
	if csID != "" {
		w.hub.Publish(watchTopicChangeset(csID), watchSignal{Kind: "automation.updated"})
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

func (w *watchHub) NotifyNotification(ctx context.Context, recipientSubjectID, notificationID string) {
	if w == nil {
		return
	}
	recipientSubjectID = strings.TrimSpace(recipientSubjectID)
	if recipientSubjectID == "" {
		return
	}
	w.hub.Publish(watchTopicSubject(recipientSubjectID), watchSignal{Kind: "notification.created"})
	publishClusterSignal(ctx, w.bus, clusterbus.Signal{
		Kind:   clusterbus.KindNotification,
		Target: recipientSubjectID,
		Ref:    strings.TrimSpace(notificationID),
	})
}

func (w *watchHub) NotifyAll() {
	if w == nil || w.hub == nil {
		return
	}
	w.hub.PublishAll(watchSignal{Kind: "resync"})
}

func (w *watchHub) HandleClusterSignal(sig clusterbus.Signal) {
	if w == nil || w.hub == nil {
		return
	}
	switch sig.Kind {
	case clusterbus.KindChangesetEvent:
		if sig.Target != "" {
			w.hub.Publish(watchTopicChangeset(sig.Target), watchSignal{Kind: sig.Ref})
		}
	case clusterbus.KindAutomationRun:
		if sig.Target != "" {
			w.hub.Publish(watchTopicAutomationRun(sig.Target), watchSignal{Kind: "automation.updated"})
		}
		if sig.Ref != "" {
			w.hub.Publish(watchTopicChangeset(sig.Ref), watchSignal{Kind: "automation.updated"})
		}
	case clusterbus.KindNotification:
		if sig.Target != "" {
			w.hub.Publish(watchTopicSubject(sig.Target), watchSignal{Kind: "notification.created"})
		}
	case clusterbus.KindCommitPublished, clusterbus.KindBusReconnected:
		w.hub.PublishAll(watchSignal{Kind: sig.Kind})
	}
}

// ---- Thin store wrappers that publish live watch wakeups ----

func wrapWatchChecks(inner storage.CheckStore, hub *watchHub) storage.CheckStore {
	if inner == nil || hub == nil {
		return inner
	}
	return &watchCheckStore{CheckStore: inner, hub: hub}
}

type watchCheckStore struct {
	storage.CheckStore
	hub *watchHub
}

func (s *watchCheckStore) CreateCheckRun(ctx context.Context, in storage.CheckRunInput) (*corev1.CheckRun, error) {
	run, err := s.CheckStore.CreateCheckRun(ctx, in)
	if err == nil && run != nil {
		s.hub.NotifyChangeset(ctx, run.GetChangesetId(), "check.updated")
	}
	return run, err
}

func (s *watchCheckStore) UpdateCheckRunStatus(ctx context.Context, runID, st string, exitCode int32, summary string) (*corev1.CheckRun, error) {
	run, err := s.CheckStore.UpdateCheckRunStatus(ctx, runID, st, exitCode, summary)
	if err == nil && run != nil {
		s.hub.NotifyChangeset(ctx, run.GetChangesetId(), "check.updated")
	}
	return run, err
}

func (s *watchCheckStore) CancelOpenCheckRunsBeforePatchset(ctx context.Context, changesetID, currentPatchsetID string) ([]*corev1.CheckRun, error) {
	runs, err := s.CheckStore.CancelOpenCheckRunsBeforePatchset(ctx, changesetID, currentPatchsetID)
	if err == nil && len(runs) > 0 {
		s.hub.NotifyChangeset(ctx, changesetID, "check.updated")
	}
	return runs, err
}

func wrapWatchAutomations(inner storage.AutomationStore, hub *watchHub) storage.AutomationStore {
	if inner == nil || hub == nil {
		return inner
	}
	return &watchAutomationStore{AutomationStore: inner, hub: hub}
}

type watchAutomationStore struct {
	storage.AutomationStore
	hub *watchHub
}

func (s *watchAutomationStore) CreateAutomationRuns(ctx context.Context, runs []storage.AutomationRun) ([]storage.AutomationRun, error) {
	created, err := s.AutomationStore.CreateAutomationRuns(ctx, runs)
	if err == nil {
		for _, run := range created {
			s.hub.NotifyAutomationRun(ctx, run)
		}
	}
	return created, err
}

func (s *watchAutomationStore) ClaimAutomationRun(ctx context.Context, id string, lease time.Duration) (*storage.AutomationRun, error) {
	run, err := s.AutomationStore.ClaimAutomationRun(ctx, id, lease)
	if err == nil && run != nil {
		s.hub.NotifyAutomationRun(ctx, *run)
	}
	return run, err
}

func (s *watchAutomationStore) UpdateAutomationRun(ctx context.Context, id string, from []string, update storage.AutomationRunUpdate) (*storage.AutomationRun, error) {
	run, err := s.AutomationStore.UpdateAutomationRun(ctx, id, from, update)
	if err == nil && run != nil {
		s.hub.NotifyAutomationRun(ctx, *run)
	}
	return run, err
}

func (s *watchAutomationStore) SetAutomationRunDetailsURL(ctx context.Context, id, url string) error {
	err := s.AutomationStore.SetAutomationRunDetailsURL(ctx, id, url)
	if err == nil {
		if run, gerr := s.AutomationStore.GetAutomationRun(ctx, id); gerr == nil && run != nil {
			s.hub.NotifyAutomationRun(ctx, *run)
		}
	}
	return err
}

func wrapWatchNotifications(inner storage.NotificationStore, hub *watchHub) storage.NotificationStore {
	if inner == nil || hub == nil {
		return inner
	}
	return &watchNotificationStore{NotificationStore: inner, hub: hub}
}

type watchNotificationStore struct {
	storage.NotificationStore
	hub *watchHub
}

func (s *watchNotificationStore) CreateNotification(ctx context.Context, n storage.Notification) (*storage.Notification, bool, error) {
	created, inserted, err := s.NotificationStore.CreateNotification(ctx, n)
	if err == nil && inserted && created != nil {
		s.hub.NotifyNotification(ctx, created.RecipientSubjectID, created.ID)
	}
	return created, inserted, err
}

func wrapWatchChangesets(inner storage.ChangesetStore, hub *watchHub) storage.ChangesetStore {
	if inner == nil || hub == nil {
		return inner
	}
	wrapped := &watchChangesetStore{ChangesetStore: inner, hub: hub}
	if indexes, ok := inner.(storage.DerivedIndexStore); ok {
		if perRef, ok := inner.(storage.PerRefOutboxStore); ok {
			return &watchChangesetStoreWithPerRefIndexes{
				watchChangesetStoreWithIndexes: &watchChangesetStoreWithIndexes{watchChangesetStore: wrapped, DerivedIndexStore: indexes},
				PerRefOutboxStore:              perRef,
			}
		}
		return &watchChangesetStoreWithIndexes{watchChangesetStore: wrapped, DerivedIndexStore: indexes}
	}
	return wrapped
}

type watchChangesetStore struct {
	storage.ChangesetStore
	hub *watchHub
}

type watchChangesetStoreWithIndexes struct {
	*watchChangesetStore
	storage.DerivedIndexStore
}

type watchChangesetStoreWithPerRefIndexes struct {
	*watchChangesetStoreWithIndexes
	storage.PerRefOutboxStore
}

func (s *watchChangesetStore) AddPatchset(ctx context.Context, changesetID, expectedCurrentPatchsetID string, patchset *corev1.Patchset) (*corev1.Patchset, error) {
	added, err := s.ChangesetStore.AddPatchset(ctx, changesetID, expectedCurrentPatchsetID, patchset)
	if err == nil && added != nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return added, err
}

func (s *watchChangesetStore) Approve(ctx context.Context, changesetID, subjectID string) (*corev1.ApproveChangesetResponse, error) {
	res, err := s.ChangesetStore.Approve(ctx, changesetID, subjectID)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) CreateReviewThread(ctx context.Context, in storage.CreateReviewThreadInput) (*corev1.ReviewThread, error) {
	res, err := s.ChangesetStore.CreateReviewThread(ctx, in)
	if err == nil {
		s.hub.NotifyChangeset(ctx, in.ChangesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) ReplyReviewThread(ctx context.Context, in storage.ReplyReviewThreadInput) (*corev1.ReviewComment, error) {
	res, err := s.ChangesetStore.ReplyReviewThread(ctx, in)
	if err == nil {
		s.hub.NotifyChangeset(ctx, in.ChangesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) SetReviewThreadStatus(ctx context.Context, changesetID, threadID, status, actorSubjectID string) (*corev1.ReviewThread, error) {
	res, err := s.ChangesetStore.SetReviewThreadStatus(ctx, changesetID, threadID, status, actorSubjectID)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) SubmitChangesetReview(ctx context.Context, in storage.SubmitReviewInput) (*corev1.ChangesetReview, error) {
	res, err := s.ChangesetStore.SubmitChangesetReview(ctx, in)
	if err == nil {
		s.hub.NotifyChangeset(ctx, in.ChangesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) ReportCheckResult(ctx context.Context, changesetID, subjectID, checkName, st string) (*corev1.ReportCheckResultResponse, error) {
	res, err := s.ChangesetStore.ReportCheckResult(ctx, changesetID, subjectID, checkName, st)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "check.updated")
	}
	return res, err
}

func (s *watchChangesetStore) Submit(ctx context.Context, changesetID, expectedCurrentPatchsetID string) (*corev1.SubmitChangesetResponse, error) {
	res, err := s.ChangesetStore.Submit(ctx, changesetID, expectedCurrentPatchsetID)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) SubmitChangeset(ctx context.Context, in storage.SubmitInput) (*corev1.SubmitChangesetResponse, error) {
	res, err := s.ChangesetStore.SubmitChangeset(ctx, in)
	if err == nil {
		s.hub.NotifyChangeset(ctx, in.ChangesetID, "changeset.updated")
	}
	return res, err
}

func (s *watchChangesetStore) PublishPending(ctx context.Context, limit int) (int, error) {
	published, err := s.ChangesetStore.PublishPending(ctx, limit)
	if published > 0 {
		s.hub.NotifyAll()
	}
	return published, err
}

func (s *watchChangesetStore) PublishPendingForRef(ctx context.Context, targetRef string, limit int) (int, error) {
	published, err := s.ChangesetStore.PublishPendingForRef(ctx, targetRef, limit)
	if published > 0 {
		s.hub.NotifyAll()
	}
	return published, err
}

func (s *watchChangesetStore) Abandon(ctx context.Context, changesetID string) error {
	err := s.ChangesetStore.Abandon(ctx, changesetID)
	if err == nil {
		s.hub.NotifyChangeset(ctx, changesetID, "changeset.updated")
	}
	return err
}

// ---- WatchEvents RPC & shared watchSession ----

type watchDeps struct {
	Auth          storage.AuthStore
	Changesets    storage.ChangesetStore
	Slices        storage.SliceStore
	Checks        storage.CheckStore
	Automations   storage.AutomationStore
	Notifications storage.NotificationStore
	AutomationSvc *AutomationService
	Watch         *watchHub
}

type watchEventSink interface {
	Send(*corev1.WatchEvent) error
}

type watchSessionOptions struct {
	SubjectID            string
	ChangesetIDs         []string
	AutomationRunIDs     []string
	IncludeInbox         bool
	IncludeSnapshot      bool
	IncludeInboxSnapshot bool
	EmitHeartbeats       bool
	// SkipUnauthorized skips targets the subject cannot read instead of failing
	// the entire stream (used by RunnerService.Connect SubscribeEvents so a single
	// unauthorized local request never tears down a runner's Connect stream).
	SkipUnauthorized bool
}

func (s *NotificationService) watchDeps() watchDeps {
	return watchDeps{
		Auth:          s.Auth,
		Changesets:    s.Changesets,
		Slices:        s.Slices,
		Checks:        s.Checks,
		Automations:   s.Automations,
		Notifications: s.Notifications,
		AutomationSvc: s.AutomationSvc,
		Watch:         s.watch,
	}
}

func (s *NotificationService) WatchEvents(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
	ctx := stream.Context()
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return err
	}
	if s.watch == nil {
		return status.Error(codes.FailedPrecondition, "event watch hub is not configured")
	}
	return runWatchSession(ctx, s.watchDeps(), watchSessionOptions{
		SubjectID:            subjectID,
		ChangesetIDs:         req.GetChangesetIds(),
		AutomationRunIDs:     req.GetAutomationRunIds(),
		IncludeInbox:         req.GetIncludeInbox(),
		IncludeSnapshot:      req.GetIncludeSnapshot(),
		IncludeInboxSnapshot: req.GetIncludeSnapshot(),
		EmitHeartbeats:       true,
	}, stream)
}

func dedupeWatchIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (d watchDeps) authorizeChangesetRead(ctx context.Context, subjectID, changesetID string) (*corev1.Changeset, error) {
	if d.Changesets == nil || d.Slices == nil {
		return nil, status.Error(codes.Unavailable, "changeset watching is unavailable")
	}
	cs, err := d.Changesets.Get(ctx, changesetID)
	if err != nil {
		return nil, grpcError(err)
	}
	if cs.GetAuthoringSlice() == nil {
		return nil, status.Error(codes.FailedPrecondition, "changeset has no authoring slice")
	}
	slice, err := resolveAuthoringSlice(ctx, d.Slices, cs.GetAuthoringSlice(), authz.ActionRead)
	if err != nil {
		return nil, grpcError(err)
	}
	if err := authorize(ctx, d.Auth, subjectID, slice, authz.ActionRead); err != nil {
		return nil, err
	}
	return cs, nil
}

func (d watchDeps) authorizeAutomationRunRead(ctx context.Context, subjectID, runID string) (*storage.AutomationRun, error) {
	if d.Automations == nil {
		return nil, status.Error(codes.Unavailable, "automation watching is unavailable")
	}
	run, err := d.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		return nil, grpcError(err)
	}
	if run.ChangesetID != "" {
		if _, err := d.authorizeChangesetRead(ctx, subjectID, run.ChangesetID); err != nil {
			return nil, err
		}
		return run, nil
	}
	if d.AutomationSvc != nil {
		if err := d.AutomationSvc.ensureAutomationFolderRunReadAccess(ctx, subjectID, run.Account, run.Folder); err != nil {
			return nil, err
		}
		return run, nil
	}
	if err := authorizeAccount(ctx, d.Auth, subjectID, run.Account, authz.ActionRead); err != nil {
		return nil, err
	}
	return run, nil
}

type checkFingerprint struct {
	status     string
	attempt    int32
	exitCode   int32
	summary    string
	finishedAt string
}

func fingerprintCheck(run *corev1.CheckRun) checkFingerprint {
	return checkFingerprint{
		status:     run.GetStatus(),
		attempt:    run.GetAttempt(),
		exitCode:   run.GetExitCode(),
		summary:    run.GetSummary(),
		finishedAt: run.GetFinishedAt(),
	}
}

type autoRunFingerprint struct {
	status     string
	attempt    int32
	errText    string
	finishedAt string
	detailsURL string
}

func fingerprintAutoRun(run storage.AutomationRun) autoRunFingerprint {
	finished := ""
	if !run.FinishedAt.IsZero() {
		finished = run.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	return autoRunFingerprint{
		status:     run.Status,
		attempt:    int32(run.Attempt),
		errText:    run.Error,
		finishedAt: finished,
		detailsURL: run.DetailsURL,
	}
}

type changesetFingerprint struct {
	status            string
	currentPatchsetID string
	commitID          string
	approvals         int
}

func fingerprintChangeset(cs *corev1.Changeset) changesetFingerprint {
	return changesetFingerprint{
		status:            cs.GetStatus(),
		currentPatchsetID: cs.GetCurrentPatchsetId(),
		commitID:          cs.GetCommitId(),
		approvals:         len(cs.GetApprovals()),
	}
}

func runWatchSession(ctx context.Context, deps watchDeps, opts watchSessionOptions, sink watchEventSink) error {
	if deps.Watch == nil {
		return status.Error(codes.FailedPrecondition, "event watch hub is not configured")
	}
	rawCS := dedupeWatchIDs(opts.ChangesetIDs)
	rawRuns := dedupeWatchIDs(opts.AutomationRunIDs)
	if len(rawCS) == 0 && len(rawRuns) == 0 && !opts.IncludeInbox {
		return status.Error(codes.InvalidArgument, "specify at least one changeset_id, automation_run_id, or include_inbox")
	}
	if len(rawCS)+len(rawRuns) > maxWatchTargets {
		return status.Errorf(codes.InvalidArgument, "at most %d watch targets per stream", maxWatchTargets)
	}

	// Authorize every target strictly against the caller's own read permissions.
	csIDs := make([]string, 0, len(rawCS))
	for _, id := range rawCS {
		cs, err := deps.authorizeChangesetRead(ctx, opts.SubjectID, id)
		if err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		csIDs = append(csIDs, cs.GetId())
	}
	runIDs := make([]string, 0, len(rawRuns))
	for _, id := range rawRuns {
		run, err := deps.authorizeAutomationRunRead(ctx, opts.SubjectID, id)
		if err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		runIDs = append(runIDs, run.ID)
	}
	if len(csIDs) == 0 && len(runIDs) == 0 && !opts.IncludeInbox {
		if opts.SkipUnauthorized {
			<-ctx.Done()
			return nil
		}
		return status.Error(codes.PermissionDenied, "no authorized watch targets")
	}

	// Subscribe BEFORE loading initial state so no transition is missed.
	wakeCh := make(chan struct{}, 1)
	triggerWake := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}
	var cancels []func()
	var wg sync.WaitGroup
	subCtx, cancelSubs := context.WithCancel(ctx)
	subscribeTopic := func(topic string) {
		ch, unsub := deps.Watch.Subscribe(topic)
		cancels = append(cancels, unsub)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-subCtx.Done():
					return
				case _, ok := <-ch:
					if !ok {
						return
					}
					triggerWake()
				}
			}
		}()
	}
	for _, id := range csIDs {
		subscribeTopic(watchTopicChangeset(id))
	}
	for _, id := range runIDs {
		subscribeTopic(watchTopicAutomationRun(id))
	}
	if opts.IncludeInbox {
		subscribeTopic(watchTopicSubject(opts.SubjectID))
	}
	defer func() {
		cancelSubs()
		for _, unsub := range cancels {
			unsub()
		}
		wg.Wait()
	}()

	seenChecks := map[string]checkFingerprint{}
	seenRuns := map[string]autoRunFingerprint{}
	seenCS := map[string]changesetFingerprint{}
	seenNotifs := map[string]struct{}{}
	dir := newSubjectDirectory(deps.Auth)

	sendEvent := func(ev *corev1.WatchEvent) error {
		if ev.Timestamp == "" {
			ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
		}
		return sink.Send(ev)
	}

	reconcile := func(initial bool) error {
		emit := !initial || opts.IncludeSnapshot

		for _, csID := range csIDs {
			cs, err := deps.authorizeChangesetRead(ctx, opts.SubjectID, csID)
			if err != nil {
				continue
			}
			fp := fingerprintChangeset(cs)
			if prev, ok := seenCS[csID]; !ok || prev != fp {
				seenCS[csID] = fp
				if emit {
					if err := sendEvent(&corev1.WatchEvent{
						Kind:        "changeset.updated",
						ChangesetId: csID,
						Summary:     fmt.Sprintf("changeset %s: %s", changesetShortLabel(cs), cs.GetStatus()),
						Changeset:   cs,
					}); err != nil {
						return err
					}
				}
			}
			if deps.Checks != nil {
				if runs, cerr := deps.Checks.ListCheckRuns(ctx, csID, cs.GetCurrentPatchsetId()); cerr == nil {
					for _, run := range runs {
						if run == nil {
							continue
						}
						cfp := fingerprintCheck(run)
						if prev, ok := seenChecks[run.GetId()]; !ok || prev != cfp {
							seenChecks[run.GetId()] = cfp
							if emit {
								if err := sendEvent(&corev1.WatchEvent{
									Kind:        "check.updated",
									ChangesetId: csID,
									RunId:       run.GetId(),
									Summary:     fmt.Sprintf("check %s: %s", run.GetCheckName(), run.GetStatus()),
									CheckRun:    run,
								}); err != nil {
									return err
								}
							}
						}
					}
				}
			}
			if deps.Automations != nil {
				if aruns, aerr := deps.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
					ChangesetID: csID,
					Limit:       100,
				}); aerr == nil {
					for _, run := range aruns {
						afp := fingerprintAutoRun(run)
						if prev, ok := seenRuns[run.ID]; !ok || prev != afp {
							seenRuns[run.ID] = afp
							if emit {
								if err := sendEvent(&corev1.WatchEvent{
									Kind:          "automation.updated",
									ChangesetId:   csID,
									RunId:         run.ID,
									Summary:       fmt.Sprintf("automation %s: %s", run.AutomationID, run.Status),
									AutomationRun: automationRunProto(run),
								}); err != nil {
									return err
								}
							}
						}
					}
				}
			}
		}

		for _, runID := range runIDs {
			run, err := deps.authorizeAutomationRunRead(ctx, opts.SubjectID, runID)
			if err != nil {
				continue
			}
			batch := []storage.AutomationRun{*run}
			if run.Action == "steps" && deps.Automations != nil {
				if children, cerr := deps.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
					ParentRunID: run.ID,
					Limit:       200,
				}); cerr == nil {
					batch = append(batch, children...)
				}
			}
			for _, item := range batch {
				afp := fingerprintAutoRun(item)
				if prev, ok := seenRuns[item.ID]; !ok || prev != afp {
					seenRuns[item.ID] = afp
					if emit {
						if err := sendEvent(&corev1.WatchEvent{
							Kind:          "automation.updated",
							ChangesetId:   item.ChangesetID,
							RunId:         item.ID,
							Summary:       fmt.Sprintf("automation %s: %s", item.AutomationID, item.Status),
							AutomationRun: automationRunProto(item),
						}); err != nil {
							return err
						}
					}
				}
			}
		}

		if opts.IncludeInbox && deps.Notifications != nil {
			items, _, nerr := deps.Notifications.ListNotifications(ctx, opts.SubjectID, false, watchInboxFetchLimit)
			if nerr == nil {
				// ListNotifications returns newest first; emit oldest-first so order is natural.
				for i := len(items) - 1; i >= 0; i-- {
					n := items[i]
					if _, seen := seenNotifs[n.ID]; seen {
						continue
					}
					seenNotifs[n.ID] = struct{}{}
					// On initial snapshot, only emit unread notifications if IncludeInboxSnapshot is enabled;
					// after start emit all newly created notifications.
					if initial && (!opts.IncludeInboxSnapshot || n.ReadAt != nil) {
						continue
					}
					if err := sendEvent(&corev1.WatchEvent{
						Kind:         "notification.created",
						ChangesetId:  n.ChangesetID,
						Summary:      n.Title,
						Notification: notificationProto(ctx, dir, n),
					}); err != nil {
						return err
					}
				}
			}
		}

		if initial && opts.IncludeSnapshot {
			if err := sendEvent(&corev1.WatchEvent{
				Kind:    "snapshot",
				Summary: "initial snapshot complete",
			}); err != nil {
				return err
			}
		}
		return nil
	}

	if err := reconcile(true); err != nil {
		return grpcError(err)
	}

	var heartbeatC <-chan time.Time
	if opts.EmitHeartbeats && watchHeartbeatInterval > 0 {
		ticker := time.NewTicker(watchHeartbeatInterval)
		defer ticker.Stop()
		heartbeatC = ticker.C
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-wakeCh:
			if err := reconcile(false); err != nil {
				return grpcError(err)
			}
		case <-heartbeatC:
			if err := sendEvent(&corev1.WatchEvent{Kind: "heartbeat"}); err != nil {
				return grpcError(err)
			}
		}
	}
}
