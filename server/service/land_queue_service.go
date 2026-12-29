package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ServiceBatchValidator wires LandQueue validation to ChangesetService and
// CheckService. For every changeset in the batch it re-reads the stored
// changeset and gates on: draft status, unchanged current patchset, no
// unresolved conflicts, path-disjointness from earlier batch members,
// submitExtras (owners / .gitslice approvals / folder and merge-rule
// required checks), and every required check passing on the current
// patchset. Because Gitslice lands each changeset by per-path pushrebase,
// a path-disjoint batch of individually ready changesets composes, so these
// readiness failures are attributed directly (FailedChangesetID) without
// bisection.
//
// TipValidator, when set, is then run on the combined batch (e.g. a CI build
// of the speculative tip); its failures carry no culprit, so the LandQueue
// bisects the batch to find it. Store/read errors are returned as errors
// (infrastructure; the batch is retried, nobody is evicted).
type ServiceBatchValidator struct {
	Changesets   *ChangesetService
	Checks       *CheckService
	TipValidator BatchValidator
}

// ValidateBatch implements BatchValidator.
func (v *ServiceBatchValidator) ValidateBatch(ctx context.Context, key LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
	if v == nil || v.Changesets == nil {
		return BatchValidationResult{}, fmt.Errorf("service batch validator is not configured")
	}
	if len(batch) == 0 {
		return BatchValidationResult{Passed: true}, nil
	}
	fail := func(entry LandEntry, conflict bool, format string, args ...any) (BatchValidationResult, error) {
		return BatchValidationResult{
			Passed:            false,
			FailedChangesetID: entry.ChangesetID,
			FailureReason:     fmt.Sprintf(format, args...),
			Conflict:          conflict,
		}, nil
	}
	var batchPaths []string
	for _, entry := range batch {
		cs, err := v.Changesets.Changesets.Get(ctx, entry.ChangesetID)
		if errors.Is(err, storage.ErrNotFound) {
			return fail(entry, false, "changeset not found")
		}
		if err != nil {
			return BatchValidationResult{}, fmt.Errorf("load changeset %s: %w", entry.ChangesetID, err)
		}
		if cs.GetStatus() == "submitted" || cs.GetStatus() == "pending_publish" {
			continue
		}
		if cs.GetStatus() != "draft" {
			return fail(entry, false, "changeset status is %q", cs.GetStatus())
		}
		cur := currentPatchset(cs)
		if cur == nil {
			return fail(entry, false, "changeset has no patchset")
		}
		if expected := acceptedExpectedPatchset(cs, entry.ExpectedCurrentPatchsetID); expected != "" && expected != cur.GetId() {
			return fail(entry, true, "changeset patchset changed while queued")
		}
		if len(cur.GetConflicts()) > 0 {
			return fail(entry, true, "changeset has unresolved conflicts at %s", conflictPathList(cur.GetConflicts()))
		}
		edited := collectPatchsetEditedPaths(cur)
		if anyPathOverlaps(batchPaths, edited) {
			return fail(entry, true, "edited paths overlap an earlier changeset in the speculative batch")
		}
		batchPaths = append(batchPaths, edited...)

		extra, err := v.Changesets.submitExtras(ctx, cs, entry.OverrideChecks...)
		if err != nil {
			var sb *storage.SubmitBlockedError
			if errors.As(err, &sb) && sb.Code == storage.SubmitBlockCodeChecksMissing {
				// Let the WaitForChecks loop below inspect CheckVerdicts and either
				// wait on pending/running checks or fail fast on failed checks.
				if headID, herr := v.Changesets.submitHeadCommitID(ctx, cs); herr == nil && headID != "" {
					if folderReq, ferr := v.Changesets.folderRequiredChecksAtCommit(ctx, cs, cur, headID); ferr == nil {
						extra.RequiredChecks = append(extra.RequiredChecks, folderReq...)
					}
				}
				if mergeReq, merr := v.Changesets.mergeRuleRequiredChecks(ctx, cs, cur, extra.RequiredChecks); merr == nil {
					extra.RequiredChecks = append(extra.RequiredChecks, mergeReq...)
				}
			} else {
				if isSubmitRefusal(err) {
					return fail(entry, false, "%s", submitRefusalMessage(err))
				}
				return BatchValidationResult{}, fmt.Errorf("submit requirements for %s: %w", entry.ChangesetID, err)
			}
		}
		applyAdminCheckOverrides(&extra, entry.OverrideChecks)
		required := map[string]struct{}{}
		for _, list := range [][]string{cs.GetSubmitRequirements().GetRequiredChecks(), cur.GetSubmitRequirements().GetRequiredChecks(), extra.RequiredChecks} {
			for _, name := range list {
				if n := strings.TrimSpace(name); n != "" {
					required[n] = struct{}{}
				}
			}
		}
		if len(required) == 0 || v.Checks == nil || v.Checks.Workflows == nil {
			continue
		}
		subj, serr := v.Checks.Workflows.GetValidationSubjectByPatchset(ctx, cs.GetId(), cur.GetId())
		verdictByKey := map[string]storage.CheckVerdictRecord{}
		if serr == nil && subj.ActiveRequirementSetID != "" {
			if verdicts, verr := v.Checks.Workflows.ListCheckVerdicts(ctx, subj.ActiveRequirementSetID); verr == nil {
				for _, vd := range verdicts {
					verdictByKey[vd.CheckKey] = vd
				}
			}
		}
		names := make([]string, 0, len(required))
		for name := range required {
			names = append(names, name)
		}
		sort.Strings(names)
		var firstPending *BatchValidationResult
		for _, name := range names {
			if extra.CheckStatuses[name] == storage.CheckStatusPass {
				continue
			}
			vd, ok := verdictByKey[name]
			if !ok {
				if entry.WaitForChecks {
					if firstPending == nil {
						firstPending = &BatchValidationResult{
							Passed:            false,
							PendingChecks:     true,
							FailedChangesetID: entry.ChangesetID,
							FailureReason:     fmt.Sprintf("waiting for required check %q to start", name),
						}
					}
					continue
				}
				return fail(entry, false, "required check %q has no result", name)
			}
			if vd.Status != "passed" && vd.Status != "overridden" {
				if entry.WaitForChecks && isPendingCheckStatus(vd.Status) {
					if firstPending == nil {
						firstPending = &BatchValidationResult{
							Passed:            false,
							PendingChecks:     true,
							FailedChangesetID: entry.ChangesetID,
							FailureReason:     fmt.Sprintf("waiting for required check %q (%s)", name, vd.Status),
						}
					}
					continue
				}
				return fail(entry, false, "required check %q status is %s", name, vd.Status)
			}
		}
		if firstPending != nil {
			return *firstPending, nil
		}
	}
	if v.TipValidator != nil {
		return v.TipValidator.ValidateBatch(ctx, key, batch)
	}
	return BatchValidationResult{Passed: true}, nil
}

