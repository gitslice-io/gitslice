package service

import (
	"context"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/pubsub"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// checkLogHeartbeatInterval controls how often CheckService.StreamCheckRun
// emits a keepalive frame during silent build/test stretches (design/44).
// Variable for deterministic tests.
var checkLogHeartbeatInterval = 20 * time.Second

// CheckService implements gitslice.core.v1.CheckService for querying and
// reporting CI check runs, artifacts, and logs on patchsets.
type CheckService struct {
	Auth          roleAndSubjectStore
	Changesets    storage.ChangesetStore
	Slices        storage.SliceStore
	Repository    storage.RepositoryStore
	Checks        storage.CheckStore
	Notifications storage.NotificationStore
	Automations   storage.AutomationStore
	// Agents and hub say whether a run's daemon is connected, so a queued
	// run can say what it waits for.
	Agents storage.AgentStore

	checkLogs  *pubsub.Hub[*corev1.CheckRunLog]
	dispatcher *checkDispatcher
	hub        *runnerhub.Hub

	localFlakeMu    sync.Mutex
	localFlakeState *dispatcherFlakeState
}

func (s *CheckService) flakeState() *dispatcherFlakeState {
	if s == nil {
		return nil
	}
	if s.dispatcher != nil {
		return flakeStateForDispatcher(s.dispatcher)
	}
	s.localFlakeMu.Lock()
	defer s.localFlakeMu.Unlock()
	if s.localFlakeState == nil {
		s.localFlakeState = newDispatcherFlakeState()
	}
	return s.localFlakeState
}

// SetFlakeRetryPolicy configures bounded auto-retry behavior for transient
// infrastructure check failures on this CheckService and its dispatcher.
func (s *CheckService) SetFlakeRetryPolicy(policy FlakeRetryPolicy) {
	st := s.flakeState()
	if st == nil {
		return
	}
	st.mu.Lock()
	st.policy = policy
	st.mu.Unlock()
}

// FlakeRetryPolicy returns the active transient flake auto-retry policy.
func (s *CheckService) FlakeRetryPolicy() FlakeRetryPolicy {
	st := s.flakeState()
	if st == nil {
		return DefaultFlakeRetryPolicy()
	}
	st.mu.RLock()
	p := st.policy
	st.mu.RUnlock()
	return p
}

// SetExternalFlakeRetryHook registers an optional callback invoked when an
// external/automation check run is auto-retried after a transient flake.
func (s *CheckService) SetExternalFlakeRetryHook(fn ExternalFlakeRetryHook) {
	st := s.flakeState()
	if st == nil {
		return
	}
	st.mu.Lock()
	st.extHook = fn
	st.mu.Unlock()
}

// WaitFlakeRetries waits for any in-flight asynchronous flake retry evaluations
// scheduled for this CheckService's dispatcher to complete.
func (s *CheckService) WaitFlakeRetries() {
	if st := s.flakeState(); st != nil {
		st.waitAsync()
	}
}

// EvaluateFlakeAutoRetry classifies a terminal failed/errored check run and
// enqueues a bounded automatic retry when it matches a transient infra flake.
func (s *CheckService) EvaluateFlakeAutoRetry(ctx context.Context, run *corev1.CheckRun) (FlakeRetryResult, error) {
	st := s.flakeState()
	if st == nil {
		return FlakeRetryResult{SkipReason: "check service not configured"}, nil
	}
	st.mu.RLock()
	policy := st.policy
	tracker := st.tracker
	extHook := st.extHook
	st.mu.RUnlock()

	var objects ObjectStore
	if s.dispatcher != nil {
		objects = s.dispatcher.ObjectStore
	}
	ctrl := &FlakeRetryController{
		Checks:          s.Checks,
		Changesets:      s.Changesets,
		Slices:          s.Slices,
		Repository:      s.Repository,
		ObjectStore:     objects,
		Dispatcher:      s.dispatcher,
		Policy:          policy,
		Tracker:         tracker,
		OnExternalRetry: extHook,
		locks:           &st.locks,
	}
	return ctrl.EvaluateAndRetry(ctx, run)
}

// FlakeRetryHistory returns recorded automatic flake retries matching the
// non-empty filter fields.
func (s *CheckService) FlakeRetryHistory(changesetID, patchsetID, checkName string) []FlakeRetryRecord {
	st := s.flakeState()
	if st == nil {
		return nil
	}
	return st.tracker.List(changesetID, patchsetID, checkName)
}

// annotateDaemons fills in whether each run's daemon is online and when it
// was last seen. A lookup that fails leaves the run as stored.
func (s *CheckService) annotateDaemons(ctx context.Context, runs ...*corev1.CheckRun) {
	if s == nil || s.Agents == nil || len(runs) == 0 {
		return
	}
	var daemonIDs []string
	for _, run := range runs {
		if daemonID := strings.TrimSpace(run.GetDaemonId()); daemonID != "" {
			daemonIDs = append(daemonIDs, daemonID)
		}
	}
	if len(daemonIDs) == 0 {
		return
	}
	daemons, err := s.Agents.GetDaemonsByIDs(ctx, daemonIDs)
	if err != nil {
		return
	}
	for _, run := range runs {
		daemonID := strings.TrimSpace(run.GetDaemonId())
		daemon := daemons[daemonID]
		if daemon == nil {
			continue
		}
		run.DaemonLastSeenAt = daemon.GetLastSeenAt()
		run.DaemonOnline = daemon.GetStatus() == "online"
		if s.hub != nil {
			if _, connected := s.hub.Daemon(daemonID); connected {
				run.DaemonOnline = true
			}
		}
	}
}

func (s *CheckService) filterAndRedactCheckRuns(ctx context.Context, subjectID string, runs []*corev1.CheckRun) ([]*corev1.CheckRun, error) {
	if len(runs) == 0 {
		return runs, nil
	}
	authzHelper := s.runAuthorizer()
	out := make([]*corev1.CheckRun, 0, len(runs))
	var annotate []*corev1.CheckRun
	for _, run := range runs {
		if run == nil {
			continue
		}
		access, err := authzHelper.AuthorizeCheckRun(ctx, subjectID, run)
		if err != nil {
			if status.Code(err) == codes.PermissionDenied {
				continue
			}
			return nil, err
		}
		if !access.ViewSummary {
			continue
		}
		if !access.ViewDetails {
			out = append(out, svckit.RedactCheckRunSummary(run))
			continue
		}
		out = append(out, run)
		annotate = append(annotate, run)
	}
	if len(annotate) > 0 {
		s.annotateDaemons(ctx, annotate...)
	}
	return out, nil
}

func (s *CheckService) ListCheckRuns(ctx context.Context, req *corev1.ListCheckRunsRequest) (*corev1.ListCheckRunsResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.ChangesetId == "" && req.PatchsetId == "" {
		return nil, status.Error(codes.InvalidArgument, "changeset_id or patchset_id is required")
	}
	if req.ChangesetId != "" {
		cs, err := s.authorizedChangeset(ctx, subjectID, req.ChangesetId, authz.ActionRead)
		if err != nil {
			return nil, err
		}
		resolvedID := req.ChangesetId
		if cs != nil && strings.TrimSpace(cs.GetId()) != "" {
			resolvedID = cs.GetId()
		}
		runs, err := s.Checks.ListCheckRuns(ctx, resolvedID, req.PatchsetId)
		if err != nil {
			return nil, grpcError(err)
		}
		runs, err = s.filterAndRedactCheckRuns(ctx, subjectID, runs)
		if err != nil {
			return nil, err
		}
		return &corev1.ListCheckRunsResponse{Runs: runs}, nil
	}

	runs, err := s.Checks.ListCheckRuns(ctx, "", req.PatchsetId)
	if err != nil {
		return nil, grpcError(err)
	}
	if len(runs) == 0 {
		return &corev1.ListCheckRunsResponse{}, nil
	}
	if _, err := s.authorizedChangeset(ctx, subjectID, runs[0].GetChangesetId(), authz.ActionRead); err != nil {
		return nil, err
	}
	runs, err = s.filterAndRedactCheckRuns(ctx, subjectID, runs)
	if err != nil {
		return nil, err
	}
	return &corev1.ListCheckRunsResponse{Runs: runs}, nil
}

func (s *CheckService) runAuthorizer() svckit.RunAuthorizer {
	return svckit.RunAuthorizer{
		Auth:        s.Auth,
		Changesets:  s.Changesets,
		Slices:      s.Slices,
		Automations: s.Automations,
	}
}

func (s *CheckService) GetCheckRun(ctx context.Context, req *corev1.GetCheckRunRequest) (*corev1.CheckRun, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	runID := strings.TrimSpace(req.RunId)
	if runID == "" {
		return nil, status.Error(codes.InvalidArgument, "run_id is required")
	}
	run, err := s.Checks.GetCheckRun(ctx, runID)
	if err != nil {
		return nil, grpcError(err)
	}
	access, err := s.runAuthorizer().AuthorizeCheckRun(ctx, subjectID, run)
	if err != nil {
		return nil, err
	}
	if !access.ViewSummary {
		return nil, status.Error(codes.PermissionDenied, "access denied to check run")
	}
	if !access.ViewDetails {
		return svckit.RedactCheckRunSummary(run), nil
	}
	s.annotateDaemons(ctx, run)
	return run, nil
}

func (s *CheckService) RerunCheck(ctx context.Context, req *corev1.RerunCheckRequest) (*corev1.CheckRun, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	runID := strings.TrimSpace(req.RunId)
	if runID == "" {
		return nil, status.Error(codes.InvalidArgument, "run_id is required")
	}
	run, err := s.Checks.GetCheckRun(ctx, runID)
	if err != nil {
		return nil, grpcError(err)
	}
	access, err := s.runAuthorizer().AuthorizeCheckRun(ctx, subjectID, run)
	if err != nil {
		return nil, err
	}
	if !access.Rerun {
		return nil, status.Error(codes.PermissionDenied, "access denied to rerun check run")
	}
	if run.GetIsPreview() {
		return nil, status.Error(codes.FailedPrecondition, "preview check runs cannot be rerun as checks; rerun the automation instead")
	}
	cs, slice, err := s.authorizedChangesetAndSlice(ctx, subjectID, run.GetChangesetId(), authz.ActionReview)
	if err != nil {
		return nil, err
	}
	if cs.GetStatus() != "draft" {
		return nil, status.Errorf(codes.FailedPrecondition, "cannot rerun checks on %s changeset", cs.GetStatus())
	}
	patchset := patchsetByID(cs, run.GetPatchsetId())
	if patchset == nil {
		return nil, grpcError(storage.ErrNotFound)
	}
	return s.dispatcher.rerunCheck(ctx, cs, slice, patchset, run)
}

// AllowPatchsetSecrets explicitly authorizes folder/account secrets for a
// specific patchset's CI runs and re-queues CI checks on that patchset
// (design/36 §1).
func (s *CheckService) AllowPatchsetSecrets(ctx context.Context, req *corev1.AllowPatchsetSecretsRequest) (*corev1.AllowPatchsetSecretsResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	changesetID := strings.TrimSpace(req.GetChangesetId())
	if changesetID == "" {
		return nil, status.Error(codes.InvalidArgument, "changeset_id is required")
	}
	cs, slice, err := s.authorizedChangesetAndSlice(ctx, subjectID, changesetID, authz.ActionReview)
	if err != nil {
		return nil, err
	}
	if cs.GetStatus() != "draft" {
		return nil, status.Errorf(codes.FailedPrecondition, "cannot allow secrets on %s changeset", cs.GetStatus())
	}

	var patchset *corev1.Patchset
	if patchsetID := strings.TrimSpace(req.GetPatchsetId()); patchsetID != "" {
		patchset = patchsetByID(cs, patchsetID)
		if patchset == nil {
			return nil, grpcError(storage.ErrNotFound)
		}
	} else {
		patchset = currentPatchset(cs)
		if patchset == nil {
			return nil, status.Error(codes.FailedPrecondition, "changeset has no patchset")
		}
	}

	repo := s.Repository
	if repo == nil && s.dispatcher != nil {
		repo = s.dispatcher.Repository
	}
	headCommitID, err := targetRefHeadCommitID(ctx, repo, cs)
	if err != nil {
		return nil, grpcError(err)
	}
	touched, err := patchsetTouchedSensitiveCIPathAt(ctx, repo, headCommitID, patchset)
	if err != nil {
		return nil, grpcError(err)
	}
	if touched != "" {
		if err := authorizeAccount(ctx, s.Auth, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin); err != nil {
			return nil, status.Errorf(codes.PermissionDenied, "patchset modifies %s; only an account admin can allow secrets for it", touched)
		}
	}

	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	allowance, created, err := s.Checks.AllowPatchsetSecrets(storeCtx, cs.GetId(), patchset.GetId(), subjectID)
	if err != nil {
		return nil, grpcError(err)
	}

	// Allowing secrets on an external public-slice patchset is strictly
	// stronger than secretless CI approval, so also record CI approval when the
	// patchset was still gated (unlocking automations, draft Git mirroring, and
	// changeset.mirrored gates without requiring a separate approve-ci call).
	ciCreated := false
	if s.Auth != nil {
		psAuthor := strings.TrimSpace(patchset.GetAuthor())
		if psAuthor == "" {
			psAuthor = strings.TrimSpace(cs.GetAuthor())
		}
		if autoAllowed, aerr := authz.New(s.Auth).AllowsPublicSliceAutoCompute(ctx, psAuthor, cs.GetAuthor(), slice); aerr == nil && !autoAllowed {
			_, ciCreated, err = s.Checks.ApprovePatchsetCI(storeCtx, cs.GetId(), patchset.GetId(), subjectID)
			if err != nil {
				return nil, grpcError(err)
			}
			if ciCreated {
				notifyPatchsetCIApproved(ctx, s.Auth, s.Notifications, cs, patchset, subjectID)
			}
		}
	}

	var rerunChecks []*corev1.CheckRun
	if s.dispatcher != nil && !(ciCreated && s.dispatcher.Engine != nil) {
		rerunChecks, err = s.dispatcher.dispatchAllowedPatchsetChecks(ctx, cs, slice, patchset, created)
		if err != nil {
			return nil, err
		}
		s.annotateDaemons(ctx, rerunChecks...)
	}
	attrProto := allowance.Attribution.ToProto()
	if err := enrichActorAttributions(ctx, s.Auth, s.Agents, attrProto); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.AllowPatchsetSecretsResponse{
		ChangesetId:        allowance.ChangesetID,
		PatchsetId:         allowance.PatchsetID,
		AllowedBySubjectId: allowance.AllowedBySubjectID,
		AllowedAt:          formatTime(allowance.CreatedAt),
		RerunChecks:        rerunChecks,
		Attribution:        attrProto,
	}, nil
}

// ApprovePatchsetCI explicitly authorizes secretless CI compute (automations,
// checks, and draft branch mirroring) for a specific external patchset on a
// public slice without granting standing contributor membership or secrets.
func (s *CheckService) ApprovePatchsetCI(ctx context.Context, req *corev1.ApprovePatchsetCIRequest) (*corev1.ApprovePatchsetCIResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	changesetID := strings.TrimSpace(req.GetChangesetId())
	if changesetID == "" {
		return nil, status.Error(codes.InvalidArgument, "changeset_id is required")
	}
	cs, slice, err := s.authorizedChangesetAndSlice(ctx, subjectID, changesetID, authz.ActionReview)
	if err != nil {
		return nil, err
	}
	if cs.GetStatus() != "draft" {
		return nil, status.Errorf(codes.FailedPrecondition, "cannot approve CI on %s changeset", cs.GetStatus())
	}

	var patchset *corev1.Patchset
	if patchsetID := strings.TrimSpace(req.GetPatchsetId()); patchsetID != "" {
		patchset = patchsetByID(cs, patchsetID)
		if patchset == nil {
			return nil, grpcError(storage.ErrNotFound)
		}
	} else {
		patchset = currentPatchset(cs)
		if patchset == nil {
			return nil, status.Error(codes.FailedPrecondition, "changeset has no patchset")
		}
	}

	repo := s.Repository
	if repo == nil && s.dispatcher != nil {
		repo = s.dispatcher.Repository
	}
	if repo != nil {
		headCommitID, herr := targetRefHeadCommitID(ctx, repo, cs)
		if herr != nil {
			return nil, grpcError(herr)
		}
		sensitive, serr := patchsetTouchedSensitiveCIPathAt(ctx, repo, headCommitID, patchset)
		if serr != nil {
			return nil, grpcError(serr)
		}
		if sensitive != "" {
			if err := authorizeAccount(ctx, s.Auth, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin); err != nil {
				return nil, status.Errorf(codes.PermissionDenied, "patchset modifies %s; only an account admin can approve CI for it", sensitive)
			}
		}
	}

	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	allowance, created, err := s.Checks.ApprovePatchsetCI(storeCtx, cs.GetId(), patchset.GetId(), subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	if created {
		notifyPatchsetCIApproved(ctx, s.Auth, s.Notifications, cs, patchset, subjectID)
	}

	var queuedChecks []*corev1.CheckRun
	if runs, lerr := s.Checks.ListCheckRuns(ctx, cs.GetId(), patchset.GetId()); lerr == nil {
		if filtered, ferr := s.filterAndRedactCheckRuns(ctx, subjectID, runs); ferr == nil {
			queuedChecks = filtered
		}
	}
	attrProto := allowance.Attribution.ToProto()
	if err := enrichActorAttributions(ctx, s.Auth, s.Agents, attrProto); err != nil {
		return nil, grpcError(err)
	}
	return &corev1.ApprovePatchsetCIResponse{
		ChangesetId:        allowance.ChangesetID,
		PatchsetId:         allowance.PatchsetID,
		AllowedBySubjectId: allowance.AllowedBySubjectID,
		AllowedAt:          formatTime(allowance.CreatedAt),
		QueuedChecks:       queuedChecks,
		Attribution:        attrProto,
		Created:            created,
	}, nil
}

func (s *CheckService) StreamCheckRun(req *corev1.StreamCheckRunRequest, stream corev1.CheckService_StreamCheckRunServer) error {
	return s.streamCheckRun(req, stream)
}

func (s *CheckService) streamCheckRun(req *corev1.StreamCheckRunRequest, stream checkRunLogStream) error {
	ctx := stream.Context()
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return err
	}
	runID := strings.TrimSpace(req.RunId)
	if runID == "" {
		return status.Error(codes.InvalidArgument, "run_id is required")
	}
	run, err := s.Checks.GetCheckRun(ctx, runID)
	if err != nil {
		return grpcError(err)
	}
	access, err := s.runAuthorizer().AuthorizeCheckRun(ctx, subjectID, run)
	if err != nil {
		return err
	}
	if !access.ReadLogs {
		return status.Error(codes.PermissionDenied, "access denied to check run logs")
	}

	lastSeq := req.AfterSeq
	var (
		ch     <-chan *corev1.CheckRunLog
		cancel func()
	)
	if s.checkLogs != nil {
		ch, cancel = s.checkLogs.Subscribe(runID)
		defer cancel()
	}
	if err := s.sendPersistedCheckLogs(ctx, runID, &lastSeq, stream); err != nil {
		return err
	}
	run, err = s.Checks.GetCheckRun(ctx, runID)
	if err != nil {
		return grpcError(err)
	}
	if model.IsTerminalCheckRunStatus(run.GetStatus()) {
		return nil
	}
	if ch == nil {
		return status.Error(codes.FailedPrecondition, "check log stream hub is not configured")
	}
	var heartbeatC <-chan time.Time
	if checkLogHeartbeatInterval > 0 {
		ticker := time.NewTicker(checkLogHeartbeatInterval)
		defer ticker.Stop()
		heartbeatC = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-ch:
			if !ok {
				return nil
			}
			if err := s.sendPersistedCheckLogs(ctx, runID, &lastSeq, stream); err != nil {
				return err
			}
			run, err = s.Checks.GetCheckRun(ctx, runID)
			if err != nil {
				return grpcError(err)
			}
			if model.IsTerminalCheckRunStatus(run.GetStatus()) {
				return nil
			}
		case <-heartbeatC:
			if err := s.sendPersistedCheckLogs(ctx, runID, &lastSeq, stream); err != nil {
				return err
			}
			run, err = s.Checks.GetCheckRun(ctx, runID)
			if err != nil {
				return grpcError(err)
			}
			if model.IsTerminalCheckRunStatus(run.GetStatus()) {
				return nil
			}
			if err := stream.Send(&corev1.CheckRunLog{
				RunId:  runID,
				Stream: "heartbeat",
			}); err != nil {
				return grpcError(err)
			}
		}
	}
}

