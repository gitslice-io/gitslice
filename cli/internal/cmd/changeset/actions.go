package changeset

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// RunChangesetLink prints a changeset's web link after checking that the
// changeset exists, so a link handed to a person always opens. Given a commit
// id by mistake, it says so instead of printing a link that would 404.
func RunChangesetLink(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string) error {
	requestedID = strings.TrimSpace(requestedID)
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		// The server also accepts the id of a commit a changeset landed as, and
		// answers with that changeset.
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			if grpcstatus.Code(err) == codes.NotFound {
				return clibase.UserError("changeset_not_found", "no changeset or landed commit "+target.ChangesetID, "Check the id with gs cs list.")
			}
			return err
		}
		handle := clibase.FirstNonEmpty(DisplayChangesetID(cs), cs.Id)
		link := clibase.WebResourceURL("/cs/" + handle)
		_, commitShaped := model.CommitIDLookupPrefix(target.ChangesetID)
		fromCommit := commitShaped && !SameChangesetSelector(target.ChangesetID, cs.Id)
		if fromCommit && !opts.Quiet && !opts.JSONOutput() {
			fmt.Fprintf(app.Stderr(), "%s is the commit changeset %s landed as; this is the changeset's link.\n", target.ChangesetID, handle)
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{
				"changeset_id":  cs.Id,
				"changeset":     handle,
				"changeset_url": link,
				"title":         cs.Title,
				"status":        cs.Status,
				"from_commit":   fromCommit,
			})
		}
		if !opts.Quiet {
			fmt.Fprintln(app.Stdout(), link)
		}
		return nil
	})
}

// RunChangesetApprove approves the current patchset of requestedID.
func RunChangesetApprove(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID string) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		res, err := s.Changeset().ApproveChangeset(s.Ctx(), &corev1.ApproveChangesetRequest{ChangesetId: target.ChangesetID})
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, res)
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "approved patchset %s for changeset %s\n", res.PatchsetId, requestedID)
		printApproveFollowUpNote(app, s, target.ChangesetID)
		return nil
	})
}

func printApproveFollowUpNote(app clibase.App, s clibase.Session, changesetID string) {
	cs, err := s.GetChangeset(changesetID)
	if err != nil || cs == nil {
		return
	}
	st, err := s.Auth().GetAuthStatus(s.Ctx(), &corev1.GetAuthStatusRequest{})
	if err != nil || st == nil {
		return
	}
	isAgentCaller := strings.HasPrefix(st.GetSubjectId(), "agent_")
	if reqs := CurrentPatchsetSubmitRequirements(cs); reqs != nil && reqs.GetRequiredHumanApprovals() > 0 && isAgentCaller {
		fmt.Fprintf(app.Stderr(), "note: slice requires %d human approval(s) before submit\n", reqs.GetRequiredHumanApprovals())
	}
	ps := CurrentPatchset(cs)
	if ps == nil || !isAgentCaller {
		return
	}
	touchesGitsliceCfg := false
	for _, p := range ps.GetChangedPaths() {
		for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
			if seg == ".gitslice" {
				touchesGitsliceCfg = true
				break
			}
		}
		if touchesGitsliceCfg {
			break
		}
	}
	if !touchesGitsliceCfg {
		return
	}
	attr := EffectiveChangesetAttribution(cs)
	sameSelfAuthor := cs.GetAuthor() == st.GetSubjectId() ||
		(attr != nil && attr.GetActingSubjectId() == st.GetSubjectId()) ||
		(len(st.GetAccounts()) > 0 && cs.GetAuthor() == st.GetAccounts()[0])
	unclaimedController := attr == nil || attr.GetControllerSubjectId() == "" || attr.GetControllerSubjectId() == st.GetSubjectId() || strings.HasPrefix(attr.GetControllerSubjectId(), "agent_")
	if sameSelfAuthor && unclaimedController {
		fmt.Fprintln(app.Stderr(), "note: patchset modifies .gitslice/ configuration; an unclaimed agent's approval alone does not satisfy .gitslice/ path protection (a human owner/admin must approve, or claim this agent first)")
	}
}

// RunChangesetCheck reports a check verdict for requestedID via CheckService.ReportCheck.
func RunChangesetCheck(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, checkKey, resultStatus string) error {
	return RunChangesetCheckWithDetails(app, deps, ctx, opts, requestedID, "", checkKey, resultStatus, "", "")
}

// RunChangesetCheckWithDetails reports an external check attestation or admin
// override for requestedID via CheckService.ReportCheck.
func RunChangesetCheckWithDetails(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, patchsetID, checkKey, resultStatus, summary, detailsURL string) error {
	normalized := ""
	if deps.CheckAdminOverride && strings.TrimSpace(resultStatus) == "" {
		normalized = "passed"
	} else {
		var ok bool
		normalized, ok = NormalizeReportCheckStatus(resultStatus)
		if !ok {
			return clibase.UserError("invalid_args", "check status must be passed, failed, skipped, or running", "Pass --status passed, --status failed, --status skipped, or --status running.")
		}
	}
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		res, err := s.Check().ReportCheck(s.Ctx(), &corev1.ReportExternalCheckRequest{
			ChangesetId:    target.ChangesetID,
			PatchsetId:     strings.TrimSpace(patchsetID),
			CheckKey:       strings.TrimSpace(checkKey),
			Status:         normalized,
			Summary:        strings.TrimSpace(summary),
			DetailsUrl:     strings.TrimSpace(detailsURL),
			AdminOverride:  deps.CheckAdminOverride,
			OverrideReason: deps.CheckOverrideReason,
		})
		if err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, verdictToOutput(res))
		}
		if opts.Quiet {
			return nil
		}
		label := clibase.FirstNonEmpty(requestedID, model.ShortChangesetID(target.ChangesetID), target.ChangesetID)
		fmt.Fprintf(app.Stdout(), "reported check %s=%s for changeset %s\n", res.GetCheckKey(), res.GetStatus(), label)
		return nil
	})
}

// RunChangesetAbandon abandons requestedID and clears matching workspace state
// and conflict metadata.
func RunChangesetAbandon(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, requestedID, reason string) error {
	return deps.withChangesetSession(app, ctx, requestedID, func(s clibase.Session, target Target) error {
		cs, err := s.GetChangeset(target.ChangesetID)
		if err != nil {
			return err
		}
		_, err = s.Changeset().AbandonChangeset(s.Ctx(), &corev1.AbandonChangesetRequest{
			ChangesetId: target.ChangesetID,
			Reason:      reason,
		})
		if err != nil {
			return err
		}
		if target.UsingWorkspaceCurrent && target.HasWorkspace {
			state := target.State
			state.CurrentChangesetID = ""
			state.CurrentPatchsetID = ""
			if err := deps.writeWorkspaceState(app, state); err != nil {
				return err
			}
		}
		if target.HasWorkspace {
			if conflictState, hasConflicts, err := deps.readWorkspaceConflictState(app); err != nil {
				return err
			} else if hasConflicts && (conflictState.ChangesetID == cs.Id || conflictState.ChangesetID == target.ChangesetID) {
				if err := deps.clearWorkspaceConflictState(app); err != nil {
					return err
				}
			}
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, ChangesetOutput{ChangesetID: cs.Id, Status: "abandoned"})
		}
		if opts.Quiet {
			return nil
		}
		fmt.Fprintf(app.Stdout(), "abandoned changeset %s\n", clibase.FirstNonEmpty(DisplayChangesetID(cs), target.ChangesetID))
		return nil
	})
}