func isPendingCheckStatus(st string) bool {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "queued", "running", "pending":
		return true
	default:
		return false
	}
}

// isSubmitRefusal reports whether err is a deliberate refusal about the
// changeset (as opposed to an infrastructure failure).
func isSubmitRefusal(err error) bool {
	var sb *storage.SubmitBlockedError
	if errors.As(err, &sb) {
		return true
	}
	switch status.Code(err) {
	case codes.FailedPrecondition, codes.PermissionDenied, codes.InvalidArgument, codes.NotFound:
		return true
	}
	return false
}

func submitRefusalMessage(err error) string {
	var sb *storage.SubmitBlockedError
	if errors.As(err, &sb) {
		return sb.Reason
	}
	return status.Convert(err).Message()
}

// ServiceBatchLander lands an entry with ChangesetService.SubmitChangeset in
// the context of the principal that enqueued it (so every submit gate and
// authorization check runs again at land time).
type ServiceBatchLander struct {
	Changesets *ChangesetService
}

// LandEntry implements BatchLander.
func (l *ServiceBatchLander) LandEntry(ctx context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
	if l == nil || l.Changesets == nil {
		return "", fmt.Errorf("service batch lander is not configured")
	}
	if optionalSubject(ctx) == "" && strings.TrimSpace(entry.SubmittedBy) != "" {
		ctx = authctx.WithSubjectID(ctx, strings.TrimSpace(entry.SubmittedBy))
	}
	if entry.AutoMerge {
		ctx = withForceAutoMerge(ctx)
	}
	res, err := l.Changesets.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               entry.ChangesetID,
		ExpectedCurrentPatchsetId: entry.ExpectedCurrentPatchsetID,
		OverrideChecks:            entry.OverrideChecks,
		OverrideReason:            entry.OverrideReason,
	})
	if err != nil {
		return "", err
	}
	if cid := strings.TrimSpace(res.GetNewRefCommitId()); cid != "" {
		return cid, nil
	}
	return strings.TrimSpace(res.GetCommitId()), nil
}

