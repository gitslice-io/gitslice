package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
)

const (
	checkDispatchSweepInterval = 10 * time.Second
	checkDispatchSweepMinAge   = 15 * time.Second
	// checkRecoverEvery is how many sweeps pass between looks for runs whose
	// process went away or whose daemon is gone (recoverCheckRuns).
	checkRecoverEvery = 3
)

// strandedRunAfter is how long a queued run waits on a daemon that is gone
// before it moves to another daemon of the slice's pool.
var strandedRunAfter = 2 * time.Minute

// replayDaemonCheckRuns sends a process that (re)connected the runs it
// holds claims on, then the daemon's unclaimed queued runs it has room for.
func (s *RunnerService) replayDaemonCheckRuns(ctx context.Context, daemonID string, conn *runnerhub.DaemonConn) {
	if s.Checks == nil || s.dispatcher == nil || conn == nil {
		return
	}
	if claimed, err := s.Checks.ListClaimedCheckRuns(ctx, conn.Instance); err == nil {
		s.dispatcher.sendRuns(ctx, conn, claimed, false)
	}
	s.dispatcher.dispatchQueued(ctx, daemonID)
}

func (s *RunnerService) runCheckDispatchSweepWithGate(ctx context.Context, gate *activity.Gate) {
	if s == nil || s.hub == nil || s.Checks == nil || s.dispatcher == nil {
		return
	}
	if gate == nil {
		gate = s.activityGate()
	}
	ticker := time.NewTicker(checkDispatchSweepInterval)
	defer ticker.Stop()
	for tick := 1; ; tick++ {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			// An idle server leaves the database alone (internal/activity).
			if gate.Wait(ctx) != nil {
				return
			}
			s.runCheckDispatchSweepOnce(ctx, now)
			if tick%checkRecoverEvery == 0 {
				storage.WithLease(ctx, s.leases, "check_recovery", s.nodeID, 2*time.Minute, func(leaseCtx context.Context) {
					s.dispatcher.recoverCheckRuns(leaseCtx)
				})
			}
		}
	}
}

// runCheckDispatchSweepOnce sends each connected process again the queued
// runs it holds that it has not started (a message may have been lost), and
// hands out queued runs nobody holds.
func (s *RunnerService) runCheckDispatchSweepOnce(ctx context.Context, now time.Time) {
	if s == nil || s.hub == nil || s.Checks == nil || s.dispatcher == nil {
		return
	}
	for _, daemonID := range s.hub.OnlineDaemonIDs() {
		for _, conn := range s.hub.Conns(daemonID) {
			if err := ctx.Err(); err != nil {
				return
			}
			runs, err := s.Checks.ListClaimedCheckRuns(ctx, conn.Instance)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.Warn("check dispatch sweep failed to list claimed runs", "daemon_id", daemonID, "error", err)
				continue
			}
			if stale := staleCheckRunsForDispatch(runs, now); len(stale) > 0 {
				s.dispatcher.sendRuns(ctx, conn, stale, true)
			}
		}
		s.dispatcher.dispatchQueued(ctx, daemonID)
	}
}

func staleCheckRunsForDispatch(runs []*corev1.CheckRun, now time.Time) []*corev1.CheckRun {
	stale := make([]*corev1.CheckRun, 0, len(runs))
	for _, run := range runs {
		if run == nil || run.Provenance != "ci" || run.Status != "queued" {
			continue
		}
		createdAt, err := time.Parse(time.RFC3339Nano, run.GetCreatedAt())
		if err != nil {
			slog.Warn("check dispatch sweep skipped run with invalid created_at", "run_id", run.GetId(), "created_at", run.GetCreatedAt(), "error", err)
			continue
		}
		if now.Sub(createdAt) < checkDispatchSweepMinAge {
			continue
		}
		stale = append(stale, run)
	}
	return stale
}

