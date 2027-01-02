package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RunnerService manages self-hosted workflow runners (Connect, StandbyPoll,
// ListRunners, RenameRunner, ExposeRunner, UnexposeRunner, SetRunnerLabels,
// GetRunnerStats, GetAccountRunnerPool, SetAccountRunnerPool, SetSliceRunnerPool).
type RunnerService struct {
	Auth          storage.AuthStore
	Slices        storage.SliceStore
	Runners       storage.RunnerStore
	Changesets    storage.ChangesetStore
	Repository    storage.RepositoryStore
	Workflows     storage.WorkflowV2Store
	Notifications storage.NotificationStore
	Releases      storage.ReleaseStore
	ObjectStore   ObjectStore

	hub               *runnerhub.Hub
	watch             *notification.WatchHub
	changesets        *ChangesetService
	workflowSvc       *WorkflowService
	workflowRunSvc    *WorkflowRunService
	engine            *WorkflowEngine
	serverAddr        string
	doorbell          *doorbell.Client
	onDemandRunners   map[string]bool
	gate              *activity.Gate
	bus               clusterbus.Bus
	leases            storage.LeaseCoordinator
	nodeID            string
	onCommitPublished func(targetRef string)

	cliUpdateMu        sync.RWMutex
	latestCLIVersion   string
	latestCLICheckedAt time.Time

	eventsConnsMu sync.Mutex
	eventsConns   map[*runnerhub.DaemonConn]struct{}

	standbyMu      sync.Mutex
	standbyDaemons map[string]standbyDaemonState

	runnerNotifyMu    sync.Mutex
	runnerNotifyState map[string]runnerNotifyRecord

	ringWG sync.WaitGroup
}

var _ corev1.RunnerServiceServer = (*RunnerService)(nil)

type runnerNotifyRecord struct {
	fingerprint string
	lastEmitAt  time.Time
}

const runnerHeartbeatNotifyThrottle = 30 * time.Second

const (
	workflowRunnerRuntime = "workflow"
	legacyAutoRuntime     = "automation"
	legacyCIRuntime       = "ci"
	eventsRunnerRuntime   = "events"
)

func isWorkflowRunnerRuntime(runtime string) bool {
	switch strings.ToLower(strings.TrimSpace(runtime)) {
	case "", workflowRunnerRuntime, legacyAutoRuntime, legacyCIRuntime:
		return true
	default:
		return false
	}
}

func isEventsOnlyRunnerRuntime(runtime string) bool {
	return strings.EqualFold(strings.TrimSpace(runtime), eventsRunnerRuntime)
}

func runnerStateFingerprint(r *corev1.Runner) string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(r.GetStatus()))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(r.GetVersion()))
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(r.GetDisplayName()))
	b.WriteByte('|')
	b.WriteString(strings.Join(r.GetLabels(), ","))
	if m := r.GetMetadata(); m != nil {
		fmt.Fprintf(&b, "|%s|%s|%s|%d|%d|%d|%t|%d|%s|%s|%s",
			m.GetOs(), m.GetArch(), m.GetOsVersion(),
			m.GetCpuCores(), m.GetMemoryBytes(),
			m.GetDiskFreeBytes()/(64<<20),
			m.GetAllowHostExec(), m.GetConcurrency(),
			strings.Join(m.GetContainerRuntimes(), ","),
			strings.Join(m.GetLabels(), ","),
			strings.Join(m.GetAgentHarnesses(), ","),
		)
		fmt.Fprintf(&b, "|%s|%d|%d|%d|%d",
			m.GetAgentSandbox(),
			m.GetCheckCacheMaxBytes(), m.GetCheckCacheUsedBytes(),
			m.GetBuilderCacheMaxBytes(), m.GetBuilderCacheUsedBytes(),
		)
	}
	return b.String()
}

// notifyRunnerUpdated fans out a "runner.updated" WatchHub signal to the
// runner's owning account and any account whose runner pool includes runnerID.
func (s *RunnerService) notifyRunnerUpdated(ctx context.Context, account, runnerID string) {
	if s == nil || s.watch == nil {
		return
	}
	runnerID = strings.TrimSpace(runnerID)
	if runnerID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	seen := make(map[string]struct{}, 2)
	emit := func(acct string) {
		acct = strings.ToLower(strings.TrimSpace(acct))
		if acct == "" {
			return
		}
		if _, dup := seen[acct]; dup {
			return
		}
		seen[acct] = struct{}{}
		s.watch.NotifyRunner(nctx, acct, runnerID, "runner.updated")
	}
	if strings.TrimSpace(account) != "" {
		emit(account)
	} else if s.Runners != nil {
		if r, err := s.Runners.GetRunner(nctx, runnerID); err == nil && r != nil {
			emit(r.GetAccount())
		}
	}
	if s.Runners != nil {
		if acctsByRunner, err := s.Runners.ListAccountsByRunnerPool(nctx, []string{runnerID}); err == nil {
			for _, acct := range acctsByRunner[runnerID] {
				emit(acct)
			}
		}
	}
}

