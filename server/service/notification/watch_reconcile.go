package notification

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/eventbus"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/protobuf/proto"
)

type checkFingerprint struct {
	status           string
	attempt          int32
	exitCode         int32
	summary          string
	startedAt        string
	finishedAt       string
	daemonID         string
	detailsURL       string
	annotationsCount int
}

func fingerprintCheck(run *corev1.CheckRun) checkFingerprint {
	return checkFingerprint{
		status:           run.GetStatus(),
		attempt:          run.GetAttempt(),
		exitCode:         run.GetExitCode(),
		summary:          run.GetSummary(),
		startedAt:        run.GetStartedAt(),
		finishedAt:       run.GetFinishedAt(),
		daemonID:         run.GetDaemonId(),
		detailsURL:       run.GetDetailsUrl(),
		annotationsCount: len(run.GetAnnotations()),
	}
}

type autoRunFingerprint struct {
	status      string
	attempt     int32
	errText     string
	startedAt   string
	finishedAt  string
	detailsURL  string
	outputsHash string
}

func hashStringMap(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(m[k]))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fingerprintAutoRun(run storage.AutomationRun) autoRunFingerprint {
	started := ""
	if !run.StartedAt.IsZero() {
		started = run.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	finished := ""
	if !run.FinishedAt.IsZero() {
		finished = run.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	return autoRunFingerprint{
		status:      run.Status,
		attempt:     int32(run.Attempt),
		errText:     run.Error,
		startedAt:   started,
		finishedAt:  finished,
		detailsURL:  run.DetailsURL,
		outputsHash: hashStringMap(run.Outputs),
	}
}

type changesetFingerprint struct {
	status                string
	currentPatchsetID     string
	commitID              string
	approvalSubjects      string
	submitBlockedReason   string
	externalPR            string
	unresolvedThreadCount int32
	changesRequestedCount int32
	title                 string
	description           string
	updatedAt             string
}

func fingerprintChangeset(cs *corev1.Changeset) changesetFingerprint {
	approvals := cs.GetApprovals()
	var approvalSubjects string
	if len(approvals) > 0 {
		ids := make([]string, 0, len(approvals))
		for _, a := range approvals {
			if a == nil {
				continue
			}
			ids = append(ids, a.GetPatchsetId()+":"+a.GetSubjectId())
		}
		sort.Strings(ids)
		approvalSubjects = strings.Join(ids, ",")
	}
	var extPR string
	if pr := cs.GetExternalPr(); pr != nil {
		extPR = fmt.Sprintf("%d|%s|%s|%s", pr.GetNumber(), pr.GetState(), pr.GetUrl(), pr.GetMergeCommitSha())
	}
	return changesetFingerprint{
		status:                cs.GetStatus(),
		currentPatchsetID:     cs.GetCurrentPatchsetId(),
		commitID:              cs.GetCommitId(),
		approvalSubjects:      approvalSubjects,
		submitBlockedReason:   cs.GetSubmitBlockedReason(),
		externalPR:            extPR,
		unresolvedThreadCount: cs.GetUnresolvedThreadCount(),
		changesRequestedCount: cs.GetChangesRequestedCount(),
		title:                 cs.GetTitle(),
		description:           cs.GetDescription(),
		updatedAt:             cs.GetUpdatedAt(),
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

type parsedWatchCursor struct {
	sinceTime   time.Time
	sinceSeq    int64
	hasSinceSeq bool
}

func parseWatchCursor(raw string) (parsedWatchCursor, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return parsedWatchCursor{}, nil
	}
	if seq, isSeq, err := eventbus.ParseSeqCursor(raw); isSeq {
		if err != nil {
			return parsedWatchCursor{}, err
		}
		return parsedWatchCursor{sinceSeq: seq, hasSinceSeq: true}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsedWatchCursor{sinceTime: t.UTC()}, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return parsedWatchCursor{}, err
	}
	return parsedWatchCursor{sinceTime: t.UTC()}, nil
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

const domainEventReplayLimit = 500

type watchSessionState struct {
	deps        WatchDeps
	opts        WatchSessionOptions
	eventBus    *eventbus.Bus
	sinceTime   time.Time
	sinceSeq    int64
	hasSinceSeq bool
	csIDs       []string
	csSet       map[string]bool
	runIDs      []string
	runSet      map[string]bool
	sliceRefs   []*corev1.SliceRef
	sliceByKey  map[string]*corev1.SliceRef
	accounts    []string
	accountSet  map[string]bool
	logRuns     []watchedLogRun
	logByID     map[string]watchedLogRun
	dir         svckit.SubjectDirectory
	sendEvent   func(*corev1.WatchEvent) error
	advanceSeq  func(int64)

	seenChecks  map[string]checkFingerprint
	seenRuns    map[string]autoRunFingerprint
	seenCS      map[string]changesetFingerprint
	seenNotifs  map[string]string
	seenRunners map[string]string
	logOffsets  map[string]int64
	forceCS     map[string]bool

	lastNotifEmitted int
}

func (st *watchSessionState) sendEventWithSeq(ev *corev1.WatchEvent, seq int64) error {
	if seq > 0 && st.eventBus != nil {
		if st.advanceSeq != nil {
			st.advanceSeq(seq)
		}
		if ev.Cursor == "" {
			ev.Cursor = eventbus.FormatSeqCursor(seq)
		}
	}
	return st.sendEvent(ev)
}

func (st *watchSessionState) reconcile(ctx context.Context, initial bool) error {
	st.lastNotifEmitted = 0
	catchUpTime := !st.sinceTime.IsZero()
	catchUp := catchUpTime || st.hasSinceSeq
	emitSnapshot := !initial || st.opts.IncludeSnapshot

	var (
		catchUpCS          map[string]bool
		catchUpChecksCS    map[string]bool
		catchUpRunsCS      map[string]bool
		catchUpRunIDs      map[string]bool
		catchUpRunnerAccts map[string]bool
		catchUpNotifIDs    map[string]string
		inboxGenericUpdate bool
		snapshotLatestSeq  int64
	)

	if st.eventBus != nil {
		earliest, latest, boundsErr := st.eventBus.SeqBounds(ctx)
		if boundsErr == nil {
			snapshotLatestSeq = latest
			if !initial && st.advanceSeq != nil && latest > 0 {
				st.advanceSeq(latest)
			}
		}
		if initial && st.hasSinceSeq {
			if boundsErr == nil && st.sinceSeq > 0 && ((earliest > 0 && st.sinceSeq < earliest) || latest < st.sinceSeq) {
				if st.advanceSeq != nil && latest > 0 {
					st.advanceSeq(latest)
				}
				if err := st.sendEvent(&corev1.WatchEvent{
					Kind:    "resync",
					Summary: "watch cursor expired; resync required",
				}); err != nil {
					return err
				}
			} else {
				filter := storage.DomainEventFilter{
					ChangesetIDs: st.csIDs,
					RunIDs:       st.runIDs,
					Accounts:     st.accounts,
				}
				if len(st.sliceRefs) > 0 {
					keys := make([]string, 0, len(st.sliceRefs))
					for _, ref := range st.sliceRefs {
						if _, _, key := normalizeSliceKey(ref.GetAccount(), ref.GetSlice()); key != "" {
							keys = append(keys, key)
						}
					}
					filter.SliceKeys = keys
				}
				if st.opts.IncludeInbox {
					filter.RecipientSubjectID = st.opts.SubjectID
				}
				if !filter.Empty() {
					evs, rerr := st.eventBus.AfterSeq(ctx, st.sinceSeq, filter, domainEventReplayLimit)
					if rerr == nil {
						catchUpCS = map[string]bool{}
						catchUpChecksCS = map[string]bool{}
						catchUpRunsCS = map[string]bool{}
						catchUpRunIDs = map[string]bool{}
						catchUpRunnerAccts = map[string]bool{}
						catchUpNotifIDs = map[string]string{}
						for _, dev := range evs {
							if st.advanceSeq != nil && dev.Seq > 0 {
								st.advanceSeq(dev.Seq)
							}
							if dev.SliceKey != "" {
								if ref, ok := st.sliceByKey[dev.SliceKey]; ok {
									if err := st.handleSliceSignal(ctx, WatchSignal{
										Kind:     dev.Kind,
										Account:  ref.GetAccount(),
										Slice:    ref.GetSlice(),
										EntityID: dev.EntityID,
										Seq:      dev.Seq,
									}); err != nil {
										return err
									}
								}
							}
							if dev.ChangesetID != "" && st.csSet[dev.ChangesetID] {
								switch dev.Kind {
								case "review.updated":
									if err := st.handleChangesetReviewSignal(ctx, dev.ChangesetID, dev.Seq); err != nil {
										return err
									}
								case "check.updated":
									catchUpChecksCS[dev.ChangesetID] = true
								case "automation.updated":
									catchUpRunsCS[dev.ChangesetID] = true
								default:
									catchUpCS[dev.ChangesetID] = true
								}
							}
							if dev.RunID != "" && st.runSet[dev.RunID] {
								catchUpRunIDs[dev.RunID] = true
							}
							if st.opts.IncludeInbox && dev.RecipientSubjectID == st.opts.SubjectID {
								if dev.EntityID != "" {
									catchUpNotifIDs[dev.EntityID] = dev.Kind
								} else if dev.Kind == "notification.updated" {
									inboxGenericUpdate = true
								}
							}
							if dev.Account != "" && st.accountSet[dev.Account] && dev.Kind == "runner.updated" {
								catchUpRunnerAccts[dev.Account] = true
							}
						}
						if len(evs) >= domainEventReplayLimit {
							if err := st.sendEvent(&corev1.WatchEvent{
								Kind:    "resync",
								Summary: "catch-up truncated; resync required",
							}); err != nil {
								return err
							}
						}
					}
				}
			}
			if st.advanceSeq != nil && snapshotLatestSeq > 0 {
				st.advanceSeq(snapshotLatestSeq)
			}
		} else if initial && st.advanceSeq != nil && snapshotLatestSeq > 0 {
			st.advanceSeq(snapshotLatestSeq)
		}
	}

	for _, csID := range st.csIDs {
		cs, err := st.deps.authorizeChangesetRead(ctx, st.opts.SubjectID, csID)
		if err != nil {
			continue
		}
		fp := fingerprintChangeset(cs)
		forced := st.forceCS[csID]
		if prev, ok := st.seenCS[csID]; !ok || prev != fp || forced {
			shouldEmit := emitSnapshot || forced || (initial && ((catchUpTime && changesetChangedSince(cs, st.sinceTime)) || catchUpCS[csID]))
			if shouldEmit {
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
			st.seenCS[csID] = fp
			delete(st.forceCS, csID)
		}
		if st.deps.Checks != nil {
			if runs, cerr := st.deps.Checks.ListCheckRuns(ctx, csID, cs.GetCurrentPatchsetId()); cerr == nil {
				for _, run := range runs {
					if run == nil {
						continue
					}
					cfp := fingerprintCheck(run)
					if prev, ok := st.seenChecks[run.GetId()]; !ok || prev != cfp {
						shouldEmit := emitSnapshot || (initial && ((catchUpTime && checkRunChangedSince(run, st.sinceTime)) || catchUpChecksCS[csID]))
						if shouldEmit {
							access, aerr := st.deps.runAuthorizer().AuthorizeCheckRun(ctx, st.opts.SubjectID, run)
							if aerr != nil || !access.ViewSummary {
								continue
							}
							outCheck := run
							if !access.ViewDetails {
								outCheck = svckit.RedactCheckRunSummary(run)
							}
							if err := st.sendEvent(&corev1.WatchEvent{
								Kind:        "check.updated",
								ChangesetId: csID,
								RunId:       run.GetId(),
								Slice:       cs.GetAuthoringSlice(),
								Account:     cs.GetAuthoringSlice().GetAccount(),
								EntityId:    run.GetId(),
								Summary:     fmt.Sprintf("check %s: %s", run.GetCheckName(), run.GetStatus()),
								CheckRun:    outCheck,
							}); err != nil {
								return err
							}
						}
						st.seenChecks[run.GetId()] = cfp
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
						shouldEmit := emitSnapshot || (initial && ((catchUpTime && autoRunChangedSince(run, st.sinceTime)) || catchUpRunsCS[csID]))
						if shouldEmit {
							access, accErr := st.deps.authorizeAutomationRunAccess(ctx, st.opts.SubjectID, run)
							if accErr != nil || !access.ViewSummary {
								continue
							}
							if err := st.sendEvent(&corev1.WatchEvent{
								Kind:          "automation.updated",
								ChangesetId:   csID,
								RunId:         run.ID,
								Account:       run.Account,
								EntityId:      run.ID,
								Summary:       fmt.Sprintf("automation %s: %s", run.AutomationID, run.Status),
								AutomationRun: st.deps.formatAutomationRunForAccess(run, access),
							}); err != nil {
								return err
							}
						}
						st.seenRuns[run.ID] = afp
					}
				}
			}
		}
	}

	for _, runID := range st.runIDs {
		run, access, err := st.deps.authorizeAutomationRunRead(ctx, st.opts.SubjectID, runID)
		if err != nil {
			continue
		}
		batch := []storage.AutomationRun{*run}
		if run.Action == "steps" && access.ViewDetails && st.deps.Automations != nil {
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
				shouldEmit := emitSnapshot || (initial && ((catchUpTime && autoRunChangedSince(item, st.sinceTime)) || catchUpRunIDs[item.ID] || catchUpRunIDs[item.ParentRunID]))
				if shouldEmit {
					if err := st.sendEvent(&corev1.WatchEvent{
						Kind:          "automation.updated",
						ChangesetId:   item.ChangesetID,
						RunId:         item.ID,
						Account:       item.Account,
						EntityId:      item.ID,
						Summary:       fmt.Sprintf("automation %s: %s", item.AutomationID, item.Status),
						AutomationRun: st.deps.formatAutomationRunForAccess(item, access),
					}); err != nil {
						return err
					}
				}
				st.seenRuns[item.ID] = afp
			}
		}
	}

	if st.opts.IncludeInbox && st.deps.Notifications != nil {
		items, _, nerr := st.deps.Notifications.ListNotifications(ctx, st.opts.SubjectID, false, watchInboxFetchLimit)
		if nerr == nil {
			// ListNotifications returns newest first; emit oldest-first so order is natural.
			for i := len(items) - 1; i >= 0; i-- {
				n := items[i]
				readAtKey := ""
				if n.ReadAt != nil {
					readAtKey = n.ReadAt.UTC().Format(time.RFC3339Nano)
				}
				prevReadAt, seen := st.seenNotifs[n.ID]
				if seen && prevReadAt == readAtKey {
					continue
				}
				evKind := "notification.created"
				if seen {
					evKind = "notification.updated"
				} else if k := catchUpNotifIDs[n.ID]; k != "" {
					evKind = k
				}
				shouldEmit := true
				if initial {
					wantCatchUp := (catchUpTime && (timeAfter(n.CreatedAt, st.sinceTime) || (n.ReadAt != nil && timeAfter(*n.ReadAt, st.sinceTime)))) ||
						catchUpNotifIDs[n.ID] != ""
					wantSnap := st.opts.IncludeInboxSnapshot && n.ReadAt == nil
					shouldEmit = wantCatchUp || wantSnap
				}
				if shouldEmit {
					if err := st.sendEvent(&corev1.WatchEvent{
						Kind:         evKind,
						ChangesetId:  n.ChangesetID,
						Account:      n.Account,
						EntityId:     n.ID,
						Summary:      n.Title,
						Notification: ToProto(ctx, st.dir, n),
					}); err != nil {
						return err
					}
					st.lastNotifEmitted++
				}
				st.seenNotifs[n.ID] = readAtKey
			}
		}
		if inboxGenericUpdate && st.lastNotifEmitted == 0 {
			if err := st.sendEvent(&corev1.WatchEvent{
				Kind:    "notification.updated",
				Summary: "inbox updated",
			}); err != nil {
				return err
			}
			st.lastNotifEmitted++
		}
	}

	for _, acct := range st.accounts {
		if err := st.reconcileAccountRunners(ctx, acct, "", "runner.updated", initial, catchUpRunnerAccts[acct]); err != nil {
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

func (st *watchSessionState) reconcileAccountRunners(ctx context.Context, account, hintDaemonID, kind string, initial bool, forceCatchUp bool) error {
	daemons, err := st.deps.listAccountRunners(ctx, st.opts.SubjectID, account)
	if err != nil {
		return nil
	}
	if kind == "" {
		kind = "runner.updated"
	}
	catchUpTime := !st.sinceTime.IsZero()
	emitSnapshot := !initial || st.opts.IncludeSnapshot
	emittedHint := false
	present := make(map[string]struct{}, len(daemons))

	for _, d := range daemons {
		if d == nil || d.GetId() == "" {
			continue
		}
		key := account + "/" + d.GetId()
		present[key] = struct{}{}
		fp := fingerprintRunner(d)
		prev, seen := st.seenRunners[key]
		changed := !seen || prev != fp

		shouldEmit := false
		if initial {
			shouldEmit = emitSnapshot || forceCatchUp || (catchUpTime && runnerChangedSince(d, st.sinceTime))
		} else {
			shouldEmit = changed || (hintDaemonID != "" && d.GetId() == hintDaemonID)
		}
		if shouldEmit {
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
		st.seenRunners[key] = fp
	}

	// Detect runners that were previously seen under account and have since been deleted.
	prefix := account + "/"
	var removedKeys []string
	for key := range st.seenRunners {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if _, ok := present[key]; !ok {
			removedKeys = append(removedKeys, key)
		}
	}
	sort.Strings(removedKeys)
	for _, key := range removedKeys {
		removedID := strings.TrimPrefix(key, prefix)
		if !initial {
			if hintDaemonID != "" && removedID == hintDaemonID {
				emittedHint = true
			}
			if err := st.sendEvent(&corev1.WatchEvent{
				Kind:     "runner.updated",
				Account:  account,
				EntityId: removedID,
				Summary:  fmt.Sprintf("runner %s removed", removedID),
			}); err != nil {
				return err
			}
		}
		delete(st.seenRunners, key)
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
				if run, access, aerr := st.deps.authorizeAutomationRunRead(ctx, st.opts.SubjectID, entityID); aerr == nil && run != nil {
					ev.ChangesetId = run.ChangesetID
					ev.AutomationRun = st.deps.formatAutomationRunForAccess(*run, access)
					ev.Summary = fmt.Sprintf("automation %s: %s", run.AutomationID, run.Status)
				}
			}
		}
	}
	return st.sendEventWithSeq(ev, sig.Seq)
}

func (st *watchSessionState) handleChangesetReviewSignal(ctx context.Context, csID string, seq int64) error {
	cs, err := st.deps.authorizeChangesetRead(ctx, st.opts.SubjectID, csID)
	if err != nil {
		return nil
	}
	return st.sendEventWithSeq(&corev1.WatchEvent{
		Kind:        "review.updated",
		ChangesetId: cs.GetId(),
		Slice:       cs.GetAuthoringSlice(),
		Account:     cs.GetAuthoringSlice().GetAccount(),
		EntityId:    cs.GetId(),
		Summary:     fmt.Sprintf("review updated on %s", ChangesetShortLabel(cs)),
	}, seq)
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
			if err := st.sendEvent(&corev1.WatchEvent{
				Kind:        "run.log",
				RunId:       runID,
				ChangesetId: meta.changesetID,
				Account:     meta.account,
				EntityId:    runID,
				LogChunk:    sig.Chunk,
				LogOffset:   sig.Offset,
			}); err != nil {
				return err
			}
			st.logOffsets[runID] = sig.Offset
			return nil
		}
		nextOffset := lastSeq + 1
		if err := st.sendEvent(&corev1.WatchEvent{
			Kind:        "run.log",
			RunId:       runID,
			ChangesetId: meta.changesetID,
			Account:     meta.account,
			EntityId:    runID,
			LogChunk:    sig.Chunk,
			LogOffset:   nextOffset,
		}); err != nil {
			return err
		}
		st.logOffsets[runID] = nextOffset
		return nil
	}
	return st.tailLogRun(ctx, meta, false)
}

func (st *watchSessionState) tailLogRun(ctx context.Context, meta watchedLogRun, initial bool) error {
	afterSeq := st.logOffsets[meta.runID]
	entries := st.fetchLogEntries(ctx, meta, afterSeq)
	catchUpTime := !st.sinceTime.IsZero()
	for _, entry := range entries {
		if entry.seq <= st.logOffsets[meta.runID] {
			continue
		}
		shouldEmit := true
		if initial {
			shouldEmit = st.opts.IncludeSnapshot || (catchUpTime && timeAfter(entry.createdAt, st.sinceTime))
		}
		if shouldEmit {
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
		st.logOffsets[meta.runID] = entry.seq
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
