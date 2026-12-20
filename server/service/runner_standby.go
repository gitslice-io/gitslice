package service

import (
	"context"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// standbyPollAfter is how long a detached daemon waits between polls. It sets
// how soon a queued check starts on an idle daemon, and it must stay well
// under storage.DaemonStaleAfter so a polling daemon keeps counting as online.
const standbyPollAfter = 30 * time.Second

// StandbyPoll keeps a detached checks-only daemon registered and online, and
// says whether check runs are queued for it. The daemon then connects, and
// Connect delivers them.
//
// A daemon that holds Connect open keeps the server busy around the clock, so
// a server that bills while it handles requests (Cloud Run) never gets to
// idle. A daemon that detaches when it has nothing to do costs one short
// request every poll.
func (s *RunnerService) StandbyPoll(ctx context.Context, req *corev1.StandbyPollRequest) (*corev1.StandbyPollResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	if !isAutomationDaemonRuntime(req.GetRuntime()) {
		return nil, status.Error(codes.FailedPrecondition, "only a runner daemon (gs runner start) can wait on standby; stay connected instead")
	}
	if s.gate != nil && !s.gate.Awake() {
		// Server is scaled-to-zero idle: no user traffic has arrived to enqueue
		// checks, so avoid touching SQL and keep the database asleep.
		return &corev1.StandbyPollResponse{
			Pending:     false,
			PollAfterMs: standbyPollAfter.Milliseconds(),
		}, nil
	}
	account, err := s.daemonAccountForSubject(ctx, subjectID)
	if err != nil {
		return nil, err
	}
	daemon, err := s.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: subjectID,
		Account:   account,
		Name:      req.GetName(),
		Runtime:   req.GetRuntime(),
		Version:   req.GetVersion(),
		Metadata:  mergeRunnerMetadata(req.GetMetadata(), req.GetContainerRuntimes(), req.GetAllowHostExec(), 0),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	pending := false
	if s.Checks != nil {
		// Queued runs this process may claim, or runs it already holds
		// (design/32 layer 3).
		pending, err = s.Checks.HasPendingCheckRuns(ctx, daemon.Id, storage.InstanceKey(daemon.Id, req.GetInstanceId()))
		if err != nil {
			return nil, grpcError(err)
		}
	}
	if !pending && s.Automations != nil {
		ownerSubject := subjectID
		if owners, oerr := s.Agents.DaemonSubjects(ctx, []string{daemon.GetId()}); oerr == nil && owners[daemon.GetId()] != "" {
			ownerSubject = owners[daemon.GetId()]
		}
		for _, acct := range daemonServedAccounts(ctx, daemon, s.Agents, s.Slices) {
			runs, listErr := s.Automations.ListQueuedRunnerRuns(ctx, acct, "", 50)
			if listErr != nil {
				continue
			}
			for _, run := range runs {
				if daemonMatchesAutomationRun(daemon, ownerSubject, run) {
					pending = true
					break
				}
			}
			if pending {
				break
			}
		}
	}
	resp := &corev1.StandbyPollResponse{
		DaemonId:    daemon.Id,
		Pending:     pending,
		PollAfterMs: standbyPollAfter.Milliseconds(),
	}
	if s.doorbell != nil {
		// The daemon waits on the doorbell and polls only as a safety net
		// (design/32 layer 1); it counts as online meanwhile.
		now := time.Now()
		resp.DoorbellUrl = s.doorbell.WaitURL()
		resp.DoorbellToken = s.doorbell.Token(daemon.Id, now.Add(doorbellTokenLife))
		standbyUntil := time.Time{} // polling: its polls keep it online
		if req.GetDoorbellOpen() {
			// Only advertise the long safety-poll interval once the server has
			// armed standby_until; otherwise a daemon that sleeps for
			// SafetyPollAfterMs without confirming DoorbellOpen=true would go
			// stale after DaemonStaleAfter and appear offline.
			resp.SafetyPollAfterMs = doorbellSafetyPoll.Milliseconds()
			standbyUntil = now.Add(doorbellSafetyPoll + doorbellStandbyGrace)
		}
		if err := s.Agents.SetDaemonStandby(ctx, daemon.Id, standbyUntil); err != nil {
			return nil, grpcError(err)
		}
	}
	return resp, nil
}

// mergeRunnerMetadata clones incoming metadata and fills in top-level
// container_runtimes, allow_host_exec, and check_concurrency when absent.
// Returns nil when the client sent no metadata (preserving stored metadata
// from newer daemons and keeping legacy daemons clean).
func mergeRunnerMetadata(meta *corev1.RunnerMetadata, runtimes []string, allowHostExec bool, concurrency int32) *corev1.RunnerMetadata {
	if meta == nil {
		return nil
	}
	out := &corev1.RunnerMetadata{
		Os:                meta.GetOs(),
		Arch:              meta.GetArch(),
		OsVersion:         meta.GetOsVersion(),
		CpuCores:          meta.GetCpuCores(),
		CpuModel:          meta.GetCpuModel(),
		MemoryBytes:       meta.GetMemoryBytes(),
		DiskFreeBytes:     meta.GetDiskFreeBytes(),
		ContainerRuntimes: append([]string(nil), meta.GetContainerRuntimes()...),
		AllowHostExec:     meta.GetAllowHostExec(),
		CheckConcurrency:  meta.GetCheckConcurrency(),
		Labels:            append([]string(nil), meta.GetLabels()...),
		Hostname:          meta.GetHostname(),
		UptimeSeconds:     meta.GetUptimeSeconds(),
	}
	if len(out.ContainerRuntimes) == 0 && len(runtimes) > 0 {
		out.ContainerRuntimes = append([]string(nil), runtimes...)
	}
	if !out.AllowHostExec && allowHostExec {
		out.AllowHostExec = true
	}
	if out.CheckConcurrency == 0 && concurrency > 0 {
		out.CheckConcurrency = concurrency
	}
	return storage.NormalizeRunnerMetadata(out)
}
