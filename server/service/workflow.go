package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/contracts/owners"
	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	manualIdempotencyTTL = 24 * time.Hour
	confirmTokenWindow   = 15 * time.Minute
)

// WorkflowService implements gitslice.core.v1.WorkflowService (all 14 RPCs).
type WorkflowService struct {
	Auth       storage.AuthStore
	Runners    storage.RunnerStore
	Changesets storage.ChangesetStore
	Slices     storage.SliceStore
	Repository storage.RepositoryStore
	Workflows  storage.WorkflowV2Store
	Projectors storage.ProjectorStore
	Engine     *WorkflowEngine
	Tree       TreeFiles
}

var _ corev1.WorkflowServiceServer = (*WorkflowService)(nil)

func (s *WorkflowService) ready() error {
	if s == nil || s.Workflows == nil {
		return status.Error(codes.Unavailable, "workflows are not enabled on this server")
	}
	return nil
}

func (s *WorkflowService) runAuthorizer() svckit.RunAuthorizer {
	return svckit.RunAuthorizer{
		Auth:       s.Auth,
		Changesets: s.Changesets,
		Slices:     s.Slices,
		Workflows:  s.Workflows,
	}
}

func (s *WorkflowService) ensureFolderRunReadAccess(ctx context.Context, subjectID, account, folder string) error {
	return s.runAuthorizer().EnsureFolderRunReadAccess(ctx, subjectID, account, folder)
}

func (s *WorkflowService) authorizeRun(ctx context.Context, runID string) (storage.WorkflowRunRecord, svckit.RunAccess, error) {
	if err := s.ready(); err != nil {
		return storage.WorkflowRunRecord{}, svckit.RunAccess{}, err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return storage.WorkflowRunRecord{}, svckit.RunAccess{}, status.Error(codes.InvalidArgument, "run_id is required")
	}
	run, err := s.Workflows.GetRun(ctx, runID)
	if err != nil {
		return storage.WorkflowRunRecord{}, svckit.RunAccess{}, grpcError(err)
	}
	subjectID := optionalSubject(ctx)
	access, err := s.runAuthorizer().AuthorizeWorkflowRun(ctx, subjectID, run)
	if err != nil {
		return storage.WorkflowRunRecord{}, svckit.RunAccess{}, err
	}
	return run, access, nil
}

func (s *WorkflowService) workflowAuthzTierAndActions(ctx context.Context, subjectID, account, folder string) (string, *corev1.AllowedActions) {
	actions := &corev1.AllowedActions{}
	if strings.TrimSpace(subjectID) == "" {
		return svckit.AuthzTierPublicMetadata, actions
	}
	isAdmin, _ := canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin)
	if isAdmin {
		actions.Trigger = true
		actions.Rerun = true
		actions.Cancel = true
		actions.OverrideCheck = true
		actions.ApproveCi = true
		actions.AllowSecrets = true
		actions.ManageGrants = true
		actions.ReadArtifacts = true
		actions.ReadLogs = true
		return svckit.AuthzTierAdminSecurity, actions
	}
	ra := s.runAuthorizer()
	if ra.EnsureFolderAccess(ctx, subjectID, account, folder, authz.ActionUseSecrets) == nil {
		actions.Trigger = true
		actions.Rerun = true
		actions.Cancel = true
		actions.ApproveCi = true
		actions.AllowSecrets = true
		actions.ReadArtifacts = true
		actions.ReadLogs = true
		return svckit.AuthzTierAuthorizedDetails, actions
	}
	if ra.EnsureFolderAccess(ctx, subjectID, account, folder, authz.ActionRead) == nil {
		actions.ReadArtifacts = true
		actions.ReadLogs = true
		return svckit.AuthzTierAuthorizedDetails, actions
	}
	return svckit.AuthzTierPublicMetadata, actions
}

