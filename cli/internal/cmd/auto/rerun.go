package auto

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/mcpserver"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// LandRelandOptions configures enqueueing and optional watching for
// `gs auto rerun ... --reland`.
type LandRelandOptions struct {
	Wait           bool
	NoWatch        bool
	WatchTimeout   time.Duration
	AutoMerge      bool
	SuppressOutput bool
}

// LandRelandResult summarizes the land queue outcome returned by
// Deps.LandChangeset for `gs auto rerun --reland --json`.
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

// SkippedRerunOutput describes a failed check or automation run that could not
// be retried automatically.
type SkippedRerunOutput struct {
	Name  string `json:"name"`
	RunID string `json:"run_id"`
	Error string `json:"error"`
}

// RerunFailedResult aggregates check and automation runs retried on a changeset.
type RerunFailedResult struct {
	ChangesetID string
	Changeset   string
	Checks      []CheckRunOutput
	Automations []*corev1.AutomationRun
	Skipped     []SkippedRerunOutput
}

// RerunOptions configures `gs auto rerun`.
type RerunOptions struct {
	Changeset    string
	Failed       bool
	Reland       bool
	Wait         bool
	NoWatch      bool
	WatchTimeout time.Duration
}

// RerunFailedOnChangeset reruns all failed/errored check runs and unlinked
// failed/errored/timed_out automation runs on cs's current patchset.
func RerunFailedOnChangeset(
	ctx context.Context,
	checkClient corev1.CheckServiceClient,
	autoClient corev1.AutomationServiceClient,
	cs *corev1.Changeset,
) (RerunFailedResult, error) {
	var out RerunFailedResult
	if cs == nil {
		return out, nil
	}
	out.ChangesetID = cs.GetId()
	out.Changeset = clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())
	patchsetID := cs.GetCurrentPatchsetId()
	linkedAutoRunIDs := map[string]bool{}

	if checkClient != nil {
		resp, err := checkClient.ListCheckRuns(ctx, &corev1.ListCheckRunsRequest{
			ChangesetId: cs.GetId(),
			PatchsetId:  patchsetID,
		})
		if err != nil {
			if grpcstatus.Code(err) != codes.Unimplemented {
				return out, err
			}
		} else {
			latest := mcpserver.LatestPatchsetCheckRuns(resp.GetRuns(), patchsetID)
			for _, run := range latest {
				if run == nil {
					continue
				}
				if aid := strings.TrimSpace(run.GetAutomationRunId()); aid != "" {
					linkedAutoRunIDs[aid] = true
				}
				if !isFailedCheckStatus(run.GetStatus()) {
					continue
				}
				next, rerr := checkClient.RerunCheck(ctx, &corev1.RerunCheckRequest{RunId: run.GetId()})
				if rerr != nil {
					out.Skipped = append(out.Skipped, SkippedRerunOutput{
						Name:  run.GetCheckName(),
						RunID: run.GetId(),
						Error: grpcBlockReason(rerr),
					})
					continue
				}
				out.Checks = append(out.Checks, CheckRunOutput{
					Name:    next.GetCheckName(),
					Status:  next.GetStatus(),
					RunID:   next.GetId(),
					Attempt: next.GetAttempt(),
					WebURL:  runWebURL(next.GetId()),
				})
			}
		}
	}

	if autoClient != nil {
		resp, err := autoClient.ListAutomationRuns(ctx, &corev1.ListAutomationRunsRequest{
			Account:     cs.GetAuthoringSlice().GetAccount(),
			ChangesetId: cs.GetId(),
			Limit:       100,
		})
		if err != nil {
			if grpcstatus.Code(err) != codes.Unimplemented {
				return out, WrapError(err)
			}
		} else {
			latestByAuto := latestPatchsetAutomationRuns(resp.GetRuns(), patchsetID)
			// Iterate deterministically by automation id.
			autoIDs := make([]string, 0, len(latestByAuto))
			for id := range latestByAuto {
				autoIDs = append(autoIDs, id)
			}
			sort.Strings(autoIDs)
			for _, id := range autoIDs {
				run := latestByAuto[id]
				if linkedAutoRunIDs[run.GetId()] {
					continue
				}
				st := strings.ToLower(strings.TrimSpace(run.GetStatus()))
				if st != "failed" && st != "errored" && st != "timed_out" {
					continue
				}
				again, rerr := autoClient.RerunAutomationRun(ctx, &corev1.RerunAutomationRunRequest{RunId: run.GetId()})
				if rerr != nil {
					out.Skipped = append(out.Skipped, SkippedRerunOutput{
						Name:  run.GetAutomationId(),
						RunID: run.GetId(),
						Error: grpcBlockReason(rerr),
					})
					continue
				}
				out.Automations = append(out.Automations, again)
			}
		}
	}

	return out, nil
}