func (s *RunnerService) notifyRunnerIfChanged(ctx context.Context, runner *corev1.Runner) {
	if s == nil || s.watch == nil || runner == nil || strings.TrimSpace(runner.GetId()) == "" {
		return
	}
	fp := runnerStateFingerprint(runner)
	now := time.Now()
	s.runnerNotifyMu.Lock()
	if s.runnerNotifyState == nil {
		s.runnerNotifyState = make(map[string]runnerNotifyRecord)
	}
	prev, seen := s.runnerNotifyState[runner.GetId()]
	shouldEmit := !seen || prev.fingerprint != fp || now.Sub(prev.lastEmitAt) >= runnerHeartbeatNotifyThrottle
	if shouldEmit {
		s.runnerNotifyState[runner.GetId()] = runnerNotifyRecord{fingerprint: fp, lastEmitAt: now}
	}
	s.runnerNotifyMu.Unlock()
	if shouldEmit {
		s.notifyRunnerUpdated(ctx, runner.GetAccount(), runner.GetId())
	}
}

func (s *RunnerService) activityGate() *activity.Gate {
	if s != nil && s.gate != nil {
		return s.gate
	}
	return activity.Default
}

// WaitDoorbellRings waits for in-flight background doorbell ring goroutines.
func (s *RunnerService) WaitDoorbellRings(ctx context.Context) {
	if s == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		s.ringWG.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// NotifyWorkflowRunReady assigns queued runner runs immediately to eligible connected
// runners on this replica, broadcasts to peer replicas via clusterbus, and wakes
// detached standby runners via Doorbell with accurate eligible_queued counts.
func (s *RunnerService) NotifyWorkflowRunReady(ctx context.Context, queued storage.WorkflowRunRecord) {
	if s == nil || strings.TrimSpace(queued.ID) == "" || strings.TrimSpace(queued.AccountID) == "" {
		return
	}
	account := strings.ToLower(strings.TrimSpace(queued.AccountID))
	assigned := s.tryAssignQueuedRunLocal(ctx, queued)
	if !assigned {
		s.wakeWorkflowRunners(ctx, queued)
		publishClusterSignal(ctx, s.bus, clusterbus.Signal{
			Kind:   clusterbus.KindWorkflowRunQueued,
			Target: account,
			Ref:    queued.ID,
		})
	}
}

// NotifyCancelWorkflowRun sends CancelAssignedRun to connected runners authorized
// for account on this replica and broadcasts to peer replicas.
func (s *RunnerService) NotifyCancelWorkflowRun(ctx context.Context, account, runID string, epoch int, reason string) {
	if s == nil || strings.TrimSpace(account) == "" || strings.TrimSpace(runID) == "" {
		return
	}
	account = strings.ToLower(strings.TrimSpace(account))
	s.deliverCancelWorkflowRunLocal(ctx, account, runID, epoch, reason)
	publishClusterSignal(ctx, s.bus, clusterbus.Signal{
		Kind:   clusterbus.KindWorkflowRunCancel,
		Target: account,
		Ref:    fmt.Sprintf("%s|%d|%s", runID, epoch, reason),
	})
}

// UntrackRun removes runID from any active connections of runnerID on this replica.
func (s *RunnerService) UntrackRun(runnerID, runID string) {
	if s == nil || s.hub == nil {
		return
	}
	s.hub.UntrackRun(runnerID, runID)
}

// defaultDrainingRunTTL is the safety deadline for keeping a canceled or stale
// run counted against a runner's local slot capacity when termination is not
// explicitly confirmed (e.g. a legacy runner that never sends a final update).
// Upgraded runners refresh draining slots on heartbeats while still executing
// and release them immediately on terminal RunUpdate or once omitted from
// ActiveRuns.
var defaultDrainingRunTTL = defaultDispatchTTL

func (s *RunnerService) deliverCancelWorkflowRunLocal(ctx context.Context, account, runID string, epoch int, reason string) {
	if s == nil || s.hub == nil {
		return
	}
	for _, rid := range s.hub.OnlineDaemonIDs() {
		for _, conn := range s.hub.Conns(rid) {
			conn.MarkRunDraining(runID, defaultDrainingRunTTL)
		}
	}
	s.sendToAccountRunners(ctx, account, &corev1.ServerMessage{
		Payload: &corev1.ServerMessage_CancelRun{
			CancelRun: &corev1.CancelAssignedRun{
				RunId:          runID,
				ExecutionEpoch: int32(epoch),
				Reason:         reason,
			},
		},
	})
}

// sendToAccountRunners delivers msg ONLY to connected runners authorized for account.
func (s *RunnerService) sendToAccountRunners(ctx context.Context, account string, msg *corev1.ServerMessage) {
	if s == nil || s.hub == nil || msg == nil || s.Runners == nil {
		return
	}
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return
	}
	onlineIDs := s.hub.OnlineDaemonIDs()
	if len(onlineIDs) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	runnersByID, err := s.Runners.GetRunnersByIDs(checkCtx, onlineIDs)
	if err != nil {
		return
	}
	owners, _ := s.Runners.RunnerSubjects(checkCtx, onlineIDs)
	for _, runnerID := range onlineIDs {
		runner := runnersByID[runnerID]
		if runner == nil {
			continue
		}
		enrolled, exposed := runnerAuthorizedForAccount(checkCtx, runner, account, s.Runners, s.Slices)
		authorized := enrolled || exposed
		if !authorized && s.Auth != nil {
			if ownerID := strings.TrimSpace(owners[runnerID]); ownerID != "" {
				if isAdmin, aerr := canAuthorizeAccount(checkCtx, s.Auth, ownerID, account, authz.ActionAdmin); aerr == nil && isAdmin {
					authorized = true
				}
			}
		}
		if !authorized {
			continue
		}
		for _, conn := range s.hub.Conns(runnerID) {
			conn.TrySend(msg)
		}
	}
}

