package cli

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/internal/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type stackOverviewEntry struct {
	ChangesetID     string                 `json:"changeset_id"`
	ChangesetHandle string                 `json:"changeset_handle,omitempty"`
	Active          bool                   `json:"active"`
	Depth           int64                  `json:"depth"`
	PatchsetNumber  int64                  `json:"patchset_number,omitempty"`
	Status          string                 `json:"status"`
	State           string                 `json:"state"`
	Title           string                 `json:"title,omitempty"`
	WebURL          string                 `json:"web_url,omitempty"`
	ChecksSummary   string                 `json:"checks_summary,omitempty"`
	ApprovalSummary string                 `json:"approval_summary,omitempty"`
	Checks          []changesetCheckOutput `json:"checks,omitempty"`
}

type stackOverviewOutput struct {
	DependencyID      string               `json:"dependency_id"`
	Status            string               `json:"status"`
	ActiveChangesetID string               `json:"active_changeset_id,omitempty"`
	Entries           []stackOverviewEntry `json:"changesets"`
}

func (r Runner) runStackOverview(ctx context.Context, opts commandOptions, requestedStackID string) error {
	cfg, _, state, err := r.loadLocalState()
	if err != nil {
		return err
	}
	if err := rejectPreStackWorkspaceState(state); err != nil {
		return err
	}
	stackID := strings.TrimSpace(requestedStackID)
	if stackID == "" {
		stackID = state.ActiveStackID
	}
	if stackID == "" {
		return userError("no_active_stack", "no active dependency stack in workspace", "Run gs create -m <title> first or pass a dependency id.")
	}
	conn, err := r.dialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	callCtx := authContext(ctx, cfg)
	stack, err := corev1.NewChangesetStackServiceClient(conn).GetStack(callCtx, &corev1.GetStackRequest{StackId: stackID})
	if err != nil {
		return err
	}
	activeID := stack.GetActiveEntryId()
	if state.ActiveStackID == stack.GetId() && state.CurrentChangesetID != "" && stackEntryByChangesetSelector(stack, state.CurrentChangesetID) != nil {
		activeID = state.CurrentChangesetID
	}

	out := stackOverviewOutput{
		DependencyID:      stack.GetId(),
		Status:            stack.GetStatus(),
		ActiveChangesetID: activeID,
		Entries:           make([]stackOverviewEntry, 0, len(stack.GetEntries())),
	}
	csClient := corev1.NewChangesetServiceClient(conn)
	for _, entry := range stack.GetEntries() {
		if entry == nil {
			continue
		}
		cs := entry.GetChangeset()
		if cs == nil || (cs.GetStatus() != "submitted" && cs.GetStatus() != "abandoned" && len(cs.GetPatchsets()) == 0) {
			if full, ferr := csClient.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: entry.GetChangesetId()}); ferr == nil && full != nil {
				cs = full
			}
		}
		handle := firstNonEmpty(model.ShortChangesetID(entry.GetChangesetId()), entry.GetChangesetId())
		status := displayDependencyState(entry.GetState())
		var psNum int64
		var psID, title string
		if cs != nil {
			handle = firstNonEmpty(displayChangesetID(cs), handle)
			if cs.GetStatus() != "" {
				status = cs.GetStatus()
			}
			psNum = cs.GetCurrentPatchsetNumber()
			psID = cs.GetCurrentPatchsetId()
			title = strings.TrimSpace(cs.GetTitle())
		}
		item := stackOverviewEntry{
			ChangesetID:     entry.GetChangesetId(),
			ChangesetHandle: handle,
			Active:          sameChangesetSelector(activeID, entry.GetChangesetId()),
			Depth:           entry.GetDepth(),
			PatchsetNumber:  psNum,
			Status:          status,
			State:           displayDependencyState(entry.GetState()),
			Title:           title,
			WebURL:          webResourceURL("/cs/" + handle),
		}
		if status != "submitted" && status != "abandoned" && psID != "" {
			item.Checks = currentPatchsetChecks(callCtx, conn, entry.GetChangesetId(), psID)
			item.ChecksSummary = summarizeChecksOneLine(item.Checks)
			item.ApprovalSummary = summarizeApprovalsOneLine(cs)
		}
		out.Entries = append(out.Entries, item)
	}

	return writeSchemaOutput[stackOverviewOutput](r, opts, out, func() error {
		header := "stack: " + out.DependencyID
		if out.Status != "" {
			header += " (" + out.Status + ")"
		}
		fmt.Fprintln(r.Stdout, header)
		if len(out.Entries) == 0 {
			fmt.Fprintln(r.Stdout, "  none")
			return nil
		}
		for _, item := range out.Entries {
			marker := "  "
			if item.Active {
				marker = "* "
			}
			indent := strings.Repeat("  ", int(item.Depth))
			line := fmt.Sprintf("%s%s%s", indent, marker, item.ChangesetHandle)
			if item.PatchsetNumber > 0 {
				line += fmt.Sprintf("  ps%d", item.PatchsetNumber)
			}
			line += "  " + item.Status
			if item.State == "needs_base_update" && item.Status != "needs_base_update" {
				line += " (needs_base_update)"
			}
			if item.Title != "" {
				line += fmt.Sprintf("  %q", item.Title)
			}
			fmt.Fprintln(r.Stdout, line)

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
				fmt.Fprintf(r.Stdout, "%s    %s\n", indent, strings.Join(meta, "  |  "))
			}
		}
		return nil
	})
}

func summarizeChecksOneLine(checks []changesetCheckOutput) string {
	if len(checks) == 0 {
		return ""
	}
	var pass, fail, running int
	for _, c := range checks {
		switch strings.ToLower(strings.TrimSpace(c.Status)) {
		case "passed", "pass", "succeeded", "success":
			pass++
		case "failed", "fail", "errored", "error", "timed_out":
			fail++
		default:
			running++
		}
	}
	if fail > 0 {
		return fmt.Sprintf("%d/%d passed (%d failed)", pass, len(checks), fail)
	}
	if running > 0 {
		return fmt.Sprintf("%d/%d passed (%d pending)", pass, len(checks), running)
	}
	return fmt.Sprintf("%d/%d passed", pass, len(checks))
}

func summarizeApprovalsOneLine(cs *corev1.Changeset) string {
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

// Unused import guard for grpc when needed in future extensions.
var _ *grpc.ClientConn
