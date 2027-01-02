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

// RunAccessResult holds the per-run authorization outcome returned by
// RunAuthorizer.AuthorizeWorkflowRuns.
type RunAccessResult struct {
	Access RunAccess
	Err    error
}

// AuthorizeWorkflowRun computes the caller's RunAccess capabilities for run.
// Returns a non-nil gRPC error when the caller has no access at all (ViewSummary == false).
func (a RunAuthorizer) AuthorizeWorkflowRun(ctx context.Context, subjectID string, run storage.WorkflowRunRecord) (RunAccess, error) {
	res := a.AuthorizeWorkflowRuns(ctx, subjectID, []storage.WorkflowRunRecord{run})
	return res[0].Access, res[0].Err
}

// AuthorizeWorkflowRuns computes RunAccess for every run in runs while batching
// changeset authoring-slice lookups and folder coverage lookups and memoizing
// account, slice, changeset, and folder authorization checks within the single
// call. The returned slice is index-aligned with runs.
func (a RunAuthorizer) AuthorizeWorkflowRuns(ctx context.Context, subjectID string, runs []storage.WorkflowRunRecord) []RunAccessResult {
	if len(runs) == 0 {
		return nil
	}
	batch := newRunAccessBatch(a, ctx, subjectID, runs)
	out := make([]RunAccessResult, len(runs))
	for i, run := range runs {
		access, err := batch.authorizeRun(run)
		out[i] = RunAccessResult{Access: access, Err: err}
	}
	return out
}

type accountActionKey struct {
	account string
	action  authz.Action
}

type sliceRefKey struct {
	account string
	slice   string
}

type sliceActionKey struct {
	sliceID string
	action  authz.Action
}

type csActionKey struct {
	changesetID string
	action      authz.Action
}

type folderKey struct {
	account string
	folder  string
}

type folderActionKey struct {
	account string
	folder  string
	action  authz.Action
}

type cachedSliceResult struct {
	slice *corev1.Slice
	err   error
}

type runAccessBatch struct {
	a         RunAuthorizer
	ctx       context.Context
	subjectID string

	authoringSlices    map[string]*corev1.SliceRef
	authoringSlicesErr error

	uniqueFolders    []string
	coveringLoaded   bool
	coveringByFolder map[string][]string
	coveringErr      error

	accountAuthz   map[accountActionKey]error
	activeSlices   map[sliceRefKey]cachedSliceResult
	retiredSlices  map[sliceRefKey]cachedSliceResult
	slicesByID     map[string]cachedSliceResult
	sliceAuthz     map[sliceActionKey]error
	changesetAuthz map[csActionKey]error
	folderAccess   map[folderActionKey]error
	folderRunRead  map[folderKey]error
}

func newRunAccessBatch(a RunAuthorizer, ctx context.Context, subjectID string, runs []storage.WorkflowRunRecord) *runAccessBatch {
	b := &runAccessBatch{
		a:              a,
		ctx:            ctx,
		subjectID:      subjectID,
		accountAuthz:   make(map[accountActionKey]error),
		activeSlices:   make(map[sliceRefKey]cachedSliceResult),
		retiredSlices:  make(map[sliceRefKey]cachedSliceResult),
		slicesByID:     make(map[string]cachedSliceResult),
		sliceAuthz:     make(map[sliceActionKey]error),
		changesetAuthz: make(map[csActionKey]error),
		folderAccess:   make(map[folderActionKey]error),
		folderRunRead:  make(map[folderKey]error),
	}

	seenCS := make(map[string]struct{})
	var csIDs []string
	seenFolders := make(map[string]struct{})
	for _, r := range runs {
		if csID := strings.TrimSpace(r.ChangesetID); csID != "" {
			if _, ok := seenCS[csID]; !ok {
				seenCS[csID] = struct{}{}
				csIDs = append(csIDs, csID)
			}
		}
		if folder := strings.TrimSpace(r.Folder); folder != "" {
			if _, ok := seenFolders[folder]; !ok {
				seenFolders[folder] = struct{}{}
				b.uniqueFolders = append(b.uniqueFolders, folder)
			}
		}
	}

	if len(csIDs) > 0 && a.Changesets != nil {
		b.authoringSlices, b.authoringSlicesErr = a.Changesets.AuthoringSlicesByIDs(ctx, csIDs)
	}
	return b
}

