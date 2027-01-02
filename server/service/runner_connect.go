package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	runnerPingInterval          = 20 * time.Second
	idleRunnerStatusEvery       = time.Hour
	runnerConnLeaseTTL          = idleRunnerStatusEvery + storage.DaemonStaleAfter
	runnerConnBusyRenewEvery    = 15 * time.Minute
	maxRunnerReportedActiveRuns = 256
)

func boundedReportedActiveRuns(runs []*corev1.ActiveRunnerRun, capacity int) []*corev1.ActiveRunnerRun {
	limit := maxRunnerReportedActiveRuns
	if capacity > 0 && capacity*4 > limit {
		limit = capacity * 4
	}
	if len(runs) <= limit {
		return runs
	}
	return runs[:limit]
}

func (s *RunnerService) runnerConnLeaseOwner() string {
	return storage.FormatLeaseOwner(s.nodeID, "conn")
}

// Connect is the runner's unified bidirectional channel for registration,
// sequenced workflow run execution, cancellation, CLI auto-upgrade notices,
// and real-time WatchEvents relay.
func (s *RunnerService) Connect(stream corev1.RunnerService_ConnectServer) error {
	ctx := stream.Context()
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return err
	}
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "register message is required")
	}
	if err != nil {
		return grpcError(err)
	}
	reg := first.GetRegister()
	if reg == nil {
		return status.Error(codes.InvalidArgument, "first message must be register")
	}

	account, err := s.runnerAccountForSubject(ctx, subjectID)
	if err != nil {
		return err
	}
	runner, err := s.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: subjectID,
		Account:   account,
		Name:      reg.GetName(),
		Runtime:   reg.GetRuntime(),
		Version:   reg.GetVersion(),
		Metadata:  mergeRunnerMetadata(reg.GetMetadata(), reg.GetContainerRuntimes(), reg.GetAllowHostExec(), reg.GetConcurrency()),
	})
	if err != nil {
		return grpcError(err)
	}
	s.notifyRunnerUpdated(ctx, account, runner.GetId())

	eventsOnly := isEventsOnlyRunnerRuntime(reg.GetRuntime())
	capacity := int(max(reg.GetConcurrency(), 0))
	instanceKey := storage.InstanceKey(runner.GetId(), reg.GetInstanceId())

	activeRunEpochs := map[string]int{}
	var activeMu sync.Mutex
	trackActiveEpoch := func(runID string, epoch int) {
		if runID == "" || epoch <= 0 {
			return
		}
		activeMu.Lock()
		activeRunEpochs[runID] = epoch
		activeMu.Unlock()
	}
	untrackActiveEpoch := func(runID string) {
		activeMu.Lock()
		delete(activeRunEpochs, runID)
		activeMu.Unlock()
	}

	var staleCancels []*corev1.CancelAssignedRun
	var conn *runnerhub.DaemonConn
	if eventsOnly {
		conn = &runnerhub.DaemonConn{
			DaemonID: runner.GetId(),
			Instance: instanceKey,
			Send:     make(chan *corev1.ServerMessage, 64),
			Done:     make(chan struct{}),
		}
		s.registerEventsConn(conn)
	} else {
		restoredRunIDs, drainingRunIDs, restoredEpochs, cancels := s.reconcileRunnerActiveLeasesOnConnect(ctx, runner.GetId(), instanceKey, reg)
		staleCancels = cancels
		for runID, epoch := range restoredEpochs {
			activeRunEpochs[runID] = epoch
		}
		// Pre-populate restored in-flight and draining runs atomically before
		// publishing conn to the hub so concurrent dispatchers immediately see
		// occupied slots until termination is confirmed.
		conn = s.hub.RegisterDaemonWithRunStates(runner.GetId(), instanceKey, capacity, restoredRunIDs, drainingRunIDs, defaultDrainingRunTTL, reg.GetActiveRunsReported())
		s.untrackStandbyDaemon(runner.GetId())
	}

	var lastConnLeaseAt time.Time
	if s.leases != nil && !eventsOnly {
		_, _ = s.leases.TryAcquireLease(ctx, storage.DaemonConnLeaseName(runner.GetId()), s.runnerConnLeaseOwner(), runnerConnLeaseTTL)
		lastConnLeaseAt = time.Now()
	}

	detached := false
	lastSeenByThisConn := runner.GetLastSeenAt()
	defer func() {
		if eventsOnly {
			s.unregisterEventsConn(conn)
			close(conn.Done)
		} else {
			_ = s.hub.UnregisterDaemon(conn)
		}
		background := context.WithoutCancel(ctx)
		if !eventsOnly && len(s.hub.Conns(runner.GetId())) == 0 && s.leases != nil {
			relCtx, cancel := context.WithTimeout(background, 3*time.Second)
			_ = s.leases.ReleaseLease(relCtx, storage.DaemonConnLeaseName(runner.GetId()), s.runnerConnLeaseOwner())
			cancel()
		}
		if !detached && (eventsOnly || len(s.hub.Conns(runner.GetId())) == 0) {
			shouldMarkOffline := true
			if current, gerr := s.Runners.GetRunner(background, runner.GetId()); gerr == nil && runnerSeenAfter(current.GetLastSeenAt(), lastSeenByThisConn) {
				shouldMarkOffline = false
			}
			if shouldMarkOffline {
				if serr := s.Runners.SetRunnerStatus(background, runner.GetId(), "offline"); serr == nil {
					s.notifyRunnerUpdated(background, account, runner.GetId())
				}
			}
		}
	}()

	if err := stream.Send(&corev1.ServerMessage{
		Payload: &corev1.ServerMessage_Registered{
			Registered: &corev1.RunnerRegistered{
				RunnerId:         runner.GetId(),
				LatestCliVersion: s.LatestCLIVersion(ctx),
			},
		},
	}); err != nil {
		return grpcError(err)
	}

	// Dedicated writer goroutine (pings keep proxy streams warm).
	go func() {
		ping := time.NewTicker(runnerPingInterval)
		defer ping.Stop()
		for {
			select {
			case msg := <-conn.Send:
				if err := stream.Send(msg); err != nil {
					return
				}
			case <-ping.C:
				if err := stream.Send(&corev1.ServerMessage{Payload: &corev1.ServerMessage_Ping{Ping: &corev1.Ping{}}}); err != nil {
					return
				}
			case <-conn.Done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	if !eventsOnly {
		for _, cancelMsg := range staleCancels {
			conn.TrySend(&corev1.ServerMessage{
				Payload: &corev1.ServerMessage_CancelRun{CancelRun: cancelMsg},
			})
		}
		if conn.Capacity <= 0 || conn.RunCount() < conn.Capacity {
			go func() {
				s.dispatchQueuedForRunner(ctx, runner.GetId(), conn)
			}()
		}
	}

	var eventSubCancel context.CancelFunc
	var eventSubDone chan struct{}
	var eventCursorMu sync.Mutex
	var lastEventCursor string
	var inboxSubActive bool
	getLastCursor := func() string {
		eventCursorMu.Lock()
		c := lastEventCursor
		eventCursorMu.Unlock()
		return c
	}
	setLastCursor := func(c string) {
		if c == "" {
			return
		}
		eventCursorMu.Lock()
		lastEventCursor = c
		eventCursorMu.Unlock()
	}
	stopEventSub := func() {
		if eventSubCancel != nil {
			eventSubCancel()
			eventSubCancel = nil
		}
		if eventSubDone != nil {
			<-eventSubDone
			eventSubDone = nil
		}
	}
	defer stopEventSub()

	var idleStatusAt time.Time
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return grpcError(err)
		}
		if msg.GetHeartbeat() == nil {
			s.activityGate().Begin()()
		}
		switch p := msg.Payload.(type) {
		case *corev1.RunnerMessage_Heartbeat:
			hb := p.Heartbeat
			if !conn.HasRuns() && len(hb.GetActiveRuns()) == 0 && s.gate != nil && !s.gate.Awake() {
				continue
			}
			now := time.Now()
			var epochsSnapshot map[string]int
			if hb != nil && hb.GetActiveRunsReported() {
				bounded := boundedReportedActiveRuns(hb.GetActiveRuns(), conn.Capacity)
				reported := make(map[string]int, len(bounded))
				reportedActive := make(map[string]struct{}, len(bounded))
				for _, ar := range bounded {
					rid := strings.TrimSpace(ar.GetRunId())
					ep := int(ar.GetExecutionEpoch())
					if rid == "" || ep <= 0 {
						continue
					}
					if _, dup := reportedActive[rid]; dup {
						continue
					}
					run, owned := s.verifyRunnerOwnsRun(ctx, runner.GetId(), rid)
					if !owned {
						conn.UntrackRun(rid)
						untrackActiveEpoch(rid)
						continue
					}
					reportedActive[rid] = struct{}{}
					if run.Phase == "completed" || (run.ExecutionEpoch > 0 && run.ExecutionEpoch != ep) {
						untrackActiveEpoch(rid)
						conn.TrackDrainingRun(rid, defaultDrainingRunTTL)
						conn.TrySend(&corev1.ServerMessage{
							Payload: &corev1.ServerMessage_CancelRun{
								CancelRun: &corev1.CancelAssignedRun{
									RunId:          rid,
									ExecutionEpoch: int32(ep),
									Reason:         firstNonEmptyString(strings.TrimSpace(run.Reason), "canceled"),
								},
							},
						})
						continue
					}
					reported[rid] = ep
					conn.TrackRun(rid)
					trackActiveEpoch(rid, ep)
				}
				conn.ReconcileDrainingRuns(reportedActive)
				epochsSnapshot = reported
			} else {
				activeMu.Lock()
				epochsSnapshot = make(map[string]int, len(activeRunEpochs))
				for k, v := range activeRunEpochs {
					epochsSnapshot[k] = v
				}
				activeMu.Unlock()
			}
			nextIdleAt, staleRuns := s.runnerHeartbeat(ctx, runner.GetId(), conn, epochsSnapshot, idleStatusAt, now)
			for _, staleRunID := range staleRuns {
				untrackActiveEpoch(staleRunID)
				if hb != nil && hb.GetActiveRunsReported() {
					if ep, ok := epochsSnapshot[staleRunID]; ok {
						conn.TrackDrainingRun(staleRunID, defaultDrainingRunTTL)
						conn.TrySend(&corev1.ServerMessage{
							Payload: &corev1.ServerMessage_CancelRun{
								CancelRun: &corev1.CancelAssignedRun{
									RunId:          staleRunID,
									ExecutionEpoch: int32(ep),
									Reason:         "canceled",
								},
							},
						})
						continue
					}
					conn.UntrackRun(staleRunID)
				} else {
					conn.MarkRunDraining(staleRunID, defaultDrainingRunTTL)
				}
			}
			if nextIdleAt.IsZero() {
				if s.leases != nil && (lastConnLeaseAt.IsZero() || now.Sub(lastConnLeaseAt) >= runnerConnBusyRenewEvery) {
					_, _ = s.leases.TryAcquireLease(ctx, storage.DaemonConnLeaseName(runner.GetId()), s.runnerConnLeaseOwner(), runnerConnLeaseTTL)
					lastConnLeaseAt = now
				}
			} else if !nextIdleAt.Equal(idleStatusAt) {
				lastConnLeaseAt = now
			}
			if nextIdleAt.IsZero() || !nextIdleAt.Equal(idleStatusAt) {
				if latest, gerr := s.Runners.GetRunner(ctx, runner.GetId()); gerr == nil && latest.GetLastSeenAt() != "" {
					lastSeenByThisConn = latest.GetLastSeenAt()
				}
				s.notifyRunnerUpdated(ctx, account, runner.GetId())
			}
			idleStatusAt = nextIdleAt
			if isWorkflowRunnerRuntime(reg.GetRuntime()) && (conn.Capacity <= 0 || conn.RunCount() < conn.Capacity) {
				go s.dispatchQueuedForRunner(ctx, runner.GetId(), conn)
			}

		case *corev1.RunnerMessage_Detach:
			if !isWorkflowRunnerRuntime(reg.GetRuntime()) {
				return status.Error(codes.FailedPrecondition, "only a workflow runner (gs runner start) can detach")
			}
			if serr := s.Runners.SetRunnerStatus(ctx, runner.GetId(), "online"); serr == nil {
				s.notifyRunnerUpdated(ctx, account, runner.GetId())
			}
			detached = true
			return nil

		case *corev1.RunnerMessage_RunUpdate:
			upd := p.RunUpdate
			if upd == nil || strings.TrimSpace(upd.GetRunId()) == "" {
				continue
			}
			run, owned := s.verifyRunnerOwnsRun(ctx, runner.GetId(), upd.GetRunId())
			if !owned {
				conn.UntrackRun(upd.GetRunId())
				untrackActiveEpoch(upd.GetRunId())
				continue
			}
			if run.Phase != "completed" && run.ExecutionEpoch == int(upd.GetExecutionEpoch()) {
				trackActiveEpoch(upd.GetRunId(), int(upd.GetExecutionEpoch()))
			}
			finished := s.handleWorkflowRunUpdate(ctx, runner.GetId(), conn, upd)
			if finished {
				untrackActiveEpoch(upd.GetRunId())
				go s.dispatchQueuedForRunner(ctx, runner.GetId(), conn)
			}

		case *corev1.RunnerMessage_SubscribeEvents:
			wasInboxActive := inboxSubActive
			stopEventSub()
			prevCursor := getLastCursor()
			sub := p.SubscribeEvents
			if s.watch == nil || sub == nil ||
				(len(sub.GetChangesetIds()) == 0 &&
					len(sub.GetRunIds()) == 0 &&
					!sub.GetIncludeInbox() &&
					len(sub.GetSliceRefs()) == 0 &&
					len(sub.GetAccountRunners()) == 0 &&
					len(sub.GetAccountWorkflows()) == 0 &&
					len(sub.GetLogRunIds()) == 0) {
				inboxSubActive = false
				continue
			}
			sinceCursor := strings.TrimSpace(sub.GetSinceCursor())
			if sinceCursor == "" && wasInboxActive && sub.GetIncludeInbox() && prevCursor != "" {
				sinceCursor = prevCursor
			}
			inboxSubActive = sub.GetIncludeInbox()
			subCtx, cancelSub := context.WithCancel(ctx)
			done := make(chan struct{})
			eventSubCancel = cancelSub
			eventSubDone = done
			var authFolderRead notification.WorkflowFolderReadAuthorizer
			if s.workflowSvc != nil {
				authFolderRead = s.workflowSvc.ensureFolderRunReadAccess
			}
			deps := notification.WatchDeps{
				Auth:                        s.Auth,
				Changesets:                  s.Changesets,
				Slices:                      s.Slices,
				Workflows:                   s.Workflows,
				Notifications:               s.Notifications,
				Runners:                     s.Runners,
				DomainEvents:                s.watch.DomainEvents(),
				AuthorizeWorkflowFolderRead: authFolderRead,
				ListAccountRunners:          s.listAuthorizedAccountRunners,
				WorkflowRunProto: func(_ context.Context, r storage.WorkflowRunRecord) *corev1.WorkflowRun {
					return workflowRunRecordToProto(r, nil, nil, nil)
				},
				Watch: s.watch,
			}
			logAfterSeq := make(map[string]int64, len(sub.GetLogAfterSeq()))
			for k, v := range sub.GetLogAfterSeq() {
				logAfterSeq[k] = v
			}
			opts := notification.WatchSessionOptions{
				SubjectID:            subjectID,
				ChangesetIDs:         append([]string(nil), sub.GetChangesetIds()...),
				RunIDs:               append([]string(nil), sub.GetRunIds()...),
				SliceRefs:            append([]*corev1.SliceRef(nil), sub.GetSliceRefs()...),
				AccountRunners:       append([]string(nil), sub.GetAccountRunners()...),
				AccountWorkflows:     append([]string(nil), sub.GetAccountWorkflows()...),
				LogRunIDs:            append([]string(nil), sub.GetLogRunIds()...),
				LogAfterSeq:          logAfterSeq,
				SinceCursor:          sinceCursor,
				IncludeInbox:         sub.GetIncludeInbox(),
				IncludeSnapshot:      true,
				IncludeInboxSnapshot: false,
				EmitHeartbeats:       false,
				SkipUnauthorized:     true,
			}
			logTracker := newRunnerLogCursorTracker(logAfterSeq)
			go func() {
				defer close(done)
				sink := runnerEventSink{
					ctx:       subCtx,
					conn:      conn,
					onSent:    setLastCursor,
					onLogSent: logTracker.Record,
				}
				for {
					err := notification.RunWatchSession(subCtx, deps, opts, sink)
					if err == nil || subCtx.Err() != nil {
						return
					}
					select {
					case <-conn.Done:
						return
					default:
					}
					if status.Code(err) != codes.ResourceExhausted {
						return
					}
					timer := time.NewTimer(250 * time.Millisecond)
					select {
					case <-subCtx.Done():
						timer.Stop()
						return
					case <-conn.Done:
						timer.Stop()
						return
					case <-timer.C:
					}
					if c := getLastCursor(); c != "" {
						opts.SinceCursor = c
					}
					if lo := logTracker.Snapshot(); len(lo) > 0 {
						opts.LogAfterSeq = lo
					}
					_ = sink.Send(&corev1.WatchEvent{
						Kind:      "resync",
						Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
						Cursor:    getLastCursor(),
						Summary:   "event delivery backpressure; resync required",
					})
				}
			}()
		}
	}
}