// GetFolderPolicy returns the effective folder policy at a canonical folder:
// nearest owners config, governing checks, merge policy, file schema rules,
// and effective secrets (tiered authz).
func (s *WorkflowService) GetFolderPolicy(ctx context.Context, req *corev1.GetFolderPolicyRequest) (*corev1.FolderPolicyResponse, error) {
	if s == nil || s.Repository == nil || s.Tree.Objects == nil {
		return nil, status.Error(codes.Unavailable, "folder policy inspection is not configured on this server")
	}
	subjectID := optionalSubject(ctx)
	folder, err := gspaths.CanonicalPrefix(strings.TrimSpace(req.GetPath()))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "path: %v", err)
	}
	account := strings.Split(strings.Trim(folder, "/"), "/")[0]
	if err := s.runAuthorizer().EnsureFolderAccess(ctx, subjectID, account, folder, authz.ActionRead); err != nil {
		return nil, err
	}
	ref, err := resolveAccountTargetRef(ctx, s.Auth, account, req.GetRef())
	if err != nil {
		return nil, err
	}
	head, err := s.Repository.GetRef(ctx, ref)
	if err != nil {
		return nil, grpcError(err)
	}
	tree, err := s.Repository.RootTreeForCommit(ctx, head.GetCommitId())
	if err != nil {
		return nil, grpcError(err)
	}

	out := &corev1.FolderPolicyResponse{
		Folder:   folder,
		Account:  account,
		CommitId: head.GetCommitId(),
		Ref:      ref,
	}

	spine := gitslicecfg.FolderSpine(account, folder+"/_")
	cfgReader := newGitsliceTreeReader(s.Repository, s.Tree.Objects, maxWorkflowFileBytes, "", workflowspec.ErrNotFound)

	type spineConfig struct {
		dir  string
		path string
		data []byte
	}
	var spineConfigs []spineConfig
	for _, dir := range spine {
		unifiedPath := gitslicecfg.ConfigPathForDir(dir, gitslicecfg.UnifiedConfigPath)
		data, exists, readErr := cfgReader.ReadConfig(ctx, tree, unifiedPath)
		if readErr != nil {
			return nil, grpcError(readErr)
		}
		if exists {
			spineConfigs = append(spineConfigs, spineConfig{dir: dir, path: unifiedPath, data: data})
		}
	}

	// 1. Nearest governing owners config (.gitslice/config.yaml).
	for _, sc := range spineConfigs {
		parsed, present, parseErr := owners.ParseConfig(sc.dir, sc.data)
		if parseErr != nil {
			out.Problems = append(out.Problems, &corev1.FolderPolicyProblem{
				Kind:    "owners",
				Folder:  sc.dir,
				File:    sc.path,
				Message: parseErr.Error(),
			})
			break
		}
		if present && parsed != nil {
			out.OwnerConfigPath = sc.path
			out.OwnerSourceFolder = sc.dir
			out.OwnerAgentApproval = folderAgentApprovalPolicyToProto(parsed.AgentApproval)
			out.OwnerRequireResolvedP0P1 = parsed.RequireResolvedP0P1
			out.OwnerBlockOnChangesRequested = parsed.BlockOnChangesRequested
			for _, rule := range parsed.Rules {
				out.OwnerRules = append(out.OwnerRules, &corev1.FolderOwnerRule{
					Paths:                       append([]string(nil), rule.Paths...),
					Owners:                      append([]string(nil), rule.Owners...),
					Require:                     int32(rule.Require),
					RequireHuman:                int32(rule.RequireHuman),
					RequireHumanReviewForAgents: rule.RequireHumanReviewForAgents,
					AgentApproval:               folderAgentApprovalPolicyToProto(rule.AgentApproval),
					RequireResolvedP0P1:         rule.RequireResolvedP0P1,
					BlockOnChangesRequested:     rule.BlockOnChangesRequested,
				})
			}
			break
		}
	}

	// 2. Nearest governing merge policy (.gitslice/config.yaml).
	mergeRulesFound := false
	for _, sc := range spineConfigs {
		parsed, present, parseErr := mergerules.ParseConfigForRead(sc.dir, sc.data)
		if parseErr != nil {
			out.Problems = append(out.Problems, &corev1.FolderPolicyProblem{
				Kind:    "merge",
				Folder:  sc.dir,
				File:    sc.path,
				Message: parseErr.Error(),
			})
			break
		}
		if !present || parsed == nil {
			continue
		}
		if out.MergeOnSubmit == nil && parsed.MergeOnSubmit != nil {
			v := *parsed.MergeOnSubmit
			out.MergeOnSubmit = &v
			if out.MergeConfigPath == "" {
				out.MergeConfigPath = sc.path
				out.MergeSourceFolder = sc.dir
			}
		}
		if !mergeRulesFound && len(parsed.Rules) > 0 {
			mergeRulesFound = true
			out.MergeConfigPath = sc.path
			out.MergeSourceFolder = sc.dir
			for _, rule := range parsed.Rules {
				out.MergeRules = append(out.MergeRules, &corev1.FolderMergeRule{
					Paths:               append([]string(nil), rule.Paths...),
					Strategy:            string(rule.Strategy),
					Recheck:             append([]string(nil), rule.Recheck...),
					Check:               rule.Check,
					Command:             rule.Command,
					RecheckOnBaseChange: rule.RecheckOnBaseChange,
				})
			}
		}
		if mergeRulesFound && out.MergeOnSubmit != nil {
			break
		}
	}

	// 3. Nearest governing file schema rules (.gitslice/config.yaml).
	for _, sc := range spineConfigs {
		parsed, present, parseErr := fileschema.ParseUnifiedConfigForRead(sc.data)
		if parseErr != nil {
			out.Problems = append(out.Problems, &corev1.FolderPolicyProblem{
				Kind:    "schemas",
				Folder:  sc.dir,
				File:    sc.path,
				Message: parseErr.Error(),
			})
			break
		}
		if present && parsed != nil && len(parsed.Rules) > 0 {
			out.SchemaConfigPath = sc.path
			out.SchemaSourceFolder = sc.dir
			for _, rule := range parsed.Rules {
				out.SchemaRules = append(out.SchemaRules, &corev1.FolderSchemaRule{
					Paths:             append([]string(nil), rule.Paths...),
					Schema:            rule.Schema,
					FrontmatterSchema: rule.FrontmatterSchema,
				})
			}
			break
		}
	}

	// 4. Governing checks along ancestor spine (.gitslice/config.yaml & .gitslice/workflows/*.yaml).
	cleanFolder := strings.TrimRight(folder, "/")
	for _, dir := range spine {
		cf, loadErr := workflowspec.LoadFolder(ctx, s.Tree, tree, account, dir, workflowspec.ErrNotFound)
		if loadErr != nil {
			out.Problems = append(out.Problems, &corev1.FolderPolicyProblem{
				Kind:    "workflows",
				Folder:  dir,
				File:    dir + "/.gitslice/config.yaml",
				Message: loadErr.Error(),
			})
			continue
		}
		if cf == nil {
			continue
		}
		for _, prob := range cf.Problems {
			out.Problems = append(out.Problems, &corev1.FolderPolicyProblem{
				Kind:    "workflows",
				Folder:  prob.Folder,
				File:    prob.File,
				Message: prob.Message,
			})
		}
		isInherited := strings.TrimRight(dir, "/") != cleanFolder
		names := make([]string, 0, len(cf.Workflows))
		for k := range cf.Workflows {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			wf := cf.Workflows[name]
			if len(wf.Checks) == 0 {
				continue
			}
			cKeys := make([]string, 0, len(wf.Checks))
			for ck := range wf.Checks {
				cKeys = append(cKeys, ck)
			}
			sort.Strings(cKeys)
			inheritedFrom := ""
			if isInherited {
				inheritedFrom = dir
			}
			var wfPaths []string
			for _, tr := range wf.Triggers {
				wfPaths = append(wfPaths, tr.Paths...)
			}
			for _, ck := range cKeys {
				chk := wf.Checks[ck]
				mode := string(chk.ProducerMode)
				if chk.ProducerMode == workflowspec.ProducerStep && chk.ProducerStepID != "" {
					mode = "steps." + chk.ProducerStepID
				}
				out.Checks = append(out.Checks, &corev1.FolderCheckDefinition{
					CheckKey:           chk.Key,
					Name:               chk.LocalName,
					Folder:             wf.Folder,
					ConfigPath:         wf.ConfigFile,
					ProducerWorkflowId: wf.ID,
					ProducerMode:       mode,
					Paths:              append([]string(nil), wfPaths...),
					Required:           chk.Required,
					LocalCi:            string(chk.LocalCI),
					InheritedFrom:      inheritedFrom,
				})
			}
		}
	}

	// 5. Effective folder secrets (authorized by role).
	if s.Slices != nil && subjectID != "" {
		isAdmin, adminErr := canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin)
		if adminErr != nil {
			return nil, adminErr
		}
		canSeeSecretNames := isAdmin || s.runAuthorizer().EnsureFolderAccess(ctx, subjectID, account, folder, authz.ActionUseSecrets) == nil
		if canSeeSecretNames {
			out.CanViewSecrets = true
			out.CanManageSecrets = isAdmin
			allSecrets, secErr := s.Slices.ListSecrets(ctx, account)
			if secErr != nil {
				return nil, grpcError(secErr)
			}
			type effSecret struct {
				sec          storage.Secret
				sourceFolder string
			}
			byName := map[string]effSecret{}
			for _, sec := range allSecrets {
				at, ok := storage.SecretAppliesAt(sec.Paths, folder)
				if !ok {
					continue
				}
				if prev, exists := byName[sec.Name]; !exists || len(at) > len(prev.sourceFolder) {
					byName[sec.Name] = effSecret{sec: sec, sourceFolder: at}
				}
			}
			sNames := make([]string, 0, len(byName))
			for n := range byName {
				sNames = append(sNames, n)
			}
			sort.Strings(sNames)
			for _, n := range sNames {
				eff := byName[n]
				entry := &corev1.FolderSecretEntry{Name: n}
				if isAdmin {
					entry.SecretId = eff.sec.ID
					entry.SourceFolder = eff.sourceFolder
					entry.Paths = append([]string(nil), eff.sec.Paths...)
				}
				out.Secrets = append(out.Secrets, entry)
			}
		}
	}
	return out, nil
}

// ListWorkflows lists projected workflow definitions filtered by scope, folder, slice, or predicates.
func (s *WorkflowService) ListWorkflows(ctx context.Context, req *corev1.ListWorkflowsRequest) (*corev1.ListWorkflowsResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID := optionalSubject(ctx)
	account := strings.TrimSpace(req.GetAccount())
	folderPrefix := strings.TrimSpace(req.GetFolderPrefix())
	exactFolder := ""
	targetSliceID := ""

	if p := strings.TrimSpace(req.GetPath()); p != "" {
		canon, err := gspaths.CanonicalPrefix(p)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "path: %v", err)
		}
		if account == "" {
			account = strings.Split(strings.Trim(canon, "/"), "/")[0]
		}
		if req.GetScope() == "folder_defined" {
			exactFolder = canon
		} else if folderPrefix == "" {
			folderPrefix = canon
		}
	}
	if slArg := strings.TrimSpace(req.GetSlice()); slArg != "" && s.Slices != nil {
		if acct, slug, ok := model.SplitSliceHandle(slArg); ok {
			if account == "" {
				account = acct
			}
			if sl, err := s.Slices.Resolve(ctx, &corev1.SliceRef{Account: acct, Slice: slug}); err == nil && sl != nil {
				targetSliceID = sl.GetId()
			}
		} else if account != "" {
			if sl, err := s.Slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: slArg}); err == nil && sl != nil {
				targetSliceID = sl.GetId()
			}
		}
	}
	if account == "" {
		return nil, status.Error(codes.InvalidArgument, "account or path is required")
	}
	checkFolder := firstNonEmptyString(exactFolder, folderPrefix, "/"+account)
	if err := s.runAuthorizer().EnsureFolderAccess(ctx, subjectID, account, checkFolder, authz.ActionRead); err != nil {
		return nil, err
	}

	filter := storage.WorkflowCatalogFilter{
		AccountID:       account,
		TargetSliceID:   targetSliceID,
		FolderPrefix:    folderPrefix,
		ExactFolder:     exactFolder,
		EventKind:       strings.TrimSpace(req.GetTrigger()),
		HasSchedule:     req.HasSchedule,
		HasManual:       req.HasManual,
		IsCheckProducer: req.IsCheckProducer,
		Query:           strings.TrimSpace(req.GetQuery()),
		IncludeDisabled: req.GetIncludeDisabled(),
		Limit:           int(req.GetPageSize()),
		Cursor:          strings.TrimSpace(req.GetCursor()),
	}
	defs, probs, nextCursor, err := s.Workflows.ListWorkflowDefinitions(ctx, filter)
	if err != nil {
		return nil, grpcError(err)
	}

	out := &corev1.ListWorkflowsResponse{
		NextCursor: nextCursor,
	}
	for _, def := range defs {
		if err := s.runAuthorizer().EnsureFolderAccess(ctx, subjectID, def.AccountID, def.Folder, authz.ActionRead); err != nil {
			continue
		}
		var wf workflowspec.CompiledWorkflow
		var authDigest string
		if rev, rerr := s.Workflows.GetRevision(ctx, def.CurrentRevisionDigest); rerr == nil {
			_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
			authDigest = rev.AuthorityDigest
		}
		if wf.ID == "" {
			wf.ID = def.WorkflowID
			wf.LocalName = def.Name
			wf.Folder = def.Folder
			wf.Account = def.AccountID
			wf.ConfigFile = def.ConfigFile
			wf.Enabled = def.Enabled
		}
		tier, actions := s.workflowAuthzTierAndActions(ctx, subjectID, def.AccountID, def.Folder)
		pb := compiledWorkflowToProto(wf, def, tier, actions)
		pb.AuthorityDigest = authDigest
		if out.CommitId == "" && def.DefinitionCommit != "" {
			out.CommitId = def.DefinitionCommit
		}
		if out.SourceRef == "" && def.SourceRef != "" {
			out.SourceRef = def.SourceRef
		}
		out.Workflows = append(out.Workflows, pb)
	}
	for _, p := range probs {
		out.Problems = append(out.Problems, &corev1.WorkflowDefinitionProblem{
			Folder:  p.Folder,
			File:    p.ConfigFile,
			Name:    p.Name,
			Message: p.Message,
		})
	}
	return out, nil
}

