package notification

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// maxWatchTargets bounds the number of explicit changesets + automation runs
	// a single WatchEvents stream or SubscribeEvents request may watch.
	maxWatchTargets = 64

	// maxWatchSlices bounds the number of slice_refs a single stream may watch.
	maxWatchSlices = 16

	// maxWatchAccountRunners bounds the number of account_runners slugs a single stream may watch.
	maxWatchAccountRunners = 8

	// maxWatchLogRuns bounds the number of log_run_ids a single stream may tail concurrently.
	maxWatchLogRuns = 8

	// watchInboxFetchLimit is how many recent notifications a live inbox watcher
	// inspects per wakeup to detect newly created items.
	watchInboxFetchLimit = 50

	// watchLogBatchLimit bounds how many log chunks are loaded per durable tail pass.
	watchLogBatchLimit = 1000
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
	Agents                        storage.AgentStore
	AuthorizeAutomationFolderRead AutomationFolderReadAuthorizer
	ListAccountRunners            AccountRunnersProvider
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
	SliceRefs            []*corev1.SliceRef
	AccountRunners       []string
	LogRunIDs            []string
	SinceCursor          string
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
		Agents:                        s.Agents,
		AuthorizeAutomationFolderRead: s.AuthorizeAutomationFolderRead,
		ListAccountRunners:            s.ListAccountRunners,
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
		SliceRefs:            req.GetSliceRefs(),
		AccountRunners:       req.GetAccountRunners(),
		LogRunIDs:            req.GetLogRunIds(),
		SinceCursor:          req.GetSinceCursor(),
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