// recoverCheckRuns looks after runs whose daemon process or daemon went
// away (design/32 layer 3): a queued run whose claim lapsed is handed out
// again, a running one is tried again (up to storage.MaxCheckRunAttempts),
// and a queued run whose daemon is gone moves to another daemon of the pool.
func (d *checkDispatcher) recoverCheckRuns(ctx context.Context) {
	if d == nil || d.Checks == nil {
		return
	}
	lapsed, err := d.Checks.TakeLapsedCheckRuns(ctx, 100)
	if err != nil {
		slog.Warn("failed to take lapsed check run claims", "error", err)
	}
	for _, run := range lapsed {
		if run.GetStatus() == "running" {
			d.retryLostRun(ctx, run)
			continue
		}
		d.handOut(ctx, run.GetDaemonId())
	}
	// Runners exit when idle; queued runs that waited for a free one get
	// another ring.
	for daemonID := range d.onDemand {
		d.handOut(ctx, daemonID)
	}
	stranded, err := d.Checks.ListStrandedCheckRuns(ctx, strandedRunAfter)
	if err != nil {
		slog.Warn("failed to list stranded check runs", "error", err)
	}
	for _, run := range stranded {
		d.moveStrandedRun(ctx, run)
	}
}

// runContext loads a run's changeset, patchset and slice.
func (d *checkDispatcher) runContext(ctx context.Context, run *corev1.CheckRun) (*corev1.Changeset, *corev1.Patchset, *corev1.Slice, error) {
	cs, err := d.Changesets.Get(ctx, run.GetChangesetId())
	if err != nil {
		return nil, nil, nil, err
	}
	patchset := patchsetByID(cs, run.GetPatchsetId())
	if patchset == nil {
		return nil, nil, nil, storage.ErrNotFound
	}
	slice, err := d.Slices.Resolve(ctx, cs.AuthoringSlice)
	if err != nil {
		return nil, nil, nil, err
	}
	return cs, patchset, slice, nil
}

// retryLostRun ends a running run whose daemon process stopped responding,
// and queues another attempt on the slice's pool unless it has had its
// tries.
func (d *checkDispatcher) retryLostRun(ctx context.Context, run *corev1.CheckRun) {
	lost := "the CI daemon process running it stopped responding"
	if run.GetAttempt() >= storage.MaxCheckRunAttempts {
		if _, err := d.Checks.UpdateCheckRunStatus(ctx, run.GetId(), "errored", -1, fmt.Sprintf("%s (tried %d times)", lost, run.GetAttempt())); err != nil && !errors.Is(err, storage.ErrConflict) {
			slog.Warn("failed to end a lost check run", "run_id", run.GetId(), "error", err)
		}
		return
	}
	_, _, slice, err := d.runContext(ctx, run)
	if err != nil {
		slog.Warn("failed to load a lost check run's slice", "run_id", run.GetId(), "error", err)
		return
	}
	daemonID, refusal := d.pickDaemon(ctx, slice)
	if daemonID == "" || refusal != "" {
		if _, err := d.Checks.UpdateCheckRunStatus(ctx, run.GetId(), "errored", -1, lost+"; "+firstNonEmptyString(refusal, "the slice has no CI daemon to try it again")); err != nil && !errors.Is(err, storage.ErrConflict) {
			slog.Warn("failed to end a lost check run", "run_id", run.GetId(), "error", err)
		}
		return
	}
	next, err := d.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     run.GetChangesetId(),
		PatchsetID:      run.GetPatchsetId(),
		CheckName:       run.GetCheckName(),
		DaemonID:        daemonID,
		Provenance:      "ci",
		Status:          "queued",
		AutomationRunID: run.GetAutomationRunId(),
	})
	if err != nil {
		slog.Warn("failed to queue another attempt of a lost check run", "run_id", run.GetId(), "error", err)
		return
	}
	if d.Engine != nil && run.GetAutomationRunId() != "" {
		d.Engine.ReopenForCheckRerun(ctx, run.GetAutomationRunId())
	}
	cls := FlakeClassification{
		IsTransient: true,
		Category:    FlakeCategoryRunnerLost,
		Reason:      lost,
		MatchedRule: "claim_lapsed",
	}
	retrySummary := formatFlakeRetrySummary(int(run.GetAttempt()), storage.MaxCheckRunAttempts-1, run.GetId(), cls)
	_, _ = d.Checks.SetCheckRunDetails(ctx, next.GetId(), storage.CheckRunDetails{Summary: retrySummary})
	if st := flakeStateForDispatcher(d); st != nil && st.tracker != nil {
		st.tracker.Record(FlakeRetryRecord{
			ChangesetID:   run.GetChangesetId(),
			PatchsetID:    run.GetPatchsetId(),
			CheckName:     run.GetCheckName(),
			FailedRunID:   run.GetId(),
			RetryRunID:    next.GetId(),
			FailedAttempt: run.GetAttempt(),
			RetryAttempt:  next.GetAttempt(),
			RetryNumber:   int(run.GetAttempt()),
			MaxRetries:    storage.MaxCheckRunAttempts - 1,
			Category:      cls.Category,
			Reason:        cls.Reason,
			CreatedAt:     time.Now().UTC(),
		})
	}
	if _, err := d.Checks.UpdateCheckRunStatus(ctx, run.GetId(), "canceled", -1, fmt.Sprintf("%s; tried again as attempt %d", lost, next.GetAttempt())); err != nil && !errors.Is(err, storage.ErrConflict) {
		slog.Warn("failed to end a lost check run", "run_id", run.GetId(), "error", err)
	}
	d.cancelCheckRun(run)
	d.handOut(ctx, daemonID)
}

