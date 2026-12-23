package changeset

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/mcpserver"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/proto"
)

// ShowFlags controls optional output compaction for `gs cs show`.
type ShowFlags struct {
	Brief   bool
	NoEdits bool
}

// ReadinessData holds best-effort check and automation run state fetched for
// building a changeset's unified readiness summary.
type ReadinessData struct {
	CheckRuns      []*corev1.CheckRun
	AutomationRuns []*corev1.AutomationRun
}

// ReadinessSummary is the unified readiness and blocker report shared by
// `gs cs status`, `gs cs show`, and `gs cs explain`.
type ReadinessSummary struct {
	Ready          bool                    `json:"ready"`
	RequiredChecks []ReadinessCheckItem    `json:"required_checks,omitempty"`
	OtherChecks    []ReadinessCheckItem    `json:"other_checks,omitempty"`
	CIApproval     *ReadinessCIApproval    `json:"ci_approval,omitempty"`
	Approvals      []ReadinessApprovalItem `json:"approvals,omitempty"`
	Blockers       []ReadinessBlocker      `json:"blockers,omitempty"`
}

// ReadinessCheckItem describes one required or optional check's current state.
type ReadinessCheckItem struct {
	Name            string `json:"name"`
	Required        bool   `json:"required"`
	State           string `json:"state"` // "passed", "failed", "running", "not_started"
	RawStatus       string `json:"raw_status,omitempty"`
	RunID           string `json:"run_id,omitempty"`
	AutomationRunID string `json:"automation_run_id,omitempty"`
	Daemon          string `json:"daemon,omitempty"`
	DaemonOffline   bool   `json:"daemon_offline,omitempty"`
	DurationMs      int64  `json:"duration_ms,omitempty"`
	Summary         string `json:"summary,omitempty"`
	Reason          string `json:"reason,omitempty"`
	Remediation     string `json:"remediation,omitempty"`
}

// ReadinessApprovalItem describes one server- or slice-evaluated approval gate.
type ReadinessApprovalItem struct {
	Kind        string `json:"kind"`
	Label       string `json:"label"`
	Detail      string `json:"detail,omitempty"`
	Satisfied   bool   `json:"satisfied"`
	Current     int32  `json:"current"`
	Required    int32  `json:"required"`
	Remediation string `json:"remediation,omitempty"`
}

// ReadinessCIApproval describes maintainer CI compute approval for an external
// proposer on a public slice.
type ReadinessCIApproval struct {
	Required               bool   `json:"required"`
	Approved               bool   `json:"approved"`
	ApprovedBy             string `json:"approved_by,omitempty"`
	TouchesSensitiveConfig bool   `json:"touches_sensitive_config,omitempty"`
	SensitivePath          string `json:"sensitive_path,omitempty"`
	Remediation            string `json:"remediation,omitempty"`
}

// ReadinessBlocker describes one concrete blocker preventing submission/landing
// along with a one-line remediation command.
type ReadinessBlocker struct {
	Kind        string `json:"kind"`
	Target      string `json:"target,omitempty"`
	Summary     string `json:"summary"`
	Remediation string `json:"remediation,omitempty"`
}

func isTerminalChangesetStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "submitted", "abandoned":
		return true
	default:
		return false
	}
}

// FetchReadinessData fetches current-patchset check runs (and, when needed to
// diagnose missing or failing required checks, automation runs) on a best-effort
// basis. RPC errors are ignored so status/show/explain always succeed on older
// servers or restricted callers.
func FetchReadinessData(ctx context.Context, s clibase.Session, cs *corev1.Changeset) ReadinessData {
	if cs == nil || s == nil || s.Conn() == nil || isTerminalChangesetStatus(cs.GetStatus()) {
		return ReadinessData{}
	}
	patchsetID := strings.TrimSpace(cs.GetCurrentPatchsetId())
	var out ReadinessData
	if patchsetID != "" {
		if res, err := s.Check().ListCheckRuns(s.Ctx(), &corev1.ListCheckRunsRequest{
			ChangesetId: cs.GetId(),
			PatchsetId:  patchsetID,
		}); err == nil && res != nil {
			out.CheckRuns = mcpserver.LatestPatchsetCheckRuns(res.GetRuns(), patchsetID)
		}
	}
	required := requiredCheckNames(cs)
	if needsAutomationDiagnostics(required, out.CheckRuns) {
		if ares, err := s.Automation().ListAutomationRuns(s.Ctx(), &corev1.ListAutomationRunsRequest{
			ChangesetId: cs.GetId(),
			Limit:       50,
		}); err == nil && ares != nil {
			out.AutomationRuns = currentPatchsetAutomationRuns(ares.GetRuns(), patchsetID)
		}
	}
	return out
}

