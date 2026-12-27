package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	gspaths "gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxAutomationFileBytes bounds a file a trigger reads through the API.
const maxAutomationFileBytes = 4 << 20

// TreeFiles reads files of a tree at canonical paths (/account/dir/file),
// for triggers (design/34_triggers.md).
type TreeFiles struct {
	Repository storage.RepositoryStore
	Objects    ObjectStore
}

func (t TreeFiles) ReadFile(ctx context.Context, rootTreeID, p string) ([]byte, error) {
	if t.Repository == nil || t.Objects == nil {
		return nil, fmt.Errorf("tree reader is not configured")
	}
	reader := newGitsliceTreeReader(t.Repository, t.Objects, maxAutomationFileBytes, "", automations.ErrNotFound)
	data, err := reader.ReadFile(ctx, rootTreeID, p)
	if errors.Is(err, gitslicecfg.ErrFileTooLarge) {
		return nil, fmt.Errorf("%s is larger than %d MiB", p, maxAutomationFileBytes>>20)
	}
	return data, err
}

// ListDir implements automations.DirLister so split automation files under
// .gitslice/automations/*.yaml are discovered alongside .gitslice/config.yaml.
func (t TreeFiles) ListDir(ctx context.Context, rootTreeID, dirPath string) ([]string, error) {
	if t.Repository == nil {
		return nil, fmt.Errorf("tree reader is not configured")
	}
	entries, err := t.Repository.ListDirectoryAtTree(ctx, rootTreeID, dirPath)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, automations.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Kind == "dir" || strings.TrimSpace(entry.Path) == "" {
			continue
		}
		out = append(out, entry.Path)
	}
	return out, nil
}

// AutomationService shows triggers and their runs, and runs them by hand.
type AutomationService struct {
	Auth        storage.AuthStore
	Agents      storage.AgentStore
	Changesets  storage.ChangesetStore
	Slices      storage.SliceStore
	Repository  storage.RepositoryStore
	Checks      storage.CheckStore
	Automations storage.AutomationStore
	Projectors  storage.ProjectorStore
	Tree        TreeFiles
	Engine      *automations.Engine
}

func (s *AutomationService) ready() error {
	if s == nil || s.Automations == nil || s.Engine == nil {
		return status.Error(codes.Unavailable, "automations are not enabled on this server")
	}
	return nil
}

func (s *AutomationService) runAuthorizer() svckit.RunAuthorizer {
	return svckit.RunAuthorizer{
		Auth:        s.Auth,
		Changesets:  s.Changesets,
		Slices:      s.Slices,
		Automations: s.Automations,
	}
}

// authorizeRun loads runID and evaluates centralized RunAccess capabilities for
// the caller in ctx.
func (s *AutomationService) authorizeRun(ctx context.Context, runID string) (*storage.AutomationRun, svckit.RunAccess, error) {
	if err := s.ready(); err != nil {
		return nil, svckit.RunAccess{}, err
	}
	subjectID := optionalSubject(ctx)
	run, err := s.Automations.GetAutomationRun(ctx, strings.TrimSpace(runID))
	if err != nil {
		return nil, svckit.RunAccess{}, grpcError(err)
	}
	access, err := s.runAuthorizer().AuthorizeAutomationRun(ctx, subjectID, *run)
	if err != nil {
		return nil, svckit.RunAccess{}, err
	}
	return run, access, nil
}

func (s *AutomationService) ListAutomations(ctx context.Context, req *corev1.ListAutomationsRequest) (*corev1.ListAutomationsResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	scope, err := s.resolveListScope(req)
	if err != nil {
		return nil, err
	}
	switch scope {
	case scopeAccountCatalog, scopeSliceRelated:
		return s.listAutomationsCatalog(ctx, req, scope)
	default:
		return s.listAutomationsLegacyOrFolder(ctx, req, scope)
	}
}

