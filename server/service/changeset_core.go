package service

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/keylock"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/analytics"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type changesetCore struct {
	Auth            storage.AuthStore
	Blobs           storage.BlobStore
	Changesets      storage.ChangesetStore
	Repository      storage.RepositoryStore
	Slices          storage.SliceStore
	Runners         storage.RunnerStore
	Workflows       storage.WorkflowV2Store
	Issues          storage.IssueStore
	Notifications   storage.NotificationStore
	ObjectStore     ObjectStore
	Analytics       analytics.Client
	validator       diffValidator
	blobService     *BlobService
	gitMirrorRunner *gitmirror.Runner
	mergeLocks      keylock.Locker
	diffFlight      singleflight.Group
	landQueue       *ServiceLandQueue
	watch           *notification.WatchHub
	Leases          storage.LeaseCoordinator
	NodeID          string
	engine          *WorkflowEngine
}

func (c *changesetCore) notifyChangesetSlice(ctx context.Context, cs *corev1.Changeset, kind, entityID string) {
	if c == nil || c.watch == nil || cs == nil || cs.GetAuthoringSlice() == nil {
		return
	}
	if strings.TrimSpace(entityID) == "" {
		entityID = cs.GetId()
	}
	c.watch.NotifySlice(ctx, cs.GetAuthoringSlice().GetAccount(), cs.GetAuthoringSlice().GetSlice(), kind, entityID)
}

func (c *changesetCore) notifyChangesetEntity(ctx context.Context, cs *corev1.Changeset, kind string) {
	if c == nil || c.watch == nil || cs == nil {
		return
	}
	c.watch.NotifyChangeset(ctx, cs.GetId(), kind)
}

func (c *changesetCore) requireNotFollowerProtected(ctx context.Context, cs *corev1.Changeset) error {
	if c == nil || c.gitMirrorRunner == nil || c.gitMirrorRunner.Mirrors == nil || cs == nil {
		return nil
	}
	if target := strings.TrimSpace(cs.GetTargetRef()); target != "" && !storage.IsValidTargetRef(target) {
		return nil
	}
	pathSet := map[string]struct{}{}
	for _, p := range cs.GetAffectedPaths() {
		if p = strings.TrimSpace(p); p != "" {
			pathSet[p] = struct{}{}
		}
	}
	if cur := currentPatchset(cs); cur != nil {
		for _, p := range cur.GetChangedPaths() {
			if p = strings.TrimSpace(p); p != "" {
				pathSet[p] = struct{}{}
			}
		}
		for _, edit := range cur.GetFileEdits() {
			if p := strings.TrimSpace(edit.GetPath()); p != "" {
				pathSet[p] = struct{}{}
			}
			if p := strings.TrimSpace(edit.GetOldPath()); p != "" {
				pathSet[p] = struct{}{}
			}
		}
	}
	nonGitslicePaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		if !gitslicecfg.TouchesGitslice(p) {
			nonGitslicePaths = append(nonGitslicePaths, p)
		}
	}
	if len(pathSet) > 0 && len(nonGitslicePaths) == 0 {
		return nil
	}

	checkSliceID := func(sliceID string) error {
		if strings.TrimSpace(sliceID) == "" {
			return nil
		}
		m, err := c.gitMirrorRunner.Mirrors.GetGitMirror(ctx, sliceID)
		if errors.Is(err, storage.ErrNotFound) || m == nil {
			return nil
		}
		if err != nil {
			return grpcError(err)
		}
		if !m.IsFollow() {
			return nil
		}
		label := m.Account + "/" + m.Slice
		if label == "/" {
			label = m.SliceID
		}
		branch := firstNonEmptyString(m.Branch, "main")
		if m.OpenPullRequests {
			if task, taskErr := c.gitMirrorRunner.Mirrors.GetChangesetMirrorByChangeset(ctx, cs.GetId()); taskErr == nil && task != nil && task.PRURL != "" {
				return status.Errorf(codes.FailedPrecondition,
					"direct submit is disabled because slice %s lands through GitHub; merge pull request #%d (%s)",
					label, task.PRNumber, task.PRURL)
			}
			return status.Errorf(codes.FailedPrecondition,
				"direct submit is disabled because slice %s lands through GitHub (following %s@%s)",
				label, m.URL, branch)
		}
		return status.Errorf(codes.FailedPrecondition,
			"direct submit is disabled because slice %s is in Git follower mode (following %s@%s)",
			label, m.URL, branch)
	}

	seen := map[string]struct{}{}
	if cs.GetAuthoringSlice() != nil && c.Slices != nil {
		if slice, err := c.Slices.Resolve(ctx, cs.GetAuthoringSlice()); err == nil && slice != nil {
			seen[slice.GetId()] = struct{}{}
			if err := checkSliceID(slice.GetId()); err != nil {
				return err
			}
		}
	}
	if len(nonGitslicePaths) == 0 || c.Slices == nil {
		return nil
	}
	sort.Strings(nonGitslicePaths)
	covering, err := c.Slices.CoveringIDsByPath(ctx, nonGitslicePaths)
	if err != nil {
		return grpcError(err)
	}
	var ids []string
	for _, list := range covering {
		for _, id := range list {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := checkSliceID(id); err != nil {
			return err
		}
	}
	return nil
}