func dedupeWatchSliceRefs(refs []*corev1.SliceRef) ([]*corev1.SliceRef, error) {
	seen := make(map[string]struct{}, len(refs))
	out := make([]*corev1.SliceRef, 0, len(refs))
	for _, raw := range refs {
		norm, err := storage.NormalizeSliceRef(raw)
		if err != nil {
			return nil, svckit.GRPCError(err)
		}
		key := norm.Account + "/" + norm.Slice
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
}

func dedupeWatchAccounts(rawAccounts []string) ([]string, error) {
	seen := make(map[string]struct{}, len(rawAccounts))
	out := make([]string, 0, len(rawAccounts))
	for _, raw := range rawAccounts {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		norm, err := storage.NormalizeSlug(raw, "account")
		if err != nil {
			return nil, svckit.GRPCError(err)
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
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

func (d WatchDeps) authorizeSliceRead(ctx context.Context, subjectID string, ref *corev1.SliceRef) (*corev1.Slice, error) {
	if d.Slices == nil {
		return nil, status.Error(codes.Unavailable, "slice watching is unavailable")
	}
	return svckit.ResolveAuthorizedSlice(ctx, d.Auth, d.Slices, subjectID, ref, authz.ActionRead)
}

func (d WatchDeps) authorizeAccountRead(ctx context.Context, subjectID, account string) error {
	return svckit.AuthorizeAccount(ctx, d.Auth, subjectID, account, authz.ActionRead)
}

func (d WatchDeps) authorizeLogRunRead(ctx context.Context, subjectID, runID string) (watchedLogRun, error) {
	if d.Automations != nil {
		run, err := d.authorizeAutomationRunRead(ctx, subjectID, runID)
		if err == nil {
			return watchedLogRun{
				runID:        run.ID,
				isAutomation: true,
				account:      run.Account,
				changesetID:  run.ChangesetID,
				patchsetID:   run.PatchsetID,
			}, nil
		}
		if status.Code(err) != codes.NotFound {
			return watchedLogRun{}, err
		}
	}
	if d.Checks != nil {
		cr, err := d.Checks.GetCheckRun(ctx, runID)
		if err != nil {
			return watchedLogRun{}, svckit.GRPCError(err)
		}
		if _, err := d.authorizeChangesetRead(ctx, subjectID, cr.GetChangesetId()); err != nil {
			return watchedLogRun{}, err
		}
		return watchedLogRun{
			runID:           cr.GetId(),
			isCheck:         true,
			changesetID:     cr.GetChangesetId(),
			linkedAutoRunID: cr.GetAutomationRunId(),
		}, nil
	}
	if d.Automations != nil {
		return watchedLogRun{}, status.Error(codes.NotFound, "run not found")
	}
	return watchedLogRun{}, status.Error(codes.Unavailable, "run log watching is unavailable")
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

func isBroadcastResyncKind(kind string) bool {
	return kind == "resync" || kind == clusterbus.KindCommitPublished || kind == clusterbus.KindBusReconnected
}

// RunWatchSession authorizes watch targets, subscribes to WatchHub topics before
// loading initial state, reconciles changes from durable storage on each wakeup,
// and streams WatchEvent frames to sink until ctx is canceled.
func RunWatchSession(ctx context.Context, deps WatchDeps, opts WatchSessionOptions, sink WatchEventSink) error {
	if deps.Watch == nil {
		return status.Error(codes.FailedPrecondition, "event watch hub is not configured")
	}
	sinceTime, err := parseWatchCursor(opts.SinceCursor)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid since_cursor: %v", err)
	}

	rawCS := dedupeWatchIDs(opts.ChangesetIDs)
	rawRuns := dedupeWatchIDs(opts.AutomationRunIDs)
	rawLogRuns := dedupeWatchIDs(opts.LogRunIDs)
	rawSlices, err := dedupeWatchSliceRefs(opts.SliceRefs)
	if err != nil {
		return err
	}
	rawAccounts, err := dedupeWatchAccounts(opts.AccountRunners)
	if err != nil {
		return err
	}

	if len(rawCS) == 0 && len(rawRuns) == 0 && !opts.IncludeInbox &&
		len(rawSlices) == 0 && len(rawAccounts) == 0 && len(rawLogRuns) == 0 {
		return status.Error(codes.InvalidArgument, "specify at least one changeset_id, automation_run_id, slice_ref, account_runners, log_run_id, or include_inbox")
	}
	if len(rawCS)+len(rawRuns) > maxWatchTargets {
		return status.Errorf(codes.InvalidArgument, "at most %d watch targets per stream", maxWatchTargets)
	}
	if len(rawSlices) > maxWatchSlices {
		return status.Errorf(codes.InvalidArgument, "at most %d slice_refs per stream", maxWatchSlices)
	}
	if len(rawAccounts) > maxWatchAccountRunners {
		return status.Errorf(codes.InvalidArgument, "at most %d account_runners per stream", maxWatchAccountRunners)
	}
	if len(rawLogRuns) > maxWatchLogRuns {
		return status.Errorf(codes.InvalidArgument, "at most %d log_run_ids per stream", maxWatchLogRuns)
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
	sliceRefs := make([]*corev1.SliceRef, 0, len(rawSlices))
	for _, ref := range rawSlices {
		slice, err := deps.authorizeSliceRead(ctx, opts.SubjectID, ref)
		if err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		sliceRefs = append(sliceRefs, slice.GetRef())
	}
	accounts := make([]string, 0, len(rawAccounts))
	for _, acct := range rawAccounts {
		if err := deps.authorizeAccountRead(ctx, opts.SubjectID, acct); err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		accounts = append(accounts, acct)
	}
	logRuns := make([]watchedLogRun, 0, len(rawLogRuns))
	logByID := make(map[string]watchedLogRun, len(rawLogRuns))
	for _, id := range rawLogRuns {
		meta, err := deps.authorizeLogRunRead(ctx, opts.SubjectID, id)
		if err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		logRuns = append(logRuns, meta)
		logByID[meta.runID] = meta
	}

	if len(csIDs) == 0 && len(runIDs) == 0 && !opts.IncludeInbox &&
		len(sliceRefs) == 0 && len(accounts) == 0 && len(logRuns) == 0 {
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
	sliceSigCh := make(chan WatchSignal, 128)
	runnerSigCh := make(chan WatchSignal, 64)
	logSigCh := make(chan WatchSignal, 256)
	reviewSigCh := make(chan string, 64)

	var cancels []func()
	var wg sync.WaitGroup
	subCtx, cancelSubs := context.WithCancel(ctx)

	subscribeChangeset := func(csID string) {
		ch, unsub := deps.Watch.Subscribe(watchTopicChangeset(csID))
		cancels = append(cancels, unsub)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-subCtx.Done():
					return
				case sig, ok := <-ch:
					if !ok {
						return
					}
					if sig.Kind == "review.updated" {
						select {
						case reviewSigCh <- csID:
						case <-subCtx.Done():
							return
						default:
						}
					}
					triggerWake()
				}
			}
		}()
	}

	subscribeWake := func(topic string) {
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

	subscribeDirect := func(topic string, dest chan<- WatchSignal) {
		ch, unsub := deps.Watch.Subscribe(topic)
		cancels = append(cancels, unsub)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-subCtx.Done():
					return
				case sig, ok := <-ch:
					if !ok {
						return
					}
					if isBroadcastResyncKind(sig.Kind) {
						triggerWake()
						continue
					}
					select {
					case dest <- sig:
					case <-subCtx.Done():
						return
					default:
						// Backpressure fallback: trigger full reconcile on overflow.
						triggerWake()
					}
				}
			}
		}()
	}

	for _, id := range csIDs {
		subscribeChangeset(id)
	}
	for _, id := range runIDs {
		subscribeWake(watchTopicAutomationRun(id))
	}
	if opts.IncludeInbox {
		subscribeWake(watchTopicSubject(opts.SubjectID))
	}
	for _, ref := range sliceRefs {
		subscribeDirect(watchTopicSlice(ref.GetAccount(), ref.GetSlice()), sliceSigCh)
	}
	for _, acct := range accounts {
		subscribeDirect(watchTopicRunners(acct), runnerSigCh)
	}
	for _, lr := range logRuns {
		subscribeDirect(watchTopicRunLog(lr.runID), logSigCh)
	}
	defer func() {
		cancelSubs()
		for _, unsub := range cancels {
			unsub()
		}
		wg.Wait()
	}()

	var lastCursor time.Time
	nextCursor := func(now time.Time) string {
		if !now.After(lastCursor) {
			now = lastCursor.Add(time.Nanosecond)
		}
		lastCursor = now
		return now.UTC().Format(time.RFC3339Nano)
	}
	sendEvent := func(ev *corev1.WatchEvent) error {
		now := time.Now().UTC()
		if ev.Timestamp == "" {
			ev.Timestamp = now.Format(time.RFC3339Nano)
		}
		if ev.Kind != "heartbeat" && ev.Cursor == "" {
			ev.Cursor = nextCursor(now)
		}
		return sink.Send(ev)
	}

	state := &watchSessionState{
		deps:        deps,
		opts:        opts,
		sinceTime:   sinceTime,
		csIDs:       csIDs,
		runIDs:      runIDs,
		sliceRefs:   sliceRefs,
		accounts:    accounts,
		logRuns:     logRuns,
		logByID:     logByID,
		dir:         svckit.NewSubjectDirectory(deps.Auth),
		sendEvent:   sendEvent,
		seenChecks:  map[string]checkFingerprint{},
		seenRuns:    map[string]autoRunFingerprint{},
		seenCS:      map[string]changesetFingerprint{},
		seenNotifs:  map[string]struct{}{},
		seenRunners: map[string]string{},
		logOffsets:  map[string]int64{},
	}

	if err := state.reconcile(ctx, true); err != nil {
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
			if err := state.reconcile(ctx, false); err != nil {
				return svckit.GRPCError(err)
			}
		case csID := <-reviewSigCh:
			if err := state.handleChangesetReviewSignal(ctx, csID); err != nil {
				return svckit.GRPCError(err)
			}
		case sig := <-sliceSigCh:
			if err := state.handleSliceSignal(ctx, sig); err != nil {
				return svckit.GRPCError(err)
			}
		case sig := <-runnerSigCh:
			if err := state.reconcileAccountRunners(ctx, sig.Account, sig.EntityID, sig.Kind, false); err != nil {
				return svckit.GRPCError(err)
			}
		case sig := <-logSigCh:
			if err := state.handleLogSignal(ctx, sig); err != nil {
				return svckit.GRPCError(err)
			}
		case <-heartbeatC:
			if err := sendEvent(&corev1.WatchEvent{Kind: "heartbeat"}); err != nil {
				return svckit.GRPCError(err)
			}
		}
	}
}