func (s *AutomationService) ListAutomationRuns(ctx context.Context, req *corev1.ListAutomationRunsRequest) (*corev1.ListAutomationRunsResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID := optionalSubject(ctx)
	limit := int(req.GetLimit())
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	beforeCreatedAt, beforeID, err := decodeRunsCursor(req.GetCursor())
	if err != nil {
		return nil, err
	}
	folder := strings.TrimSpace(req.GetFolder())
	if folder != "" {
		folder, err = gspaths.CanonicalPrefix(folder)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "folder: %v", err)
		}
	}
	account := strings.TrimSpace(req.GetAccount())
	if account == "" && folder != "" {
		account = strings.Split(strings.Trim(folder, "/"), "/")[0]
	}
	if account != "" && folder != "" {
		folderAcct := strings.Split(strings.Trim(folder, "/"), "/")[0]
		if !strings.EqualFold(account, folderAcct) {
			return nil, status.Errorf(codes.InvalidArgument, "folder %q does not belong to account %q", folder, account)
		}
	}

	filter := storage.AutomationRunFilter{
		Account:         account,
		AutomationID:    strings.TrimSpace(req.GetAutomationId()),
		ChangesetID:     strings.TrimSpace(req.GetChangesetId()),
		ParentRunID:     strings.TrimSpace(req.GetParentRunId()),
		Folder:          folder,
		EventKind:       strings.TrimSpace(req.GetEventKind()),
		Status:          strings.TrimSpace(req.GetStatus()),
		BeforeCreatedAt: beforeCreatedAt,
		BeforeID:        beforeID,
		Limit:           limit,
	}
	filterByFolder := false
	switch {
	case filter.ParentRunID != "":
		parent, access, err := s.authorizeRun(ctx, filter.ParentRunID)
		if err != nil {
			return nil, err
		}
		if !access.ViewDetails {
			return nil, status.Error(codes.PermissionDenied, "access denied to pipeline step details")
		}
		filter.ParentRunID = parent.ID
		filter.Account = parent.Account
	case filter.ChangesetID != "":
		cs, err := s.authorizedChangeset(ctx, subjectID, filter.ChangesetID, authz.ActionRead)
		if err != nil {
			return nil, err
		}
		filter.Account = cs.GetAuthoringSlice().GetAccount()
	case filter.Account != "":
		if accountErr := authorizeAccount(ctx, s.Auth, subjectID, filter.Account, authz.ActionRead); accountErr != nil {
			if subjectID == "" {
				return nil, accountErr
			}
			if filter.AutomationID != "" {
				autoFolder := automations.FolderOf(filter.Account, filter.AutomationID)
				if err := s.ensureAutomationFolderRunReadAccess(ctx, subjectID, filter.Account, autoFolder); err != nil {
					return nil, err
				}
			} else if filter.Folder != "" {
				if err := s.ensureAutomationFolderRunReadAccess(ctx, subjectID, filter.Account, filter.Folder); err != nil {
					return nil, err
				}
			} else {
				hasShared, err := s.hasSharedSliceInAccount(ctx, subjectID, filter.Account)
				if err != nil {
					return nil, err
				}
				if !hasShared {
					hasScoped, err := s.hasScopedSliceInAccount(ctx, subjectID, filter.Account)
					if err != nil {
						return nil, err
					}
					if !hasScoped {
						return nil, accountErr
					}
				}
				prefixes, err := s.authorizedRunFolderPrefixes(ctx, subjectID, filter.Account)
				if err != nil {
					return nil, err
				}
				if len(prefixes) == 0 {
					return &corev1.ListAutomationRunsResponse{}, nil
				}
				filter.FolderPrefixes = prefixes
				filterByFolder = true
			}
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "pass an account, folder, or changeset")
	}

	if filter.ParentRunID != "" {
		runs, err := s.Automations.ListAutomationRuns(ctx, filter)
		if err != nil {
			return nil, grpcError(err)
		}
		out := &corev1.ListAutomationRunsResponse{}
		var diagCache *queuedDiagnosticCache
		for _, run := range runs {
			pb := automationRunProto(run)
			if run.Status == storage.AutomationRunQueued {
				if diagCache == nil {
					diagCache = newQueuedDiagnosticCache()
				}
				pb.QueueReason = diagnoseQueuedAutomationRun(ctx, subjectID, run, s.Agents, s.Slices, s.Automations, s.Engine, diagCache)
			}
			out.Runs = append(out.Runs, pb)
		}
		return out, nil
	}

	// Fetch limit+1 authorized runs (advancing the keyset cursor if any row is
	// filtered out by defense-in-depth folder checks) so pagination never
	// returns under-filled pages when older authorized runs exist.
	allowedFolders := map[string]bool{}
	var (
		diagCache *queuedDiagnosticCache
		selected  []storage.AutomationRun
		hasMore   bool
		curTS     = filter.BeforeCreatedAt
		curID     = filter.BeforeID
	)
	batchLimit := limit + 1
	if batchLimit > 200 {
		batchLimit = 200
	}
	for {
		batchFilter := filter
		batchFilter.BeforeCreatedAt = curTS
		batchFilter.BeforeID = curID
		batchFilter.Limit = batchLimit
		runs, err := s.Automations.ListAutomationRuns(ctx, batchFilter)
		if err != nil {
			return nil, grpcError(err)
		}
		if len(runs) == 0 {
			break
		}
		for _, run := range runs {
			curTS = run.CreatedAt
			curID = run.ID
			if filterByFolder {
				allowed, cached := allowedFolders[run.Folder]
				if !cached {
					allowed = s.ensureAutomationFolderRunReadAccess(ctx, subjectID, run.Account, run.Folder) == nil
					allowedFolders[run.Folder] = allowed
				}
				if !allowed {
					continue
				}
			}
			if len(selected) == limit {
				hasMore = true
				break
			}
			selected = append(selected, run)
		}
		if hasMore || len(runs) < batchLimit {
			break
		}
	}

	out := &corev1.ListAutomationRunsResponse{}
	for _, run := range selected {
		pb := automationRunProto(run)
		viewDetails := true
		if filter.ChangesetID != "" {
			allowed, cached := allowedFolders[run.Folder]
			if !cached {
				allowed = s.ensureAutomationFolderAccess(ctx, subjectID, run.Account, run.Folder, authz.ActionRead) == nil
				allowedFolders[run.Folder] = allowed
			}
			viewDetails = allowed
		}
		if !viewDetails {
			pb = svckit.RedactAutomationRunSummary(pb)
		} else if run.Status == storage.AutomationRunQueued {
			if diagCache == nil {
				diagCache = newQueuedDiagnosticCache()
			}
			pb.QueueReason = diagnoseQueuedAutomationRun(ctx, subjectID, run, s.Agents, s.Slices, s.Automations, s.Engine, diagCache)
		}
		out.Runs = append(out.Runs, pb)
	}
	if hasMore && len(selected) == limit {
		last := selected[limit-1]
		out.NextCursor = encodeRunsCursor(last.CreatedAt, last.ID)
	}
	return out, nil
}