func (c *changesetCore) changesets() ChangesetService {
	return ChangesetService{changesetCore: c}
}

func (c *changesetCore) stacks() ChangesetStackService {
	return ChangesetStackService{changesetCore: c}
}

func (c *changesetCore) blobs() *BlobService {
	if c != nil && c.blobService != nil {
		return c.blobService
	}
	if c == nil {
		return &BlobService{}
	}
	return &BlobService{
		Auth:        c.Auth,
		Blobs:       c.Blobs,
		Slices:      c.Slices,
		ObjectStore: c.ObjectStore,
	}
}

func (c *changesetCore) resolveActiveEphemeralWorkflowRun(ctx context.Context, account string) (*storage.WorkflowRunRecord, bool) {
	if c == nil || c.Workflows == nil {
		return nil, false
	}
	account = strings.TrimSpace(account)
	if account == "" {
		return nil, false
	}
	p, ok := authctx.PrincipalFrom(ctx)
	if !ok || strings.TrimSpace(p.KeyID) == "" {
		return nil, false
	}
	purpose := strings.TrimSpace(p.Purpose)
	if !strings.HasPrefix(purpose, workflowActorPrefix) {
		return nil, false
	}
	runID := strings.TrimSpace(strings.TrimPrefix(purpose, workflowActorPrefix))
	if runID == "" {
		return nil, false
	}
	run, err := c.Workflows.GetRun(ctx, runID)
	if err != nil || run.Phase == "completed" {
		return nil, false
	}
	if !strings.EqualFold(strings.TrimSpace(run.AccountID), account) {
		return nil, false
	}
	var keyState struct {
		EphemeralKeyID string `json:"ephemeral_key_id"`
	}
	if run.StateJSON == "" || json.Unmarshal([]byte(run.StateJSON), &keyState) != nil {
		return nil, false
	}
	if strings.TrimSpace(keyState.EphemeralKeyID) == "" || strings.TrimSpace(keyState.EphemeralKeyID) != strings.TrimSpace(p.KeyID) {
		return nil, false
	}
	return &run, true
}

func (c *changesetCore) recordWorkflowRunChangeset(ctx context.Context, account, changesetID string) {
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return
	}
	run, ok := c.resolveActiveEphemeralWorkflowRun(ctx, account)
	if !ok {
		return
	}
	outputs, _ := c.Workflows.ListRunOutputs(ctx, run.ID)
	primaryID, joinedIDs := mergeWorkflowChangesetOutputs(outputs, changesetID)
	if primaryID != "" && outputs["changeset_id"] != primaryID {
		_ = c.Workflows.SetRunOutput(ctx, run.ID, run.ExecutionEpoch, "changeset_id", primaryID)
	}
	if joinedIDs != "" && outputs["changeset_ids"] != joinedIDs {
		_ = c.Workflows.SetRunOutput(ctx, run.ID, run.ExecutionEpoch, "changeset_ids", joinedIDs)
	}
}

func mergeWorkflowChangesetOutputs(existing map[string]string, changesetID string) (primaryID, joinedIDs string) {
	var ids []string
	seen := map[string]bool{}
	add := func(raw string) {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if existing != nil {
		add(existing["changeset_id"])
		for _, part := range strings.Split(existing["changeset_ids"], ",") {
			add(part)
		}
	}
	add(changesetID)
	if len(ids) == 0 {
		return "", ""
	}
	primaryID = ids[0]
	if len(ids) > 1 {
		joinedIDs = strings.Join(ids, ",")
	}
	return primaryID, joinedIDs
}
