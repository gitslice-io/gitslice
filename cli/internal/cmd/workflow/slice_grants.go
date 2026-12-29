package workflow

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// WorkflowSliceGrantOutput is the JSON/schema output for a single approved
// cross-folder slice binding grant (`gs workflow grant-slice`).
type WorkflowSliceGrantOutput struct {
	Account            string   `json:"account"`
	WorkflowID         string   `json:"workflow_id"`
	DefiningFolder     string   `json:"defining_folder,omitempty"`
	TargetSliceID      string   `json:"target_slice_id"`
	TargetSliceHandle  string   `json:"target_slice_handle,omitempty"`
	TargetSliceVersion int64    `json:"target_slice_version"`
	CheckoutScopeHash  string   `json:"checkout_scope_hash,omitempty"`
	AuthorityDigest    string   `json:"authority_digest,omitempty"`
	CheckoutPrefixes   []string `json:"checkout_prefixes,omitempty"`
	ApprovedBy         string   `json:"approved_by,omitempty"`
	ApprovedAt         string   `json:"approved_at,omitempty"`
	RevokedAt          string   `json:"revoked_at,omitempty"`
	Active             bool     `json:"active"`
}

// RevokeWorkflowSliceGrantOutput is the JSON/schema output for
// `gs workflow revoke-slice`.
type RevokeWorkflowSliceGrantOutput struct {
	Account            string `json:"account"`
	WorkflowID         string `json:"workflow_id"`
	TargetSlice        string `json:"target_slice,omitempty"`
	TargetSliceVersion int64  `json:"target_slice_version,omitempty"`
	CheckoutScopeHash  string `json:"checkout_scope_hash,omitempty"`
	AuthorityDigest    string `json:"authority_digest,omitempty"`
	RevokedGrants      int32  `json:"revoked_grants"`
	CanceledRuns       int32  `json:"canceled_runs"`
}

// WorkflowSliceGrantsOutput is the JSON/schema output for
// `gs workflow slice-grants`.
type WorkflowSliceGrantsOutput struct {
	Account string                     `json:"account"`
	Grants  []WorkflowSliceGrantOutput `json:"grants"`
}

func sliceBindingGrantToOutput(g *corev1.WorkflowSliceGrant) WorkflowSliceGrantOutput {
	if g == nil {
		return WorkflowSliceGrantOutput{}
	}
	return WorkflowSliceGrantOutput{
		Account:            g.GetAccount(),
		WorkflowID:         g.GetWorkflowId(),
		DefiningFolder:     g.GetDefiningFolder(),
		TargetSliceID:      g.GetTargetSliceId(),
		TargetSliceHandle:  g.GetTargetSliceHandle(),
		TargetSliceVersion: g.GetTargetSliceVersion(),
		CheckoutScopeHash:  g.GetCheckoutScopeHash(),
		AuthorityDigest:    g.GetAuthorityDigest(),
		CheckoutPrefixes:   append([]string(nil), g.GetCheckoutPrefixes()...),
		ApprovedBy:         g.GetApprovedBy(),
		ApprovedAt:         g.GetApprovedAt(),
		RevokedAt:          g.GetRevokedAt(),
		Active:             g.GetActive(),
	}
}

func isSliceID(raw string) bool {
	return strings.HasPrefix(raw, "slice_") || strings.HasPrefix(raw, "sl_") || strings.HasPrefix(raw, "slc_")
}

func resolveSliceBindingAccountAndTarget(app clibase.App, s clibase.Session, rawAccount, rawSlice string) (account, targetSlice string, err error) {
	rawAccount = strings.TrimSpace(rawAccount)
	rawSlice = strings.TrimSpace(rawSlice)
	var sliceAccount string
	if rawSlice != "" {
		switch {
		case isSliceID(rawSlice):
			targetSlice = rawSlice
		case strings.ContainsAny(rawSlice, "/:"):
			ref, perr := clibase.ParseSliceRef(rawSlice)
			if perr != nil {
				return "", "", perr
			}
			targetSlice = clibase.SliceRefLabel(ref)
			sliceAccount = ref.GetAccount()
		default:
			slug, serr := clibase.NormalizeSlug(rawSlice, "slice")
			if serr != nil {
				return "", "", serr
			}
			targetSlice = slug
		}
	}

	acctInput := rawAccount
	if acctInput == "" {
		acctInput = sliceAccount
	}
	account, err = resolveWorkflowAccount(app, s, acctInput)
	if err != nil {
		return "", "", err
	}
	if rawSlice != "" && !strings.Contains(targetSlice, "/") && !isSliceID(targetSlice) {
		targetSlice = account + "/" + targetSlice
	}
	return account, targetSlice, nil
}

