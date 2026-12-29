package stack

import (
	"context"
	"fmt"
	"io"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// CheckOutput describes the latest run of a single check on a patchset.
type CheckOutput struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	RunID  string `json:"run_id"`
	// Daemon is the name of the daemon that ran the check, if one did.
	Daemon string `json:"daemon,omitempty"`
}

// StackOverviewEntry is one changeset entry inside StackOverviewOutput.
type StackOverviewEntry struct {
	ChangesetID     string        `json:"changeset_id"`
	ChangesetHandle string        `json:"changeset_handle,omitempty"`
	Active          bool          `json:"active"`
	Depth           int64         `json:"depth"`
	PatchsetNumber  int64         `json:"patchset_number,omitempty"`
	Status          string        `json:"status"`
	State           string        `json:"state"`
	Title           string        `json:"title,omitempty"`
	WebURL          string        `json:"web_url,omitempty"`
	ChecksSummary   string        `json:"checks_summary,omitempty"`
	ApprovalSummary string        `json:"approval_summary,omitempty"`
	Checks          []CheckOutput `json:"checks,omitempty"`
}

// StackOverviewOutput is the structured JSON output for `gs stack`.
type StackOverviewOutput struct {
	DependencyID      string               `json:"dependency_id"`
	Status            string               `json:"status"`
	ActiveChangesetID string               `json:"active_changeset_id,omitempty"`
	Entries           []StackOverviewEntry `json:"changesets"`
}

// CurrentPatchsetChecks lists the current check verdicts on the patchset.
// A server or caller that cannot list them gets none.
func CurrentPatchsetChecks(ctx context.Context, conn *grpc.ClientConn, changesetID, patchsetID string) []CheckOutput {
	if patchsetID == "" {
		return nil
	}
	res, err := corev1.NewCheckServiceClient(conn).ListChecks(ctx, &corev1.ListChecksRequest{ChangesetId: changesetID, PatchsetId: patchsetID})
	if err != nil {
		return nil
	}
	verdicts := res.GetChecks()
	out := make([]CheckOutput, 0, len(verdicts))
	for _, v := range verdicts {
		if v == nil || strings.EqualFold(v.GetApplicability(), "not_applicable") {
			continue
		}
		runID := ""
		if ev := v.GetActiveEvidence(); ev != nil {
			runID = ev.GetRunId()
		}
		out = append(out, CheckOutput{Name: v.GetCheckKey(), Status: v.GetStatus(), RunID: runID})
	}
	return out
}

// RunOverview implements `gs stack [dependency-tree]`.
func RunOverview(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedStackID string) error {
	cfg, _, state, err := deps.loadLocalState(app)
	if err != nil {
		return err
	}
	if err := RejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	stackID := strings.TrimSpace(requestedStackID)
	if stackID == "" {
		stackID = state.ActiveStackID
	}
	if stackID == "" {
		return clibase.UserError("no_active_stack", "no active dependency stack in workspace", "Run gs create -m <title> first or pass a dependency id.")
	}
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := deps.authContext(ctx, cfg)
	st, err := corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: stackID})
	if err != nil {
		return err
	}
	activeID := st.GetActiveEntryId()
	if state.ActiveStackID == st.GetId() && state.CurrentChangesetID != "" && StackEntryByChangesetSelector(st, state.CurrentChangesetID) != nil {
		activeID = state.CurrentChangesetID
	}

	out := StackOverviewOutput{
		DependencyID:      st.GetId(),
		Status:            st.GetStatus(),
		ActiveChangesetID: activeID,
		Entries:           make([]StackOverviewEntry, 0, len(st.GetEntries())),
	}
	csClient := corev1.NewChangesetServiceClient(conn)
	for _, entry := range st.GetEntries() {
		if entry == nil {
			continue
		}
		cs := entry.GetChangeset()
		if cs == nil || (cs.GetStatus() != "submitted" && cs.GetStatus() != "abandoned" && len(cs.GetPatchsets()) == 0) {
			if full, ferr := csClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: entry.GetChangesetId()}); ferr == nil && full != nil {
				cs = full
			}
		}
		handle := clibase.FirstNonEmpty(model.ShortChangesetID(entry.GetChangesetId()), entry.GetChangesetId())
		status := DisplayDependencyState(entry.GetState())
		var psNum int64
		var psID, title string
		if cs != nil {
			handle = clibase.FirstNonEmpty(displayChangesetID(cs), handle)
			if cs.GetStatus() != "" {
				status = cs.GetStatus()
			}
			psNum = cs.GetCurrentPatchsetNumber()
			psID = cs.GetCurrentPatchsetId()
			title = strings.TrimSpace(cs.GetTitle())
		}
		item := StackOverviewEntry{
			ChangesetID:     entry.GetChangesetId(),
			ChangesetHandle: handle,
			Active:          SameChangesetSelector(activeID, entry.GetChangesetId()),
			Depth:           entry.GetDepth(),
			PatchsetNumber:  psNum,
			Status:          status,
			State:           DisplayDependencyState(entry.GetState()),
			Title:           title,
			WebURL:          clibase.WebResourceURL("/cs/" + handle),
		}
		if status != "submitted" && status != "abandoned" && psID != "" {
			item.Checks = deps.currentPatchsetChecks(callCtx, conn, entry.GetChangesetId(), psID)
			item.ChecksSummary = SummarizeChecksOneLine(item.Checks)
			item.ApprovalSummary = SummarizeApprovalsOneLine(cs)
		}
		out.Entries = append(out.Entries, item)
	}

	return clibase.WriteSchemaOutput[StackOverviewOutput](app.Stdout(), opts, out, func() error {
		PrintOverviewText(app.Stdout(), out)
		return nil
	})
}