// ServiceLandQueue is the authorized land queue API: it takes the submitter
// from the authenticated context, authorizes submit when enqueuing, and
// derives the lane key and edited paths from the stored changeset.
type ServiceLandQueue struct {
	queue      *LandQueue
	changesets *ChangesetService
}

// LandSubmitOptions configures an authorized ServiceLandQueue.SubmitWithOptions call.
type LandSubmitOptions struct {
	ChangesetID               string
	ExpectedCurrentPatchsetID string
	AutoMerge                 bool
	WaitForChecks             bool
	OverrideChecks            []string
	OverrideReason            string
}

// NewServiceLandQueue constructs a LandQueue wired to ChangesetService and
// CheckService behind the authorized ServiceLandQueue API.
func NewServiceLandQueue(changesets *ChangesetService, checks *CheckService, cfg LandQueueConfig) *ServiceLandQueue {
	return &ServiceLandQueue{
		queue: NewLandQueue(
			&ServiceBatchValidator{Changesets: changesets, Checks: checks},
			&ServiceBatchLander{Changesets: changesets},
			cfg,
		),
		changesets: changesets,
	}
}

// Queue exposes the underlying LandQueue for server-internal callers.
func (s *ServiceLandQueue) Queue() *LandQueue { return s.queue }

// Recover reloads persisted non-terminal entries from the durable store,
// resets orphaned in-flight entries to queued, and wakes lane workers.
func (s *ServiceLandQueue) Recover(ctx context.Context) (int, error) {
	if s == nil || s.queue == nil {
		return 0, nil
	}
	return s.queue.Recover(ctx)
}

// Submit authorizes and enqueues an async land intent for changesetID.
func (s *ServiceLandQueue) Submit(ctx context.Context, changesetID, expectedPatchsetID string) (LandEntry, error) {
	return s.SubmitWithOptions(ctx, LandSubmitOptions{
		ChangesetID:               changesetID,
		ExpectedCurrentPatchsetID: expectedPatchsetID,
	})
}

// SubmitWithOptions authorizes and enqueues an async land intent with full RPC options.
func (s *ServiceLandQueue) SubmitWithOptions(ctx context.Context, opts LandSubmitOptions) (LandEntry, error) {
	if s == nil || s.queue == nil || s.changesets == nil {
		return LandEntry{}, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return LandEntry{}, err
	}
	cs, err := s.changesets.getChangesetForAction(ctx, subjectID, opts.ChangesetID, authz.ActionSubmit)
	if err != nil {
		return LandEntry{}, err
	}
	cur := currentPatchset(cs)
	if err := enforceAPIKeyWritePathsForPatchsetAt(ctx, s.changesets.Repository, subjectID, cs, cur); err != nil {
		return LandEntry{}, err
	}
	if err := s.changesets.requireNotFollowerProtected(ctx, cs); err != nil {
		return LandEntry{}, err
	}
	if cs.GetStatus() != "draft" {
		return LandEntry{}, status.Errorf(codes.FailedPrecondition, "cannot queue %s changeset for landing", cs.GetStatus())
	}
	if cur == nil {
		return LandEntry{}, status.Error(codes.FailedPrecondition, "changeset has no patchset")
	}
	if expected := acceptedExpectedPatchset(cs, opts.ExpectedCurrentPatchsetID); expected != "" && expected != cur.GetId() {
		return LandEntry{}, status.Error(codes.Aborted, "changeset patchset changed")
	}
	if len(cur.GetConflicts()) > 0 {
		return LandEntry{}, status.Errorf(codes.FailedPrecondition, "changeset has unresolved conflicts at %s", conflictPathList(cur.GetConflicts()))
	}
	if len(cur.GetFileEdits()) == 0 && len(cur.GetChangedPaths()) == 0 {
		return LandEntry{}, status.Error(codes.FailedPrecondition, "changeset has no changes to submit")
	}
	overrideChecks, err := authorizeAndNormalizeOverrideChecks(ctx, s.changesets.Auth, subjectID, cs.GetAuthoringSlice().GetAccount(), opts.OverrideChecks)
	if err != nil {
		return LandEntry{}, err
	}
	entry, err := s.queue.Enqueue(ctx, LandRequest{
		Account:                   cs.GetAuthoringSlice().GetAccount(),
		Slice:                     cs.GetAuthoringSlice().GetSlice(),
		TargetRef:                 cs.GetTargetRef(),
		ChangesetID:               cs.GetId(),
		ExpectedCurrentPatchsetID: cur.GetId(),
		EditedPaths:               collectPatchsetEditedPaths(cur),
		SubmittedBy:               subjectID,
		AutoMerge:                 opts.AutoMerge,
		WaitForChecks:             opts.WaitForChecks,
		OverrideChecks:            overrideChecks,
		OverrideReason:            strings.TrimSpace(opts.OverrideReason),
	})
	if err != nil {
		return LandEntry{}, landQueueGRPCError(err)
	}
	return entry, nil
}

