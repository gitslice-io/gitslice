package service

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/analytics"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ChangesetService implements gitslice.core.v1.ChangesetService for creating,
// updating, reviewing, and submitting changesets and patchsets.
type ChangesetService struct {
	*changesetCore
}

type diffValidator struct {
	Blobs      storage.BlobStore
	Repository storage.RepositoryStore
	Slices     storage.SliceStore
}

const (
	diffFileConcurrency       = 16
	globalDiffFileConcurrency = 16
)

// globalDiffFileSem bounds concurrent file blob reads and line-diff DP tables
// across all in-flight DiffChangeset RPCs on the server so parallel browser
// requests cannot multiply live diff heap past GOMEMLIMIT / MemoryMax.
var globalDiffFileSem = make(chan struct{}, globalDiffFileConcurrency)

func (s *ChangesetService) CreateChangeset(ctx context.Context, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.AuthoringSlice == nil {
		return nil, status.Error(codes.InvalidArgument, "authoring slice is required")
	}
	slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.AuthoringSlice, authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	targetRef, err := resolveSliceTargetRef(ctx, s.Auth, slice, req.TargetRef)
	if err != nil {
		return nil, err
	}
	if stackID := strings.TrimSpace(req.StackId); stackID != "" {
		// Adding to a stack takes the same ownership as AddStackEntry.
		stacks := s.stacks()
		stack, err := stacks.getStackWithSlice(ctx, stackID, authz.ActionPropose)
		if err != nil {
			return nil, err
		}
		if err := stacks.authorizeAddEntry(ctx, subjectID, stack, req.ParentChangesetId); err != nil {
			return nil, err
		}
	}
	createReq := &corev1.CreateChangesetRequest{
		AuthoringSlice:    req.AuthoringSlice,
		TargetRef:         targetRef,
		BaseCommitId:      req.BaseCommitId,
		Title:             req.Title,
		Description:       req.Description,
		StackId:           req.StackId,
		ParentChangesetId: req.ParentChangesetId,
		ParentPatchsetId:  req.ParentPatchsetId,
	}
	releaseQuota, err := consumeAPIKeyChangesetQuota(ctx, s.Auth, subjectID)
	if err != nil {
		return nil, err
	}
	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	cs, err := s.Changesets.Create(storeCtx, subjectID, createReq)
	if err != nil {
		releaseQuota()
		return nil, grpcError(err)
	}
	s.syncChangesetIssueLinks(ctx, slice.GetId(), cs)
	s.populateLinkedIssues(ctx, subjectID, cs)
	s.recordAutomationRunChangeset(ctx, cs.GetId())
	if err := s.resolveAuthors(ctx, cs); err != nil {
		return nil, grpcError(err)
	}
	return cs, nil
}

func (s *ChangesetService) GetChangeset(ctx context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	subjectID := optionalSubject(ctx)
	return s.getAuthorizedChangeset(ctx, subjectID, req.ChangesetId)
}

