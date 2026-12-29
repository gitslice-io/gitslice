package service

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	mergeTargetLeaseTTL     = 30 * time.Second
	mergeTargetLeaseTimeout = 15 * time.Second
)

// Merge on submit & optimistic pushrebase (design/07 section 7.4). A submit is
// refused when a path the patchset changes moved on since its base. In a slice
// with merge_on_submit, the server instead takes the patchset onto the latest
// base, merging line by line the files both sides changed (the restack merge,
// rebaseEdits), and creates a new SubmitMergeKind patchset. When the commits
// landed between old base and new head are strictly path-disjoint from the
// changeset's edited paths, touched no sensitive policy/build/manifest files,
// and did not overlap any check's `paths:` trigger or build inputs (with all
// required checks already passing on the prior patchset), passing checks are
// safely carried over so the changeset lands immediately via pushrebase without
// redundant CI. Otherwise, CI runs again on the merged patchset. Overlapping
// conflicting changes are refused with their paths so the author resolves them
// in a workspace.

// isStaleBase reports whether a submit was refused because the base went
// stale.
func isStaleBase(err error) bool {
	if err == nil {
		return false
	}
	if code, ok := storage.SubmitBlockCodeOf(err); ok {
		return code == storage.SubmitBlockCodeStalePathBase
	}
	return errors.Is(err, storage.ErrConflict) && strings.Contains(err.Error(), storage.StaleBaseReason)
}

// mergeStaleOnSubmit makes the merged patchset for a changeset whose submit
// was refused for a stale base. It returns nil when merging does not apply (the
// slice has it off, or the changeset depends on another one, which restack
// handles), and an error naming the paths when the merge conflicts.
func (s *ChangesetService) mergeStaleOnSubmit(ctx context.Context, cs *corev1.Changeset) (*corev1.Patchset, error) {
	current := currentPatchset(cs)
	if current == nil || cs.GetParentChangesetId() != "" || current.GetBaseKind() == "patchset" || len(current.GetConflicts()) > 0 {
		return nil, nil
	}
	slice, err := s.Slices.Resolve(ctx, cs.GetAuthoringSlice())
	if err != nil {
		return nil, grpcError(err)
	}
	targetRef := strings.TrimSpace(cs.GetTargetRef())
	if targetRef == "" {
		var refErr error
		targetRef, refErr = resolveSliceTargetRef(ctx, s.Auth, slice, "")
		if refErr != nil {
			return nil, refErr
		}
	}
	head, err := s.Repository.GetRef(ctx, targetRef)
	if err != nil {
		return nil, grpcError(err)
	}
	mergeEnabled := forceAutoMergeFromContext(ctx)
	if !mergeEnabled {
		var err error
		mergeEnabled, err = s.effectiveMergeOnSubmit(ctx, slice, cs, head.GetCommitId())
		if err != nil {
			return nil, err
		}
	}
	if !mergeEnabled {
		return nil, nil
	}
	// When opt-in path_disjoint_auto_rebase is active without full line-level
	// merge_on_submit, strictly require zero path overlap with commits landed
	// since the patchset's base commit.
	if slice.GetMergeQueueMode() == storage.MergeQueueModePathDisjointAutoRebase && !slice.GetMergeOnSubmit() {
		if overlap := s.overlappingPathsSinceBase(ctx, current.GetBaseCommitId(), head.GetCommitId(), collectChangesetTouchedPaths(cs)); len(overlap) > 0 {
			return nil, status.Errorf(codes.FailedPrecondition,
				"merge queue (path_disjoint_auto_rebase): %s changed since base commit; run gs sync to resolve and resubmit",
				strings.Join(overlap, ", "))
		}
	}
	stack := s.stacks()
	update, err := stack.rebasedUpdate(ctx, cs, current, head.GetCommitId(), "", &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.GetId(),
		ExpectedCurrentPatchsetId: cs.GetCurrentPatchsetId(),
		BaseCommitId:              head.GetCommitId(),
		BaseKind:                  "commit",
	})
	if err != nil {
		return nil, err
	}
	if len(update.GetConflicts()) > 0 {
		allRegen := true
		allManual := true
		for _, c := range update.GetConflicts() {
			if c.GetConflictClass() != "restack_regenerate" {
				allRegen = false
			}
			if c.GetConflictClass() != "restack_manual" {
				allManual = false
			}
		}
		if allRegen {
			return nil, status.Errorf(codes.FailedPrecondition,
				"the base moved, and %s requires regeneration via .gitslice/merge.yaml; run gs sync to regenerate locally, then submit again",
				conflictPathList(update.GetConflicts()))
		}
		if allManual {
			return nil, status.Errorf(codes.FailedPrecondition,
				"the base moved, and %s disallows auto-merge via .gitslice/merge.yaml (merge: fail); run gs sync to resolve manually in your workspace, then submit again",
				conflictPathList(update.GetConflicts()))
		}
		return nil, status.Errorf(codes.FailedPrecondition,
			"the base moved, and merging the latest changes in conflicts at %s; run gs sync to merge them in your workspace, then submit again",
			conflictPathList(update.GetConflicts()))
	}
	if len(update.GetFileEdits()) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "no effective changes remain after merging onto the latest base")
	}
	update.PatchsetKind = storage.SubmitMergeKind
	return s.updateChangeset(ctx, update, true)
}

