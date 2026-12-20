package service

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/storage"
)

const (
	doorbellSafetyPoll   = doorbell.SafetyPoll
	doorbellStandbyGrace = doorbell.StandbyGrace
	doorbellTokenLife    = doorbell.TokenLife
	doorbellRingTimeout  = 30 * time.Second
)

// ringDaemon rings for the daemon in the background, trying a few times. A
// daemon nobody hears loses its standby, so it counts as offline and its
// queued runs can move to another daemon of the pool.
func (s *RunnerService) ringDaemon(ctx context.Context, daemonID string, queued int) {
	if s.doorbell == nil || daemonID == "" {
		return
	}
	ringCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), doorbellRingTimeout)
	go func() {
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
			if listening, err = s.doorbell.Ring(ringCtx, daemonID, queued); err == nil {
				onDemand := s.dispatcher != nil && s.dispatcher.onDemand[daemonID]
				if listening == 0 && len(s.hub.Conns(daemonID)) == 0 && !onDemand {
					if !s.daemonConnectedElsewhere(ringCtx, daemonID) {
						_ = s.Agents.SetDaemonStandby(ringCtx, daemonID, time.Time{})
					}
				}
				return
			}
			slog.Debug("doorbell ring failed", "daemon_id", daemonID, "attempt", attempt+1, "error", err)
		}
		slog.Warn("could not ring the doorbell; the daemon finds its runs at its next poll", "daemon_id", daemonID, "error", err)
	}()
}

// wakeAutomationRunners rings the doorbell for detached online runners serving
// account (account-owned runners and account CI pool runners) when a runs_on
// automation run is queued, so runners in standby wake immediately instead of
// waiting for their next safety poll.
func (s *RunnerService) wakeAutomationRunners(ctx context.Context, account string) {
	if s == nil || s.doorbell == nil || s.Agents == nil {
		return
	}
	account = strings.TrimSpace(account)
	if account == "" {
		return
	}
	seen := map[string]struct{}{}
	addCandidate := func(d *corev1.AgentDaemon) {
		if d == nil || d.GetStatus() != "online" || isEventsOnlyDaemonRuntime(d.GetRuntime()) {
			return
		}
		id := strings.TrimSpace(d.GetId())
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		if s.hub != nil && len(s.hub.Conns(id)) > 0 {
			return
		}
		seen[id] = struct{}{}
		s.ringDaemon(ctx, id, 1)
	}
	if daemons, err := s.Agents.ListDaemonsForAccounts(ctx, []string{account}); err == nil {
		for _, d := range daemons {
			addCandidate(d)
		}
	}
	if s.Slices != nil {
		if pool, _, err := s.Slices.AccountCIDaemons(ctx, account); err == nil && len(pool) > 0 {
			if byID, derr := s.Agents.GetDaemonsByIDs(ctx, pool); derr == nil {
				for _, id := range pool {
					addCandidate(byID[id])
				}
			}
		}
	}
}

// daemonConnectedElsewhere reports whether daemonID appears to be actively
// connected to another server replica (via recently claimed runs, a fresh
// online last_seen_at heartbeat in storage, or an active daemon_conn lease
// when an idle peer stream hasn't written last_seen_at recently) so a peer
// replica receiving listening==0 from the doorbell does not clear its
// standby_until horizon. Read-only checks run first to avoid unnecessary
// worker_leases writes.
func (s *RunnerService) daemonConnectedElsewhere(ctx context.Context, daemonID string) bool {
	if s == nil {
		return false
	}
	if s.Checks != nil {
		if unclaimed, err := s.Checks.CountUnclaimedCheckRuns(ctx, daemonID); err == nil && unclaimed == 0 {
			// Another replica already claimed the queued runs for this daemon.
			return true
		}
	}
	if s.Agents != nil {
		d, err := s.Agents.GetDaemon(ctx, daemonID)
		if err != nil {
			return true
		}
		if d.GetStatus() == "online" {
			if lastSeen, parseErr := time.Parse(time.RFC3339Nano, d.GetLastSeenAt()); parseErr == nil && time.Since(lastSeen) <= storage.DaemonStaleAfter {
				return true
			}
		}
	}
	if s.leases != nil {
		leaseName := storage.DaemonConnLeaseName(daemonID)
		token, randErr := objectid.RandomID("prb")
		if randErr != nil || token == "" {
			token = "probe"
		}
		probeOwner := storage.FormatLeaseOwner("doorbell_probe", token)
		acquired, err := s.leases.TryAcquireLease(ctx, leaseName, probeOwner, 5*time.Second)
		if err != nil {
			// Fail safe on transient coordinator errors rather than clobbering standby.
			return true
		}
		if !acquired {
			return true
		}
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		_ = s.leases.ReleaseLease(relCtx, leaseName, probeOwner)
		cancel()
	}
	return false
}

// setCIRunners names the daemons whose processes the doorbell starts on
// demand (Cloudflare runners, design/32 layer 2).
func (h *Handlers) setCIRunners(daemonIDs []string) {
	if h.Agent.dispatcher == nil {
		return
	}
	h.Agent.dispatcher.onDemand = map[string]bool{}
	for _, id := range daemonIDs {
		if id = strings.TrimSpace(id); id != "" {
			h.Agent.dispatcher.onDemand[id] = true
		}
	}
}

// setDoorbell gives the server a doorbell (nil for none).
func (h *Handlers) setDoorbell(bell *doorbell.Client) {
	h.Agent.doorbell = bell
	if h.Agent.dispatcher == nil {
		return
	}
	if bell == nil {
		h.Agent.dispatcher.wake = nil
		return
	}
	h.Agent.dispatcher.wake = h.Agent.ringDaemon
}
