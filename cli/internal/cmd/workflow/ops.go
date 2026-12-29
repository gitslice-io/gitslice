package workflow

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// ListOptions configures `gs workflow ls`.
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

// workflowFolder resolves a folder for workflow commands: canonical path,
// current workspace subfolder, or — when invoked from the workspace root of a
// single-path slice — that slice's included path.
func workflowFolder(app clibase.App, raw string) (string, error) {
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
		resolvedFolder, err = workflowFolder(app, rawFolder)
		if err != nil {
			return err
		}
	} else if !listOpts.hasCatalogFilter() {
		folder, err := workflowFolder(app, "")
		if err == nil {
			resolvedFolder = folder
		} else if isOutsideWorkspaceError(err) {
			defaultToCatalog = true
		} else {
			return err
		}
	}

	req := &corev1.ListWorkflowsRequest{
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
		req.IsCheckProducer = &v
	}
	if listOpts.Limit > 0 {
		req.PageSize = int32(listOpts.Limit)
	}

	var resp *corev1.ListWorkflowsResponse
	var effectiveScope, effectiveAccount, effectiveSlice, effectiveFolder string
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		switch {
		case listOpts.Slice != "":
			effectiveScope = "slice_related"
			req.Scope = effectiveScope
			sliceVal := listOpts.Slice
			var sliceAccount string
			isSlice := isSliceID(sliceVal)
			switch {
			case isSlice:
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
				acct, aerr := resolveWorkflowAccount(app, s, listOpts.Account)
				if aerr != nil {
					return aerr
				}
				req.Slice = acct + "/" + slug
				sliceAccount = acct
			}
			effectiveSlice = req.Slice
			if listOpts.Account != "" {
				acct, aerr := resolveWorkflowAccount(app, s, listOpts.Account)
				if aerr != nil {
					return aerr
				}
				req.Account = acct
			} else if sliceAccount != "" {
				req.Account = sliceAccount
			} else if isSlice {
				if acct, aerr := resolveWorkflowAccount(app, s, ""); aerr == nil {
					req.Account = acct
				}
			} else {
				acct, aerr := resolveWorkflowAccount(app, s, "")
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
			acct, aerr := resolveWorkflowAccount(app, s, acctInput)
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
		resp, err = s.Workflow().ListWorkflows(s.Ctx(), req)
		return WrapError(err)
	}); err != nil {
		return err
	}

	out := make([]WorkflowOutput, 0, len(resp.GetWorkflows()))
	for _, wf := range resp.GetWorkflows() {
		out = append(out, workflowDefToOutput(wf))
	}
	problems := make([]WorkflowProblemOutput, 0, len(resp.GetProblems()))
	for _, p := range resp.GetProblems() {
		problems = append(problems, WorkflowProblemOutput{
			Folder:  p.GetFolder(),
			File:    p.GetFile(),
			Name:    p.GetName(),
			Message: p.GetMessage(),
		})
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, WorkflowListOutput{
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
			Workflows:           out,
			Problems:            problems,
		})
	}
	if opts.Quiet {
		return nil
	}
	if len(out) == 0 && len(problems) == 0 {
		switch effectiveScope {
		case "slice_related":
			fmt.Fprintf(app.Stdout(), "no workflows found for slice %s\n", effectiveSlice)
		case "account_catalog":
			if effectiveFolder != "" {
				fmt.Fprintf(app.Stdout(), "no workflows found under %s\n", clibase.FormatDepotPath(effectiveFolder))
			} else {
				fmt.Fprintf(app.Stdout(), "no workflows found in account %s\n", effectiveAccount)
			}
		default:
			fmt.Fprintf(app.Stdout(), "no workflows apply at %s\n", effectiveFolder)
		}
		return nil
	}
	if len(out) > 0 {
		if effectiveScope == "account_catalog" || effectiveScope == "slice_related" {
			printWorkflowListTable(app, out, time.Now().UTC())
		} else {
			printFolderWorkflowList(app, out)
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

func runShow(app clibase.App, ctx context.Context, opts clibase.Options, target, rawAccount, rawRef string) error {
	target = strings.TrimSpace(target)
	if isRunTargetID(target) {
		var run *corev1.WorkflowRun
		var stepRuns []*corev1.WorkflowRun
		if err := app.WithSession(ctx, func(s clibase.Session) error {
			var err error
			run, err = s.Workflow().GetRun(s.Ctx(), &corev1.GetRunRequest{RunId: target})
			if err != nil {
				return WrapError(err)
			}
			if run.GetAction() == "steps" || len(run.GetPipelineSteps()) > 0 {
				stepRuns = listOrderedPipelineChildren(s, run.GetId())
			}
			return nil
		}); err != nil {
			return err
		}
		out := workflowRunToOutput(run)
		for _, sr := range stepRuns {
			out.Steps = append(out.Steps, workflowRunToOutput(sr))
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, out)
		}
		if opts.Quiet {
			return nil
		}
		printWorkflowRunDetails(app, out)
		return nil
	}

	return runShowWorkflowDef(app, ctx, opts, target, rawAccount, rawRef)
}

func runShowWorkflowDef(app clibase.App, ctx context.Context, opts clibase.Options, workflowID, rawAccount, rawRef string) error {
	var def *corev1.WorkflowDefinition
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		acct, err := resolveWorkflowAccount(app, s, rawAccount)
		if err != nil {
			return err
		}
		resolvedID, _ := resolveWorkflowIDAndDef(app, s, acct, workflowID, rawRef, false)
		def, err = s.Workflow().GetWorkflow(s.Ctx(), &corev1.GetWorkflowRequest{
			Account:        acct,
			WorkflowId:     resolvedID,
			Ref:            strings.TrimSpace(rawRef),
			IncludeLastRun: true,
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	out := workflowDefToOutput(def)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	if opts.Quiet {
		return nil
	}
	printWorkflowDetails(app, out)
	return nil
}

func isTemplateRefTarget(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "//") || strings.HasPrefix(s, "/") || strings.Contains(s, "@")
}

func runInspect(app clibase.App, ctx context.Context, opts clibase.Options, target, rawAccount, rawRef string) error {
	target = strings.TrimSpace(target)
	if !isTemplateRefTarget(target) {
		return runShowWorkflowDef(app, ctx, opts, target, rawAccount, rawRef)
	}
	var resp *corev1.InspectTemplateResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		callerAccount := strings.TrimSpace(rawAccount)
		if callerAccount != "" {
			var err error
			if callerAccount, err = resolveWorkflowAccount(app, s, callerAccount); err != nil {
				return err
			}
		} else if acc, err := resolveWorkflowAccount(app, s, ""); err == nil {
			callerAccount = acc
		}
		var err error
		resp, err = s.Workflow().InspectTemplate(s.Ctx(), &corev1.InspectTemplateRequest{
			Ref:           target,
			CallerAccount: callerAccount,
		})
		return WrapError(err)
	}); err != nil {
		return err
	}
	tpl := workflowDefToOutput(resp.GetTemplate())
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{
			"template":         tpl,
			"account":          resp.GetAccount(),
			"folder":           resp.GetFolder(),
			"commit_id":        resp.GetCommitId(),
			"resolved_ref":     resp.GetResolvedRef(),
			"available_tags":   resp.GetAvailableTags(),
			"revision_digest":  resp.GetRevisionDigest(),
			"authority_digest": resp.GetAuthorityDigest(),
			"transitive_pins":  resp.GetTransitivePins(),
		})
	}
	if opts.Quiet {
		return nil
	}
	printWorkflowTemplateInspect(app, resp, tpl)
	return nil
}