func (b *runAccessBatch) authorizeAccount(account string, action authz.Action) error {
	k := accountActionKey{account: account, action: action}
	if err, ok := b.accountAuthz[k]; ok {
		return err
	}
	err := AuthorizeAccount(b.ctx, b.a.Auth, b.subjectID, account, action)
	b.accountAuthz[k] = err
	return err
}

func (b *runAccessBatch) coveringIDs(folder string) ([]string, error) {
	if !b.coveringLoaded {
		b.coveringLoaded = true
		if b.a.Slices != nil && len(b.uniqueFolders) > 0 {
			b.coveringByFolder, b.coveringErr = b.a.Slices.CoveringIDsByPath(b.ctx, b.uniqueFolders)
		}
	}
	if b.coveringErr != nil {
		return nil, GRPCError(b.coveringErr)
	}
	return b.coveringByFolder[folder], nil
}

func (b *runAccessBatch) getSlice(sliceID string) (*corev1.Slice, error) {
	if cached, ok := b.slicesByID[sliceID]; ok {
		return cached.slice, cached.err
	}
	sl, err := b.a.Slices.Get(b.ctx, sliceID)
	b.slicesByID[sliceID] = cachedSliceResult{slice: sl, err: err}
	return sl, err
}

func (b *runAccessBatch) resolveSlice(ref *corev1.SliceRef, allowRetired bool) (*corev1.Slice, error) {
	k := sliceRefKey{account: ref.GetAccount(), slice: ref.GetSlice()}
	active, ok := b.activeSlices[k]
	if !ok {
		sl, err := b.a.Slices.Resolve(b.ctx, ref)
		active = cachedSliceResult{slice: sl, err: err}
		b.activeSlices[k] = active
		if err == nil && sl != nil && sl.GetId() != "" {
			b.slicesByID[sl.GetId()] = active
		}
	}
	if !errors.Is(active.err, storage.ErrNotFound) || !allowRetired {
		return active.slice, active.err
	}
	retired, ok := b.retiredSlices[k]
	if !ok {
		sl, err := b.a.Slices.ResolveRetired(b.ctx, ref)
		retired = cachedSliceResult{slice: sl, err: err}
		b.retiredSlices[k] = retired
	}
	return retired.slice, retired.err
}

func (b *runAccessBatch) authorizeSlice(slice *corev1.Slice, action authz.Action) error {
	if slice == nil || slice.GetId() == "" {
		return Authorize(b.ctx, b.a.Auth, b.subjectID, slice, action)
	}
	k := sliceActionKey{sliceID: slice.GetId(), action: action}
	if err, ok := b.sliceAuthz[k]; ok {
		return err
	}
	err := Authorize(b.ctx, b.a.Auth, b.subjectID, slice, action)
	b.sliceAuthz[k] = err
	return err
}

func (b *runAccessBatch) authorizeChangeset(changesetID string, action authz.Action) error {
	csID := strings.TrimSpace(changesetID)
	k := csActionKey{changesetID: csID, action: action}
	if err, ok := b.changesetAuthz[k]; ok {
		return err
	}
	err := b.evalAuthorizeChangeset(csID, action)
	b.changesetAuthz[k] = err
	return err
}

func (b *runAccessBatch) evalAuthorizeChangeset(csID string, action authz.Action) error {
	if b.a.Changesets == nil || b.a.Slices == nil {
		return status.Error(codes.Unavailable, "changeset authorization is unavailable")
	}
	if b.authoringSlicesErr != nil {
		return GRPCError(b.authoringSlicesErr)
	}
	authoringSlice, ok := b.authoringSlices[csID]
	if !ok {
		return GRPCError(storage.ErrNotFound)
	}
	if authoringSlice == nil {
		return status.Error(codes.FailedPrecondition, "changeset has no authoring slice")
	}
	slice, err := b.resolveSlice(authoringSlice, action == authz.ActionRead)
	if err != nil {
		return GRPCError(err)
	}
	return b.authorizeSlice(slice, action)
}