// GetWorkflow returns one workflow definition with 4-tier authz projection and optional latest run summary.
func (s *WorkflowService) GetWorkflow(ctx context.Context, req *corev1.GetWorkflowRequest) (*corev1.WorkflowDefinition, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	workflowID := strings.TrimSpace(req.GetWorkflowId())
	if account == "" || workflowID == "" {
		return nil, status.Error(codes.InvalidArgument, "account and workflow_id are required")
	}
	def, err := s.Workflows.GetWorkflowDefinition(ctx, account, workflowID)
	if err != nil {
		return nil, grpcError(err)
	}
	subjectID := optionalSubject(ctx)
	if err := s.runAuthorizer().EnsureFolderAccess(ctx, subjectID, account, def.Folder, authz.ActionRead); err != nil {
		return nil, err
	}
	var wf workflowspec.CompiledWorkflow
	var authDigest string
	if rev, rerr := s.Workflows.GetRevision(ctx, def.CurrentRevisionDigest); rerr == nil {
		_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
		authDigest = rev.AuthorityDigest
	}
	if wf.ID == "" {
		wf.ID = def.WorkflowID
		wf.LocalName = def.Name
		wf.Folder = def.Folder
		wf.Account = def.AccountID
		wf.ConfigFile = def.ConfigFile
		wf.Enabled = def.Enabled
	}
	tier, actions := s.workflowAuthzTierAndActions(ctx, subjectID, account, def.Folder)
	pb := compiledWorkflowToProto(wf, def, tier, actions)
	pb.AuthorityDigest = authDigest
	if req.GetIncludeLastRun() {
		if runs, _, lerr := s.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
			AccountID:  account,
			WorkflowID: workflowID,
			Limit:      1,
		}); lerr == nil && len(runs) > 0 {
			isPreview := false
			if inv, ierr := s.Workflows.GetInvocation(ctx, runs[0].InvocationID); ierr == nil {
				isPreview = inv.IsPreview
			}
			pb.LastRun = workflowRunSummaryProto(runs[0], isPreview)
		}
	}
	return pb, nil
}

// ListRuns lists workflow runs applying all filters (including patchset_id & subject_id) BEFORE cursor pagination.
func (s *WorkflowService) ListRuns(ctx context.Context, req *corev1.ListRunsRequest) (*corev1.ListRunsResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID := optionalSubject(ctx)
	account := strings.TrimSpace(req.GetAccount())
	changesetID := strings.TrimSpace(req.GetChangesetId())
	if account == "" && changesetID == "" && strings.TrimSpace(req.GetSubjectId()) == "" && strings.TrimSpace(req.GetParentRunId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "account, changeset_id, subject_id, or parent_run_id is required")
	}

	runs, nextCursor, err := s.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		AccountID:    account,
		WorkflowID:   strings.TrimSpace(req.GetWorkflowId()),
		ChangesetID:  changesetID,
		PatchsetID:   strings.TrimSpace(req.GetPatchsetId()),
		SubjectID:    strings.TrimSpace(req.GetSubjectId()),
		ParentRunID:  strings.TrimSpace(req.GetParentRunId()),
		Folder:       strings.TrimSpace(req.GetFolder()),
		EventKind:    strings.TrimSpace(req.GetEventKind()),
		Phase:        strings.TrimSpace(req.GetPhase()),
		Conclusion:   strings.TrimSpace(req.GetConclusion()),
		IncludeSteps: req.GetIncludeSteps(),
		Limit:        int(req.GetLimit()),
		Cursor:       strings.TrimSpace(req.GetCursor()),
	})
	if err != nil {
		return nil, grpcError(err)
	}

	ra := s.runAuthorizer()
	authResults := ra.AuthorizeWorkflowRuns(ctx, subjectID, runs)
	type authorizedRunEntry struct {
		run    storage.WorkflowRunRecord
		access svckit.RunAccess
	}
	visible := make([]authorizedRunEntry, 0, len(runs))
	invIDs := make([]string, 0, len(runs))
	detailRunIDs := make([]string, 0, len(runs))
	rootDetailRunIDs := make([]string, 0, len(runs))
	runnerIDs := make([]string, 0, len(runs))
	for i, r := range runs {
		res := authResults[i]
		if res.Err != nil || !res.Access.ViewSummary {
			continue
		}
		visible = append(visible, authorizedRunEntry{run: r, access: res.Access})
		if r.InvocationID != "" {
			invIDs = append(invIDs, r.InvocationID)
		}
		if res.Access.ViewDetails {
			detailRunIDs = append(detailRunIDs, r.ID)
			if r.IsRoot {
				rootDetailRunIDs = append(rootDetailRunIDs, r.ID)
			}
			if r.AssignedRunnerID != "" {
				runnerIDs = append(runnerIDs, r.AssignedRunnerID)
			}
		}
	}

	out := &corev1.ListRunsResponse{NextCursor: nextCursor}
	if len(visible) == 0 {
		return out, nil
	}

	var invByID map[string]storage.WorkflowInvocationRecord
	if len(invIDs) > 0 {
		invByID, _ = s.Workflows.GetInvocationsByIDs(ctx, invIDs)
	}
	var outputsByRun map[string]map[string]string
	if len(detailRunIDs) > 0 {
		outputsByRun, _ = s.Workflows.ListRunOutputsByRunIDs(ctx, detailRunIDs)
	}
	var childrenByParent map[string][]storage.WorkflowRunRecord
	if len(rootDetailRunIDs) > 0 {
		childrenByParent, _ = s.Workflows.ListChildRunsByParentIDs(ctx, rootDetailRunIDs)
	}
	var runnersByID map[string]*corev1.Runner
	if len(runnerIDs) > 0 && s.Runners != nil {
		runnersByID, _ = s.Runners.GetRunnersByIDs(ctx, runnerIDs)
	}

	out.Runs = make([]*corev1.WorkflowRun, 0, len(visible))
	for _, entry := range visible {
		var invPtr *storage.WorkflowInvocationRecord
		if inv, ok := invByID[entry.run.InvocationID]; ok {
			invCopy := inv
			invPtr = &invCopy
		}
		var outputs map[string]string
		var children []storage.WorkflowRunRecord
		var runner *corev1.Runner
		if entry.access.ViewDetails {
			outputs = outputsByRun[entry.run.ID]
			if entry.run.IsRoot {
				children = childrenByParent[entry.run.ID]
			}
			if entry.run.AssignedRunnerID != "" {
				runner = runnersByID[entry.run.AssignedRunnerID]
			}
		}
		out.Runs = append(out.Runs, s.enrichRunProtoWithData(ctx, entry.run, entry.access, invPtr, outputs, children, runner))
	}
	return out, nil
}

