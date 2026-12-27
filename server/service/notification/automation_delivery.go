package notification

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
)

const (
	maxAutomationNotificationRecipients = 25
	scheduledReminderInterval           = 24 * time.Hour
)

// AutomationNotificationDeps supplies the stores needed to resolve recipients
// and failure/recovery history for operational automation run notifications.
type AutomationNotificationDeps struct {
	Auth          storage.AuthStore
	Slices        storage.SliceStore
	Automations   storage.AutomationStore
	Notifications storage.NotificationStore
}

// NotifyAutomationRunFinished emits durable, deduplicated operational inbox
// notifications when a top-level automation run reaches a terminal status:
//   - manual runs: failed / succeeded -> triggering actor (bypassing self-suppression)
//   - scheduled runs: first failure (+ deduplicated daily reminder) and recovery -> workflow maintainers (account admin fallback)
//   - push runs: failed -> workflow maintainers + triggering actor
//
// Ordinary CI check runs (changeset.*, check_run.completed, preview runs),
// pipeline child runs, and canceled/superseded runs are skipped.
func NotifyAutomationRunFinished(ctx context.Context, deps AutomationNotificationDeps, run storage.AutomationRun) {
	if deps.Notifications == nil || strings.TrimSpace(run.ID) == "" {
		return
	}
	if !storage.AutomationRunFinal(run.Status) {
		return
	}
	if run.Status == storage.AutomationRunCanceled {
		return
	}
	if strings.TrimSpace(run.ParentRunID) != "" {
		return
	}

	var spec automations.RunSpec
	if len(run.Spec) > 0 {
		_ = json.Unmarshal(run.Spec, &spec)
	}
	if automations.IsPreviewRun(run, spec) {
		return
	}

	eventKind := strings.ToLower(strings.TrimSpace(run.EventKind))
	if strings.HasPrefix(eventKind, "changeset.") || eventKind == "check_run.completed" {
		return
	}

	isFailure := isAutomationFailureStatus(run.Status)
	isSuccess := run.Status == storage.AutomationRunSucceeded
	if !isFailure && !isSuccess {
		return
	}

	if ctx == nil {
		ctx = context.Background()
	}
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	actorID := resolveAutomationRunActorSubjectID(nctx, deps.Auth, run)

	var (
		kind       string
		dedupeKey  string
		recipients []string
	)

	switch eventKind {
	case automations.EventManual:
		if isFailure {
			kind = storage.NotificationKindAutomationRunFailed
		} else {
			kind = storage.NotificationKindAutomationRunSucceeded
		}
		if actorID == "" {
			return
		}
		// Explicitly pass "" as actorSubjectID so ExpandRecipients does NOT
		// suppress the user who triggered the manual run (while still expanding
		// any claimed agent to its human controller).
		recipients = ExpandRecipients(nctx, deps.Auth, []string{actorID}, "")
		dedupeKey = fmt.Sprintf("auto_run:%s:%s", run.ID, kind)

	case automations.EventSchedule:
		var ok bool
		kind, dedupeKey, ok = evaluateScheduledRunNotification(nctx, deps.Automations, run, isFailure, isSuccess)
		if !ok {
			return
		}
		maintainers := resolveWorkflowMaintainers(nctx, deps.Auth, deps.Slices, run, spec)
		recipients = ExpandRecipients(nctx, deps.Auth, maintainers, "")

	case automations.EventPush:
		if !isFailure {
			return
		}
		kind = storage.NotificationKindAutomationRunFailed
		maintainers := resolveWorkflowMaintainers(nctx, deps.Auth, deps.Slices, run, spec)
		primaries := make([]string, 0, len(maintainers)+1)
		primaries = append(primaries, maintainers...)
		if actorID != "" {
			primaries = append(primaries, actorID)
		}
		// Pass "" so the triggering pusher also receives failure alerts.
		recipients = ExpandRecipients(nctx, deps.Auth, primaries, "")
		dedupeKey = fmt.Sprintf("auto_run:%s:%s", run.ID, kind)

	default:
		return
	}

	if len(recipients) == 0 {
		return
	}
	if len(recipients) > maxAutomationNotificationRecipients {
		recipients = recipients[:maxAutomationNotificationRecipients]
	}

	title := formatAutomationNotificationTitle(run, kind)
	body := formatAutomationNotificationBody(run, eventKind)

	Deliver(nctx, deps.Notifications, recipients, storage.Notification{
		Kind:           kind,
		ActorSubjectID: actorID,
		Title:          title,
		Body:           body,
		Href:           "/runs/" + run.ID,
		ChangesetID:    run.ChangesetID,
		PatchsetID:     run.PatchsetID,
		Account:        run.Account,
		DedupeKey:      dedupeKey,
	})
}

