package auto

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// AutomationSliceBindingGrantOutput is the JSON/schema output for a single
// approved cross-folder slice binding grant (`gs auto grant-slice`).
type AutomationSliceBindingGrantOutput struct {
	Account            string   `json:"account"`
	AutomationID       string   `json:"automation_id"`
	DefiningFolder     string   `json:"defining_folder,omitempty"`
	TargetSliceID      string   `json:"target_slice_id"`
	TargetSliceHandle  string   `json:"target_slice_handle,omitempty"`
	TargetSliceVersion int64    `json:"target_slice_version"`
	CheckoutScopeHash  string   `json:"checkout_scope_hash,omitempty"`
	CheckoutPrefixes   []string `json:"checkout_prefixes,omitempty"`
	ApprovedBy         string   `json:"approved_by,omitempty"`
	ApprovedAt         string   `json:"approved_at,omitempty"`
	RevokedAt          string   `json:"revoked_at,omitempty"`
	Active             bool     `json:"active"`
}

// RevokeAutomationSliceBindingOutput is the JSON/schema output for
// `gs auto revoke-slice`.
type RevokeAutomationSliceBindingOutput struct {
	Account            string `json:"account"`
	AutomationID       string `json:"automation_id"`
	TargetSlice        string `json:"target_slice,omitempty"`
	TargetSliceVersion int64  `json:"target_slice_version,omitempty"`
	CheckoutScopeHash  string `json:"checkout_scope_hash,omitempty"`
	RevokedCount       int32  `json:"revoked_count"`
}

// AutomationSliceBindingGrantsOutput is the JSON/schema output for
// `gs auto slice-grants`.
type AutomationSliceBindingGrantsOutput struct {
	Account string                              `json:"account"`
	Grants  []AutomationSliceBindingGrantOutput `json:"grants"`
}