func (s *ChangesetService) ListChangesets(ctx context.Context, req *corev1.ListChangesetsRequest) (*corev1.ListChangesetsResponse, error) {
	subjectID := optionalSubject(ctx)
	var (
		slice      *corev1.Slice
		sliceByKey map[string]*corev1.Slice
		filter     = storage.ChangesetListFilter{
			Statuses:  listStatuses(req),
			Query:     req.Query,
			Limit:     int(req.Limit),
			PageToken: req.PageToken,
			Summary:   req.Summary,
		}
	)
	hasSlice := req.AuthoringSlice != nil && (strings.TrimSpace(req.AuthoringSlice.Account) != "" || strings.TrimSpace(req.AuthoringSlice.Slice) != "")
	switch {
	case hasSlice:
		var err error
		slice, err = resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.AuthoringSlice, authz.ActionRead)
		if err != nil {
			return nil, err
		}
		filter.Slice = req.AuthoringSlice
	case strings.TrimSpace(req.Account) != "":
		refs, byKey, err := s.readableAccountSlices(ctx, subjectID, req.Account)
		if err != nil {
			return nil, err
		}
		if len(refs) == 0 {
			return &corev1.ListChangesetsResponse{}, nil
		}
		filter.Slices = refs
		sliceByKey = byKey
	case req.AllAccessible:
		refs, byKey, err := s.readableAllSlices(ctx, subjectID)
		if err != nil {
			return nil, err
		}
		if len(refs) == 0 {
			return &corev1.ListChangesetsResponse{}, nil
		}
		filter.Slices = refs
		sliceByKey = byKey
	default:
		return nil, status.Error(codes.InvalidArgument, "authoring slice or account is required")
	}
	if author := strings.TrimSpace(req.Author); author != "" {
		filter.FilterAuthor = true
		// A name nobody has leaves the subject empty, which matches no one.
		if subjectID, err := s.Auth.SubjectIDForUsername(ctx, author); err == nil {
			filter.AuthorSubjectID = subjectID
		} else if !errors.Is(err, storage.ErrNotFound) {
			return nil, grpcError(err)
		}
	}
	changesets, nextPageToken, err := s.Changesets.List(ctx, filter)
	if err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, grpcError(err)
	}
	if len(changesets) > 0 {
		for _, cs := range changesets {
			storage.PopulateChangesetHandles(cs)
		}
		evalSvc := s.withListEvalCache()

		openIndices := make([]int, 0, len(changesets))
		for i, cs := range changesets {
			if cs == nil {
				continue
			}
			st := strings.ToLower(strings.TrimSpace(cs.GetStatus()))
			if st != "submitted" && st != "abandoned" {
				openIndices = append(openIndices, i)
			}
		}

		var (
			checkRows    map[string][]storage.CheckRunStatusRow
			reviewCounts map[string]storage.ChangesetReviewCounts
			externalPRs  map[string]*corev1.ExternalPullRequest
			wg           sync.WaitGroup
		)
		wg.Add(3)
		go func() {
			defer wg.Done()
			checkRows = s.fetchCheckSummaryRows(ctx, changesets...)
		}()
		go func() {
			defer wg.Done()
			reviewCounts = s.fetchReviewSummaryCounts(ctx, changesets...)
		}()
		go func() {
			defer wg.Done()
			externalPRs = s.fetchExternalPRs(ctx, changesets...)
		}()

		if len(openIndices) > 0 {
			const maxEvalWorkers = 8
			workers := min(maxEvalWorkers, len(openIndices))
			jobs := make(chan int, len(openIndices))
			for _, idx := range openIndices {
				jobs <- idx
			}
			close(jobs)
			wg.Add(workers)
			for range workers {
				go func() {
					defer wg.Done()
					for idx := range jobs {
						cs := changesets[idx]
						csSlice := slice
						if csSlice == nil && cs.GetAuthoringSlice() != nil {
							csSlice = sliceByKey[sliceRefMapKey(cs.GetAuthoringSlice())]
						}
						evalSvc.populateApprovalStatusWithSlice(ctx, cs, csSlice)
						evalSvc.populateCIApprovalStatusWithSlice(ctx, cs, csSlice)
					}
				}()
			}
		}
		wg.Wait()

		applyCheckSummaries(changesets, checkRows)
		applyReviewSummaries(changesets, reviewCounts)
		applyExternalPRs(changesets, externalPRs)
		if err := evalSvc.resolveAuthors(ctx, changesets...); err != nil {
			return nil, grpcError(err)
		}
	}
	return &corev1.ListChangesetsResponse{Changesets: changesets, NextPageToken: nextPageToken}, nil
}

func sliceRefMapKey(ref *corev1.SliceRef) string {
	if ref == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(ref.GetAccount())) + "/" + strings.ToLower(strings.TrimSpace(ref.GetSlice()))
}

