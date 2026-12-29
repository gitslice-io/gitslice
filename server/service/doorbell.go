package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/storage"
)

const (
	doorbellSafetyPoll   = doorbell.SafetyPoll
	doorbellStandbyGrace = doorbell.StandbyGrace
	doorbellTokenLife    = doorbell.TokenLife
	doorbellRingTimeout  = 30 * time.Second
)

// ringDaemon rings the Cloudflare Doorbell for runnerID with eligibleQueued runs.
func (s *RunnerService) ringDaemon(ctx context.Context, runnerID string, eligibleQueued int) {
	if s == nil || s.doorbell == nil || runnerID == "" {
		return
	}
	ringCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), doorbellRingTimeout)
	s.ringWG.Add(1)
	go func() {
		defer s.ringWG.Done()
		defer cancel()
		var err error
		for attempt, wait := range []time.Duration{0, time.Second, 4 * time.Second} {
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ringCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			var listening int
			if listening, err = s.doorbell.Ring(ringCtx, runnerID, eligibleQueued); err == nil {
				onDemand := s.onDemandRunners != nil && s.onDemandRunners[runnerID]
				if listening == 0 && len(s.hub.Conns(runnerID)) == 0 && !onDemand {
					if !s.runnerConnectedElsewhere(ringCtx, runnerID) {
						if serr := s.Runners.SetRunnerStandby(ringCtx, runnerID, time.Time{}); serr == nil {
							s.notifyRunnerUpdated(ringCtx, "", runnerID)
						}
					}
				}
				return
			}
			slog.Debug("doorbell ring failed", "runner_id", runnerID, "attempt", attempt+1, "error", err)
		}
		slog.Warn("could not ring doorbell; runner will pick up work on next poll", "runner_id", runnerID, "error", err)
	}()
}

// wakeWorkflowRunners rings Doorbell for detached online runners matching queued.
func (s *RunnerService) wakeWorkflowRunners(ctx context.Context, queued storage.WorkflowRunRecord) {
	if s == nil || s.doorbell == nil || s.Runners == nil {
		return
	}
	account := strings.TrimSpace(queued.AccountID)
	if account == "" {
		return
	}
	runners := accountAssociatedRunners(ctx, account, s.Runners, s.Slices)
	if len(runners) == 0 {
		return
	}
	ids := make([]string, 0, len(runners))
	for _, r := range runners {
		if id := strings.TrimSpace(r.GetId()); id != "" {
			ids = append(ids, id)
		}
	}
	owners, _ := s.Runners.RunnerSubjects(ctx, ids)
	var wf workflowspec.CompiledWorkflow
	if s.Workflows != nil {
		if inv, ierr := s.Workflows.GetInvocation(ctx, queued.InvocationID); ierr == nil {
			if rev, rerr := s.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
				_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
			}
		}
	}
	seen := map[string]struct{}{}
	for _, r := range runners {
		if r == nil || r.GetStatus() != "online" || isEventsOnlyRunnerRuntime(r.GetRuntime()) {
			continue
		}
		id := strings.TrimSpace(r.GetId())
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if s.hub != nil && len(s.hub.Conns(id)) > 0 {
			continue
		}
		if !runnerMatchesWorkflowRun(r, owners[id], queued, wf) {
			continue
		}
		seen[id] = struct{}{}
		eligible := s.countEligibleQueuedForRunner(ctx, r, owners[id])
		if eligible < 1 {
			eligible = 1
		}
		s.ringDaemon(ctx, id, eligible)
	}
}

func (s *RunnerService) runnerConnectedElsewhere(ctx context.Context, runnerID string) bool {
	if s == nil {
		return false
	}
	if s.Runners != nil {
		r, err := s.Runners.GetRunner(ctx, runnerID)
		if err != nil {
			return true
		}
		if r.GetStatus() == "online" {
			if lastSeen, parseErr := time.Parse(time.RFC3339Nano, r.GetLastSeenAt()); parseErr == nil && time.Since(lastSeen) <= storage.DaemonStaleAfter {
				return true
			}
		}
	}
	if s.leases != nil {
		leaseName := storage.DaemonConnLeaseName(runnerID)
		token, randErr := objectid.RandomID("prb")
		if randErr != nil || token == "" {
			token = "probe"
		}
		probeOwner := storage.FormatLeaseOwner("doorbell_probe", token)
		acquired, err := s.leases.TryAcquireLease(ctx, leaseName, probeOwner, 5*time.Second)
		if err != nil || !acquired {
			return true
		}
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		_ = s.leases.ReleaseLease(relCtx, leaseName, probeOwner)
		cancel()
	}
	return false
}

func (h *Handlers) setCIRunners(runnerIDs []string) {
	if h == nil || h.Runner == nil {
		return
	}
	h.Runner.onDemandRunners = map[string]bool{}
	for _, id := range runnerIDs {
		if id = strings.TrimSpace(id); id != "" {
			h.Runner.onDemandRunners[id] = true
		}
	}
}

func (h *Handlers) setDoorbell(bell *doorbell.Client) {
	if h == nil {
		return
	}
	if h.Runner != nil {
		h.Runner.doorbell = bell
	}
	if h.Workflow != nil && h.Workflow.Engine != nil {
		h.Workflow.Engine.SetDoorbell(bell)
	}
}
