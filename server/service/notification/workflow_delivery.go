package notification

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

const (
	maxWorkflowNotificationRecipients = 25
	scheduledReminderInterval         = 24 * time.Hour
)

// WorkflowNotificationDeps supplies the stores needed to resolve recipients
// and failure/recovery history for operational workflow run notifications.
type WorkflowNotificationDeps struct {
	Auth          storage.AuthStore
	Slices        storage.SliceStore
	Workflows     storage.WorkflowV2Store
	Notifications storage.NotificationStore
}

// NotifyWorkflowRunFinished emits durable, deduplicated operational inbox
// notifications when a top-level workflow run reaches a terminal status:
//   - manual runs: failed / succeeded -> triggering actor (bypassing self-suppression)
//   - scheduled runs: first failure (+ deduplicated daily reminder) and recovery -> workflow maintainers (account admin fallback)
//   - push runs: failed -> workflow maintainers + triggering actor
//
// Ordinary CI check runs (changeset.*, check.completed, workflow.completed, preview runs),
// pipeline child runs, and canceled/superseded runs are skipped.
func NotifyWorkflowRunFinished(ctx context.Context, deps WorkflowNotificationDeps, run storage.WorkflowRunRecord) {
	if deps.Notifications == nil || strings.TrimSpace(run.ID) == "" {
		return
	}
	if run.Phase != "completed" || run.Conclusion == "canceled" || run.Conclusion == "skipped" {
		return
	}
	if strings.TrimSpace(run.ParentRunID) != "" || !run.IsRoot {
		return
	}
	eventKind := strings.ToLower(strings.TrimSpace(run.EventKind))
	if strings.HasPrefix(eventKind, "changeset.") || eventKind == storage.EventCheckCompleted || eventKind == storage.EventWorkflowCompleted {
		return
	}
	isFailure := isWorkflowFailureConclusion(run.Conclusion)
	isSuccess := run.Conclusion == "success"
	if !isFailure && !isSuccess {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	// Skip preview invocations.
	if deps.Workflows != nil && run.InvocationID != "" {
		if inv, err := deps.Workflows.GetInvocation(nctx, run.InvocationID); err == nil && inv.IsPreview {
			return
		}
	}

	actorID := resolveWorkflowRunActorSubjectID(nctx, deps.Auth, run)
	var (
		kind       string
		dedupeKey  string
		recipients []string
	)
	switch eventKind {
	case "manual":
		if isFailure {
			kind = storage.NotificationKindWorkflowRunFailed
		} else {
			kind = storage.NotificationKindWorkflowRunSucceeded
		}
		if actorID == "" {
			return
		}
		recipients = ExpandRecipients(nctx, deps.Auth, []string{actorID}, "")
		dedupeKey = fmt.Sprintf("wf_run:%s:%s", run.ID, kind)
	case storage.EventSchedule:
		var ok bool
		kind, dedupeKey, ok = evaluateScheduledRunNotification(nctx, deps.Workflows, run, isFailure, isSuccess)
		if !ok {
			return
		}
		maintainers := resolveWorkflowMaintainers(nctx, deps.Auth, deps.Slices, run)
		recipients = ExpandRecipients(nctx, deps.Auth, maintainers, "")
	case storage.EventPush:
		if !isFailure {
			return
		}
		kind = storage.NotificationKindWorkflowRunFailed
		maintainers := resolveWorkflowMaintainers(nctx, deps.Auth, deps.Slices, run)
		primaries := make([]string, 0, len(maintainers)+1)
		primaries = append(primaries, maintainers...)
		if actorID != "" {
			primaries = append(primaries, actorID)
		}
		recipients = ExpandRecipients(nctx, deps.Auth, primaries, "")
		dedupeKey = fmt.Sprintf("wf_run:%s:%s", run.ID, kind)
	default:
		return
	}
	recipients = FilterRecipientsByPreferences(nctx, deps.Auth, deps.Notifications, recipients, kind, actorID, nil)
	if len(recipients) == 0 {
		return
	}
	if len(recipients) > maxWorkflowNotificationRecipients {
		recipients = recipients[:maxWorkflowNotificationRecipients]
	}
	Deliver(nctx, deps.Notifications, recipients, storage.Notification{
		Kind:           kind,
		ActorSubjectID: actorID,
		Title:          formatWorkflowNotificationTitle(run, kind),
		Body:           formatWorkflowNotificationBody(run, eventKind),
		Href:           "/runs/" + run.ID,
		ChangesetID:    run.ChangesetID,
		PatchsetID:     run.PatchsetID,
		Account:        run.AccountID,
		DedupeKey:      dedupeKey,
	})
}

func isWorkflowFailureConclusion(c string) bool {
	switch c {
	case "failure", "infra_error", "timed_out":
		return true
	}
	return false
}

func evaluateScheduledRunNotification(ctx context.Context, store storage.WorkflowV2Store, run storage.WorkflowRunRecord, isFailure, isSuccess bool) (kind, dedupeKey string, emit bool) {
	var prior []storage.WorkflowRunRecord
	if store != nil {
		if history, _, err := store.ListRuns(ctx, storage.WorkflowRunFilter{
			AccountID:  run.AccountID,
			WorkflowID: run.WorkflowID,
			EventKind:  storage.EventSchedule,
			Limit:      25,
		}); err == nil {
			for _, item := range history {
				if item.ID == run.ID || strings.TrimSpace(item.ParentRunID) != "" {
					continue
				}
				if item.Phase != "completed" || item.Conclusion == "canceled" || item.Conclusion == "skipped" {
					continue
				}
				if !run.CreatedAt.IsZero() && !item.CreatedAt.IsZero() && item.CreatedAt.After(run.CreatedAt) {
					continue
				}
				prior = append(prior, item)
			}
		}
	}
	if isSuccess {
		if len(prior) == 0 || !isWorkflowFailureConclusion(prior[0].Conclusion) {
			return "", "", false
		}
		return storage.NotificationKindWorkflowRunRecovered,
			fmt.Sprintf("wf_sched_recovered:%s:%s:%s", run.AccountID, run.WorkflowID, prior[0].ID),
			true
	}
	if !isFailure {
		return "", "", false
	}
	incidentAnchor := "origin"
	var firstFailure *storage.WorkflowRunRecord
	for i := range prior {
		item := prior[i]
		if item.Conclusion == "success" {
			incidentAnchor = item.ID
			break
		}
		if isWorkflowFailureConclusion(item.Conclusion) {
			cp := item
			firstFailure = &cp
		}
	}
	if firstFailure == nil {
		return storage.NotificationKindWorkflowRunFailed,
			fmt.Sprintf("wf_sched_fail:%s:%s:%s:first", run.AccountID, run.WorkflowID, incidentAnchor),
			true
	}
	refTime := run.CreatedAt
	if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
		refTime = *run.FinishedAt
	}
	if refTime.IsZero() {
		refTime = time.Now().UTC()
	}
	streakStart := firstFailure.CreatedAt
	if firstFailure.FinishedAt != nil && !firstFailure.FinishedAt.IsZero() {
		streakStart = *firstFailure.FinishedAt
	}
	if streakStart.IsZero() {
		return "", "", false
	}
	refUTC := refTime.UTC()
	startUTC := streakStart.UTC()
	if refUTC.Sub(startUTC) < scheduledReminderInterval && refUTC.Format("2006-01-02") == startUTC.Format("2006-01-02") {
		return "", "", false
	}
	return storage.NotificationKindWorkflowRunFailed,
		fmt.Sprintf("wf_sched_fail:%s:%s:%s:reminder:%s", run.AccountID, run.WorkflowID, incidentAnchor, refUTC.Format("2006-01-02")),
		true
}

