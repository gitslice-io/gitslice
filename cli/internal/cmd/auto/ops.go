package auto

import (
	"context"
	"fmt"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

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

func runList(app clibase.App, ctx context.Context, opts clibase.Options, rawFolder, ref string) error {
	folder, err := automationFolder(app, rawFolder)
	if err != nil {
		return err
	}
	var resp *corev1.ListAutomationsResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Automation().ListAutomations(s.Ctx(), &corev1.ListAutomationsRequest{Path: folder, Ref: ref})
		return WrapError(err)
	}); err != nil {
		return err
	}
	out := make([]AutomationOutput, 0, len(resp.Automations))
	for _, t := range resp.Automations {
		out = append(out, automationDefToOutput(t))
	}
	if opts.JSONOutput() {
		problems := make([]map[string]string, 0, len(resp.Problems))
		for _, p := range resp.Problems {
			problems = append(problems, map[string]string{"file": p.File, "message": p.Message})
		}
		return app.WriteJSONOutput(opts, map[string]any{"folder": folder, "commit": resp.CommitId, "automations": out, "problems": problems})
	}
	if opts.Quiet {
		return nil
	}
	if len(out) == 0 && len(resp.Problems) == 0 {
		fmt.Fprintf(app.Stdout(), "no automations apply at %s\n", folder)
		return nil
	}
	for _, t := range out {
		line := fmt.Sprintf("%s\ton %s\t%s %s", t.ID, strings.Join(t.On, ","), t.Action, automationActionSummary(t))
		if len(t.Paths) > 0 {
			line += "\tpaths " + strings.Join(t.Paths, ",")
		}
		if t.Action != "check" && len(t.Checks) > 0 {
			line += "\tchecks " + strings.Join(t.Checks, ",")
		}
		fmt.Fprintln(app.Stdout(), line)
	}
	for _, p := range resp.Problems {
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
