package auto

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// ListOptions configures `gs auto ls`.
type ListOptions struct {
	Ref             string
	All             bool
	Account         string
	Slice           string
	On              string
	Scheduled       bool
	Manual          bool
	Checks          bool
	Search          string
	IncludeDisabled bool
	Limit           int
}

func (o ListOptions) hasCatalogFilter() bool {
	return o.All ||
		strings.TrimSpace(o.Account) != "" ||
		strings.TrimSpace(o.Slice) != "" ||
		strings.TrimSpace(o.On) != "" ||
		o.Scheduled ||
		o.Manual ||
		o.Checks ||
		strings.TrimSpace(o.Search) != ""
}

func accountFromCanonicalPath(p string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(p), "/")
	if trimmed == "" {
		return ""
	}
	acct, _, _ := strings.Cut(trimmed, "/")
	return strings.TrimSpace(acct)
}

func isOutsideWorkspaceError(err error) bool {
	return clibase.IsUserErrorCode(err, "path_required") ||
		clibase.IsUserErrorCode(err, "not_in_workspace") ||
		errors.Is(err, workspace.ErrNotInWorkspace)
}

// automationFolder resolves a folder for automation commands: canonical path,
// current workspace subfolder, or — when invoked from the workspace root of a
// single-path slice — that slice's included path.
func automationFolder(app clibase.App, raw string) (string, error) {
	folder, err := clibase.WorkspaceFolder(app.Cwd(), raw)
	if err == nil {
		return folder, nil
	}
	if strings.TrimSpace(raw) == "" {
		if ws, werr := app.ReadWorkspaceConfig(); werr == nil && len(ws.IncludedPaths) == 1 {
			if canonical, perr := paths.CanonicalPrefix(ws.IncludedPaths[0]); perr == nil {
				return canonical, nil
			}
		}
	}
	return "", err
}

