package service

import (
	"context"
	"encoding/json"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const standbyPollAfter = 30 * time.Second

// StandbyPoll keeps a detached runner registered and online, reporting capacity-aware
// eligible_queued workflow runs (H25) plus Doorbell WebSocket wake-up credentials.
func (s *RunnerService) StandbyPoll(ctx context.Context, req *corev1.StandbyPollRequest) (*corev1.StandbyPollResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	if !isWorkflowRunnerRuntime(req.GetRuntime()) {
		return nil, status.Error(codes.FailedPrecondition, "only a workflow runner (gs runner start) can wait on standby")
	}
	if s.gate != nil && !s.gate.Awake() {
		return &corev1.StandbyPollResponse{
			Pending:          false,
			EligibleQueued:   0,
			PollAfterMs:      standbyPollAfter.Milliseconds(),
			LatestCliVersion: s.cachedLatestCLIVersion(),
		}, nil
	}
	account, err := s.runnerAccountForSubject(ctx, subjectID)
	if err != nil {
		return nil, err
	}
	runner, err := s.Runners.RegisterRunner(ctx, storage.RunnerInput{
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
	s.notifyRunnerIfChanged(ctx, runner)

	eligibleQueued := s.countEligibleQueuedForRunner(ctx, runner, subjectID)
	resp := &corev1.StandbyPollResponse{
		RunnerId:         runner.GetId(),
		Pending:          eligibleQueued > 0,
		EligibleQueued:   int32(eligibleQueued),
		PollAfterMs:      standbyPollAfter.Milliseconds(),
		LatestCliVersion: s.LatestCLIVersion(ctx),
	}
	if s.doorbell != nil {
		now := time.Now()
		resp.DoorbellUrl = s.doorbell.WaitURL()
		resp.DoorbellToken = s.doorbell.Token(runner.GetId(), now.Add(doorbellTokenLife))
		standbyUntil := time.Time{}
		if req.GetDoorbellOpen() {
			resp.SafetyPollAfterMs = doorbellSafetyPoll.Milliseconds()
			standbyUntil = now.Add(doorbellSafetyPoll + doorbellStandbyGrace)
			s.trackStandbyDaemon(runner.GetId(), req.GetVersion(), standbyUntil)
		} else {
			s.untrackStandbyDaemon(runner.GetId())
		}
		if err := s.Runners.SetRunnerStandby(ctx, runner.GetId(), standbyUntil); err != nil {
			return nil, grpcError(err)
		}
	}
	return resp, nil
}

func (s *RunnerService) countEligibleQueuedForRunner(ctx context.Context, runner *corev1.Runner, ownerSubject string) int {
	if s == nil || s.Workflows == nil || runner == nil {
		return 0
	}
	runs, err := s.Workflows.ListClaimableRunnerRuns(ctx, 100)
	if err != nil || len(runs) == 0 {
		return 0
	}
	count := 0
	for _, run := range runs {
		switch run.QueueReason {
		case "concurrency_capped", "approval_required", "grant_required":
			continue
		}
		if !run.IsRoot && run.ParentRunID != "" {
			if parent, perr := s.Workflows.GetRun(ctx, run.ParentRunID); perr != nil || parent.Phase != "waiting" {
				continue
			}
		}
		if run.TargetSliceID != "" && run.AuthorityDigest != "" {
			okGrant, gerr := s.Workflows.HasActiveSliceBinding(ctx, run.AccountID, run.WorkflowID, run.TargetSliceID, run.TargetSliceVersion, run.CheckoutScopeHash, run.AuthorityDigest)
			if gerr != nil || !okGrant {
				continue
			}
		}
		enrolled, exposed := runnerAuthorizedForAccount(ctx, runner, run.AccountID, s.Runners, s.Slices)
		if !enrolled && !exposed {
			continue
		}
		var wf workflowspec.CompiledWorkflow
		if inv, ierr := s.Workflows.GetInvocation(ctx, run.InvocationID); ierr == nil {
			if rev, rerr := s.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
				_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
			}
		}
		if runnerMatchesWorkflowRun(runner, ownerSubject, run, wf) {
			count++
		}
	}
	return count
}

func mergeRunnerMetadata(meta *corev1.RunnerMetadata, runtimes []string, allowHostExec bool, concurrency int32) *corev1.RunnerMetadata {
	if meta == nil {
		return nil
	}
	out, ok := proto.Clone(meta).(*corev1.RunnerMetadata)
	if !ok || out == nil {
		return nil
	}
	if len(out.ContainerRuntimes) == 0 && len(runtimes) > 0 {
		out.ContainerRuntimes = append([]string(nil), runtimes...)
	}
	if !out.AllowHostExec && allowHostExec {
		out.AllowHostExec = true
	}
	if out.Concurrency == 0 && concurrency > 0 {
		out.Concurrency = concurrency
	}
	return storage.NormalizeRunnerMetadata(out)
}
