package notification

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/eventbus"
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

	// maxWatchAccountAutomations bounds the number of account_automations slugs a single stream may watch.
	maxWatchAccountAutomations = 8

	// maxWatchLogRuns bounds the number of log_run_ids a single stream may tail concurrently.
	maxWatchLogRuns = 8

	// watchInboxFetchLimit is how many recent notifications a live inbox watcher
	// inspects per wakeup to detect newly created or updated items.
	watchInboxFetchLimit = 50

	// watchLogBatchLimit bounds how many log chunks are loaded per durable tail pass.
	watchLogBatchLimit = 1000
)

// WatchHeartbeatInterval controls how often WatchEvents emits a keepalive
// heartbeat frame so Cloudflare and other edge proxies never close idle
// server streams with HTTP 524 (design/44). Variable for deterministic tests.
var WatchHeartbeatInterval = 20 * time.Second

// WatchReconcileInterval controls how often RunWatchSession runs a periodic
// safety-net reconcile from durable storage (even when EmitHeartbeats is false,
// such as RunnerService.Connect SubscribeEvents). Variable for deterministic tests.
var WatchReconcileInterval = 30 * time.Second

// WatchAuthRevalidateInterval bounds how long a live log signal fast-path
// trusts its cached authorization check before re-running RunAuthorizer
// (reconcile ticks and durable log catch-up always re-check unconditionally).
// Variable for deterministic tests.
var WatchAuthRevalidateInterval = 5 * time.Second