func (s *RunnerService) tryAssignQueuedRunLocal(ctx context.Context, run storage.WorkflowRunRecord) bool {
	if s == nil || s.hub == nil || s.Runners == nil || s.Workflows == nil || run.ExecutionTarget != "runner" {
		return false
	}
	if run.SupersededByRunID != "" || (run.NextAttemptAt != nil && run.NextAttemptAt.After(time.Now().UTC())) {
		return false
	}
	onlineIDs := s.hub.OnlineDaemonIDs()
	if len(onlineIDs) == 0 {
		return false
	}
	runnersByID, err := s.Runners.GetRunnersByIDs(ctx, onlineIDs)
	if err != nil {
		return false
	}
	owners, _ := s.Runners.RunnerSubjects(ctx, onlineIDs)
	var wf workflowspec.CompiledWorkflow
	if inv, ierr := s.Workflows.GetInvocation(ctx, run.InvocationID); ierr == nil {
		if rev, rerr := s.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
			_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
		}
	}

	// Determine effective pool precedence: explicit slice runner pool overrides
	// account runner pool, which in turn prioritizes over general same-account runners.
	var slicePool []string
	if run.TargetSliceID != "" {
		slicePool, _, _ = s.Runners.GetSliceRunnerPool(ctx, run.TargetSliceID)
	}
	var acctPool []string
	if len(slicePool) == 0 && run.AccountID != "" {
		acctPool, _, _ = s.Runners.GetAccountRunnerPool(ctx, run.AccountID)
	}
	poolRank := map[string]int{}
	activePool := slicePool
	if len(activePool) == 0 {
		activePool = acctPool
	}
	for i, id := range activePool {
		poolRank[id] = i
	}

	type candidate struct {
		runner     *corev1.Runner
		conn       *runnerhub.DaemonConn
		inPool     bool
		rank       int
		activeRuns int
		freeSlots  int
	}
	var candidates []candidate
	for _, runnerID := range onlineIDs {
		runner := runnersByID[runnerID]
		if runner == nil {
			continue
		}
		rank, inPool := poolRank[runnerID]
		// When an explicit slice runner pool is configured, strictly require its
		// members. For TrustClassPool runs, an account runner pool also strictly
		// fences CI work away from non-pool self-hosted deploy runners.
		if len(slicePool) > 0 && !inPool {
			continue
		}
		if run.TrustClass == string(workflowspec.TrustClassPool) && len(activePool) > 0 && !inPool {
			continue
		}
		enrolled, exposed := runnerAuthorizedForAccount(ctx, runner, run.AccountID, s.Runners, s.Slices)
		if !inPool && !enrolled && !exposed {
			continue
		}
		if !runnerMatchesWorkflowRun(runner, owners[runnerID], run, wf) {
			continue
		}
		for _, conn := range s.hub.Conns(runnerID) {
			active := conn.RunCount()
			if conn.Capacity > 0 && active >= conn.Capacity {
				continue
			}
			free := 1
			if conn.Capacity > 0 {
				free = conn.Capacity - active
			}
			candidates = append(candidates, candidate{
				runner:     runner,
				conn:       conn,
				inPool:     inPool,
				rank:       rank,
				activeRuns: active,
				freeSlots:  free,
			})
		}
	}
	if len(candidates) == 0 {
		return false
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].inPool != candidates[j].inPool {
			return candidates[i].inPool
		}
		// Spread concurrent load across eligible runners by preferring lowest active
		// run count (and then highest free capacity, then explicit pool preference).
		if candidates[i].activeRuns != candidates[j].activeRuns {
			return candidates[i].activeRuns < candidates[j].activeRuns
		}
		if candidates[i].freeSlots != candidates[j].freeSlots {
			return candidates[i].freeSlots > candidates[j].freeSlots
		}
		if candidates[i].inPool && candidates[i].rank != candidates[j].rank {
			return candidates[i].rank < candidates[j].rank
		}
		return candidates[i].runner.GetId() < candidates[j].runner.GetId()
	})
	for _, c := range candidates {
		if s.claimAndPushRun(ctx, c.runner, c.conn, run, wf) {
			return true
		}
	}
	return false
}