// Cancel authorizes and cancels a queued land intent.
func (s *ServiceLandQueue) Cancel(ctx context.Context, changesetID string) (LandEntry, error) {
	if s == nil || s.queue == nil || s.changesets == nil {
		return LandEntry{}, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return LandEntry{}, err
	}
	cs, err := s.changesets.getChangesetForAction(ctx, subjectID, changesetID, authz.ActionSubmit)
	if err != nil {
		return LandEntry{}, err
	}
	entry, err := s.queue.CancelContext(ctx, cs.GetId())
	if err != nil {
		return entry, landQueueGRPCError(err)
	}
	return entry, nil
}

// Status returns the land entry of a changeset the caller may read.
func (s *ServiceLandQueue) Status(ctx context.Context, changesetID string) (LandEntry, error) {
	if s == nil || s.queue == nil || s.changesets == nil {
		return LandEntry{}, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	cs, err := s.changesets.getChangesetForAction(ctx, optionalSubject(ctx), changesetID, authz.ActionRead)
	if err != nil {
		return LandEntry{}, err
	}
	entry, err := s.queue.StatusContext(ctx, cs.GetId())
	if err != nil {
		return LandEntry{}, landQueueGRPCError(err)
	}
	return entry, nil
}

// Get returns a specific land queue entry by entry ID if the caller may read its changeset/slice.
func (s *ServiceLandQueue) Get(ctx context.Context, entryID string) (LandEntry, error) {
	if s == nil || s.queue == nil || s.changesets == nil {
		return LandEntry{}, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	entry, err := s.queue.GetContext(ctx, entryID)
	if err != nil {
		return LandEntry{}, landQueueGRPCError(err)
	}
	if _, err := s.changesets.getChangesetForAction(ctx, optionalSubject(ctx), entry.ChangesetID, authz.ActionRead); err != nil {
		if status.Code(err) == codes.NotFound && entry.Key.Account != "" && entry.Key.Slice != "" {
			if _, sliceErr := resolveAuthorizedSlice(ctx, s.changesets.Auth, s.changesets.Slices, optionalSubject(ctx), &corev1.SliceRef{
				Account: entry.Key.Account,
				Slice:   entry.Key.Slice,
			}, authz.ActionRead); sliceErr != nil {
				return LandEntry{}, sliceErr
			}
		} else {
			return LandEntry{}, err
		}
	}
	return entry, nil
}

// Wait blocks until a changeset the caller may read finishes landing.
func (s *ServiceLandQueue) Wait(ctx context.Context, changesetID string) (LandEntry, error) {
	if s == nil || s.queue == nil || s.changesets == nil {
		return LandEntry{}, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	cs, err := s.changesets.getChangesetForAction(ctx, optionalSubject(ctx), changesetID, authz.ActionRead)
	if err != nil {
		return LandEntry{}, err
	}
	entry, err := s.queue.Wait(ctx, cs.GetId())
	if err != nil {
		return LandEntry{}, landQueueGRPCError(err)
	}
	return entry, nil
}

// List lists the land lane of a slice the caller may read.
func (s *ServiceLandQueue) List(ctx context.Context, slice *corev1.SliceRef, targetRef string, includeTerminal bool) ([]LandEntry, error) {
	if s == nil || s.queue == nil || s.changesets == nil {
		return nil, status.Error(codes.FailedPrecondition, "land queue is not configured")
	}
	if slice == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	resolved, err := resolveAuthorizedSlice(ctx, s.changesets.Auth, s.changesets.Slices, optionalSubject(ctx), slice, authz.ActionRead)
	if err != nil {
		return nil, err
	}
	ref := resolved.GetRef()
	return s.queue.ListContext(ctx, LandQueueKey{Account: ref.GetAccount(), Slice: ref.GetSlice(), TargetRef: targetRef}, includeTerminal), nil
}

// Close shuts the queue down.
func (s *ServiceLandQueue) Close(ctx context.Context) error { return s.queue.Close(ctx) }

func landQueueGRPCError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrLandQueueClosed):
		return status.Error(codes.Unavailable, err.Error())
	case errors.Is(err, ErrLandEntryTerminal), errors.Is(err, ErrLandEntryLanding):
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return grpcError(err)
}