// WatchDeps supplies the storage and authorization collaborators required by RunWatchSession.
type WatchDeps struct {
	Auth                          storage.AuthStore
	Changesets                    storage.ChangesetStore
	Slices                        storage.SliceStore
	Checks                        storage.CheckStore
	Automations                   storage.AutomationStore
	Notifications                 storage.NotificationStore
	Agents                        storage.AgentStore
	DomainEvents                  storage.DomainEventStore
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
	AccountAutomations   []string
	LogRunIDs            []string
	LogAfterSeq          map[string]int64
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
	domainEvents := s.DomainEvents
	if domainEvents == nil && s.Watch != nil {
		domainEvents = s.Watch.DomainEvents()
	}
	return WatchDeps{
		Auth:                          s.Auth,
		Changesets:                    s.Changesets,
		Slices:                        s.Slices,
		Checks:                        s.Checks,
		Automations:                   s.Automations,
		Notifications:                 s.Notifications,
		Agents:                        s.Agents,
		DomainEvents:                  domainEvents,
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
		AccountAutomations:   req.GetAccountAutomations(),
		LogRunIDs:            req.GetLogRunIds(),
		LogAfterSeq:          req.GetLogAfterSeq(),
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

func (d WatchDeps) runAuthorizer() svckit.RunAuthorizer {
	return svckit.RunAuthorizer{
		Auth:        d.Auth,
		Changesets:  d.Changesets,
		Slices:      d.Slices,
		Automations: d.Automations,
	}
}

func (d WatchDeps) authorizeAutomationRunAccess(ctx context.Context, subjectID string, run storage.AutomationRun) (svckit.RunAccess, error) {
	if run.ChangesetID == "" && d.AuthorizeAutomationFolderRead != nil {
		if err := d.AuthorizeAutomationFolderRead(ctx, subjectID, run.Account, run.Folder); err != nil {
			return svckit.RunAccess{}, err
		}
		return svckit.RunAccess{
			ViewSummary:   true,
			ViewDetails:   true,
			ReadLogs:      true,
			ReadArtifacts: true,
		}, nil
	}
	return d.runAuthorizer().AuthorizeAutomationRun(ctx, subjectID, run)
}

func (d WatchDeps) authorizeAutomationRunRead(ctx context.Context, subjectID, runID string) (*storage.AutomationRun, svckit.RunAccess, error) {
	if d.Automations == nil {
		return nil, svckit.RunAccess{}, status.Error(codes.Unavailable, "automation watching is unavailable")
	}
	run, err := d.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		return nil, svckit.RunAccess{}, svckit.GRPCError(err)
	}
	access, err := d.authorizeAutomationRunAccess(ctx, subjectID, *run)
	if err != nil {
		return nil, svckit.RunAccess{}, err
	}
	if !access.ViewSummary {
		return nil, svckit.RunAccess{}, status.Error(codes.PermissionDenied, "access denied to automation run")
	}
	return run, access, nil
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

func (d WatchDeps) authorizeAccountAutomationsRead(ctx context.Context, subjectID, account string) error {
	accountErr := svckit.AuthorizeAccount(ctx, d.Auth, subjectID, account, authz.ActionRead)
	if accountErr == nil {
		return nil
	}
	if strings.TrimSpace(subjectID) == "" || d.Slices == nil {
		return accountErr
	}
	// When authenticating with a slice-scoped API key, fail closed against ONLY
	// the token's granted slices rather than consulting unrestricted ListShared.
	if principal, ok := authctx.PrincipalFrom(ctx); ok && principal.HasSliceScope {
		for _, sliceID := range principal.SliceIDs {
			sl, err := d.Slices.Get(ctx, sliceID)
			if err != nil || sl == nil || sl.GetRef() == nil {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), account) {
				continue
			}
			need := authz.ActionRead
			if strings.EqualFold(strings.TrimSpace(sl.GetDefinition().GetVisibility()), "public") {
				need = authz.ActionUseSecrets
			}
			if svckit.Authorize(ctx, d.Auth, subjectID, sl, need) == nil {
				return nil
			}
		}
		return accountErr
	}
	if shared, err := d.Slices.ListShared(ctx, subjectID); err == nil {
		for _, entry := range shared {
			if entry.Slice != nil && strings.EqualFold(strings.TrimSpace(entry.Slice.GetRef().GetAccount()), account) {
				return nil
			}
		}
	}
	return accountErr
}

func (d WatchDeps) authorizeLogRunRead(ctx context.Context, subjectID, runID string) (watchedLogRun, error) {
	if d.Automations != nil {
		run, access, err := d.authorizeAutomationRunRead(ctx, subjectID, runID)
		if err == nil {
			if !access.ReadLogs {
				return watchedLogRun{}, status.Error(codes.PermissionDenied, "access denied to automation run logs")
			}
			return watchedLogRun{
				runID:        run.ID,
				isAutomation: true,
				account:      run.Account,
				changesetID:  run.ChangesetID,
				patchsetID:   run.PatchsetID,
				attempt:      int32(run.Attempt),
				lastAuthAt:   time.Now(),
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
		access, err := d.runAuthorizer().AuthorizeCheckRun(ctx, subjectID, cr)
		if err != nil {
			return watchedLogRun{}, err
		}
		if !access.ReadLogs {
			return watchedLogRun{}, status.Error(codes.PermissionDenied, "access denied to check run logs")
		}
		return watchedLogRun{
			runID:           cr.GetId(),
			isCheck:         true,
			changesetID:     cr.GetChangesetId(),
			linkedAutoRunID: cr.GetAutomationRunId(),
			attempt:         cr.GetAttempt(),
			lastAuthAt:      time.Now(),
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

func (d WatchDeps) formatAutomationRunForAccess(run storage.AutomationRun, access svckit.RunAccess) *corev1.AutomationRun {
	pb := d.formatAutomationRun(run)
	if !access.ViewDetails {
		return svckit.RedactAutomationRunSummary(pb)
	}
	return pb
}

func defaultAutomationRunProto(run storage.AutomationRun) *corev1.AutomationRun {
	var spec struct {
		Inputs             map[string]string `json:"inputs,omitempty"`
		ConfigFile         string            `json:"config_file,omitempty"`
		IsPreview          bool              `json:"is_preview,omitempty"`
		PreviewChangesetID string            `json:"preview_changeset_id,omitempty"`
		PreviewPatchsetID  string            `json:"preview_patchset_id,omitempty"`
		DefinitionTree     string            `json:"definition_tree,omitempty"`
	}
	if len(run.Spec) > 0 {
		_ = json.Unmarshal(run.Spec, &spec)
	}
	configFile := run.ConfigFile
	if configFile == "" {
		configFile = spec.ConfigFile
	}
	isPreview := run.IsPreview || spec.IsPreview || strings.TrimSpace(spec.DefinitionTree) != ""
	previewCS := run.PreviewChangesetID
	if previewCS == "" {
		previewCS = spec.PreviewChangesetID
	}
	previewPS := run.PreviewPatchsetID
	if previewPS == "" {
		previewPS = spec.PreviewPatchsetID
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
		Outputs: run.Outputs, Metrics: storage.NormalizeRunMetrics(run.Metrics),
		ConfigFile: configFile, RunnerDaemonId: run.RunnerDaemonID, RerunOf: run.RerunOf,
		IsPreview: isPreview, PreviewChangesetId: previewCS, PreviewPatchsetId: previewPS,
	}
}

func isBroadcastResyncKind(kind string) bool {
	return kind == "resync" || kind == clusterbus.KindCommitPublished || kind == clusterbus.KindBusReconnected
}

type reviewSignalItem struct {
	csID string
	seq  int64
}

// RunWatchSession authorizes watch targets, subscribes to WatchHub topics before
// loading initial state, reconciles changes from durable storage on each wakeup,
// and streams WatchEvent frames to sink until ctx is canceled.
func RunWatchSession(ctx context.Context, deps WatchDeps, opts WatchSessionOptions, sink WatchEventSink) error {
	if deps.Watch == nil {
		return status.Error(codes.FailedPrecondition, "event watch hub is not configured")
	}
	parsedCursor, err := parseWatchCursor(opts.SinceCursor)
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
	rawAcctAutos, err := dedupeWatchAccounts(opts.AccountAutomations)
	if err != nil {
		return err
	}

	if len(rawCS) == 0 && len(rawRuns) == 0 && !opts.IncludeInbox &&
		len(rawSlices) == 0 && len(rawAccounts) == 0 && len(rawAcctAutos) == 0 && len(rawLogRuns) == 0 {
		return status.Error(codes.InvalidArgument, "specify at least one changeset_id, automation_run_id, slice_ref, account_runners, account_automations, log_run_id, or include_inbox")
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
	if len(rawAcctAutos) > maxWatchAccountAutomations {
		return status.Errorf(codes.InvalidArgument, "at most %d account_automations per stream", maxWatchAccountAutomations)
	}
	if len(rawLogRuns) > maxWatchLogRuns {
		return status.Errorf(codes.InvalidArgument, "at most %d log_run_ids per stream", maxWatchLogRuns)
	}

	// Authorize every target strictly against the caller's own read permissions.
	csIDs := make([]string, 0, len(rawCS))
	csSet := make(map[string]bool, len(rawCS))
	for _, id := range rawCS {
		cs, err := deps.authorizeChangesetRead(ctx, opts.SubjectID, id)
		if err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		csIDs = append(csIDs, cs.GetId())
		csSet[cs.GetId()] = true
	}
	runIDs := make([]string, 0, len(rawRuns))
	runSet := make(map[string]bool, len(rawRuns))
	for _, id := range rawRuns {
		run, _, err := deps.authorizeAutomationRunRead(ctx, opts.SubjectID, id)
		if err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		runIDs = append(runIDs, run.ID)
		runSet[run.ID] = true
	}
	sliceRefs := make([]*corev1.SliceRef, 0, len(rawSlices))
	sliceByKey := make(map[string]*corev1.SliceRef, len(rawSlices))
	for _, ref := range rawSlices {
		slice, err := deps.authorizeSliceRead(ctx, opts.SubjectID, ref)
		if err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		sliceRefs = append(sliceRefs, slice.GetRef())
		if _, _, key := normalizeSliceKey(slice.GetRef().GetAccount(), slice.GetRef().GetSlice()); key != "" {
			sliceByKey[key] = slice.GetRef()
		}
	}
	accounts := make([]string, 0, len(rawAccounts))
	accountSet := make(map[string]bool, len(rawAccounts))
	for _, acct := range rawAccounts {
		if err := deps.authorizeAccountRead(ctx, opts.SubjectID, acct); err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		accounts = append(accounts, acct)
		accountSet[acct] = true
	}
	acctAutoAccounts := make([]string, 0, len(rawAcctAutos))
	acctAutoSet := make(map[string]bool, len(rawAcctAutos))
	for _, acct := range rawAcctAutos {
		if err := deps.authorizeAccountAutomationsRead(ctx, opts.SubjectID, acct); err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		acctAutoAccounts = append(acctAutoAccounts, acct)
		acctAutoSet[acct] = true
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
		len(sliceRefs) == 0 && len(accounts) == 0 && len(acctAutoAccounts) == 0 && len(logRuns) == 0 {
		if opts.SkipUnauthorized {
			<-ctx.Done()
			return nil
		}
		return status.Error(codes.PermissionDenied, "no authorized watch targets")
	}

	domainEventsStore := deps.DomainEvents
	if domainEventsStore == nil && deps.Watch != nil {
		domainEventsStore = deps.Watch.DomainEvents()
	}
	var eb *eventbus.Bus
	if domainEventsStore != nil {
		eb = eventbus.New(domainEventsStore)
	}

	// Subscribe BEFORE loading initial state so no transition is missed.
	wakeCh := make(chan struct{}, 1)
	triggerWake := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}
	resyncCh := make(chan struct{}, 1)
	triggerResync := func() {
		select {
		case resyncCh <- struct{}{}:
		default:
		}
	}
	inboxGenericCh := make(chan struct{}, 1)
	triggerInboxGeneric := func() {
		select {
		case inboxGenericCh <- struct{}{}:
		default:
		}
	}
	forceCSCh := make(chan string, 64)
	sliceSigCh := make(chan WatchSignal, 128)
	runnerSigCh := make(chan WatchSignal, 64)
	acctAutoSigCh := make(chan WatchSignal, 128)
	logSigCh := make(chan WatchSignal, 256)
	reviewSigCh := make(chan reviewSignalItem, 64)

	var cancels []func()
	targetUnsubs := make(map[string]func())
	var wg sync.WaitGroup
	subCtx, cancelSubs := context.WithCancel(ctx)

	subscribeChangeset := func(csID string) {
		topic := watchTopicChangeset(csID)
		ch, unsub := deps.Watch.Subscribe(topic)
		cancels = append(cancels, unsub)
		targetUnsubs[topic] = unsub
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
					if sig.Kind == clusterbus.KindBusReconnected {
						triggerResync()
						triggerWake()
						continue
					}
					if sig.Kind == "review.updated" {
						select {
						case reviewSigCh <- reviewSignalItem{csID: csID, seq: sig.Seq}:
						case <-subCtx.Done():
							return
						default:
							triggerResync()
						}
					} else if sig.Force || sig.Kind == "land_queue.updated" {
						select {
						case forceCSCh <- csID:
						case <-subCtx.Done():
							return
						default:
							triggerResync()
						}
					}
					triggerWake()
				}
			}
		}()
	}

	subscribeWake := func(topic string, isInbox bool) {
		ch, unsub := deps.Watch.Subscribe(topic)
		cancels = append(cancels, unsub)
		targetUnsubs[topic] = unsub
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
					if sig.Kind == clusterbus.KindBusReconnected {
						triggerResync()
						triggerWake()
						continue
					}
					if isInbox && sig.Kind == "notification.updated" && sig.EntityID == "" {
						triggerInboxGeneric()
					}
					triggerWake()
				}
			}
		}()
	}

	subscribeDirect := func(topic string, dest chan<- WatchSignal) {
		ch, unsub := deps.Watch.Subscribe(topic)
		cancels = append(cancels, unsub)
		targetUnsubs[topic] = unsub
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
					if sig.Kind == clusterbus.KindBusReconnected {
						triggerResync()
						triggerWake()
						continue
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
						// Backpressure fallback: emit explicit resync and trigger full reconcile on overflow.
						triggerResync()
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
		subscribeWake(watchTopicAutomationRun(id), false)
	}
	if opts.IncludeInbox {
		subscribeWake(watchTopicSubject(opts.SubjectID), true)
	}
	for _, ref := range sliceRefs {
		subscribeDirect(watchTopicSlice(ref.GetAccount(), ref.GetSlice()), sliceSigCh)
	}
	for _, acct := range accounts {
		subscribeDirect(watchTopicRunners(acct), runnerSigCh)
	}
	for _, acct := range acctAutoAccounts {
		subscribeDirect(watchTopicAccountAutomations(acct), acctAutoSigCh)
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
	var lastSeq int64
	if parsedCursor.hasSinceSeq && parsedCursor.sinceSeq > 0 {
		lastSeq = parsedCursor.sinceSeq
	}
	advanceSeq := func(seq int64) {
		if seq > lastSeq {
			lastSeq = seq
		}
	}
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
			if eb != nil {
				ev.Cursor = eventbus.FormatSeqCursor(lastSeq)
			} else {
				ev.Cursor = nextCursor(now)
			}
		}
		return sink.Send(ev)
	}

	logOffsets := make(map[string]int64, len(logRuns))
	logHasAfterSeq := make(map[string]bool, len(opts.LogAfterSeq))
	for rawID, seq := range opts.LogAfterSeq {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if seq < 0 {
			seq = 0
		}
		if _, watched := logByID[id]; watched {
			logOffsets[id] = seq
			logHasAfterSeq[id] = true
		}
	}

	state := &watchSessionState{
		deps:             deps,
		opts:             opts,
		eventBus:         eb,
		sinceTime:        parsedCursor.sinceTime,
		sinceSeq:         parsedCursor.sinceSeq,
		hasSinceSeq:      parsedCursor.hasSinceSeq,
		csIDs:            csIDs,
		csSet:            csSet,
		runIDs:           runIDs,
		runSet:           runSet,
		sliceRefs:        sliceRefs,
		sliceByKey:       sliceByKey,
		accounts:         accounts,
		accountSet:       accountSet,
		acctAutoAccounts: acctAutoAccounts,
		acctAutoSet:      acctAutoSet,
		logRuns:          logRuns,
		logByID:          logByID,
		dir:              svckit.NewSubjectDirectory(deps.Auth),
		sendEvent:        sendEvent,
		advanceSeq:       advanceSeq,
		targetUnsubs:     targetUnsubs,
		seenChecks:       map[string]checkFingerprint{},
		seenRuns:         map[string]autoRunFingerprint{},
		seenAcctRuns:     map[string]autoRunFingerprint{},
		seenCS:           map[string]changesetFingerprint{},
		seenNotifs:       map[string]string{},
		seenRunners:      map[string]string{},
		logOffsets:       logOffsets,
		logHasAfterSeq:   logHasAfterSeq,
		forceCS:          map[string]bool{},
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

	var reconcileC <-chan time.Time
	if WatchReconcileInterval > 0 {
		recTicker := time.NewTicker(WatchReconcileInterval)
		defer recTicker.Stop()
		reconcileC = recTicker.C
	}

	drainForceCS := func() {
		for {
			select {
			case csID := <-forceCSCh:
				state.forceCS[csID] = true
			default:
				return
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-resyncCh:
			drainForceCS()
			if err := sendEvent(&corev1.WatchEvent{
				Kind:    "resync",
				Summary: "resync required",
			}); err != nil {
				return svckit.GRPCError(err)
			}
			if err := state.reconcile(ctx, false); err != nil {
				return svckit.GRPCError(err)
			}
		case csID := <-forceCSCh:
			state.forceCS[csID] = true
			drainForceCS()
			if err := state.reconcile(ctx, false); err != nil {
				return svckit.GRPCError(err)
			}
		case <-inboxGenericCh:
			drainForceCS()
			if err := state.reconcile(ctx, false); err != nil {
				return svckit.GRPCError(err)
			}
			if state.lastNotifEmitted == 0 {
				if err := sendEvent(&corev1.WatchEvent{
					Kind:    "notification.updated",
					Summary: "inbox updated",
				}); err != nil {
					return svckit.GRPCError(err)
				}
			}
		case <-wakeCh:
			drainForceCS()
			if err := state.reconcile(ctx, false); err != nil {
				return svckit.GRPCError(err)
			}
		case <-reconcileC:
			drainForceCS()
			if err := state.reconcile(ctx, false); err != nil {
				return svckit.GRPCError(err)
			}
		case item := <-reviewSigCh:
			if err := state.handleChangesetReviewSignal(ctx, item.csID, item.seq); err != nil {
				return svckit.GRPCError(err)
			}
		case sig := <-sliceSigCh:
			if err := state.handleSliceSignal(ctx, sig); err != nil {
				return svckit.GRPCError(err)
			}
		case sig := <-runnerSigCh:
			if sig.Seq > 0 {
				advanceSeq(sig.Seq)
			}
			if err := state.reconcileAccountRunners(ctx, sig.Account, sig.EntityID, sig.Kind, false, false); err != nil {
				return svckit.GRPCError(err)
			}
		case sig := <-acctAutoSigCh:
			if sig.Seq > 0 {
				advanceSeq(sig.Seq)
			}
			if err := state.handleAccountAutomationSignal(ctx, sig); err != nil {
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