func (b *runAccessBatch) ensureFolderAccess(account, folder string, action authz.Action) error {
	folder = strings.TrimSpace(folder)
	k := folderActionKey{account: account, folder: folder, action: action}
	if err, ok := b.folderAccess[k]; ok {
		return err
	}
	err := b.evalEnsureFolderAccess(account, folder, action)
	b.folderAccess[k] = err
	return err
}

func (b *runAccessBatch) evalEnsureFolderAccess(account, folder string, action authz.Action) error {
	if folder == "" {
		return b.authorizeAccount(account, action)
	}
	accountErr := b.authorizeAccount(account, action)
	if accountErr == nil {
		return nil
	}
	if b.a.Slices == nil {
		return accountErr
	}
	sliceIDs, err := b.coveringIDs(folder)
	if err != nil {
		return err
	}
	var archivedErr error
	for _, sliceID := range sliceIDs {
		slice, err := b.getSlice(sliceID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return GRPCError(err)
		}
		err = b.authorizeSlice(slice, action)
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

func (b *runAccessBatch) ensureFolderRunReadAccess(account, folder string) error {
	folder = strings.TrimSpace(folder)
	k := folderKey{account: account, folder: folder}
	if err, ok := b.folderRunRead[k]; ok {
		return err
	}
	err := b.evalEnsureFolderRunReadAccess(account, folder)
	b.folderRunRead[k] = err
	return err
}

func (b *runAccessBatch) evalEnsureFolderRunReadAccess(account, folder string) error {
	accountErr := b.authorizeAccount(account, authz.ActionRead)
	if accountErr == nil {
		return nil
	}
	if folder == "" || b.subjectID == "" || b.a.Slices == nil {
		return accountErr
	}
	sliceIDs, err := b.coveringIDs(folder)
	if err != nil {
		return err
	}
	for _, sliceID := range sliceIDs {
		slice, err := b.getSlice(sliceID)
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
		if err := b.authorizeSlice(slice, need); err == nil {
			return nil
		}
	}
	return accountErr
}

func (b *runAccessBatch) authorizeRun(run storage.WorkflowRunRecord) (RunAccess, error) {
	isAdmin := strings.TrimSpace(b.subjectID) != "" && b.authorizeAccount(run.AccountID, authz.ActionAdmin) == nil
	if strings.TrimSpace(run.ChangesetID) != "" {
		if err := b.authorizeChangeset(run.ChangesetID, authz.ActionRead); err != nil {
			return RunAccess{}, err
		}
		access := RunAccess{ViewSummary: true, AuthzTier: AuthzTierPublicMetadata}
		if b.ensureFolderAccess(run.AccountID, run.Folder, authz.ActionRead) == nil {
			access.ViewDetails = true
			access.ReadLogs = true
			access.ReadArtifacts = true
			access.AuthzTier = AuthzTierAuthorizedDetails
			if strings.TrimSpace(b.subjectID) != "" {
				if cerr := b.authorizeChangeset(run.ChangesetID, authz.ActionUseSecrets); cerr == nil &&
					b.ensureFolderAccess(run.AccountID, run.Folder, authz.ActionUseSecrets) == nil {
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

	if err := b.ensureFolderRunReadAccess(run.AccountID, run.Folder); err != nil {
		return RunAccess{}, err
	}
	access := RunAccess{
		ViewSummary:   true,
		ViewDetails:   true,
		ReadLogs:      true,
		ReadArtifacts: true,
		AuthzTier:     AuthzTierAuthorizedDetails,
	}
	if strings.TrimSpace(b.subjectID) != "" && b.ensureFolderAccess(run.AccountID, run.Folder, authz.ActionUseSecrets) == nil {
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