// verifyRunnerOwnsRun ensures runID is a runner-targeted run currently assigned
// to runnerID so no connected runner can tamper with another runner's or
// tenant's workflow run.
func (s *RunnerService) verifyRunnerOwnsRun(ctx context.Context, runnerID, runID string) (storage.WorkflowRunRecord, bool) {
	runnerID = strings.TrimSpace(runnerID)
	runID = strings.TrimSpace(runID)
	if s == nil || s.Workflows == nil || runnerID == "" || runID == "" {
		return storage.WorkflowRunRecord{}, false
	}
	run, err := s.Workflows.GetRun(ctx, runID)
	if err != nil {
		return storage.WorkflowRunRecord{}, false
	}
	if run.ExecutionTarget != "runner" || strings.TrimSpace(run.AssignedRunnerID) != runnerID {
		return storage.WorkflowRunRecord{}, false
	}
	return run, true
}

// handleWorkflowRunUpdate processes an epoch-fenced WorkflowRunUpdate frame
// from a runner, acknowledging client_seq via WorkflowRunAck and finalizing
// the run when upd.Final is true.
func (s *RunnerService) handleWorkflowRunUpdate(ctx context.Context, runnerID string, conn *runnerhub.DaemonConn, upd *corev1.WorkflowRunUpdate) bool {
	if s == nil || s.Workflows == nil || upd == nil {
		return false
	}
	runID := strings.TrimSpace(upd.GetRunId())
	epoch := int(upd.GetExecutionEpoch())
	if runID == "" || epoch <= 0 {
		return false
	}
	if _, owned := s.verifyRunnerOwnsRun(ctx, runnerID, runID); !owned {
		if conn != nil {
			conn.UntrackRun(runID)
		}
		return false
	}
	// Acknowledge dispatch on first live update and renew lease.
	_ = s.Workflows.AckDispatch(ctx, runID, epoch)
	_ = s.Workflows.RenewLease(ctx, runID, epoch, defaultRunnerLeaseTTL)

	sendAck := func() {
		if upd.GetClientSeq() > 0 {
			conn.TrySend(&corev1.ServerMessage{
				Payload: &corev1.ServerMessage_RunAck{
					RunAck: &corev1.WorkflowRunAck{
						RunId:          runID,
						ExecutionEpoch: upd.GetExecutionEpoch(),
						AckedClientSeq: upd.GetClientSeq(),
					},
				},
			})
		}
	}
	if upd.GetLogChunk() != "" {
		stream := firstNonEmptyString(strings.TrimSpace(upd.GetStream()), "stdout")
		if inserted, seq, err := s.Workflows.AppendRunLog(ctx, runID, epoch, upd.GetClientSeq(), stream, upd.GetLogChunk()); err == nil && inserted {
			if s.watch != nil {
				s.watch.NotifyRunLog(ctx, runID, notification.RunLogSignal{
					Seq:            seq,
					ExecutionEpoch: upd.GetExecutionEpoch(),
					Stream:         stream,
					Chunk:          upd.GetLogChunk(),
				})
			}
		} else if errors.Is(err, storage.ErrStaleEpoch) && !upd.GetFinal() {
			conn.MarkRunDraining(runID, defaultDrainingRunTTL)
			conn.TrySend(&corev1.ServerMessage{
				Payload: &corev1.ServerMessage_CancelRun{
					CancelRun: &corev1.CancelAssignedRun{
						RunId:          runID,
						ExecutionEpoch: upd.GetExecutionEpoch(),
						Reason:         "canceled",
					},
				},
			})
			sendAck()
			return false
		}
	}
	for k, v := range upd.GetOutputs() {
		_ = s.Workflows.SetRunOutput(ctx, runID, epoch, k, v)
	}
	if !upd.GetFinal() {
		sendAck()
		return false
	}

	conn.UntrackRun(runID)
	conclusion := strings.TrimSpace(upd.GetConclusion())
	if conclusion == "" {
		if upd.GetExitCode() == 0 {
			conclusion = "success"
		} else {
			conclusion = "failure"
		}
	}
	var metricsJSON string
	if upd.GetMetrics() != nil {
		if raw, merr := json.Marshal(upd.GetMetrics()); merr == nil {
			metricsJSON = string(raw)
		}
	}
	errMsg := ""
	if conclusion != "success" && conclusion != "skipped" {
		errMsg = strings.TrimSpace(upd.GetSummary())
	}
	if errMsg != "" || metricsJSON != "" {
		_ = s.Workflows.SetRunFailureDetails(ctx, runID, epoch, errMsg, 0, metricsJSON)
	}
	exitCode := int(upd.GetExitCode())
	promotedCodeIntel, err := s.Workflows.FinishRunAndPromoteStaged(ctx, runID, epoch, conclusion, strings.TrimSpace(upd.GetReason()), &exitCode)
	if err != nil {
		if errors.Is(err, storage.ErrStaleEpoch) || errors.Is(err, storage.ErrGrantRevoked) || errors.Is(err, storage.ErrConflict) {
			sendAck()
		}
		return true
	}
	finished, gerr := s.Workflows.GetRun(ctx, runID)
	if gerr == nil {
		if conclusion == "success" && len(promotedCodeIntel) > 0 && s.workflowRunSvc != nil {
			for _, staged := range promotedCodeIntel {
				s.workflowRunSvc.promoteStagedCodeIntel(ctx, finished, staged)
			}
		}
		if conclusion == "success" && len(upd.GetCapturedFiles()) > 0 {
			_ = s.applyRegeneratedRunFiles(ctx, finished, upd.GetCapturedFiles())
		}
		if s.engine != nil {
			s.engine.OnRunFinalized(ctx, finished)
		}
		if s.watch != nil && finished.AccountID != "" && runnerID != "" {
			s.watch.NotifyRunner(ctx, finished.AccountID, runnerID, "runner.updated")
		}
	}
	sendAck()
	return true
}

