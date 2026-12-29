package changeset

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/proto"
)

// ShowFlags controls optional output compaction for `gs cs show`.
type ShowFlags struct {
	Brief   bool
	NoEdits bool
}

// ReadinessData holds best-effort check verdict and workflow run state fetched
// for building a changeset's unified readiness summary.
type ReadinessData struct {
	ChecksResp   *corev1.ListChecksResponse
	Verdicts     []*corev1.CheckVerdict
	WorkflowRuns []*corev1.WorkflowRun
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
	Name               string `json:"name"`
	Required           bool   `json:"required"`
	State              string `json:"state"` // "passed", "failed", "running", "not_started"
	RawStatus          string `json:"raw_status,omitempty"`
	Applicability      string `json:"applicability,omitempty"`
	EvidenceKind       string `json:"evidence_kind,omitempty"`
	EvidenceID         string `json:"evidence_id,omitempty"`
	ProducerWorkflowID string `json:"producer_workflow_id,omitempty"`
	RunID              string `json:"run_id,omitempty"`
	Runner             string `json:"runner,omitempty"`
	DurationMs         int64  `json:"duration_ms,omitempty"`
	Summary            string `json:"summary,omitempty"`
	Reason             string `json:"reason,omitempty"`
	Remediation        string `json:"remediation,omitempty"`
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

// FetchReadinessData fetches current-patchset check verdicts (and, when needed
// to diagnose missing/failing/in-flight checks or enrich runner details,
// workflow runs) on a best-effort basis. RPC errors are ignored so
// status/show/explain always succeed on restricted callers.
func FetchReadinessData(ctx context.Context, s clibase.Session, cs *corev1.Changeset) ReadinessData {
	if cs == nil || s == nil || s.Conn() == nil || isTerminalChangesetStatus(cs.GetStatus()) {
		return ReadinessData{}
	}
	patchsetID := strings.TrimSpace(cs.GetCurrentPatchsetId())
	var out ReadinessData
	if patchsetID != "" {
		if res, err := s.Check().ListChecks(s.Ctx(), &corev1.ListChecksRequest{
			ChangesetId: cs.GetId(),
			PatchsetId:  patchsetID,
		}); err == nil && res != nil {
			out.ChecksResp = res
			out.Verdicts = res.GetChecks()
		}
	}
	required := effectiveRequiredCheckNames(cs, out.Verdicts)
	if needsWorkflowDiagnostics(required, out.Verdicts) {
		if wres, err := s.Workflow().ListRuns(s.Ctx(), &corev1.ListRunsRequest{
			ChangesetId: cs.GetId(),
			PatchsetId:  patchsetID,
			Limit:       50,
		}); err == nil && wres != nil {
			out.WorkflowRuns = currentPatchsetWorkflowRuns(wres.GetRuns(), patchsetID)
		}
	}
	return out
}

func needsWorkflowDiagnostics(required []string, verdicts []*corev1.CheckVerdict) bool {
	if len(required) == 0 && len(verdicts) == 0 {
		return false
	}
	byKey := make(map[string]*corev1.CheckVerdict, len(verdicts))
	for _, v := range verdicts {
		if v == nil {
			continue
		}
		byKey[v.GetCheckKey()] = v
		if ev := v.GetActiveEvidence(); ev != nil && strings.TrimSpace(ev.GetRunId()) != "" {
			st := strings.ToLower(strings.TrimSpace(v.GetStatus()))
			if st == "running" || st == "failed" || st == "pending" {
				return true
			}
		}
	}
	for _, name := range required {
		v, ok := byKey[name]
		if !ok || v == nil {
			return true
		}
		st := strings.ToLower(strings.TrimSpace(v.GetStatus()))
		if st != "passed" && st != "overridden" && st != "not_applicable" {
			return true
		}
	}
	return false
}

func currentPatchsetWorkflowRuns(runs []*corev1.WorkflowRun, patchsetID string) []*corev1.WorkflowRun {
	if len(runs) == 0 {
		return nil
	}
	patchsetID = strings.TrimSpace(patchsetID)
	out := make([]*corev1.WorkflowRun, 0, len(runs))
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

func effectiveRequiredCheckNames(cs *corev1.Changeset, verdicts []*corev1.CheckVerdict) []string {
	base := requiredCheckNames(cs)
	seen := make(map[string]bool, len(base)+len(verdicts))
	out := make([]string, 0, len(base)+len(verdicts))
	for _, name := range base {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, v := range verdicts {
		if v == nil || !v.GetRequired() {
			continue
		}
		name := strings.TrimSpace(v.GetCheckKey())
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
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
			item.Remediation = fmt.Sprintf("gs cs approve-ci %s", handle)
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

	verdictByKey := make(map[string]*corev1.CheckVerdict, len(data.Verdicts))
	for _, v := range data.Verdicts {
		if v != nil && strings.TrimSpace(v.GetCheckKey()) != "" {
			verdictByKey[v.GetCheckKey()] = v
		}
	}

	requiredNames := effectiveRequiredCheckNames(cs, data.Verdicts)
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
		item := evaluateRequiredCheck(name, handle, verdictByKey[name], data.WorkflowRuns, needsCIApproval, needsSecretsApproval, externalSecretless, secretsApproved, hasUnsatisfiedConfigApproval, sensitivePath)
		summary.RequiredChecks = append(summary.RequiredChecks, item)
		switch item.State {
		case "failed":
			failedChecks = append(failedChecks, item)
		case "running":
			runningChecks = append(runningChecks, item)
		case "not_started":
			switch {
			case needsCIApproval && strings.HasPrefix(item.Remediation, "gs cs approve-ci "):
				ciApprovalBlockedChecks = append(ciApprovalBlockedChecks, item.Name)
			case strings.HasPrefix(item.Remediation, "gs cs allow-secrets "):
				secretBlockedChecks = append(secretBlockedChecks, item.Name)
			default:
				otherNotStartedChecks = append(otherNotStartedChecks, item)
			}
		}
	}

	for _, v := range data.Verdicts {
		if v == nil || requiredSet[v.GetCheckKey()] {
			continue
		}
		matchedRun := matchWorkflowRunForCheck(v.GetCheckKey(), v, data.WorkflowRuns)
		summary.OtherChecks = append(summary.OtherChecks, verdictToReadinessItem(v.GetCheckKey(), false, handle, v, matchedRun))
	}

	// Build approval checklist.
	summary.Approvals = buildApprovalItems(cs, handle)

	// Build ordered, deduplicated blockers.
	if data.ChecksResp != nil && strings.EqualFold(strings.TrimSpace(data.ChecksResp.GetEvaluationStatus()), "config_error") {
		msg := clibase.FirstNonEmpty(strings.TrimSpace(data.ChecksResp.GetErrorMessage()), "check configuration error on current patchset")
		summary.Blockers = append(summary.Blockers, ReadinessBlocker{
			Kind:        "config_error",
			Summary:     msg,
			Remediation: "gs validate",
		})
	}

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
			Remediation: fmt.Sprintf("gs cs approve-ci %s", handle),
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
			Remediation: fmt.Sprintf("gs cs allow-secrets %s", handle),
		})
	}

	for _, fc := range failedChecks {
		msg := fmt.Sprintf("required check %s failed", fc.Name)
		if fc.RawStatus != "" && fc.RawStatus != "failed" && fc.RawStatus != "failure" {
			msg = fmt.Sprintf("required check %s %s", fc.Name, fc.RawStatus)
		}
		if fc.RunID != "" {
			msg += fmt.Sprintf(" (%s)", fc.RunID)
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
		var activeNames []string
		for _, rc := range runningChecks {
			if strings.Contains(strings.ToLower(rc.Reason), "offline") {
				summary.Blockers = append(summary.Blockers, ReadinessBlocker{
					Kind:        "check_running",
					Target:      rc.Name,
					Summary:     fmt.Sprintf("required check %s queued (%s)", rc.Name, rc.Reason),
					Remediation: rc.Remediation,
				})
				continue
			}
			activeNames = append(activeNames, rc.Name)
		}
		if len(activeNames) > 0 {
			summary.Blockers = append(summary.Blockers, ReadinessBlocker{
				Kind:        "check_running",
				Target:      strings.Join(activeNames, ", "),
				Summary:     fmt.Sprintf("required check(s) still running: %s", strings.Join(activeNames, ", ")),
				Remediation: fmt.Sprintf("gs workflow watch %s", handle),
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