func needsAutomationDiagnostics(required []string, runs []*corev1.CheckRun) bool {
	if len(required) == 0 {
		return false
	}
	byName := make(map[string]*corev1.CheckRun, len(runs))
	for _, r := range runs {
		if r != nil {
			byName[r.GetCheckName()] = r
		}
	}
	for _, name := range required {
		r, ok := byName[name]
		if !ok || r == nil {
			return true
		}
		st := strings.ToLower(strings.TrimSpace(r.GetStatus()))
		if st != "passed" && st != "running" && st != "queued" {
			return true
		}
	}
	return false
}

func currentPatchsetAutomationRuns(runs []*corev1.AutomationRun, patchsetID string) []*corev1.AutomationRun {
	if len(runs) == 0 {
		return nil
	}
	patchsetID = strings.TrimSpace(patchsetID)
	out := make([]*corev1.AutomationRun, 0, len(runs))
	for _, r := range runs {
		if r == nil {
			continue
		}
		if patchsetID != "" && strings.TrimSpace(r.GetPatchsetId()) != "" && r.GetPatchsetId() != patchsetID {
			continue
		}
		if r.GetEventKind() == "push" || r.GetEventKind() == "changeset.submitted" {
			continue
		}
		out = append(out, r)
	}
	return out
}

func requiredCheckNames(cs *corev1.Changeset) []string {
	if cs == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(names []string) {
		for _, n := range names {
			n = strings.TrimSpace(n)
			if n == "" || seen[n] {
				continue
			}
			seen[n] = true
			out = append(out, n)
		}
	}
	if req := CurrentPatchsetSubmitRequirements(cs); req != nil {
		add(req.GetRequiredChecks())
	}
	if req := cs.GetSubmitRequirements(); req != nil {
		add(req.GetRequiredChecks())
	}
	return out
}