func isAutomationFailureStatus(st string) bool {
	switch st {
	case storage.AutomationRunFailed, storage.AutomationRunErrored, storage.AutomationRunTimedOut:
		return true
	}
	return false
}

func evaluateScheduledRunNotification(ctx context.Context, store storage.AutomationStore, run storage.AutomationRun, isFailure, isSuccess bool) (kind, dedupeKey string, emit bool) {
	var prior []storage.AutomationRun
	if store != nil {
		if history, err := store.ListAutomationRuns(ctx, storage.AutomationRunFilter{
			Account:      run.Account,
			AutomationID: run.AutomationID,
			EventKind:    automations.EventSchedule,
			Limit:        25,
		}); err == nil {
			for _, item := range history {
				if item.ID == run.ID || strings.TrimSpace(item.ParentRunID) != "" {
					continue
				}
				if !storage.AutomationRunFinal(item.Status) || item.Status == storage.AutomationRunCanceled {
					continue
				}
				// Ignore runs strictly newer than this run so out-of-order replays stay deterministic.
				if !run.CreatedAt.IsZero() && !item.CreatedAt.IsZero() && item.CreatedAt.After(run.CreatedAt) {
					continue
				}
				prior = append(prior, item)
			}
		}
	}

	if isSuccess {
		if len(prior) == 0 || !isAutomationFailureStatus(prior[0].Status) {
			return "", "", false
		}
		return storage.NotificationKindAutomationRunRecovered,
			fmt.Sprintf("auto_sched_recovered:%s:%s:%s", run.Account, run.AutomationID, prior[0].ID),
			true
	}

	if !isFailure {
		return "", "", false
	}

	// Find the most recent previous success (incident anchor) and the earliest
	// consecutive failure in the current failure streak.
	incidentAnchor := "origin"
	var firstFailure *storage.AutomationRun
	for i := range prior {
		item := prior[i]
		if item.Status == storage.AutomationRunSucceeded {
			incidentAnchor = item.ID
			break
		}
		if isAutomationFailureStatus(item.Status) {
			cp := item
			firstFailure = &cp
		}
	}

	if firstFailure == nil {
		// First failure since the last success (or first scheduled run ever).
		return storage.NotificationKindAutomationRunFailed,
			fmt.Sprintf("auto_sched_fail:%s:%s:%s:first", run.Account, run.AutomationID, incidentAnchor),
			true
	}

	// Repeated consecutive failure: suppress noise within the same day/window
	// and emit at most one deduplicated daily reminder for ongoing outages.
	refTime := run.FinishedAt
	if refTime.IsZero() {
		refTime = run.CreatedAt
	}
	if refTime.IsZero() {
		refTime = time.Now().UTC()
	}
	streakStart := firstFailure.FinishedAt
	if streakStart.IsZero() {
		streakStart = firstFailure.CreatedAt
	}
	if streakStart.IsZero() {
		return "", "", false
	}
	refUTC := refTime.UTC()
	startUTC := streakStart.UTC()
	if refUTC.Sub(startUTC) < scheduledReminderInterval && refUTC.Format("2006-01-02") == startUTC.Format("2006-01-02") {
		return "", "", false
	}
	return storage.NotificationKindAutomationRunFailed,
		fmt.Sprintf("auto_sched_fail:%s:%s:%s:reminder:%s", run.Account, run.AutomationID, incidentAnchor, refUTC.Format("2006-01-02")),
		true
}