func resolveWorkflowRunActorSubjectID(ctx context.Context, auth storage.AuthStore, run storage.WorkflowRunRecord) string {
	tb := normalizeRealActorSubjectID(run.TriggeredBy)
	if tb == "" {
		return ""
	}
	if auth != nil {
		if subjects, err := auth.SubjectsByIDs(ctx, []string{tb}); err == nil {
			if _, exists := subjects[tb]; exists {
				return tb
			}
		}
		if run.AccountID != "" {
			if members, err := auth.ListAccountMembers(ctx, run.AccountID); err == nil {
				memberIDs := make([]string, 0, len(members))
				for _, m := range members {
					if m.SubjectID != "" {
						memberIDs = append(memberIDs, m.SubjectID)
					}
				}
				if usernames, err := auth.UsernamesForSubjects(ctx, memberIDs); err == nil {
					for id, uname := range usernames {
						if strings.EqualFold(strings.TrimSpace(uname), tb) {
							return id
						}
					}
				}
			}
		}
	}
	if strings.HasPrefix(tb, "user_") || strings.HasPrefix(tb, "agent_") || strings.HasPrefix(tb, "subj_") {
		return tb
	}
	return ""
}

func normalizeRealActorSubjectID(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" || strings.HasPrefix(id, "system:") || strings.HasPrefix(id, "workflow:") {
		return ""
	}
	return id
}