// mergeOnSubmitAttempts bounds how often a submit merges again because the
// base moved once more while it was merging: agents landing on one slice at
// once do this to each other.
const mergeOnSubmitAttempts = 8

// mergeAndSubmit is what a submit does after it was refused for a stale base:
// merge the changeset onto the latest base (mergeStaleOnSubmit) and submit the
// merge, again each time the base moves under it. applied is false when merging
// does not apply (the slice has it off, or the changeset is not a plain one),
// and the caller keeps the refusal. The error is a gRPC status error; a submit
// that ends on a pending check says it merged first.
func (s *ChangesetService) mergeAndSubmit(ctx context.Context, cs *corev1.Changeset, expectedPatchsetID string, overrideChecks []string) (*corev1.SubmitChangesetResponse, error, bool) {
	// Merges onto one target are serialized locally and (when Leases is wired)
	// across replicas, so agents landing together queue instead of each making
	// the others' merge stale; the loop below handles remaining races (such as
	// a submit that did not merge).
	unlock, err := s.lockMergeTarget(ctx, cs)
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err, false
		}
		return nil, status.FromContextError(err).Err(), false
	}
	defer unlock()
	var merged *corev1.Patchset
	for attempt := 0; attempt < mergeOnSubmitAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, status.FromContextError(ctx.Err()).Err(), true
			case <-time.After(time.Duration(attempt)*20*time.Millisecond + time.Duration(rand.Intn(20))*time.Millisecond):
			}
		}
		latest, err := s.Changesets.Get(ctx, cs.GetId())
		if err != nil {
			return nil, grpcError(err), merged != nil
		}
		if latest.GetStatus() == "pending_publish" || latest.GetStatus() == "submitted" {
			extra, err := s.submitExtras(ctx, latest, overrideChecks...)
			if err != nil {
				return nil, grpcError(err), true
			}
			applyAdminCheckOverrides(&extra, overrideChecks)
			res, err := s.submitPatchset(ctx, latest.GetId(), "", extra)
			if err != nil {
				return nil, grpcError(err), true
			}
			return res, nil, true
		}
		if attempt == 0 && expectedPatchsetID != "" && latest.GetCurrentPatchsetId() != expectedPatchsetID {
			return nil, status.Error(codes.Aborted, "changeset patchset changed before merge-on-submit"), true
		}
		next, err := s.mergeStaleOnSubmit(ctx, latest)
		if err != nil {
			return nil, err, true
		}
		if next == nil {
			return nil, nil, merged != nil
		}
		merged = next
		refreshed, err := s.Changesets.Get(ctx, cs.GetId())
		if err != nil {
			return nil, grpcError(err), true
		}
		extra, err := s.submitExtras(ctx, refreshed, overrideChecks...)
		if err != nil {
			return nil, withMergedNote(grpcError(err), merged), true
		}
		applyAdminCheckOverrides(&extra, overrideChecks)
		res, err := s.submitPatchset(ctx, cs.GetId(), merged.GetId(), extra)
		if err == nil {
			return res, nil, true
		}
		if !isStaleBase(err) {
			return nil, withMergedNote(grpcError(err), merged), true
		}
	}
	return nil, status.Errorf(codes.Aborted, "the base kept moving while the changeset was merged onto it (%d tries); submit again", mergeOnSubmitAttempts), true
}

