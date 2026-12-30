package changeset

import (
	"fmt"
	"io"
	"path"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func evaluateRequiredCheck(
	name, handle string,
	verdict *corev1.CheckVerdict,
	workflowRuns []*corev1.WorkflowRun,
	needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval bool,
	sensitivePath string,
) ReadinessCheckItem {
	matchedRun := matchWorkflowRunForCheck(name, verdict, workflowRuns)
	if verdict != nil {
		st := strings.ToLower(strings.TrimSpace(verdict.GetStatus()))
		// When a check verdict is still "pending", inspect any matched workflow run
		// so queued/running/failed workflow executions surface immediately.
		if st != "" && st != "pending" {
			item := verdictToReadinessItem(name, true, handle, verdict, matchedRun)
			if item.State == "failed" && looksLikeSecretError(item.Summary+" "+matchedWorkflowError(matchedRun)) {
				item.Reason = "missing folder secrets allowance"
				item.Remediation = fmt.Sprintf("gs cs allow-secrets %s", handle)
			}
			if item.State == "not_started" && item.Reason == "" {
				applyNotStartedReason(&item, handle, needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval, sensitivePath)
			}
			return item
		}
	}

	if matchedRun != nil {
		phase := strings.ToLower(strings.TrimSpace(matchedRun.GetPhase()))
		conclusion := strings.ToLower(strings.TrimSpace(matchedRun.GetConclusion()))
		raw := workflowRunDisplayStatus(matchedRun)
		item := ReadinessCheckItem{
			Name:               name,
			Required:           true,
			RawStatus:          raw,
			ProducerWorkflowID: clibase.FirstNonEmpty(verdict.GetProducerWorkflowId(), matchedRun.GetWorkflowId()),
			RunID:              matchedRun.GetId(),
			Runner:             matchedRun.GetAssignedRunnerName(),
			DurationMs:         workflowRunDurationMs(matchedRun),
			Summary:            oneLineText(clibase.FirstNonEmpty(matchedRun.GetError(), matchedRun.GetReason())),
		}
		if verdict != nil {
			item.Applicability = verdict.GetApplicability()
			if ev := verdict.GetActiveEvidence(); ev != nil {
				item.EvidenceKind = ev.GetEvidenceKind()
				item.EvidenceID = ev.GetId()
			}
		}
		switch {
		case phase == "queued" || phase == "running" || phase == "waiting":
			item.State = "running"
			if qr := strings.TrimSpace(matchedRun.GetQueueReason()); qr != "" {
				item.Reason = qr
				if strings.Contains(strings.ToLower(qr), "offline") {
					item.Remediation = "gs runner status"
				}
			}
			if item.Remediation == "" {
				item.Remediation = fmt.Sprintf("gs workflow logs %s --follow", matchedRun.GetId())
			}
		case phase == "completed" && (conclusion == "failure" || conclusion == "canceled" || conclusion == "timed_out" || conclusion == "infra_error"):
			item.State = "failed"
			if looksLikeSecretError(matchedRun.GetError() + " " + matchedRun.GetReason()) {
				item.Reason = "missing folder secrets allowance"
				item.Remediation = fmt.Sprintf("gs cs allow-secrets %s", handle)
			} else {
				item.Remediation = fmt.Sprintf("gs workflow logs %s --failures && gs workflow rerun %s", matchedRun.GetId(), matchedRun.GetId())
			}
		case phase == "completed" && conclusion == "success":
			item.State = "not_started"
			item.Reason = "workflow succeeded without reporting a check result"
			item.Remediation = fmt.Sprintf("gs workflow logs %s", matchedRun.GetId())
		default:
			item.State = "not_started"
			applyNotStartedReason(&item, handle, needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval, sensitivePath)
		}
		return item
	}

	item := ReadinessCheckItem{
		Name:     name,
		Required: true,
		State:    "not_started",
	}
	if verdict != nil {
		item.RawStatus = strings.ToLower(strings.TrimSpace(verdict.GetStatus()))
		item.Applicability = verdict.GetApplicability()
		item.ProducerWorkflowID = verdict.GetProducerWorkflowId()
	}
	applyNotStartedReason(&item, handle, needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval, sensitivePath)
	return item
}

func verdictToReadinessItem(name string, required bool, handle string, verdict *corev1.CheckVerdict, run *corev1.WorkflowRun) ReadinessCheckItem {
	raw := strings.ToLower(strings.TrimSpace(verdict.GetStatus()))
	ev := verdict.GetActiveEvidence()
	runID := clibase.FirstNonEmpty(ev.GetRunId(), run.GetId())
	item := ReadinessCheckItem{
		Name:               name,
		Required:           required,
		RawStatus:          raw,
		Applicability:      verdict.GetApplicability(),
		EvidenceKind:       ev.GetEvidenceKind(),
		EvidenceID:         ev.GetId(),
		ProducerWorkflowID: clibase.FirstNonEmpty(verdict.GetProducerWorkflowId(), run.GetWorkflowId()),
		RunID:              runID,
		Runner:             run.GetAssignedRunnerName(),
		DurationMs:         workflowRunDurationMs(run),
		Summary:            oneLineText(ev.GetSummary()),
	}
	switch raw {
	case "passed":
		item.State = "passed"
	case "overridden":
		item.State = "passed"
		if ov := verdict.GetOverrideEvidence(); ov != nil {
			item.Summary = oneLineText(clibase.FirstNonEmpty(ov.GetOverrideReason(), ov.GetSummary(), item.Summary))
		}
	case "not_applicable":
		item.State = "passed"
		if item.Summary == "" {
			item.Summary = oneLineText(verdict.GetApplicabilityReason())
		}
	case "running":
		item.State = "running"
		if run != nil && strings.TrimSpace(run.GetQueueReason()) != "" {
			item.Reason = strings.TrimSpace(run.GetQueueReason())
		}
		if strings.Contains(strings.ToLower(item.Reason), "offline") {
			item.Remediation = "gs runner status"
		} else {
			item.Remediation = fmt.Sprintf("gs workflow watch %s", handle)
		}
	case "failed", "failure", "errored", "canceled", "cancelled", "timed_out", "infra_error":
		item.State = "failed"
		if item.Summary == "" {
			item.Summary = oneLineText(clibase.FirstNonEmpty(ev.GetReason(), run.GetError(), run.GetReason()))
		}
		switch {
		case runID != "":
			item.Remediation = fmt.Sprintf("gs workflow logs %s --failures && gs workflow rerun %s", runID, runID)
		case item.ProducerWorkflowID != "":
			item.Remediation = fmt.Sprintf("gs workflow rerun --changeset %s %s", handle, item.ProducerWorkflowID)
		default:
			item.Remediation = fmt.Sprintf("gs cs checks %s", handle)
		}
	case "skipped":
		item.State = "not_started"
		if item.Summary != "" {
			item.Reason = item.Summary
		} else if ev != nil && strings.TrimSpace(ev.GetReason()) != "" {
			item.Reason = oneLineText(ev.GetReason())
		} else {
			item.Reason = "check was skipped"
		}
		if runID != "" {
			item.Remediation = fmt.Sprintf("gs workflow rerun %s", runID)
		} else if item.ProducerWorkflowID != "" {
			item.Remediation = fmt.Sprintf("gs workflow rerun --changeset %s %s", handle, item.ProducerWorkflowID)
		} else {
			item.Remediation = fmt.Sprintf("gs workflow runs --changeset %s", handle)
		}
	default:
		item.State = "not_started"
		if raw != "" && raw != "pending" {
			item.Reason = fmt.Sprintf("check status is %s", raw)
		}
	}
	return item
}

func workflowRunDurationMs(run *corev1.WorkflowRun) int64 {
	if run == nil || run.GetMetrics() == nil {
		return 0
	}
	return run.GetMetrics().GetSetupMs() + run.GetMetrics().GetRunMs()
}

func applyNotStartedReason(item *ReadinessCheckItem, handle string, needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval bool, sensitivePath string) {
	switch {
	case needsCIApproval:
		if sensitivePath != "" {
			item.Reason = fmt.Sprintf("external patchset touches %s; waiting for account admin CI approval", sensitivePath)
		} else {
			item.Reason = "external/contributor patchset waiting for maintainer CI approval"
		}
		item.Remediation = fmt.Sprintf("gs cs approve-ci %s", handle)
	case needsSecretsApproval:
		if sensitivePath != "" {
			item.Reason = fmt.Sprintf("patchset modifies %s; secret-gated checks wait for admin secret allowance", sensitivePath)
		} else {
			item.Reason = "waiting for folder secrets allowance"
		}
		item.Remediation = fmt.Sprintf("gs cs allow-secrets %s", handle)
	case externalSecretless:
		item.Reason = "external patchset waiting for folder secrets allowance"
		item.Remediation = fmt.Sprintf("gs cs allow-secrets %s", handle)
	case !secretsApproved && hasUnsatisfiedConfigApproval:
		p := clibase.FirstNonEmpty(sensitivePath, ".gitslice/")
		item.Reason = fmt.Sprintf("patchset modifies %s; secret-gated checks wait for admin secret allowance", p)
		item.Remediation = fmt.Sprintf("gs cs allow-secrets %s", handle)
	case isExternalMirrorCheckName(item.Name):
		item.Reason = "waiting for draft Git mirror / external CI"
		item.Remediation = fmt.Sprintf("gs workflow runs --changeset %s", handle)
	default:
		item.Reason = "no workflow run started yet on current patchset"
		item.Remediation = fmt.Sprintf("gs workflow runs --changeset %s", handle)
	}
}

func buildApprovalItems(cs *corev1.Changeset, handle string) []ReadinessApprovalItem {
	if cs == nil {
		return nil
	}
	if status := cs.GetApprovalStatus(); status != nil && len(status.GetRequirements()) > 0 {
		out := make([]ReadinessApprovalItem, 0, len(status.GetRequirements()))
		for _, req := range status.GetRequirements() {
			if req == nil {
				continue
			}
			item := ReadinessApprovalItem{
				Kind:      req.GetKind(),
				Label:     clibase.FirstNonEmpty(req.GetLabel(), req.GetKind()),
				Detail:    strings.TrimSpace(req.GetDetail()),
				Satisfied: req.GetSatisfied(),
				Current:   req.GetCurrent(),
				Required:  req.GetRequired(),
			}
			if !item.Satisfied {
				item.Remediation = fmt.Sprintf("gs cs approve %s", handle)
			}
			out = append(out, item)
		}
		return out
	}

	// Fallback when server did not populate ApprovalStatus (e.g. unit fixtures).
	req := CurrentPatchsetSubmitRequirements(cs)
	if req == nil {
		req = cs.GetSubmitRequirements()
	}
	if req == nil || (req.GetRequiredApprovals() <= 0 && req.GetRequiredHumanApprovals() <= 0) {
		return nil
	}
	psID := cs.GetCurrentPatchsetId()
	count := int32(0)
	seen := map[string]bool{}
	for _, a := range cs.GetApprovals() {
		if a == nil {
			continue
		}
		if psID != "" && a.GetPatchsetId() != "" && a.GetPatchsetId() != psID {
			continue
		}
		key := clibase.FirstNonEmpty(a.GetSubjectId(), a.GetUsername())
		if key != "" && !seen[key] {
			seen[key] = true
			count++
		}
	}
	var out []ReadinessApprovalItem
	if req.GetRequiredApprovals() > 0 {
		label := "Approvals"
		if strings.TrimSpace(req.GetApprovers()) != "" {
			label = fmt.Sprintf("Approvals from %s", strings.TrimSpace(req.GetApprovers()))
		}
		satisfied := count >= req.GetRequiredApprovals()
		item := ReadinessApprovalItem{
			Kind:      "slice_approvals",
			Label:     label,
			Satisfied: satisfied,
			Current:   count,
			Required:  req.GetRequiredApprovals(),
		}
		if !satisfied {
			item.Remediation = fmt.Sprintf("gs cs approve %s", handle)
		}
		out = append(out, item)
	}
	if req.GetRequiredHumanApprovals() > 0 {
		label := "Human approvals"
		if strings.TrimSpace(req.GetApprovers()) != "" {
			label = fmt.Sprintf("Human approvals from %s", strings.TrimSpace(req.GetApprovers()))
		}
		satisfied := count >= req.GetRequiredHumanApprovals()
		item := ReadinessApprovalItem{
			Kind:      "slice_human_approvals",
			Label:     label,
			Satisfied: satisfied,
			Current:   count,
			Required:  req.GetRequiredHumanApprovals(),
		}
		if !satisfied {
			item.Remediation = fmt.Sprintf("gs cs approve %s", handle)
		}
		out = append(out, item)
	}
	return out
}

func matchWorkflowRunForCheck(checkKey string, verdict *corev1.CheckVerdict, runs []*corev1.WorkflowRun) *corev1.WorkflowRun {
	if len(runs) == 0 {
		return nil
	}
	if verdict != nil {
		if wantRunID := strings.TrimSpace(verdict.GetActiveEvidence().GetRunId()); wantRunID != "" {
			for _, wr := range runs {
				if wr != nil && wr.GetId() == wantRunID {
					return wr
				}
			}
		}
		if producerWF := strings.TrimSpace(verdict.GetProducerWorkflowId()); producerWF != "" {
			var best *corev1.WorkflowRun
			for _, wr := range runs {
				if wr == nil || strings.TrimSpace(wr.GetWorkflowId()) != producerWF {
					continue
				}
				if best == nil || wr.GetAttempt() > best.GetAttempt() || (wr.GetAttempt() == best.GetAttempt() && wr.GetCreatedAt() > best.GetCreatedAt()) {
					best = wr
				}
			}
			if best != nil {
				return best
			}
		}
	}
	checkKey = strings.TrimSpace(checkKey)
	var best *corev1.WorkflowRun
	for _, wr := range runs {
		if wr == nil {
			continue
		}
		wid := strings.TrimSpace(wr.GetWorkflowId())
		if wid == "" {
			continue
		}
		matched := wid == checkKey
		if !matched {
			if idx := strings.LastIndex(wid, "/"); idx >= 0 && wid[idx+1:] == checkKey {
				matched = true
			} else if idx := strings.LastIndex(checkKey, "/"); idx >= 0 && checkKey[idx+1:] == wid {
				matched = true
			}
		}
		if !matched {
			continue
		}
		if best == nil || wr.GetAttempt() > best.GetAttempt() || (wr.GetAttempt() == best.GetAttempt() && wr.GetCreatedAt() > best.GetCreatedAt()) {
			best = wr
		}
	}
	return best
}

func matchedWorkflowError(wr *corev1.WorkflowRun) string {
	if wr == nil {
		return ""
	}
	return clibase.FirstNonEmpty(wr.GetError(), wr.GetReason())
}

func looksLikeSecretError(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	for _, needle := range []string{
		"no secret ",
		"secret allowance",
		"secrets are withheld",
		"requires secret",
		"gs cs allow-secrets",
		"gs auto allow",
		"ci secrets could not be loaded",
		"allowpatchsetsecrets",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isExternalMirrorCheckName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == "github-ci" || strings.HasSuffix(lower, "/github-ci")
}

func firstSensitiveCIPath(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	if p := strings.TrimSpace(cs.GetCiApprovalStatus().GetSensitivePath()); p != "" {
		return p
	}
	var paths []string
	if ps := CurrentPatchset(cs); ps != nil {
		paths = PatchsetChangedPaths(ps)
	}
	if len(paths) == 0 {
		paths = cs.GetAffectedPaths()
	}
	for _, raw := range paths {
		if isSensitiveCIPath(raw) {
			return raw
		}
	}
	return ""
}

func isSensitiveCIPath(raw string) bool {
	cleaned := path.Clean("/" + strings.TrimSpace(raw))
	if strings.Contains(cleaned, "/.gitslice/") || strings.HasSuffix(cleaned, "/.gitslice") {
		return true
	}
	base := strings.ToLower(path.Base(cleaned))
	if base == "dockerfile" || strings.HasSuffix(base, ".dockerfile") {
		return true
	}
	if strings.Contains(cleaned, "/ci/") || strings.Contains(cleaned, "/ops/ci/") || strings.Contains(cleaned, "/ops/proto/") {
		return true
	}
	return false
}

func oneLineText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if len(s) > 160 {
		return s[:157] + "..."
	}
	return s
}

func summarizeShortPaths(paths []string) string {
	switch len(paths) {
	case 0:
		return ""
	case 1:
		return paths[0]
	case 2:
		return paths[0] + ", " + paths[1]
	default:
		return fmt.Sprintf("%s (+%d more)", paths[0], len(paths)-1)
	}
}

// PrintReadinessSummary writes the scannable readiness checklist and numbered
// blocker remediations to w.
func PrintReadinessSummary(w io.Writer, r *ReadinessSummary) {
	if r == nil {
		return
	}
	if r.Ready {
		fmt.Fprintln(w, "readiness: ready")
	} else {
		noun := "blockers"
		if len(r.Blockers) == 1 {
			noun = "blocker"
		}
		fmt.Fprintf(w, "readiness: blocked (%d %s)\n", len(r.Blockers), noun)
	}

	if len(r.RequiredChecks) > 0 {
		fmt.Fprintln(w, "required_checks:")
		for _, item := range r.RequiredChecks {
			printReadinessCheckLine(w, item)
		}
	}
	if len(r.OtherChecks) > 0 {
		header := "other_checks:"
		if len(r.RequiredChecks) == 0 {
			header = "checks:"
		}
		fmt.Fprintln(w, header)
		for _, item := range r.OtherChecks {
			printReadinessCheckLine(w, item)
		}
	}
	if r.CIApproval != nil && r.CIApproval.Required {
		fmt.Fprintln(w, "ci_approval:")
		if r.CIApproval.Approved {
			if r.CIApproval.ApprovedBy != "" {
				fmt.Fprintf(w, "  [approved] by %s\n", r.CIApproval.ApprovedBy)
			} else {
				fmt.Fprintln(w, "  [approved]")
			}
		} else {
			extra := ""
			if r.CIApproval.TouchesSensitiveConfig {
				if r.CIApproval.SensitivePath != "" {
					extra = fmt.Sprintf(" (touches %s; requires account admin)", r.CIApproval.SensitivePath)
				} else {
					extra = " (touches sensitive config; requires account admin)"
				}
			}
			fmt.Fprintf(w, "  [required] external patchset waiting for CI approval%s\n", extra)
		}
	}
	if len(r.Approvals) > 0 {
		fmt.Fprintln(w, "approvals:")
		for _, ap := range r.Approvals {
			badge := "missing"
			if ap.Satisfied {
				badge = "passed"
			}
			line := fmt.Sprintf("  [%s] %s (%d/%d)", badge, ap.Label, ap.Current, ap.Required)
			if ap.Detail != "" {
				line += " — " + ap.Detail
			}
			fmt.Fprintln(w, line)
		}
	}
	if len(r.Blockers) > 0 {
		fmt.Fprintln(w, "blockers:")
		for i, b := range r.Blockers {
			fmt.Fprintf(w, "  %d. %s\n", i+1, b.Summary)
			if b.Remediation != "" {
				fmt.Fprintf(w, "     fix: %s\n", b.Remediation)
			}
		}
	}
}

func printReadinessCheckLine(w io.Writer, item ReadinessCheckItem) {
	stateLabel := item.State
	if stateLabel == "not_started" {
		stateLabel = "not started"
	}
	var meta []string
	if item.RunID != "" {
		meta = append(meta, item.RunID)
	}
	if item.RawStatus != "" && item.RawStatus != stateLabel && item.RawStatus != item.State {
		meta = append(meta, item.RawStatus)
	}
	if item.EvidenceKind != "" && item.EvidenceKind != "platform_execution" && item.EvidenceKind != "runner_execution" {
		meta = append(meta, item.EvidenceKind)
	}
	if item.Runner != "" {
		meta = append(meta, "on "+item.Runner)
	}
	if dur := FormatCheckRunDuration(item.DurationMs); dur != "" {
		meta = append(meta, dur)
	}
	line := fmt.Sprintf("  [%s] %s", stateLabel, item.Name)
	if len(meta) > 0 {
		line += " (" + strings.Join(meta, ", ") + ")"
	}
	detail := clibase.FirstNonEmpty(item.Reason, item.Summary)
	if detail != "" {
		line += " — " + detail
	}
	fmt.Fprintln(w, line)
}