func (s *ChangesetService) readableAllSlices(
	ctx context.Context,
	subjectID string,
) ([]*corev1.SliceRef, map[string]*corev1.Slice, error) {
	if strings.TrimSpace(subjectID) == "" {
		return nil, nil, status.Error(codes.Unauthenticated, "authentication required")
	}
	p, hasPrincipal := authctx.PrincipalFrom(ctx)
	scoped := hasPrincipal && p.KeyID != "" && p.SubjectID == subjectID && p.HasSliceScope
	if scoped && len(p.SliceIDs) == 0 {
		return nil, nil, nil
	}
	accounts, err := s.Auth.ListSubjectAccountSlugs(ctx, subjectID)
	if err != nil {
		return nil, nil, grpcError(err)
	}

	type acctResult struct {
		refs  []*corev1.SliceRef
		byKey map[string]*corev1.Slice
		err   error
	}
	acctResults := make([]acctResult, len(accounts))
	var (
		shared    []storage.SharedSlice
		sharedErr error
		wg        sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		shared, sharedErr = s.Slices.ListShared(ctx, subjectID)
	}()

	if len(accounts) > 0 {
		const maxAccountWorkers = 8
		workers := min(maxAccountWorkers, len(accounts))
		jobs := make(chan int, len(accounts))
		for i := range accounts {
			jobs <- i
		}
		close(jobs)
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for i := range jobs {
					// Accounts returned by ListSubjectAccountSlugs already have
					// subjectID as a member, so visibilityMode is "all" without
					// redundant AccountKind / canAuthorizeAccount round-trips.
					refs, byKey, aerr := s.listReadableAccountSlices(ctx, subjectID, accounts[i], "all", scoped, p)
					acctResults[i] = acctResult{refs: refs, byKey: byKey, err: aerr}
				}
			}()
		}
	}
	wg.Wait()

	var (
		refs  []*corev1.SliceRef
		byKey = make(map[string]*corev1.Slice)
	)
	for _, res := range acctResults {
		if res.err != nil {
			return nil, nil, res.err
		}
		for _, ref := range res.refs {
			key := sliceRefMapKey(ref)
			if _, dup := byKey[key]; dup {
				continue
			}
			byKey[key] = res.byKey[key]
			refs = append(refs, ref)
		}
	}
	if sharedErr != nil {
		return nil, nil, grpcError(sharedErr)
	}
	authorizer := authz.New(s.Auth)
	for _, item := range shared {
		sl := item.Slice
		if sl == nil || sl.GetRef() == nil {
			continue
		}
		if scoped && (!p.AllowsSlice(sl.GetId()) || authorizer.Authorize(ctx, subjectID, sl, authz.ActionRead) != nil) {
			continue
		}
		key := sliceRefMapKey(sl.GetRef())
		if _, dup := byKey[key]; dup {
			continue
		}
		byKey[key] = sl
		refs = append(refs, sl.GetRef())
	}
	return refs, byKey, nil
}

func (s *ChangesetService) readableAccountSlices(
	ctx context.Context,
	subjectID, rawAccount string,
) ([]*corev1.SliceRef, map[string]*corev1.Slice, error) {
	account, err := normalizeServiceSlug(rawAccount, "account")
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.Auth.AccountKind(ctx, account); err != nil {
		return nil, nil, grpcError(err)
	}
	p, hasPrincipal := authctx.PrincipalFrom(ctx)
	scoped := hasPrincipal && p.KeyID != "" && p.SubjectID == subjectID && p.HasSliceScope
	member := false
	if subjectID != "" {
		memberCtx := ctx
		if scoped {
			memberCtx = authctx.WithPrincipal(ctx, authctx.Principal{SubjectID: subjectID})
		}
		if member, err = canAuthorizeAccount(memberCtx, s.Auth, subjectID, account, authz.ActionRead); err != nil {
			return nil, nil, err
		}
	}
	visibilityMode := "public"
	switch {
	case member:
		visibilityMode = "all"
	case subjectID != "":
		visibilityMode = "visible"
	}
	return s.listReadableAccountSlices(ctx, subjectID, account, visibilityMode, scoped, p)
}

func (s *ChangesetService) listReadableAccountSlices(
	ctx context.Context,
	subjectID, rawAccount, visibilityMode string,
	scoped bool,
	p authctx.Principal,
) ([]*corev1.SliceRef, map[string]*corev1.Slice, error) {
	account, err := normalizeServiceSlug(rawAccount, "account")
	if err != nil {
		return nil, nil, err
	}
	if scoped && len(p.SliceIDs) == 0 {
		return nil, nil, nil
	}
	authorizer := authz.New(s.Auth)
	var (
		refs  []*corev1.SliceRef
		byKey = make(map[string]*corev1.Slice)
		after = ""
	)
	for {
		batch, next, err := s.Slices.ListSorted(ctx, account, visibilityMode, subjectID, after, maxSlicePageSize, true, "")
		if err != nil {
			return nil, nil, grpcError(err)
		}
		for _, sl := range batch {
			if sl == nil || sl.GetRef() == nil {
				continue
			}
			if scoped && (!p.AllowsSlice(sl.GetId()) || authorizer.Authorize(ctx, subjectID, sl, authz.ActionRead) != nil) {
				continue
			}
			key := sliceRefMapKey(sl.GetRef())
			if _, dup := byKey[key]; dup {
				continue
			}
			byKey[key] = sl
			refs = append(refs, sl.GetRef())
		}
		if next == "" {
			break
		}
		after = next
	}
	return refs, byKey, nil
}