func (s *AutomationService) GetAutomationRun(ctx context.Context, req *corev1.GetAutomationRunRequest) (*corev1.AutomationRun, error) {
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	if !access.ViewSummary {
		return nil, status.Error(codes.PermissionDenied, "access denied to automation run")
	}
	pb := automationRunProto(*run)
	if !access.ViewDetails {
		return svckit.RedactAutomationRunSummary(pb), nil
	}
	if run.Status == storage.AutomationRunQueued {
		pb.QueueReason = diagnoseQueuedAutomationRun(ctx, optionalSubject(ctx), *run, s.Agents, s.Slices, s.Automations, s.Engine, nil)
	}
	if run.Action == automations.ActionSteps {
		if children, cerr := s.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
			ParentRunID: run.ID,
			Limit:       automations.MaxSteps + 5,
		}); cerr == nil {
			pb.PipelineSteps = automations.PipelineStepsProto(*run, children)
		}
	}
	return pb, nil
}

func (s *AutomationService) ListAutomationRunLogs(ctx context.Context, req *corev1.ListAutomationRunLogsRequest) (*corev1.ListAutomationRunLogsResponse, error) {
	if _, err := requireSubject(ctx); err != nil {
		return nil, err
	}
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	if !access.ReadLogs {
		return nil, status.Error(codes.PermissionDenied, "access denied to automation run logs")
	}
	logs, err := s.Automations.ListAutomationRunLogs(ctx, run.ID, req.GetAfterSeq(), 1000)
	if err != nil {
		return nil, grpcError(err)
	}
	out := &corev1.ListAutomationRunLogsResponse{}
	for _, log := range logs {
		out.Logs = append(out.Logs, &corev1.AutomationRunLog{Seq: log.Seq, Stream: log.Stream, Chunk: log.Chunk, CreatedAt: formatTime(log.CreatedAt)})
	}
	if len(out.Logs) == 0 && s.Checks != nil && run.ChangesetID != "" && run.PatchsetID != "" {
		// Never blindly fall back from automation_run_logs to linked check_run_logs
		// when after_seq > 0 if this automation run owns rows in automation_run_logs:
		// an empty page after after_seq simply means the caller is caught up.
		ownsAutoLogs := false
		if req.GetAfterSeq() > 0 {
			if existing, aerr := s.Automations.ListAutomationRunLogs(ctx, run.ID, 0, 1); aerr == nil && len(existing) > 0 {
				ownsAutoLogs = true
			}
		}
		if !ownsAutoLogs {
			if checkRuns, cerr := s.Checks.ListCheckRuns(ctx, run.ChangesetID, run.PatchsetID); cerr == nil {
				var latest *corev1.CheckRun
				for _, cr := range checkRuns {
					if cr.GetAutomationRunId() != run.ID {
						continue
					}
					if latest == nil || cr.GetAttempt() >= latest.GetAttempt() {
						latest = cr
					}
				}
				if latest != nil {
					if cl, lerr := s.Checks.ListCheckRunLogs(ctx, latest.GetId(), req.GetAfterSeq()); lerr == nil {
						for _, chunk := range cl {
							streamName := chunk.GetStream()
							if streamName != "stderr" {
								streamName = "stdout"
							}
							out.Logs = append(out.Logs, &corev1.AutomationRunLog{
								Seq:       chunk.GetSeq(),
								Stream:    streamName,
								Chunk:     chunk.GetChunk(),
								CreatedAt: chunk.GetCreatedAt(),
							})
						}
					}
				}
			}
		}
	}
	return out, nil
}

