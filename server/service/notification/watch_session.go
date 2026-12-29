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
	maxWatchTargets          = 64
	maxWatchSlices           = 16
	maxWatchAccountRunners   = 8
	maxWatchAccountWorkflows = 8
	maxWatchLogRuns          = 8
	watchInboxFetchLimit     = 50
	watchLogBatchLimit       = 1000
	maxWatchLogFrameBytes    = 64 << 10 // 64 KiB per run.log frame (H31)
)

// WatchHeartbeatInterval controls how often WatchEvents emits a keepalive heartbeat frame.
var WatchHeartbeatInterval = 20 * time.Second

// WatchReconcileInterval controls how often RunWatchSession runs a periodic safety-net reconcile.
var WatchReconcileInterval = 30 * time.Second

// WatchAuthRevalidateInterval bounds live log fast-path auth cache lifetime.
var WatchAuthRevalidateInterval = 5 * time.Second

// WatchDeps supplies the storage and authorization collaborators required by RunWatchSession.
type WatchDeps struct {
	Auth                        storage.AuthStore
	Changesets                  storage.ChangesetStore
	Slices                      storage.SliceStore
	Workflows                   storage.WorkflowV2Store
	Notifications               storage.NotificationStore
	Runners                     storage.RunnerStore
	DomainEvents                storage.DomainEventStore
	AuthorizeWorkflowFolderRead WorkflowFolderReadAuthorizer
	ListAccountRunners          AccountRunnersProvider
	WorkflowRunProto            func(context.Context, storage.WorkflowRunRecord) *corev1.WorkflowRun
	Watch                       *WatchHub
}

// WatchEventSink receives serialized WatchEvent frames produced by a watch session.
type WatchEventSink interface {
	Send(*corev1.WatchEvent) error
}

// WatchSessionOptions configures what targets and stream behaviors RunWatchSession applies.
type WatchSessionOptions struct {
	SubjectID            string
	ChangesetIDs         []string
	RunIDs               []string
	SliceRefs            []*corev1.SliceRef
	AccountRunners       []string
	AccountWorkflows     []string
	LogRunIDs            []string
	LogAfterSeq          map[string]int64
	SinceCursor          string
	IncludeInbox         bool
	IncludeSnapshot      bool
	IncludeInboxSnapshot bool
	EmitHeartbeats       bool
	SkipUnauthorized     bool
}

func (s *Service) watchDeps() WatchDeps {
	domainEvents := s.DomainEvents
	if domainEvents == nil && s.Watch != nil {
		domainEvents = s.Watch.DomainEvents()
	}
	return WatchDeps{
		Auth:                        s.Auth,
		Changesets:                  s.Changesets,
		Slices:                      s.Slices,
		Workflows:                   s.Workflows,
		Notifications:               s.Notifications,
		Runners:                     s.Runners,
		DomainEvents:                domainEvents,
		AuthorizeWorkflowFolderRead: s.AuthorizeWorkflowFolderRead,
		ListAccountRunners:          s.ListAccountRunners,
		WorkflowRunProto:            s.WorkflowRunProto,
		Watch:                       s.Watch,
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
		RunIDs:               req.GetRunIds(),
		SliceRefs:            req.GetSliceRefs(),
		AccountRunners:       req.GetAccountRunners(),
		AccountWorkflows:     req.GetAccountWorkflows(),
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
		Auth:       d.Auth,
		Changesets: d.Changesets,
		Slices:     d.Slices,
		Workflows:  d.Workflows,
	}
}

func (d WatchDeps) authorizeWorkflowRunAccess(ctx context.Context, subjectID string, run storage.WorkflowRunRecord) (svckit.RunAccess, error) {
	if run.ChangesetID == "" && d.AuthorizeWorkflowFolderRead != nil {
		if err := d.AuthorizeWorkflowFolderRead(ctx, subjectID, run.AccountID, run.Folder); err != nil {
			return svckit.RunAccess{}, err
		}
		return svckit.RunAccess{
			ViewSummary:   true,
			ViewDetails:   true,
			ReadLogs:      true,
			ReadArtifacts: true,
			AuthzTier:     svckit.AuthzTierAuthorizedDetails,
		}, nil
	}
	return d.runAuthorizer().AuthorizeWorkflowRun(ctx, subjectID, run)
}

