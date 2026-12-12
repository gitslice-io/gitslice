package service

import (
	"context"
	"errors"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/keylock"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/analytics"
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
	AgentPause      storage.AgentPauseStore
	ObjectStore     ObjectStore
	Analytics       analytics.Client
	validator       diffValidator
	dispatcher      *checkDispatcher
	blobService     *BlobService
	gitMirrorRunner *gitmirror.Runner
	mergeLocks      keylock.Locker
	diffFlight      singleflight.Group
	Leases          storage.LeaseCoordinator
	NodeID          string
}

// requireNotFollowerProtected blocks direct submission onto the default target
// when either the changeset's authoring slice or any slice covering its touched
// paths is configured in Git follower mode. Draft changesets and draft-branch
// mirroring (MirrorChangesets) remain allowed so teams can land via GitHub PRs.
func (c *changesetCore) requireNotFollowerProtected(ctx context.Context, cs *corev1.Changeset) error {
	if c == nil || c.gitMirrorRunner == nil || c.gitMirrorRunner.Mirrors == nil || cs == nil {
		return nil
	}
	if target := strings.TrimSpace(cs.GetTargetRef()); target != "" && !storage.IsValidTargetRef(target) {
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
	if len(pathSet) == 0 || c.Slices == nil {
		return nil
	}
	allPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)
	covering, err := c.Slices.CoveringIDsByPath(ctx, allPaths)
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