func (s *AutomationService) RunAutomation(ctx context.Context, req *corev1.RunAutomationRequest) (*corev1.AutomationRun, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	account := strings.TrimSpace(req.GetAccount())
	automationID := strings.TrimSpace(req.GetAutomationId())
	if account == "" || automationID == "" {
		return nil, status.Error(codes.InvalidArgument, "account and automation_id are required")
	}
	ref, err := resolveAccountTargetRef(ctx, s.Auth, account, req.GetRef())
	if err != nil {
		return nil, err
	}
	folder := automations.FolderOf(account, automationID)
	if err := s.ensureAutomationFolderAccess(ctx, subjectID, account, folder, authz.ActionUseSecrets); err != nil {
		return nil, err
	}
	// Fetch and authorize any referenced changeset ONCE before building the
	// immutable ManualRunPlan (eliminates TOCTOU double-resolution across
	// concurrent patchset updates).
	changesetID := strings.TrimSpace(req.GetChangesetId())
	if req.GetDefinitionFromChangeset() && changesetID == "" {
		return nil, status.Error(codes.InvalidArgument, "definition_from_changeset needs changeset_id")
	}
	var cs *corev1.Changeset
	if changesetID != "" {
		cs, err = s.authorizedChangeset(ctx, subjectID, changesetID, authz.ActionRead)
		if err != nil {
			return nil, err
		}
	}
	plan, err := s.Engine.PrepareManualRun(ctx, automations.ManualRunRequest{
		Account:                 account,
		AutomationID:            automationID,
		Ref:                     ref,
		ChangesetID:             changesetID,
		Changeset:               cs,
		DefinitionFromChangeset: req.GetDefinitionFromChangeset(),
		Inputs:                  req.GetInputs(),
	})
	if err != nil {
		if errors.Is(err, storage.ErrConflict) {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		return nil, grpcError(err)
	}
	if plan.IsPreview && plan.Capabilities.RequiresAdminForPreview() {
		// Unlanded definitions with secrets, reveal, self-hosted runners,
		// agent actions, templates, or daemon containers require account admin.
		if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
			return nil, status.Errorf(codes.PermissionDenied, "automation %s requires privileged execution capabilities (secrets, self-hosted runner, agent, or container daemon); only an account admin can run it from an unlanded changeset", automationID)
		}
	}
	if plan.Match.Folder != folder {
		if err := s.ensureAutomationFolderAccess(ctx, subjectID, account, plan.Match.Folder, authz.ActionUseSecrets); err != nil {
			return nil, err
		}
	}
	manualPolicy := plan.ResolvedAutomation.Manual
	if manualPolicy == nil {
		manualPolicy = plan.Match.Automation.Manual
	}
	if manualPolicy != nil && !manualPolicy.AllowsWriter() {
		if err := authorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionAdmin); err != nil {
			return nil, status.Errorf(codes.PermissionDenied, "automation %s requires an account admin to run manually", automationID)
		}
	}
	triggeredBy, triggeredByKind := s.resolveActor(ctx, subjectID)
	if manualPolicy != nil && manualPolicy.RequireHuman && triggeredByKind == "agent" {
		return nil, status.Errorf(codes.PermissionDenied, "automation %s requires a human actor to run manually", automationID)
	}
	envelope := map[string]any{"created_at": time.Now().UTC().Format(time.RFC3339)}
	if triggeredBy != "" {
		envelope["sender"] = map[string]any{"username": triggeredBy, "kind": triggeredByKind}
	}
	if plan.Changeset != nil {
		envelope["changeset"] = map[string]any{
			"id":          plan.Changeset.GetId(),
			"handle":      storage.ShortChangesetID(plan.Changeset.GetId()),
			"title":       plan.Changeset.GetTitle(),
			"status":      plan.Changeset.GetStatus(),
			"target_ref":  plan.Changeset.GetTargetRef(),
			"patchset_id": plan.PatchsetID,
			"commit_id":   plan.CommitID,
		}
	}
	if plan.IsPreview && plan.PreviewPatchsetID != "" {
		envelope["definition"] = map[string]any{
			"changeset_id": plan.PreviewChangesetID,
			"patchset_id":  plan.PreviewPatchsetID,
			"preview":      true,
		}
	}
	body, _ := json.Marshal(envelope)
	run, err := s.Engine.EnqueueManualRun(ctx, plan, subjectID, triggeredBy, triggeredByKind, body)
	if err != nil {
		return nil, grpcError(err)
	}
	return automationRunProto(*run), nil
}