// reconcileRunnerActiveLeasesOnConnect restores occupied execution slots and
// active execution epochs when a runner reconnects (e.g. after a server deploy
// or transient stream drop), preventing duplicate capacity allocation and
// premature lease expiration.
//
// When reg.ActiveRunsReported is true (upgraded runners), the runner's active
// run list is verified against active DB leases for runnerID; verified active
// runs are restored and renewed, while owned runs whose leases already expired
// or were revoked are queued for CancelAssignedRun and tracked as draining so
// their local slots stay reserved until termination is confirmed.
//
// When reg.ActiveRunsReported is false (existing v0.5.0 runners), all active
// DB leases matching (runnerID, instanceKey) are restored to reserve capacity,
// and acked leases immediately resume renewal.
func (s *RunnerService) reconcileRunnerActiveLeasesOnConnect(
	ctx context.Context,
	runnerID, instanceKey string,
	reg *corev1.RegisterRunner,
) (restoredRunIDs []string, drainingRunIDs []string, restoredEpochs map[string]int, staleCancels []*corev1.CancelAssignedRun) {
	restoredEpochs = map[string]int{}
	if s == nil || s.Workflows == nil || runnerID == "" {
		return []string{}, nil, restoredEpochs, nil
	}

	if reg != nil && reg.GetActiveRunsReported() {
		reportedRuns := boundedReportedActiveRuns(reg.GetActiveRuns(), int(max(reg.GetConcurrency(), 0)))
		allLeases, err := s.Workflows.ListActiveRunnerLeases(ctx, runnerID, "")
		if err != nil {
			// Fall back safely: preserve runner concurrency tracking without
			// trusting unverified run IDs for lease renewal until the DB recovers.
			restoredRunIDs = make([]string, 0, len(reportedRuns))
			seen := make(map[string]struct{}, len(reportedRuns))
			for _, ar := range reportedRuns {
				rid := strings.TrimSpace(ar.GetRunId())
				ep := int(ar.GetExecutionEpoch())
				if rid == "" || ep <= 0 {
					continue
				}
				if _, dup := seen[rid]; dup {
					continue
				}
				seen[rid] = struct{}{}
				restoredRunIDs = append(restoredRunIDs, rid)
			}
			return restoredRunIDs, nil, restoredEpochs, nil
		}
		leaseByRun := make(map[string]storage.WorkflowLeaseRecord, len(allLeases))
		for _, l := range allLeases {
			leaseByRun[l.RunID] = l
		}
		restoredRunIDs = make([]string, 0, len(reportedRuns))
		seen := make(map[string]struct{}, len(reportedRuns))
		for _, ar := range reportedRuns {
			rid := strings.TrimSpace(ar.GetRunId())
			ep := int(ar.GetExecutionEpoch())
			if rid == "" || ep <= 0 {
				continue
			}
			if _, dup := seen[rid]; dup {
				continue
			}
			seen[rid] = struct{}{}
			l, ok := leaseByRun[rid]
			leaseMatches := ok && l.ExecutionEpoch == ep &&
				(strings.TrimSpace(ar.GetLeaseId()) == "" || l.LeaseID == "" || strings.TrimSpace(ar.GetLeaseId()) == l.LeaseID)
			if !leaseMatches {
				if run, owned := s.verifyRunnerOwnsRun(ctx, runnerID, rid); owned {
					drainingRunIDs = append(drainingRunIDs, rid)
					staleCancels = append(staleCancels, &corev1.CancelAssignedRun{
						RunId:          rid,
						ExecutionEpoch: int32(ep),
						Reason:         firstNonEmptyString(strings.TrimSpace(run.Reason), "lease_expired"),
					})
				}
				continue
			}
			restoredRunIDs = append(restoredRunIDs, rid)
			restoredEpochs[rid] = ep
			_ = s.Workflows.AckDispatch(ctx, rid, ep)
			_ = s.Workflows.RenewLease(ctx, rid, ep, defaultRunnerLeaseTTL)
		}
		return restoredRunIDs, drainingRunIDs, restoredEpochs, staleCancels
	}

	// Legacy runner (active_runs_reported == false): restore active leases owned
	// by this exact runner process (runner_id + runner_session_id == instanceKey).
	leases, err := s.Workflows.ListActiveRunnerLeases(ctx, runnerID, instanceKey)
	if err != nil {
		// Return nil so RegisterDaemonWithRuns still preserves prev.SnapshotRuns().
		return nil, nil, restoredEpochs, nil
	}
	restoredRunIDs = make([]string, 0, len(leases))
	for _, l := range leases {
		if l.RunID == "" || l.ExecutionEpoch <= 0 {
			continue
		}
		restoredRunIDs = append(restoredRunIDs, l.RunID)
		if l.DispatchState == "acked" {
			restoredEpochs[l.RunID] = l.ExecutionEpoch
			_ = s.Workflows.RenewLease(ctx, l.RunID, l.ExecutionEpoch, defaultRunnerLeaseTTL)
		}
	}
	return restoredRunIDs, nil, restoredEpochs, nil
}