func (d WatchDeps) authorizeWorkflowRunRead(ctx context.Context, subjectID, runID string) (*storage.WorkflowRunRecord, svckit.RunAccess, error) {
	if d.Workflows == nil {
		return nil, svckit.RunAccess{}, status.Error(codes.Unavailable, "workflow watching is unavailable")
	}
	run, err := d.Workflows.GetRun(ctx, runID)
	if err != nil {
		return nil, svckit.RunAccess{}, svckit.GRPCError(err)
	}
	access, err := d.authorizeWorkflowRunAccess(ctx, subjectID, run)
	if err != nil {
		return nil, svckit.RunAccess{}, err
	}
	if !access.ViewSummary {
		return nil, svckit.RunAccess{}, status.Error(codes.PermissionDenied, "access denied to workflow run")
	}
	return &run, access, nil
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

func (d WatchDeps) authorizeAccountWorkflowsRead(ctx context.Context, subjectID, account string) error {
	accountErr := svckit.AuthorizeAccount(ctx, d.Auth, subjectID, account, authz.ActionRead)
	if accountErr == nil {
		return nil
	}
	if strings.TrimSpace(subjectID) == "" || d.Slices == nil {
		return accountErr
	}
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
	run, access, err := d.authorizeWorkflowRunRead(ctx, subjectID, runID)
	if err != nil {
		return watchedLogRun{}, err
	}
	if !access.ReadLogs {
		return watchedLogRun{}, status.Error(codes.PermissionDenied, "access denied to workflow run logs")
	}
	return watchedLogRun{
		runID:       run.ID,
		account:     run.AccountID,
		changesetID: run.ChangesetID,
		patchsetID:  run.PatchsetID,
		lastAuthAt:  time.Now(),
	}, nil
}

func (d WatchDeps) formatWorkflowRun(ctx context.Context, run storage.WorkflowRunRecord) *corev1.WorkflowRun {
	if d.WorkflowRunProto != nil {
		return d.WorkflowRunProto(ctx, run)
	}
	return DefaultWorkflowRunProto(run)
}

func (d WatchDeps) formatWorkflowRunForAccess(ctx context.Context, run storage.WorkflowRunRecord, access svckit.RunAccess) *corev1.WorkflowRun {
	pb := d.formatWorkflowRun(ctx, run)
	pb.AuthzTier = access.AuthzTier
	pb.AllowedActions = access.AllowedActions()
	if !access.ViewDetails {
		return svckit.RedactWorkflowRunSummary(pb)
	}
	return pb
}

// DefaultWorkflowRunProto maps a storage.WorkflowRunRecord into a proto WorkflowRun.
func DefaultWorkflowRunProto(run storage.WorkflowRunRecord) *corev1.WorkflowRun {
	var inputs map[string]string
	if run.InputsJSON != "" && run.InputsJSON != "{}" {
		_ = json.Unmarshal([]byte(run.InputsJSON), &inputs)
	}
	var prefixes []string
	if run.CheckoutPrefixesJSON != "" && run.CheckoutPrefixesJSON != "[]" {
		_ = json.Unmarshal([]byte(run.CheckoutPrefixesJSON), &prefixes)
	}
	var metrics *corev1.RunMetrics
	if run.MetricsJSON != "" && run.MetricsJSON != "{}" {
		var m corev1.RunMetrics
		if json.Unmarshal([]byte(run.MetricsJSON), &m) == nil {
			metrics = storage.NormalizeRunMetrics(&m)
		}
	}
	var exitCode int32
	if run.ExitCode != nil {
		exitCode = int32(*run.ExitCode)
	}
	var startedAt, finishedAt, deadline string
	if run.StartedAt != nil {
		startedAt = svckit.FormatTime(*run.StartedAt)
	}
	if run.FinishedAt != nil {
		finishedAt = svckit.FormatTime(*run.FinishedAt)
	}
	if run.Deadline != nil {
		deadline = svckit.FormatTime(*run.Deadline)
	}
	return &corev1.WorkflowRun{
		Id:                 run.ID,
		Account:            run.AccountID,
		WorkflowId:         run.WorkflowID,
		InvocationId:       run.InvocationID,
		Folder:             run.Folder,
		Action:             run.Action,
		EventId:            run.EventID,
		EventKind:          run.EventKind,
		ChangesetId:        run.ChangesetID,
		PatchsetId:         run.PatchsetID,
		SubjectId:          run.SubjectID,
		CommitId:           run.CommitID,
		TargetRef:          run.TargetRef,
		DefinitionCommitId: run.DefinitionCommitID,
		Phase:              run.Phase,
		WaitingReason:      run.WaitingReason,
		Conclusion:         run.Conclusion,
		Reason:             run.Reason,
		ExecutionTarget:    run.ExecutionTarget,
		TrustClass:         run.TrustClass,
		AssignedRunnerId:   run.AssignedRunnerID,
		Attempt:            int32(run.Attempt),
		ExecutionEpoch:     int32(run.ExecutionEpoch),
		ParentRunId:        run.ParentRunID,
		RootRunId:          run.RootRunID,
		ScopeKey:           run.ScopeKey,
		StepKey:            run.StepKey,
		StepIndex:          int32(run.StepIndex),
		IsRoot:             run.IsRoot,
		RerunOf:            run.RerunOf,
		SupersededByRunId:  run.SupersededByRunID,
		Error:              run.ErrorMessage,
		ExitCode:           exitCode,
		ResponseStatus:     int32(run.ResponseStatus),
		DetailsUrl:         run.DetailsURL,
		QueueReason:        run.QueueReason,
		TriggeredBy:        run.TriggeredBy,
		TriggeredByKind:    run.TriggeredByKind,
		Inputs:             inputs,
		Metrics:            metrics,
		ConfigFile:         run.ConfigFile,
		TemplateId:         run.TemplateID,
		TemplateCommitId:   run.TemplateCommitID,
		TargetSliceId:      run.TargetSliceID,
		TargetSliceHandle:  run.TargetSliceHandle,
		TargetSliceVersion: run.TargetSliceVersion,
		CheckoutPrefixes:   prefixes,
		CheckoutScopeHash:  run.CheckoutScopeHash,
		AuthorityDigest:    run.AuthorityDigest,
		PinnedCommitId:     run.PinnedCommitID,
		MinRetainedSeq:     run.MinRetainedSeq,
		LogArchivedSeq:     run.LogArchivedSeq,
		CreatedAt:          svckit.FormatTime(run.CreatedAt),
		StartedAt:          startedAt,
		FinishedAt:         finishedAt,
		Deadline:           deadline,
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
	rawRuns := dedupeWatchIDs(opts.RunIDs)
	rawLogRuns := dedupeWatchIDs(opts.LogRunIDs)
	rawSlices, err := dedupeWatchSliceRefs(opts.SliceRefs)
	if err != nil {
		return err
	}
	rawAccounts, err := dedupeWatchAccounts(opts.AccountRunners)
	if err != nil {
		return err
	}
	rawAcctWfs, err := dedupeWatchAccounts(opts.AccountWorkflows)
	if err != nil {
		return err
	}

	if len(rawCS) == 0 && len(rawRuns) == 0 && !opts.IncludeInbox &&
		len(rawSlices) == 0 && len(rawAccounts) == 0 && len(rawAcctWfs) == 0 && len(rawLogRuns) == 0 {
		return status.Error(codes.InvalidArgument, "specify at least one changeset_id, run_id, slice_ref, account_runners, account_workflows, log_run_id, or include_inbox")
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
	if len(rawAcctWfs) > maxWatchAccountWorkflows {
		return status.Errorf(codes.InvalidArgument, "at most %d account_workflows per stream", maxWatchAccountWorkflows)
	}
	if len(rawLogRuns) > maxWatchLogRuns {
		return status.Errorf(codes.InvalidArgument, "at most %d log_run_ids per stream", maxWatchLogRuns)
	}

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
		run, _, err := deps.authorizeWorkflowRunRead(ctx, opts.SubjectID, id)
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
	acctWfAccounts := make([]string, 0, len(rawAcctWfs))
	acctWfSet := make(map[string]bool, len(rawAcctWfs))
	for _, acct := range rawAcctWfs {
		if err := deps.authorizeAccountWorkflowsRead(ctx, opts.SubjectID, acct); err != nil {
			if opts.SkipUnauthorized {
				continue
			}
			return err
		}
		acctWfAccounts = append(acctWfAccounts, acct)
		acctWfSet[acct] = true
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
		len(sliceRefs) == 0 && len(accounts) == 0 && len(acctWfAccounts) == 0 && len(logRuns) == 0 {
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
	acctWfSigCh := make(chan WatchSignal, 128)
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
		subscribeWake(watchTopicWorkflowRun(id), false)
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
	for _, acct := range acctWfAccounts {
		subscribeDirect(watchTopicAccountWorkflows(acct), acctWfSigCh)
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
		deps:           deps,
		opts:           opts,
		eventBus:       eb,
		sinceTime:      parsedCursor.sinceTime,
		sinceSeq:       parsedCursor.sinceSeq,
		hasSinceSeq:    parsedCursor.hasSinceSeq,
		csIDs:          csIDs,
		csSet:          csSet,
		runIDs:         runIDs,
		runSet:         runSet,
		sliceRefs:      sliceRefs,
		sliceByKey:     sliceByKey,
		accounts:       accounts,
		accountSet:     accountSet,
		acctWfAccounts: acctWfAccounts,
		acctWfSet:      acctWfSet,
		logRuns:        logRuns,
		logByID:        logByID,
		dir:            svckit.NewSubjectDirectory(deps.Auth),
		sendEvent:      sendEvent,
		advanceSeq:     advanceSeq,
		targetUnsubs:   targetUnsubs,
		seenVerdicts:   map[string]verdictFingerprint{},
		seenRuns:       map[string]workflowRunFingerprint{},
		seenAcctRuns:   map[string]workflowRunFingerprint{},
		seenCS:         map[string]changesetFingerprint{},
		seenNotifs:     map[string]string{},
		seenRunners:    map[string]string{},
		logOffsets:     logOffsets,
		logHasAfterSeq: logHasAfterSeq,
		forceCS:        map[string]bool{},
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
			if err := sendEvent(&corev1.WatchEvent{Kind: "resync", Summary: "resync required"}); err != nil {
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
				if err := sendEvent(&corev1.WatchEvent{Kind: "notification.updated", Summary: "inbox updated"}); err != nil {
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
		case sig := <-acctWfSigCh:
			if sig.Seq > 0 {
				advanceSeq(sig.Seq)
			}
			if err := state.handleAccountWorkflowSignal(ctx, sig); err != nil {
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