func listOrderedPipelineChildren(s clibase.Session, parentRunID string) []*corev1.WorkflowRun {
	if s == nil || strings.TrimSpace(parentRunID) == "" {
		return nil
	}
	resp, err := s.Workflow().ListRuns(s.Ctx(), &corev1.ListRunsRequest{
		ParentRunId:  parentRunID,
		IncludeSteps: true,
		Limit:        100,
	})
	if err != nil || resp == nil {
		return nil
	}
	runs := append([]*corev1.WorkflowRun(nil), resp.GetRuns()...)
	sort.Slice(runs, func(i, j int) bool {
		if runs[i].GetStepIndex() != runs[j].GetStepIndex() {
			return runs[i].GetStepIndex() < runs[j].GetStepIndex()
		}
		return runs[i].GetCreatedAt() < runs[j].GetCreatedAt()
	})
	return runs
}

func workflowFolderOf(account, workflowID string) string {
	id := strings.Trim(strings.TrimSpace(workflowID), "/")
	root := "/" + strings.Trim(account, "/")
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return root + "/" + id[:i]
	}
	return root
}

func resolveWorkflowAccount(app clibase.App, s clibase.Session, raw string) (string, error) {
	if strings.TrimSpace(raw) != "" {
		return s.ResolveAccount(raw)
	}
	if ws, err := app.ReadWorkspaceConfig(); err == nil && strings.TrimSpace(ws.Account) != "" {
		return clibase.NormalizeSlug(ws.Account, "account")
	}
	return s.ResolveAccount("")
}