// GetRun returns one unified WorkflowRun (root or child step) with authz redaction.
func (s *WorkflowService) GetRun(ctx context.Context, req *corev1.GetRunRequest) (*corev1.WorkflowRun, error) {
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	return s.enrichRunProto(ctx, run, access), nil
}

func (s *WorkflowService) enrichRunProto(ctx context.Context, run storage.WorkflowRunRecord, access svckit.RunAccess) *corev1.WorkflowRun {
	var invPtr *storage.WorkflowInvocationRecord
	if inv, err := s.Workflows.GetInvocation(ctx, run.InvocationID); err == nil {
		invPtr = &inv
	}
	var outputs map[string]string
	var children []storage.WorkflowRunRecord
	var runner *corev1.Runner
	if access.ViewDetails {
		outputs, _ = s.Workflows.ListRunOutputs(ctx, run.ID)
		if run.IsRoot {
			children, _ = s.Workflows.ListChildRuns(ctx, run.ID)
		}
		if run.AssignedRunnerID != "" && s.Runners != nil {
			if r, err := s.Runners.GetRunner(ctx, run.AssignedRunnerID); err == nil {
				runner = r
			}
		}
	}
	return s.enrichRunProtoWithData(ctx, run, access, invPtr, outputs, children, runner)
}

func (s *WorkflowService) enrichRunProtoWithData(
	ctx context.Context,
	run storage.WorkflowRunRecord,
	access svckit.RunAccess,
	invPtr *storage.WorkflowInvocationRecord,
	outputs map[string]string,
	children []storage.WorkflowRunRecord,
	runner *corev1.Runner,
) *corev1.WorkflowRun {
	pb := workflowRunRecordToProto(run, invPtr, outputs, children)
	pb.AuthzTier = access.AuthzTier
	pb.AllowedActions = access.AllowedActions()
	if !access.ViewDetails {
		return svckit.RedactWorkflowRunSummary(pb)
	}
	if runner != nil {
		pb.AssignedRunnerName = firstNonEmptyString(runner.GetDisplayName(), runner.GetName())
	}
	if pb.Phase == "queued" && pb.ExecutionTarget == "runner" && pb.QueueReason == "" {
		pb.QueueReason = s.computeQueuedRunDiagnostic(ctx, run, invPtr)
	}
	return pb
}

func (s *WorkflowService) computeQueuedRunDiagnostic(ctx context.Context, run storage.WorkflowRunRecord, inv *storage.WorkflowInvocationRecord) string {
	if s == nil || s.Runners == nil {
		return ""
	}
	var wf workflowspec.CompiledWorkflow
	if inv != nil && inv.RevisionDigest != "" && s.Workflows != nil {
		if rev, err := s.Workflows.GetRevision(ctx, inv.RevisionDigest); err == nil {
			_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
		}
	}
	var reqTags []string
	if wf.RunsOn != nil {
		reqTags = append(reqTags, wf.RunsOn.Labels...)
		reqTags = append(reqTags, wf.RunsOn.Targets...)
		if wf.RunsOn.OS != "" {
			reqTags = append(reqTags, wf.RunsOn.OS)
		}
		if wf.RunsOn.Arch != "" {
			reqTags = append(reqTags, wf.RunsOn.Arch)
		}
	}
	runsOnDesc := ""
	if len(reqTags) > 0 {
		runsOnDesc = " with runs_on [" + strings.Join(reqTags, ", ") + "]"
	}

	acctRunners := accountAssociatedRunners(ctx, run.AccountID, s.Runners, s.Slices)
	var ids []string
	for _, r := range acctRunners {
		if r != nil && !isEventsOnlyRunnerRuntime(r.GetRuntime()) {
			ids = append(ids, r.GetId())
		}
	}
	owners, _ := s.Runners.RunnerSubjects(ctx, ids)

	var matchingOnline, matchingOffline, mismatchOnline []string
	for _, r := range acctRunners {
		if r == nil || isEventsOnlyRunnerRuntime(r.GetRuntime()) {
			continue
		}
		label := firstNonEmptyString(r.GetName(), r.GetDisplayName(), r.GetId())
		online := strings.EqualFold(r.GetStatus(), "online") || strings.EqualFold(r.GetStatus(), "standby")
		if runnerMatchesWorkflowRun(r, owners[r.GetId()], run, wf) {
			if online {
				matchingOnline = append(matchingOnline, label)
			} else {
				matchingOffline = append(matchingOffline, label)
			}
		} else if online {
			mismatchOnline = append(mismatchOnline, label)
		}
	}
	if len(matchingOnline) > 0 {
		return fmt.Sprintf("waiting for an available matching runner (%s online)", strings.Join(matchingOnline, ", "))
	}
	if len(matchingOffline) > 0 {
		return fmt.Sprintf("matching runner(s) offline: %s", strings.Join(matchingOffline, ", "))
	}
	if len(mismatchOnline) > 0 {
		return fmt.Sprintf("no online runner listening for account %s%s (online without matching label: %s)", run.AccountID, runsOnDesc, strings.Join(mismatchOnline, ", "))
	}

	// Check if the caller owns online runners on another account and give an actionable enrollment hint.
	if subjectID := optionalSubject(ctx); subjectID != "" {
		if own, err := s.Runners.ListRunners(ctx, subjectID); err == nil {
			var otherDesc []string
			for _, r := range own {
				if r == nil || isEventsOnlyRunnerRuntime(r.GetRuntime()) {
					continue
				}
				if strings.EqualFold(r.GetAccount(), run.AccountID) {
					continue
				}
				if strings.EqualFold(r.GetStatus(), "online") || strings.EqualFold(r.GetStatus(), "standby") {
					otherDesc = append(otherDesc, fmt.Sprintf("%s (%s)", firstNonEmptyString(r.GetName(), r.GetId()), r.GetAccount()))
				}
			}
			if len(otherDesc) > 0 {
				return fmt.Sprintf("no online runner listening for account %s%s; found %s — run 'gs account set-runner %s <runner>' or expose it", run.AccountID, runsOnDesc, strings.Join(otherDesc, ", "), run.AccountID)
			}
		}
	}
	return fmt.Sprintf("no online runner listening for account %s%s — start a runner with 'gs runner start'", run.AccountID, runsOnDesc)
}