// BuildReadinessSummary computes the unified readiness checklist and blockers
// for an open changeset. Returns nil for submitted/abandoned changesets.
func BuildReadinessSummary(cs *corev1.Changeset, data ReadinessData) *ReadinessSummary {
	if cs == nil || isTerminalChangesetStatus(cs.GetStatus()) {
		return nil
	}
	handle := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.GetId())
	summary := &ReadinessSummary{}

	ciStatus := cs.GetCiApprovalStatus()
	needsCIApproval := ciStatus != nil && ciStatus.GetRequired() && !ciStatus.GetApproved()
	secretsApproved := ciStatus != nil && ciStatus.GetSecretsApproved()
	needsSecretsApproval := ciStatus != nil && ciStatus.GetSecretsApprovalRequired() && !secretsApproved
	externalSecretless := ciStatus != nil && ciStatus.GetRequired() && ciStatus.GetApproved() && !secretsApproved
	if ciStatus != nil && ciStatus.GetRequired() {
		item := &ReadinessCIApproval{
			Required:               true,
			Approved:               ciStatus.GetApproved(),
			ApprovedBy:             ciStatus.GetApprovedBy(),
			TouchesSensitiveConfig: ciStatus.GetTouchesSensitiveConfig(),
			SensitivePath:          ciStatus.GetSensitivePath(),
		}
		if !ciStatus.GetApproved() {
			item.Remediation = fmt.Sprintf("gs auto approve-ci %s", handle)
		}
		summary.CIApproval = item
	}

	sensitivePath := clibase.FirstNonEmpty(ciStatus.GetSecretsSensitivePath(), firstSensitiveCIPath(cs))
	hasUnsatisfiedConfigApproval := false
	for _, req := range cs.GetApprovalStatus().GetRequirements() {
		if req != nil && req.GetKind() == "gitslice_config" && !req.GetSatisfied() {
			hasUnsatisfiedConfigApproval = true
			break
		}
	}

	runByName := make(map[string]*corev1.CheckRun, len(data.CheckRuns))
	for _, r := range data.CheckRuns {
		if r != nil && strings.TrimSpace(r.GetCheckName()) != "" {
			runByName[r.GetCheckName()] = r
		}
	}

	requiredNames := requiredCheckNames(cs)
	requiredSet := make(map[string]bool, len(requiredNames))
	var (
		ciApprovalBlockedChecks []string
		secretBlockedChecks     []string
		otherNotStartedChecks   []ReadinessCheckItem
		runningChecks           []ReadinessCheckItem
		failedChecks            []ReadinessCheckItem
	)

	for _, name := range requiredNames {
		requiredSet[name] = true
		item := evaluateRequiredCheck(name, handle, runByName[name], data.AutomationRuns, needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval, sensitivePath)
		summary.RequiredChecks = append(summary.RequiredChecks, item)
		switch item.State {
		case "failed":
			failedChecks = append(failedChecks, item)
		case "running":
			runningChecks = append(runningChecks, item)
		case "not_started":
			switch {
			case needsCIApproval && strings.HasPrefix(item.Remediation, "gs auto approve-ci "):
				ciApprovalBlockedChecks = append(ciApprovalBlockedChecks, item.Name)
			case strings.HasPrefix(item.Remediation, "gs auto allow "):
				secretBlockedChecks = append(secretBlockedChecks, item.Name)
			default:
				otherNotStartedChecks = append(otherNotStartedChecks, item)
			}
		}
	}

	for _, r := range data.CheckRuns {
		if r == nil || requiredSet[r.GetCheckName()] {
			continue
		}
		summary.OtherChecks = append(summary.OtherChecks, checkRunToReadinessItem(r.GetCheckName(), false, handle, r, nil))
	}

	// Build approval checklist.
	summary.Approvals = buildApprovalItems(cs, handle)

	// Build ordered, deduplicated blockers.
	if needsCIApproval {
		msg := "external/contributor patchset waiting for maintainer CI approval"
		if ciStatus.GetTouchesSensitiveConfig() || sensitivePath != "" {
			p := clibase.FirstNonEmpty(ciStatus.GetSensitivePath(), sensitivePath)
			msg = fmt.Sprintf("external patchset touches %s; waiting for account admin CI approval", p)
		}
		if len(ciApprovalBlockedChecks) > 0 {
			msg += fmt.Sprintf(" (blocking %s)", strings.Join(ciApprovalBlockedChecks, ", "))
		}
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "ci_approval",
			Summary:     msg,
			Remediation: fmt.Sprintf("gs auto approve-ci %s", handle),
		})
	}

	if len(secretBlockedChecks) > 0 {
		msg := fmt.Sprintf("required check(s) waiting for folder secrets allowance: %s", strings.Join(secretBlockedChecks, ", "))
		if sensitivePath != "" {
			msg = fmt.Sprintf("patchset modifies %s; admin secret allowance needed for %s", sensitivePath, strings.Join(secretBlockedChecks, ", "))
		}
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "secrets_allowance",
			Summary:     msg,
			Remediation: fmt.Sprintf("gs auto allow %s", handle),
		})
	}

	for _, fc := range failedChecks {
		msg := fmt.Sprintf("required check %s failed", fc.Name)
		if fc.RawStatus != "" && fc.RawStatus != "failed" {
			msg = fmt.Sprintf("required check %s %s", fc.Name, fc.RawStatus)
		}
		if id := clibase.FirstNonEmpty(fc.RunID, fc.AutomationRunID); id != "" {
			msg += fmt.Sprintf(" (%s)", id)
		}
		if fc.Reason != "" {
			msg += ": " + fc.Reason
		} else if fc.Summary != "" {
			msg += ": " + fc.Summary
		}
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "check_failed",
			Target:      fc.Name,
			Summary:     msg,
			Remediation: fc.Remediation,
		})
	}

	for _, nc := range otherNotStartedChecks {
		msg := fmt.Sprintf("required check %s not started", nc.Name)
		if nc.Reason != "" {
			msg += " (" + nc.Reason + ")"
		}
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "check_not_started",
			Target:      nc.Name,
			Summary:     msg,
			Remediation: nc.Remediation,
		})
	}

	if len(runningChecks) > 0 {
		var offlineItems []ReadinessCheckItem
		var activeNames []string
		for _, rc := range runningChecks {
			if rc.DaemonOffline {
				offlineItems = append(offlineItems, rc)
				continue
			}
			activeNames = append(activeNames, rc.Name)
		}
		for _, off := range offlineItems {
			summary.Blockers = append(summary.Blockers, ReadinessBlocker{
				Kind:        "check_running",
				Target:      off.Name,
				Summary:     fmt.Sprintf("required check %s queued (%s)", off.Name, off.Reason),
				Remediation: off.Remediation,
			})
		}
		if len(activeNames) > 0 {
			summary.Blockers = append(summary.Blockers, ReadinessBlocker{
				Kind:        "check_running",
				Target:      strings.Join(activeNames, ", "),
				Summary:     fmt.Sprintf("required check(s) still running: %s", strings.Join(activeNames, ", ")),
				Remediation: fmt.Sprintf("gs auto watch %s", handle),
			})
		}
	}

	hasApprovalBlocker := false
	for _, ap := range summary.Approvals {
		if ap.Satisfied {
			continue
		}
		hasApprovalBlocker = true
		msg := fmt.Sprintf("missing approval: %s (%d/%d)", ap.Label, ap.Current, ap.Required)
		if ap.Detail != "" {
			msg += " — " + ap.Detail
		}
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "approval",
			Target:      ap.Kind,
			Summary:     msg,
			Remediation: ap.Remediation,
		})
	}

	if cs.GetChangesRequestedCount() > 0 {
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "review",
			Summary:     fmt.Sprintf("%d reviewer(s) requested changes on current patchset", cs.GetChangesRequestedCount()),
			Remediation: "gs push",
		})
	}

	if ps := CurrentPatchset(cs); ps != nil && len(ps.GetConflicts()) > 0 {
		paths := make([]string, 0, len(ps.GetConflicts()))
		for _, c := range ps.GetConflicts() {
			if c != nil && strings.TrimSpace(c.GetPath()) != "" {
				paths = append(paths, c.GetPath())
			}
		}
		msg := fmt.Sprintf("unresolved merge conflicts in %d file(s)", len(ps.GetConflicts()))
		if len(paths) > 0 {
			msg += ": " + summarizeShortPaths(paths)
		}
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "conflicts",
			Summary:     msg,
			Remediation: "gs sync",
		})
	}

	appendSubmitBlockedReasonBlocker(summary, cs, handle, len(failedChecks)+len(runningChecks)+len(ciApprovalBlockedChecks)+len(secretBlockedChecks)+len(otherNotStartedChecks) > 0, hasApprovalBlocker)

	summary.Ready = len(summary.Blockers) == 0
	return summary
}

