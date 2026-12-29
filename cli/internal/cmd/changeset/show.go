package changeset

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// ChangesetOutput is the structured JSON output for changeset create, modify,
// update, abandon, capture, and status commands.
type ChangesetOutput struct {
	ChangesetID          string                     `json:"changeset_id"`
	PatchsetID           string                     `json:"patchset_id,omitempty"`
	PatchsetNumber       int64                      `json:"patchset_number,omitempty"`
	Status               string                     `json:"status,omitempty"`
	Author               string                     `json:"author,omitempty"`
	OriginalAuthor       string                     `json:"original_author,omitempty"`
	Collaborators        []string                   `json:"collaborators,omitempty"`
	Attribution          *corev1.ActorAttribution   `json:"attribution,omitempty"`
	SubmittedAttribution *corev1.ActorAttribution   `json:"submitted_attribution,omitempty"`
	SubmitBlockedReason  string                     `json:"submit_blocked_reason,omitempty"`
	SubmitRequirements   *corev1.SubmitRequirements `json:"submit_requirements,omitempty"`
	StackID              string                     `json:"dependency_id,omitempty"`
	Title                string                     `json:"title,omitempty"`
	Description          string                     `json:"description,omitempty"`
	WebURL               string                     `json:"web_url,omitempty"`
	// Submit is what gs create --submit did with the changeset.
	Submit *SubmitDependenciesOutput `json:"submit,omitempty"`
	// Checks are the current patchset's check runs (gs cs status), the
	// latest attempt of each.
	Checks           []CheckOutput                    `json:"checks,omitempty"`
	ApprovalStatus   *corev1.ApprovalStatus           `json:"approval_status,omitempty"`
	CIApprovalStatus *corev1.PatchsetCIApprovalStatus `json:"ci_approval_status,omitempty"`
	Readiness        *ReadinessSummary                `json:"readiness,omitempty"`
	OverlapWarnings  []OverlapWarningOutput           `json:"overlap_warnings,omitempty"`
	Conversation     *AttachConversationOutput        `json:"conversation,omitempty"`
	SecretsAllowed   bool                             `json:"secrets_allowed,omitempty"`
}

type changesetShowJSON struct {
	*corev1.Changeset
	Readiness *ReadinessSummary `json:"readiness,omitempty"`
}

// CheckOutput summarizes a single check verdict on a patchset.
type CheckOutput struct {
	Name               string `json:"name"`
	Status             string `json:"status"`
	Required           bool   `json:"required,omitempty"`
	Applicability      string `json:"applicability,omitempty"`
	EvidenceKind       string `json:"evidence_kind,omitempty"`
	EvidenceID         string `json:"evidence_id,omitempty"`
	ProducerWorkflowID string `json:"producer_workflow_id,omitempty"`
	RunID              string `json:"run_id,omitempty"`
	Runner             string `json:"runner,omitempty"`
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
	return checkOutputsFromVerdicts(res.GetChecks(), nil)
}

func checkOutputsFromVerdicts(verdicts []*corev1.CheckVerdict, runs []*corev1.WorkflowRun) []CheckOutput {
	if len(verdicts) == 0 {
		return nil
	}
	runByID := make(map[string]*corev1.WorkflowRun, len(runs))
	for _, r := range runs {
		if r != nil && r.GetId() != "" {
			runByID[r.GetId()] = r
		}
	}
	out := make([]CheckOutput, 0, len(verdicts))
	for _, v := range verdicts {
		if v == nil {
			continue
		}
		item := CheckOutput{
			Name:               v.GetCheckKey(),
			Status:             v.GetStatus(),
			Required:           v.GetRequired(),
			Applicability:      v.GetApplicability(),
			ProducerWorkflowID: v.GetProducerWorkflowId(),
		}
		if ev := v.GetActiveEvidence(); ev != nil {
			item.EvidenceKind = ev.GetEvidenceKind()
			item.EvidenceID = ev.GetId()
			item.RunID = ev.GetRunId()
			if r := runByID[ev.GetRunId()]; r != nil {
				item.Runner = r.GetAssignedRunnerName()
			}
		}
		out = append(out, item)
	}
	return out
}