func shortScopeHash(hash string) string {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return "-"
	}
	trimmed := strings.TrimPrefix(hash, "sha256:")
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return trimmed
}

func runGrantSlice(app clibase.App, ctx context.Context, opts clibase.Options, workflowID, rawAccount, rawSlice, ref string) error {
	workflowID = strings.Trim(strings.TrimSpace(workflowID), "/")
	if workflowID == "" {
		return clibase.UserError("invalid_args", "workflow id is required", "Usage: gs workflow grant-slice <workflow-id> [account/slice] [--slice <account/slice>] [--account <acct>] [--ref <ref>]")
	}
	var resp *corev1.WorkflowSliceGrant
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		account, targetSlice, err := resolveSliceBindingAccountAndTarget(app, s, rawAccount, rawSlice)
		if err != nil {
			return err
		}
		resp, err = s.Workflow().ApproveSliceBinding(s.Ctx(), &corev1.ApproveSliceBindingRequest{
			Account:     account,
			WorkflowId:  workflowID,
			TargetSlice: targetSlice,
			Ref:         strings.TrimSpace(ref),
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	out := sliceBindingGrantToOutput(resp)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	sliceLabel := clibase.FirstNonEmpty(out.TargetSliceHandle, out.TargetSliceID)
	fmt.Fprintf(app.Stdout(), "granted slice binding for %s -> %s (v%d)\n", out.WorkflowID, sliceLabel, out.TargetSliceVersion)
	if out.Account != "" {
		fmt.Fprintf(app.Stdout(), "account:   %s\n", out.Account)
	}
	if out.DefiningFolder != "" {
		fmt.Fprintf(app.Stdout(), "folder:    %s\n", clibase.FormatDepotPath(out.DefiningFolder))
	}
	if out.CheckoutScopeHash != "" {
		fmt.Fprintf(app.Stdout(), "scope:     %s\n", out.CheckoutScopeHash)
	}
	if out.AuthorityDigest != "" {
		fmt.Fprintf(app.Stdout(), "authority: %s\n", out.AuthorityDigest)
	}
	if len(out.CheckoutPrefixes) > 0 {
		fmt.Fprintf(app.Stdout(), "prefixes:  %s\n", strings.Join(out.CheckoutPrefixes, ", "))
	}
	if out.ApprovedBy != "" || out.ApprovedAt != "" {
		approved := out.ApprovedBy
		if out.ApprovedAt != "" {
			if approved != "" {
				approved += " at " + out.ApprovedAt
			} else {
				approved = out.ApprovedAt
			}
		}
		fmt.Fprintf(app.Stdout(), "approved:  %s\n", approved)
	}
	return nil
}

func runRevokeSlice(app clibase.App, ctx context.Context, opts clibase.Options, workflowID, rawAccount, rawSlice string, version int64, scopeHash, authorityDigest string) error {
	workflowID = strings.Trim(strings.TrimSpace(workflowID), "/")
	if workflowID == "" {
		return clibase.UserError("invalid_args", "workflow id is required", "Usage: gs workflow revoke-slice <workflow-id> [account/slice] [--slice <account/slice>] [--account <acct>] [--version <n>] [--scope-hash <hash>]")
	}
	if version < 0 {
		return clibase.UserError("invalid_args", "--version must be zero or positive", "Omit --version (or pass 0) to match all slice versions.")
	}
	scopeHash = strings.TrimSpace(scopeHash)
	authorityDigest = strings.TrimSpace(authorityDigest)
	var account, targetSlice string
	var resp *corev1.RevokeSliceBindingResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		account, targetSlice, err = resolveSliceBindingAccountAndTarget(app, s, rawAccount, rawSlice)
		if err != nil {
			return err
		}
		resp, err = s.Workflow().RevokeSliceBinding(s.Ctx(), &corev1.RevokeSliceBindingRequest{
			Account:            account,
			WorkflowId:         workflowID,
			TargetSlice:        targetSlice,
			TargetSliceVersion: version,
			CheckoutScopeHash:  scopeHash,
			AuthorityDigest:    authorityDigest,
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	out := RevokeWorkflowSliceGrantOutput{
		Account:            account,
		WorkflowID:         workflowID,
		TargetSlice:        targetSlice,
		TargetSliceVersion: version,
		CheckoutScopeHash:  scopeHash,
		AuthorityDigest:    authorityDigest,
		RevokedGrants:      resp.GetRevokedGrants(),
		CanceledRuns:       resp.GetCanceledRuns(),
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	targetDesc := out.WorkflowID
	if out.TargetSlice != "" {
		targetDesc += " -> " + out.TargetSlice
	}
	if out.RevokedGrants == 0 {
		fmt.Fprintf(app.Stdout(), "no active slice binding grants matched for %s\n", targetDesc)
		return nil
	}
	if out.CanceledRuns > 0 {
		fmt.Fprintf(app.Stdout(), "revoked %d slice binding grant(s) for %s (canceled %d active run(s))\n", out.RevokedGrants, targetDesc, out.CanceledRuns)
	} else {
		fmt.Fprintf(app.Stdout(), "revoked %d slice binding grant(s) for %s\n", out.RevokedGrants, targetDesc)
	}
	return nil
}

func runSliceGrants(app clibase.App, ctx context.Context, opts clibase.Options, rawAccount, rawWorkflow, rawSlice string, includeRevoked bool) error {
	workflowID := strings.Trim(strings.TrimSpace(rawWorkflow), "/")
	var account string
	var resp *corev1.ListSliceBindingsResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var targetSlice string
		var err error
		account, targetSlice, err = resolveSliceBindingAccountAndTarget(app, s, rawAccount, rawSlice)
		if err != nil {
			return err
		}
		resp, err = s.Workflow().ListSliceBindings(s.Ctx(), &corev1.ListSliceBindingsRequest{
			Account:        account,
			WorkflowId:     workflowID,
			TargetSlice:    targetSlice,
			IncludeRevoked: includeRevoked,
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	grants := make([]WorkflowSliceGrantOutput, 0, len(resp.GetGrants()))
	for _, g := range resp.GetGrants() {
		grants = append(grants, sliceBindingGrantToOutput(g))
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, WorkflowSliceGrantsOutput{
			Account: account,
			Grants:  grants,
		})
	}
	if opts.Quiet {
		return nil
	}
	if len(grants) == 0 {
		if workflowID != "" {
			fmt.Fprintf(app.Stdout(), "no slice binding grants for %s in account %s\n", workflowID, account)
		} else {
			fmt.Fprintf(app.Stdout(), "no slice binding grants in account %s\n", account)
		}
		return nil
	}
	tw := tabwriter.NewWriter(app.Stdout(), 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "WORKFLOW\tSLICE\tVERSION\tSTATUS\tAPPROVED BY\tAPPROVED AT\tSCOPE")
	for _, g := range grants {
		sliceLabel := clibase.FirstNonEmpty(g.TargetSliceHandle, g.TargetSliceID)
		status := "active"
		if !g.Active {
			status = "revoked"
		}
		approvedBy := clibase.FirstNonEmpty(g.ApprovedBy, "-")
		approvedAt := clibase.FirstNonEmpty(g.ApprovedAt, "-")
		fmt.Fprintf(tw, "%s\t%s\tv%d\t%s\t%s\t%s\t%s\n",
			g.WorkflowID,
			sliceLabel,
			g.TargetSliceVersion,
			status,
			approvedBy,
			approvedAt,
			shortScopeHash(g.CheckoutScopeHash),
		)
	}
	_ = tw.Flush()
	return nil
}