func latestPatchsetAutomationRuns(runs []*corev1.AutomationRun, patchsetID string) map[string]*corev1.AutomationRun {
	latestByAuto := map[string]*corev1.AutomationRun{}
	for _, run := range runs {
		if run == nil || strings.TrimSpace(run.GetAutomationId()) == "" {
			continue
		}
		if run.GetPatchsetId() != "" && patchsetID != "" && run.GetPatchsetId() != patchsetID {
			continue
		}
		if _, seen := latestByAuto[run.GetAutomationId()]; !seen {
			latestByAuto[run.GetAutomationId()] = run
		}
	}
	return latestByAuto
}

// matchNameExactOrPathSuffix matches fullName against query with exact match
// prioritized over trailing `/<query>` path-segment suffix matches (so e.g.
// both `test` and `src/test` match `gitslice/src/test`, while exact `test`
// takes precedence over `web/test`).
func matchNameExactOrPathSuffix[T any](items []T, query string, nameOf func(T) string) (matches []T) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	var exact []T
	var suffix []T
	suffixNeedle := "/" + query
	for _, item := range items {
		name := strings.TrimSpace(nameOf(item))
		if name == "" {
			continue
		}
		if name == query {
			exact = append(exact, item)
		} else if strings.HasSuffix(name, suffixNeedle) {
			suffix = append(suffix, item)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return suffix
}

func runRerunCommand(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, args []string, rerunOpts RerunOptions) error {
	if rerunOpts.Failed {
		cs := strings.TrimSpace(rerunOpts.Changeset)
		if len(args) > 1 {
			return clibase.UserError("invalid_args", "cannot pass a specific run-id together with --failed", "Usage: gs auto rerun [changeset] --failed [--reland [--wait | --no-watch] [--watch-timeout 15m]]")
		}
		if len(args) == 1 {
			if cs != "" {
				return clibase.UserError("invalid_args", "changeset was provided both positionally and with --changeset", "Usage: gs auto rerun [changeset] --failed [--reland [--wait | --no-watch] [--watch-timeout 15m]]")
			}
			cs = strings.TrimSpace(args[0])
		}
		return runRerunFailedWithOptions(app, deps, ctx, opts, cs, rerunOpts)
	}

	csArg, target, err := ResolveCheckCommandArgs(rerunOpts.Changeset, args, "gs auto rerun [changeset] <run-id|check-or-automation> [--reland]")
	if err != nil {
		return err
	}
	target = strings.TrimSpace(target)
	return runRerunSingleWithOptions(app, deps, ctx, opts, csArg, target, rerunOpts)
}

func runRerunFailedWithOptions(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changesetHandle string, rerunOpts RerunOptions) error {
	var res RerunFailedResult
	if err := deps.withChangesetSession(app, ctx, changesetHandle, func(s clibase.Session, changesetID string) error {
		cs, err := s.GetChangeset(changesetID)
		if err != nil {
			return WrapError(err)
		}
		res, err = RerunFailedOnChangeset(s.Ctx(), s.Check(), s.Automation(), cs)
		return err
	}); err != nil {
		return err
	}

	totalRerun := len(res.Checks) + len(res.Automations)
	if totalRerun == 0 && len(res.Skipped) > 0 {
		if !opts.Quiet && !opts.JSONOutput() {
			for _, sk := range res.Skipped {
				fmt.Fprintf(app.Stderr(), "could not rerun %s (%s): %s\n", sk.Name, sk.RunID, sk.Error)
			}
		}
		return clibase.UserError(
			"rerun_failed",
			fmt.Sprintf("could not rerun any of the %d failed check(s) on %s", len(res.Skipped), res.Changeset),
			"External checks such as github-ci require a new patchset or retrying from their provider.",
		)
	}

	if !rerunOpts.Reland {
		return writeRerunFailedOutput(app, opts, res, nil)
	}

	// Text mode prints rerun output before enqueueing/watching land so users see
	// live feedback immediately; JSON mode combines both into a single document.
	if !opts.JSONOutput() && !opts.Quiet {
		if totalRerun == 0 {
			fmt.Fprintf(app.Stdout(), "no failed checks or automation runs on %s's current patchset; proceeding to land\n", res.Changeset)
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
		rerunCheck *CheckRunOutput
		rerunAuto  *corev1.AutomationRun
		resolvedCS string
	)

	switch {
	case strings.HasPrefix(target, "arun_"):
		if err := app.WithSession(ctx, func(s clibase.Session) error {
			run, err := s.Automation().RerunAutomationRun(s.Ctx(), &corev1.RerunAutomationRunRequest{RunId: target})
			if err != nil {
				return WrapError(err)
			}
			rerunAuto = run
			resolvedCS = clibase.FirstNonEmpty(run.GetChangesetId(), csArg)
			return nil
		}); err != nil {
			return err
		}
	case strings.HasPrefix(target, "run_"):
		if err := app.WithSession(ctx, func(s clibase.Session) error {
			prior, err := s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: target})
			if err != nil {
				return err
			}
			next, err := s.Check().RerunCheck(s.Ctx(), &corev1.RerunCheckRequest{RunId: prior.GetId()})
			if err != nil {
				return err
			}
			rerunCheck = &CheckRunOutput{
				Name:    next.GetCheckName(),
				Status:  next.GetStatus(),
				RunID:   next.GetId(),
				Attempt: next.GetAttempt(),
				WebURL:  runWebURL(next.GetId()),
			}
			resolvedCS = clibase.FirstNonEmpty(next.GetChangesetId(), prior.GetChangesetId(), csArg)
			return nil
		}); err != nil {
			return err
		}
	default:
		if err := deps.withChangesetSession(app, ctx, csArg, func(s clibase.Session, changesetID string) error {
			cs, err := s.GetChangeset(changesetID)
			if err != nil {
				return WrapError(err)
			}
			resolvedCS = cs.GetId()
			patchsetID := cs.GetCurrentPatchsetId()

			var checkRuns []*corev1.CheckRun
			if checkResp, cerr := s.Check().ListCheckRuns(s.Ctx(), &corev1.ListCheckRunsRequest{
				ChangesetId: cs.GetId(),
				PatchsetId:  patchsetID,
			}); cerr == nil {
				checkRuns = mcpserver.LatestPatchsetCheckRuns(checkResp.GetRuns(), patchsetID)
			} else if grpcstatus.Code(cerr) != codes.Unimplemented {
				return cerr
			}

			checkMatches := matchNameExactOrPathSuffix(checkRuns, target, func(r *corev1.CheckRun) string {
				return r.GetCheckName()
			})
			if len(checkMatches) == 1 {
				next, rerr := s.Check().RerunCheck(s.Ctx(), &corev1.RerunCheckRequest{RunId: checkMatches[0].GetId()})
				if rerr != nil {
					return rerr
				}
				rerunCheck = &CheckRunOutput{
					Name:    next.GetCheckName(),
					Status:  next.GetStatus(),
					RunID:   next.GetId(),
					Attempt: next.GetAttempt(),
					WebURL:  runWebURL(next.GetId()),
				}
				return nil
			}
			if len(checkMatches) > 1 {
				names := make([]string, 0, len(checkMatches))
				for _, m := range checkMatches {
					names = append(names, m.GetCheckName())
				}
				sort.Strings(names)
				return clibase.UserError(
					"ambiguous_check",
					"more than one check matches "+target+": "+strings.Join(names, ", "),
					"Use the full check name or run id from gs auto runs.",
				)
			}

			// Fallback: resolve by automation name on the changeset's current patchset.
			var autoRuns []*corev1.AutomationRun
			if autoResp, aerr := s.Automation().ListAutomationRuns(s.Ctx(), &corev1.ListAutomationRunsRequest{
				Account:     cs.GetAuthoringSlice().GetAccount(),
				ChangesetId: cs.GetId(),
				Limit:       100,
			}); aerr == nil {
				latestByAuto := latestPatchsetAutomationRuns(autoResp.GetRuns(), patchsetID)
				for _, r := range latestByAuto {
					autoRuns = append(autoRuns, r)
				}
			} else if grpcstatus.Code(aerr) != codes.Unimplemented {
				return WrapError(aerr)
			}

			autoMatches := matchNameExactOrPathSuffix(autoRuns, target, func(r *corev1.AutomationRun) string {
				return r.GetAutomationId()
			})
			if len(autoMatches) == 1 {
				again, rerr := s.Automation().RerunAutomationRun(s.Ctx(), &corev1.RerunAutomationRunRequest{RunId: autoMatches[0].GetId()})
				if rerr != nil {
					return WrapError(rerr)
				}
				rerunAuto = again
				return nil
			}
			if len(autoMatches) > 1 {
				names := make([]string, 0, len(autoMatches))
				for _, m := range autoMatches {
					names = append(names, m.GetAutomationId())
				}
				sort.Strings(names)
				return clibase.UserError(
					"ambiguous_check",
					"more than one automation matches "+target+": "+strings.Join(names, ", "),
					"Use the full automation id or run id from gs auto runs.",
				)
			}

			available := make([]string, 0, len(checkRuns)+len(autoRuns))
			seen := map[string]bool{}
			for _, r := range checkRuns {
				if n := strings.TrimSpace(r.GetCheckName()); n != "" && !seen[n] {
					seen[n] = true
					available = append(available, n)
				}
			}
			for _, r := range autoRuns {
				if n := strings.TrimSpace(r.GetAutomationId()); n != "" && !seen[n] {
					seen[n] = true
					available = append(available, n)
				}
			}
			sort.Strings(available)
			csLabel := clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())
			return clibase.UserError(
				"check_not_found",
				fmt.Sprintf("no check or automation %q on %s's current patchset", target, csLabel),
				fmt.Sprintf("Available: %s. Run gs auto runs --changeset %s to inspect.", clibase.FirstNonEmpty(strings.Join(available, ", "), "none"), csLabel),
			)
		}); err != nil {
			return err
		}
	}

	if !rerunOpts.Reland {
		if rerunCheck != nil {
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, *rerunCheck)
			}
			if !opts.Quiet {
				printRerunCheckText(app, *rerunCheck)
			}
			return nil
		}
		return printAutomationRun(app, opts, "queued", rerunAuto)
	}

	if strings.TrimSpace(resolvedCS) == "" {
		return clibase.UserError(
			"invalid_args",
			"--reland requires a changeset",
			"Pass --changeset <id> or rerun a run belonging to a changeset.",
		)
	}

	if !opts.JSONOutput() && !opts.Quiet {
		if rerunCheck != nil {
			printRerunCheckText(app, *rerunCheck)
		} else if rerunAuto != nil {
			_ = printAutomationRun(app, opts, "queued", rerunAuto)
		}
	}

	landRes, landErr := relandChangeset(app, deps, ctx, opts, resolvedCS, rerunOpts)
	if opts.JSONOutput() {
		if landErr != nil && landRes.State == "" {
			return landErr
		}
		payload := map[string]any{
			"changeset_id": resolvedCS,
			"changeset":    clibase.FirstNonEmpty(model.ShortChangesetID(resolvedCS), resolvedCS),
			"land":         landRes,
		}
		if rerunCheck != nil {
			payload["check"] = *rerunCheck
		}
		if rerunAuto != nil {
			payload["run"] = automationRunToOutput(rerunAuto)
		}
		if err := app.WriteJSONOutput(opts, payload); err != nil {
			return err
		}
		return landErr
	}
	return landErr
}