func sliceBindingGrantToOutput(g *corev1.AutomationSliceBindingGrant) AutomationSliceBindingGrantOutput {
	if g == nil {
		return AutomationSliceBindingGrantOutput{}
	}
	return AutomationSliceBindingGrantOutput{
		Account:            g.GetAccount(),
		AutomationID:       g.GetAutomationId(),
		DefiningFolder:     g.GetDefiningFolder(),
		TargetSliceID:      g.GetTargetSliceId(),
		TargetSliceHandle:  g.GetTargetSliceHandle(),
		TargetSliceVersion: g.GetTargetSliceVersion(),
		CheckoutScopeHash:  g.GetCheckoutScopeHash(),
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
	account, err = resolveAutomationAccount(app, s, acctInput)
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

func runGrantSlice(app clibase.App, ctx context.Context, opts clibase.Options, automationID, rawAccount, rawSlice, ref string) error {
	automationID = strings.Trim(strings.TrimSpace(automationID), "/")
	if automationID == "" {
		return clibase.UserError("invalid_args", "automation id is required", "Usage: gs auto grant-slice <automation-id> --slice <account/slice> [--account <acct>] [--ref <ref>]")
	}
	var resp *corev1.AutomationSliceBindingGrant
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		account, targetSlice, err := resolveSliceBindingAccountAndTarget(app, s, rawAccount, rawSlice)
		if err != nil {
			return err
		}
		resp, err = s.Automation().ApproveAutomationSliceBinding(s.Ctx(), &corev1.ApproveAutomationSliceBindingRequest{
			Account:      account,
			AutomationId: automationID,
			TargetSlice:  targetSlice,
			Ref:          strings.TrimSpace(ref),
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
	fmt.Fprintf(app.Stdout(), "granted slice binding for %s -> %s (v%d)\n", out.AutomationID, sliceLabel, out.TargetSliceVersion)
	if out.Account != "" {
		fmt.Fprintf(app.Stdout(), "account:  %s\n", out.Account)
	}
	if out.DefiningFolder != "" {
		fmt.Fprintf(app.Stdout(), "folder:   %s\n", clibase.FormatDepotPath(out.DefiningFolder))
	}
	if out.CheckoutScopeHash != "" {
		fmt.Fprintf(app.Stdout(), "scope:    %s\n", out.CheckoutScopeHash)
	}
	if len(out.CheckoutPrefixes) > 0 {
		fmt.Fprintf(app.Stdout(), "prefixes: %s\n", strings.Join(out.CheckoutPrefixes, ", "))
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
		fmt.Fprintf(app.Stdout(), "approved: %s\n", approved)
	}
	return nil
}

func runRevokeSlice(app clibase.App, ctx context.Context, opts clibase.Options, automationID, rawAccount, rawSlice string, version int64, scopeHash string) error {
	automationID = strings.Trim(strings.TrimSpace(automationID), "/")
	if automationID == "" {
		return clibase.UserError("invalid_args", "automation id is required", "Usage: gs auto revoke-slice <automation-id> [--slice <account/slice>] [--account <acct>] [--version <n>] [--scope-hash <hash>]")
	}
	if version < 0 {
		return clibase.UserError("invalid_args", "--version must be zero or positive", "Omit --version (or pass 0) to match all slice versions.")
	}
	scopeHash = strings.TrimSpace(scopeHash)
	var account, targetSlice string
	var resp *corev1.RevokeAutomationSliceBindingResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		account, targetSlice, err = resolveSliceBindingAccountAndTarget(app, s, rawAccount, rawSlice)
		if err != nil {
			return err
		}
		resp, err = s.Automation().RevokeAutomationSliceBinding(s.Ctx(), &corev1.RevokeAutomationSliceBindingRequest{
			Account:            account,
			AutomationId:       automationID,
			TargetSlice:        targetSlice,
			TargetSliceVersion: version,
			CheckoutScopeHash:  scopeHash,
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	out := RevokeAutomationSliceBindingOutput{
		Account:            account,
		AutomationID:       automationID,
		TargetSlice:        targetSlice,
		TargetSliceVersion: version,
		CheckoutScopeHash:  scopeHash,
		RevokedCount:       resp.GetRevokedCount(),
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	targetDesc := out.AutomationID
	if out.TargetSlice != "" {
		targetDesc += " -> " + out.TargetSlice
	}
	if out.RevokedCount == 0 {
		fmt.Fprintf(app.Stdout(), "no active slice binding grants matched for %s\n", targetDesc)
		return nil
	}
	fmt.Fprintf(app.Stdout(), "revoked %d slice binding grant(s) for %s\n", out.RevokedCount, targetDesc)
	return nil
}

func runSliceGrants(app clibase.App, ctx context.Context, opts clibase.Options, rawAccount, rawAutomation, rawSlice string, includeRevoked bool) error {
	automationID := strings.Trim(strings.TrimSpace(rawAutomation), "/")
	var account string
	var resp *corev1.ListAutomationSliceBindingsResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var targetSlice string
		var err error
		account, targetSlice, err = resolveSliceBindingAccountAndTarget(app, s, rawAccount, rawSlice)
		if err != nil {
			return err
		}
		resp, err = s.Automation().ListAutomationSliceBindings(s.Ctx(), &corev1.ListAutomationSliceBindingsRequest{
			Account:        account,
			AutomationId:   automationID,
			TargetSlice:    targetSlice,
			IncludeRevoked: includeRevoked,
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	grants := make([]AutomationSliceBindingGrantOutput, 0, len(resp.GetGrants()))
	for _, g := range resp.GetGrants() {
		grants = append(grants, sliceBindingGrantToOutput(g))
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, AutomationSliceBindingGrantsOutput{
			Account: account,
			Grants:  grants,
		})
	}
	if opts.Quiet {
		return nil
	}
	if len(grants) == 0 {
		if automationID != "" {
			fmt.Fprintf(app.Stdout(), "no slice binding grants for %s in account %s\n", automationID, account)
		} else {
			fmt.Fprintf(app.Stdout(), "no slice binding grants in account %s\n", account)
		}
		return nil
	}
	tw := tabwriter.NewWriter(app.Stdout(), 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "AUTOMATION\tSLICE\tVERSION\tSTATUS\tAPPROVED BY\tAPPROVED AT\tSCOPE")
	for _, g := range grants {
		sliceLabel := clibase.FirstNonEmpty(g.TargetSliceHandle, g.TargetSliceID)
		status := "active"
		if !g.Active {
			status = "revoked"
		}
		approvedBy := clibase.FirstNonEmpty(g.ApprovedBy, "-")
		approvedAt := clibase.FirstNonEmpty(g.ApprovedAt, "-")
		fmt.Fprintf(tw, "%s\t%s\tv%d\t%s\t%s\t%s\t%s\n",
			g.AutomationID,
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