func runList(app clibase.App, ctx context.Context, opts clibase.Options, rawFolder string, listOpts ListOptions) error {
	if listOpts.Limit < 0 || listOpts.Limit > 200 {
		return clibase.UserError("invalid_argument", fmt.Sprintf("invalid --limit %d (must be between 1 and 200)", listOpts.Limit), "Pass a value between 1 and 200.")
	}
	rawFolder = strings.TrimSpace(rawFolder)
	listOpts.Account = strings.TrimSpace(listOpts.Account)
	listOpts.Slice = strings.TrimSpace(listOpts.Slice)
	listOpts.On = strings.TrimSpace(listOpts.On)
	listOpts.Search = strings.TrimSpace(listOpts.Search)
	listOpts.Ref = strings.TrimSpace(listOpts.Ref)

	var resolvedFolder string
	var defaultToCatalog bool
	if rawFolder != "" {
		var err error
		resolvedFolder, err = automationFolder(app, rawFolder)
		if err != nil {
			return err
		}
	} else if !listOpts.hasCatalogFilter() {
		folder, err := automationFolder(app, "")
		if err == nil {
			resolvedFolder = folder
		} else if isOutsideWorkspaceError(err) {
			defaultToCatalog = true
		} else {
			return err
		}
	}

	req := &corev1.ListAutomationsRequest{
		Ref:             listOpts.Ref,
		Trigger:         listOpts.On,
		Query:           listOpts.Search,
		IncludeDisabled: listOpts.IncludeDisabled,
	}
	if listOpts.Scheduled {
		v := true
		req.HasSchedule = &v
	}
	if listOpts.Manual {
		v := true
		req.HasManual = &v
	}
	if listOpts.Checks {
		v := true
		req.IsCheck = &v
	}
	if listOpts.Limit > 0 {
		req.PageSize = int32(listOpts.Limit)
	}

	var resp *corev1.ListAutomationsResponse
	var effectiveScope, effectiveAccount, effectiveSlice, effectiveFolder string
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		switch {
		case listOpts.Slice != "":
			effectiveScope = "slice_related"
			req.Scope = effectiveScope
			sliceVal := listOpts.Slice
			var sliceAccount string
			isSliceID := strings.HasPrefix(sliceVal, "sl_") || strings.HasPrefix(sliceVal, "slc_")
			switch {
			case isSliceID:
				req.Slice = sliceVal
			case strings.ContainsAny(sliceVal, "/:"):
				ref, perr := clibase.ParseSliceRef(sliceVal)
				if perr != nil {
					return perr
				}
				req.Slice = clibase.SliceRefLabel(ref)
				sliceAccount = ref.GetAccount()
			default:
				slug, serr := clibase.NormalizeSlug(sliceVal, "slice")
				if serr != nil {
					return serr
				}
				acct, aerr := resolveAutomationAccount(app, s, listOpts.Account)
				if aerr != nil {
					return aerr
				}
				req.Slice = acct + "/" + slug
				sliceAccount = acct
			}
			effectiveSlice = req.Slice
			if listOpts.Account != "" {
				acct, aerr := resolveAutomationAccount(app, s, listOpts.Account)
				if aerr != nil {
					return aerr
				}
				req.Account = acct
			} else if sliceAccount != "" {
				req.Account = sliceAccount
			} else if isSliceID {
				// Server resolves explicit slice IDs (sl_...) via Slices.Get without requiring an account.
				if acct, aerr := resolveAutomationAccount(app, s, ""); aerr == nil {
					req.Account = acct
				}
			} else {
				acct, aerr := resolveAutomationAccount(app, s, "")
				if aerr != nil {
					return aerr
				}
				req.Account = acct
			}
			effectiveAccount = req.Account
			if resolvedFolder != "" {
				req.FolderPrefix = resolvedFolder
				effectiveFolder = resolvedFolder
			}
		case listOpts.hasCatalogFilter() || defaultToCatalog:
			effectiveScope = "account_catalog"
			req.Scope = effectiveScope
			if resolvedFolder != "" {
				req.FolderPrefix = resolvedFolder
				effectiveFolder = resolvedFolder
			}
			acctInput := listOpts.Account
			if acctInput == "" && resolvedFolder != "" {
				acctInput = accountFromCanonicalPath(resolvedFolder)
			}
			acct, aerr := resolveAutomationAccount(app, s, acctInput)
			if aerr != nil {
				return aerr
			}
			req.Account = acct
			effectiveAccount = acct
		default:
			req.Path = resolvedFolder
			effectiveFolder = resolvedFolder
		}
		if req.PageSize == 0 && (effectiveScope == "account_catalog" || effectiveScope == "slice_related") {
			req.PageSize = 200
		}

		var err error
		resp, err = s.Automation().ListAutomations(s.Ctx(), req)
		return WrapError(err)
	}); err != nil {
		return err
	}

	out := make([]AutomationOutput, 0, len(resp.GetAutomations()))
	for _, t := range resp.GetAutomations() {
		out = append(out, automationDefToOutput(t))
	}
	problems := make([]AutomationProblemOutput, 0, len(resp.GetProblems()))
	for _, p := range resp.GetProblems() {
		problems = append(problems, AutomationProblemOutput{
			Folder:  p.GetFolder(),
			File:    p.GetFile(),
			Name:    p.GetName(),
			Message: p.GetMessage(),
		})
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, AutomationListOutput{
			Scope:               effectiveScope,
			Account:             effectiveAccount,
			Slice:               effectiveSlice,
			Folder:              effectiveFolder,
			Commit:              resp.GetCommitId(),
			SourceRef:           resp.GetSourceRef(),
			ProjectionCommitID:  resp.GetProjectionCommitId(),
			ProjectionStatus:    resp.GetProjectionStatus(),
			ProjectionUpdatedAt: resp.GetProjectionUpdatedAt(),
			NextCursor:          resp.GetNextCursor(),
			Automations:         out,
			Problems:            problems,
		})
	}
	if opts.Quiet {
		return nil
	}
	if len(out) == 0 && len(problems) == 0 {
		switch effectiveScope {
		case "slice_related":
			fmt.Fprintf(app.Stdout(), "no automations found for slice %s\n", effectiveSlice)
		case "account_catalog":
			if effectiveFolder != "" {
				fmt.Fprintf(app.Stdout(), "no automations found under %s\n", clibase.FormatDepotPath(effectiveFolder))
			} else {
				fmt.Fprintf(app.Stdout(), "no automations found in account %s\n", effectiveAccount)
			}
		default:
			fmt.Fprintf(app.Stdout(), "no automations apply at %s\n", effectiveFolder)
		}
		return nil
	}
	if len(out) > 0 {
		if effectiveScope == "account_catalog" || effectiveScope == "slice_related" {
			printAutomationListTable(app, out, time.Now().UTC())
		} else {
			printFolderAutomationList(app, out)
		}
		if resp.GetNextCursor() != "" {
			fmt.Fprintf(app.Stderr(), "showing %d workflow(s) (more available; narrow with --on/--slice/--search or raise --limit)\n", len(out))
		}
	}
	for _, p := range problems {
		fmt.Fprintf(app.Stderr(), "%s: %s\n", p.File, p.Message)
	}
	return nil
}