func (s *AutomationService) resolveActor(ctx context.Context, subjectID string) (string, string) {
	kind := "human"
	if strings.HasPrefix(subjectID, "agent_") {
		kind = "agent"
	}
	username := ""
	if s.Auth != nil {
		if subjects, err := s.Auth.SubjectsByIDs(ctx, []string{subjectID}); err == nil {
			if subj, ok := subjects[subjectID]; ok {
				if subj.Kind == "agent" {
					kind = "agent"
				} else if subj.Kind != "" {
					kind = "human"
				}
			}
		}
	}
	username = newSubjectDirectory(s.Auth).bestEffortUsername(ctx, subjectID)
	if username == "" {
		username = subjectID
	}
	return username, kind
}

func (s *AutomationService) RerunAutomationRun(ctx context.Context, req *corev1.RerunAutomationRunRequest) (*corev1.AutomationRun, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	if !access.Rerun {
		return nil, status.Error(codes.PermissionDenied, "access denied to rerun automation run")
	}
	if strings.TrimSpace(run.ParentRunID) != "" {
		return nil, status.Errorf(codes.FailedPrecondition, "cannot rerun pipeline step %s independently; rerun parent pipeline run %s instead", run.ID, run.ParentRunID)
	}
	var spec automations.RunSpec
	if len(run.Spec) > 0 {
		_ = json.Unmarshal(run.Spec, &spec)
	}
	triggeredBy, triggeredByKind := s.resolveActor(ctx, subjectID)

	// Reauthorize against current manual-role, human-only, and unlanded-preview
	// capability policies (enforcing both the stored run policy and any tighter
	// current landed policy).
	isPreview := automations.IsPreviewRun(*run, spec)
	requireAdmin := false
	requireHuman := false
	if spec.Automation.Manual != nil {
		if !spec.Automation.Manual.AllowsWriter() {
			requireAdmin = true
		}
		if spec.Automation.Manual.RequireHuman {
			requireHuman = true
		}
	}
	if !isPreview && s.Repository != nil {
		targetRef := strings.TrimSpace(run.TargetRef)
		if resolvedRef, rerr := resolveAccountTargetRef(ctx, s.Auth, run.Account, targetRef); rerr == nil && resolvedRef != "" {
			targetRef = resolvedRef
		}
		if head, herr := s.Repository.GetRef(ctx, targetRef); herr == nil && head != nil {
			if treeID, terr := s.Repository.RootTreeForCommit(ctx, head.GetCommitId()); terr == nil && treeID != "" {
				if matches, _, merr := automations.Resolve(ctx, s.Tree, treeID, automations.Event{
					Kind:    "",
					Account: run.Account,
					Ref:     targetRef,
					Only:    run.AutomationID,
				}); merr == nil && len(matches) > 0 && matches[0].Automation.Manual != nil {
					if !matches[0].Automation.Manual.AllowsWriter() {
						requireAdmin = true
					}
					if matches[0].Automation.Manual.RequireHuman {
						requireHuman = true
					}
				}
			}
		}
	}
	if isPreview {
		treeID := spec.DefinitionTree
		if treeID == "" && run.DefinitionCommitID != "" && s.Repository != nil {
			treeID, _ = s.Repository.RootTreeForCommit(ctx, run.DefinitionCommitID)
		}
		caps, cerr := s.Engine.EffectiveCapabilities(ctx, run.Account, run.DefinitionCommitID, treeID, spec.Automation, run.ChangesetID != "")
		if cerr != nil {
			return nil, grpcError(cerr)
		}
		if caps.RequiresAdminForPreview() {
			requireAdmin = true
		}
	}
	if requireAdmin {
		if err := authorizeAccount(ctx, s.Auth, subjectID, run.Account, authz.ActionAdmin); err != nil {
			return nil, status.Errorf(codes.PermissionDenied, "automation %s requires an account admin to rerun", run.AutomationID)
		}
	}
	if requireHuman && triggeredByKind == "agent" {
		return nil, status.Errorf(codes.PermissionDenied, "automation %s requires a human actor to rerun", run.AutomationID)
	}

	again, err := s.Engine.RerunWithActor(ctx, *run, automations.RerunOptions{
		ActorSubjectID:  subjectID,
		TriggeredBy:     triggeredBy,
		TriggeredByKind: triggeredByKind,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	return automationRunProto(*again), nil
}

func (s *AutomationService) CancelAutomationRun(ctx context.Context, req *corev1.CancelAutomationRunRequest) (*corev1.AutomationRun, error) {
	if _, err := requireSubject(ctx); err != nil {
		return nil, err
	}
	run, access, err := s.authorizeRun(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	if !access.Cancel {
		return nil, status.Error(codes.PermissionDenied, "access denied to cancel automation run")
	}
	canceled, err := s.Engine.Cancel(ctx, *run, "canceled by hand")
	if errors.Is(err, storage.ErrConflict) {
		return nil, status.Errorf(codes.FailedPrecondition, "run %s has already finished", run.ID)
	}
	if err != nil {
		return nil, grpcError(err)
	}
	return automationRunProto(*canceled), nil
}

func (s *AutomationService) ensureAutomationFolderAccess(ctx context.Context, subjectID, account, folder string, action authz.Action) error {
	return s.runAuthorizer().EnsureFolderAccess(ctx, subjectID, account, folder, action)
}

func (s *AutomationService) ensureAutomationFolderRunReadAccess(ctx context.Context, subjectID, account, folder string) error {
	return s.runAuthorizer().EnsureFolderRunReadAccess(ctx, subjectID, account, folder)
}

func (s *AutomationService) hasSharedSliceInAccount(ctx context.Context, subjectID, account string) (bool, error) {
	if subjectID == "" || s.Slices == nil {
		return false, nil
	}
	shared, err := s.Slices.ListShared(ctx, subjectID)
	if err != nil {
		return false, grpcError(err)
	}
	account = strings.TrimSpace(account)
	for _, entry := range shared {
		if entry.Slice != nil && strings.EqualFold(strings.TrimSpace(entry.Slice.GetRef().GetAccount()), account) {
			return true, nil
		}
	}
	return false, nil
}

// hasScopedSliceInAccount reports whether the caller's slice-scoped API key
// covers at least one readable slice in account, allowing ListAutomationRuns
// to filter account runs to folders covered by the token's granted slices.
func (s *AutomationService) hasScopedSliceInAccount(ctx context.Context, subjectID, account string) (bool, error) {
	if subjectID == "" || s.Slices == nil {
		return false, nil
	}
	principal, ok := authctx.PrincipalFrom(ctx)
	if !ok || !principal.HasSliceScope || len(principal.SliceIDs) == 0 {
		return false, nil
	}
	account = strings.TrimSpace(account)
	for _, sliceID := range principal.SliceIDs {
		slice, err := s.Slices.Get(ctx, sliceID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return false, grpcError(err)
		}
		if slice == nil || slice.GetRef() == nil || !strings.EqualFold(strings.TrimSpace(slice.GetRef().GetAccount()), account) {
			continue
		}
		need := authz.ActionRead
		if strings.EqualFold(strings.TrimSpace(slice.GetDefinition().GetVisibility()), "public") {
			need = authz.ActionUseSecrets
		}
		if authorize(ctx, s.Auth, subjectID, slice, need) == nil {
			return true, nil
		}
	}
	return false, nil
}

func (s *AutomationService) authorizedChangeset(ctx context.Context, subjectID, changesetID string, action authz.Action) (*corev1.Changeset, error) {
	cs, err := s.Changesets.Get(ctx, changesetID)
	if err != nil {
		return nil, grpcError(err)
	}
	if _, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, cs.GetAuthoringSlice(), action); err != nil {
		return nil, err
	}
	return cs, nil
}

func automationDefinitionProto(m automations.Match) *corev1.AutomationDefinition {
	t := m.Automation
	enabled := t.IsEnabled()
	origin := t.SourceOrigin
	if origin == "" {
		origin = automations.SourceOriginAutomations
	}
	out := &corev1.AutomationDefinition{
		Id: m.ID, Name: m.Name, Folder: m.Folder, ConfigFile: m.ConfigFile, SourceOrigin: origin,
		DisplayName: t.DisplayName, Description: t.Description, TargetSlice: t.Slice,
		Enabled: &enabled, Required: t.Required, RunsOn: automations.CollectRunsOn(t),
		On: t.On, Paths: t.Paths, Changes: t.Changes, Refs: t.Refs,
		Secrets: t.Secrets, Reveal: t.Reveal, Network: t.Network, Egress: t.Egress, Concurrency: t.Concurrency, TimeoutMs: t.Timeout.Milliseconds(),
		Retry: int32(t.Retry), Action: t.Action.Kind, Worker: t.Action.Worker, HasInputs: len(t.Inputs) > 0,
	}
	if t.Filter != nil {
		out.Filter = &corev1.AutomationEventFilter{
			Labels:     append([]string(nil), t.Filter.Labels...),
			Slices:     append([]string(nil), t.Filter.Slices...),
			ActorRoles: append([]string(nil), t.Filter.ActorRoles...),
		}
	}
	if t.Schedule != nil {
		out.Schedule = &corev1.AutomationScheduleInfo{
			Cron:     t.Schedule.Cron,
			Timezone: t.Schedule.Timezone,
		}
	}
	for _, check := range t.Checks {
		out.Checks = append(out.Checks, automations.CheckID(m.ID, check))
	}
	if t.Action.HTTP != nil {
		out.HttpUrl = t.Action.HTTP.URL
	}
	if t.Action.Bash != nil {
		b := t.Action.Bash
		out.Bash = &corev1.AutomationBashAction{
			Run: b.Run, Script: b.Script, Runtime: b.Runtime, Size: b.Size,
			Checkout: b.Checkout, Include: b.Include, WorkingDir: b.WorkingDir, Env: b.Env,
		}
	}
	if t.Action.Agent != nil {
		ag := t.Action.Agent
		out.Agent = &corev1.AutomationAgentAction{
			RunsOn:                append([]string(nil), ag.RunsOn...),
			Harness:               ag.Harness,
			Model:                 ag.Model,
			Slice:                 ag.Slice,
			Role:                  ag.Role,
			WritePaths:            append([]string(nil), ag.WritePaths...),
			MaxChangesets:         ag.MaxChangesets,
			MaxTurns:              ag.MaxTurns,
			Prompt:                ag.Prompt,
			PromptFile:            ag.PromptFile,
			AllowUntrustedTrigger: ag.AllowUntrustedEvent,
			Env:                   ag.Env,
		}
	}
	if t.Action.Uses != nil {
		out.Uses = &corev1.AutomationUsesAction{
			Ref:  t.Action.Uses.Ref,
			With: t.Action.Uses.With,
		}
	}
	if len(t.Action.Steps) > 0 {
		for _, step := range t.Action.Steps {
			sd := &corev1.AutomationStepDefinition{
				Id:        step.ID,
				Name:      step.Name,
				Condition: step.If,
				Action:    step.Action.Kind,
				Worker:    step.Action.Worker,
				TimeoutMs: step.Timeout.Milliseconds(),
			}
			if step.Action.Uses != nil {
				sd.Uses = &corev1.AutomationUsesAction{Ref: step.Action.Uses.Ref, With: step.Action.Uses.With}
			}
			if step.Action.Bash != nil {
				b := step.Action.Bash
				sd.Bash = &corev1.AutomationBashAction{
					Run: b.Run, Script: b.Script, Runtime: b.Runtime, Size: b.Size,
					Checkout: b.Checkout, Include: b.Include, WorkingDir: b.WorkingDir, Env: b.Env,
				}
			}
			if step.Action.HTTP != nil {
				sd.HttpUrl = step.Action.HTTP.URL
			}
			out.Steps = append(out.Steps, sd)
		}
	}
	if len(t.SecretBindings) > 0 {
		out.SecretBindings = t.SecretBindings
	}
	if t.Manual != nil {
		out.Manual = &corev1.AutomationManualPolicy{
			Roles: t.Manual.Roles, RequireHuman: t.Manual.RequireHuman, Confirm: t.Manual.Confirm,
		}
	}
	if len(t.Inputs) > 0 {
		names := make([]string, 0, len(t.Inputs))
		for name := range t.Inputs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			in := t.Inputs[name]
			out.Inputs = append(out.Inputs, &corev1.AutomationInputSpec{
				Name: name, Type: in.Type, Description: in.Description, Required: in.Required,
				DefaultValue: in.Default, Options: in.Options, Pattern: in.Pattern,
			})
		}
	}
	return out
}

func automationRunProto(run storage.AutomationRun) *corev1.AutomationRun {
	var spec automations.RunSpec
	if len(run.Spec) > 0 {
		_ = json.Unmarshal(run.Spec, &spec)
	}
	configFile := run.ConfigFile
	if configFile == "" {
		configFile = spec.ConfigFile
	}
	isPreview := automations.IsPreviewRun(run, spec)
	previewCS := run.PreviewChangesetID
	if previewCS == "" {
		previewCS = spec.PreviewChangesetID
	}
	previewPS := run.PreviewPatchsetID
	if previewPS == "" {
		previewPS = spec.PreviewPatchsetID
	}
	return &corev1.AutomationRun{
		Id: run.ID, Account: run.Account, AutomationId: run.AutomationID, Folder: run.Folder, Action: run.Action,
		EventId: run.EventID, EventKind: run.EventKind, TriggeredBy: run.TriggeredBy, TriggeredByKind: run.TriggeredByKind,
		Inputs: spec.Inputs, ChangesetId: run.ChangesetID, PatchsetId: run.PatchsetID,
		CommitId: run.CommitID, TargetRef: run.TargetRef, DefinitionCommitId: run.DefinitionCommitID,
		Status: run.Status, Attempt: int32(run.Attempt), MaxAttempts: int32(run.MaxAttempts), Error: run.Error,
		ResponseStatus: int32(run.ResponseStatus), CreatedAt: formatTime(run.CreatedAt), StartedAt: formatTime(run.StartedAt),
		FinishedAt: formatTime(run.FinishedAt), Deadline: formatTime(run.Deadline),
		DetailsUrl: run.DetailsURL,
		TemplateId: run.TemplateID, TemplateCommitId: run.TemplateCommitID,
		ParentRunId: run.ParentRunID, StepIndex: int32(run.StepIndex), StepId: run.StepID,
		Outputs: run.Outputs, Metrics: storage.NormalizeRunMetrics(run.Metrics),
		ConfigFile: configFile, RunnerDaemonId: run.RunnerDaemonID, RerunOf: run.RerunOf,
		IsPreview: isPreview, PreviewChangesetId: previewCS, PreviewPatchsetId: previewPS,
		TargetSliceId: run.TargetSliceID, TargetSliceHandle: run.TargetSliceHandle,
		TargetSliceVersion: run.TargetSliceVersion, CheckoutPrefixes: append([]string(nil), run.CheckoutPrefixes...),
		CheckoutScopeHash: run.CheckoutScopeHash, PinnedCommitId: run.PinnedCommitID,
	}
}