// dispatchQueuedForRunner claims and pushes eligible queued runner runs to conn.
func (s *RunnerService) dispatchQueuedForRunner(ctx context.Context, runnerID string, conn *runnerhub.DaemonConn) {
	if s == nil || s.Runners == nil || s.Workflows == nil || conn == nil {
		return
	}
	runner, err := s.Runners.GetRunner(ctx, runnerID)
	if err != nil || runner == nil || isEventsOnlyRunnerRuntime(runner.GetRuntime()) {
		return
	}
	owner, _ := s.Runners.RunnerSubject(ctx, runnerID)
	runs, err := s.Workflows.ListClaimableRunnerRuns(ctx, 50)
	if err != nil {
		return
	}
	for _, run := range runs {
		select {
		case <-conn.Done:
			return
		default:
		}
		if conn.Capacity > 0 && conn.RunCount() >= conn.Capacity {
			return
		}
		enrolled, exposed := runnerAuthorizedForAccount(ctx, runner, run.AccountID, s.Runners, s.Slices)
		if !enrolled && !exposed {
			continue
		}
		// Enforce slice/account CI pool fencing for TrustClassPool runs so pool
		// checks never spill onto non-pool self-hosted deploy runners.
		if run.TrustClass == string(workflowspec.TrustClassPool) {
			var activePool []string
			if run.TargetSliceID != "" {
				activePool, _, _ = s.Runners.GetSliceRunnerPool(ctx, run.TargetSliceID)
			}
			if len(activePool) == 0 && run.AccountID != "" {
				activePool, _, _ = s.Runners.GetAccountRunnerPool(ctx, run.AccountID)
			}
			if len(activePool) > 0 {
				inPool := false
				for _, id := range activePool {
					if id == runnerID {
						inPool = true
						break
					}
				}
				if !inPool {
					continue
				}
			}
		}
		var wf workflowspec.CompiledWorkflow
		if inv, ierr := s.Workflows.GetInvocation(ctx, run.InvocationID); ierr == nil {
			if rev, rerr := s.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
				_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
			}
		}
		if !runnerMatchesWorkflowRun(runner, owner, run, wf) {
			continue
		}
		s.claimAndPushRun(ctx, runner, conn, run, wf)
	}
}

func (s *RunnerService) claimAndPushRun(ctx context.Context, runner *corev1.Runner, conn *runnerhub.DaemonConn, run storage.WorkflowRunRecord, wf workflowspec.CompiledWorkflow) bool {
	if !conn.TryReserveRun(run.ID) {
		return false
	}
	leaseID, _ := objectid.RandomID("wls")
	execTimeout := workflowRunExecutionTimeout(wf, run.StepKey)
	wakeDur := defaultDispatchTTL
	if execTimeout > 0 && execTimeout < wakeDur {
		wakeDur = execTimeout
	}
	wakeAt := time.Now().UTC().Add(wakeDur)
	var pendingSeq int64
	if s.engine != nil {
		pendingSeq, _ = s.engine.preArmAlarm(ctx, wakeAt)
	}
	claimed, lease, err := s.Workflows.ClaimRunnerRun(ctx, run.ID, runner.GetId(), conn.Instance, leaseID, pendingSeq, defaultDispatchTTL, defaultRunnerLeaseTTL)
	if s.engine != nil {
		s.engine.resolveAlarm(ctx, pendingSeq, err == nil, wakeAt)
	}
	if errors.Is(err, storage.ErrFenceAborted) && s.engine != nil {
		// Coordinator sequence fell behind persisted scheduler_alarm_claims / watermark
		// (e.g., after replica restart or Doorbell DO recreation); re-seed from DB and retry once.
		s.engine.reseedAlarms(ctx)
		pendingSeq, _ = s.engine.preArmAlarm(ctx, wakeAt)
		claimed, lease, err = s.Workflows.ClaimRunnerRun(ctx, run.ID, runner.GetId(), conn.Instance, leaseID, pendingSeq, defaultDispatchTTL, defaultRunnerLeaseTTL)
		s.engine.resolveAlarm(ctx, pendingSeq, err == nil, wakeAt)
	}
	if err != nil {
		if !errors.Is(err, storage.ErrConflict) {
			slog.WarnContext(ctx, "claim runner run failed", "run_id", run.ID, "runner_id", runner.GetId(), "pending_seq", pendingSeq, "error", err)
		}
		conn.UntrackRun(run.ID)
		return false
	}

	// Reset the run deadline to started_at + execution timeout so queue wait time
	// never eats into the workflow's execution budget.
	startedAt := time.Now().UTC()
	if claimed.StartedAt != nil && !claimed.StartedAt.IsZero() {
		startedAt = claimed.StartedAt.UTC()
	}
	execDeadline := startedAt.Add(execTimeout)
	if derr := s.Workflows.SetRunDeadline(ctx, claimed.ID, claimed.ExecutionEpoch, &execDeadline); derr == nil {
		claimed.Deadline = &execDeadline
	}

	inv, _ := s.Workflows.GetInvocation(ctx, claimed.InvocationID)
	var runToken string
	if s.workflowRunSvc != nil {
		runToken, _, _ = s.workflowRunSvc.mintRunTokenFor(claimed, inv, wf)
	}
	assignment, aerr := s.buildRunnerAssignment(ctx, runner, claimed, inv, wf, lease, runToken)
	if aerr != nil {
		slog.WarnContext(ctx, "build runner assignment failed", "run_id", claimed.ID, "workflow_id", claimed.WorkflowID, "runner_id", runner.GetId(), "error", aerr)
		conn.UntrackRun(claimed.ID)
		reason := "assignment_error"
		if errors.Is(aerr, errWorkflowSecretConfig) {
			reason = "config_error"
		}
		_ = s.Workflows.SetRunFailureDetails(ctx, claimed.ID, claimed.ExecutionEpoch, aerr.Error(), 0, "")
		_, _ = s.Workflows.FinishRunAndPromoteStaged(ctx, claimed.ID, claimed.ExecutionEpoch, "infra_error", reason, nil)
		if s.engine != nil {
			if done, gerr := s.Workflows.GetRun(ctx, claimed.ID); gerr == nil {
				s.engine.OnRunFinalized(ctx, done)
			}
		}
		return false
	}
	if !conn.TrySend(&corev1.ServerMessage{
		Payload: &corev1.ServerMessage_AssignRuns{
			AssignRuns: &corev1.AssignRuns{
				ServerAddr: s.serverAddr,
				Runs:       []*corev1.WorkflowRunAssignment{assignment},
			},
		},
	}) {
		conn.UntrackRun(claimed.ID)
		if expired, err := s.Workflows.ExpireStaleLease(ctx, claimed.ID, claimed.ExecutionEpoch, "runner_send_queue_full"); err == nil && expired && s.engine != nil {
			if done, gerr := s.Workflows.GetRun(ctx, claimed.ID); gerr == nil {
				s.engine.OnRunFinalized(ctx, done)
			}
		}
		return false
	}
	if s.engine != nil {
		s.engine.notifyRunUpdated(ctx, claimed)
	}
	if s.watch != nil && runner.GetAccount() != "" {
		s.watch.NotifyRunner(ctx, runner.GetAccount(), runner.GetId(), "runner.updated")
	}
	return true
}