func runInspect(app clibase.App, ctx context.Context, opts clibase.Options, rawRef, rawAccount string) error {
	ref := strings.TrimSpace(rawRef)
	var resp *corev1.InspectAutomationTemplateResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		callerAccount := strings.TrimSpace(rawAccount)
		if callerAccount != "" {
			var err error
			if callerAccount, err = resolveAutomationAccount(app, s, callerAccount); err != nil {
				return err
			}
		} else if acc, err := resolveAutomationAccount(app, s, ""); err == nil {
			callerAccount = acc
		}
		var err error
		resp, err = s.Automation().InspectAutomationTemplate(s.Ctx(), &corev1.InspectAutomationTemplateRequest{
			Ref:           ref,
			CallerAccount: callerAccount,
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	tpl := automationDefToOutput(resp.GetTemplate())
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{
			"template":       tpl,
			"account":        resp.GetAccount(),
			"folder":         resp.GetFolder(),
			"commit_id":      resp.GetCommitId(),
			"resolved_ref":   resp.GetResolvedRef(),
			"available_tags": resp.GetAvailableTags(),
		})
	}
	if opts.Quiet {
		return nil
	}
	printAutomationTemplateInspect(app, resp, tpl)
	return nil
}

func automationFolderOf(account, automationID string) string {
	id := strings.Trim(strings.TrimSpace(automationID), "/")
	root := "/" + strings.Trim(account, "/")
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return root + "/" + id[:i]
	}
	return root
}

func resolveAutomationAccount(app clibase.App, s clibase.Session, raw string) (string, error) {
	if strings.TrimSpace(raw) != "" {
		return s.ResolveAccount(raw)
	}
	if ws, err := app.ReadWorkspaceConfig(); err == nil && strings.TrimSpace(ws.Account) != "" {
		return clibase.NormalizeSlug(ws.Account, "account")
	}
	return s.ResolveAccount("")
}

func resolveWorkspaceAutomationFolder(app clibase.App, account string) string {
	folder, err := automationFolder(app, "")
	if err != nil {
		return ""
	}
	prefix := "/" + strings.Trim(account, "/")
	if folder == prefix || strings.HasPrefix(folder, prefix+"/") {
		return folder
	}
	return ""
}

func resolveAutomationIDAndDef(app clibase.App, s clibase.Session, account, triggerID, ref string, fromChangeset bool) (string, *corev1.AutomationDefinition) {
	triggerID = strings.TrimSpace(triggerID)
	if strings.Contains(triggerID, "/") {
		if fromChangeset {
			return triggerID, nil
		}
		return triggerID, lookupAutomationDef(s, account, triggerID, ref)
	}
	folder := resolveWorkspaceAutomationFolder(app, account)
	if folder == "" {
		if fromChangeset {
			return triggerID, nil
		}
		return triggerID, lookupAutomationDef(s, account, triggerID, ref)
	}
	if !fromChangeset {
		resp, err := s.Automation().ListAutomations(s.Ctx(), &corev1.ListAutomationsRequest{Path: folder, Ref: ref})
		if err == nil {
			var best *corev1.AutomationDefinition
			for _, def := range resp.GetAutomations() {
				if def.GetId() == triggerID || def.GetName() == triggerID {
					if best == nil || len(def.GetFolder()) > len(best.GetFolder()) {
						best = def
					}
				}
			}
			if best != nil {
				return best.GetId(), best
			}
		}
		return triggerID, nil
	}
	rel := strings.TrimPrefix(folder, "/"+strings.Trim(account, "/"))
	rel = strings.Trim(rel, "/")
	if rel != "" {
		return rel + "/" + triggerID, nil
	}
	return triggerID, nil
}

func lookupAutomationDef(s clibase.Session, account, automationID, ref string) *corev1.AutomationDefinition {
	folder := automationFolderOf(account, automationID)
	resp, err := s.Automation().ListAutomations(s.Ctx(), &corev1.ListAutomationsRequest{Path: folder, Ref: ref})
	if err != nil {
		return nil
	}
	for _, def := range resp.GetAutomations() {
		if def.GetId() == automationID {
			return def
		}
	}
	return nil
}

// fullAutomationChangesetID turns a changeset handle into its id.
func fullAutomationChangesetID(s clibase.Session, handle string) (string, error) {
	cs, err := s.GetChangeset(strings.TrimSpace(handle))
	if err != nil {
		return "", WrapError(err)
	}
	return cs.Id, nil
}