// conflictPathList names up to five conflicting paths.
func conflictPathList(conflicts []*corev1.PatchsetConflict) string {
	const shown = 5
	var paths []string
	for _, conflict := range conflicts {
		if len(paths) == shown {
			break
		}
		paths = append(paths, conflict.GetPath())
	}
	list := strings.Join(paths, ", ")
	if extra := len(conflicts) - len(paths); extra > 0 {
		list += fmt.Sprintf(" and %d more", extra)
	}
	return list
}

// acceptedExpectedPatchset is the patchset a submit asks for, allowing for a
// merge or regeneration the server made: a client that submitted patchset N
// and was told it was merged keeps naming N while it waits for the merge's
// (and any follow-up regeneration's) checks, and that means the server's latest
// mechanical successor of N.
func acceptedExpectedPatchset(cs *corev1.Changeset, expected string) string {
	current := currentPatchset(cs)
	if expected == "" || current == nil || expected == current.GetId() {
		return expected
	}
	isServerSuccessor := func(kind string) bool {
		return kind == storage.SubmitMergeKind || kind == storage.SubmitRegenerateKind
	}
	if !isServerSuccessor(current.GetKind()) {
		return expected
	}
	patchsets := cs.GetPatchsets()
	idx := -1
	for i := len(patchsets) - 1; i >= 0; i-- {
		if patchsets[i].GetId() == current.GetId() {
			idx = i
			break
		}
	}
	for idx > 0 && isServerSuccessor(patchsets[idx].GetKind()) {
		idx--
		if patchsets[idx].GetId() == expected {
			return current.GetId()
		}
	}
	return expected
}

// mergedNote says, in front of a submit's answer, that the server merged the
// changeset, so a reason such as a pending check is read against the merge.
func mergedNote(merged *corev1.Patchset) string {
	return fmt.Sprintf("the base had moved, so the server merged the changeset onto the latest base as patchset %d, which runs CI again", merged.GetNumber())
}

// withMergedNote puts mergedNote in front of err's message, keeping its code.
func withMergedNote(err error, merged *corev1.Patchset) error {
	converted := status.Convert(err)
	return status.Error(converted.Code(), mergedNote(merged)+": "+converted.Message())
}

func (s *ChangesetService) lockMergeTarget(ctx context.Context, cs *corev1.Changeset) (func(), error) {
	if s == nil || s.changesetCore == nil {
		return func() {}, nil
	}
	targetRef := strings.TrimSpace(cs.GetTargetRef())
	if targetRef == "" {
		targetRef = storage.DefaultTargetRef
	}
	sliceID := cs.GetAuthoringSlice().GetAccount() + "/" + cs.GetAuthoringSlice().GetSlice()
	if s.Slices != nil && cs.GetAuthoringSlice() != nil {
		if slice, err := s.Slices.Resolve(ctx, cs.GetAuthoringSlice()); err == nil && slice != nil && strings.TrimSpace(slice.GetId()) != "" {
			sliceID = slice.GetId()
		}
	}
	localKey := sliceID + "@" + targetRef
	localUnlock, err := s.changesetCore.mergeLocks.LockContext(ctx, localKey)
	if err != nil {
		return nil, err
	}
	if s.changesetCore.Leases == nil {
		return localUnlock, nil
	}
	leaseName := storage.MergeTargetLeaseName(sliceID, targetRef)
	token, randErr := objectid.RandomID("mrg")
	if randErr != nil || token == "" {
		token = "merge"
	}
	owner := storage.FormatLeaseOwner(s.changesetCore.NodeID, token)
	releaseLease, acquired, leaseErr := storage.AcquireLeaseWithRetry(
		ctx,
		s.changesetCore.Leases,
		leaseName,
		owner,
		mergeTargetLeaseTTL,
		mergeTargetLeaseTimeout,
	)
	if leaseErr != nil {
		localUnlock()
		if errors.Is(leaseErr, context.Canceled) || errors.Is(leaseErr, context.DeadlineExceeded) {
			return nil, leaseErr
		}
		return nil, grpcError(leaseErr)
	}
	if !acquired {
		localUnlock()
		return nil, status.Error(codes.Aborted, "merge target is busy on another replica; submit again")
	}
	stopRenew := storage.KeepLeaseAlive(ctx, s.changesetCore.Leases, leaseName, owner, mergeTargetLeaseTTL)
	var once sync.Once
	return func() {
		once.Do(func() {
			stopRenew()
			releaseLease()
			localUnlock()
		})
	}, nil
}