func (s *RunnerService) buildRunnerAssignment(
	ctx context.Context,
	runner *corev1.Runner,
	run storage.WorkflowRunRecord,
	inv storage.WorkflowInvocationRecord,
	wf workflowspec.CompiledWorkflow,
	lease storage.WorkflowLeaseRecord,
	runToken string,
) (*corev1.WorkflowRunAssignment, error) {
	wf = effectiveWorkflowForRun(wf, run)
	a := &corev1.WorkflowRunAssignment{
		RunId:          run.ID,
		ExecutionEpoch: int32(run.ExecutionEpoch),
		LeaseId:        lease.LeaseID,
		RunToken:       runToken,
		Account:        run.AccountID,
		WorkflowId:     run.WorkflowID,
		Folder:         run.Folder,
		Action:         run.Action,
		ChangesetId:    run.ChangesetID,
		PatchsetId:     run.PatchsetID,
		CommitId:       firstNonEmptyString(run.PinnedCommitID, run.CommitID, run.DefinitionCommitID),
		SliceId:        run.TargetSliceID,
		Egress:         string(wf.Egress),
		AllowedNetwork: append([]string(nil), wf.Network...),
		Network:        wf.Egress != workflowspec.EgressOffline,
		TimeoutMs:      wf.TimeoutMS,
	}
	if run.TargetSliceHandle != "" {
		if acct, slug, ok := strings.Cut(run.TargetSliceHandle, "/"); ok {
			a.Slice = &corev1.SliceRef{Account: acct, Slice: slug}
		}
	}
	if strings.TrimSpace(run.CheckoutPrefixesJSON) != "" {
		var prefs []string
		if json.Unmarshal([]byte(run.CheckoutPrefixesJSON), &prefs) == nil {
			a.CheckoutPrefixes = prefs
			if len(prefs) > 0 {
				a.CheckoutLayout = "account_relative"
			}
		}
	}
	if ev, err := s.Workflows.GetWorkflowEvent(ctx, run.EventID); err == nil {
		a.EventJson = ev.PayloadJSON
	}
	if run.ChangesetID != "" && s.Changesets != nil {
		if cs, err := s.Changesets.Get(ctx, run.ChangesetID); err == nil && cs != nil {
			if a.Slice == nil {
				a.Slice = cs.GetAuthoringSlice()
			}
			for _, ps := range cs.GetPatchsets() {
				if ps != nil && ps.GetId() == run.PatchsetID {
					a.ResultTreeId = ps.GetResultTreeId()
					break
				}
			}
		}
	}

	env := map[string]string{}
	if strings.TrimSpace(run.InputsJSON) != "" {
		var runInputs map[string]string
		if json.Unmarshal([]byte(run.InputsJSON), &runInputs) == nil {
			for k, v := range runInputs {
				key := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(k), "-", "_"))
				if key != "" {
					env["INPUT_"+key] = v
				}
			}
		}
	}
	if wf.Bash != nil {
		a.Command = wf.Bash.Run
		if strings.TrimSpace(a.Command) == "" && strings.TrimSpace(wf.Bash.Script) != "" && s.Repository != nil && s.ObjectStore != nil {
			treeFiles := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
			if wf.TemplateTreeID != "" && wf.TemplateSourceFolder != "" {
				candidate := path.Clean(path.Join(wf.TemplateSourceFolder, wf.Bash.Script))
				if data, rerr := treeFiles.ReadFile(ctx, wf.TemplateTreeID, candidate); rerr == nil {
					a.Command = string(data)
				}
			}
			if strings.TrimSpace(a.Command) == "" {
				defCommit := firstNonEmptyString(run.DefinitionCommitID, run.CommitID)
				if defCommit != "" {
					if treeID, terr := s.Repository.RootTreeForCommit(ctx, defCommit); terr == nil && treeID != "" {
						for _, candidate := range []string{
							path.Clean(path.Join(run.Folder, ".gitslice", wf.Bash.Script)),
							path.Clean(path.Join(run.Folder, wf.Bash.Script)),
						} {
							if data, rerr := treeFiles.ReadFile(ctx, treeID, candidate); rerr == nil {
								a.Command = string(data)
								break
							}
						}
					}
				}
			}
		}
		a.Checkout = wf.Bash.Checkout
		a.WorkingDir = wf.Bash.WorkingDir
		a.HostExec = wf.RunsOn != nil && wf.RunsOn.HostExec
		if a.HostExec {
			a.Command = wrapBashShebangCommand(a.Command)
		}
		a.Cache = append([]string(nil), wf.Bash.WarmCaches...)
		for k, v := range wf.Bash.Env {
			env[k] = v
		}
		if wf.Bash.Container != nil {
			a.Image = wf.Bash.Container.Image
			a.Setup = append([]string(nil), wf.Bash.Container.Setup...)
			a.Memory = wf.Bash.Container.Memory
			a.Cpus = wf.Bash.Container.CPUs
			if wf.Bash.Container.Build != nil {
				a.Build = &corev1.RunImageBuild{
					ContextDir: resolveAssignmentBuildContext(run, a.CheckoutLayout, wf.Bash.Container.Build.Context),
					Dockerfile: wf.Bash.Container.Build.Dockerfile,
					Inputs:     append([]string(nil), wf.Bash.Container.Build.Inputs...),
					TimeoutMs:  wf.Bash.Container.Build.TimeoutMS,
				}
			}
			for _, svc := range wf.Bash.Container.ResolvedServices {
				a.Services = append(a.Services, &corev1.RunServiceContainer{
					Name:           svc.Name,
					Image:          svc.Image,
					Env:            svc.Env,
					Ready:          svc.Ready,
					ReadyTimeoutMs: svc.ReadyTimeoutMS,
					Memory:         svc.Memory,
				})
			}
		}
	}

	if wf.Agent != nil {
		for k, v := range wf.Agent.Env {
			env[k] = v
		}
	}

	// Inject authorized secrets into env (marking secret_env for redaction).
	if canInjectRunSecrets(ctx, s.Workflows, inv, run) && (len(wf.Secrets) > 0 || len(wf.SecretBindings) > 0) {
		injected, names, serr := resolveAuthorizedRunSecrets(ctx, s.Slices, wf, run.Folder)
		if serr != nil {
			return nil, serr
		}
		for _, k := range names {
			env[k] = injected[k]
			a.SecretEnv = append(a.SecretEnv, k)
		}
	}
	a.ConfidentialCache = len(a.SecretEnv) > 0 || len(wf.Reveal) > 0
	a.Env = env

	// Attach CapturePaths for hot-file `merge: regenerate` runs.
	if run.ChangesetID != "" && run.PatchsetID != "" && s.Changesets != nil && s.Repository != nil && s.ObjectStore != nil {
		if cs, cerr := s.Changesets.Get(ctx, run.ChangesetID); cerr == nil && cs != nil {
			var ps *corev1.Patchset
			for _, cand := range cs.GetPatchsets() {
				if cand != nil && cand.GetId() == run.PatchsetID {
					ps = cand
					break
				}
			}
			if ps != nil {
				if mergeEval, merr := evaluateMergedPatchsetRules(ctx, s.Repository, s.ObjectStore, cs, ps); merr == nil && len(mergeEval.RegenerateByCheck) > 0 {
					var capPaths []string
					seen := map[string]bool{}
					acctPrefix := "/" + strings.TrimPrefix(strings.TrimSpace(run.AccountID), "/") + "/"
					addCap := func(key string) {
						for _, p := range mergeEval.RegenerateByCheck[key] {
							rel := strings.TrimPrefix(p, acctPrefix)
							rel = strings.TrimPrefix(rel, "/")
							if rel != "" && !seen[rel] {
								seen[rel] = true
								capPaths = append(capPaths, rel)
							}
						}
					}
					addCap(run.WorkflowID)
					addCap(wf.LocalName)
					for _, chk := range wf.Checks {
						addCap(chk.Key)
						addCap(chk.LocalName)
					}
					if len(capPaths) > 0 {
						sort.Strings(capPaths)
						a.CapturePaths = capPaths
					}
				}
			}
		}
	}

	// Populate BYOA agent assignment + mint ephemeral slice-scoped API key.
	if wf.ExecutorKind == workflowspec.ExecutorAgent && wf.Agent != nil {
		promptText := wf.Agent.Prompt
		if strings.TrimSpace(promptText) == "" && strings.TrimSpace(wf.Agent.PromptFile) != "" && s.Repository != nil && s.ObjectStore != nil {
			defCommit := firstNonEmptyString(run.DefinitionCommitID, run.CommitID)
			if defCommit != "" {
				if treeID, terr := s.Repository.RootTreeForCommit(ctx, defCommit); terr == nil && treeID != "" {
					treeFiles := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
					for _, candidate := range []string{
						path.Clean(path.Join(run.Folder, wf.Agent.PromptFile)),
						path.Clean(path.Join(run.Folder, ".gitslice", wf.Agent.PromptFile)),
					} {
						if data, rerr := treeFiles.ReadFile(ctx, treeID, candidate); rerr == nil {
							promptText = string(data)
							break
						}
					}
				}
			}
		}
		agentAssign := &corev1.RunnerAgentAssignment{
			Harness:       wf.Agent.Harness,
			Model:         wf.Agent.Model,
			Slice:         firstNonEmptyString(run.TargetSliceHandle, wf.Slice),
			Role:          wf.Agent.Role,
			WritePaths:    append([]string(nil), wf.Agent.WritePaths...),
			AllowedTools:  append([]string(nil), wf.Agent.AllowedTools...),
			MaxChangesets: int32(wf.Agent.MaxChangesets),
			MaxTurns:      int32(wf.Agent.MaxTurns),
			Prompt:        promptText,
		}
		if s.Auth != nil {
			var runnerID, mintActorID string
			if runner != nil && strings.TrimSpace(runner.GetId()) != "" {
				runnerID = strings.TrimSpace(runner.GetId())
				if s.Runners != nil {
					if owner, oerr := s.Runners.RunnerSubject(ctx, runnerID); oerr == nil && strings.TrimSpace(owner) != "" {
						mintActorID = strings.TrimSpace(owner)
					}
				}
			}
			isRealSubject := func(id string) bool {
				id = strings.TrimSpace(id)
				return id != "" && !strings.HasPrefix(id, "system:") && !strings.HasPrefix(id, workflowActorPrefix)
			}
			if mintActorID == "" && isRealSubject(run.TriggeredBy) {
				mintActorID = strings.TrimSpace(run.TriggeredBy)
			}
			if mintActorID == "" {
				return nil, fmt.Errorf("mint ephemeral agent API key: cannot resolve actor subject for runner %q (triggered_by=%q)", runnerID, run.TriggeredBy)
			}
			var delegatorSubjectID string
			if isRealSubject(run.TriggeredBy) {
				delegatorSubjectID = strings.TrimSpace(run.TriggeredBy)
			}
			var sliceIDs []string
			if run.TargetSliceID != "" {
				sliceIDs = []string{run.TargetSliceID}
			} else if agentAssign.Slice != "" && s.Slices != nil {
				if acct, slug, ok := strings.Cut(strings.TrimSpace(agentAssign.Slice), "/"); ok {
					if sl, serr := s.Slices.Resolve(ctx, &corev1.SliceRef{Account: acct, Slice: slug}); serr == nil && sl != nil && sl.GetId() != "" {
						sliceIDs = []string{sl.GetId()}
					}
				}
			}
			writePathGlobs, wperr := normalizeAgentWritePathGlobs(run, wf.Agent.WritePaths)
			if wperr != nil {
				return nil, fmt.Errorf("mint ephemeral agent API key: %w", wperr)
			}
			role := strings.ToLower(strings.TrimSpace(wf.Agent.Role))
			if role == "" || role == "admin" {
				role = "writer"
			}
			timeout := time.Duration(wf.TimeoutMS) * time.Millisecond
			if timeout <= 0 {
				timeout = 20 * time.Minute
			}
			attestedModel := strings.TrimSpace(wf.Agent.Model)
			attestedModelFamily := model.NormalizeModelFamily(attestedModel)
			// Mint with a clean server context so an incoming runner API key principal
			// on Connect never conflicts with or attenuates the target actor key.
			mintCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			key, secret, agentSubjID, agentAcct, kerr := s.Auth.CreateAPIKey(mintCtx, storage.CreateAPIKeyInput{
				ActorID:             mintActorID,
				Name:                "wf-" + run.ID,
				MaxRole:             role,
				Purpose:             workflowActorPrefix + run.ID,
				DelegatorSubjectID:  delegatorSubjectID,
				DaemonID:            runnerID,
				ExpiresAt:           time.Now().UTC().Add(timeout + 5*time.Minute),
				HasSliceScope:       len(sliceIDs) > 0,
				SliceIDs:            sliceIDs,
				WritePathGlobs:      writePathGlobs,
				MaxChangesets:       int32(wf.Agent.MaxChangesets),
				AttestedModel:       attestedModel,
				AttestedModelFamily: attestedModelFamily,
			})
			cancel()
			if kerr != nil || strings.TrimSpace(secret) == "" {
				return nil, fmt.Errorf("mint ephemeral agent API key for actor %s: %w", mintActorID, kerr)
			}
			agentAssign.EphemeralToken = secret
			agentAssign.EphemeralSubjectId = agentSubjID
			// CreateAPIKey above was called with AgentAccount="" (minting on mintActorID
			// directly, whether human or agent). Persist "" so RevokeAPIKey targets the
			// same subject rather than requiring an agent-only personal account lookup.
			_ = agentAcct
			stateBytes, _ := json.Marshal(map[string]string{
				"ephemeral_key_id":           key.ID,
				"ephemeral_actor_subject_id": mintActorID,
				"ephemeral_agent_account":    "",
			})
			_ = s.Workflows.SetRunState(ctx, run.ID, run.ExecutionEpoch, string(stateBytes))
		}
		a.Agent = agentAssign
	}
	return a, nil
}

