package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

// HandleSchedulerTick executes the PK-fenced deadline sweep, lease expiration,
// due cron schedule advancement, and next-deadline watermark calculation (H26).
func (e *WorkflowEngine) HandleSchedulerTick(ctx context.Context, req workflows.TickRequest) (workflows.TickResponse, error) {
	if e == nil || e.stores.Workflows == nil {
		return workflows.TickResponse{}, nil
	}
	now := time.Now().UTC()

	// 1. Fence expired pending sequences and GC old alarm claims via HandleServerTick.
	resp, err := workflows.HandleServerTick(ctx, e.stores.Workflows, req, req.MinActiveSeq > 0, now.Add(-15*time.Minute))
	if err != nil {
		return resp, err
	}

	// 2. Sweep expired execution leases and unacknowledged dispatches.
	// Revalidate lease state and expiry transactionally before expiring so
	// concurrent RenewLease / AckDispatch calls after runner reconnect win cleanly.
	if leases, lerr := e.stores.Workflows.ListExpiredLeases(ctx, now, 50); lerr == nil {
		for _, l := range leases {
			if expired, err := e.stores.Workflows.ExpireLeaseIfStale(ctx, l.RunID, l.ExecutionEpoch, "lease_expired", now); err == nil && expired {
				if done, gerr := e.stores.Workflows.GetRun(ctx, l.RunID); gerr == nil {
					e.OnRunFinalized(ctx, done)
				}
			}
		}
	}
	if dispatches, derr := e.stores.Workflows.ListExpiredDispatches(ctx, now, 50); derr == nil {
		for _, d := range dispatches {
			if expired, err := e.stores.Workflows.ExpireLeaseIfStale(ctx, d.RunID, d.ExecutionEpoch, "dispatch_timeout", now); err == nil && expired {
				if done, gerr := e.stores.Workflows.GetRun(ctx, d.RunID); gerr == nil {
					e.OnRunFinalized(ctx, done)
				}
			}
		}
	}
	if overdue, oerr := e.stores.Workflows.ListExpiredRunDeadlines(ctx, now, 50); oerr == nil {
		for _, r := range overdue {
			if _, ferr := e.stores.Workflows.FinishRunAndPromoteStaged(ctx, r.ID, r.ExecutionEpoch, "timed_out", "deadline_exceeded", nil); ferr == nil {
				if done, gerr := e.stores.Workflows.GetRun(ctx, r.ID); gerr == nil {
					e.OnRunFinalized(ctx, done)
				}
			}
		}
	}

	// 3. Advance due cron schedules deterministically.
	e.TickSchedules(ctx)

	// 3b. Dispatch due delayed retries whose next_attempt_at has elapsed.
	e.dispatchDueRetries(ctx, now)

	// 4. Recompute earliest remaining deadline.
	if next, nerr := e.stores.Workflows.NextEarliestDeadline(ctx); nerr == nil && next != nil {
		u := next.UTC()
		resp.NextWakeAt = &u
	} else {
		resp.NextWakeAt = nil
	}
	return resp, nil
}

// dispatchDueRetries dispatches queued delayed retry runs whose NextAttemptAt
// has elapsed so retries recover cleanly across restarts and scale-to-zero wakes.
func (e *WorkflowEngine) dispatchDueRetries(ctx context.Context, now time.Time) {
	if e == nil || e.stores.Workflows == nil {
		return
	}
	if runs, err := e.stores.Workflows.ListClaimableRunnerRuns(ctx, 50); err == nil {
		for _, r := range runs {
			if r.NextAttemptAt != nil && !r.NextAttemptAt.After(now) {
				_ = e.DispatchRun(ctx, r)
			}
		}
	}
	if e.HasHostedDispatcher() {
		if runs, err := e.stores.Workflows.ListHostedDispatchableRuns(ctx, 50); err == nil {
			for _, r := range runs {
				if r.NextAttemptAt != nil && !r.NextAttemptAt.After(now) {
					_ = e.DispatchRun(ctx, r)
				}
			}
		}
	}
	if runs, _, err := e.stores.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		Phase:        "queued",
		IncludeSteps: true,
		Limit:        50,
	}); err == nil {
		for _, r := range runs {
			if r.ExecutionTarget == "server" && r.SupersededByRunID == "" && r.NextAttemptAt != nil && !r.NextAttemptAt.After(now) {
				_ = e.DispatchRun(ctx, r)
			}
		}
	}
}

