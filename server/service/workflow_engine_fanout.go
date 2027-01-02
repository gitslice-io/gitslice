package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
)

// FanOut implements events.Workflows: routes durable repository/changeset/issue/completion
// events to matching v2 workflows and evaluates check requirement sets for changeset patchsets.
func (e *WorkflowEngine) FanOut(ctx context.Context, event storage.Event, entities storage.EventEntities, envelope []byte) error {
	if e == nil || e.stores.Workflows == nil || e.stores.Repository == nil {
		return nil
	}
	// Targeted single-workflow triggers (manual, schedule, webhook) are dispatched
	// exclusively by their dedicated entrypoints with role/confirmation/signature
	// enforcement and must NEVER be broadcast-fanned out across an account.
	switch strings.TrimSpace(event.Kind) {
	case "manual", "schedule", "webhook":
		return nil
	}
	account := strings.TrimSpace(event.AccountID)
	if account == "" && entities.Slice != nil && entities.Slice.GetRef() != nil {
		account = strings.TrimSpace(entities.Slice.GetRef().GetAccount())
	}
	if account == "" && entities.Changeset != nil && entities.Changeset.GetAuthoringSlice() != nil {
		account = strings.TrimSpace(entities.Changeset.GetAuthoringSlice().GetAccount())
	}
	if account == "" && entities.Issue != nil && entities.Issue.GetSlice() != nil {
		account = strings.TrimSpace(entities.Issue.GetSlice().GetAccount())
	}
	if account == "" && entities.WorkflowRun != nil {
		account = strings.TrimSpace(entities.WorkflowRun.GetAccount())
	}
	if account == "" && event.SliceID != "" && e.stores.Slices != nil {
		if sl, serr := e.stores.Slices.Get(ctx, event.SliceID); serr == nil && sl != nil && sl.GetRef() != nil {
			account = strings.TrimSpace(sl.GetRef().GetAccount())
		}
	}
	if account == "" {
		return nil
	}

	// Ensure a matching workflow_events row exists for FK integrity.
	wfEvent := storage.WorkflowEventRecord{
		ID:             event.ID,
		AccountID:      account,
		Kind:           event.Kind,
		RootEventID:    event.ID,
		CausalDepth:    0,
		TrustLevel:     "trusted",
		ActorSubjectID: event.ActorSubjectID,
		ChangesetID:    event.ChangesetID,
		PatchsetID:     event.PatchsetID,
		CommitID:       event.CommitID,
		TargetRef:      event.TargetRef,
		TagName:        event.TagName,
		SliceID:        event.SliceID,
		IssueID:        event.IssueID,
		PayloadJSON:    string(envelope),
		CreatedAt:      event.CreatedAt,
	}
	if len(event.ChangedPaths) > 0 {
		if raw, err := json.Marshal(event.ChangedPaths); err == nil {
			wfEvent.ChangedPathsJSON = string(raw)
		}
	}
	if wfEvent.ID == "" {
		id, _ := objectid.RandomID("wev")
		wfEvent.ID = id
		wfEvent.RootEventID = id
	}
	if entities.Changeset != nil && entities.Slice != nil && e.stores.Auth != nil {
		actor := event.ActorSubjectID
		if actor == "" {
			actor = entities.Changeset.GetAuthor()
		}
		az := authz.New(e.stores.Auth)
		allowedAuto, err := az.AllowsPublicSliceAutoCompute(ctx, actor, entities.Changeset.GetAuthor(), entities.Slice)
		if err == nil && !allowedAuto {
			wfEvent.TrustLevel = "external"
		} else if az.Authorize(ctx, actor, entities.Slice, authz.ActionUseSecrets) != nil {
			wfEvent.TrustLevel = "secretless"
		}
		// Non-admin patchsets touching sensitive CI config/Dockerfile paths run secretless until an admin allows secrets.
		if wfEvent.TrustLevel == "trusted" && e.stores.Repository != nil && az.AuthorizeAccount(ctx, actor, account, authz.ActionAdmin) != nil {
			ps := currentPatchset(entities.Changeset)
			if wfEvent.PatchsetID != "" {
				for _, cand := range entities.Changeset.GetPatchsets() {
					if cand != nil && cand.GetId() == wfEvent.PatchsetID {
						ps = cand
						break
					}
				}
			}
			if ps != nil {
				headCommitID, _ := targetRefHeadCommitID(ctx, e.stores.Repository, entities.Changeset)
				if headCommitID == "" {
					headCommitID = ps.GetBaseCommitId()
				}
				if touched, serr := patchsetTouchedSensitiveCIPathAt(ctx, e.stores.Repository, headCommitID, ps); serr == nil && touched != "" {
					wfEvent.TrustLevel = "secretless"
				}
			}
		}
		if wfEvent.TrustLevel != "trusted" && entities.Changeset.GetId() != "" && wfEvent.PatchsetID != "" {
			if _, serr := e.stores.Workflows.GetPatchsetSecretAllowance(ctx, entities.Changeset.GetId(), wfEvent.PatchsetID); serr == nil {
				wfEvent.TrustLevel = "trusted"
			}
		}
	}
	// Persist deduplicated workflow event (idempotent on event ID).
	dedupeKey := "evt:" + wfEvent.ID
	effectiveEventID, _, err := e.stores.Workflows.IngestDeduplicatedEvent(ctx, wfEvent, "", "platform_event", dedupeKey, 24*time.Hour)
	if err != nil {
		return err
	}
	wfEvent.ID = effectiveEventID

	// For changeset patchset events, evaluate immutable ValidationSubject & CheckRequirementSet first.
	if (event.Kind == storage.EventChangesetCreated || event.Kind == storage.EventChangesetUpdated) &&
		entities.Changeset != nil && entities.Slice != nil {
		var ps *corev1.Patchset
		if event.PatchsetID != "" {
			for _, candidate := range entities.Changeset.GetPatchsets() {
				if candidate != nil && candidate.GetId() == event.PatchsetID {
					ps = candidate
					break
				}
			}
		}
		if ps == nil {
			ps = currentPatchset(entities.Changeset)
		}
		if ps != nil {
			if err := e.EvaluateValidationSubject(ctx, entities.Changeset, entities.Slice, ps, wfEvent); err != nil {
				slog.WarnContext(ctx, "evaluate validation subject failed", "changeset_id", entities.Changeset.GetId(), "patchset_id", ps.GetId(), "error", err)
			}
		}
	}

	// Route non-check (and post-submit / tag / issue / completion) workflows from projected catalog.
	defs, err := e.stores.Workflows.ListWorkflowDefinitionsByEvent(ctx, account, event.Kind)
	if err != nil {
		return err
	}
	var extraEventKinds []string
	if event.Kind == storage.EventChangesetCreated || event.Kind == storage.EventChangesetUpdated {
		extraEventKinds = append(extraEventKinds, "changeset")
	}
	if event.Kind == storage.EventChangesetSubmitted {
		extraEventKinds = append(extraEventKinds, "push")
	}
	if event.Kind == storage.EventIssueCreated {
		extraEventKinds = append(extraEventKinds, "issue.opened")
	}
	if len(extraEventKinds) > 0 {
		seen := make(map[string]bool, len(defs))
		for _, d := range defs {
			seen[d.WorkflowID] = true
		}
		for _, kind := range extraEventKinds {
			if extraDefs, cerr := e.stores.Workflows.ListWorkflowDefinitionsByEvent(ctx, account, kind); cerr == nil && len(extraDefs) > 0 {
				for _, d := range extraDefs {
					if !seen[d.WorkflowID] {
						seen[d.WorkflowID] = true
						defs = append(defs, d)
					}
				}
			}
		}
	}
	if len(defs) == 0 {
		return nil
	}

	targetRef := strings.TrimSpace(event.TargetRef)
	if targetRef == "" {
		if resolved, rerr := resolveAccountTargetRef(ctx, e.stores.Auth, account, ""); rerr == nil && resolved != "" {
			targetRef = resolved
		} else {
			targetRef = storage.DefaultTargetRef
		}
	}
	headCommit := strings.TrimSpace(event.CommitID)
	if headCommit == "" {
		if head, herr := e.stores.Repository.GetRef(ctx, targetRef); herr == nil && head != nil {
			headCommit = head.GetCommitId()
		}
	}

	// Gate external public-slice proposals before dispatching non-check workflows on any changeset.* event.
	if strings.HasPrefix(event.Kind, "changeset.") &&
		wfEvent.TrustLevel == "external" && entities.Changeset != nil {
		psID := firstNonEmptyString(wfEvent.PatchsetID, entities.Changeset.GetCurrentPatchsetId())
		_, ciErr := e.stores.Workflows.GetPatchsetCIAllowance(ctx, entities.Changeset.GetId(), psID)
		_, secErr := e.stores.Workflows.GetPatchsetSecretAllowance(ctx, entities.Changeset.GetId(), psID)
		if ciErr != nil && secErr != nil {
			return nil
		}
	}

	var boundSubjectID, boundReqSetID string
	if entities.Changeset != nil && (event.Kind == storage.EventChangesetMirrored || event.Kind == storage.EventChangesetCreated || event.Kind == storage.EventChangesetUpdated) {
		psID := firstNonEmptyString(wfEvent.PatchsetID, entities.Changeset.GetCurrentPatchsetId())
		if psID != "" {
			if subj, serr := e.stores.Workflows.GetValidationSubjectByPatchset(ctx, entities.Changeset.GetId(), psID); serr == nil {
				boundSubjectID = subj.ID
				boundReqSetID = subj.ActiveRequirementSetID
			}
		}
	}

	for _, def := range defs {
		if !def.Enabled {
			continue
		}
		rev, err := e.stores.Workflows.GetRevision(ctx, def.CurrentRevisionDigest)
		if err != nil {
			continue
		}
		var wf workflowspec.CompiledWorkflow
		if err := json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf); err != nil {
			continue
		}
		// Pre-submit check producers for changeset.created/updated are handled atomically inside EvaluateValidationSubject.
		if (event.Kind == storage.EventChangesetCreated || event.Kind == storage.EventChangesetUpdated) && len(wf.Checks) > 0 {
			continue
		}
		if !e.workflowMatchesEvent(ctx, wf, event, entities) {
			continue
		}
		if _, err := e.LaunchWorkflowForEvent(ctx, wf, def, rev, wfEvent, boundSubjectID, boundReqSetID, headCommit, targetRef, nil, false, "", ""); err != nil {
			slog.WarnContext(ctx, "launch workflow for event failed", "workflow_id", wf.ID, "event_id", wfEvent.ID, "error", err)
		}
	}
	return nil
}

