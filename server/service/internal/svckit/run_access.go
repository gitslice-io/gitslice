package svckit

import (
	"context"
	"errors"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// AuthzTier values match WorkflowDefinition.authz_tier and WorkflowRun.authz_tier (4-tier authz model).
const (
	AuthzTierPublicMetadata    = "public_metadata"
	AuthzTierAuthorizedDetails = "authorized_details"
	AuthzTierAdminSecurity     = "admin_security"
)

// RunAccess describes the centralized capability set granted to a caller for a
// specific WorkflowRun.
//
// Invariant: a public changeset may trigger a workflow defined in a private
// folder (for example /acme/ops or private account root /acme). Changeset
// visibility alone grants ViewSummary (name, phase, conclusion, timestamps)
// while keeping ViewDetails, ReadLogs, ReadArtifacts, Cancel, and Rerun false
// until the caller also has explicit access to the defining folder.
type RunAccess struct {
	ViewSummary               bool
	ViewDetails               bool
	ReadLogs                  bool
	ReadArtifacts             bool
	ReadConfidentialArtifacts bool
	Cancel                    bool
	Rerun                     bool
	AuthzTier                 string
}

// AllowedActions converts RunAccess into the server-computed proto AllowedActions projection.
func (r RunAccess) AllowedActions() *corev1.AllowedActions {
	return &corev1.AllowedActions{
		Rerun:         r.Rerun,
		Cancel:        r.Cancel,
		ReadArtifacts: r.ReadArtifacts,
		ReadLogs:      r.ReadLogs,
	}
}

// RunAuthorizer evaluates centralized RunAccess policies across RPCs, HTTP
// artifact downloads, and WatchEvents sessions.
type RunAuthorizer struct {
	Auth       storage.RoleLookupStore
	Changesets storage.ChangesetStore
	Slices     storage.SliceStore
	Workflows  storage.WorkflowV2Store
}

// EnsureFolderAccess checks whether subjectID can perform action on account or
// on any slice covering folder.
func (a RunAuthorizer) EnsureFolderAccess(ctx context.Context, subjectID, account, folder string, action authz.Action) error {
	folder = strings.TrimSpace(folder)
	if folder == "" {
		return AuthorizeAccount(ctx, a.Auth, subjectID, account, action)
	}
	accountErr := AuthorizeAccount(ctx, a.Auth, subjectID, account, action)
	if accountErr == nil {
		return nil
	}
	if a.Slices == nil {
		return accountErr
	}
	covering, err := a.Slices.CoveringIDsByPath(ctx, []string{folder})
	if err != nil {
		return GRPCError(err)
	}
	var archivedErr error
	for _, sliceID := range covering[folder] {
		slice, err := a.Slices.Get(ctx, sliceID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return GRPCError(err)
		}
		err = Authorize(ctx, a.Auth, subjectID, slice, action)
		if err == nil {
			return nil
		}
		if status.Code(err) == codes.FailedPrecondition && archivedErr == nil {
			archivedErr = err
		}
	}
	if archivedErr != nil {
		return archivedErr
	}
	return accountErr
}

// EnsureFolderRunReadAccess authorizes reading non-changeset workflow runs
// for folder: account readers pass directly, and shared slice members covering
// folder pass — requiring ActionUseSecrets (explicit writer/admin) on public
// slices so unshared outsiders cannot inspect manual, push, schedule, or tag
// runs just because a covering slice is public.
func (a RunAuthorizer) EnsureFolderRunReadAccess(ctx context.Context, subjectID, account, folder string) error {
	folder = strings.TrimSpace(folder)
	accountErr := AuthorizeAccount(ctx, a.Auth, subjectID, account, authz.ActionRead)
	if accountErr == nil {
		return nil
	}
	if folder == "" || subjectID == "" || a.Slices == nil {
		return accountErr
	}
	covering, err := a.Slices.CoveringIDsByPath(ctx, []string{folder})
	if err != nil {
		return GRPCError(err)
	}
	for _, sliceID := range covering[folder] {
		slice, err := a.Slices.Get(ctx, sliceID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return GRPCError(err)
		}
		need := authz.ActionRead
		if strings.EqualFold(strings.TrimSpace(slice.GetDefinition().GetVisibility()), "public") {
			need = authz.ActionUseSecrets
		}
		if err := Authorize(ctx, a.Auth, subjectID, slice, need); err == nil {
			return nil
		}
	}
	return accountErr
}

// AuthorizeChangeset loads changesetID and checks action on its authoring slice
// (falling back to retired slices for read access so historical runs stay visible).
func (a RunAuthorizer) AuthorizeChangeset(ctx context.Context, subjectID, changesetID string, action authz.Action) (*corev1.Changeset, error) {
	return a.authorizeChangeset(ctx, subjectID, changesetID, action)
}

// authorizeChangeset loads changesetID and checks action on its authoring slice
// (falling back to retired slices for read access so historical runs stay visible).
func (a RunAuthorizer) authorizeChangeset(ctx context.Context, subjectID, changesetID string, action authz.Action) (*corev1.Changeset, error) {
	if a.Changesets == nil || a.Slices == nil {
		return nil, status.Error(codes.Unavailable, "changeset authorization is unavailable")
	}
	cs, err := a.Changesets.Get(ctx, changesetID)
	if err != nil {
		return nil, GRPCError(err)
	}
	if cs.GetAuthoringSlice() == nil {
		return nil, status.Error(codes.FailedPrecondition, "changeset has no authoring slice")
	}
	slice, err := a.Slices.Resolve(ctx, cs.GetAuthoringSlice())
	if errors.Is(err, storage.ErrNotFound) && action == authz.ActionRead {
		slice, err = a.Slices.ResolveRetired(ctx, cs.GetAuthoringSlice())
	}
	if err != nil {
		return nil, GRPCError(err)
	}
	if err := Authorize(ctx, a.Auth, subjectID, slice, action); err != nil {
		return nil, err
	}
	return cs, nil
}

// AuthorizeWorkflowRun computes the caller's RunAccess capabilities for run.
// Returns a non-nil gRPC error when the caller has no access at all (ViewSummary == false).
func (a RunAuthorizer) AuthorizeWorkflowRun(ctx context.Context, subjectID string, run storage.WorkflowRunRecord) (RunAccess, error) {
	isAdmin := strings.TrimSpace(subjectID) != "" && AuthorizeAccount(ctx, a.Auth, subjectID, run.AccountID, authz.ActionAdmin) == nil
	if strings.TrimSpace(run.ChangesetID) != "" {
		if _, err := a.authorizeChangeset(ctx, subjectID, run.ChangesetID, authz.ActionRead); err != nil {
			return RunAccess{}, err
		}
		access := RunAccess{ViewSummary: true, AuthzTier: AuthzTierPublicMetadata}
		if a.EnsureFolderAccess(ctx, subjectID, run.AccountID, run.Folder, authz.ActionRead) == nil {
			access.ViewDetails = true
			access.ReadLogs = true
			access.ReadArtifacts = true
			access.AuthzTier = AuthzTierAuthorizedDetails
			if strings.TrimSpace(subjectID) != "" {
				if _, cerr := a.authorizeChangeset(ctx, subjectID, run.ChangesetID, authz.ActionUseSecrets); cerr == nil &&
					a.EnsureFolderAccess(ctx, subjectID, run.AccountID, run.Folder, authz.ActionUseSecrets) == nil {
					access.Cancel = true
					access.Rerun = true
					access.ReadConfidentialArtifacts = true
				}
			}
			if isAdmin {
				access.AuthzTier = AuthzTierAdminSecurity
				access.ReadConfidentialArtifacts = true
			}
		}
		return access, nil
	}

	if err := a.EnsureFolderRunReadAccess(ctx, subjectID, run.AccountID, run.Folder); err != nil {
		return RunAccess{}, err
	}
	access := RunAccess{
		ViewSummary:   true,
		ViewDetails:   true,
		ReadLogs:      true,
		ReadArtifacts: true,
		AuthzTier:     AuthzTierAuthorizedDetails,
	}
	if strings.TrimSpace(subjectID) != "" && a.EnsureFolderAccess(ctx, subjectID, run.AccountID, run.Folder, authz.ActionUseSecrets) == nil {
		access.Cancel = true
		access.Rerun = true
		access.ReadConfidentialArtifacts = true
	}
	if isAdmin {
		access.AuthzTier = AuthzTierAdminSecurity
		access.ReadConfidentialArtifacts = true
	}
	return access, nil
}

// RedactWorkflowRunSummary strips privileged execution details from pb when
// the caller only has ViewSummary (not ViewDetails), such as a public changeset
// reader observing a workflow defined in a private folder.
func RedactWorkflowRunSummary(pb *corev1.WorkflowRun) *corev1.WorkflowRun {
	if pb == nil {
		return nil
	}
	out := proto.Clone(pb).(*corev1.WorkflowRun)
	out.Inputs = nil
	out.Outputs = nil
	out.Error = ""
	out.DetailsUrl = ""
	out.QueueReason = ""
	out.ConfigFile = ""
	out.AssignedRunnerId = ""
	out.AssignedRunnerName = ""
	out.TemplateId = ""
	out.TemplateCommitId = ""
	out.TriggeredBy = ""
	out.TriggeredByKind = ""
	out.Metrics = nil
	out.PipelineSteps = nil
	out.CheckoutPrefixes = nil
	out.AuthzTier = AuthzTierPublicMetadata
	return out
}
