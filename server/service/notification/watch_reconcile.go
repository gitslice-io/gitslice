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
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/eventbus"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

const (
	logSourceKindAutomation = "automation"
	logSourceKindCheck      = "check"

	// watchAccountAutomationFetchLimit bounds how many recent top-level runs
	// periodic safety-net reconciliation inspects per account_automations watch.
	watchAccountAutomationFetchLimit = 50
)

type logSource struct {
	runID   string
	kind    string // "automation" or "check"
	attempt int32
}

type watchedLogRun struct {
	runID           string
	isAutomation    bool
	isCheck         bool
	account         string
	changesetID     string
	patchsetID      string
	linkedAutoRunID string
	attempt         int32
	lastAuthAt      time.Time
	boundSource     logSource
	sourceLocked    bool
}

type logEntry struct {
	seq       int64
	stream    string
	chunk     string
	createdAt time.Time
}

const domainEventReplayLimit = 500

type watchSessionState struct {
	deps             WatchDeps
	opts             WatchSessionOptions
	eventBus         *eventbus.Bus
	sinceTime        time.Time
	sinceSeq         int64
	hasSinceSeq      bool
	csIDs            []string
	csSet            map[string]bool
	runIDs           []string
	runSet           map[string]bool
	sliceRefs        []*corev1.SliceRef
	sliceByKey       map[string]*corev1.SliceRef
	accounts         []string
	accountSet       map[string]bool
	acctAutoAccounts []string
	acctAutoSet      map[string]bool
	logRuns          []watchedLogRun
	logByID          map[string]watchedLogRun
	dir              svckit.SubjectDirectory
	sendEvent        func(*corev1.WatchEvent) error
	advanceSeq       func(int64)
	targetUnsubs     map[string]func()

	seenChecks     map[string]checkFingerprint
	seenRuns       map[string]autoRunFingerprint
	seenAcctRuns   map[string]autoRunFingerprint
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

func (st *watchSessionState) dropAutomationRun(runID string) {
	delete(st.runSet, runID)
	delete(st.seenRuns, runID)
	st.runIDs = removeStringFromSlice(st.runIDs, runID)
	st.unsubTopic(watchTopicAutomationRun(runID))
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

func (st *watchSessionState) dropAccountAutomations(acct string) {
	acct = strings.ToLower(strings.TrimSpace(acct))
	delete(st.acctAutoSet, acct)
	st.acctAutoAccounts = removeStringFromSlice(st.acctAutoAccounts, acct)
	st.unsubTopic(watchTopicAccountAutomations(acct))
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
		catchUpCS           map[string]bool
		catchUpChecksCS     map[string]bool
		catchUpRunsCS       map[string]bool
		catchUpRunIDs       map[string]bool
		catchUpRunnerAccts  map[string]bool
		catchUpAcctAutoRuns map[string]map[string]bool
		catchUpNotifIDs     map[string]string
		inboxGenericUpdate  bool
		snapshotLatestSeq   int64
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
				acctFilter := make([]string, 0, len(st.accounts)+len(st.acctAutoAccounts))
				acctSeen := make(map[string]struct{}, len(st.accounts)+len(st.acctAutoAccounts))
				for _, a := range st.accounts {
					if _, dup := acctSeen[a]; !dup {
						acctSeen[a] = struct{}{}
						acctFilter = append(acctFilter, a)
					}
				}
				for _, a := range st.acctAutoAccounts {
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
					evs, rerr := st.eventBus.AfterSeq(ctx, st.sinceSeq, filter, domainEventReplayLimit)
					if rerr == nil {
						catchUpCS = map[string]bool{}
						catchUpChecksCS = map[string]bool{}
						catchUpRunsCS = map[string]bool{}
						catchUpRunIDs = map[string]bool{}
						catchUpRunnerAccts = map[string]bool{}
						catchUpAcctAutoRuns = map[string]map[string]bool{}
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
							if dev.Account != "" && st.acctAutoSet[dev.Account] &&
								(dev.Kind == "automation.updated" || dev.Kind == "account.automations.updated") &&
								dev.RunID != "" {
								if catchUpAcctAutoRuns[dev.Account] == nil {
									catchUpAcctAutoRuns[dev.Account] = map[string]bool{}
								}
								catchUpAcctAutoRuns[dev.Account][dev.RunID] = true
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

	for _, runID := range append([]string(nil), st.runIDs...) {
		run, access, err := st.deps.authorizeAutomationRunRead(ctx, st.opts.SubjectID, runID)
		if err != nil {
			if isAuthRevoked(err) {
				st.dropAutomationRun(runID)
			}
			continue
		}
		batch := []storage.AutomationRun{*run}
		var pipelineChildren []storage.AutomationRun
		if run.Action == "steps" && access.ViewDetails && st.deps.Automations != nil {
			if children, cerr := st.deps.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
				ParentRunID: run.ID,
				Limit:       200,
			}); cerr == nil {
				pipelineChildren = children
				batch = append(batch, children...)
			}
		}
		for _, item := range batch {
			afp := fingerprintAutoRun(item)
			if prev, ok := st.seenRuns[item.ID]; !ok || prev != afp {
				shouldEmit := emitSnapshot || (initial && ((catchUpTime && autoRunChangedSince(item, st.sinceTime)) || catchUpRunIDs[item.ID] || catchUpRunIDs[item.ParentRunID]))
				if shouldEmit {
					pb := st.deps.formatAutomationRunForAccess(item, access)
					if item.ID == run.ID && item.Action == automations.ActionSteps && access.ViewDetails {
						pb.PipelineSteps = automations.PipelineStepsProto(item, pipelineChildren)
					}
					if err := st.sendEvent(&corev1.WatchEvent{
						Kind:          "automation.updated",
						ChangesetId:   item.ChangesetID,
						RunId:         item.ID,
						Account:       item.Account,
						EntityId:      item.ID,
						Summary:       fmt.Sprintf("automation %s: %s", item.AutomationID, item.Status),
						AutomationRun: pb,
					}); err != nil {
						return err
					}
				}
				st.seenRuns[item.ID] = afp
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

	for _, acct := range append([]string(nil), st.accounts...) {
		if err := st.reconcileAccountRunners(ctx, acct, "", "runner.updated", initial, catchUpRunnerAccts[acct]); err != nil {
			return err
		}
	}

	for _, acct := range append([]string(nil), st.acctAutoAccounts...) {
		if err := st.reconcileAccountAutomations(ctx, acct, initial, catchUpAcctAutoRuns[acct]); err != nil {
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
	if st.accountSet != nil && !st.accountSet[strings.ToLower(strings.TrimSpace(account))] {
		return nil
	}
	daemons, err := st.deps.listAccountRunners(ctx, st.opts.SubjectID, account)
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

func (st *watchSessionState) reconcileAccountAutomations(ctx context.Context, account string, initial bool, catchUpRunIDs map[string]bool) error {
	acct := strings.ToLower(strings.TrimSpace(account))
	if acct == "" || (st.acctAutoSet != nil && !st.acctAutoSet[acct]) {
		return nil
	}
	if err := st.deps.authorizeAccountAutomationsRead(ctx, st.opts.SubjectID, acct); err != nil {
		if isAuthRevoked(err) {
			st.dropAccountAutomations(acct)
		}
		return nil
	}
	if st.deps.Automations == nil {
		return nil
	}
	runs, err := st.deps.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
		Account: acct,
		Limit:   watchAccountAutomationFetchLimit,
	})
	if err != nil {
		return nil
	}
	catchUpTime := !st.sinceTime.IsZero()
	emitSnapshot := !initial || st.opts.IncludeSnapshot
	// ListAutomationRuns returns newest first; emit oldest-first so feed order is chronological.
	for i := len(runs) - 1; i >= 0; i-- {
		run := runs[i]
		if strings.TrimSpace(run.ParentRunID) != "" {
			continue
		}
		access, aerr := st.deps.authorizeAutomationRunAccess(ctx, st.opts.SubjectID, run)
		if aerr != nil || !access.ViewSummary {
			continue
		}
		fp := fingerprintAutoRun(run)
		prev, seen := st.seenAcctRuns[run.ID]
		if seen && prev == fp {
			continue
		}
		shouldEmit := emitSnapshot || (initial && ((catchUpTime && autoRunChangedSince(run, st.sinceTime)) || catchUpRunIDs[run.ID]))
		if shouldEmit {
			if err := st.sendEvent(&corev1.WatchEvent{
				Kind:          "account.automations.updated",
				ChangesetId:   run.ChangesetID,
				RunId:         run.ID,
				Account:       acct,
				EntityId:      run.ID,
				Summary:       fmt.Sprintf("automation %s: %s", run.AutomationID, run.Status),
				AutomationRun: st.deps.formatAutomationRunForAccess(run, access),
			}); err != nil {
				return err
			}
		}
		st.seenAcctRuns[run.ID] = fp
	}
	return nil
}

func (st *watchSessionState) handleAccountAutomationSignal(ctx context.Context, sig WatchSignal) error {
	acct := strings.ToLower(strings.TrimSpace(sig.Account))
	if acct == "" || !st.acctAutoSet[acct] {
		return nil
	}
	if err := st.deps.authorizeAccountAutomationsRead(ctx, st.opts.SubjectID, acct); err != nil {
		if isAuthRevoked(err) {
			st.dropAccountAutomations(acct)
		}
		return nil
	}
	runID := strings.TrimSpace(sig.RunID)
	if runID == "" {
		runID = strings.TrimSpace(sig.EntityID)
	}
	if runID == "" {
		return st.reconcileAccountAutomations(ctx, acct, false, nil)
	}
	if st.deps.Automations == nil {
		return nil
	}
	run, access, err := st.deps.authorizeAutomationRunRead(ctx, st.opts.SubjectID, runID)
	if err != nil || run == nil || !access.ViewSummary {
		return nil
	}
	if strings.TrimSpace(run.ParentRunID) != "" {
		return nil
	}
	fp := fingerprintAutoRun(*run)
	if prev, seen := st.seenAcctRuns[run.ID]; seen && prev == fp {
		return nil
	}
	kind := strings.TrimSpace(sig.Kind)
	if kind == "" {
		kind = "account.automations.updated"
	}
	ev := &corev1.WatchEvent{
		Kind:          kind,
		ChangesetId:   run.ChangesetID,
		RunId:         run.ID,
		Account:       acct,
		EntityId:      run.ID,
		Summary:       fmt.Sprintf("automation %s: %s", run.AutomationID, run.Status),
		AutomationRun: st.deps.formatAutomationRunForAccess(*run, access),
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
		// Transient backend error: do not drop target, keep existing metadata.
		return existing, true
	}
	existing.account = refreshed.account
	existing.changesetID = refreshed.changesetID
	existing.patchsetID = refreshed.patchsetID
	existing.linkedAutoRunID = refreshed.linkedAutoRunID
	existing.attempt = refreshed.attempt
	existing.lastAuthAt = time.Now()
	st.logByID[runID] = existing
	return existing, true
}

func (st *watchSessionState) sendLogEvent(meta watchedLogRun, src logSource, entry logEntry) error {
	sourceRunID := strings.TrimSpace(src.runID)
	if sourceRunID == "" {
		sourceRunID = meta.runID
	}
	sourceKind := strings.TrimSpace(src.kind)
	if sourceKind == "" {
		if meta.isCheck {
			sourceKind = logSourceKindCheck
		} else {
			sourceKind = logSourceKindAutomation
		}
	}
	sourceAttempt := src.attempt
	if sourceAttempt <= 0 {
		sourceAttempt = meta.attempt
	}
	return st.sendEvent(&corev1.WatchEvent{
		Kind:             "run.log",
		RunId:            meta.runID,
		ChangesetId:      meta.changesetID,
		Account:          meta.account,
		EntityId:         meta.runID,
		LogChunk:         entry.chunk,
		LogOffset:        entry.seq,
		LogSourceRunId:   sourceRunID,
		LogSourceKind:    sourceKind,
		LogSourceAttempt: sourceAttempt,
		LogStream:        normalizeLogStream(entry.stream),
	})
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

	sigSrc := st.signalLogSource(ctx, meta, sig)
	if meta.sourceLocked {
		if sigSrc.kind != "" && meta.boundSource.kind != "" && sigSrc.kind != meta.boundSource.kind {
			// Never mix automation_run_logs and check_run_logs into one sequence space.
			return nil
		}
		if sigSrc.runID != "" && meta.boundSource.runID != "" && sigSrc.runID != meta.boundSource.runID {
			if sigSrc.kind == logSourceKindCheck && sigSrc.attempt > meta.boundSource.attempt {
				// Linked check attempt retried: drain remaining logs of the prior
				// attempt first, then re-anchor cleanly at seq 0 for the new attempt.
				if err := st.drainLogSource(ctx, meta, meta.boundSource, false); err != nil {
					return err
				}
				meta.boundSource = sigSrc
				st.logByID[runID] = meta
				st.logOffsets[runID] = 0
			} else {
				// Ignore stale or unrelated attempt signals.
				return nil
			}
		} else if sigSrc.attempt > meta.boundSource.attempt {
			meta.boundSource.attempt = sigSrc.attempt
			st.logByID[runID] = meta
		}
	} else {
		// Prevent a linked check signal from hijacking an automation run that owns
		// its own automation_run_logs rows.
		if meta.isAutomation && sigSrc.kind == logSourceKindCheck {
			if hasAuto, err := st.hasAutomationLogs(ctx, meta.runID); err == nil && hasAuto {
				meta.boundSource = logSource{runID: meta.runID, kind: logSourceKindAutomation, attempt: meta.attempt}
				meta.sourceLocked = true
				st.logByID[runID] = meta
				return nil
			}
		}
		meta.boundSource = sigSrc
		meta.sourceLocked = true
		st.logByID[runID] = meta
	}

	lastSeq := st.logOffsets[runID]
	if sig.Offset > 0 {
		if sig.Offset <= lastSeq {
			return nil
		}
		if sig.Offset > lastSeq+1 {
			if err := st.tailLogRun(ctx, runID, false); err != nil {
				return err
			}
			var still bool
			meta, still = st.logByID[runID]
			if !still {
				return nil
			}
			lastSeq = st.logOffsets[runID]
			if sig.Offset <= lastSeq {
				return nil
			}
			// Never advance past an unrecovered durable gap: leave offset at lastSeq
			// so the next durable catch-up or reconcile recovers every missing chunk.
			if sig.Offset > lastSeq+1 {
				return nil
			}
		}
		if err := st.sendLogEvent(meta, meta.boundSource, logEntry{
			seq:    sig.Offset,
			stream: normalizeLogStream(sig.Stream),
			chunk:  sig.Chunk,
		}); err != nil {
			return err
		}
		st.logOffsets[runID] = sig.Offset
		return nil
	}
	nextOffset := lastSeq + 1
	if err := st.sendLogEvent(meta, meta.boundSource, logEntry{
		seq:    nextOffset,
		stream: normalizeLogStream(sig.Stream),
		chunk:  sig.Chunk,
	}); err != nil {
		return err
	}
	st.logOffsets[runID] = nextOffset
	return nil
}

func (st *watchSessionState) signalLogSource(ctx context.Context, meta watchedLogRun, sig WatchSignal) logSource {
	src := logSource{
		runID:   strings.TrimSpace(sig.SourceRunID),
		kind:    strings.TrimSpace(sig.SourceKind),
		attempt: sig.SourceAttempt,
	}
	if src.kind == "" {
		if meta.sourceLocked && meta.boundSource.kind != "" {
			src.kind = meta.boundSource.kind
		} else if meta.isCheck {
			src.kind = logSourceKindCheck
		} else {
			src.kind = logSourceKindAutomation
		}
	}
	if src.runID == "" {
		if meta.sourceLocked && meta.boundSource.runID != "" && src.kind == meta.boundSource.kind {
			src.runID = meta.boundSource.runID
		} else {
			src.runID = meta.runID
		}
	}
	if src.attempt <= 0 {
		switch {
		case meta.sourceLocked && src.runID == meta.boundSource.runID && src.kind == meta.boundSource.kind && meta.boundSource.attempt > 0:
			src.attempt = meta.boundSource.attempt
		case src.kind == logSourceKindCheck && st.deps.Checks != nil:
			if cr, err := st.deps.Checks.GetCheckRun(ctx, src.runID); err == nil && cr != nil && cr.GetAttempt() > 0 {
				src.attempt = cr.GetAttempt()
			} else if src.runID == meta.runID {
				src.attempt = meta.attempt
			}
		case src.runID == meta.runID:
			src.attempt = meta.attempt
		}
	}
	return src
}

func (st *watchSessionState) tailLogRun(ctx context.Context, runID string, initial bool) error {
	meta, ok := st.logByID[runID]
	if !ok {
		return nil
	}
	if !initial {
		var allowed bool
		meta, allowed = st.revalidateLogRunAuth(ctx, runID)
		if !allowed {
			return nil
		}
	}
	src, switched, oldSrc := st.resolveLogSource(ctx, &meta)
	if switched {
		// Drain remaining logs from the old check attempt before resetting cursor to 0.
		if err := st.drainLogSource(ctx, meta, oldSrc, false); err != nil {
			return err
		}
		st.logOffsets[runID] = 0
	}
	st.logByID[runID] = meta
	return st.drainLogSource(ctx, meta, src, initial)
}

func (st *watchSessionState) drainLogSource(ctx context.Context, meta watchedLogRun, src logSource, initial bool) error {
	runID := meta.runID
	catchUpTime := !st.sinceTime.IsZero()
	for {
		afterSeq := st.logOffsets[runID]
		entries, hasMore, readErr := st.fetchLogEntriesPage(ctx, src, afterSeq)
		if readErr != nil {
			// Transient storage read failure: leave st.logOffsets untouched so
			// the next reconcile or wakeup retries without skipping any gap.
			return nil
		}
		advanced := false
		for _, entry := range entries {
			if entry.seq <= st.logOffsets[runID] {
				continue
			}
			if !meta.sourceLocked {
				meta.boundSource = src
				meta.sourceLocked = true
				st.logByID[runID] = meta
			}
			shouldEmit := true
			if initial {
				shouldEmit = st.opts.IncludeSnapshot ||
					st.logHasAfterSeq[runID] ||
					(catchUpTime && timeAfter(entry.createdAt, st.sinceTime))
			}
			if shouldEmit {
				if err := st.sendLogEvent(meta, src, entry); err != nil {
					return err
				}
			}
			st.logOffsets[runID] = entry.seq
			advanced = true
		}
		if !hasMore || !advanced {
			break
		}
	}
	return nil
}

func (st *watchSessionState) latestLinkedCheck(ctx context.Context, meta watchedLogRun) *corev1.CheckRun {
	if st.deps.Checks == nil || meta.changesetID == "" || meta.patchsetID == "" {
		return nil
	}
	checkRuns, err := st.deps.Checks.ListCheckRuns(ctx, meta.changesetID, meta.patchsetID)
	if err != nil {
		return nil
	}
	var latest *corev1.CheckRun
	for _, cr := range checkRuns {
		if cr == nil || cr.GetAutomationRunId() != meta.runID {
			continue
		}
		if latest == nil ||
			cr.GetAttempt() > latest.GetAttempt() ||
			(cr.GetAttempt() == latest.GetAttempt() && cr.GetCreatedAt() >= latest.GetCreatedAt()) {
			latest = cr
		}
	}
	return latest
}

func (st *watchSessionState) hasAutomationLogs(ctx context.Context, autoRunID string) (bool, error) {
	if st.deps.Automations == nil || strings.TrimSpace(autoRunID) == "" {
		return false, nil
	}
	logs, err := st.deps.Automations.ListAutomationRunLogs(ctx, autoRunID, 0, 1)
	if err != nil {
		return false, err
	}
	return len(logs) > 0, nil
}

func (st *watchSessionState) hasCheckLogs(ctx context.Context, checkRunID string) (bool, error) {
	if st.deps.Checks == nil || strings.TrimSpace(checkRunID) == "" {
		return false, nil
	}
	logs, err := st.deps.Checks.ListCheckRunLogs(ctx, checkRunID, 0)
	if err != nil {
		return false, err
	}
	return len(logs) > 0, nil
}

// resolveLogSource binds a watched log target to its authoritative log source
// (automation_run_logs or linked check_run_logs). Once bound, empty pages after
// after_seq > 0 never cause cross-source fallback switching; only a newer linked
// check attempt re-anchors the source cleanly.
func (st *watchSessionState) resolveLogSource(ctx context.Context, meta *watchedLogRun) (src logSource, switched bool, oldSrc logSource) {
	if meta.isAutomation {
		if meta.sourceLocked {
			if meta.boundSource.kind == logSourceKindAutomation {
				if meta.attempt > meta.boundSource.attempt {
					meta.boundSource.attempt = meta.attempt
				}
				return meta.boundSource, false, logSource{}
			}
			if meta.boundSource.kind == logSourceKindCheck {
				if latest := st.latestLinkedCheck(ctx, *meta); latest != nil {
					if latest.GetAttempt() > meta.boundSource.attempt ||
						(latest.GetId() != meta.boundSource.runID && latest.GetAttempt() >= meta.boundSource.attempt) {
						old := meta.boundSource
						meta.boundSource = logSource{
							runID:   latest.GetId(),
							kind:    logSourceKindCheck,
							attempt: latest.GetAttempt(),
						}
						return meta.boundSource, true, old
					}
				}
				return meta.boundSource, false, logSource{}
			}
		}
		if hasAuto, err := st.hasAutomationLogs(ctx, meta.runID); err == nil && hasAuto {
			meta.boundSource = logSource{
				runID:   meta.runID,
				kind:    logSourceKindAutomation,
				attempt: meta.attempt,
			}
			meta.sourceLocked = true
			return meta.boundSource, false, logSource{}
		}
		if latest := st.latestLinkedCheck(ctx, *meta); latest != nil {
			cand := logSource{
				runID:   latest.GetId(),
				kind:    logSourceKindCheck,
				attempt: latest.GetAttempt(),
			}
			if hasChk, err := st.hasCheckLogs(ctx, latest.GetId()); err == nil && hasChk {
				meta.boundSource = cand
				meta.sourceLocked = true
			}
			return cand, false, logSource{}
		}
		return logSource{
			runID:   meta.runID,
			kind:    logSourceKindAutomation,
			attempt: meta.attempt,
		}, false, logSource{}
	}

	if meta.isCheck {
		if meta.sourceLocked {
			return meta.boundSource, false, logSource{}
		}
		if hasChk, err := st.hasCheckLogs(ctx, meta.runID); err == nil && hasChk {
			meta.boundSource = logSource{
				runID:   meta.runID,
				kind:    logSourceKindCheck,
				attempt: meta.attempt,
			}
			meta.sourceLocked = true
			return meta.boundSource, false, logSource{}
		}
		if meta.linkedAutoRunID != "" {
			if hasAuto, err := st.hasAutomationLogs(ctx, meta.linkedAutoRunID); err == nil && hasAuto {
				autoAttempt := int32(0)
				if st.deps.Automations != nil {
					if ar, aerr := st.deps.Automations.GetAutomationRun(ctx, meta.linkedAutoRunID); aerr == nil && ar != nil {
						autoAttempt = int32(ar.Attempt)
					}
				}
				meta.boundSource = logSource{
					runID:   meta.linkedAutoRunID,
					kind:    logSourceKindAutomation,
					attempt: autoAttempt,
				}
				meta.sourceLocked = true
				return meta.boundSource, false, logSource{}
			}
		}
		return logSource{
			runID:   meta.runID,
			kind:    logSourceKindCheck,
			attempt: meta.attempt,
		}, false, logSource{}
	}

	return logSource{runID: meta.runID, kind: logSourceKindAutomation, attempt: meta.attempt}, false, logSource{}
}

func (st *watchSessionState) fetchLogEntriesPage(ctx context.Context, src logSource, afterSeq int64) ([]logEntry, bool, error) {
	switch src.kind {
	case logSourceKindAutomation:
		if st.deps.Automations == nil || strings.TrimSpace(src.runID) == "" {
			return nil, false, nil
		}
		logs, err := st.deps.Automations.ListAutomationRunLogs(ctx, src.runID, afterSeq, watchLogBatchLimit)
		if err != nil {
			return nil, false, err
		}
		out := make([]logEntry, 0, len(logs))
		for _, l := range logs {
			out = append(out, logEntry{
				seq:       l.Seq,
				stream:    normalizeLogStream(l.Stream),
				chunk:     l.Chunk,
				createdAt: l.CreatedAt,
			})
		}
		return out, len(logs) >= watchLogBatchLimit, nil
	case logSourceKindCheck:
		if st.deps.Checks == nil || strings.TrimSpace(src.runID) == "" {
			return nil, false, nil
		}
		cl, err := st.deps.Checks.ListCheckRunLogs(ctx, src.runID, afterSeq)
		if err != nil {
			return nil, false, err
		}
		out := make([]logEntry, 0, len(cl))
		for _, c := range cl {
			out = append(out, logEntry{
				seq:       c.GetSeq(),
				stream:    normalizeLogStream(c.GetStream()),
				chunk:     c.GetChunk(),
				createdAt: parseTimestampRFC3339(c.GetCreatedAt()),
			})
		}
		return out, false, nil
	default:
		return nil, false, nil
	}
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