func (s *RunnerService) runnerHeartbeat(ctx context.Context, runnerID string, conn *runnerhub.DaemonConn, activeEpochs map[string]int, idleStatusAt, now time.Time) (time.Time, []string) {
	if !conn.HasRuns() && len(activeEpochs) == 0 && s.gate != nil && !s.gate.Awake() {
		return idleStatusAt, nil
	}
	if s.activityGate().Awake() || conn.HasRuns() || len(activeEpochs) > 0 {
		if !idleStatusAt.IsZero() {
			_ = s.Runners.SetRunnerStandby(ctx, runnerID, time.Time{})
		}
		_ = s.Runners.SetRunnerStatus(ctx, runnerID, "online")
		var staleRuns []string
		if s.Workflows != nil {
			for runID, epoch := range activeEpochs {
				if _, owned := s.verifyRunnerOwnsRun(ctx, runnerID, runID); !owned {
					staleRuns = append(staleRuns, runID)
					continue
				}
				if err := s.Workflows.RenewLease(ctx, runID, epoch, defaultRunnerLeaseTTL); errors.Is(err, storage.ErrStaleEpoch) {
					staleRuns = append(staleRuns, runID)
				}
			}
		}
		return time.Time{}, staleRuns
	}
	if !idleStatusAt.IsZero() && now.Sub(idleStatusAt) < idleRunnerStatusEvery {
		return idleStatusAt, nil
	}
	if err := s.Runners.SetRunnerStatus(ctx, runnerID, "online"); err != nil {
		return idleStatusAt, nil
	}
	if err := s.Runners.SetRunnerStandby(ctx, runnerID, now.Add(idleRunnerStatusEvery+storage.DaemonStaleAfter)); err != nil {
		return idleStatusAt, nil
	}
	if s.leases != nil {
		_, _ = s.leases.TryAcquireLease(ctx, storage.DaemonConnLeaseName(runnerID), s.runnerConnLeaseOwner(), runnerConnLeaseTTL)
	}
	return now, nil
}