func resolveWorkspaceWorkflowFolder(app clibase.App, account string) string {
	folder, err := workflowFolder(app, "")
	if err != nil {
		return ""
	}
	prefix := "/" + strings.Trim(account, "/")
	if folder == prefix || strings.HasPrefix(folder, prefix+"/") {
		return folder
	}
	return ""
}

func resolveWorkflowIDAndDef(app clibase.App, s clibase.Session, account, workflowID, ref string, fromChangeset bool) (string, *corev1.WorkflowDefinition) {
	workflowID = strings.Trim(strings.TrimSpace(workflowID), "/")
	if strings.Contains(workflowID, "/") {
		if fromChangeset {
			return workflowID, nil
		}
		return workflowID, lookupWorkflowDef(s, account, workflowID, ref)
	}
	folder := resolveWorkspaceWorkflowFolder(app, account)
	if folder == "" {
		if fromChangeset {
			return workflowID, nil
		}
		return workflowID, lookupWorkflowDef(s, account, workflowID, ref)
	}
	if !fromChangeset {
		resp, err := s.Workflow().ListWorkflows(s.Ctx(), &corev1.ListWorkflowsRequest{Path: folder, Ref: ref})
		if err == nil {
			var best *corev1.WorkflowDefinition
			for _, def := range resp.GetWorkflows() {
				if def.GetId() == workflowID || def.GetName() == workflowID {
					if best == nil || len(def.GetFolder()) > len(best.GetFolder()) {
						best = def
					}
				}
			}
			if best != nil {
				return best.GetId(), best
			}
		}
		return workflowID, nil
	}
	rel := strings.TrimPrefix(folder, "/"+strings.Trim(account, "/"))
	rel = strings.Trim(rel, "/")
	if rel != "" {
		return rel + "/" + workflowID, nil
	}
	return workflowID, nil
}

func lookupWorkflowDef(s clibase.Session, account, workflowID, ref string) *corev1.WorkflowDefinition {
	if def, err := s.Workflow().GetWorkflow(s.Ctx(), &corev1.GetWorkflowRequest{
		Account:    account,
		WorkflowId: workflowID,
		Ref:        ref,
	}); err == nil && def != nil {
		return def
	}
	folder := workflowFolderOf(account, workflowID)
	resp, err := s.Workflow().ListWorkflows(s.Ctx(), &corev1.ListWorkflowsRequest{Path: folder, Ref: ref})
	if err != nil {
		return nil
	}
	for _, def := range resp.GetWorkflows() {
		if def.GetId() == workflowID {
			return def
		}
	}
	return nil
}

func fullWorkflowChangesetID(s clibase.Session, handle string) (string, error) {
	cs, err := s.GetChangeset(strings.TrimSpace(handle))
	if err != nil {
		return "", WrapError(err)
	}
	return cs.Id, nil
}