func triggerEventMatchesKind(triggerEvent, eventKind string) bool {
	if triggerEvent == eventKind {
		return true
	}
	if triggerEvent == "changeset" && (eventKind == storage.EventChangesetCreated || eventKind == storage.EventChangesetUpdated) {
		return true
	}
	if triggerEvent == "push" && eventKind == storage.EventChangesetSubmitted {
		return true
	}
	if triggerEvent == "issue.opened" && eventKind == storage.EventIssueCreated {
		return true
	}
	return false
}

func workflowTriggersOnEventKind(wf workflowspec.CompiledWorkflow, eventKind string) bool {
	for _, tr := range wf.Triggers {
		if triggerEventMatchesKind(tr.Event, eventKind) {
			return true
		}
	}
	return false
}

type reviewEventPayload struct {
	Verdict            string   `json:"verdict"`
	Severity           string   `json:"severity"`
	MentionedUsernames []string `json:"mentioned_usernames"`
	WorkflowRunID      string   `json:"workflow_run_id"`
}

func (e *WorkflowEngine) workflowMatchesEvent(ctx context.Context, wf workflowspec.CompiledWorkflow, ev storage.Event, entities storage.EventEntities) bool {
	var evData reviewEventPayload
	if strings.TrimSpace(ev.Data) != "" {
		_ = json.Unmarshal([]byte(ev.Data), &evData)
	}
	actorUsername := ""
	if strings.TrimSpace(ev.ActorSubjectID) != "" && e != nil && e.stores.Auth != nil {
		actorUsername = strings.ToLower(strings.TrimSpace(newSubjectDirectory(e.stores.Auth).bestEffortUsername(ctx, ev.ActorSubjectID)))
	}
	sourceWorkflowID := ""
	if runID := strings.TrimSpace(evData.WorkflowRunID); runID != "" && e != nil && e.stores.Workflows != nil {
		if run, err := e.stores.Workflows.GetRun(ctx, runID); err == nil {
			sourceWorkflowID = strings.TrimSpace(run.WorkflowID)
		}
	}
	return matchWorkflowTriggers(wf, ev, entities, evData, actorUsername, sourceWorkflowID)
}

