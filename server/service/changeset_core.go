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
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// changesetCore holds the shared dependencies wired once in service.New and
// embedded by both ChangesetService and ChangesetStackService so cross-service
// operations (stack restacks, stack submits, merge-on-submit, author/daemon
// attribution, and analytics) always see the complete dependency graph.
type changesetCore struct {
	Auth            storage.AuthStore
	Blobs           storage.BlobStore
	Changesets      storage.ChangesetStore
	Repository      storage.RepositoryStore
	Slices          storage.SliceStore
	Agents          storage.AgentStore
	Checks          storage.CheckStore
	Issues          storage.IssueStore
	Notifications   storage.NotificationStore
	Automations     storage.AutomationStore
	ObjectStore     ObjectStore
	Analytics       analytics.Client
	validator       diffValidator
	dispatcher      *checkDispatcher
	blobService     *BlobService
	gitMirrorRunner *gitmirror.Runner
	mergeLocks      keylock.Locker
	diffFlight      singleflight.Group
	landQueue       *ServiceLandQueue
	watch           *notification.WatchHub
	Leases          storage.LeaseCoordinator
	NodeID          string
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

// requireNotFollowerProtected blocks direct submission onto the default target
// when either the changeset's authoring slice or any slice covering its touched
// paths is configured in Git follower mode. Draft changesets and draft-branch
// mirroring (MirrorChangesets) remain allowed so teams can land via GitHub PRs.
// Changesets that only touch Gitslice-native .gitslice/** paths are also
// allowed to submit directly so teams can manage automations, checks, owners,
// and code intelligence on follower slices without committing .gitslice/ files
// upstream.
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
		branch := m.Branch
		if branch == "" {
			branch = "main"
		}
		if m.OpenPullRequests {
			if task, taskErr := c.gitMirrorRunner.Mirrors.GetChangesetMirrorByChangeset(ctx, cs.GetId()); taskErr == nil && task != nil && task.PRURL != "" {
				return status.Errorf(codes.FailedPrecondition,
					"direct submit is disabled because slice %s lands through GitHub; merge pull request #%d (%s) and Gitslice will mark this changeset submitted automatically",
					label, task.PRNumber, task.PRURL)
			}
			return status.Errorf(codes.FailedPrecondition,
				"direct submit is disabled because slice %s lands through GitHub (following %s@%s); merge the mirrored GitHub pull request and Gitslice will mark this changeset submitted automatically",
				label, m.URL, branch)
		}
		return status.Errorf(codes.FailedPrecondition,
			"direct submit is disabled because slice %s is in Git follower mode (following %s@%s); open a GitHub pull request instead, or switch the mirror mode to push to make Gitslice the source of truth",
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
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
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

// resolveActiveEphemeralAutomationRun verifies that the caller authenticated
// with the exact ephemeral API key minted for an active automation run owned
// by account, preventing forged or cross-tenant keys from mutating run outputs.
func (c *changesetCore) resolveActiveEphemeralAutomationRun(ctx context.Context, account string) (*storage.AutomationRun, bool) {
	if c == nil || c.Automations == nil {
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
	if !strings.HasPrefix(purpose, automations.ActorPrefix) {
		return nil, false
	}
	runID := strings.TrimSpace(strings.TrimPrefix(purpose, automations.ActorPrefix))
	if runID == "" {
		return nil, false
	}
	run, err := c.Automations.GetAutomationRun(ctx, runID)
	if err != nil || run == nil || storage.AutomationRunFinal(run.Status) {
		return nil, false
	}
	if !strings.EqualFold(strings.TrimSpace(run.Account), account) {
		return nil, false
	}
	var keyState agentRunEphemeralKeyState
	if len(run.State) == 0 || json.Unmarshal(run.State, &keyState) != nil {
		return nil, false
	}
	if strings.TrimSpace(keyState.EphemeralKeyID) == "" || strings.TrimSpace(keyState.EphemeralKeyID) != strings.TrimSpace(p.KeyID) {
		return nil, false
	}
	return run, true
}

// recordAutomationRunChangeset links a newly created changeset back to the
// originating automation run when the caller authenticated with an ephemeral
// automation run API key (Purpose == "automation:<run_id>"). It is best-effort
// so changeset creation is never blocked by output bookkeeping.
func (c *changesetCore) recordAutomationRunChangeset(ctx context.Context, account, changesetID string) {
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return
	}
	run, ok := c.resolveActiveEphemeralAutomationRun(ctx, account)
	if !ok {
		return
	}
	primaryID, joinedIDs := mergeAutomationChangesetOutputs(run.Outputs, changesetID)
	if primaryID != "" && run.Outputs["changeset_id"] != primaryID {
		_ = c.Automations.SetAutomationRunOutput(ctx, run.ID, "changeset_id", primaryID)
	}
	if joinedIDs != "" && run.Outputs["changeset_ids"] != joinedIDs {
		_ = c.Automations.SetAutomationRunOutput(ctx, run.ID, "changeset_ids", joinedIDs)
	}
}

// mergeAutomationChangesetOutputs computes the updated `changeset_id` (first
// created changeset) and optional `changeset_ids` (comma-separated list when
// more than one changeset is created in the same run) without losing earlier IDs.
func mergeAutomationChangesetOutputs(existing map[string]string, changesetID string) (primaryID, joinedIDs string) {
	changesetID = strings.TrimSpace(changesetID)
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

// unrecordAutomationRunChangeset removes an abandoned empty v0 changeset from
// the originating automation run's `changeset_id` / `changeset_ids` outputs so
// failed initial uploads do not shadow a subsequent successful changeset.
func (c *changesetCore) unrecordAutomationRunChangeset(ctx context.Context, account, changesetID string) {
	changesetID = strings.TrimSpace(changesetID)
	if changesetID == "" {
		return
	}
	run, ok := c.resolveActiveEphemeralAutomationRun(ctx, account)
	if !ok {
		return
	}
	primaryID, joinedIDs := removeAutomationChangesetOutputs(run.Outputs, changesetID)
	if primaryID == "" {
		if _, exists := run.Outputs["changeset_id"]; exists {
			_ = c.Automations.DeleteAutomationRunOutput(ctx, run.ID, "changeset_id")
		}
	} else if run.Outputs["changeset_id"] != primaryID {
		_ = c.Automations.SetAutomationRunOutput(ctx, run.ID, "changeset_id", primaryID)
	}
	if joinedIDs == "" {
		if _, exists := run.Outputs["changeset_ids"]; exists {
			_ = c.Automations.DeleteAutomationRunOutput(ctx, run.ID, "changeset_ids")
		}
	} else if run.Outputs["changeset_ids"] != joinedIDs {
		_ = c.Automations.SetAutomationRunOutput(ctx, run.ID, "changeset_ids", joinedIDs)
	}
}

func removeAutomationChangesetOutputs(existing map[string]string, removeID string) (primaryID, joinedIDs string) {
	removeID = strings.TrimSpace(removeID)
	var ids []string
	seen := map[string]bool{}
	add := func(raw string) {
		id := strings.TrimSpace(raw)
		if id == "" || id == removeID || seen[id] {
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
	if len(ids) == 0 {
		return "", ""
	}
	primaryID = ids[0]
	if len(ids) > 1 {
		joinedIDs = strings.Join(ids, ",")
	}
	return primaryID, joinedIDs
}