func normalizeAgentWritePathGlobs(run storage.WorkflowRunRecord, rawPaths []string) ([]string, error) {
	var boundPrefixes []string
	if strings.TrimSpace(run.CheckoutPrefixesJSON) != "" {
		_ = json.Unmarshal([]byte(run.CheckoutPrefixesJSON), &boundPrefixes)
	}
	isSliceBound := len(boundPrefixes) > 0 || strings.TrimSpace(run.TargetSliceID) != ""
	folderPrefix := "/" + strings.Trim(path.Clean("/"+strings.TrimLeft(strings.TrimSpace(run.Folder), "/")), "/")
	accountPrefix := "/" + strings.Trim(strings.TrimSpace(run.AccountID), "/")

	if len(rawPaths) == 0 {
		if len(boundPrefixes) == 0 {
			return nil, nil
		}
		out := make([]string, 0, len(boundPrefixes))
		for _, p := range boundPrefixes {
			p = strings.TrimRight(strings.TrimSpace(p), "/")
			if p != "" {
				out = append(out, p+"/**")
			}
		}
		return out, nil
	}

	out := make([]string, 0, len(rawPaths))
	for _, wp := range rawPaths {
		wp = strings.TrimSpace(wp)
		if wp == "" {
			continue
		}
		if strings.Contains(wp, "..") || strings.ContainsRune(wp, '\\') {
			return nil, fmt.Errorf("agent.write_paths entry %q is invalid", wp)
		}
		if !strings.HasPrefix(wp, "/") {
			if isSliceBound || folderPrefix == "/" || folderPrefix == accountPrefix {
				wp = accountPrefix + "/" + strings.TrimLeft(wp, "/")
			} else {
				wp = folderPrefix + "/" + strings.TrimLeft(wp, "/")
			}
		} else {
			wp = path.Clean(wp)
		}
		out = append(out, wp)
	}
	return out, nil
}