func runnerSeenAfter(currentRFC, observedRFC string) bool {
	if currentRFC == "" || observedRFC == "" || currentRFC == observedRFC {
		return false
	}
	cur, err1 := time.Parse(time.RFC3339Nano, currentRFC)
	obs, err2 := time.Parse(time.RFC3339Nano, observedRFC)
	if err1 != nil || err2 != nil {
		return false
	}
	return cur.After(obs)
}

var runnerEventSendTimeout = 500 * time.Millisecond

type runnerLogCursorTracker struct {
	mu      sync.Mutex
	cursors map[string]int64
}

func newRunnerLogCursorTracker(initial map[string]int64) *runnerLogCursorTracker {
	c := make(map[string]int64, len(initial))
	for k, v := range initial {
		if id := strings.TrimSpace(k); id != "" {
			c[id] = max(v, 0)
		}
	}
	return &runnerLogCursorTracker{cursors: c}
}

func (t *runnerLogCursorTracker) Record(ev *corev1.WatchEvent) {
	if t == nil || ev == nil || ev.GetKind() != "run.log" {
		return
	}
	runID := strings.TrimSpace(ev.GetRunId())
	if runID == "" || ev.GetLogSeq() <= 0 {
		return
	}
	t.mu.Lock()
	if ev.GetLogSeq() > t.cursors[runID] {
		t.cursors[runID] = ev.GetLogSeq()
	}
	t.mu.Unlock()
}