// ListRunLogs returns paginated durable logs for a run, including live window bounds.
func (s *WorkflowService) ListRunLogs(ctx context.Context, req *corev1.ListRunLogsRequest) (*corev1.ListRunLogsResponse, error) {
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	if !access.ReadLogs {
		return nil, status.Error(codes.PermissionDenied, "access denied to workflow run logs")
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	logs, minRetained, archivedSeq, hasMore, err := s.Workflows.ListRunLogs(ctx, run.ID, req.GetAfterSeq(), limit)
	if err != nil {
		return nil, grpcError(err)
	}
	out := &corev1.ListRunLogsResponse{
		MinRetainedSeq: minRetained,
		LogArchivedSeq: archivedSeq,
		HasMore:        hasMore,
		NextAfterSeq:   req.GetAfterSeq(),
	}
	for _, l := range logs {
		out.Logs = append(out.Logs, &corev1.WorkflowRunLog{
			Seq:            l.Seq,
			ExecutionEpoch: int32(l.ExecutionEpoch),
			Stream:         l.Stream,
			Chunk:          l.Chunk,
			CreatedAt:      formatTime(l.CreatedAt),
		})
		if l.Seq > out.NextAfterSeq {
			out.NextAfterSeq = l.Seq
		}
	}
	return out, nil
}

// ListRunArtifacts returns downloadable promoted artifacts filtered by RunAccess confidentiality rules.
func (s *WorkflowService) ListRunArtifacts(ctx context.Context, req *corev1.ListRunArtifactsRequest) (*corev1.ListRunArtifactsResponse, error) {
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	if !access.ReadArtifacts {
		return nil, status.Error(codes.PermissionDenied, "access denied to workflow run artifacts")
	}
	attempt := int(req.GetAttempt())
	if attempt <= 0 {
		attempt = run.Attempt
	}
	items, err := s.Workflows.ListRunArtifacts(ctx, run.ID, attempt, true)
	if err != nil {
		return nil, grpcError(err)
	}
	now := time.Now().UTC()
	out := &corev1.ListRunArtifactsResponse{}
	for _, item := range items {
		if !item.ExpiresAt.IsZero() && now.After(item.ExpiresAt) {
			continue
		}
		if item.Confidential && !access.ReadConfidentialArtifacts {
			continue
		}
		out.Artifacts = append(out.Artifacts, &corev1.WorkflowRunArtifact{
			Id:           item.ID,
			Name:         item.Name,
			Attempt:      int32(item.Attempt),
			SizeBytes:    item.SizeBytes,
			Sha256:       item.SHA256,
			ContentType:  "application/octet-stream",
			Confidential: item.Confidential,
			State:        item.State,
			CreatedAt:    formatTime(item.CreatedAt),
			ExpiresAt:    formatTime(item.ExpiresAt),
			DownloadUrl:  fmt.Sprintf("/v1/artifacts/%s/%d/%s", url.PathEscape(run.ID), item.Attempt, url.PathEscape(item.Name)),
		})
	}
	return out, nil
}

// TriggerWorkflow starts a manual workflow run with typed input validation,
// 24h idempotency_key deduplication, server-enforced require_human, and
// two-step confirm_token verification.
func (s *WorkflowService) TriggerWorkflow(ctx context.Context, req *corev1.TriggerWorkflowRequest) (*corev1.TriggerWorkflowResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if s.Engine == nil {
		return nil, status.Error(codes.Unavailable, "workflow engine is not configured")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	workflowID := strings.TrimSpace(req.GetWorkflowId())
	if account == "" || workflowID == "" {
		return nil, status.Error(codes.InvalidArgument, "account and workflow_id are required")
	}

	def, err := s.Workflows.GetWorkflowDefinition(ctx, account, workflowID)
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.runAuthorizer().EnsureFolderAccess(ctx, subjectID, account, def.Folder, authz.ActionUseSecrets); err != nil {
		return nil, err
	}
	rev, err := s.Workflows.GetRevision(ctx, def.CurrentRevisionDigest)
	if err != nil {
		return nil, grpcError(err)
	}
	var wf workflowspec.CompiledWorkflow
	if err := json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf); err != nil {
		return nil, status.Errorf(codes.Internal, "decode workflow revision: %v", err)
	}

	// Find manual trigger policy (if declared).
	var manualTr *workflowspec.TriggerSpec
	for i := range wf.Triggers {
		if wf.Triggers[i].Event == "manual" {
			manualTr = &wf.Triggers[i]
			break
		}
	}
	if manualTr == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "workflow %s does not declare an on: manual trigger", workflowID)
	}

	// Server-enforced require_human check (agents cannot trigger human-gated workflows).
	if manualTr.RequireHuman && s.Auth != nil {
		if subjs, serr := s.Auth.SubjectsByIDs(ctx, []string{subjectID}); serr == nil {
			if subj, ok := subjs[subjectID]; ok && strings.EqualFold(strings.TrimSpace(subj.Kind), "agent") {
				return nil, status.Errorf(codes.PermissionDenied, "workflow %s requires a human actor (require_human: true)", workflowID)
			}
		}
	}
	// Role policy check ("admin" vs "writer").
	if len(manualTr.ManualRoles) > 0 {
		adminOnly := true
		for _, r := range manualTr.ManualRoles {
			if strings.EqualFold(strings.TrimSpace(r), "writer") {
				adminOnly = false
			}
		}
		if adminOnly {
			if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
				return nil, status.Errorf(codes.PermissionDenied, "workflow %s manual trigger is restricted to account admins", workflowID)
			}
		}
	}

	// Authorize optional changeset_id and ensure it belongs to the target account.
	changesetID := strings.TrimSpace(req.GetChangesetId())
	if changesetID != "" {
		cs, cerr := s.runAuthorizer().AuthorizeChangeset(ctx, subjectID, changesetID, authz.ActionRead)
		if cerr != nil {
			return nil, cerr
		}
		if !strings.EqualFold(strings.TrimSpace(cs.GetAuthoringSlice().GetAccount()), account) {
			return nil, status.Errorf(codes.InvalidArgument, "changeset %s does not belong to account %s", changesetID, account)
		}
	}

	// Check 24h idempotency deduplication after authorization (M5).
	idemKey := strings.TrimSpace(req.GetIdempotencyKey())
	if idemKey != "" && !req.GetDryRun() {
		if existingRunID, found, err := s.Workflows.GetIdempotencyKey(ctx, account, "trigger:"+workflowID, idemKey); err == nil && found && existingRunID != "" {
			if existing, gerr := s.Workflows.GetRun(ctx, existingRunID); gerr == nil {
				access, aerr := s.runAuthorizer().AuthorizeWorkflowRun(ctx, subjectID, existing)
				if aerr != nil {
					return nil, aerr
				}
				return &corev1.TriggerWorkflowResponse{
					Run:          s.enrichRunProto(ctx, existing, access),
					Deduplicated: true,
				}, nil
			}
		}
	}

	// Validate typed inputs.
	resolvedInputs, err := validateManualInputs(wf.Inputs, req.GetInputs())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Two-step confirmation challenge (M5).
	confirmMsg := strings.TrimSpace(manualTr.Confirm)
	if confirmMsg != "" || req.GetDryRun() {
		expectedToken := s.signConfirmToken("trigger", account, workflowID, subjectID)
		if req.GetDryRun() || !hmac.Equal([]byte(strings.TrimSpace(req.GetConfirmToken())), []byte(expectedToken)) {
			if confirmMsg == "" {
				confirmMsg = fmt.Sprintf("Confirm triggering workflow %s on %s", workflowID, account)
			}
			return &corev1.TriggerWorkflowResponse{
				ConfirmationRequired: true,
				ConfirmToken:         expectedToken,
				ConfirmMessage:       confirmMsg,
			}, nil
		}
	}

	ref, err := resolveAccountTargetRef(ctx, s.Auth, account, req.GetRef())
	if err != nil {
		return nil, err
	}
	commitID := def.DefinitionCommit
	if s.Repository != nil {
		if head, herr := s.Repository.GetRef(ctx, ref); herr == nil && head != nil {
			commitID = head.GetCommitId()
		}
	}

	evID, _ := objectid.RandomID("wev")
	ev := storage.WorkflowEventRecord{
		ID:             evID,
		AccountID:      account,
		Kind:           "manual",
		RootEventID:    evID,
		TrustLevel:     "trusted",
		ActorSubjectID: subjectID,
		ChangesetID:    changesetID,
		CommitID:       commitID,
		TargetRef:      ref,
		PayloadJSON:    "{}",
		CreatedAt:      time.Now().UTC(),
	}
	effEventID, _, err := s.Workflows.IngestDeduplicatedEvent(ctx, ev, workflowID, "manual", "manual:"+evID, 24*time.Hour)
	if err != nil {
		return nil, grpcError(err)
	}
	ev.ID = effEventID

	isPreview := req.GetDefinitionFromChangeset()
	previewCS := ""
	if isPreview {
		previewCS = changesetID
	}
	run, err := s.Engine.LaunchWorkflowForEvent(ctx, wf, def, rev, ev, "", "", commitID, ref, resolvedInputs, isPreview, previewCS, "")
	if err != nil {
		return nil, grpcError(err)
	}
	if idemKey != "" {
		_, _, _ = s.Workflows.PutIdempotencyKey(ctx, account, "trigger:"+workflowID, idemKey, run.ID, manualIdempotencyTTL)
	}
	access, _ := s.runAuthorizer().AuthorizeWorkflowRun(ctx, subjectID, run)
	return &corev1.TriggerWorkflowResponse{
		Run: s.enrichRunProto(ctx, run, access),
	}, nil
}