// moveStrandedRun moves a queued run whose daemon is gone to another daemon
// of the slice's pool that is online.
func (d *checkDispatcher) moveStrandedRun(ctx context.Context, run *corev1.CheckRun) {
	_, _, slice, err := d.runContext(ctx, run)
	if err != nil {
		return
	}
	daemonID, refusal := d.pickDaemon(ctx, slice)
	if daemonID == "" || refusal != "" || daemonID == run.GetDaemonId() || !d.daemonReachable(ctx, daemonID) {
		return
	}
	moved, err := d.Checks.ReassignCheckRun(ctx, run.GetId(), run.GetDaemonId(), daemonID)
	if err != nil {
		slog.Warn("failed to move a stranded check run", "run_id", run.GetId(), "error", err)
		return
	}
	if moved {
		slog.Info("moved a check run off a daemon that is gone", "run_id", run.GetId(), "from", run.GetDaemonId(), "to", daemonID)
		d.handOut(ctx, daemonID)
	}
}

func (d *checkDispatcher) rebuildRunChecksMessage(ctx context.Context, runs []*corev1.CheckRun) (*corev1.ServerMessage, error) {
	if d == nil || d.Changesets == nil || d.Slices == nil {
		return nil, fmt.Errorf("check dispatcher is not configured")
	}
	first := runs[0]
	cs, err := d.Changesets.Get(ctx, first.ChangesetId)
	if err != nil {
		return nil, err
	}
	patchset := patchsetByID(cs, first.PatchsetId)
	if patchset == nil {
		return nil, storage.ErrNotFound
	}
	slice, err := d.Slices.Resolve(ctx, cs.AuthoringSlice)
	if err != nil {
		return nil, err
	}
	// Queued runs for a daemon that is no longer authorized for the slice or
	// account are not sent to it: they error, and the daemon never sees secrets.
	if refusal := d.ciDaemonRefusalForSlice(ctx, slice, first.DaemonId); refusal != "" {
		for _, run := range runs {
			if _, err := d.Checks.UpdateCheckRunStatus(ctx, run.Id, "errored", -1, refusal); err != nil {
				slog.Warn("failed to mark queued ci check run errored for an unexposed daemon", "run_id", run.Id, "error", err)
			}
		}
		return nil, nil
	}
	mergeEval, _ := evaluateMergedPatchsetRules(ctx, d.Repository, d.ObjectStore, cs, patchset)
	byName := map[string]checks.CheckSpec{}
	secretAllowByName := map[string]map[string]bool{}
	for _, run := range runs {
		if _, ok := byName[run.CheckName]; ok || run.GetAutomationRunId() == "" {
			continue
		}
		if autoSpec, allowedSecrets, ok := d.resolveAutomationBashCheckSpec(ctx, slice, patchset, run.GetAutomationRunId(), run.CheckName, mergeEval); ok {
			byName[run.CheckName] = autoSpec
			secretAllowByName[run.CheckName] = allowedSecrets
		}
	}
	needFallback := false
	for _, run := range runs {
		if _, ok := byName[run.CheckName]; !ok {
			needFallback = true
			break
		}
	}
	if needFallback {
		if specs, allowByName := d.resolvePatchsetAutomationBashSpecs(ctx, cs, slice, patchset, mergeEval); len(specs) > 0 {
			for _, spec := range specs {
				if _, ok := byName[spec.Name]; !ok {
					byName[spec.Name] = spec
					secretAllowByName[spec.Name] = allowByName[spec.Name]
				}
			}
		}
	}
	var queued []checks.CheckSpec
	for _, run := range runs {
		if spec, ok := byName[run.CheckName]; ok {
			queued = append(queued, spec)
		}
	}
	var secrets map[string]map[string]string
	if d.patchsetApprovedForGitsliceSecrets(ctx, cs, slice, patchset) {
		secrets, err = d.secretsForChecks(ctx, slice.GetRef().GetAccount(), queued)
		if err != nil {
			return nil, err
		}
		// Automation-defined checks explicitly opt in to secrets via `secrets: [...]`;
		// never inject undeclared folder secrets into them.
		for name, allow := range secretAllowByName {
			if len(allow) == 0 {
				delete(secrets, name)
				continue
			}
			if folderSecrets := secrets[name]; len(folderSecrets) > 0 {
				filtered := make(map[string]string, len(allow))
				for k, v := range folderSecrets {
					if allow[k] {
						filtered[k] = v
					}
				}
				secrets[name] = filtered
			}
		}
	}
	approvedSensitive := d.patchsetApprovedForSensitiveCIConfig(ctx, cs, slice, patchset)
	var (
		headCommitChecked bool
		headCommitID      string
		headCommitErr     error
	)
	loadHeadCommit := func() (string, error) {
		if !headCommitChecked {
			headCommitID, headCommitErr = targetRefHeadCommitID(ctx, d.Repository, cs)
			headCommitChecked = true
		}
		return headCommitID, headCommitErr
	}

	specs := make([]*corev1.CheckRunSpec, 0, len(runs))
	for _, run := range runs {
		spec, ok := byName[run.CheckName]
		if !ok {
			_, _ = d.Checks.UpdateCheckRunStatus(ctx, run.Id, "errored", -1, fmt.Sprintf("check %q is no longer defined for this patchset", run.CheckName))
			continue
		}
		if approvedSensitive {
			spec = d.overlayApprovedPatchsetBuild(ctx, cs, slice, patchset, run, spec)
		} else if spec.Build != nil && d.Auth != nil {
			hc, herr := loadHeadCommit()
			if herr != nil {
				_, _ = d.Checks.UpdateCheckRunStatus(ctx, run.Id, "errored", -1, "could not verify whether patchset modifies container build files; refusing to build container image")
				continue
			}
			modifiedPath, dfErr := patchsetModifiedBuildDockerfilePath(ctx, d.Repository, hc, patchset, slice.GetRef().GetAccount(), spec.Build)
			if dfErr != nil {
				_, _ = d.Checks.UpdateCheckRunStatus(ctx, run.Id, "errored", -1, "could not verify whether patchset modifies container build files; refusing to build container image")
				continue
			}
			if modifiedPath != "" {
				msg := fmt.Sprintf("patchset modifies %s; an account admin must run 'gs auto allow %s' or approve this patchset before building the container image", modifiedPath, cs.GetId())
				_, _ = d.Checks.UpdateCheckRunStatus(ctx, run.Id, "errored", -1, msg)
				continue
			}
		}
		specs = append(specs, checkRunSpecFromPlan(run.Id, spec, secrets[spec.Name]))
	}
	if len(specs) == 0 {
		return nil, nil
	}
	return &corev1.ServerMessage{Payload: &corev1.ServerMessage_RunChecks{RunChecks: &corev1.RunChecks{
		ChangesetId:  first.ChangesetId,
		PatchsetId:   first.PatchsetId,
		ResultTreeId: patchset.ResultTreeId,
		Slice:        slice.Ref,
		SliceId:      slice.Id,
		ServerAddr:   d.serverAddr,
		Checks:       specs,
	}}}, nil
}