func relandChangeset(
	app clibase.App,
	deps Deps,
	ctx context.Context,
	opts clibase.Options,
	changesetID string,
	rerunOpts RerunOptions,
) (LandRelandResult, error) {
	landOpts := LandRelandOptions{
		Wait:           rerunOpts.Wait,
		NoWatch:        rerunOpts.NoWatch,
		WatchTimeout:   rerunOpts.WatchTimeout,
		AutoMerge:      true,
		SuppressOutput: opts.JSONOutput(),
	}
	if deps.LandChangeset != nil {
		return deps.LandChangeset(ctx, opts, changesetID, landOpts)
	}
	// Fallback when auto.Deps.LandChangeset is not wired (for example, isolated
	// auto package unit tests): call ChangesetService.EnqueueLand directly.
	var res LandRelandResult
	err := app.WithSession(ctx, func(s clibase.Session) error {
		cs, err := s.GetChangeset(changesetID)
		if err != nil {
			return err
		}
		entry, err := s.Changeset().EnqueueLand(s.Ctx(), &corev1.EnqueueLandRequest{
			ChangesetId:               cs.GetId(),
			ExpectedCurrentPatchsetId: cs.GetCurrentPatchsetId(),
			AutoMerge:                 landOpts.AutoMerge,
			WaitForChecks:             true,
		})
		if err != nil {
			return err
		}
		handle := clibase.FirstNonEmpty(entry.GetChangesetHandle(), model.ShortChangesetID(entry.GetChangesetId()), entry.GetChangesetId())
		res = LandRelandResult{
			ID:            entry.GetId(),
			ChangesetID:   entry.GetChangesetId(),
			Changeset:     handle,
			State:         entry.GetState(),
			Position:      entry.GetPosition(),
			CommitID:      entry.GetCommitId(),
			TargetRef:     entry.GetTargetRef(),
			FailureReason: entry.GetFailureReason(),
			LastError:     entry.GetLastError(),
			WebURL:        clibase.WebResourceURL("/cs/" + handle),
		}
		if !landOpts.SuppressOutput && !opts.Quiet {
			fmt.Fprintf(app.Stdout(), "queued %s to land (%s)\n", res.Changeset, res.State)
		}
		return nil
	})
	return res, err
}