func (s *CheckService) sendPersistedCheckLogs(ctx context.Context, runID string, lastSeq *int64, stream checkRunLogStream) error {
	logs, err := s.Checks.ListCheckRunLogs(ctx, runID, *lastSeq)
	if err != nil {
		return grpcError(err)
	}
	for _, log := range logs {
		if log.GetSeq() <= *lastSeq {
			continue
		}
		if err := stream.Send(log); err != nil {
			return grpcError(err)
		}
		*lastSeq = log.GetSeq()
	}
	if len(logs) == 0 && s.Automations != nil {
		if cr, cerr := s.Checks.GetCheckRun(ctx, runID); cerr == nil && cr.GetAutomationRunId() != "" {
			if autoLogs, lerr := s.Automations.ListAutomationRunLogs(ctx, cr.GetAutomationRunId(), *lastSeq, 1000); lerr == nil {
				for _, al := range autoLogs {
					if al.Seq <= *lastSeq {
						continue
					}
					if err := stream.Send(&corev1.CheckRunLog{
						RunId:     runID,
						Seq:       al.Seq,
						Chunk:     al.Chunk,
						CreatedAt: formatTime(al.CreatedAt),
					}); err != nil {
						return grpcError(err)
					}
					*lastSeq = al.Seq
				}
			}
		}
	}
	return nil
}

func (s *CheckService) authorizedChangeset(ctx context.Context, subjectID, changesetID string, action authz.Action) (*corev1.Changeset, error) {
	cs, _, err := s.authorizedChangesetAndSlice(ctx, subjectID, changesetID, action)
	return cs, err
}

func (s *CheckService) authorizedChangesetAndSlice(ctx context.Context, subjectID, changesetID string, action authz.Action) (*corev1.Changeset, *corev1.Slice, error) {
	cs, err := s.Changesets.Get(ctx, changesetID)
	if err != nil {
		return nil, nil, grpcError(err)
	}
	if cs.GetAuthoringSlice() == nil {
		return nil, nil, status.Error(codes.FailedPrecondition, "changeset has no authoring slice")
	}
	slice, err := resolveAuthoringSlice(ctx, s.Slices, cs.GetAuthoringSlice(), action)
	if err != nil {
		return nil, nil, grpcError(err)
	}
	if err := authorize(ctx, s.Auth, subjectID, slice, action); err != nil {
		return nil, nil, err
	}
	return cs, slice, nil
}

type checkRunLogStream interface {
	Context() context.Context
	Send(*corev1.CheckRunLog) error
}
