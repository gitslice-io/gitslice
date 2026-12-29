package workflow

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// LandRelandOptions configures enqueueing and optional watching for
// `gs workflow rerun ... --reland`.
type LandRelandOptions struct {
	Wait           bool
	NoWatch        bool
	WatchTimeout   time.Duration
	AutoMerge      bool
	SuppressOutput bool
}

// LandRelandResult summarizes the land queue outcome returned by
// Deps.LandChangeset for `gs workflow rerun --reland --json`.
type LandRelandResult struct {
	ID            string `json:"id,omitempty"`
	ChangesetID   string `json:"changeset_id"`
	Changeset     string `json:"changeset"`
	State         string `json:"state"`
	Position      int32  `json:"position,omitempty"`
	CommitID      string `json:"commit_id,omitempty"`
	TargetRef     string `json:"target_ref,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	WebURL        string `json:"web_url,omitempty"`
}

// SkippedRerunOutput describes a failed check or workflow run that could not
// be retried automatically.
type SkippedRerunOutput struct {
	Name  string `json:"name"`
	RunID string `json:"run_id,omitempty"`
	Error string `json:"error"`
}

// RerunFailedResult aggregates workflow runs retried on a changeset.
type RerunFailedResult struct {
	ChangesetID string
	Changeset   string
	Runs        []*corev1.WorkflowRun
	Skipped     []SkippedRerunOutput
}

// RerunOptions configures `gs workflow rerun`.
type RerunOptions struct {
	Changeset      string
	StepKey        string
	IdempotencyKey string
	ConfirmToken   string
	DryRun         bool
	Failed         bool
	Reland         bool
	Wait           bool
	NoWatch        bool
	WatchTimeout   time.Duration
}

// ResolveCheckCommandArgs parses positional and --changeset arguments for rerun/logs subcommands.
func ResolveCheckCommandArgs(flagChangeset string, args []string, usage string) (changeset, target string, err error) {
	flagChangeset = strings.TrimSpace(flagChangeset)
	switch len(args) {
	case 1:
		return flagChangeset, args[0], nil
	case 2:
		if flagChangeset != "" {
			return "", "", clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: "+usage)
		}
		return strings.TrimSpace(args[0]), args[1], nil
	default:
		return "", "", clibase.UserError("invalid_args", fmt.Sprintf("expected 1 to 2 argument(s), got %d", len(args)), "Usage: "+usage)
	}
}

// RerunFailedOnChangeset reruns all failed workflow runs on cs's current patchset,
// deduplicating across verdicts produced by the same workflow run.
func RerunFailedOnChangeset(
	ctx context.Context,
	checkClient corev1.CheckServiceClient,
	wfClient corev1.WorkflowServiceClient,
	cs *corev1.Changeset,
) (RerunFailedResult, error) {
	var out RerunFailedResult
	if cs == nil {
		return out, nil
	}
	out.ChangesetID = cs.GetId()
	out.Changeset = clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())
	patchsetID := cs.GetCurrentPatchsetId()

	retriedRunIDs := map[string]bool{}
	retriedWorkflowIDs := map[string]bool{}

	tryRerun := func(label, runID string) {
		if runID == "" || retriedRunIDs[runID] || wfClient == nil {
			return
		}
		retriedRunIDs[runID] = true
		resp, rerr := wfClient.RerunRun(ctx, &corev1.RerunRunRequest{RunId: runID})
		if rerr != nil {
			out.Skipped = append(out.Skipped, SkippedRerunOutput{
				Name:  label,
				RunID: runID,
				Error: grpcBlockReason(rerr),
			})
			return
		}
		if resp.GetConfirmationRequired() {
			out.Skipped = append(out.Skipped, SkippedRerunOutput{
				Name:  label,
				RunID: runID,
				Error: clibase.FirstNonEmpty(resp.GetConfirmMessage(), "confirmation required"),
			})
			return
		}
		if next := resp.GetRun(); next != nil {
			if wfID := strings.TrimSpace(next.GetWorkflowId()); wfID != "" {
				retriedWorkflowIDs[wfID] = true
			}
			out.Runs = append(out.Runs, next)
		}
	}

	var failedVerdicts []*corev1.CheckVerdict
	if checkClient != nil {
		resp, err := checkClient.ListChecks(ctx, &corev1.ListChecksRequest{
			ChangesetId: cs.GetId(),
			PatchsetId:  patchsetID,
		})
		if err != nil {
			if grpcstatus.Code(err) != codes.Unimplemented {
				return out, err
			}
		} else {
			for _, v := range resp.GetChecks() {
				if v == nil || !isFailedCheckStatus(v.GetStatus()) {
					continue
				}
				failedVerdicts = append(failedVerdicts, v)
				if runID := strings.TrimSpace(v.GetActiveEvidence().GetRunId()); runID != "" {
					tryRerun(clibase.FirstNonEmpty(v.GetProducerWorkflowId(), v.GetCheckKey()), runID)
					if wfID := strings.TrimSpace(v.GetProducerWorkflowId()); wfID != "" {
						retriedWorkflowIDs[wfID] = true
					}
				}
			}
		}
	}

	if wfClient != nil {
		resp, err := wfClient.ListRuns(ctx, &corev1.ListRunsRequest{
			Account:     cs.GetAuthoringSlice().GetAccount(),
			ChangesetId: cs.GetId(),
			PatchsetId:  patchsetID,
			Limit:       100,
		})
		if err != nil {
			if grpcstatus.Code(err) != codes.Unimplemented {
				return out, WrapError(err)
			}
		} else {
			latestByWF := latestPatchsetWorkflowRuns(resp.GetRuns(), patchsetID)
			wfIDs := make([]string, 0, len(latestByWF))
			for id := range latestByWF {
				wfIDs = append(wfIDs, id)
			}
			sort.Strings(wfIDs)
			for _, id := range wfIDs {
				run := latestByWF[id]
				if retriedRunIDs[run.GetId()] || retriedWorkflowIDs[id] {
					continue
				}
				if !isFailedWorkflowRun(run) {
					continue
				}
				tryRerun(id, run.GetId())
			}
		}
	}

	for _, v := range failedVerdicts {
		if strings.TrimSpace(v.GetActiveEvidence().GetRunId()) != "" {
			continue
		}
		if wfID := strings.TrimSpace(v.GetProducerWorkflowId()); wfID != "" && retriedWorkflowIDs[wfID] {
			continue
		}
		out.Skipped = append(out.Skipped, SkippedRerunOutput{
			Name:  v.GetCheckKey(),
			Error: "check has no workflow run to rerun",
		})
	}

	return out, nil
}

func latestPatchsetWorkflowRuns(runs []*corev1.WorkflowRun, patchsetID string) map[string]*corev1.WorkflowRun {
	latestByWF := map[string]*corev1.WorkflowRun{}
	for _, run := range runs {
		if run == nil || strings.TrimSpace(run.GetWorkflowId()) == "" {
			continue
		}
		if run.GetPatchsetId() != "" && patchsetID != "" && run.GetPatchsetId() != patchsetID {
			continue
		}
		if strings.TrimSpace(run.GetSupersededByRunId()) != "" {
			continue
		}
		wfID := strings.TrimSpace(run.GetWorkflowId())
		prev := latestByWF[wfID]
		if prev == nil || run.GetAttempt() > prev.GetAttempt() || (run.GetAttempt() == prev.GetAttempt() && run.GetCreatedAt() > prev.GetCreatedAt()) {
			latestByWF[wfID] = run
		}
	}
	return latestByWF
}

func runRerunCommand(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, args []string, rerunOpts RerunOptions) error {
	if rerunOpts.Failed {
		cs := strings.TrimSpace(rerunOpts.Changeset)
		if len(args) > 1 {
			return clibase.UserError("invalid_args", "cannot pass a specific run-id together with --failed", "Usage: gs workflow rerun [changeset] --failed [--reland [--wait | --no-watch] [--watch-timeout 15m]]")
		}
		if len(args) == 1 {
			if cs != "" {
				return clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs workflow rerun [changeset] --failed [--reland [--wait | --no-watch] [--watch-timeout 15m]]")
			}
			cs = strings.TrimSpace(args[0])
		}
		return runRerunFailedWithOptions(app, deps, ctx, opts, cs, rerunOpts)
	}

	csArg, target, err := ResolveCheckCommandArgs(rerunOpts.Changeset, args, "gs workflow rerun [changeset] <run-id|workflow> [--step <key>] [--reland]")
	if err != nil {
		return err
	}
	return runRerunSingleWithOptions(app, deps, ctx, opts, csArg, strings.TrimSpace(target), rerunOpts)
}

func runRerunFailedWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changesetHandle string, rerunOpts RerunOptions) error {
	var res RerunFailedResult
	if err := deps.withChangesetSession(app, ctx, changesetHandle, func(s clibase.Session, changesetID string) error {
		cs, err := s.GetChangeset(changesetID)
		if err != nil {
			return WrapError(err)
		}
		res, err = RerunFailedOnChangeset(s.Ctx(), s.Check(), s.Workflow(), cs)
		return err
	}); err != nil {
		return err
	}

	if len(res.Runs) == 0 && len(res.Skipped) > 0 {
		if !opts.Quiet && !opts.JSONOutput() {
			for _, sk := range res.Skipped {
				if sk.RunID != "" {
					fmt.Fprintf(app.Stderr(), "could not rerun %s (%s): %s\n", sk.Name, sk.RunID, sk.Error)
				} else {
					fmt.Fprintf(app.Stderr(), "could not rerun %s: %s\n", sk.Name, sk.Error)
				}
			}
		}
		return clibase.UserError(
			"rerun_failed",
			fmt.Sprintf("could not rerun any of the %d failed check(s) on %s", len(res.Skipped), res.Changeset),
			"External checks require a new patchset or retrying from their provider.",
		)
	}

	if !rerunOpts.Reland {
		return writeRerunFailedOutput(app, opts, res, nil)
	}

	if !opts.JSONOutput() && !opts.Quiet {
		if len(res.Runs) == 0 {
			fmt.Fprintf(app.Stdout(), "no failed workflow runs on %s's current patchset; proceeding to land\n", res.Changeset)
		} else {
			writeRerunFailedText(app, opts, res)
		}
	}

	landRes, landErr := relandChangeset(app, deps, ctx, opts, res.ChangesetID, rerunOpts)
	if opts.JSONOutput() {
		if landErr != nil && landRes.State == "" {
			return landErr
		}
		if err := writeRerunFailedOutput(app, opts, res, &landRes); err != nil {
			return err
		}
		return landErr
	}
	return landErr
}

func runRerunSingleWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, csArg, target string, rerunOpts RerunOptions) error {
	var (
		rerunResp  *corev1.RerunRunResponse
		resolvedCS string
	)

	doRerun := func(s clibase.Session, runID string) error {
		resp, err := s.Workflow().RerunRun(s.Ctx(), &corev1.RerunRunRequest{
			RunId:          runID,
			StepKey:        strings.TrimSpace(rerunOpts.StepKey),
			IdempotencyKey: strings.TrimSpace(rerunOpts.IdempotencyKey),
			ConfirmToken:   strings.TrimSpace(rerunOpts.ConfirmToken),
			DryRun:         rerunOpts.DryRun,
		})
		if err != nil {
			return WrapError(err)
		}
		rerunResp = resp
		if resp.GetRun() != nil {
			resolvedCS = clibase.FirstNonEmpty(resp.GetRun().GetChangesetId(), resolvedCS, csArg)
		}
		return nil
	}

	if isRunTargetID(target) {
		if err := app.WithSession(ctx, func(s clibase.Session) error {
			return doRerun(s, target)
		}); err != nil {
			return err
		}
	} else {
		if err := deps.withChangesetSession(app, ctx, csArg, func(s clibase.Session, changesetID string) error {
			cs, err := s.GetChangeset(changesetID)
			if err != nil {
				return WrapError(err)
			}
			resolvedCS = cs.GetId()
			patchsetID := cs.GetCurrentPatchsetId()

			// 1. Check verdicts matching target (allows rerunning by check key).
			if checkResp, cerr := s.Check().ListChecks(s.Ctx(), &corev1.ListChecksRequest{
				ChangesetId: cs.GetId(),
				PatchsetId:  patchsetID,
			}); cerr == nil && checkResp != nil {
				matches := matchNameExactOrPathSuffix(checkResp.GetChecks(), target, func(v *corev1.CheckVerdict) string {
					return v.GetCheckKey()
				})
				if len(matches) == 1 {
					if runID := strings.TrimSpace(matches[0].GetActiveEvidence().GetRunId()); runID != "" {
						return doRerun(s, runID)
					}
					if prodWF := strings.TrimSpace(matches[0].GetProducerWorkflowId()); prodWF != "" {
						target = prodWF
					}
				} else if len(matches) > 1 {
					names := make([]string, 0, len(matches))
					for _, m := range matches {
						names = append(names, m.GetCheckKey())
					}
					sort.Strings(names)
					return clibase.UserError("ambiguous_check", "more than one check matches "+target+": "+strings.Join(names, ", "), "Use the full check key or run ID from gs workflow runs.")
				}
			}

			// 2. Workflow runs on the changeset's current patchset.
			wfResp, err := s.Workflow().ListRuns(s.Ctx(), &corev1.ListRunsRequest{
				Account:     cs.GetAuthoringSlice().GetAccount(),
				ChangesetId: cs.GetId(),
				PatchsetId:  patchsetID,
				Limit:       100,
			})
			if err != nil {
				return WrapError(err)
			}
			latestByWF := latestPatchsetWorkflowRuns(wfResp.GetRuns(), patchsetID)
			wfRuns := make([]*corev1.WorkflowRun, 0, len(latestByWF))
			for _, r := range latestByWF {
				wfRuns = append(wfRuns, r)
			}
			wfMatches := matchNameExactOrPathSuffix(wfRuns, target, func(r *corev1.WorkflowRun) string {
				return r.GetWorkflowId()
			})
			switch len(wfMatches) {
			case 1:
				return doRerun(s, wfMatches[0].GetId())
			case 0:
				names := make([]string, 0, len(wfRuns))
				for _, r := range wfRuns {
					names = append(names, r.GetWorkflowId())
				}
				sort.Strings(names)
				return clibase.UserError(
					"run_not_found",
					fmt.Sprintf("no workflow run matching %q on changeset %s", target, clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())),
					"Workflows on this patchset: "+clibase.FirstNonEmpty(strings.Join(names, ", "), "none")+". Run gs workflow runs --changeset "+clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())+".",
				)
			default:
				names := make([]string, 0, len(wfMatches))
				for _, m := range wfMatches {
					names = append(names, m.GetWorkflowId())
				}
				sort.Strings(names)
				return clibase.UserError("ambiguous_workflow", "more than one workflow matches "+target+": "+strings.Join(names, ", "), "Use the full workflow ID or run ID from gs workflow runs.")
			}
		}); err != nil {
			return err
		}
	}

	if rerunResp == nil {
		return nil
	}
	if rerunResp.GetConfirmationRequired() || rerunOpts.DryRun {
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"confirmation_required": rerunResp.GetConfirmationRequired(),
				"confirm_token":         rerunResp.GetConfirmToken(),
				"confirm_message":       rerunResp.GetConfirmMessage(),
				"dry_run":               rerunOpts.DryRun,
			})
		}
		if rerunResp.GetConfirmationRequired() && !rerunOpts.DryRun {
			return clibase.UserError("confirmation_required", clibase.FirstNonEmpty(rerunResp.GetConfirmMessage(), "confirmation required to rerun"), "Re-run with --confirm-token "+rerunResp.GetConfirmToken())
		}
		if !opts.Quiet {
			fmt.Fprintf(app.Stdout(), "dry-run ok: rerun validated\n")
		}
		return nil
	}

	out := workflowRunToOutput(rerunResp.GetRun())
	if !rerunOpts.Reland {
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if !opts.Quiet {
			fmt.Fprintf(app.Stdout(), "rerunning %s as %s (attempt %d, %s)\n", out.Workflow, out.ID, out.Attempt, out.Status)
			if out.WebURL != "" {
				fmt.Fprintf(app.Stdout(), "view: %s\n", out.WebURL)
			}
		}
		return nil
	}

	if strings.TrimSpace(resolvedCS) == "" {
		return clibase.UserError("missing_changeset", "cannot use --reland because this run is not associated with a changeset", "Pass --changeset <id> or run gs land directly.")
	}
	if !opts.JSONOutput() && !opts.Quiet {
		fmt.Fprintf(app.Stdout(), "rerunning %s as %s (attempt %d, %s)\n", out.Workflow, out.ID, out.Attempt, out.Status)
	}
	landRes, landErr := relandChangeset(app, deps, ctx, opts, resolvedCS, rerunOpts)
	if opts.JSONOutput() {
		if landErr != nil && landRes.State == "" {
			return landErr
		}
		if err := app.WriteJSONOutput(opts, map[string]any{
			"run":  out,
			"land": landRes,
		}); err != nil {
			return err
		}
		return landErr
	}
	return landErr
}

func relandChangeset(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changesetID string, rerunOpts RerunOptions) (LandRelandResult, error) {
	if deps.LandChangeset == nil {
		return LandRelandResult{}, clibase.UserError("internal_error", "--reland handler is not configured", "Run gs land "+clibase.FirstNonEmpty(model.ShortChangesetID(changesetID), changesetID)+" directly.")
	}
	return deps.LandChangeset(ctx, opts, changesetID, LandRelandOptions{
		Wait:           rerunOpts.Wait,
		NoWatch:        rerunOpts.NoWatch,
		WatchTimeout:   rerunOpts.WatchTimeout,
		AutoMerge:      true,
		SuppressOutput: opts.JSONOutput(),
	})
}

func writeRerunFailedText(app clibase.App, opts clibase.Options, res RerunFailedResult) {
	if opts.Quiet {
		return
	}
	if len(res.Runs) == 0 && len(res.Skipped) == 0 {
		fmt.Fprintf(app.Stdout(), "no failed workflow runs on %s's current patchset\n", res.Changeset)
		return
	}
	for _, r := range res.Runs {
		fmt.Fprintf(app.Stdout(), "rerunning %s as %s (attempt %d, %s)\n", r.GetWorkflowId(), r.GetId(), r.GetAttempt(), workflowRunDisplayStatus(r))
	}
	for _, sk := range res.Skipped {
		if sk.RunID != "" {
			fmt.Fprintf(app.Stderr(), "could not rerun %s (%s): %s\n", sk.Name, sk.RunID, sk.Error)
		} else {
			fmt.Fprintf(app.Stderr(), "could not rerun %s: %s\n", sk.Name, sk.Error)
		}
	}
}

func writeRerunFailedOutput(app clibase.App, opts clibase.Options, res RerunFailedResult, land *LandRelandResult) error {
	if opts.JSONOutput() {
		runs := make([]WorkflowRunOutput, 0, len(res.Runs))
		for _, r := range res.Runs {
			runs = append(runs, workflowRunToOutput(r))
		}
		payload := map[string]any{
			"changeset_id": res.ChangesetID,
			"changeset":    res.Changeset,
			"runs":         runs,
		}
		if len(res.Skipped) > 0 {
			payload["skipped"] = res.Skipped
		}
		if land != nil {
			payload["land"] = land
		}
		return app.WriteJSONOutput(opts, payload)
	}
	writeRerunFailedText(app, opts, res)
	return nil
}