func wrapBashShebangCommand(cmd string) string {
	firstLine, _, _ := strings.Cut(cmd, "\n")
	firstLine = strings.TrimSpace(firstLine)
	if !strings.HasPrefix(firstLine, "#!") || !strings.Contains(firstLine, "bash") {
		return cmd
	}
	delim := "__GITSLICE_BASH_SCRIPT_EOF__"
	for strings.Contains(cmd, delim) {
		delim += "_X"
	}
	if !strings.HasSuffix(cmd, "\n") {
		cmd += "\n"
	}
	return "exec bash -s <<'" + delim + "'\n" + cmd + delim + "\n"
}

func resolveAssignmentBuildContext(run storage.WorkflowRunRecord, checkoutLayout, rawContext string) string {
	ctxDir := strings.TrimSpace(rawContext)
	if strings.EqualFold(strings.TrimSpace(checkoutLayout), "account_relative") {
		if ctxDir == "" || ctxDir == "." {
			return "/"
		}
		if !strings.HasPrefix(ctxDir, "/") {
			return "/" + strings.TrimPrefix(path.Clean(ctxDir), "/")
		}
		return path.Clean(ctxDir)
	}
	folderRel := ""
	if folder := strings.TrimSpace(run.Folder); folder != "" {
		acct := strings.Trim(strings.TrimSpace(run.AccountID), "/")
		trimmed := strings.TrimPrefix(folder, "/")
		if acct != "" {
			trimmed = strings.TrimPrefix(trimmed, acct)
			trimmed = strings.TrimPrefix(trimmed, "/")
		}
		if trimmed != "" && trimmed != "." {
			folderRel = path.Clean(trimmed)
		}
	}
	switch {
	case ctxDir == "" || ctxDir == ".":
		if folderRel == "" {
			return "/"
		}
		return "/" + folderRel
	case strings.HasPrefix(ctxDir, "/"):
		return path.Clean(ctxDir)
	case folderRel != "":
		return "/" + path.Clean(path.Join(folderRel, ctxDir))
	default:
		return "/" + strings.TrimPrefix(path.Clean(ctxDir), "/")
	}
}

// runnerAccountForSubject attributes a connecting runner to the caller's personal
// account when they have one, or to the single account they administer.
func (s *RunnerService) runnerAccountForSubject(ctx context.Context, subjectID string) (string, error) {
	if s.Auth == nil {
		return "", nil
	}
	if personal := newSubjectDirectory(s.Auth).bestEffortUsername(ctx, subjectID); personal != "" {
		return personal, nil
	}
	accounts, err := s.Auth.ListSubjectAccountSlugs(ctx, subjectID)
	if err != nil {
		return "", grpcError(err)
	}
	var adminAccounts []string
	for _, raw := range accounts {
		acct := strings.TrimSpace(raw)
		if acct == "" {
			continue
		}
		ok, err := canAuthorizeAccount(ctx, s.Auth, subjectID, acct, authz.ActionAdmin)
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		if kind, err := s.Auth.AccountKind(ctx, acct); err == nil && kind == "personal" {
			return acct, nil
		}
		adminAccounts = append(adminAccounts, acct)
	}
	if len(adminAccounts) == 1 {
		return adminAccounts[0], nil
	}
	return "", status.Error(codes.PermissionDenied, "runner registration requires a personal account or an unambiguous administered account")
}