func appendSubmitBlockedReasonBlocker(summary *ReadinessSummary, cs *corev1.Changeset, handle string, hasCheckBlocker, hasApprovalBlocker bool) {
	raw := strings.TrimSpace(cs.GetSubmitBlockedReason())
	if raw == "" {
		return
	}
	display := DisplaySubmitBlockedReason(raw)
	switch raw {
	case "NeedsRestack", "NeedsBaseUpdate", "needs base update":
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "base_update",
			Summary:     display,
			Remediation: "gs sync",
		})
		return
	case "BlockedOnStackParent", "BlockedOnBaseChangeset", "base changeset has not landed":
		rem := "gs deps"
		if parent := strings.TrimSpace(cs.GetParentChangesetId()); parent != "" {
			rem = fmt.Sprintf("gs land %s", clibase.FirstNonEmpty(model.ShortChangesetID(parent), parent))
		}
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "stack_parent",
			Summary:     display,
			Remediation: rem,
		})
		return
	}
	lower := strings.ToLower(display)
	if hasCheckBlocker && strings.Contains(lower, "required check ") {
		return
	}
	if hasApprovalBlocker && (strings.Contains(lower, "approval") || strings.Contains(lower, "owner")) {
		return
	}
	remediation := fmt.Sprintf("gs cs explain %s", handle)
	if strings.Contains(lower, "approval") || strings.Contains(lower, "owner") {
		remediation = fmt.Sprintf("gs cs approve %s", handle)
	}
	summary.Blockers = append(summary.Blockers, ReadinessBlocker{
		Kind:        "submit_blocked",
		Summary:     display,
		Remediation: remediation,
	})
}

// CompactChangesetForShow returns a cloned changeset with bulky patchset
// payloads omitted according to flags, while preserving patchsets[].changed_paths.
func CompactChangesetForShow(cs *corev1.Changeset, flags ShowFlags) *corev1.Changeset {
	if cs == nil || (!flags.Brief && !flags.NoEdits) {
		return cs
	}
	cloned, ok := proto.Clone(cs).(*corev1.Changeset)
	if !ok || cloned == nil {
		return cs
	}
	for _, ps := range cloned.Patchsets {
		if ps == nil {
			continue
		}
		if len(ps.ChangedPaths) == 0 && len(ps.FileEdits) > 0 {
			ps.ChangedPaths = ChangedPathsFromEdits(ps.FileEdits)
		}
		if flags.NoEdits || flags.Brief {
			ps.FileEdits = nil
			ps.Coverage = nil
		}
		if flags.Brief {
			ps.PathBases = nil
			ps.ReadSet = nil
			ps.WriteSet = nil
		}
	}
	return cloned
}