// RunChangesetStatus shows the status (and optionally watches for submission) of requestedID.
func RunChangesetStatus(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, watch bool, watchTimeout time.Duration) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		if watch && (cs.Status != "submitted" || cs.CommitId == "") {
			cs, _, err = WaitForChangesetSubmitted(app, deps, ctx, s.Conn(), s.Config(), target.ChangesetID, DisplayChangesetID(cs), cs, watchTimeout, !opts.Quiet && !opts.JSONOutput(), false)
			if err != nil {
				return err
			}
		}
		output := ChangesetOutput{
			ChangesetID:          cs.Id,
			PatchsetID:           cs.CurrentPatchsetId,
			PatchsetNumber:       cs.CurrentPatchsetNumber,
			Status:               cs.Status,
			Author:               cs.Author,
			OriginalAuthor:       cs.OriginalAuthor,
			Collaborators:        cs.Collaborators,
			Attribution:          EffectiveChangesetAttribution(cs),
			SubmittedAttribution: cs.SubmittedAttribution,
			SubmitBlockedReason:  DisplaySubmitBlockedReason(cs.SubmitBlockedReason),
			SubmitRequirements:   CurrentPatchsetSubmitRequirements(cs),
			ApprovalStatus:       cs.GetApprovalStatus(),
			CIApprovalStatus:     cs.GetCiApprovalStatus(),
			Title:                cs.Title,
			Description:          cs.Description,
		}
		if !isTerminalChangesetStatus(cs.Status) {
			readinessData := FetchReadinessData(s.Ctx(), s, cs)
			output.Checks = checkOutputsFromVerdicts(readinessData.Verdicts, readinessData.WorkflowRuns)
			output.Readiness = BuildReadinessSummary(cs, readinessData)
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, output)
		}
		if opts.Quiet {
			if cs.Status == "submitted" {
				return nil
			}
			return clibase.UserError("changeset_not_submitted", "changeset is not submitted", "Run gs cs status without --quiet for details.")
		}
		fmt.Fprintf(app.Stdout(), "changeset: %s\nstatus: %s\n", clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id), cs.Status)
		if cs.Title != "" {
			fmt.Fprintf(app.Stdout(), "title: %s\n", cs.Title)
		}
		if cs.SubmitBlockedReason != "" {
			fmt.Fprintf(app.Stdout(), "submit_blocked_reason: %s\n", DisplaySubmitBlockedReason(cs.SubmitBlockedReason))
		}
		if cs.CurrentPatchsetNumber > 0 {
			fmt.Fprintf(app.Stdout(), "revision: v%d\n", cs.CurrentPatchsetNumber)
		}
		PrintSubmitRequirements(app.Stdout(), CurrentPatchsetSubmitRequirements(cs))
		if output.Readiness != nil {
			PrintReadinessSummary(app.Stdout(), output.Readiness)
		} else if len(output.Checks) > 0 {
			fmt.Fprintln(app.Stdout(), "checks:")
			for _, check := range output.Checks {
				if check.Runner != "" {
					fmt.Fprintf(app.Stdout(), "  %s: %s (on %s)\n", check.Name, check.Status, check.Runner)
					continue
				}
				fmt.Fprintf(app.Stdout(), "  %s: %s\n", check.Name, check.Status)
			}
		}
		return nil
	})
}

// RunShowChangeset handles `gs show <changeset>` with optional --name-only/--stat/--patch flags.
func RunShowChangeset(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, showOpts ShowOptions) error {
	if showOpts.NameOnly || showOpts.Stat || showOpts.Patch || showOpts.DiffContext.Set {
		return RunChangesetDiff(app, deps, ctx, opts, requestedID, "", "", "", nil, showOpts.NameOnly, showOpts.Stat, showOpts.DiffContext)
	}
	return RunChangesetShow(app, deps, ctx, opts, requestedID)
}

// RunChangesetShow shows changeset details for requestedID.
func RunChangesetShow(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string) error {
	return RunChangesetShowWithFlags(app, deps, ctx, opts, requestedID, ShowFlags{})
}

// RunChangesetShowWithFlags shows changeset details for requestedID with optional
// output compaction flags (--brief / --no-edits).
func RunChangesetShowWithFlags(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string, flags ShowFlags) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		cs.SubmitBlockedReason = DisplaySubmitBlockedReason(cs.SubmitBlockedReason)
		var readiness *ReadinessSummary
		if !isTerminalChangesetStatus(cs.Status) {
			readinessData := FetchReadinessData(s.Ctx(), s, cs)
			readiness = BuildReadinessSummary(cs, readinessData)
		}
		displayCS := CompactChangesetForShow(cs, flags)
		if opts.JSONOutput() {
			if readiness != nil {
				return app.WriteJSONOutput(opts, changesetShowJSON{
					Changeset: displayCS,
					Readiness: readiness,
				})
			}
			return app.WriteJSONOutput(opts, displayCS)
		}
		if opts.Quiet {
			return nil
		}
		PrintChangesetDetailsWithOptions(app.Stdout(), displayCS, false, flags, readiness)
		return nil
	})
}

// RunChangesetExplain shows changeset details plus validation inputs.
func RunChangesetExplain(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		cs.SubmitBlockedReason = DisplaySubmitBlockedReason(cs.SubmitBlockedReason)
		var readiness *ReadinessSummary
		if !isTerminalChangesetStatus(cs.Status) {
			readinessData := FetchReadinessData(s.Ctx(), s, cs)
			readiness = BuildReadinessSummary(cs, readinessData)
		}
		if opts.JSONOutput() {
			if readiness != nil {
				return app.WriteJSONOutput(opts, changesetShowJSON{
					Changeset: cs,
					Readiness: readiness,
				})
			}
			return app.WriteJSONOutput(opts, cs)
		}
		if opts.Quiet {
			return nil
		}
		PrintChangesetDetailsWithOptions(app.Stdout(), cs, true, ShowFlags{}, readiness)
		return nil
	})
}