func workflowMatchesEvent(wf workflowspec.CompiledWorkflow, ev storage.Event, entities storage.EventEntities) bool {
	var evData reviewEventPayload
	if strings.TrimSpace(ev.Data) != "" {
		_ = json.Unmarshal([]byte(ev.Data), &evData)
	}
	return matchWorkflowTriggers(wf, ev, entities, evData, "", "")
}

func matchWorkflowTriggers(wf workflowspec.CompiledWorkflow, ev storage.Event, entities storage.EventEntities, evData reviewEventPayload, actorUsername, sourceWorkflowID string) bool {
	matchedTrigger := false
	for _, tr := range wf.Triggers {
		if !triggerEventMatchesKind(tr.Event, ev.Kind) {
			continue
		}
		if len(tr.Paths) > 0 && len(ev.ChangedPaths) > 0 {
			if !anyPathMatchesPatterns(wf.Folder, ev.ChangedPaths, tr.Paths) {
				continue
			}
		}
		if tr.Filter != nil {
			if len(tr.Filter.Slices) > 0 && entities.Slice != nil && entities.Slice.GetRef() != nil {
				handle := entities.Slice.GetRef().GetAccount() + "/" + entities.Slice.GetRef().GetSlice()
				ok := false
				for _, allowed := range tr.Filter.Slices {
					if strings.EqualFold(strings.TrimSpace(allowed), handle) || strings.EqualFold(strings.TrimSpace(allowed), entities.Slice.GetRef().GetSlice()) {
						ok = true
						break
					}
				}
				if !ok {
					continue
				}
			}
			if len(tr.Filter.Verdicts) > 0 {
				verdict := strings.ToLower(strings.TrimSpace(evData.Verdict))
				if verdict == "" || !containsFold(tr.Filter.Verdicts, verdict) {
					continue
				}
			}
			if len(tr.Filter.Severities) > 0 {
				sev := strings.ToLower(strings.TrimSpace(evData.Severity))
				if sev == "" || !containsFold(tr.Filter.Severities, sev) {
					continue
				}
			}
			if len(tr.Filter.Mentioned) > 0 {
				if !anyMentionMatches(evData.MentionedUsernames, tr.Filter.Mentioned) {
					continue
				}
			}
			excludeSelf := tr.Filter.ExcludeSelf != nil && *tr.Filter.ExcludeSelf
			if excludeSelf && isWorkflowSelfActor(wf, ev.ActorSubjectID, actorUsername, sourceWorkflowID) {
				continue
			}
		}
		matchedTrigger = true
		break
	}
	return matchedTrigger
}