// TickSchedules claims and fires due cron schedules with schedule-generation dedupe keys.
func (e *WorkflowEngine) TickSchedules(ctx context.Context) int {
	if e == nil || e.stores.Workflows == nil {
		return 0
	}
	now := time.Now().UTC()
	due, err := e.stores.Workflows.ListDueSchedules(ctx, now, 25)
	if err != nil || len(due) == 0 {
		return 0
	}
	fired := 0
	for _, sched := range due {
		nextFire := nextCronFire(sched.CronExpr, sched.Timezone, now)
		advanced, err := e.stores.Workflows.AdvanceSchedule(ctx, sched.AccountID, sched.WorkflowID, sched.ScheduleGen, now, nextFire)
		if err != nil || !advanced {
			continue
		}
		fired++
		dedupeKey := workflows.DeriveScheduleDedupeKey(sched.ScheduleGen, sched.NextFireAt.UTC().Unix())
		evID, _ := objectid.RandomID("wev")
		ev := storage.WorkflowEventRecord{
			ID:             evID,
			AccountID:      sched.AccountID,
			Kind:           storage.EventSchedule,
			RootEventID:    evID,
			TrustLevel:     "trusted",
			ActorSubjectID: "system:schedule",
			PayloadJSON:    fmt.Sprintf(`{"schedule":{"cron":%q,"timezone":%q,"scheduled_at":%q}}`, sched.CronExpr, sched.Timezone, sched.NextFireAt.UTC().Format(time.RFC3339)),
			CreatedAt:      now,
		}
		effID, deduped, ierr := e.stores.Workflows.IngestDeduplicatedEvent(ctx, ev, sched.WorkflowID, "schedule", dedupeKey, 24*time.Hour)
		if ierr != nil || deduped {
			continue
		}
		ev.ID = effID
		def, derr := e.stores.Workflows.GetWorkflowDefinition(ctx, sched.AccountID, sched.WorkflowID)
		if derr != nil || !def.Enabled {
			continue
		}
		rev, rerr := e.stores.Workflows.GetRevision(ctx, def.CurrentRevisionDigest)
		if rerr != nil {
			continue
		}
		var wf workflowspec.CompiledWorkflow
		if json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf) != nil {
			continue
		}
		targetRef := storage.DefaultTargetRef
		if resolved, aerr := resolveAccountTargetRef(ctx, e.stores.Auth, sched.AccountID, ""); aerr == nil && resolved != "" {
			targetRef = resolved
		}
		commitID := def.DefinitionCommit
		if e.stores.Repository != nil {
			if head, herr := e.stores.Repository.GetRef(ctx, targetRef); herr == nil && head != nil {
				commitID = head.GetCommitId()
			}
		}
		_, _ = e.LaunchWorkflowForEvent(ctx, wf, def, rev, ev, "", "", commitID, targetRef, nil, false, "", "")
	}
	return fired
}

func nextCronFire(expr, tz string, from time.Time) time.Time {
	loc := time.UTC
	if strings.TrimSpace(tz) != "" {
		if loaded, err := time.LoadLocation(strings.TrimSpace(tz)); err == nil {
			loc = loaded
		}
	}
	sched, err := parseCron5(strings.TrimSpace(expr))
	if err != nil {
		return from.Add(time.Hour).UTC()
	}
	return sched.next(from.In(loc)).UTC()
}

type cron5Schedule struct {
	minutes [60]bool
	hours   [24]bool
	doms    [32]bool
	months  [13]bool
	dows    [7]bool
	domAny  bool
	dowAny  bool
}

func parseCron5(expr string) (cron5Schedule, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cron5Schedule{}, fmt.Errorf("expected 5 cron fields, got %d", len(fields))
	}
	var s cron5Schedule
	s.domAny = fields[2] == "*"
	s.dowAny = fields[4] == "*"
	if err := parseCronField(fields[0], 0, 59, s.minutes[:]); err != nil {
		return s, err
	}
	if err := parseCronField(fields[1], 0, 23, s.hours[:]); err != nil {
		return s, err
	}
	if err := parseCronField(fields[2], 1, 31, s.doms[:]); err != nil {
		return s, err
	}
	if err := parseCronField(fields[3], 1, 12, s.months[:]); err != nil {
		return s, err
	}
	var dowBits [8]bool
	if err := parseCronField(fields[4], 0, 7, dowBits[:]); err != nil {
		return s, err
	}
	for i := 0; i < 7; i++ {
		s.dows[i] = dowBits[i]
	}
	if dowBits[7] {
		s.dows[0] = true
	}
	return s, nil
}

func parseCronField(field string, minVal, maxVal int, out []bool) error {
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("empty cron list item")
		}
		step := 1
		rangeExpr := part
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			rangeExpr = part[:idx]
			n, err := parseCronInt(part[idx+1:])
			if err != nil || n <= 0 {
				return fmt.Errorf("invalid cron step %q", part)
			}
			step = n
		}
		lo, hi := minVal, maxVal
		if rangeExpr != "*" {
			if idx := strings.IndexByte(rangeExpr, '-'); idx >= 0 {
				var err error
				lo, err = parseCronInt(rangeExpr[:idx])
				if err != nil {
					return err
				}
				hi, err = parseCronInt(rangeExpr[idx+1:])
				if err != nil {
					return err
				}
			} else {
				v, err := parseCronInt(rangeExpr)
				if err != nil {
					return err
				}
				lo = v
				if !strings.Contains(part, "/") {
					hi = v
				}
			}
		}
		if lo < minVal || hi > maxVal || lo > hi {
			return fmt.Errorf("cron value out of range [%d,%d]: %q", minVal, maxVal, part)
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	return nil
}

func parseCronInt(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty cron integer")
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid cron integer %q", s)
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}

func (s cron5Schedule) matchDay(t time.Time) bool {
	domMatch := s.doms[t.Day()]
	dowMatch := s.dows[int(t.Weekday())]
	if s.domAny && s.dowAny {
		return true
	}
	if s.domAny {
		return dowMatch
	}
	if s.dowAny {
		return domMatch
	}
	return domMatch || dowMatch
}

func (s cron5Schedule) next(from time.Time) time.Time {
	t := from.Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for !t.After(limit) {
		if !s.months[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !s.matchDay(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !s.hours[t.Hour()] {
			t = t.Add(time.Hour).Truncate(time.Hour)
			continue
		}
		if !s.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return from.Add(time.Hour)
}