// listStatuses is the statuses a list asks for: status and statuses together.
func listStatuses(req *corev1.ListChangesetsRequest) []string {
	var out []string
	for _, name := range append([]string{req.Status}, req.Statuses...) {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// resolveAuthors rewrites every Changeset.Author, OriginalAuthor, Collaborators,
// and Patchset.Author from internal subject ids to usernames. Unresolved subjects
// (no personal account) are left unchanged so the response still carries a stable identifier.
func (s *ChangesetService) resolveAuthors(ctx context.Context, changesets ...*corev1.Changeset) error {
	seen := map[string]struct{}{}
	var subjectIDs []string
	addSubject := func(subjectID string) {
		subjectID = strings.TrimSpace(subjectID)
		if subjectID == "" {
			return
		}
		if _, ok := seen[subjectID]; ok {
			return
		}
		seen[subjectID] = struct{}{}
		subjectIDs = append(subjectIDs, subjectID)
	}

	for _, cs := range changesets {
		if cs == nil {
			continue
		}
		addSubject(cs.Author)
		addSubject(cs.OriginalAuthor)
		for _, collab := range cs.Collaborators {
			addSubject(collab)
		}
		for _, patchset := range cs.Patchsets {
			if patchset != nil {
				addSubject(patchset.Author)
			}
		}
		for _, app := range cs.Approvals {
			if app != nil {
				addSubject(app.SubjectId)
			}
		}
	}
	if len(subjectIDs) > 0 && s.Auth != nil {
		usernames, err := newSubjectDirectory(s.Auth).usernames(ctx, subjectIDs...)
		if err != nil {
			return err
		}
		for _, cs := range changesets {
			if cs == nil {
				continue
			}
			if username := usernames[strings.TrimSpace(cs.Author)]; username != "" {
				cs.Author = username
			}
			if username := usernames[strings.TrimSpace(cs.OriginalAuthor)]; username != "" {
				cs.OriginalAuthor = username
			}
			for i, collab := range cs.Collaborators {
				if username := usernames[strings.TrimSpace(collab)]; username != "" {
					cs.Collaborators[i] = username
				}
			}
			for _, patchset := range cs.Patchsets {
				if patchset == nil {
					continue
				}
				if username := usernames[strings.TrimSpace(patchset.Author)]; username != "" {
					patchset.Author = username
				}
			}
			for _, app := range cs.Approvals {
				if app == nil {
					continue
				}
				if username := usernames[strings.TrimSpace(app.SubjectId)]; username != "" {
					app.Username = username
				}
			}
		}
	}
	return enrichActorAttributions(ctx, s.Auth, s.Agents, collectChangesetAttributions(changesets...)...)
}

func (s *ChangesetService) SubmitChangeset(ctx context.Context, req *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetForAction(ctx, subjectID, req.ChangesetId, authz.ActionSubmit)
	if err != nil {
		return nil, err
	}
	if err := enforceAPIKeyWritePathsForPatchsetAt(ctx, s.Repository, subjectID, cs, currentPatchset(cs)); err != nil {
		return nil, err
	}
	if err := s.requireNotFollowerProtected(ctx, cs); err != nil {
		return nil, err
	}
	if cs.Status != "pending_publish" && cs.Status != "submitted" {
		if cur := currentPatchset(cs); cur != nil && (req.ExpectedCurrentPatchsetId == "" || cur.Id == req.ExpectedCurrentPatchsetId) && len(cur.Conflicts) == 0 && len(cur.FileEdits) == 0 && len(cur.ChangedPaths) == 0 {
			return nil, status.Error(codes.FailedPrecondition, "changeset has no changes to submit")
		}
	}
	overrideChecks, err := authorizeAndNormalizeOverrideChecks(ctx, s.Auth, subjectID, cs.GetAuthoringSlice().GetAccount(), req.GetOverrideChecks())
	if err != nil {
		return nil, err
	}
	if len(overrideChecks) > 0 {
		slog.WarnContext(ctx, "admin overrode required checks on submit",
			"changeset_id", cs.GetId(),
			"patchset_id", cs.GetCurrentPatchsetId(),
			"checks", overrideChecks,
			"actor", subjectID,
			"reason", strings.TrimSpace(req.GetOverrideReason()),
		)
	}
	extra, err := s.submitExtras(ctx, cs, overrideChecks...)
	if err != nil {
		return nil, grpcError(err)
	}
	applyAdminCheckOverrides(&extra, overrideChecks)
	ctx, _ = withCapturedAttribution(ctx, s.Auth, subjectID)
	emitSubmitted := cs.Status != "pending_publish" && cs.Status != "submitted"
	expectedPatchset := acceptedExpectedPatchset(cs, req.ExpectedCurrentPatchsetId)
	var res *corev1.SubmitChangesetResponse
	if expectedPatchset == "" || expectedPatchset == cs.GetCurrentPatchsetId() {
		if headCommitID, headErr := s.submitHeadCommitID(ctx, cs); headErr == nil {
			if err = s.validateChangesetFileSchemas(ctx, cs, headCommitID); err == nil {
				err = s.checkHotBaseChanges(ctx, cs, headCommitID)
			}
		}
	}
	if err == nil {
		res, err = s.submitPatchset(ctx, cs.Id, expectedPatchset, extra)
	}
	if isStaleBase(err) {
		if mergedRes, mergedErr, applied := s.mergeAndSubmit(ctx, cs, expectedPatchset, overrideChecks); applied {
			if mergedErr != nil {
				return nil, mergedErr
			}
			res, err = mergedRes, nil
		}
	}
	if err != nil {
		return nil, s.explainUnqueuedCheck(ctx, cs, grpcError(err))
	}
	if res != nil && res.Attribution != nil {
		if err := enrichActorAttributions(ctx, s.Auth, s.Agents, res.Attribution); err != nil {
			return nil, grpcError(err)
		}
	}
	if emitSubmitted {
		s.emitChangesetSubmitted(ctx, cs, subjectID)
	}
	return res, nil
}

func (s *ChangesetService) submitPatchset(ctx context.Context, changesetID, expected string, extra submitExtraResult) (*corev1.SubmitChangesetResponse, error) {
	return s.Changesets.SubmitChangeset(ctx, storage.SubmitInput{
		ChangesetID:               changesetID,
		ExpectedCurrentPatchsetID: expected,
		ExtraCheckStatuses:        extra.CheckStatuses,
		ExtraRequiredChecks:       extra.RequiredChecks,
	})
}

func (c *changesetCore) emitChangesetSubmitted(ctx context.Context, cs *corev1.Changeset, submitterSubjectID string) {
	if c == nil || cs == nil {
		return
	}
	captureAnalytics(ctx, c.Analytics, analytics.EventChangesetSubmitted, map[string]any{
		analytics.PropChangesetID: cs.Id,
	})
	notifyChangesetSubmitted(ctx, c.Auth, c.Notifications, cs, submitterSubjectID)
	c.closeFixedIssuesOnSubmit(ctx, cs, submitterSubjectID)
}

// NotifyExternalSubmitted emits landing side effects (analytics, in-app
// notifications, and issue auto-close) after an external merge path such as a
// mirrored GitHub pull request transitions a changeset to submitted.
func (s *ChangesetService) NotifyExternalSubmitted(ctx context.Context, changesetID string) {
	if s == nil || s.Changesets == nil || strings.TrimSpace(changesetID) == "" {
		return
	}
	cs, err := s.Changesets.Get(ctx, changesetID)
	if err != nil || cs == nil {
		return
	}
	s.emitChangesetSubmitted(ctx, cs, "")
}

// UpdateChangesetInfo changes a changeset's title and description while it is
// open. Only an owner of the changeset (or a slice admin) may.
func (s *ChangesetService) UpdateChangesetInfo(ctx context.Context, req *corev1.UpdateChangesetInfoRequest) (*corev1.Changeset, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if req.Title == nil && req.Description == nil {
		return nil, status.Error(codes.InvalidArgument, "pass a title, a description, or both")
	}
	cs, err := s.getChangesetForAction(ctx, subjectID, req.ChangesetId, authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	updated, err := s.Changesets.UpdateInfo(ctx, cs.Id, req.Title, req.Description)
	if err != nil {
		return nil, grpcError(err)
	}
	if slice, sliceErr := s.Slices.Resolve(ctx, updated.GetAuthoringSlice()); sliceErr == nil && slice != nil {
		s.syncChangesetIssueLinks(ctx, slice.GetId(), updated)
		// Keep auto-opened GitHub PR title/body in sync after title or description edits.
		if s.gitMirrorRunner != nil && s.gitMirrorRunner.Mirrors != nil && updated.GetStatus() == "draft" {
			if m, mErr := s.gitMirrorRunner.Mirrors.GetGitMirror(ctx, slice.GetId()); mErr == nil && m != nil && m.OpenPullRequests {
				if enqErr := s.gitMirrorRunner.Mirrors.EnqueueChangesetMirror(ctx, slice.GetId(), updated.GetId(), updated.GetCurrentPatchsetId(), storage.GitMirrorChangesetActionPush); enqErr == nil {
					s.gitMirrorRunner.Notify()
				}
			}
		}
	}
	storage.PopulateChangesetHandles(updated)
	s.populateExternalPRs(ctx, updated)
	s.populateLinkedIssues(ctx, subjectID, updated)
	if err := s.resolveAuthors(ctx, updated); err != nil {
		return nil, grpcError(err)
	}
	return updated, nil
}

func (s *ChangesetService) ApproveChangeset(ctx context.Context, req *corev1.ApproveChangesetRequest) (*corev1.ApproveChangesetResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetForAction(ctx, subjectID, req.ChangesetId, authz.ActionReview)
	if err != nil {
		return nil, err
	}
	storeCtx, _ := withCapturedAttribution(ctx, s.Auth, subjectID)
	res, err := s.Changesets.Approve(storeCtx, cs.Id, subjectID)
	if err != nil {
		return nil, grpcError(err)
	}
	notifyChangesetApproved(ctx, s.Auth, s.Notifications, cs, subjectID)
	if res != nil && res.Attribution != nil {
		if err := enrichActorAttributions(ctx, s.Auth, s.Agents, res.Attribution); err != nil {
			return nil, grpcError(err)
		}
	}
	return res, nil
}

func (s *ChangesetService) ReportCheckResult(ctx context.Context, req *corev1.ReportCheckResultRequest) (*corev1.ReportCheckResultResponse, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetWithSliceAction(ctx, subjectID, req.ChangesetId, authz.ActionSubmit)
	if err != nil {
		return nil, err
	}
	slice, err := s.Slices.Resolve(ctx, cs.GetAuthoringSlice())
	if err != nil {
		return nil, grpcError(err)
	}
	checkName := strings.TrimSpace(req.GetCheckName())
	patchset := currentPatchset(cs)
	normalized, normalizedOK := storage.NormalizeCheckStatus(req.GetStatus())
	if req.GetAdminOverride() {
		if err := authorizeAccount(ctx, s.Auth, subjectID, slice.GetRef().GetAccount(), authz.ActionAdmin); err != nil {
			if status.Code(err) == codes.PermissionDenied {
				return nil, status.Errorf(codes.PermissionDenied, "only an account admin can override check %q", checkName)
			}
			return nil, err
		}
		slog.WarnContext(ctx, "admin overrode changeset check result",
			"changeset_id", cs.GetId(),
			"patchset_id", patchset.GetId(),
			"check", checkName,
			"status", req.GetStatus(),
			"actor", subjectID,
			"reason", strings.TrimSpace(req.GetOverrideReason()),
		)
		// Cancel any open (queued/running) CheckRuns for this check on the
		// current patchset before recording the override so submitExtras does
		// not clear the recorded pass while a hung run is still in flight.
		if normalizedOK && normalized == storage.CheckStatusPass && s.Checks != nil && patchset != nil {
			if runs, rerr := s.Checks.ListCheckRuns(ctx, cs.GetId(), patchset.GetId()); rerr == nil {
				summary := "overridden by account admin"
				if reason := strings.TrimSpace(req.GetOverrideReason()); reason != "" {
					summary += ": " + reason
				}
				for _, run := range runs {
					if run == nil || strings.TrimSpace(run.GetCheckName()) != checkName {
						continue
					}
					st := strings.ToLower(strings.TrimSpace(run.GetStatus()))
					if st != "queued" && st != "running" {
						continue
					}
					if _, cerr := s.Checks.UpdateCheckRunStatus(ctx, run.GetId(), "canceled", -1, summary); cerr != nil && !errors.Is(cerr, storage.ErrConflict) {
						slog.WarnContext(ctx, "failed to cancel in-flight check run on admin override", "run_id", run.GetId(), "check", checkName, "error", cerr)
					} else if s.dispatcher != nil {
						s.dispatcher.cancelCheckRun(run)
					}
				}
			}
		}
	} else if normalizedOK && normalized == storage.CheckStatusPass {
		if s.isRequiredCheckOwnedByCIOrAutomation(ctx, cs, slice, patchset, checkName) {
			return nil, status.Errorf(codes.PermissionDenied, "check %q is gated by CI or automations and cannot be marked passing manually (account admins can override with --override or gs submit --override-check %s)", checkName, checkName)
		}
		if s.isRequiredCheck(ctx, cs, slice, patchset, checkName) {
			isController, sameCtrlCS, _ := lookupControllerRelation(ctx, s.Auth, subjectID, cs.GetAuthor())
			sameCtrlPS := false
			if patchset != nil {
				psCtrl, psSame, _ := lookupControllerRelation(ctx, s.Auth, subjectID, patchset.GetAuthor())
				isController = isController || psCtrl
				sameCtrlPS = psSame
			}
			isAuthor := subjectID == strings.TrimSpace(cs.GetAuthor()) ||
				isController ||
				sameCtrlCS ||
				sameCtrlPS ||
				hasCollaboratorSubject(cs, subjectID) ||
				(patchset != nil && subjectID == strings.TrimSpace(patchset.GetAuthor()))
			if isAuthor && s.hasCIDaemonForSlice(ctx, slice) {
				return nil, status.Errorf(codes.PermissionDenied, "required check %q is gated by CI or automations and cannot be marked passing manually (account admins can override with --override or gs submit --override-check %s)", checkName, checkName)
			}
		}
	}
	res, err := s.Changesets.ReportCheckResult(ctx, cs.Id, subjectID, req.CheckName, req.Status)
	if err != nil {
		return nil, grpcError(err)
	}
	return res, nil
}

// isRequiredCheck reports whether checkName is required by a folder
// `.gitslice/automations.yaml` (`required: true`) on the target ref's landed tree.
func (s *ChangesetService) isRequiredCheck(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, checkName string) bool {
	checkName = strings.TrimSpace(checkName)
	if checkName == "" {
		return false
	}
	if cs != nil && patchset != nil {
		if headCommitID, err := s.submitHeadCommitID(ctx, cs); err == nil && strings.TrimSpace(headCommitID) != "" {
			if folderRequired, err := s.folderRequiredChecksAtCommit(ctx, cs, patchset, headCommitID); err == nil {
				for _, name := range folderRequired {
					if name == checkName {
						return true
					}
				}
			}
		}
	}
	return false
}

func (s *ChangesetService) hasCIDaemonForSlice(ctx context.Context, slice *corev1.Slice) bool {
	if len(storage.CIDaemonPool(slice)) > 0 {
		return true
	}
	if s == nil || s.Slices == nil || slice == nil {
		return false
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if account == "" {
		return false
	}
	pool, _, err := s.Slices.AccountCIDaemons(ctx, account)
	return err == nil && len(pool) > 0
}

func (s *ChangesetService) isRequiredCheckOwnedByCIOrAutomation(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, checkName string) bool {
	checkName = strings.TrimSpace(checkName)
	if checkName == "" {
		return false
	}
	if s.Checks != nil && cs != nil && patchset != nil {
		if runs, err := s.Checks.ListCheckRuns(ctx, cs.GetId(), patchset.GetId()); err == nil {
			for _, run := range runs {
				if strings.TrimSpace(run.GetCheckName()) != checkName {
					continue
				}
				if run.GetProvenance() == "automation" || run.GetProvenance() == "trigger" {
					return true
				}
				if run.GetProvenance() == "ci" && strings.TrimSpace(run.GetDaemonId()) != "" {
					return true
				}
			}
		}
	}
	if s.Repository != nil && s.ObjectStore != nil && cs != nil && patchset != nil {
		account := cs.GetAuthoringSlice().GetAccount()
		ref := cs.GetTargetRef()
		if ref == "" {
			ref = automations.DefaultRef
		}
		files := TreeFiles{Repository: s.Repository, Objects: s.ObjectStore}
		ownedInTree := func(treeID string) bool {
			if treeID == "" {
				return false
			}
			folder := automations.FolderOf(account, checkName)
			matches, _, err := automations.List(ctx, files, treeID, account, folder)
			if err != nil {
				return false
			}
			for _, m := range matches {
				matched := m.ID == checkName
				if !matched {
					for _, c := range m.Automation.Checks {
						if automations.CheckID(m.ID, c) == checkName {
							matched = true
							break
						}
					}
				}
				if !matched {
					continue
				}
				if m.Automation.Action.Kind != automations.ActionBash || m.Automation.Action.Bash == nil {
					return true
				}
				if m.Automation.Action.Bash.HasRunsOn() {
					return true
				}
				if !m.Automation.Action.Bash.UsesDaemonContainer() && s.dispatcher != nil && s.dispatcher.Engine.HasCloudDispatcher() {
					return true
				}
			}
			return false
		}
		if head, err := s.Repository.GetRef(ctx, ref); err == nil {
			if tree, err := s.Repository.RootTreeForCommit(ctx, head.GetCommitId()); err == nil && ownedInTree(tree) {
				return true
			}
		}
		if ownedInTree(patchset.GetResultTreeId()) {
			return true
		}
	}
	return false
}

func (s *ChangesetService) AbandonChangeset(ctx context.Context, req *corev1.AbandonChangesetRequest) (*corev1.Empty, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := s.getChangesetForAction(ctx, subjectID, req.ChangesetId, authz.ActionPropose)
	if err != nil {
		return nil, err
	}
	if err := s.Changesets.Abandon(ctx, cs.Id); err != nil {
		return nil, grpcError(err)
	}
	if s.dispatcher != nil {
		s.dispatcher.cancelOpenCheckRunsBeforePatchset(ctx, cs.Id, "")
	}
	return &corev1.Empty{}, nil
}

func (s *ChangesetService) getAuthorizedChangeset(ctx context.Context, subjectID, changesetID string) (*corev1.Changeset, error) {
	cs, err := s.getChangesetForAction(ctx, subjectID, changesetID, authz.ActionRead)
	if err != nil {
		return nil, err
	}
	s.populateApprovalStatus(ctx, cs)
	s.populateCIApprovalStatus(ctx, cs)
	s.populateCheckSummaries(ctx, cs)
	s.populateReviewSummaries(ctx, cs)
	s.populateExternalPRs(ctx, cs)
	s.populateLinkedIssues(ctx, subjectID, cs)
	if err := s.resolveAuthors(ctx, cs); err != nil {
		return nil, grpcError(err)
	}
	return cs, nil
}

func (s *ChangesetService) populateExternalPRs(ctx context.Context, changesets ...*corev1.Changeset) {
	if s == nil || len(changesets) == 0 {
		return
	}
	applyExternalPRs(changesets, s.fetchExternalPRs(ctx, changesets...))
}

func (s *ChangesetService) fetchExternalPRs(ctx context.Context, changesets ...*corev1.Changeset) map[string]*corev1.ExternalPullRequest {
	if s == nil || s.gitMirrorRunner == nil || s.gitMirrorRunner.Mirrors == nil || len(changesets) == 0 {
		return nil
	}
	ids := make([]string, 0, len(changesets))
	for _, cs := range changesets {
		if cs != nil && strings.TrimSpace(cs.GetId()) != "" {
			ids = append(ids, cs.GetId())
		}
	}
	if len(ids) == 0 {
		return nil
	}
	tasks, err := s.gitMirrorRunner.Mirrors.GetChangesetMirrorsByChangesets(ctx, ids)
	if err != nil || len(tasks) == 0 {
		return nil
	}
	mirrorBranchBySlice := map[string]string{}
	out := make(map[string]*corev1.ExternalPullRequest, len(tasks))
	for _, cs := range changesets {
		if cs == nil {
			continue
		}
		task, ok := tasks[cs.GetId()]
		if !ok || (task.PRNumber <= 0 && task.PRURL == "") {
			continue
		}
		baseBranch, cached := mirrorBranchBySlice[task.SliceID]
		if !cached {
			if m, mErr := s.gitMirrorRunner.Mirrors.GetGitMirror(ctx, task.SliceID); mErr == nil && m != nil && m.Branch != "" {
				baseBranch = m.Branch
			} else {
				baseBranch = "main"
			}
			mirrorBranchBySlice[task.SliceID] = baseBranch
		}
		out[cs.GetId()] = &corev1.ExternalPullRequest{
			Number:         int32(task.PRNumber),
			Url:            task.PRURL,
			State:          task.PRState,
			HeadRef:        task.Ref,
			BaseBranch:     baseBranch,
			MergeCommitSha: task.PRMergeCommitSHA,
		}
	}
	return out
}

func applyExternalPRs(changesets []*corev1.Changeset, prs map[string]*corev1.ExternalPullRequest) {
	if len(prs) == 0 {
		return
	}
	for _, cs := range changesets {
		if cs == nil {
			continue
		}
		if pr, ok := prs[cs.GetId()]; ok {
			cs.ExternalPr = pr
		}
	}
}

// getChangesetWithSliceAction checks slice-level capability without requiring
// changeset ownership (used by ReportCheckResult).
func (s *ChangesetService) getChangesetWithSliceAction(ctx context.Context, subjectID, changesetID string, action authz.Action) (*corev1.Changeset, error) {
	cs, err := s.Changesets.Get(ctx, changesetID)
	if err != nil {
		return nil, grpcError(err)
	}
	if cs.AuthoringSlice == nil {
		return nil, status.Error(codes.FailedPrecondition, "changeset has no authoring slice")
	}
	slice, err := resolveAuthoringSlice(ctx, s.Slices, cs.AuthoringSlice, action)
	if err != nil {
		return nil, grpcError(err)
	}
	if err := authorize(ctx, s.Auth, subjectID, slice, action); err != nil {
		return nil, err
	}
	storage.PopulateChangesetHandles(cs)
	return cs, nil
}
