package notification

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/eventbus"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type verdictFingerprint struct {
	status           string
	generation       int
	activeEvidence   string
	overrideEvidence string
	updatedAt        string
}

func fingerprintVerdict(v storage.CheckVerdictRecord) verdictFingerprint {
	return verdictFingerprint{
		status:           v.Status,
		generation:       v.VerdictGeneration,
		activeEvidence:   v.ActiveEvidenceID,
		overrideEvidence: v.OverrideEvidenceID,
		updatedAt:        v.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

type workflowRunFingerprint struct {
	phase         string
	waitingReason string
	conclusion    string
	reason        string
	attempt       int
	epoch         int
	errText       string
	startedAt     string
	finishedAt    string
	detailsURL    string
	updatedAt     string
}

func fingerprintWorkflowRun(run storage.WorkflowRunRecord) workflowRunFingerprint {
	var started, finished string
	if run.StartedAt != nil && !run.StartedAt.IsZero() {
		started = run.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
		finished = run.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	return workflowRunFingerprint{
		phase:         run.Phase,
		waitingReason: run.WaitingReason,
		conclusion:    run.Conclusion,
		reason:        run.Reason,
		attempt:       run.Attempt,
		epoch:         run.ExecutionEpoch,
		errText:       run.ErrorMessage,
		startedAt:     started,
		finishedAt:    finished,
		detailsURL:    run.DetailsURL,
		updatedAt:     run.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

type changesetFingerprint struct {
	status                string
	currentPatchsetID     string
	commitID              string
	approvalSubjects      string
	submitBlockedReason   string
	externalPR            string
	reviewThreadCount     int32
	unresolvedThreadCount int32
	reviewCount           int32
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
			if a != nil {
				ids = append(ids, a.GetPatchsetId()+":"+a.GetSubjectId())
			}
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
		reviewThreadCount:     cs.GetReviewThreadCount(),
		unresolvedThreadCount: cs.GetUnresolvedThreadCount(),
		reviewCount:           cs.GetReviewCount(),
		changesRequestedCount: cs.GetChangesRequestedCount(),
		title:                 cs.GetTitle(),
		description:           cs.GetDescription(),
		updatedAt:             cs.GetUpdatedAt(),
	}
}

func fingerprintRunner(r *corev1.Runner) string {
	if r == nil {
		return ""
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(r)
	if err != nil {
		return r.GetId() + "|" + r.GetStatus() + "|" + r.GetLastSeenAt() + "|" + r.GetDisplayName()
	}
	return string(raw)
}

func runnerDisplayLabel(r *corev1.Runner) string {
	if r == nil {
		return ""
	}
	if name := strings.TrimSpace(r.GetDisplayName()); name != "" {
		return name
	}
	if name := strings.TrimSpace(r.GetName()); name != "" {
		return name
	}
	return r.GetId()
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

func workflowRunChangedSince(run storage.WorkflowRunRecord, since time.Time) bool {
	if timeAfter(run.UpdatedAt, since) || timeAfter(run.CreatedAt, since) {
		return true
	}
	if run.FinishedAt != nil && timeAfter(*run.FinishedAt, since) {
		return true
	}
	if run.StartedAt != nil && timeAfter(*run.StartedAt, since) {
		return true
	}
	return false
}

func runnerChangedSince(r *corev1.Runner, since time.Time) bool {
	return timestampAfter(r.GetLastSeenAt(), since) || timestampAfter(r.GetCreatedAt(), since)
}

const (
	watchAccountWorkflowFetchLimit = 50
	domainEventReplayLimit         = 500
)

type watchedLogRun struct {
	runID       string
	account     string
	changesetID string
	patchsetID  string
	lastAuthAt  time.Time
}

type watchSessionState struct {
	deps           WatchDeps
	opts           WatchSessionOptions
	eventBus       *eventbus.Bus
	sinceTime      time.Time
	sinceSeq       int64
	hasSinceSeq    bool
	csIDs          []string
	csSet          map[string]bool
	runIDs         []string
	runSet         map[string]bool
	sliceRefs      []*corev1.SliceRef
	sliceByKey     map[string]*corev1.SliceRef
	accounts       []string
	accountSet     map[string]bool
	acctWfAccounts []string
	acctWfSet      map[string]bool
	logRuns        []watchedLogRun
	logByID        map[string]watchedLogRun
	dir            svckit.SubjectDirectory
	sendEvent      func(*corev1.WatchEvent) error
	advanceSeq     func(int64)
	targetUnsubs   map[string]func()

	seenVerdicts   map[string]verdictFingerprint
	seenRuns       map[string]workflowRunFingerprint
	seenAcctRuns   map[string]workflowRunFingerprint
	seenCS         map[string]changesetFingerprint
	seenNotifs     map[string]string
	seenRunners    map[string]string
	logOffsets     map[string]int64
	logHasAfterSeq map[string]bool
	forceCS        map[string]bool

	lastNotifEmitted int
}

func isAuthRevoked(err error) bool {
	if err == nil {
		return false
	}
	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unauthenticated, codes.NotFound:
		return true
	}
	return false
}

func (st *watchSessionState) unsubTopic(topic string) {
	if unsub, ok := st.targetUnsubs[topic]; ok {
		delete(st.targetUnsubs, topic)
		if unsub != nil {
			unsub()
		}
	}
}

func removeStringFromSlice(items []string, target string) []string {
	out := items[:0]
	for _, item := range items {
		if item != target {
			out = append(out, item)
		}
	}
	return out
}

func (st *watchSessionState) dropChangeset(csID string) {
	delete(st.csSet, csID)
	delete(st.seenCS, csID)
	delete(st.forceCS, csID)
	st.csIDs = removeStringFromSlice(st.csIDs, csID)
	st.unsubTopic(watchTopicChangeset(csID))
}

func (st *watchSessionState) dropWorkflowRun(runID string) {
	delete(st.runSet, runID)
	delete(st.seenRuns, runID)
	st.runIDs = removeStringFromSlice(st.runIDs, runID)
	st.unsubTopic(watchTopicWorkflowRun(runID))
}

func (st *watchSessionState) dropSlice(key string) {
	ref, ok := st.sliceByKey[key]
	delete(st.sliceByKey, key)
	if ok && ref != nil {
		st.unsubTopic(watchTopicSlice(ref.GetAccount(), ref.GetSlice()))
	} else if key != "" {
		st.unsubTopic("slice:" + key)
	}
	kept := st.sliceRefs[:0]
	for _, r := range st.sliceRefs {
		if _, _, k := normalizeSliceKey(r.GetAccount(), r.GetSlice()); k != key {
			kept = append(kept, r)
		}
	}
	st.sliceRefs = kept
}

func (st *watchSessionState) dropAccountRunners(acct string) {
	acct = strings.ToLower(strings.TrimSpace(acct))
	delete(st.accountSet, acct)
	st.accounts = removeStringFromSlice(st.accounts, acct)
	prefix := acct + "/"
	for key := range st.seenRunners {
		if strings.HasPrefix(key, prefix) {
			delete(st.seenRunners, key)
		}
	}
	st.unsubTopic(watchTopicRunners(acct))
}

func (st *watchSessionState) dropAccountWorkflows(acct string) {
	acct = strings.ToLower(strings.TrimSpace(acct))
	delete(st.acctWfSet, acct)
	st.acctWfAccounts = removeStringFromSlice(st.acctWfAccounts, acct)
	st.unsubTopic(watchTopicAccountWorkflows(acct))
}

func (st *watchSessionState) dropLogRun(runID string) {
	delete(st.logByID, runID)
	delete(st.logOffsets, runID)
	delete(st.logHasAfterSeq, runID)
	kept := st.logRuns[:0]
	for _, lr := range st.logRuns {
		if lr.runID != runID {
			kept = append(kept, lr)
		}
	}
	st.logRuns = kept
	st.unsubTopic(watchTopicRunLog(runID))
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
	catchUp := catchUpTime || st.hasSinceSeq || len(st.logHasAfterSeq) > 0
	emitSnapshot := !initial || st.opts.IncludeSnapshot

	var (
		catchUpCS          map[string]bool
		catchUpChecksCS    map[string]bool
		catchUpRunsCS      map[string]bool
		catchUpRunIDs      map[string]bool
		catchUpRunnerAccts map[string]bool
		catchUpAcctWfRuns  map[string]map[string]bool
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
				if err := st.sendEvent(&corev1.WatchEvent{Kind: "resync", Summary: "watch cursor expired; resync required"}); err != nil {
					return err
				}
			} else {
				acctFilter := make([]string, 0, len(st.accounts)+len(st.acctWfAccounts))
				acctSeen := make(map[string]struct{}, len(st.accounts)+len(st.acctWfAccounts))
				for _, a := range append(append([]string(nil), st.accounts...), st.acctWfAccounts...) {
					if _, dup := acctSeen[a]; !dup {
						acctSeen[a] = struct{}{}
						acctFilter = append(acctFilter, a)
					}
				}
				filter := storage.DomainEventFilter{
					ChangesetIDs: st.csIDs,
					RunIDs:       st.runIDs,
					Accounts:     acctFilter,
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
					if evs, rerr := st.eventBus.AfterSeq(ctx, st.sinceSeq, filter, domainEventReplayLimit); rerr == nil {
						catchUpCS = map[string]bool{}
						catchUpChecksCS = map[string]bool{}
						catchUpRunsCS = map[string]bool{}
						catchUpRunIDs = map[string]bool{}
						catchUpRunnerAccts = map[string]bool{}
						catchUpAcctWfRuns = map[string]map[string]bool{}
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
								case "run.updated":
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
							if dev.Account != "" && st.acctWfSet[dev.Account] &&
								(dev.Kind == "run.updated" || dev.Kind == "account.workflows.updated") &&
								dev.RunID != "" {
								if catchUpAcctWfRuns[dev.Account] == nil {
									catchUpAcctWfRuns[dev.Account] = map[string]bool{}
								}
								catchUpAcctWfRuns[dev.Account][dev.RunID] = true
							}
						}
						if len(evs) >= domainEventReplayLimit {
							if err := st.sendEvent(&corev1.WatchEvent{Kind: "resync", Summary: "catch-up truncated; resync required"}); err != nil {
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

	for _, csID := range append([]string(nil), st.csIDs...) {
		cs, err := st.deps.authorizeChangesetRead(ctx, st.opts.SubjectID, csID)
		if err != nil {
			if isAuthRevoked(err) {
				st.dropChangeset(csID)
			}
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

		if st.deps.Workflows != nil {
			if subj, serr := st.deps.Workflows.GetValidationSubjectByPatchset(ctx, csID, cs.GetCurrentPatchsetId()); serr == nil && subj.ActiveRequirementSetID != "" {
				if verdicts, verr := st.deps.Workflows.ListCheckVerdicts(ctx, subj.ActiveRequirementSetID); verr == nil {
					for _, v := range verdicts {
						vKey := v.RequirementSetID + "/" + v.CheckKey
						vfp := fingerprintVerdict(v)
						if prev, ok := st.seenVerdicts[vKey]; !ok || prev != vfp {
							shouldEmit := emitSnapshot || (initial && ((catchUpTime && timeAfter(v.UpdatedAt, st.sinceTime)) || catchUpChecksCS[csID]))
							if shouldEmit {
								if err := st.sendEvent(&corev1.WatchEvent{
									Kind:        "check.updated",
									ChangesetId: csID,
									Slice:       cs.GetAuthoringSlice(),
									Account:     cs.GetAuthoringSlice().GetAccount(),
									EntityId:    v.CheckKey,
									Summary:     fmt.Sprintf("check %s: %s", v.CheckKey, v.Status),
									CheckVerdict: &corev1.CheckVerdict{
										CheckKey:          v.CheckKey,
										RequirementSetId:  v.RequirementSetID,
										SubjectId:         v.SubjectID,
										ChangesetId:       csID,
										PatchsetId:        cs.GetCurrentPatchsetId(),
										Status:            v.Status,
										VerdictGeneration: int64(v.VerdictGeneration),
										UpdatedAt:         svckit.FormatTime(v.UpdatedAt),
									},
								}); err != nil {
									return err
								}
							}
							st.seenVerdicts[vKey] = vfp
						}
					}
				}
			}
			if runs, _, rerr := st.deps.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
				ChangesetID: csID,
				Limit:       100,
			}); rerr == nil {
				for _, run := range runs {
					rfp := fingerprintWorkflowRun(run)
					if prev, ok := st.seenRuns[run.ID]; !ok || prev != rfp {
						shouldEmit := emitSnapshot || (initial && ((catchUpTime && workflowRunChangedSince(run, st.sinceTime)) || catchUpRunsCS[csID]))
						if shouldEmit {
							access, accErr := st.deps.authorizeWorkflowRunAccess(ctx, st.opts.SubjectID, run)
							if accErr != nil || !access.ViewSummary {
								continue
							}
							if err := st.sendEvent(&corev1.WatchEvent{
								Kind:        "run.updated",
								ChangesetId: csID,
								RunId:       run.ID,
								Account:     run.AccountID,
								EntityId:    run.ID,
								Summary:     fmt.Sprintf("workflow %s: %s", run.WorkflowID, runDisplayState(run)),
								WorkflowRun: st.deps.formatWorkflowRunForAccess(ctx, run, access),
							}); err != nil {
								return err
							}
						}
						st.seenRuns[run.ID] = rfp
					}
				}
			}
		}
	}

	for _, runID := range append([]string(nil), st.runIDs...) {
		run, access, err := st.deps.authorizeWorkflowRunRead(ctx, st.opts.SubjectID, runID)
		if err != nil {
			if isAuthRevoked(err) {
				st.dropWorkflowRun(runID)
			}
			continue
		}
		batch := []storage.WorkflowRunRecord{*run}
		if run.Action == "steps" && access.ViewDetails && st.deps.Workflows != nil {
			if children, cerr := st.deps.Workflows.ListChildRuns(ctx, run.ID); cerr == nil {
				batch = append(batch, children...)
			}
		}
		for _, item := range batch {
			rfp := fingerprintWorkflowRun(item)
			if prev, ok := st.seenRuns[item.ID]; !ok || prev != rfp {
				shouldEmit := emitSnapshot || (initial && ((catchUpTime && workflowRunChangedSince(item, st.sinceTime)) || catchUpRunIDs[item.ID] || catchUpRunIDs[item.ParentRunID]))
				if shouldEmit {
					if err := st.sendEvent(&corev1.WatchEvent{
						Kind:        "run.updated",
						ChangesetId: item.ChangesetID,
						RunId:       item.ID,
						Account:     item.AccountID,
						EntityId:    item.ID,
						Summary:     fmt.Sprintf("workflow %s: %s", item.WorkflowID, runDisplayState(item)),
						WorkflowRun: st.deps.formatWorkflowRunForAccess(ctx, item, access),
					}); err != nil {
						return err
					}
				}
				st.seenRuns[item.ID] = rfp
			}
		}
	}

	if !initial {
		for _, ref := range append([]*corev1.SliceRef(nil), st.sliceRefs...) {
			if _, err := st.deps.authorizeSliceRead(ctx, st.opts.SubjectID, ref); err != nil && isAuthRevoked(err) {
				if _, _, key := normalizeSliceKey(ref.GetAccount(), ref.GetSlice()); key != "" {
					st.dropSlice(key)
				}
			}
		}
	}

	if st.opts.IncludeInbox && st.deps.Notifications != nil {
		items, _, nerr := st.deps.Notifications.ListNotifications(ctx, st.opts.SubjectID, false, watchInboxFetchLimit)
		if nerr == nil {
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
			if err := st.sendEvent(&corev1.WatchEvent{Kind: "notification.updated", Summary: "inbox updated"}); err != nil {
				return err
			}
			st.lastNotifEmitted++
		}
	}

	for _, acct := range append([]string(nil), st.accounts...) {
		if err := st.reconcileAccountRunners(ctx, acct, "", "runner.updated", initial, catchUpRunnerAccts[acct]); err != nil {
			return err
		}
	}
	for _, acct := range append([]string(nil), st.acctWfAccounts...) {
		if err := st.reconcileAccountWorkflows(ctx, acct, initial, catchUpAcctWfRuns[acct]); err != nil {
			return err
		}
	}
	for _, lr := range append([]watchedLogRun(nil), st.logRuns...) {
		if err := st.tailLogRun(ctx, lr.runID, initial); err != nil {
			return err
		}
	}

	if initial && (st.opts.IncludeSnapshot || catchUp) {
		summary := "initial snapshot complete"
		if !st.opts.IncludeSnapshot && catchUp {
			summary = "catch-up complete"
		}
		if err := st.sendEvent(&corev1.WatchEvent{Kind: "snapshot", Summary: summary}); err != nil {
			return err
		}
	}
	return nil
}

func runDisplayState(run storage.WorkflowRunRecord) string {
	if run.Phase == "completed" && run.Conclusion != "" && run.Conclusion != "none" {
		return run.Conclusion
	}
	return run.Phase
}

func (st *watchSessionState) reconcileAccountRunners(ctx context.Context, account, hintRunnerID, kind string, initial bool, forceCatchUp bool) error {
	if st.accountSet != nil && !st.accountSet[strings.ToLower(strings.TrimSpace(account))] {
		return nil
	}
	runners, err := st.deps.listAccountRunners(ctx, st.opts.SubjectID, account)
	if err != nil {
		if isAuthRevoked(err) {
			st.dropAccountRunners(account)
		}
		return nil
	}
	if kind == "" {
		kind = "runner.updated"
	}
	catchUpTime := !st.sinceTime.IsZero()
	emitSnapshot := !initial || st.opts.IncludeSnapshot
	emittedHint := false
	present := make(map[string]struct{}, len(runners))

	for _, r := range runners {
		if r == nil || r.GetId() == "" {
			continue
		}
		key := account + "/" + r.GetId()
		present[key] = struct{}{}
		fp := fingerprintRunner(r)
		prev, seen := st.seenRunners[key]
		changed := !seen || prev != fp

		shouldEmit := false
		if initial {
			shouldEmit = emitSnapshot || forceCatchUp || (catchUpTime && runnerChangedSince(r, st.sinceTime))
		} else {
			shouldEmit = changed || (hintRunnerID != "" && r.GetId() == hintRunnerID)
		}
		if shouldEmit {
			if hintRunnerID != "" && r.GetId() == hintRunnerID {
				emittedHint = true
			}
			if err := st.sendEvent(&corev1.WatchEvent{
				Kind:     kind,
				Account:  account,
				EntityId: r.GetId(),
				Summary:  fmt.Sprintf("runner %s: %s", runnerDisplayLabel(r), r.GetStatus()),
				Runner:   r,
			}); err != nil {
				return err
			}
		}
		st.seenRunners[key] = fp
	}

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
			if hintRunnerID != "" && removedID == hintRunnerID {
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

	if !initial && hintRunnerID != "" && !emittedHint && st.deps.Runners == nil && st.deps.ListAccountRunners == nil {
		if err := st.sendEvent(&corev1.WatchEvent{
			Kind:     kind,
			Account:  account,
			EntityId: hintRunnerID,
			Summary:  fmt.Sprintf("runner %s updated", hintRunnerID),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (st *watchSessionState) handleSliceSignal(ctx context.Context, sig WatchSignal) error {
	_, _, key := normalizeSliceKey(sig.Account, sig.Slice)
	if key == "" || (st.sliceByKey != nil && st.sliceByKey[key] == nil) {
		return nil
	}
	ref := &corev1.SliceRef{Account: sig.Account, Slice: sig.Slice}
	slice, err := st.deps.authorizeSliceRead(ctx, st.opts.SubjectID, ref)
	if err != nil {
		if isAuthRevoked(err) {
			st.dropSlice(key)
		}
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
	case "run.updated":
		if entityID != "" {
			ev.RunId = entityID
			if st.deps.Workflows != nil {
				if run, access, rerr := st.deps.authorizeWorkflowRunRead(ctx, st.opts.SubjectID, entityID); rerr == nil && run != nil {
					ev.ChangesetId = run.ChangesetID
					ev.WorkflowRun = st.deps.formatWorkflowRunForAccess(ctx, *run, access)
					ev.Summary = fmt.Sprintf("workflow %s: %s", run.WorkflowID, runDisplayState(*run))
				}
			}
		}
	}
	return st.sendEventWithSeq(ev, sig.Seq)
}

func (st *watchSessionState) handleChangesetReviewSignal(ctx context.Context, csID string, seq int64) error {
	if st.csSet != nil && !st.csSet[csID] {
		return nil
	}
	cs, err := st.deps.authorizeChangesetRead(ctx, st.opts.SubjectID, csID)
	if err != nil {
		if isAuthRevoked(err) {
			st.dropChangeset(csID)
		}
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

func (st *watchSessionState) reconcileAccountWorkflows(ctx context.Context, account string, initial bool, catchUpRunIDs map[string]bool) error {
	acct := strings.ToLower(strings.TrimSpace(account))
	if acct == "" || (st.acctWfSet != nil && !st.acctWfSet[acct]) {
		return nil
	}
	if err := st.deps.authorizeAccountWorkflowsRead(ctx, st.opts.SubjectID, acct); err != nil {
		if isAuthRevoked(err) {
			st.dropAccountWorkflows(acct)
		}
		return nil
	}
	if st.deps.Workflows == nil {
		return nil
	}
	runs, _, err := st.deps.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		AccountID: acct,
		Limit:     watchAccountWorkflowFetchLimit,
	})
	if err != nil {
		return nil
	}
	catchUpTime := !st.sinceTime.IsZero()
	emitSnapshot := !initial || st.opts.IncludeSnapshot
	for i := len(runs) - 1; i >= 0; i-- {
		run := runs[i]
		if strings.TrimSpace(run.ParentRunID) != "" {
			continue
		}
		access, aerr := st.deps.authorizeWorkflowRunAccess(ctx, st.opts.SubjectID, run)
		if aerr != nil || !access.ViewSummary {
			continue
		}
		fp := fingerprintWorkflowRun(run)
		prev, seen := st.seenAcctRuns[run.ID]
		if seen && prev == fp {
			continue
		}
		shouldEmit := emitSnapshot || (initial && ((catchUpTime && workflowRunChangedSince(run, st.sinceTime)) || catchUpRunIDs[run.ID]))
		if shouldEmit {
			if err := st.sendEvent(&corev1.WatchEvent{
				Kind:        "account.workflows.updated",
				ChangesetId: run.ChangesetID,
				RunId:       run.ID,
				Account:     acct,
				EntityId:    run.ID,
				Summary:     fmt.Sprintf("workflow %s: %s", run.WorkflowID, runDisplayState(run)),
				WorkflowRun: st.deps.formatWorkflowRunForAccess(ctx, run, access),
			}); err != nil {
				return err
			}
		}
		st.seenAcctRuns[run.ID] = fp
	}
	return nil
}

func (st *watchSessionState) handleAccountWorkflowSignal(ctx context.Context, sig WatchSignal) error {
	acct := strings.ToLower(strings.TrimSpace(sig.Account))
	if acct == "" || !st.acctWfSet[acct] {
		return nil
	}
	if err := st.deps.authorizeAccountWorkflowsRead(ctx, st.opts.SubjectID, acct); err != nil {
		if isAuthRevoked(err) {
			st.dropAccountWorkflows(acct)
		}
		return nil
	}
	runID := strings.TrimSpace(sig.RunID)
	if runID == "" {
		runID = strings.TrimSpace(sig.EntityID)
	}
	if runID == "" {
		return st.reconcileAccountWorkflows(ctx, acct, false, nil)
	}
	if st.deps.Workflows == nil {
		return nil
	}
	run, access, err := st.deps.authorizeWorkflowRunRead(ctx, st.opts.SubjectID, runID)
	if err != nil || run == nil || !access.ViewSummary {
		return nil
	}
	if strings.TrimSpace(run.ParentRunID) != "" {
		return nil
	}
	fp := fingerprintWorkflowRun(*run)
	if prev, seen := st.seenAcctRuns[run.ID]; seen && prev == fp {
		return nil
	}
	kind := strings.TrimSpace(sig.Kind)
	if kind == "" {
		kind = "account.workflows.updated"
	}
	ev := &corev1.WatchEvent{
		Kind:        kind,
		ChangesetId: run.ChangesetID,
		RunId:       run.ID,
		Account:     acct,
		EntityId:    run.ID,
		Summary:     fmt.Sprintf("workflow %s: %s", run.WorkflowID, runDisplayState(*run)),
		WorkflowRun: st.deps.formatWorkflowRunForAccess(ctx, *run, access),
	}
	if err := st.sendEventWithSeq(ev, sig.Seq); err != nil {
		return err
	}
	st.seenAcctRuns[run.ID] = fp
	return nil
}

func (st *watchSessionState) revalidateLogRunAuth(ctx context.Context, runID string) (watchedLogRun, bool) {
	existing, ok := st.logByID[runID]
	if !ok {
		return watchedLogRun{}, false
	}
	refreshed, err := st.deps.authorizeLogRunRead(ctx, st.opts.SubjectID, runID)
	if err != nil {
		if isAuthRevoked(err) {
			st.dropLogRun(runID)
			return watchedLogRun{}, false
		}
		return existing, true
	}
	existing.account = refreshed.account
	existing.changesetID = refreshed.changesetID
	existing.patchsetID = refreshed.patchsetID
	existing.lastAuthAt = time.Now()
	st.logByID[runID] = existing
	return existing, true
}

func (st *watchSessionState) sendLogChunkFrames(meta watchedLogRun, seq int64, epoch int32, stream, chunk string) error {
	stream = normalizeLogStream(stream)
	if len(chunk) <= maxWatchLogFrameBytes {
		return st.sendEvent(&corev1.WatchEvent{
			Kind:              "run.log",
			RunId:             meta.runID,
			ChangesetId:       meta.changesetID,
			Account:           meta.account,
			EntityId:          meta.runID,
			LogChunk:          chunk,
			LogSeq:            seq,
			LogStream:         stream,
			LogExecutionEpoch: epoch,
		})
	}
	// Split oversized log chunks into <= 64 KiB frames (H31).
	for off := 0; off < len(chunk); off += maxWatchLogFrameBytes {
		end := off + maxWatchLogFrameBytes
		if end > len(chunk) {
			end = len(chunk)
		}
		if err := st.sendEvent(&corev1.WatchEvent{
			Kind:              "run.log",
			RunId:             meta.runID,
			ChangesetId:       meta.changesetID,
			Account:           meta.account,
			EntityId:          meta.runID,
			LogChunk:          chunk[off:end],
			LogSeq:            seq,
			LogStream:         stream,
			LogExecutionEpoch: epoch,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (st *watchSessionState) handleLogSignal(ctx context.Context, sig WatchSignal) error {
	runID := strings.TrimSpace(sig.RunID)
	meta, ok := st.logByID[runID]
	if !ok {
		return nil
	}
	if WatchAuthRevalidateInterval <= 0 || meta.lastAuthAt.IsZero() || time.Since(meta.lastAuthAt) >= WatchAuthRevalidateInterval {
		var allowed bool
		meta, allowed = st.revalidateLogRunAuth(ctx, runID)
		if !allowed {
			return nil
		}
	}
	if sig.Chunk == "" {
		return st.tailLogRun(ctx, runID, false)
	}
	lastSeq := st.logOffsets[runID]
	if sig.LogSeq > 0 {
		if sig.LogSeq <= lastSeq {
			return nil
		}
		if sig.LogSeq > lastSeq+1 {
			if err := st.tailLogRun(ctx, runID, false); err != nil {
				return err
			}
			var still bool
			meta, still = st.logByID[runID]
			if !still {
				return nil
			}
			lastSeq = st.logOffsets[runID]
			if sig.LogSeq <= lastSeq || sig.LogSeq > lastSeq+1 {
				return nil
			}
		}
		if err := st.sendLogChunkFrames(meta, sig.LogSeq, sig.ExecutionEpoch, sig.Stream, sig.Chunk); err != nil {
			return err
		}
		st.logOffsets[runID] = sig.LogSeq
		return nil
	}
	nextSeq := lastSeq + 1
	if err := st.sendLogChunkFrames(meta, nextSeq, sig.ExecutionEpoch, sig.Stream, sig.Chunk); err != nil {
		return err
	}
	st.logOffsets[runID] = nextSeq
	return nil
}

func (st *watchSessionState) tailLogRun(ctx context.Context, runID string, initial bool) error {
	meta, ok := st.logByID[runID]
	if !ok || st.deps.Workflows == nil {
		return nil
	}
	if !initial {
		var allowed bool
		meta, allowed = st.revalidateLogRunAuth(ctx, runID)
		if !allowed {
			return nil
		}
	}
	catchUpTime := !st.sinceTime.IsZero()
	for {
		afterSeq := st.logOffsets[runID]
		logs, minRetained, _, hasMore, err := st.deps.Workflows.ListRunLogs(ctx, runID, afterSeq, watchLogBatchLimit)
		if err != nil {
			return nil
		}
		// H31 multi-run gap detection: if afterSeq+1 < minRetained, emit explicit run.log.gap!
		if minRetained > 1 && afterSeq+1 < minRetained {
			droppedThrough := minRetained - 1
			if err := st.sendEvent(&corev1.WatchEvent{
				Kind:                    "run.log.gap",
				RunId:                   runID,
				ChangesetId:             meta.changesetID,
				Account:                 meta.account,
				EntityId:                runID,
				LogGapDroppedThroughSeq: droppedThrough,
				LogGapReason:            "window_evicted",
				Summary:                 fmt.Sprintf("log chunks through seq %d evicted from live window", droppedThrough),
			}); err != nil {
				return err
			}
			st.logOffsets[runID] = droppedThrough
		}
		advanced := false
		for _, entry := range logs {
			if entry.Seq <= st.logOffsets[runID] {
				continue
			}
			shouldEmit := true
			if initial {
				shouldEmit = st.opts.IncludeSnapshot ||
					st.logHasAfterSeq[runID] ||
					(catchUpTime && timeAfter(entry.CreatedAt, st.sinceTime))
			}
			if shouldEmit {
				if err := st.sendLogChunkFrames(meta, entry.Seq, int32(entry.ExecutionEpoch), entry.Stream, entry.Chunk); err != nil {
					return err
				}
			}
			st.logOffsets[runID] = entry.Seq
			advanced = true
		}
		if !hasMore || !advanced {
			break
		}
	}
	return nil
}

func (d WatchDeps) listAccountRunners(ctx context.Context, subjectID, account string) ([]*corev1.Runner, error) {
	if err := svckit.AuthorizeAccount(ctx, d.Auth, subjectID, account, authz.ActionRead); err != nil {
		return nil, err
	}
	if d.ListAccountRunners != nil {
		return d.ListAccountRunners(ctx, subjectID, account)
	}
	if d.Runners == nil {
		return nil, nil
	}
	return d.Runners.ListRunnersForAccounts(ctx, []string{account})
}