func printRerunCheckText(app clibase.App, out CheckRunOutput) {
	fmt.Fprintf(app.Stdout(), "rerunning %s as %s (attempt %d)\n", out.Name, out.RunID, out.Attempt)
	if webURL := clibase.FirstNonEmpty(out.WebURL, runWebURL(out.RunID)); webURL != "" {
		fmt.Fprintf(app.Stdout(), "view:  %s\n", webURL)
	}
	fmt.Fprintf(app.Stdout(), "watch: gs auto logs -f %s\n", out.RunID)
}

func writeRerunFailedText(app clibase.App, opts clibase.Options, res RerunFailedResult) {
	for _, out := range res.Checks {
		printRerunCheckText(app, out)
	}
	for _, run := range res.Automations {
		_ = printAutomationRun(app, opts, "queued", run)
	}
	for _, sk := range res.Skipped {
		fmt.Fprintf(app.Stderr(), "could not rerun %s (%s): %s\n", sk.Name, sk.RunID, sk.Error)
	}
}

func writeRerunFailedOutput(app clibase.App, opts clibase.Options, res RerunFailedResult, land *LandRelandResult) error {
	if opts.JSONOutput() {
		checks := res.Checks
		if checks == nil {
			checks = []CheckRunOutput{}
		}
		autoOut := make([]AutomationRunOutput, 0, len(res.Automations))
		for _, r := range res.Automations {
			autoOut = append(autoOut, automationRunToOutput(r))
		}
		payload := map[string]any{
			"changeset":    res.Changeset,
			"changeset_id": res.ChangesetID,
			"rerun_count":  len(res.Checks) + len(res.Automations),
			"rerun_checks": checks,
			"runs":         autoOut,
		}
		if len(res.Skipped) > 0 {
			payload["skipped"] = res.Skipped
		}
		if land != nil {
			payload["land"] = *land
		}
		return app.WriteJSONOutput(opts, payload)
	}
	if opts.Quiet {
		return nil
	}
	if len(res.Checks) == 0 && len(res.Automations) == 0 {
		fmt.Fprintf(app.Stdout(), "no failed checks or automation runs on %s's current patchset\n", res.Changeset)
		return nil
	}
	writeRerunFailedText(app, opts, res)
	return nil
}