// RerunRun creates a new attempt for a workflow invocation (whole root or single child step).
func (s *WorkflowService) RerunRun(ctx context.Context, req *corev1.RerunRunRequest) (*corev1.RerunRunResponse, error) {
	if s.Engine == nil {
		return nil, status.Error(codes.Unavailable, "workflow engine is not configured")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	if !access.Rerun {
		return nil, status.Error(codes.PermissionDenied, "permission denied to rerun workflow run")
	}
	if run.ChangesetID != "" && s.Changesets != nil {
		if cs, cerr := s.Changesets.Get(ctx, run.ChangesetID); cerr == nil && cs != nil && cs.GetStatus() != "draft" {
			return nil, status.Errorf(codes.FailedPrecondition, "cannot rerun workflow run for %s changeset", cs.GetStatus())
		}
	}

	idemKey := strings.TrimSpace(req.GetIdempotencyKey())
	if idemKey != "" && !req.GetDryRun() {
		if existingID, found, err := s.Workflows.GetIdempotencyKey(ctx, run.AccountID, "rerun:"+run.ID, idemKey); err == nil && found && existingID != "" {
			if existing, gerr := s.Workflows.GetRun(ctx, existingID); gerr == nil {
				return &corev1.RerunRunResponse{
					Run:          s.enrichRunProto(ctx, existing, access),
					Deduplicated: true,
				}, nil
			}
		}
	}

	if req.GetDryRun() {
		tok := s.signConfirmToken("rerun", run.AccountID, run.ID, subjectID)
		return &corev1.RerunRunResponse{
			ConfirmationRequired: true,
			ConfirmToken:         tok,
			ConfirmMessage:       fmt.Sprintf("Confirm rerunning %s (attempt %d)", run.WorkflowID, run.Attempt+1),
		}, nil
	}

	nextID, _ := objectid.RandomID("wrun")
	now := time.Now().UTC()
	var wf workflowspec.CompiledWorkflow
	inv, invErr := s.Workflows.GetInvocation(ctx, run.InvocationID)
	if invErr == nil {
		if rev, rerr := s.Workflows.GetRevision(ctx, inv.RevisionDigest); rerr == nil {
			_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
		}
	}
	deadline := queuedRunDeadline(now, workflowRunExecutionTimeout(wf, strings.TrimSpace(req.GetStepKey())))
	expectedRoot := run
	if strings.TrimSpace(req.GetStepKey()) == "" && invErr == nil && inv.CurrentRunID != "" && inv.CurrentRunID != run.ID {
		if cur, cerr := s.Workflows.GetRun(ctx, inv.CurrentRunID); cerr == nil {
			expectedRoot = cur
		}
	}
	nextRun := expectedRoot
	nextRun.ID = nextID
	nextRun.Attempt = expectedRoot.Attempt + 1
	nextRun.ExecutionEpoch = 1
	nextRun.RerunOf = expectedRoot.ID
	nextRun.SupersededByRunID = ""
	nextRun.Phase = "queued"
	nextRun.WaitingReason = ""
	nextRun.Conclusion = "none"
	nextRun.Reason = ""
	nextRun.ErrorMessage = ""
	nextRun.ResponseStatus = 0
	nextRun.QueueReason = ""
	nextRun.AssignedRunnerID = ""
	nextRun.StateJSON = ""
	nextRun.CallbackTokenHash = ""
	nextRun.ExitCode = nil
	nextRun.MetricsJSON = "{}"
	nextRun.DetailsURL = ""
	nextRun.LogObjectKey = ""
	nextRun.LogArchivedSeq = 0
	nextRun.MinRetainedSeq = 0
	nextRun.NextAttemptAt = nil
	nextRun.Deadline = &deadline
	nextRun.StartedAt = nil
	nextRun.FinishedAt = nil
	nextRun.CreatedAt = now
	nextRun.UpdatedAt = now
	nextRun.TriggeredBy = subjectID

	var created storage.WorkflowRunRecord
	if stepKey := strings.TrimSpace(req.GetStepKey()); stepKey != "" {
		children, err := s.Workflows.ListChildRuns(ctx, run.ID)
		if err != nil {
			return nil, grpcError(err)
		}
		var targetChild *storage.WorkflowRunRecord
		for i := range children {
			if children[i].StepKey == stepKey {
				cp := children[i]
				targetChild = &cp
			}
		}
		if targetChild == nil {
			return nil, status.Errorf(codes.NotFound, "step %q not found on run %s", stepKey, run.ID)
		}
		nextChild := *targetChild
		nextChild.ID = nextID
		nextChild.Attempt = targetChild.Attempt + 1
		nextChild.ExecutionEpoch = 1
		nextChild.RerunOf = targetChild.ID
		nextChild.SupersededByRunID = ""
		nextChild.Phase = "queued"
		nextChild.WaitingReason = ""
		nextChild.Conclusion = "none"
		nextChild.Reason = ""
		nextChild.ErrorMessage = ""
		nextChild.ResponseStatus = 0
		nextChild.QueueReason = ""
		nextChild.AssignedRunnerID = ""
		nextChild.StateJSON = ""
		nextChild.CallbackTokenHash = ""
		nextChild.ExitCode = nil
		nextChild.MetricsJSON = "{}"
		nextChild.DetailsURL = ""
		nextChild.LogObjectKey = ""
		nextChild.LogArchivedSeq = 0
		nextChild.MinRetainedSeq = 0
		nextChild.NextAttemptAt = nil
		nextChild.Deadline = &deadline
		nextChild.StartedAt = nil
		nextChild.FinishedAt = nil
		nextChild.CreatedAt = now
		nextChild.UpdatedAt = now
		created, err = s.Workflows.RetryChildStep(ctx, run.InvocationID, run.ID, targetChild.ID, nextChild, nextChild.Attempt)
		if err != nil {
			return nil, grpcError(err)
		}
	} else {
		nextRun.RootRunID = nextID
		created, err = s.Workflows.ReplaceRootRun(ctx, run.InvocationID, expectedRoot.ID, nextRun, true)
		if err != nil {
			return nil, grpcError(err)
		}
	}

	if idemKey != "" {
		_, _, _ = s.Workflows.PutIdempotencyKey(ctx, run.AccountID, "rerun:"+run.ID, idemKey, created.ID, manualIdempotencyTTL)
	}
	s.Engine.notifyRunUpdated(ctx, created)
	go func(r storage.WorkflowRunRecord) {
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.Engine.DispatchRun(dctx, r)
	}(created)
	return &corev1.RerunRunResponse{
		Run: s.enrichRunProto(ctx, created, access),
	}, nil
}

// CancelRun atomically cancels an active run tree, revokes leases and ephemeral BYOA keys.
func (s *WorkflowService) CancelRun(ctx context.Context, req *corev1.CancelRunRequest) (*corev1.CancelRunResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	if !access.Cancel {
		return nil, status.Error(codes.PermissionDenied, "permission denied to cancel workflow run")
	}
	if req.GetDryRun() {
		tok := s.signConfirmToken("cancel", run.AccountID, run.ID, subjectID)
		return &corev1.CancelRunResponse{
			ConfirmationRequired: true,
			ConfirmToken:         tok,
			ConfirmMessage:       fmt.Sprintf("Confirm canceling workflow run %s", run.ID),
		}, nil
	}
	reason := firstNonEmptyString(strings.TrimSpace(req.GetReason()), "canceled_by_user")
	canceledIDs, err := s.Workflows.CancelRunTree(ctx, run.ID, reason)
	if err != nil {
		return nil, grpcError(err)
	}
	for _, cid := range canceledIDs {
		if s.Engine != nil {
			s.Engine.notifyRunCanceled(ctx, run.AccountID, cid, reason)
			if canceledRun, gerr := s.Workflows.GetRun(ctx, cid); gerr == nil {
				s.Engine.revokeEphemeralAgentKeyForRun(ctx, canceledRun)
				s.Engine.notifyRunUpdated(ctx, canceledRun)
			}
		}
	}
	updated, err := s.Workflows.GetRun(ctx, run.ID)
	if err != nil {
		return nil, grpcError(err)
	}
	return &corev1.CancelRunResponse{
		Run: s.enrichRunProto(ctx, updated, access),
	}, nil
}

// InspectTemplate transitively resolves a reusable template ref (up to max depth 4)
// with per-hop authorization checks and pinned revision/authority digests.
func (s *WorkflowService) InspectTemplate(ctx context.Context, req *corev1.InspectTemplateRequest) (*corev1.InspectTemplateResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	ref, err := workflowspec.ParseUsesRef(req.GetRef())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.runAuthorizer().EnsureFolderAccess(ctx, subjectID, ref.Account, ref.Folder, authz.ActionRead); err != nil {
		return nil, err
	}
	callerAccount := strings.TrimSpace(req.GetCallerAccount())
	if callerAccount == "" && ref.Pin == "" {
		callerAccount = ref.Account
	}
	loader := &sliceTemplateLoader{
		Repository: s.Repository,
		Slices:     s.Slices,
		Auth:       s.Auth,
		Tree:       s.Tree,
	}
	// Permissive synthetic caller envelope so inspection succeeds while honoring transitive limits & per-hop authz.
	caller := workflowspec.CompiledWorkflow{
		Account:   callerAccount,
		Folder:    ref.Folder,
		Egress:    workflowspec.EgressDirect,
		TimeoutMS: int64(workflowspec.MaxWorkflowTimeout.Milliseconds()),
	}
	chain, err := workflowspec.ResolveTemplateChain(ctx, loader, caller, workflowspec.UsesSpec{Ref: ref})
	if err != nil {
		return nil, grpcError(err)
	}
	leaf := chain.Leaf
	wf := workflowspec.CompiledWorkflow{
		Account:      ref.Account,
		Folder:       ref.Folder,
		ID:           ref.ID,
		LocalName:    ref.Name,
		Name:         leaf.Name,
		Description:  leaf.Description,
		Enabled:      true,
		Inputs:       leaf.Inputs,
		Secrets:      leaf.Secrets,
		Reveal:       leaf.Reveal,
		Network:      leaf.Network,
		Egress:       leaf.Egress,
		Capabilities: leaf.Capabilities,
		TimeoutMS:    leaf.TimeoutMS,
		Retry:        leaf.Retry,
		RunsOn:       leaf.RunsOn,
		ExecutorKind: leaf.ExecutorKind,
		Bash:         leaf.Bash,
		Worker:       leaf.Worker,
		HTTP:         leaf.HTTP,
		Agent:        leaf.Agent,
		Uses:         leaf.Uses,
		TemplatePins: chain.Pins,
	}
	revDigest := workflowspec.ComputeRevisionDigest(&wf)
	wf.RevisionDigest = revDigest
	authDigest := computeWorkflowAuthorityDigest(&wf, "", 0, "")

	pins := make([]*corev1.TransitiveTemplatePin, 0, len(chain.Pins))
	var topCommit string
	for i, pin := range chain.Pins {
		if i == 0 {
			topCommit = pin.CommitID
		}
		pins = append(pins, &corev1.TransitiveTemplatePin{
			Ref:              pin.Ref,
			ResolvedCommitId: pin.CommitID,
			RevisionDigest:   pin.ContentHash,
			Depth:            int32(i + 1),
		})
	}
	tier, actions := s.workflowAuthzTierAndActions(ctx, subjectID, ref.Account, ref.Folder)
	sameAcct := strings.EqualFold(callerAccount, ref.Account)
	return &corev1.InspectTemplateResponse{
		Template: compiledWorkflowToProto(wf, storage.WorkflowDefinitionRecord{
			AccountID:             ref.Account,
			WorkflowID:            ref.ID,
			Name:                  ref.Name,
			Folder:                ref.Folder,
			DefinitionCommit:      topCommit,
			CurrentRevisionDigest: revDigest,
			Enabled:               true,
		}, tier, actions),
		Account:         ref.Account,
		Folder:          ref.Folder,
		CommitId:        topCommit,
		ResolvedRef:     firstNonEmptyString(ref.Pin, "live"),
		AvailableTags:   availableTemplateTags(ctx, s.Slices, ref.Account, ref.Folder, sameAcct),
		RevisionDigest:  revDigest,
		AuthorityDigest: authDigest,
		TransitivePins:  pins,
	}, nil
}

// ApproveSliceBinding records an account-admin grant pinned to exact slice version, checkout scope, and authority_digest (C9).
func (s *WorkflowService) ApproveSliceBinding(ctx context.Context, req *corev1.ApproveSliceBindingRequest) (*corev1.WorkflowSliceGrant, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	workflowID := strings.TrimSpace(req.GetWorkflowId())
	if account == "" || workflowID == "" {
		return nil, status.Error(codes.InvalidArgument, "account and workflow_id are required")
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
		return nil, status.Errorf(codes.PermissionDenied, "approving cross-folder slice bindings requires account admin access on %s", account)
	}

	def, defErr := s.Workflows.GetWorkflowDefinition(ctx, account, workflowID)
	definingFolder := folderOfWorkflowID(account, workflowID)
	var wf workflowspec.CompiledWorkflow
	if defErr == nil {
		definingFolder = def.Folder
		if rev, rerr := s.Workflows.GetRevision(ctx, def.CurrentRevisionDigest); rerr == nil {
			_ = json.Unmarshal([]byte(rev.CompiledSpecJSON), &wf)
		}
	}

	targetSliceArg := strings.TrimSpace(req.GetTargetSlice())
	if targetSliceArg == "" {
		targetSliceArg = firstNonEmptyString(def.TargetSliceHandle, wf.Slice)
	}
	if targetSliceArg == "" {
		return nil, status.Errorf(codes.InvalidArgument, "target_slice is required")
	}
	sl, err := s.resolveAccountSliceByHandleOrID(ctx, account, targetSliceArg)
	if err != nil {
		return nil, err
	}
	if sl.GetArchived() {
		return nil, status.Errorf(codes.FailedPrecondition, "target slice %s/%s is archived", sl.GetRef().GetAccount(), sl.GetRef().GetSlice())
	}
	prefixes, err := normalizeSliceCheckoutPrefixes(account, sl.GetDefinition().GetIncludedPaths())
	if err != nil {
		return nil, grpcError(err)
	}
	version := sl.GetDefinition().GetVersion()
	if version <= 0 {
		version = 1
	}
	scopeHash := computeCheckoutScopeHash(prefixes)
	if wf.ID == "" {
		wf.Account = account
		wf.Folder = definingFolder
		wf.ID = workflowID
	}
	authorityDigest := computeWorkflowAuthorityDigest(&wf, sl.GetId(), version, scopeHash)

	grant := storage.WorkflowSliceGrantRecord{
		AccountID:           account,
		WorkflowID:          workflowID,
		TargetSliceID:       sl.GetId(),
		TargetSliceVersion:  version,
		CheckoutScopeHash:   scopeHash,
		AuthorityDigest:     authorityDigest,
		DefiningFolder:      definingFolder,
		ApprovedBySubjectID: subjectID,
		ApprovedAt:          time.Now().UTC(),
	}
	if err := s.Workflows.GrantSliceBinding(ctx, grant); err != nil {
		return nil, grpcError(err)
	}
	return sliceGrantRecordToProto(grant, sl, prefixes), nil
}

// RevokeSliceBinding atomically revokes matching slice grants, active leases, active runs, and ephemeral BYOA keys (C9).
func (s *WorkflowService) RevokeSliceBinding(ctx context.Context, req *corev1.RevokeSliceBindingRequest) (*corev1.RevokeSliceBindingResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	workflowID := strings.TrimSpace(req.GetWorkflowId())
	if account == "" || workflowID == "" {
		return nil, status.Error(codes.InvalidArgument, "account and workflow_id are required")
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
		return nil, status.Errorf(codes.PermissionDenied, "revoking slice bindings requires account admin access on %s", account)
	}
	targetSliceID := ""
	if raw := strings.TrimSpace(req.GetTargetSlice()); raw != "" {
		sl, serr := s.resolveAccountSliceByHandleOrID(ctx, account, raw)
		if serr != nil {
			if status.Code(serr) == codes.NotFound && !strings.Contains(raw, "/") {
				targetSliceID = raw
			} else {
				return nil, serr
			}
		} else {
			targetSliceID = sl.GetId()
		}
	}
	revokedRunIDs, err := s.Workflows.RevokeSliceBinding(ctx, account, workflowID, targetSliceID, req.GetTargetSliceVersion(), strings.TrimSpace(req.GetCheckoutScopeHash()), strings.TrimSpace(req.GetAuthorityDigest()))
	if err != nil {
		return nil, grpcError(err)
	}
	for _, rid := range revokedRunIDs {
		if s.Engine != nil {
			s.Engine.notifyRunCanceled(ctx, account, rid, "grant_revoked")
			if r, gerr := s.Workflows.GetRun(ctx, rid); gerr == nil {
				s.Engine.revokeEphemeralAgentKeyForRun(ctx, r)
				s.Engine.notifyRunUpdated(ctx, r)
			}
		}
	}
	return &corev1.RevokeSliceBindingResponse{
		RevokedGrants: 1,
		CanceledRuns:  int32(len(revokedRunIDs)),
	}, nil
}

// ListSliceBindings lists cross-folder slice binding grants for an account.
func (s *WorkflowService) ListSliceBindings(ctx context.Context, req *corev1.ListSliceBindingsRequest) (*corev1.ListSliceBindingsResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	if account == "" {
		return nil, status.Error(codes.InvalidArgument, "account is required")
	}
	if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead); err != nil {
		return nil, err
	}
	targetSliceID := ""
	if raw := strings.TrimSpace(req.GetTargetSlice()); raw != "" {
		sl, serr := s.resolveAccountSliceByHandleOrID(ctx, account, raw)
		if serr != nil {
			return nil, serr
		}
		targetSliceID = sl.GetId()
	}
	grants, err := s.Workflows.ListSliceBindings(ctx, account, strings.TrimSpace(req.GetWorkflowId()), targetSliceID, req.GetIncludeRevoked())
	if err != nil {
		return nil, grpcError(err)
	}
	sliceCache := map[string]*corev1.Slice{}
	out := &corev1.ListSliceBindingsResponse{Grants: make([]*corev1.WorkflowSliceGrant, 0, len(grants))}
	for _, g := range grants {
		sl, cached := sliceCache[g.TargetSliceID]
		if !cached && s.Slices != nil && g.TargetSliceID != "" {
			if loaded, lerr := s.Slices.Get(ctx, g.TargetSliceID); lerr == nil {
				sl = loaded
			}
			sliceCache[g.TargetSliceID] = sl
		}
		var prefixes []string
		if sl != nil && sl.GetDefinition().GetVersion() == g.TargetSliceVersion {
			if norm, nerr := normalizeSliceCheckoutPrefixes(account, sl.GetDefinition().GetIncludedPaths()); nerr == nil && computeCheckoutScopeHash(norm) == g.CheckoutScopeHash {
				prefixes = norm
			}
		}
		out.Grants = append(out.Grants, sliceGrantRecordToProto(g, sl, prefixes))
	}
	return out, nil
}

