package notification

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

type checkFingerprint struct {
	status     string
	attempt    int32
	exitCode   int32
	summary    string
	finishedAt string
}

func fingerprintCheck(run *corev1.CheckRun) checkFingerprint {
	return checkFingerprint{
		status:     run.GetStatus(),
		attempt:    run.GetAttempt(),
		exitCode:   run.GetExitCode(),
		summary:    run.GetSummary(),
		finishedAt: run.GetFinishedAt(),
	}
}

type autoRunFingerprint struct {
	status     string
	attempt    int32
	errText    string
	finishedAt string
	detailsURL string
}

func fingerprintAutoRun(run storage.AutomationRun) autoRunFingerprint {
	finished := ""
	if !run.FinishedAt.IsZero() {
		finished = run.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	return autoRunFingerprint{
		status:     run.Status,
		attempt:    int32(run.Attempt),
		errText:    run.Error,
		finishedAt: finished,
		detailsURL: run.DetailsURL,
	}
}

type changesetFingerprint struct {
	status            string
	currentPatchsetID string
	commitID          string
	approvals         int
	title             string
	description       string
	updatedAt         string
}

func fingerprintChangeset(cs *corev1.Changeset) changesetFingerprint {
	return changesetFingerprint{
		status:            cs.GetStatus(),
		currentPatchsetID: cs.GetCurrentPatchsetId(),
		commitID:          cs.GetCommitId(),
		approvals:         len(cs.GetApprovals()),
		title:             cs.GetTitle(),
		description:       cs.GetDescription(),
		updatedAt:         cs.GetUpdatedAt(),
	}
}

func fingerprintRunner(d *corev1.AgentDaemon) string {
	if d == nil {
		return ""
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(d)
	if err != nil {
		return d.GetId() + "|" + d.GetStatus() + "|" + d.GetLastSeenAt() + "|" + d.GetDisplayName()
	}
	return string(raw)
}

func runnerDisplayLabel(d *corev1.AgentDaemon) string {
	if d == nil {
		return ""
	}
	if name := strings.TrimSpace(d.GetDisplayName()); name != "" {
		return name
	}
	if name := strings.TrimSpace(d.GetName()); name != "" {
		return name
	}
	return d.GetId()
}

func parseWatchCursor(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func parseTimestampRFC3339(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func timestampAfter(raw string, since time.Time) bool {
	if since.IsZero() {
		return false
	}
	t := parseTimestampRFC3339(raw)
	return !t.IsZero() && t.After(since)
}

func timeAfter(t, since time.Time) bool {
	return !since.IsZero() && !t.IsZero() && t.UTC().After(since)
}

func changesetChangedSince(cs *corev1.Changeset, since time.Time) bool {
	return timestampAfter(cs.GetUpdatedAt(), since) || timestampAfter(cs.GetCreatedAt(), since)
}

func checkRunChangedSince(run *corev1.CheckRun, since time.Time) bool {
	return timestampAfter(run.GetFinishedAt(), since) ||
		timestampAfter(run.GetStartedAt(), since) ||
		timestampAfter(run.GetCreatedAt(), since)
}

func autoRunChangedSince(run storage.AutomationRun, since time.Time) bool {
	return timeAfter(run.UpdatedAt, since) ||
		timeAfter(run.FinishedAt, since) ||
		timeAfter(run.StartedAt, since) ||
		timeAfter(run.CreatedAt, since)
}

func runnerChangedSince(d *corev1.AgentDaemon, since time.Time) bool {
	return timestampAfter(d.GetLastSeenAt(), since) || timestampAfter(d.GetCreatedAt(), since)
}

type watchedLogRun struct {
	runID           string
	isAutomation    bool
	isCheck         bool
	account         string
	changesetID     string
	patchsetID      string
	linkedAutoRunID string
}

type logEntry struct {
	seq       int64
	chunk     string
	createdAt time.Time
}

type watchSessionState struct {
	deps      WatchDeps
	opts      WatchSessionOptions
	sinceTime time.Time
	csIDs     []string
	runIDs    []string
	sliceRefs []*corev1.SliceRef
	accounts  []string
	logRuns   []watchedLogRun
	logByID   map[string]watchedLogRun
	dir       svckit.SubjectDirectory
	sendEvent func(*corev1.WatchEvent) error

	seenChecks  map[string]checkFingerprint
	seenRuns    map[string]autoRunFingerprint
	seenCS      map[string]changesetFingerprint
	seenNotifs  map[string]struct{}
	seenRunners map[string]string
	logOffsets  map[string]int64
}

func (st *watchSessionState) reconcile(ctx context.Context, initial bool) error {
	catchUp := !st.sinceTime.IsZero()
	emitSnapshot := !initial || st.opts.IncludeSnapshot

	for _, csID := range st.csIDs {
		cs, err := st.deps.authorizeChangesetRead(ctx, st.opts.SubjectID, csID)
		if err != nil {
			continue
		}
		fp := fingerprintChangeset(cs)
		if prev, ok := st.seenCS[csID]; !ok || prev != fp {
			st.seenCS[csID] = fp
			if emitSnapshot || (initial && catchUp && changesetChangedSince(cs, st.sinceTime)) {
				if err := st.sendEvent(&corev1.WatchEvent{
					Kind:        "changeset.updated",
					ChangesetId: csID,
					Slice:       cs.GetAuthoringSlice(),
					Account:     cs.GetAuthoringSlice().GetAccount(),
					EntityId:    csID,
					Summary:     fmt.Sprintf("changeset %s: %s", ChangesetShortLabel(cs), cs.GetStatus()),
					Changeset:   cs,
				}); err != nil {
					return err
				}
			}
		}
		if st.deps.Checks != nil {
			if runs, cerr := st.deps.Checks.ListCheckRuns(ctx, csID, cs.GetCurrentPatchsetId()); cerr == nil {
				for _, run := range runs {
					if run == nil {
						continue
					}
					cfp := fingerprintCheck(run)
					if prev, ok := st.seenChecks[run.GetId()]; !ok || prev != cfp {
						st.seenChecks[run.GetId()] = cfp
						if emitSnapshot || (initial && catchUp && checkRunChangedSince(run, st.sinceTime)) {
							if err := st.sendEvent(&corev1.WatchEvent{
								Kind:        "check.updated",
								ChangesetId: csID,
								RunId:       run.GetId(),
								Slice:       cs.GetAuthoringSlice(),
								Account:     cs.GetAuthoringSlice().GetAccount(),
								EntityId:    run.GetId(),
								Summary:     fmt.Sprintf("check %s: %s", run.GetCheckName(), run.GetStatus()),
								CheckRun:    run,
							}); err != nil {
								return err
							}
						}
					}
				}
			}
		}
		if st.deps.Automations != nil {
			if aruns, aerr := st.deps.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
				ChangesetID: csID,
				Limit:       100,
			}); aerr == nil {
				for _, run := range aruns {
					afp := fingerprintAutoRun(run)
					if prev, ok := st.seenRuns[run.ID]; !ok || prev != afp {
						st.seenRuns[run.ID] = afp
						if emitSnapshot || (initial && catchUp && autoRunChangedSince(run, st.sinceTime)) {
							if err := st.sendEvent(&corev1.WatchEvent{
								Kind:          "automation.updated",
								ChangesetId:   csID,
								RunId:         run.ID,
								Account:       run.Account,
								EntityId:      run.ID,
								Summary:       fmt.Sprintf("automation %s: %s", run.AutomationID, run.Status),
								AutomationRun: st.deps.formatAutomationRun(run),
							}); err != nil {
								return err
							}
						}
					}
				}
			}
		}
	}

	for _, runID := range st.runIDs {
		run, err := st.deps.authorizeAutomationRunRead(ctx, st.opts.SubjectID, runID)
		if err != nil {
			continue
		}
		batch := []storage.AutomationRun{*run}
		if run.Action == "steps" && st.deps.Automations != nil {
			if children, cerr := st.deps.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
				ParentRunID: run.ID,
				Limit:       200,
			}); cerr == nil {
				batch = append(batch, children...)
			}
		}
		for _, item := range batch {
			afp := fingerprintAutoRun(item)
			if prev, ok := st.seenRuns[item.ID]; !ok || prev != afp {
				st.seenRuns[item.ID] = afp
				if emitSnapshot || (initial && catchUp && autoRunChangedSince(item, st.sinceTime)) {
					if err := st.sendEvent(&corev1.WatchEvent{
						Kind:          "automation.updated",
						ChangesetId:   item.ChangesetID,
						RunId:         item.ID,
						Account:       item.Account,
						EntityId:      item.ID,
						Summary:       fmt.Sprintf("automation %s: %s", item.AutomationID, item.Status),
						AutomationRun: st.deps.formatAutomationRun(item),
					}); err != nil {
						return err
					}
				}
			}
		}
	}

	if st.opts.IncludeInbox && st.deps.Notifications != nil {
		items, _, nerr := st.deps.Notifications.ListNotifications(ctx, st.opts.SubjectID, false, watchInboxFetchLimit)
		if nerr == nil {
			// ListNotifications returns newest first; emit oldest-first so order is natural.
			for i := len(items) - 1; i >= 0; i-- {
				n := items[i]
				if _, seen := st.seenNotifs[n.ID]; seen {
					continue
				}
				st.seenNotifs[n.ID] = struct{}{}
				if initial {
					wantCatchUp := catchUp && timeAfter(n.CreatedAt, st.sinceTime)
					wantSnap := st.opts.IncludeInboxSnapshot && n.ReadAt == nil
					if !wantCatchUp && !wantSnap {
						continue
					}
				}
				if err := st.sendEvent(&corev1.WatchEvent{
					Kind:         "notification.created",
					ChangesetId:  n.ChangesetID,
					Account:      n.Account,
					EntityId:     n.ID,
					Summary:      n.Title,
					Notification: ToProto(ctx, st.dir, n),
				}); err != nil {
					return err
				}
			}
		}
	}

	for _, acct := range st.accounts {
		if err := st.reconcileAccountRunners(ctx, acct, "", "runner.updated", initial); err != nil {
			return err
		}
	}

	for _, lr := range st.logRuns {
		if err := st.tailLogRun(ctx, lr, initial); err != nil {
			return err
		}
	}

	if initial && (st.opts.IncludeSnapshot || catchUp) {
		summary := "initial snapshot complete"
		if !st.opts.IncludeSnapshot && catchUp {
			summary = "catch-up complete"
		}
		if err := st.sendEvent(&corev1.WatchEvent{
			Kind:    "snapshot",
			Summary: summary,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (st *watchSessionState) reconcileAccountRunners(ctx context.Context, account, hintDaemonID, kind string, initial bool) error {
	daemons, err := st.deps.listAccountRunners(ctx, st.opts.SubjectID, account)
	if err != nil {
		return nil
	}
	if kind == "" {
		kind = "runner.updated"
	}
	catchUp := !st.sinceTime.IsZero()
	emitSnapshot := !initial || st.opts.IncludeSnapshot
	emittedHint := false

	for _, d := range daemons {
		if d == nil || d.GetId() == "" {
			continue
		}
		key := account + "/" + d.GetId()
		fp := fingerprintRunner(d)
		prev, seen := st.seenRunners[key]
		changed := !seen || prev != fp
		st.seenRunners[key] = fp

		shouldEmit := false
		if initial {
			shouldEmit = emitSnapshot || (catchUp && runnerChangedSince(d, st.sinceTime))
		} else {
			shouldEmit = changed || (hintDaemonID != "" && d.GetId() == hintDaemonID)
		}
		if !shouldEmit {
			continue
		}
		if hintDaemonID != "" && d.GetId() == hintDaemonID {
			emittedHint = true
		}
		if err := st.sendEvent(&corev1.WatchEvent{
			Kind:     kind,
			Account:  account,
			EntityId: d.GetId(),
			Summary:  fmt.Sprintf("runner %s: %s", runnerDisplayLabel(d), d.GetStatus()),
			Runner:   d,
		}); err != nil {
			return err
		}
	}
	if !initial && hintDaemonID != "" && !emittedHint && st.deps.Agents == nil && st.deps.ListAccountRunners == nil {
		if err := st.sendEvent(&corev1.WatchEvent{
			Kind:     kind,
			Account:  account,
			EntityId: hintDaemonID,
			Summary:  fmt.Sprintf("runner %s updated", hintDaemonID),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (st *watchSessionState) handleSliceSignal(ctx context.Context, sig WatchSignal) error {
	ref := &corev1.SliceRef{Account: sig.Account, Slice: sig.Slice}
	slice, err := st.deps.authorizeSliceRead(ctx, st.opts.SubjectID, ref)
	if err != nil {
		return nil
	}
	kind := strings.TrimSpace(sig.Kind)
	if kind == "" {
		kind = "slice.updated"
	}
	entityID := strings.TrimSpace(sig.EntityID)
	ev := &corev1.WatchEvent{
		Kind:     kind,
		Slice:    slice.GetRef(),
		Account:  slice.GetRef().GetAccount(),
		EntityId: entityID,
		Summary:  strings.TrimSpace(fmt.Sprintf("%s %s/%s %s", kind, slice.GetRef().GetAccount(), slice.GetRef().GetSlice(), entityID)),
	}
	switch kind {
	case "changeset.updated":
		if entityID != "" {
			ev.ChangesetId = entityID
			if st.deps.Changesets != nil {
				if cs, cerr := st.deps.authorizeChangesetRead(ctx, st.opts.SubjectID, entityID); cerr == nil && cs != nil {
					ev.Changeset = cs
					ev.Summary = fmt.Sprintf("changeset %s: %s", ChangesetShortLabel(cs), cs.GetStatus())
				}
			}
		}
	case "review.updated":
		if entityID != "" {
			ev.ChangesetId = entityID
		}
	case "automation.updated":
		if entityID != "" {
			ev.RunId = entityID
			if st.deps.Automations != nil {
				if run, aerr := st.deps.authorizeAutomationRunRead(ctx, st.opts.SubjectID, entityID); aerr == nil && run != nil {
					ev.ChangesetId = run.ChangesetID
					ev.AutomationRun = st.deps.formatAutomationRun(*run)
					ev.Summary = fmt.Sprintf("automation %s: %s", run.AutomationID, run.Status)
				}
			}
		}
	}
	return st.sendEvent(ev)
}

func (st *watchSessionState) handleChangesetReviewSignal(ctx context.Context, csID string) error {
	cs, err := st.deps.authorizeChangesetRead(ctx, st.opts.SubjectID, csID)
	if err != nil {
		return nil
	}
	return st.sendEvent(&corev1.WatchEvent{
		Kind:        "review.updated",
		ChangesetId: cs.GetId(),
		Slice:       cs.GetAuthoringSlice(),
		Account:     cs.GetAuthoringSlice().GetAccount(),
		EntityId:    cs.GetId(),
		Summary:     fmt.Sprintf("review updated on %s", ChangesetShortLabel(cs)),
	})
}

func (st *watchSessionState) handleLogSignal(ctx context.Context, sig WatchSignal) error {
	runID := strings.TrimSpace(sig.RunID)
	meta, ok := st.logByID[runID]
	if !ok {
		return nil
	}
	lastSeq := st.logOffsets[runID]
	if sig.Chunk != "" {
		if sig.Offset > lastSeq+1 {
			if err := st.tailLogRun(ctx, meta, false); err != nil {
				return err
			}
			lastSeq = st.logOffsets[runID]
		}
		if sig.Offset > 0 {
			if sig.Offset <= lastSeq {
				return nil
			}
			st.logOffsets[runID] = sig.Offset
			return st.sendEvent(&corev1.WatchEvent{
				Kind:        "run.log",
				RunId:       runID,
				ChangesetId: meta.changesetID,
				Account:     meta.account,
				EntityId:    runID,
				LogChunk:    sig.Chunk,
				LogOffset:   sig.Offset,
			})
		}
		nextOffset := lastSeq + 1
		st.logOffsets[runID] = nextOffset
		return st.sendEvent(&corev1.WatchEvent{
			Kind:        "run.log",
			RunId:       runID,
			ChangesetId: meta.changesetID,
			Account:     meta.account,
			EntityId:    runID,
			LogChunk:    sig.Chunk,
			LogOffset:   nextOffset,
		})
	}
	return st.tailLogRun(ctx, meta, false)
}

func (st *watchSessionState) tailLogRun(ctx context.Context, meta watchedLogRun, initial bool) error {
	afterSeq := st.logOffsets[meta.runID]
	entries := st.fetchLogEntries(ctx, meta, afterSeq)
	catchUp := !st.sinceTime.IsZero()
	for _, entry := range entries {
		if entry.seq <= st.logOffsets[meta.runID] {
			continue
		}
		st.logOffsets[meta.runID] = entry.seq
		if initial {
			if !st.opts.IncludeSnapshot && !(catchUp && timeAfter(entry.createdAt, st.sinceTime)) {
				continue
			}
		}
		if err := st.sendEvent(&corev1.WatchEvent{
			Kind:        "run.log",
			RunId:       meta.runID,
			ChangesetId: meta.changesetID,
			Account:     meta.account,
			EntityId:    meta.runID,
			LogChunk:    entry.chunk,
			LogOffset:   entry.seq,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (st *watchSessionState) fetchLogEntries(ctx context.Context, meta watchedLogRun, afterSeq int64) []logEntry {
	var out []logEntry
	if meta.isAutomation && st.deps.Automations != nil {
		if logs, err := st.deps.Automations.ListAutomationRunLogs(ctx, meta.runID, afterSeq, watchLogBatchLimit); err == nil && len(logs) > 0 {
			for _, l := range logs {
				out = append(out, logEntry{seq: l.Seq, chunk: l.Chunk, createdAt: l.CreatedAt})
			}
			return out
		}
		if st.deps.Checks != nil && meta.changesetID != "" && meta.patchsetID != "" {
			if checkRuns, err := st.deps.Checks.ListCheckRuns(ctx, meta.changesetID, meta.patchsetID); err == nil {
				var latest *corev1.CheckRun
				for _, cr := range checkRuns {
					if cr.GetAutomationRunId() != meta.runID {
						continue
					}
					if latest == nil || cr.GetAttempt() >= latest.GetAttempt() {
						latest = cr
					}
				}
				if latest != nil {
					if cl, lerr := st.deps.Checks.ListCheckRunLogs(ctx, latest.GetId(), afterSeq); lerr == nil {
						for _, c := range cl {
							out = append(out, logEntry{
								seq:       c.GetSeq(),
								chunk:     c.GetChunk(),
								createdAt: parseTimestampRFC3339(c.GetCreatedAt()),
							})
						}
					}
				}
			}
		}
		return out
	}
	if meta.isCheck && st.deps.Checks != nil {
		if cl, err := st.deps.Checks.ListCheckRunLogs(ctx, meta.runID, afterSeq); err == nil && len(cl) > 0 {
			for _, c := range cl {
				out = append(out, logEntry{
					seq:       c.GetSeq(),
					chunk:     c.GetChunk(),
					createdAt: parseTimestampRFC3339(c.GetCreatedAt()),
				})
			}
			return out
		}
		if meta.linkedAutoRunID != "" && st.deps.Automations != nil {
			if logs, err := st.deps.Automations.ListAutomationRunLogs(ctx, meta.linkedAutoRunID, afterSeq, watchLogBatchLimit); err == nil {
				for _, l := range logs {
					out = append(out, logEntry{seq: l.Seq, chunk: l.Chunk, createdAt: l.CreatedAt})
				}
			}
		}
	}
	return out
}

func (d WatchDeps) listAccountRunners(ctx context.Context, subjectID, account string) ([]*corev1.AgentDaemon, error) {
	if err := svckit.AuthorizeAccount(ctx, d.Auth, subjectID, account, authz.ActionRead); err != nil {
		return nil, err
	}
	if d.ListAccountRunners != nil {
		return d.ListAccountRunners(ctx, subjectID, account)
	}
	if d.Agents == nil {
		return nil, nil
	}
	return d.Agents.ListDaemonsForAccounts(ctx, []string{account})
}