// effectiveMergeOnSubmit resolves merge_on_submit from the landed head's
// .gitslice/merge.yaml files across every touched path in cs (strictest false
// wins across multi-directory changesets), falling back to slice.MergeOnSubmit
// when no governing .gitslice/merge.yaml specifies merge_on_submit.
func (s *ChangesetService) effectiveMergeOnSubmit(ctx context.Context, slice *corev1.Slice, cs *corev1.Changeset, headCommitID string) (bool, error) {
	fallback := slice.GetMergeOnSubmit() || slice.GetMergeQueueMode() == storage.MergeQueueModePathDisjointAutoRebase
	if s.Repository == nil || s.ObjectStore == nil || strings.TrimSpace(headCommitID) == "" {
		return fallback, nil
	}
	touched := collectChangesetTouchedPaths(cs)
	if len(touched) == 0 {
		return fallback, nil
	}
	rootTreeID, err := s.Repository.RootTreeForCommit(ctx, headCommitID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return fallback, nil
		}
		return false, grpcError(err)
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	resolver := newMergeRuleResolver(s.Repository, s.ObjectStore)
	sawTrue := false
	for _, p := range touched {
		enabled, ok, lookupErr := mergerules.LookupMergeOnSubmitWithResolver(ctx, resolver, rootTreeID, account, p)
		if lookupErr != nil {
			return false, status.Errorf(codes.FailedPrecondition, "invalid .gitslice/merge.yaml: %v", lookupErr)
		}
		if !ok {
			continue
		}
		if !enabled {
			return false, nil
		}
		sawTrue = true
	}
	if sawTrue {
		return true, nil
	}
	return fallback, nil
}

func collectChangesetTouchedPaths(cs *corev1.Changeset) []string {
	if cs == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, p := range cs.GetAffectedPaths() {
		add(p)
	}
	if cur := currentPatchset(cs); cur != nil {
		for _, p := range cur.GetChangedPaths() {
			add(p)
		}
		for _, edit := range cur.GetFileEdits() {
			add(edit.GetPath())
			add(edit.GetOldPath())
		}
	}
	return out
}

// overlappingPathsSinceBase returns the subset of touched paths whose entry or
// blob changed between baseCommitID and headCommitID.
func (s *ChangesetService) overlappingPathsSinceBase(ctx context.Context, baseCommitID, headCommitID string, touched []string) []string {
	if s.Repository == nil || strings.TrimSpace(baseCommitID) == "" || strings.TrimSpace(headCommitID) == "" || baseCommitID == headCommitID {
		return nil
	}
	var overlap []string
	for _, p := range touched {
		baseEntry, berr := s.Repository.GetEntry(ctx, baseCommitID, p)
		headEntry, herr := s.Repository.GetEntry(ctx, headCommitID, p)
		baseExists := berr == nil && baseEntry != nil
		headExists := herr == nil && headEntry != nil
		if baseExists != headExists {
			overlap = append(overlap, p)
			continue
		}
		if baseExists && (baseEntry.BlobID != headEntry.BlobID || baseEntry.Kind != headEntry.Kind || baseEntry.Mode != headEntry.Mode) {
			overlap = append(overlap, p)
		}
	}
	return overlap
}

type forceAutoMergeCtxKey struct{}

func withForceAutoMerge(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceAutoMergeCtxKey{}, true)
}

func forceAutoMergeFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(forceAutoMergeCtxKey{}).(bool)
	return v
}
