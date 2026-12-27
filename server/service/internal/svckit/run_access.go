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

// RunAccess describes the centralized capability set granted to a caller for a
// specific automation run or linked check run.
//
// Invariant: a public changeset may trigger an automation defined in a private
// folder (for example /acme/ops or private account root /acme). Changeset
// visibility alone grants ViewSummary (name, status, timestamps) while keeping
// ViewDetails, ReadLogs, ReadArtifacts, Cancel, and Rerun false until the
// caller also has explicit access to the defining folder.
type RunAccess struct {
	ViewSummary   bool
	ViewDetails   bool
	ReadLogs      bool
	ReadArtifacts bool
	Cancel        bool
	Rerun         bool
}

// RunAuthorizer evaluates centralized RunAccess policies across RPCs, HTTP
// artifact downloads, check streams, and WatchEvents sessions.
type RunAuthorizer struct {
	Auth        storage.RoleLookupStore
	Changesets  storage.ChangesetStore
	Slices      storage.SliceStore
	Automations storage.AutomationStore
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

// EnsureFolderRunReadAccess authorizes reading non-changeset automation runs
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

// AuthorizeAutomationRun computes the caller's RunAccess capabilities for run.
// Returns a non-nil gRPC error when the caller has no access at all (ViewSummary == false).
func (a RunAuthorizer) AuthorizeAutomationRun(ctx context.Context, subjectID string, run storage.AutomationRun) (RunAccess, error) {
	if strings.TrimSpace(run.ChangesetID) != "" {
		if _, err := a.authorizeChangeset(ctx, subjectID, run.ChangesetID, authz.ActionRead); err != nil {
			return RunAccess{}, err
		}
		access := RunAccess{ViewSummary: true}
		if a.EnsureFolderAccess(ctx, subjectID, run.Account, run.Folder, authz.ActionRead) == nil {
			access.ViewDetails = true
			access.ReadLogs = true
			access.ReadArtifacts = true
			if strings.TrimSpace(subjectID) != "" {
				if _, cerr := a.authorizeChangeset(ctx, subjectID, run.ChangesetID, authz.ActionUseSecrets); cerr == nil &&
					a.EnsureFolderAccess(ctx, subjectID, run.Account, run.Folder, authz.ActionUseSecrets) == nil {
					access.Cancel = true
					access.Rerun = true
				}
			}
		}
		return access, nil
	}

	if err := a.EnsureFolderRunReadAccess(ctx, subjectID, run.Account, run.Folder); err != nil {
		return RunAccess{}, err
	}
	access := RunAccess{
		ViewSummary:   true,
		ViewDetails:   true,
		ReadLogs:      true,
		ReadArtifacts: true,
	}
	if strings.TrimSpace(subjectID) != "" && a.EnsureFolderAccess(ctx, subjectID, run.Account, run.Folder, authz.ActionUseSecrets) == nil {
		access.Cancel = true
		access.Rerun = true
	}
	return access, nil
}

// AuthorizeCheckRun computes the caller's RunAccess capabilities for a CheckRun.
// When the check run is linked to an AutomationRun, the parent automation run's
// folder-privacy policy governs ViewDetails and ReadLogs so public changeset
// viewers cannot read private-folder check logs or execution details.
func (a RunAuthorizer) AuthorizeCheckRun(ctx context.Context, subjectID string, cr *corev1.CheckRun) (RunAccess, error) {
	if cr == nil {
		return RunAccess{}, status.Error(codes.NotFound, "check run not found")
	}
	if autoRunID := strings.TrimSpace(cr.GetAutomationRunId()); autoRunID != "" && a.Automations != nil {
		autoRun, err := a.Automations.GetAutomationRun(ctx, autoRunID)
		if err == nil && autoRun != nil {
			access, aerr := a.AuthorizeAutomationRun(ctx, subjectID, *autoRun)
			if aerr != nil {
				return RunAccess{}, aerr
			}
			// Standalone CheckRun has no CancelCheckRun RPC; RerunCheck requires
			// review authority on the changeset in addition to folder visibility.
			access.Cancel = false
			if access.ViewDetails && strings.TrimSpace(subjectID) != "" {
				if _, rerr := a.authorizeChangeset(ctx, subjectID, cr.GetChangesetId(), authz.ActionReview); rerr == nil {
					access.Rerun = true
				}
			}
			return access, nil
		}
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return RunAccess{}, GRPCError(err)
		}
	}
	if _, err := a.authorizeChangeset(ctx, subjectID, cr.GetChangesetId(), authz.ActionRead); err != nil {
		return RunAccess{}, err
	}
	access := RunAccess{
		ViewSummary:   true,
		ViewDetails:   true,
		ReadLogs:      true,
		ReadArtifacts: true,
	}
	if strings.TrimSpace(subjectID) != "" {
		if _, err := a.authorizeChangeset(ctx, subjectID, cr.GetChangesetId(), authz.ActionReview); err == nil {
			access.Rerun = true
		}
	}
	return access, nil
}

// RedactAutomationRunSummary strips privileged execution details from pb when
// the caller only has ViewSummary (not ViewDetails), such as a public changeset
// reader observing an automation defined in a private folder.
func RedactAutomationRunSummary(pb *corev1.AutomationRun) *corev1.AutomationRun {
	if pb == nil {
		return nil
	}
	out := proto.Clone(pb).(*corev1.AutomationRun)
	out.Inputs = nil
	out.Outputs = nil
	out.Error = ""
	out.DetailsUrl = ""
	out.QueueReason = ""
	out.ConfigFile = ""
	out.RunnerDaemonId = ""
	out.TemplateId = ""
	out.TemplateCommitId = ""
	out.TriggeredBy = ""
	out.TriggeredByKind = ""
	out.Metrics = nil
	out.PipelineSteps = nil
	return out
}

// RedactCheckRunSummary strips privileged runner/execution details from cr when
// the caller only has ViewSummary (not ViewDetails).
func RedactCheckRunSummary(cr *corev1.CheckRun) *corev1.CheckRun {
	if cr == nil {
		return nil
	}
	out := proto.Clone(cr).(*corev1.CheckRun)
	out.DaemonId = ""
	out.DaemonName = ""
	out.DaemonOnline = false
	out.DaemonLastSeenAt = ""
	out.DetailsUrl = ""
	out.Summary = ""
	out.Annotations = nil
	out.Metrics = nil
	return out
}
