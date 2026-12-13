package notification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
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

// WatchHeartbeatInterval controls how often WatchEvents emits a keepalive
// heartbeat frame so Cloudflare and other edge proxies never close idle
// server streams with HTTP 524 (design/44). Variable for deterministic tests.
var WatchHeartbeatInterval = 20 * time.Second

// WatchDeps supplies the storage and authorization collaborators required by RunWatchSession.
type WatchDeps struct {
	Auth                          storage.AuthStore
	Changesets                    storage.ChangesetStore
	Slices                        storage.SliceStore
	Checks                        storage.CheckStore
	Automations                   storage.AutomationStore
	Notifications                 storage.NotificationStore
	AuthorizeAutomationFolderRead AutomationFolderReadAuthorizer
	AutomationRunProto            func(storage.AutomationRun) *corev1.AutomationRun
	Watch                         *WatchHub
}

// WatchEventSink receives serialized WatchEvent frames produced by a watch session.
type WatchEventSink interface {
	Send(*corev1.WatchEvent) error
}

// WatchSessionOptions configures what targets and stream behaviors RunWatchSession applies.
type WatchSessionOptions struct {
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

func (s *Service) watchDeps() WatchDeps {
	return WatchDeps{
		Auth:                          s.Auth,
		Changesets:                    s.Changesets,
		Slices:                        s.Slices,
		Checks:                        s.Checks,
		Automations:                   s.Automations,
		Notifications:                 s.Notifications,
		AuthorizeAutomationFolderRead: s.AuthorizeAutomationFolderRead,
		AutomationRunProto:            s.AutomationRunProto,
		Watch:                         s.Watch,
	}
}

func (s *Service) WatchEvents(req *corev1.WatchEventsRequest, stream corev1.NotificationService_WatchEventsServer) error {
	ctx := stream.Context()
	subjectID, err := svckit.RequireSubject(ctx)
	if err != nil {
		return err
	}
	if s.Watch == nil {
		return status.Error(codes.FailedPrecondition, "event watch hub is not configured")
	}
	return RunWatchSession(ctx, s.watchDeps(), WatchSessionOptions{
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

func (d WatchDeps) authorizeChangesetRead(ctx context.Context, subjectID, changesetID string) (*corev1.Changeset, error) {
	if d.Changesets == nil || d.Slices == nil {
		return nil, status.Error(codes.Unavailable, "changeset watching is unavailable")
	}
	cs, err := d.Changesets.Get(ctx, changesetID)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if cs.GetAuthoringSlice() == nil {
		return nil, status.Error(codes.FailedPrecondition, "changeset has no authoring slice")
	}
	slice, err := d.Slices.Resolve(ctx, cs.GetAuthoringSlice())
	if errors.Is(err, storage.ErrNotFound) {
		slice, err = d.Slices.ResolveRetired(ctx, cs.GetAuthoringSlice())
	}
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if err := svckit.Authorize(ctx, d.Auth, subjectID, slice, authz.ActionRead); err != nil {
		return nil, err
	}
	return cs, nil
}

func (d WatchDeps) authorizeAutomationRunRead(ctx context.Context, subjectID, runID string) (*storage.AutomationRun, error) {
	if d.Automations == nil {
		return nil, status.Error(codes.Unavailable, "automation watching is unavailable")
	}
	run, err := d.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		return nil, svckit.GRPCError(err)
	}
	if run.ChangesetID != "" {
		if _, err := d.authorizeChangesetRead(ctx, subjectID, run.ChangesetID); err != nil {
			return nil, err
		}
		return run, nil
	}
	if d.AuthorizeAutomationFolderRead != nil {
		if err := d.AuthorizeAutomationFolderRead(ctx, subjectID, run.Account, run.Folder); err != nil {
			return nil, err
		}
		return run, nil
	}
	if err := svckit.AuthorizeAccount(ctx, d.Auth, subjectID, run.Account, authz.ActionRead); err != nil {
		return nil, err
	}
	return run, nil
}

func (d WatchDeps) formatAutomationRun(run storage.AutomationRun) *corev1.AutomationRun {
	if d.AutomationRunProto != nil {
		return d.AutomationRunProto(run)
	}
	return defaultAutomationRunProto(run)
}

func defaultAutomationRunProto(run storage.AutomationRun) *corev1.AutomationRun {
	var spec struct {
		Inputs map[string]string `json:"inputs,omitempty"`
	}
	if len(run.Spec) > 0 {
		_ = json.Unmarshal(run.Spec, &spec)
	}
	return &corev1.AutomationRun{
		Id: run.ID, Account: run.Account, AutomationId: run.AutomationID, Folder: run.Folder, Action: run.Action,
		EventId: run.EventID, EventKind: run.EventKind, TriggeredBy: run.TriggeredBy, TriggeredByKind: run.TriggeredByKind,
		Inputs: spec.Inputs, ChangesetId: run.ChangesetID, PatchsetId: run.PatchsetID,
		CommitId: run.CommitID, TargetRef: run.TargetRef, DefinitionCommitId: run.DefinitionCommitID,
		Status: run.Status, Attempt: int32(run.Attempt), MaxAttempts: int32(run.MaxAttempts), Error: run.Error,
		ResponseStatus: int32(run.ResponseStatus), CreatedAt: svckit.FormatTime(run.CreatedAt), StartedAt: svckit.FormatTime(run.StartedAt),
		FinishedAt: svckit.FormatTime(run.FinishedAt), Deadline: svckit.FormatTime(run.Deadline),
		DetailsUrl: run.DetailsURL,
		TemplateId: run.TemplateID, TemplateCommitId: run.TemplateCommitID,
		ParentRunId: run.ParentRunID, StepIndex: int32(run.StepIndex), StepId: run.StepID,
		Outputs: run.Outputs,
	}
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

// RunWatchSession authorizes watch targets, subscribes to WatchHub topics before
// loading initial state, reconciles changes from durable storage on each wakeup,
// and streams WatchEvent frames to sink until ctx is canceled.
func RunWatchSession(ctx context.Context, deps WatchDeps, opts WatchSessionOptions, sink WatchEventSink) error {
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
	dir := svckit.NewSubjectDirectory(deps.Auth)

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
						Summary:     fmt.Sprintf("changeset %s: %s", ChangesetShortLabel(cs), cs.GetStatus()),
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
									AutomationRun: deps.formatAutomationRun(run),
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
							AutomationRun: deps.formatAutomationRun(item),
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
						Notification: ToProto(ctx, dir, n),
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
		return svckit.GRPCError(err)
	}

	var heartbeatC <-chan time.Time
	if opts.EmitHeartbeats && WatchHeartbeatInterval > 0 {
		ticker := time.NewTicker(WatchHeartbeatInterval)
		defer ticker.Stop()
		heartbeatC = ticker.C
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-wakeCh:
			if err := reconcile(false); err != nil {
				return svckit.GRPCError(err)
			}
		case <-heartbeatC:
			if err := sendEvent(&corev1.WatchEvent{Kind: "heartbeat"}); err != nil {
				return svckit.GRPCError(err)
			}
		}
	}
}