func resolveAutomationRunActorSubjectID(ctx context.Context, auth storage.AuthStore, run storage.AutomationRun) string {
	if len(run.Payload) > 0 {
		var payload struct {
			Sender struct {
				SubjectID string `json:"subject_id"`
			} `json:"sender"`
		}
		if json.Unmarshal(run.Payload, &payload) == nil {
			if id := normalizeRealActorSubjectID(payload.Sender.SubjectID); id != "" {
				return id
			}
		}
	}
	if tb := normalizeRealActorSubjectID(run.TriggeredBy); tb != "" {
		if auth != nil {
			if subjects, err := auth.SubjectsByIDs(ctx, []string{tb}); err == nil {
				if _, exists := subjects[tb]; exists {
					return tb
				}
			}
			if run.Account != "" {
				if members, err := auth.ListAccountMembers(ctx, run.Account); err == nil {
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
	}
	return ""
}

func normalizeRealActorSubjectID(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" {
		return ""
	}
	if strings.HasPrefix(id, "system:") || strings.HasPrefix(id, automations.ActorPrefix) || strings.HasPrefix(id, "trigger:") {
		return ""
	}
	return id
}

// resolveWorkflowMaintainers finds responsible owners for a workflow:
//  1. Explicit slice admins/writers on the workflow's declared target_slice or
//     the most specific slice(s) covering run.Folder.
//  2. Fallback to account owners/admins when no narrower slice maintainers exist.
func resolveWorkflowMaintainers(ctx context.Context, auth storage.AuthStore, slices storage.SliceStore, run storage.AutomationRun, spec automations.RunSpec) []string {
	account := strings.ToLower(strings.TrimSpace(run.Account))
	if slices != nil {
		var candidateSlices []*corev1.Slice
		seenSliceID := map[string]bool{}
		addSlice := func(sl *corev1.Slice) {
			if sl == nil || sl.GetId() == "" || seenSliceID[sl.GetId()] {
				return
			}
			seenSliceID[sl.GetId()] = true
			candidateSlices = append(candidateSlices, sl)
		}

		resolveTargetSlice := func(raw string) {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				return
			}
			if acct, slName, ok := strings.Cut(raw, "/"); ok {
				if sl, err := slices.Resolve(ctx, &corev1.SliceRef{Account: acct, Slice: slName}); err == nil && sl != nil {
					addSlice(sl)
				}
				return
			}
			if sl, err := slices.Get(ctx, raw); err == nil && sl != nil {
				addSlice(sl)
				return
			}
			if account != "" {
				if sl, err := slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: raw}); err == nil && sl != nil {
					addSlice(sl)
				}
			}
		}
		resolveTargetSlice(spec.Automation.Slice)
		if spec.Automation.Action.Agent != nil {
			resolveTargetSlice(spec.Automation.Action.Agent.Slice)
		}

		// Collect slice members from declared target slices first.
		if maintainers := collectSliceMaintainers(ctx, slices, candidateSlices); len(maintainers) > 0 {
			return maintainers
		}

		// Next, find the most specific slice(s) covering run.Folder.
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

	// Fallback: account owners first, then account admins (sorted deterministically).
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
	out := make([]string, 0, len(owners)+len(admins))
	out = append(out, owners...)
	out = append(out, admins...)
	return out
}

func collectSliceMaintainers(ctx context.Context, slices storage.SliceStore, targets []*corev1.Slice) []string {
	if slices == nil || len(targets) == 0 {
		return nil
	}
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
		if p == "" {
			continue
		}
		if folder == p || strings.HasPrefix(folder, p+"/") {
			if len(p) > best {
				best = len(p)
			}
		}
	}
	return best
}

func formatAutomationNotificationTitle(run storage.AutomationRun, kind string) string {
	name := strings.TrimSpace(run.AutomationID)
	if name == "" {
		name = run.ID
	}
	switch kind {
	case storage.NotificationKindAutomationRunRecovered:
		return fmt.Sprintf("%s recovered", name)
	case storage.NotificationKindAutomationRunSucceeded:
		return fmt.Sprintf("%s succeeded", name)
	default:
		verb := "failed"
		switch run.Status {
		case storage.AutomationRunErrored:
			verb = "errored"
		case storage.AutomationRunTimedOut:
			verb = "timed out"
		}
		return fmt.Sprintf("%s %s", name, verb)
	}
}

func formatAutomationNotificationBody(run storage.AutomationRun, eventKind string) string {
	meta := fmt.Sprintf("run_id=%s automation_id=%s status=%s event_kind=%s",
		strings.TrimSpace(run.ID),
		strings.TrimSpace(run.AutomationID),
		strings.TrimSpace(run.Status),
		strings.TrimSpace(eventKind),
	)
	errText := strings.TrimSpace(run.Error)
	if errText == "" {
		return meta
	}
	if len(errText) > 200 {
		errText = errText[:200] + "…"
	}
	return fmt.Sprintf("%s (%s)", errText, meta)
}