// RunChangesetVersions lists patchsets for requestedID.
func RunChangesetVersions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"changeset_id": cs.Id,
				"patchsets":    cs.Patchsets,
			})
		}
		if opts.Quiet {
			return nil
		}
		color := app.ColorEnabled(opts)
		fmt.Fprintf(app.Stdout(), "%s %s\n", clibase.Colorize(color, clibase.AnsiDim, "changeset:"), clibase.Colorize(color, clibase.AnsiGreen, clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id)))
		PrintPatchsetsColor(app.Stdout(), cs, color)
		return nil
	})
}

// RunChangesetDiff renders a server-side changeset diff with optional path filtering and formatting.
func RunChangesetDiff(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, patchset, from, to string, pathArgs []string, nameOnly, stat bool, diffCtx clibase.DiffContext) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		res, err := s.Changeset().DiffChangeset(s.Ctx(), &corev1.DiffChangesetRequest{
			ChangesetId:  target.ChangesetID,
			Patchset:     strings.TrimSpace(patchset),
			FromPatchset: strings.TrimSpace(from),
			ToPatchset:   strings.TrimSpace(to),
		})
		if err != nil {
			return err
		}
		if len(pathArgs) > 0 && deps.FilterDiffPaths != nil {
			filteredPaths := deps.FilterDiffPaths(target.Workspace, target.HasWorkspace, res.ChangedPaths, pathArgs)
			keep := make(map[string]bool, len(filteredPaths))
			for _, p := range filteredPaths {
				keep[p] = true
			}
			res.ChangedPaths = filteredPaths
			if deps.FilterUnifiedDiffByPaths != nil {
				res.Diff = deps.FilterUnifiedDiffByPaths(res.Diff, keep)
			}
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, res)
		}
		if opts.Quiet {
			return nil
		}
		color := app.ColorEnabled(opts)
		if nameOnly {
			if deps.PrintPathListColor != nil {
				deps.PrintPathListColor(app.Stdout(), res.ChangedPaths, color)
			} else {
				for _, p := range res.ChangedPaths {
					fmt.Fprintln(app.Stdout(), clibase.Colorize(color, clibase.AnsiBlue, p))
				}
			}
			return nil
		}
		if stat {
			if deps.PrintUnifiedDiffStatColor != nil {
				deps.PrintUnifiedDiffStatColor(app.Stdout(), res.ChangedPaths, res.Diff, color)
			} else {
				fmt.Fprintf(app.Stdout(), "%d changed path(s)\n", len(res.ChangedPaths))
				printIndentedPathsColor(app.Stdout(), res.ChangedPaths, "  ", color)
			}
			return nil
		}
		diffText := res.Diff
		if deps.CompactUnifiedDiff != nil {
			diffText = deps.CompactUnifiedDiff(diffText, diffCtx.Lines())
		}
		_, err = io.WriteString(app.Stdout(), clibase.ColorUnifiedDiff(diffText, color))
		return err
	})
}

// RunChangesetList lists changesets for a slice.
func RunChangesetList(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, sliceRef, statusFilter string, limit int) error {
	normalizedStatus := strings.TrimSpace(statusFilter)
	if strings.EqualFold(normalizedStatus, "all") {
		normalizedStatus = ""
	}
	return deps.withSliceSessionOpts(app, ctx, sliceRef, SliceResolveOptions{
		FallbackToWorkspace: true,
		MissingCode:         "missing_slice",
		MissingMessage:      "changeset list needs a slice outside a workspace",
		MissingHint:         "Run gs cs list --slice <slice|account/slice>.",
	}, func(s clibase.Session, ref *corev1.SliceRef) error {
		res, err := s.Changeset().ListChangesets(s.Ctx(), &corev1.ListChangesetsRequest{
			AuthoringSlice: ref,
			Status:         normalizedStatus,
			Limit:          int32(limit),
			// The text list shows each changeset's own fields; --json keeps the
			// full answer, patchsets included, for scripts that read them.
			Summary: !opts.JSONOutput(),
		})
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, res)
		}
		if opts.Quiet {
			return nil
		}
		label := ref.Account + "/" + ref.Slice
		if normalizedStatus != "" {
			fmt.Fprintf(app.Stdout(), "changesets for %s status=%s:\n", label, normalizedStatus)
		} else {
			fmt.Fprintf(app.Stdout(), "changesets for %s:\n", label)
		}
		if len(res.Changesets) == 0 {
			fmt.Fprintln(app.Stdout(), "  none")
			return nil
		}
		for _, cs := range res.Changesets {
			PrintChangesetOneLine(app.Stdout(), cs)
		}
		return nil
	})
}

// GetChangeset dials the server and fetches changesetID.
func GetChangeset(app clibase.App, deps Deps, ctx context.Context, cfg workspace.UserConfig, changesetID string) (*corev1.Changeset, error) {
	conn, err := app.DialServer(ctx, cfg.ServerAddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return corev1.NewChangesetServiceClient(conn).GetChangeset(deps.authContext(ctx, cfg), &corev1.GetChangesetRequest{ChangesetId: changesetID})
}
