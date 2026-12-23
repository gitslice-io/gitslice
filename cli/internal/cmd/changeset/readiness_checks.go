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
	run *corev1.CheckRun,
	autoRuns []*corev1.AutomationRun,
	needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval bool,
	sensitivePath string,
) ReadinessCheckItem {
	matchedAuto := matchAutomationRunForCheck(name, run, autoRuns)
	if run != nil {
		item := checkRunToReadinessItem(name, true, handle, run, matchedAuto)
		if item.State == "failed" && looksLikeSecretError(item.Summary+" "+matchedAutoError(matchedAuto)) {
			item.Reason = "missing folder secrets allowance"
			item.Remediation = fmt.Sprintf("gs auto allow %s", handle)
		}
		if item.State == "not_started" && item.Reason == "" {
			applyNotStartedReason(&item, handle, needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval, sensitivePath)
		}
		return item
	}

	if matchedAuto != nil {
		raw := strings.ToLower(strings.TrimSpace(matchedAuto.GetStatus()))
		item := ReadinessCheckItem{
			Name:            name,
			Required:        true,
			RawStatus:       raw,
			AutomationRunID: matchedAuto.GetId(),
			Summary:         oneLineText(matchedAuto.GetError()),
		}
		switch raw {
		case "queued", "running", "waiting":
			item.State = "running"
			item.Remediation = fmt.Sprintf("gs auto logs %s --follow", matchedAuto.GetId())
		case "failed", "errored", "canceled", "timed_out":
			item.State = "failed"
			if looksLikeSecretError(matchedAuto.GetError()) {
				item.Reason = "missing folder secrets allowance"
				item.Remediation = fmt.Sprintf("gs auto allow %s", handle)
			} else {
				item.Remediation = fmt.Sprintf("gs auto logs %s --failures && gs auto rerun %s", matchedAuto.GetId(), matchedAuto.GetId())
			}
		case "succeeded":
			item.State = "not_started"
			item.Reason = "automation succeeded without reporting a check result"
			item.Remediation = fmt.Sprintf("gs auto logs %s", matchedAuto.GetId())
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
	applyNotStartedReason(&item, handle, needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval, sensitivePath)
	return item
}

func checkRunToReadinessItem(name string, required bool, handle string, run *corev1.CheckRun, autoRun *corev1.AutomationRun) ReadinessCheckItem {
	raw := strings.ToLower(strings.TrimSpace(run.GetStatus()))
	item := ReadinessCheckItem{
		Name:            name,
		Required:        required,
		RawStatus:       raw,
		RunID:           run.GetId(),
		AutomationRunID: clibase.FirstNonEmpty(run.GetAutomationRunId(), autoRun.GetId()),
		Daemon:          run.GetDaemonName(),
		DurationMs:      run.GetDurationMs(),
		Summary:         oneLineText(run.GetSummary()),
	}
	switch raw {
	case "passed":
		item.State = "passed"
	case "running", "queued":
		item.State = "running"
		if raw == "queued" && !run.GetDaemonOnline() && strings.TrimSpace(run.GetDaemonLastSeenAt()) != "" {
			item.DaemonOffline = true
			daemonLabel := clibase.FirstNonEmpty(run.GetDaemonName(), run.GetDaemonId(), "assigned runner")
			item.Reason = fmt.Sprintf("daemon %s is offline", daemonLabel)
			item.Remediation = "gs runner status"
		} else {
			item.Remediation = fmt.Sprintf("gs auto watch %s", handle)
		}
	case "failed", "errored", "canceled", "timed_out":
		item.State = "failed"
		if item.Summary == "" && autoRun != nil {
			item.Summary = oneLineText(autoRun.GetError())
		}
		if run.GetId() != "" {
			item.Remediation = fmt.Sprintf("gs auto logs %s --failures && gs auto rerun --changeset %s %s", run.GetId(), handle, name)
		} else {
			item.Remediation = fmt.Sprintf("gs auto rerun --changeset %s %s", handle, name)
		}
	case "skipped":
		item.State = "not_started"
		if item.Summary != "" {
			item.Reason = item.Summary
		} else {
			item.Reason = "check run was skipped"
		}
		item.Remediation = fmt.Sprintf("gs auto rerun --changeset %s %s", handle, name)
	default:
		item.State = "not_started"
		if raw != "" {
			item.Reason = fmt.Sprintf("check status is %s", raw)
		}
	}
	return item
}

func applyNotStartedReason(item *ReadinessCheckItem, handle string, needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval bool, sensitivePath string) {
	switch {
	case needsCIApproval:
		if sensitivePath != "" {
			item.Reason = fmt.Sprintf("external patchset touches %s; waiting for account admin CI approval", sensitivePath)
		} else {
			item.Reason = "external/contributor patchset waiting for maintainer CI approval"
		}
		item.Remediation = fmt.Sprintf("gs auto approve-ci %s", handle)
	case needsSecretsApproval:
		if sensitivePath != "" {
			item.Reason = fmt.Sprintf("patchset modifies %s; secret-gated checks wait for admin secret allowance", sensitivePath)
		} else {
			item.Reason = "waiting for folder secrets allowance"
		}
		item.Remediation = fmt.Sprintf("gs auto allow %s", handle)
	case externalSecretless:
		item.Reason = "external patchset waiting for folder secrets allowance"
		item.Remediation = fmt.Sprintf("gs auto allow %s", handle)
	case !secretsApproved && (hasUnsatisfiedConfigApproval || sensitivePath != ""):
		p := clibase.FirstNonEmpty(sensitivePath, ".gitslice/")
		item.Reason = fmt.Sprintf("patchset modifies %s; secret-gated checks wait for admin secret allowance", p)
		item.Remediation = fmt.Sprintf("gs auto allow %s", handle)
	case isExternalMirrorCheckName(item.Name):
		item.Reason = "waiting for draft Git mirror / external CI"
		item.Remediation = fmt.Sprintf("gs auto runs --changeset %s", handle)
	default:
		item.Reason = "no check run started yet on current patchset"
		item.Remediation = fmt.Sprintf("gs auto runs --changeset %s", handle)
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

	// Fallback when server did not populate ApprovalStatus (e.g. older server or tests).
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

func matchAutomationRunForCheck(checkName string, checkRun *corev1.CheckRun, autoRuns []*corev1.AutomationRun) *corev1.AutomationRun {
	if len(autoRuns) == 0 {
		return nil
	}
	if checkRun != nil && strings.TrimSpace(checkRun.GetAutomationRunId()) != "" {
		wantID := strings.TrimSpace(checkRun.GetAutomationRunId())
		for _, ar := range autoRuns {
			if ar != nil && ar.GetId() == wantID {
				return ar
			}
		}
	}
	checkName = strings.TrimSpace(checkName)
	var best *corev1.AutomationRun
	for _, ar := range autoRuns {
		if ar == nil {
			continue
		}
		aid := strings.TrimSpace(ar.GetAutomationId())
		if aid == "" {
			continue
		}
		matched := aid == checkName
		if !matched {
			if idx := strings.LastIndex(aid, "/"); idx >= 0 && aid[idx+1:] == checkName {
				matched = true
			} else if idx := strings.LastIndex(checkName, "/"); idx >= 0 && checkName[idx+1:] == aid {
				matched = true
			}
		}
		if !matched {
			continue
		}
		if best == nil || ar.GetAttempt() > best.GetAttempt() || (ar.GetAttempt() == best.GetAttempt() && ar.GetCreatedAt() > best.GetCreatedAt()) {
			best = ar
		}
	}
	return best
}

func matchedAutoError(ar *corev1.AutomationRun) string {
	if ar == nil {
		return ""
	}
	return ar.GetError()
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
	if id := clibase.FirstNonEmpty(item.RunID, item.AutomationRunID); id != "" {
		meta = append(meta, id)
	}
	if item.RawStatus != "" && item.RawStatus != stateLabel && item.RawStatus != item.State {
		meta = append(meta, item.RawStatus)
	}
	if item.Daemon != "" {
		meta = append(meta, "on "+item.Daemon)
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