func (s *WorkflowService) resolveAccountSliceByHandleOrID(ctx context.Context, account, raw string) (*corev1.Slice, error) {
	if s.Slices == nil {
		return nil, status.Error(codes.Unavailable, "slice store is not configured")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, status.Error(codes.InvalidArgument, "target_slice is required")
	}
	pctx := storage.WithPrimaryRead(ctx)
	var (
		sl  *corev1.Slice
		err error
	)
	if acct, slug, ok := model.SplitSliceHandle(raw); ok {
		if !strings.EqualFold(acct, account) {
			return nil, status.Errorf(codes.InvalidArgument, "target_slice %q belongs to account %q, not %q", raw, acct, account)
		}
		sl, err = s.Slices.Resolve(pctx, &corev1.SliceRef{Account: acct, Slice: slug})
	} else {
		sl, err = s.Slices.Get(pctx, raw)
		if errors.Is(err, storage.ErrNotFound) {
			sl, err = s.Slices.Resolve(pctx, &corev1.SliceRef{Account: account, Slice: raw})
		}
	}
	if err != nil {
		return nil, grpcError(err)
	}
	if sl == nil || sl.GetRef() == nil {
		return nil, status.Errorf(codes.NotFound, "target slice %q not found", raw)
	}
	if !strings.EqualFold(strings.TrimSpace(sl.GetRef().GetAccount()), account) {
		return nil, status.Errorf(codes.InvalidArgument, "target_slice %q belongs to account %q, not %q", raw, sl.GetRef().GetAccount(), account)
	}
	return sl, nil
}