func checkBuildDockerfilePath(account string, build *checks.ImageBuild) string {
	if build == nil {
		return ""
	}
	account = strings.Trim(strings.TrimSpace(account), "/")
	if account == "" {
		return ""
	}
	df := strings.TrimSpace(build.Dockerfile)
	if df == "" {
		df = "Dockerfile"
	}
	ctxDir := strings.TrimSpace(build.ContextDir)
	if ctxDir == "" || ctxDir == "." || ctxDir == "/" {
		return path.Clean(path.Join("/"+account, df))
	}
	return path.Clean(path.Join("/"+account, ctxDir, df))
}

func patchsetModifiedBuildDockerfilePath(
	ctx context.Context,
	repo storage.RepositoryStore,
	headCommitID string,
	patchset *corev1.Patchset,
	account string,
	build *checks.ImageBuild,
) (string, error) {
	if patchset == nil || build == nil {
		return "", nil
	}
	allPaths, err := collectPatchsetPaths(ctx, repo, patchset.GetBaseCommitId(), headCommitID, patchset)
	if err != nil {
		return "", err
	}
	dfPath := checkBuildDockerfilePath(account, build)
	for _, raw := range allPaths {
		cleaned := path.Clean("/" + strings.TrimSpace(raw))
		if cleaned == "/" {
			continue
		}
		if dfPath != "" && (cleaned == dfPath || strings.HasPrefix(dfPath, cleaned+"/")) {
			return cleaned, nil
		}
		if isSensitiveCIBuildPath(cleaned) {
			return cleaned, nil
		}
	}
	return "", nil
}