func containsFold(list []string, target string) bool {
	for _, v := range list {
		if strings.EqualFold(strings.TrimSpace(v), target) {
			return true
		}
	}
	return false
}

func anyMentionMatches(mentioned, allowed []string) bool {
	for _, m := range mentioned {
		m = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(m), "@"))
		if m == "" {
			continue
		}
		for _, a := range allowed {
			a = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(a), "@"))
			if a != "" && m == a {
				return true
			}
		}
	}
	return false
}

func isWorkflowSelfActor(wf workflowspec.CompiledWorkflow, actorSubjectID, actorUsername, sourceWorkflowID string) bool {
	if sourceWorkflowID != "" && strings.EqualFold(strings.TrimSpace(sourceWorkflowID), strings.TrimSpace(wf.ID)) {
		return true
	}
	wfName := strings.ToLower(strings.TrimSpace(wf.Name))
	if wfName != "" && actorUsername != "" && strings.EqualFold(strings.TrimSpace(actorUsername), wfName) {
		return true
	}
	_ = actorSubjectID
	return false
}

func workflowMatchesPaths(wf workflowspec.CompiledWorkflow, changedPaths []string) bool {
	if len(changedPaths) == 0 {
		return true
	}
	var allPatterns []string
	for _, tr := range wf.Triggers {
		if len(tr.Paths) > 0 {
			allPatterns = append(allPatterns, tr.Paths...)
		}
	}
	if len(allPatterns) == 0 {
		// Default folder containment match.
		for _, p := range changedPaths {
			if pathWithinFolder(p, wf.Folder) {
				return true
			}
		}
		return false
	}
	return anyPathMatchesPatterns(wf.Folder, changedPaths, allPatterns)
}

func anyPathMatchesPatterns(folder string, changedPaths, patterns []string) bool {
	folderPrefix := strings.TrimRight(folder, "/") + "/"
	for _, p := range changedPaths {
		canon := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(p), "/"))
		if !pathWithinFolder(canon, folder) {
			continue
		}
		rel := strings.TrimPrefix(canon, folderPrefix)
		for _, pat := range patterns {
			cleanPat := strings.TrimPrefix(strings.TrimSpace(pat), "/")
			if ok, _ := doublestar.Match(cleanPat, rel); ok {
				return true
			}
			if ok, _ := doublestar.Match(cleanPat, canon); ok {
				return true
			}
		}
	}
	return false
}