func resolveWorkflowMaintainers(ctx context.Context, auth storage.AuthStore, slices storage.SliceStore, run storage.WorkflowRunRecord) []string {
	account := strings.ToLower(strings.TrimSpace(run.AccountID))
	if slices != nil {
		if targetID := strings.TrimSpace(run.TargetSliceID); targetID != "" {
			if sl, err := slices.Get(ctx, targetID); err == nil && sl != nil {
				if maintainers := collectSliceMaintainers(ctx, slices, []*corev1.Slice{sl}); len(maintainers) > 0 {
					return maintainers
				}
			}
		}
		if folder := strings.TrimSpace(run.Folder); folder != "" {
			if covering, err := slices.CoveringIDsByPath(ctx, []string{folder}); err == nil {
				type scoredSlice struct {
					sl    *corev1.Slice
					depth int
				}
				var scored []scoredSlice
				maxDepth := -1
				for _, sliceID := range covering[folder] {
					sl, err := slices.Get(ctx, sliceID)
					if err != nil || sl == nil {
						continue
					}
					d := bestCoveringPrefixDepth(sl, folder)
					if d > maxDepth {
						maxDepth = d
					}
					scored = append(scored, scoredSlice{sl: sl, depth: d})
				}
				var narrowest []*corev1.Slice
				for _, item := range scored {
					if item.depth == maxDepth {
						narrowest = append(narrowest, item.sl)
					}
				}
				if maintainers := collectSliceMaintainers(ctx, slices, narrowest); len(maintainers) > 0 {
					return maintainers
				}
			}
		}
	}
	if auth == nil || account == "" {
		return nil
	}
	members, err := auth.ListAccountMembers(ctx, account)
	if err != nil {
		return nil
	}
	var owners, admins []string
	for _, m := range members {
		if strings.TrimSpace(m.SubjectID) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(m.Role)) {
		case "owner":
			owners = append(owners, m.SubjectID)
		case "admin":
			admins = append(admins, m.SubjectID)
		}
	}
	sort.Strings(owners)
	sort.Strings(admins)
	return append(owners, admins...)
}

func collectSliceMaintainers(ctx context.Context, slices storage.SliceStore, targets []*corev1.Slice) []string {
	var admins, writers []string
	for _, sl := range targets {
		if sl == nil || sl.GetId() == "" {
			continue
		}
		members, err := slices.ListMembers(ctx, sl.GetId())
		if err != nil {
			continue
		}
		for _, m := range members {
			id := strings.TrimSpace(m.SubjectID)
			if id == "" {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(m.Role)) {
			case "admin":
				admins = append(admins, id)
			case "writer":
				writers = append(writers, id)
			}
		}
	}
	sort.Strings(admins)
	sort.Strings(writers)
	if len(admins) > 0 {
		return admins
	}
	return writers
}

func bestCoveringPrefixDepth(sl *corev1.Slice, folder string) int {
	best := 0
	for _, p := range sl.GetDefinition().GetIncludedPaths() {
		p = strings.TrimRight(strings.TrimSpace(p), "/")
		if p != "" && (folder == p || strings.HasPrefix(folder, p+"/")) && len(p) > best {
			best = len(p)
		}
	}
	return best
}

func formatWorkflowNotificationTitle(run storage.WorkflowRunRecord, kind string) string {
	name := strings.TrimSpace(run.WorkflowID)
	if name == "" {
		name = run.ID
	}
	switch kind {
	case storage.NotificationKindWorkflowRunRecovered:
		return fmt.Sprintf("%s recovered", name)
	case storage.NotificationKindWorkflowRunSucceeded:
		return fmt.Sprintf("%s succeeded", name)
	default:
		verb := "failed"
		switch run.Conclusion {
		case "infra_error":
			verb = "errored"
		case "timed_out":
			verb = "timed out"
		}
		return fmt.Sprintf("%s %s", name, verb)
	}
}

func formatWorkflowNotificationBody(run storage.WorkflowRunRecord, eventKind string) string {
	meta := fmt.Sprintf("run_id=%s workflow_id=%s conclusion=%s event_kind=%s",
		strings.TrimSpace(run.ID),
		strings.TrimSpace(run.WorkflowID),
		strings.TrimSpace(run.Conclusion),
		strings.TrimSpace(eventKind),
	)
	errText := strings.TrimSpace(run.ErrorMessage)
	if errText == "" {
		return meta
	}
	if len(errText) > 200 {
		errText = errText[:200] + "…"
	}
	return fmt.Sprintf("%s (%s)", errText, meta)
}
