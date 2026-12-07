package auto

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/mcpserver"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	grpcstatus "google.golang.org/grpc/status"
)

// ResolveCheckCommandArgs parses positional and --changeset arguments for check/rerun subcommands.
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

// AllowPatchsetSecretsOutput is the structured JSON output of `gs auto allow`.
type AllowPatchsetSecretsOutput struct {
	Changeset   string           `json:"changeset"`
	ChangesetID string           `json:"changeset_id"`
	PatchsetID  string           `json:"patchset_id"`
	AllowedBy   string           `json:"allowed_by"`
	AllowedAt   string           `json:"allowed_at,omitempty"`
	RerunChecks []CheckRunOutput `json:"rerun_checks,omitempty"`
}

// ApprovePatchsetCIOutput is the structured JSON output of `gs auto approve-ci`.
type ApprovePatchsetCIOutput struct {
	Changeset    string           `json:"changeset"`
	ChangesetID  string           `json:"changeset_id"`
	PatchsetID   string           `json:"patchset_id"`
	AllowedBy    string           `json:"allowed_by"`
	AllowedAt    string           `json:"allowed_at,omitempty"`
	Created      bool             `json:"created"`
	QueuedChecks []CheckRunOutput `json:"queued_checks,omitempty"`
}

// CheckRunOutput is the JSON representation of a check run.
type CheckRunOutput struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	RunID      string `json:"run_id"`
	Attempt    int32  `json:"attempt"`
	Summary    string `json:"summary,omitempty"`
	Daemon     string `json:"daemon,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
}

// latestCheckRuns returns the latest attempt of each check on the changeset's
// current patchset, by name.
func latestCheckRuns(app clibase.App, deps Deps, s clibase.Session, requested string) (*corev1.Changeset, []*corev1.CheckRun, error) {
	csID, err := deps.resolveChangesetID(app, s, requested)
	if err != nil {
		return nil, nil, err
	}
	cs, err := s.GetChangeset(csID)
	if err != nil {
		return nil, nil, err
	}
	patchsetID := cs.GetCurrentPatchsetId()
	res, err := s.Check().ListCheckRuns(s.Ctx(), &corev1.ListCheckRunsRequest{ChangesetId: cs.GetId(), PatchsetId: patchsetID})
	if err != nil {
		return nil, nil, err
	}
	return cs, mcpserver.LatestPatchsetCheckRuns(res.GetRuns(), patchsetID), nil
}

// resolveCheckRun finds the check run named by a gs auto/check argument.
func resolveCheckRun(app clibase.App, deps Deps, s clibase.Session, changeset, target string) (*corev1.CheckRun, error) {
	target = strings.TrimSpace(target)
	if strings.HasPrefix(target, "run_") {
		return s.Check().GetCheckRun(s.Ctx(), &corev1.GetCheckRunRequest{RunId: target})
	}
	_, runs, err := latestCheckRuns(app, deps, s, changeset)
	if err != nil {
		return nil, err
	}
	return matchCheckRunByName(runs, target)
}

func resolveCheckRunConn(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, changesetID, target string) (*corev1.CheckRun, error) {
	target = strings.TrimSpace(target)
	callCtx := deps.authContext(ctx, cfg)
	checkClient := corev1.NewCheckServiceClient(conn)
	if strings.HasPrefix(target, "run_") {
		return checkClient.GetCheckRun(callCtx, &corev1.GetCheckRunRequest{RunId: target})
	}
	cs, err := corev1.NewChangesetServiceClient(conn).GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: strings.TrimSpace(changesetID)})
	if err != nil {
		return nil, err
	}
	patchsetID := cs.GetCurrentPatchsetId()
	res, err := checkClient.ListCheckRuns(callCtx, &corev1.ListCheckRunsRequest{ChangesetId: cs.GetId(), PatchsetId: patchsetID})
	if err != nil {
		return nil, err
	}
	return matchCheckRunByName(mcpserver.LatestPatchsetCheckRuns(res.GetRuns(), patchsetID), target)
}

func matchCheckRunByName(runs []*corev1.CheckRun, target string) (*corev1.CheckRun, error) {
	var matches []*corev1.CheckRun
	for _, run := range runs {
		name := run.GetCheckName()
		if name == target || name[strings.LastIndex(name, "/")+1:] == target {
			matches = append(matches, run)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		names := make([]string, 0, len(runs))
		for _, run := range runs {
			names = append(names, run.GetCheckName())
		}
		return nil, clibase.UserError("check_not_found", "no check "+target+" on the changeset's current patchset", "Checks there: "+clibase.FirstNonEmpty(strings.Join(names, ", "), "none")+". gs auto runs shows them.")
	default:
		return nil, clibase.UserError("ambiguous_check", "more than one check is called "+target, "Use the full name or the run id from gs auto runs.")
	}
}

func runCheckRerun(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changeset, target string) error {
	return app.WithSession(ctx, func(s clibase.Session) error {
		run, err := resolveCheckRun(app, deps, s, changeset, target)
		if err != nil {
			return err
		}
		next, err := s.Check().RerunCheck(s.Ctx(), &corev1.RerunCheckRequest{RunId: run.GetId()})
		if err != nil {
			return err
		}
		out := CheckRunOutput{Name: next.GetCheckName(), Status: next.GetStatus(), RunID: next.GetId(), Attempt: next.GetAttempt()}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if !opts.Quiet {
			fmt.Fprintf(app.Stdout(), "rerunning %s as %s (attempt %d); gs auto logs %s --follow to watch\n", out.Name, out.RunID, out.Attempt, out.RunID)
		}
		return nil
	})
}

func runCheckRerunFailed(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, changeset string) error {
	return app.WithSession(ctx, func(s clibase.Session) error {
		cs, runs, err := latestCheckRuns(app, deps, s, changeset)
		if err != nil {
			return err
		}
		csLabel := clibase.FirstNonEmpty(displayChangesetID(cs), cs.GetId())
		var failed []*corev1.CheckRun
		for _, run := range runs {
			if run != nil && isFailedCheckStatus(run.GetStatus()) {
				failed = append(failed, run)
			}
		}
		if len(failed) == 0 {
			if opts.JSONOutput() {
				return app.WriteJSONOutput(opts, map[string]any{
					"changeset":    csLabel,
					"rerun_checks": []CheckRunOutput{},
				})
			}
			if !opts.Quiet {
				fmt.Fprintf(app.Stdout(), "no failed checks on %s's current patchset\n", csLabel)
			}
			return nil
		}
		type skippedCheck struct {
			Name  string `json:"name"`
			RunID string `json:"run_id"`
			Error string `json:"error"`
		}
		rerun := make([]CheckRunOutput, 0, len(failed))
		var skipped []skippedCheck
		for _, run := range failed {
			next, rerr := s.Check().RerunCheck(s.Ctx(), &corev1.RerunCheckRequest{RunId: run.GetId()})
			if rerr != nil {
				skipped = append(skipped, skippedCheck{
					Name:  run.GetCheckName(),
					RunID: run.GetId(),
					Error: grpcBlockReason(rerr),
				})
				continue
			}
			rerun = append(rerun, CheckRunOutput{
				Name:    next.GetCheckName(),
				Status:  next.GetStatus(),
				RunID:   next.GetId(),
				Attempt: next.GetAttempt(),
			})
		}
		if opts.JSONOutput() {
			payload := map[string]any{
				"changeset":    csLabel,
				"rerun_checks": rerun,
			}
			if len(skipped) > 0 {
				payload["skipped"] = skipped
			}
			if err := app.WriteJSONOutput(opts, payload); err != nil {
				return err
			}
		} else if !opts.Quiet {
			for _, out := range rerun {
				fmt.Fprintf(app.Stdout(), "rerunning %s as %s (attempt %d); gs auto logs %s --follow to watch\n", out.Name, out.RunID, out.Attempt, out.RunID)
			}
			for _, sk := range skipped {
				fmt.Fprintf(app.Stderr(), "could not rerun %s (%s): %s\n", sk.Name, sk.RunID, sk.Error)
			}
		}
		if len(rerun) == 0 && len(skipped) > 0 {
			return clibase.UserError("rerun_failed",
				fmt.Sprintf("could not rerun any of the %d failed check(s) on %s", len(skipped), csLabel),
				"External checks such as github-ci require a new patchset or retrying from their provider.")
		}
		return nil
	})
}

func runCheckAllow(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requested, patchsetID string) error {
	return deps.withChangesetSession(app, ctx, requested, func(s clibase.Session, changesetID string) error {
		res, err := s.Check().AllowPatchsetSecrets(s.Ctx(), &corev1.AllowPatchsetSecretsRequest{
			ChangesetId: changesetID,
			PatchsetId:  strings.TrimSpace(patchsetID),
		})
		if err != nil {
			return err
		}
		runs := make([]CheckRunOutput, 0, len(res.GetRerunChecks()))
		for _, run := range res.GetRerunChecks() {
			runs = append(runs, CheckRunOutput{
				Name:       run.GetCheckName(),
				Status:     run.GetStatus(),
				RunID:      run.GetId(),
				Attempt:    run.GetAttempt(),
				Summary:    run.GetSummary(),
				Daemon:     run.GetDaemonName(),
				DurationMs: run.GetDurationMs(),
			})
		}
		csLabel := clibase.FirstNonEmpty(model.ShortChangesetID(res.GetChangesetId()), res.GetChangesetId(), changesetID)
		out := AllowPatchsetSecretsOutput{
			Changeset:   csLabel,
			ChangesetID: res.GetChangesetId(),
			PatchsetID:  res.GetPatchsetId(),
			AllowedBy:   res.GetAllowedBySubjectId(),
			AllowedAt:   res.GetAllowedAt(),
			RerunChecks: runs,
		}
		return clibase.WriteSchemaOutput[AllowPatchsetSecretsOutput](app.Stdout(), opts, out, func() error {
			if len(runs) == 0 {
				fmt.Fprintf(app.Stdout(), "allowed secrets for %s (%s)\n", csLabel, out.PatchsetID)
				return nil
			}
			fmt.Fprintf(app.Stdout(), "allowed secrets for %s (%s); running %d check(s):\n", csLabel, out.PatchsetID, len(runs))
			for _, c := range runs {
				fmt.Fprintf(app.Stdout(), "  %-10s %-24s %s\n", c.Status, c.Name, c.RunID)
			}
			return nil
		})
	})
}

func runCheckApproveCI(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requested, patchsetID string) error {
	return deps.withChangesetSession(app, ctx, requested, func(s clibase.Session, changesetID string) error {
		res, err := s.Check().ApprovePatchsetCI(s.Ctx(), &corev1.ApprovePatchsetCIRequest{
			ChangesetId: changesetID,
			PatchsetId:  strings.TrimSpace(patchsetID),
		})
		if err != nil {
			return err
		}
		runs := make([]CheckRunOutput, 0, len(res.GetQueuedChecks()))
		for _, run := range res.GetQueuedChecks() {
			runs = append(runs, CheckRunOutput{
				Name:       run.GetCheckName(),
				Status:     run.GetStatus(),
				RunID:      run.GetId(),
				Attempt:    run.GetAttempt(),
				Summary:    run.GetSummary(),
				Daemon:     run.GetDaemonName(),
				DurationMs: run.GetDurationMs(),
			})
		}
		csLabel := clibase.FirstNonEmpty(model.ShortChangesetID(res.GetChangesetId()), res.GetChangesetId(), changesetID)
		out := ApprovePatchsetCIOutput{
			Changeset:    csLabel,
			ChangesetID:  res.GetChangesetId(),
			PatchsetID:   res.GetPatchsetId(),
			AllowedBy:    res.GetAllowedBySubjectId(),
			AllowedAt:    res.GetAllowedAt(),
			Created:      res.GetCreated(),
			QueuedChecks: runs,
		}
		return clibase.WriteSchemaOutput[ApprovePatchsetCIOutput](app.Stdout(), opts, out, func() error {
			if len(runs) == 0 {
				if out.Created {
					fmt.Fprintf(app.Stdout(), "approved CI for %s (%s)\n", csLabel, out.PatchsetID)
				} else {
					fmt.Fprintf(app.Stdout(), "CI already approved for %s (%s)\n", csLabel, out.PatchsetID)
				}
				return nil
			}
			fmt.Fprintf(app.Stdout(), "approved CI for %s (%s); %d check(s):\n", csLabel, out.PatchsetID, len(runs))
			for _, c := range runs {
				fmt.Fprintf(app.Stdout(), "  %-10s %-24s %s\n", c.Status, c.Name, c.RunID)
			}
			return nil
		})
	})
}

func grpcBlockReason(err error) string {
	if err == nil {
		return ""
	}
	if st, ok := grpcstatus.FromError(err); ok {
		if st.Message() != "" {
			return st.Message()
		}
		return st.Code().String()
	}
	return err.Error()
}