// PrintOverviewText writes the human-readable `gs stack` overview for out.
func PrintOverviewText(w io.Writer, out StackOverviewOutput) {
	if len(out.Entries) > 1 {
		header := "stack: " + out.DependencyID
		if out.Status != "" {
			header += " (" + out.Status + ")"
		}
		fmt.Fprintln(w, header)
	}
	if len(out.Entries) == 0 {
		fmt.Fprintln(w, "  none")
		return
	}
	for _, item := range out.Entries {
		marker := "  "
		if item.Active {
			marker = "* "
		}
		indent := strings.Repeat("  ", int(item.Depth))
		line := fmt.Sprintf("%s%s%s", indent, marker, item.ChangesetHandle)
		if item.PatchsetNumber > 0 {
			line += fmt.Sprintf("  v%d", item.PatchsetNumber)
		}
		line += "  " + item.Status
		if item.State == "needs_base_update" && item.Status != "needs_base_update" {
			line += " (needs_base_update)"
		}
		if item.Title != "" {
			line += fmt.Sprintf("  %q", item.Title)
		}
		fmt.Fprintln(w, line)

		var meta []string
		if item.ChecksSummary != "" {
			meta = append(meta, "checks: "+item.ChecksSummary)
		}
		if item.ApprovalSummary != "" {
			meta = append(meta, "approvals: "+item.ApprovalSummary)
		}
		if item.WebURL != "" {
			meta = append(meta, item.WebURL)
		}
		if len(meta) > 0 {
			fmt.Fprintf(w, "%s    %s\n", indent, strings.Join(meta, "  |  "))
		}
	}
}

// SummarizeChecksOneLine condenses patchset checks into a one-line status summary.
func SummarizeChecksOneLine(checks []CheckOutput) string {
	if len(checks) == 0 {
		return ""
	}
	var pass, fail, running, total int
	for _, c := range checks {
		switch strings.ToLower(strings.TrimSpace(c.Status)) {
		case "not_applicable":
			continue
		case "passed", "pass", "succeeded", "success", "overridden":
			total++
			pass++
		case "failed", "fail", "errored", "error", "infra_error", "timed_out", "canceled":
			total++
			fail++
		default:
			total++
			running++
		}
	}
	if total == 0 {
		return ""
	}
	if fail > 0 {
		return fmt.Sprintf("%d/%d passed (%d failed)", pass, total, fail)
	}
	if running > 0 {
		return fmt.Sprintf("%d/%d passed (%d pending)", pass, total, running)
	}
	return fmt.Sprintf("%d/%d passed", pass, total)
}

// SummarizeApprovalsOneLine condenses submit block reason or approval
// requirements into a one-line summary.
func SummarizeApprovalsOneLine(cs *corev1.Changeset) string {
	if cs == nil {
		return ""
	}
	if blocked := strings.TrimSpace(displaySubmitBlockedReason(cs.GetSubmitBlockedReason())); blocked != "" {
		return "blocked: " + blocked
	}
	reqs := currentPatchsetSubmitRequirements(cs)
	if reqs == nil {
		return ""
	}
	if reqs.GetRequiredHumanApprovals() > 0 {
		return fmt.Sprintf("requires %d human", reqs.GetRequiredHumanApprovals())
	}
	if reqs.GetRequiredApprovals() > 0 {
		return fmt.Sprintf("requires %d", reqs.GetRequiredApprovals())
	}
	return ""
}