func (s *WorkflowService) signConfirmToken(op, account, targetID, subjectID string) string {
	var key []byte
	if s.Engine != nil {
		key = s.Engine.TokenKey()
	}
	if len(key) == 0 {
		key = []byte("gitslice-confirm")
	}
	h := hmac.New(sha256.New, key)
	fmt.Fprintf(h, "confirm:%s:%s:%s:%s", op, account, targetID, subjectID)
	return "cf_" + hex.EncodeToString(h.Sum(nil))[:32]
}

func validateManualInputs(specs map[string]workflowspec.InputSpec, provided map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(specs))
	for name, spec := range specs {
		val, ok := provided[name]
		if !ok || strings.TrimSpace(val) == "" {
			if spec.HasDefault {
				val = spec.Default
				ok = true
			} else if spec.Required {
				return nil, fmt.Errorf("required input %q is missing", name)
			}
		}
		if !ok {
			continue
		}
		if len(val) > workflowspec.MaxInputValueBytes {
			return nil, fmt.Errorf("input %q exceeds max length", name)
		}
		switch spec.Type {
		case "boolean":
			if val != "true" && val != "false" {
				return nil, fmt.Errorf("input %q must be 'true' or 'false'", name)
			}
		case "number":
			if _, err := strconv.ParseFloat(val, 64); err != nil {
				return nil, fmt.Errorf("input %q must be a number", name)
			}
		case "choice":
			matched := false
			for _, opt := range spec.Options {
				if opt == val {
					matched = true
					break
				}
			}
			if !matched {
				return nil, fmt.Errorf("input %q must be one of %v", name, spec.Options)
			}
		}
		out[name] = val
	}
	return out, nil
}

// ServeUserArtifactHTTP serves GET /v1/artifacts/{run_id}/{attempt}/{name} (or /v1/artifacts/{run_id}/{name})
// strictly enforcing RunAccess.ReadArtifacts and ReadConfidentialArtifacts.
func (s *WorkflowService) ServeUserArtifactHTTP(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.Workflows == nil || s.Tree.Objects == nil {
		http.Error(w, "artifacts are not enabled on this server", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/v1/artifacts/")
	parts := strings.Split(trimmed, "/")
	var rawRunID, rawAttempt, rawName string
	switch len(parts) {
	case 2:
		rawRunID, rawName = parts[0], parts[1]
	case 3:
		rawRunID, rawAttempt, rawName = parts[0], parts[1], parts[2]
	default:
		http.NotFound(w, r)
		return
	}
	runID, err := url.PathUnescape(rawRunID)
	if err != nil || runID == "" {
		http.Error(w, "invalid run id", http.StatusBadRequest)
		return
	}
	name, err := url.PathUnescape(rawName)
	if err != nil || !artifactNamePattern.MatchString(name) {
		http.Error(w, "invalid artifact name", http.StatusBadRequest)
		return
	}
	run, access, err := s.authorizeRun(r.Context(), runID)
	if err != nil {
		writeArchiveError(w, err)
		return
	}
	if !access.ReadArtifacts {
		writeArchiveError(w, status.Error(codes.PermissionDenied, "access denied to workflow run artifacts"))
		return
	}
	attempt := run.Attempt
	if rawAttempt != "" {
		parsed, perr := strconv.Atoi(rawAttempt)
		if perr != nil || parsed <= 0 {
			http.Error(w, "invalid attempt", http.StatusBadRequest)
			return
		}
		attempt = parsed
	}
	art, err := s.Workflows.GetRunArtifact(r.Context(), run.ID, attempt, name)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "failed to load artifact", http.StatusInternalServerError)
		return
	}
	if art.State != "promoted" {
		http.NotFound(w, r)
		return
	}
	if art.Confidential && !access.ReadConfidentialArtifacts {
		writeArchiveError(w, status.Error(codes.PermissionDenied, "confidential artifact requires secret/writer access"))
		return
	}
	if !art.ExpiresAt.IsZero() && time.Now().UTC().After(art.ExpiresAt) {
		http.NotFound(w, r)
		return
	}
	rc, err := s.Tree.Objects.Get(r.Context(), workflowArtifactObjectKey(art.SHA256), 0, 0)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(art.SizeBytes, 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", art.Name))
	if art.SHA256 != "" {
		w.Header().Set("ETag", `"`+art.SHA256+`"`)
		w.Header().Set("X-Checksum-SHA256", art.SHA256)
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.Copy(w, rc)
	}
}

func folderAgentApprovalPolicyToProto(p *owners.AgentApprovalPolicy) *corev1.FolderAgentApprovalPolicy {
	if p == nil {
		return nil
	}
	return &corev1.FolderAgentApprovalPolicy{
		Require:                   int32(p.Require),
		ModelPolicy:               p.ModelPolicy,
		ModelFamilies:             append([]string(nil), p.ModelFamilies...),
		RequireTrustedAttestation: p.RequireTrustedAttestation,
	}
}