func (t *runnerLogCursorTracker) Snapshot() map[string]int64 {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.cursors) == 0 {
		return nil
	}
	cp := make(map[string]int64, len(t.cursors))
	for k, v := range t.cursors {
		cp[k] = v
	}
	return cp
}

type runnerEventSink struct {
	ctx       context.Context
	conn      *runnerhub.DaemonConn
	onSent    func(cursor string)
	onLogSent func(ev *corev1.WatchEvent)
}

func (s runnerEventSink) Send(ev *corev1.WatchEvent) error {
	if s.conn == nil {
		return io.ErrClosedPipe
	}
	select {
	case <-s.conn.Done:
		return io.ErrClosedPipe
	default:
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	msg := &corev1.ServerMessage{
		Payload: &corev1.ServerMessage_EventNotice{EventNotice: ev},
	}
	timeout := runnerEventSendTimeout
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.conn.Done:
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	case s.conn.Send <- msg:
		if ev != nil {
			if s.onSent != nil && ev.GetCursor() != "" && ev.GetKind() != "heartbeat" {
				s.onSent(ev.GetCursor())
			}
			if s.onLogSent != nil && ev.GetKind() == "run.log" && ev.GetRunId() != "" && ev.GetLogSeq() > 0 {
				s.onLogSent(ev)
			}
		}
		return nil
	case <-timer.C:
		return status.Error(codes.ResourceExhausted, "runner event send queue full")
	}
}