func (s *RunnerService) handleCheckRunUpdate(ctx context.Context, daemonID string, conn *runnerhub.DaemonConn, update *corev1.CheckRunUpdate) {
	if s.Checks == nil || conn == nil || update == nil {
		return
	}
	ack := func() {
		conn.TrySend(&corev1.ServerMessage{Payload: &corev1.ServerMessage_CheckAck{CheckAck: &corev1.CheckRunAck{
			RunId:          update.RunId,
			AckedClientSeq: update.ClientSeq,
		}}})
	}
	run, err := s.Checks.GetCheckRun(ctx, update.RunId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			conn.UntrackRun(update.RunId)
			ack()
		}
		return
	}
	if run.DaemonId != daemonID {
		conn.UntrackRun(update.RunId)
		ack()
		return
	}
	if !update.Final && !model.IsTerminalCheckRunStatus(update.Status) && (run.Status == "queued" || run.Status == "running") {
		conn.TrackRun(run.Id)
	} else {
		conn.UntrackRun(run.Id)
	}
	// The process reporting on a run holds it (design/32 layer 3). A run
	// that ended without it (canceled, or tried again elsewhere after its
	// claim lapsed) is stopped there.
	if run.Status == "queued" || run.Status == "running" {
		_ = s.Checks.RenewCheckRunClaim(ctx, run.Id, conn.Instance, storage.CheckRunLease)
	} else if !update.Final && update.Status != run.Status {
		conn.TrySend(&corev1.ServerMessage{Payload: &corev1.ServerMessage_CancelCheck{CancelCheck: &corev1.CancelCheckRun{RunId: run.Id}}})
	}
	if s.dispatcher != nil && (update.Final || model.IsTerminalCheckRunStatus(update.Status)) {
		// A slot is free on that process.
		defer s.dispatcher.dispatchQueued(context.WithoutCancel(ctx), daemonID)
	}
	if update.LogChunk != "" || update.Summary != "" {
		masker := s.runSecretMasker(ctx, run)
		update.LogChunk = masker.Mask(update.LogChunk)
		update.Summary = masker.Mask(update.Summary)
	}
	if update.LogChunk != "" && update.ClientSeq > 0 {
		streamName := defaultCheckStream(update.Stream)
		inserted, err := s.Checks.AppendCheckRunLog(ctx, update.RunId, update.ClientSeq, streamName, update.LogChunk)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrInvalid) || errors.Is(err, storage.ErrConflict) {
				ack()
			}
			return
		}
		if inserted && s.checkLogs != nil {
			log := &corev1.CheckRunLog{
				RunId:  update.RunId,
				Seq:    update.ClientSeq,
				Stream: streamName,
				Chunk:  update.LogChunk,
			}
			if stored := s.persistedCheckRunLog(ctx, update.RunId, update.ClientSeq); stored != nil {
				log = stored
			}
			s.checkLogs.Publish(update.RunId, log)
		}
		if inserted {
			if run.GetAutomationRunId() != "" && s.watch != nil {
				s.watch.NotifyRunLogWithSource(ctx, run.GetAutomationRunId(), notification.RunLogSignal{
					SourceRunID:   update.RunId,
					SourceKind:    "check",
					SourceAttempt: run.GetAttempt(),
					Offset:        update.ClientSeq,
					Stream:        streamName,
					Chunk:         update.LogChunk,
				})
			}
			publishClusterSignal(ctx, s.bus, clusterbus.Signal{
				Kind:   clusterbus.KindCheckLog,
				Target: update.RunId,
			})
		}
	}
	var terminalRun *corev1.CheckRun
	if update.Status != "" {
		updated, err := s.Checks.UpdateCheckRunStatus(ctx, update.RunId, update.Status, update.ExitCode, update.Summary)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrInvalid) || errors.Is(err, storage.ErrConflict) {
				ack()
			}
			return
		}
		if update.GetMetrics() != nil {
			if err := s.Checks.SetCheckRunMetrics(ctx, update.RunId, update.GetMetrics()); err == nil {
				updated.Metrics = storage.NormalizeRunMetrics(update.GetMetrics())
			}
		}
		if model.IsTerminalCheckRunStatus(updated.GetStatus()) {
			terminalRun = updated
			s.notifyRunnerUpdated(ctx, "", daemonID)
		} else if run.Status != updated.GetStatus() && updated.GetStatus() == "running" {
			s.notifyRunnerUpdated(ctx, "", daemonID)
			if run.Status == "queued" && run.GetAutomationRunId() != "" && s.dispatcher != nil && s.dispatcher.Engine != nil {
				s.dispatcher.Engine.StartCheckExecution(ctx, run.GetAutomationRunId())
			}
		}
		if s.checkLogs != nil {
			s.checkLogs.Publish(update.RunId, nil)
		}
		publishClusterSignal(ctx, s.bus, clusterbus.Signal{
			Kind:   clusterbus.KindCheckLog,
			Target: update.RunId,
		})
		if update.Status == "passed" && len(update.GetCapturedFiles()) > 0 {
			if wbErr := s.applyRegeneratedCheckFiles(ctx, run, update.GetCapturedFiles()); wbErr != nil {
				slog.Warn("failed to write back regenerated check files", "run_id", run.Id, "changeset_id", run.ChangesetId, "patchset_id", run.PatchsetId, "check", run.CheckName, "error", wbErr)
			}
		}
	} else if update.Final {
		updated, err := s.Checks.UpdateCheckRunStatus(ctx, update.RunId, "errored", update.ExitCode, update.Summary)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) || errors.Is(err, storage.ErrInvalid) || errors.Is(err, storage.ErrConflict) {
				ack()
			}
			return
		}
		terminalRun = updated
		s.notifyRunnerUpdated(ctx, "", daemonID)
		if s.checkLogs != nil {
			s.checkLogs.Publish(update.RunId, nil)
		}
		publishClusterSignal(ctx, s.bus, clusterbus.Signal{
			Kind:   clusterbus.KindCheckLog,
			Target: update.RunId,
		})
	}
	ack()
	if terminalRun != nil && (terminalRun.GetStatus() == "failed" || terminalRun.GetStatus() == "errored") {
		s.maybeAutoRetryFlakyCheckAsync(ctx, terminalRun)
	}
}

func (s *RunnerService) persistedCheckRunLog(ctx context.Context, runID string, seq int64) *corev1.CheckRunLog {
	logs, err := s.Checks.ListCheckRunLogs(ctx, runID, seq-1)
	if err != nil {
		return nil
	}
	for _, log := range logs {
		if log.GetSeq() == seq {
			return log
		}
	}
	return nil
}
