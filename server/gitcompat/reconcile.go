package gitcompat

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
)

const gitEmptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// ReconcileMirror compares a slice's projected tree against the remote branch
// and, on explicit confirmation with a matching preview ID, appends either a
// tree-preserving marker commit (mode="marker") or a fast-forward sync commit
// matching Gitslice's files (mode="overwrite") using a compare-and-swap lease.
func (p *Projector) ReconcileMirror(ctx context.Context, req gitmirror.Reconciliation) (*corev1.ReconcileSliceGitMirrorResponse, error) {
	ref := req.Slice.GetRef()
	account, slug := ref.GetAccount(), ref.GetSlice()
	subdir, err := MirrorSubdir(req.Slice)
	if err != nil {
		return nil, err
	}
	repo, proj, err := p.ensureResolvedWithOptions(ctx, account, slug, req.Slice, true)
	if err != nil {
		return nil, err
	}
	work := filepath.Join(p.cacheRoot, ".mirrors", account, slug+".git")
	unlock := p.acquireLock(work)
	defer unlock()
	check := func() error {
		current, err := p.slices.Resolve(ctx, ref)
		if err != nil || current.GetId() != req.Slice.GetId() || current.GetArchived() || current.GetDefinitionHash() != req.Slice.GetDefinitionHash() {
			return gitmirror.ErrReconcileStale
		}
		_, latest, err := p.ensureResolvedWithOptions(ctx, account, slug, current, true)
		if err != nil {
			return err
		}
		if latest.GitCommitID != proj.GitCommitID {
			return gitmirror.ErrReconcileStale
		}
		return req.BeforePush()
	}
	hydrate := func(ctx context.Context, ids []string) error {
		if p.blobs == nil {
			return fmt.Errorf("%d file(s) are missing and the server has no blob store", len(ids))
		}
		unlockHydrate := p.lockHydrate(repo)
		defer unlockHydrate()
		return p.hydrate(ctx, repo, ids)
	}
	return reconcileRepo(ctx, repo, work, subdir, proj, req, check, hydrate)
}

func reconcileRepo(
	ctx context.Context,
	repo, work, subdir string,
	proj *Projection,
	req gitmirror.Reconciliation,
	check func() error,
	hydrate func(ctx context.Context, ids []string) error,
) (*corev1.ReconcileSliceGitMirrorResponse, error) {
	native, ok := proj.NativeCommitFor(proj.GitCommitID)
	if !ok || native == "" {
		return nil, gitmirror.ErrReconcileUnsafe
	}
	mode, err := gitmirror.NormalizeReconcileMode(req.Mode)
	if err != nil {
		return nil, gitmirror.ErrReconcileUnsafe
	}
	if err := prepareMirrorWork(ctx, work, repo); err != nil {
		return nil, err
	}
	target := req.Target
	env, redact := mirrorRemoteEnv(MirrorTarget{
		URL: target.URL, Branch: target.Branch, Username: target.Username,
		Token: target.Token, Resolve: target.Resolve, AllowLocal: target.AllowLocal,
	})
	git := func(args ...string) (string, error) {
		out, err := gitOutput(ctx, work, nil, args...)
		return strings.TrimSpace(out), err
	}
	sourceTree := func(source string) (string, error) {
		spec := source + "^{tree}"
		if trimmed := strings.Trim(subdir, "/"); trimmed != "" {
			spec = source + ":" + trimmed
			tree, err := git("rev-parse", "--verify", "-q", spec)
			if err != nil {
				return gitEmptyTree, nil
			}
			return tree, nil
		}
		return git("rev-parse", "--verify", spec)
	}

	// The exporter fetches the remote into the isolated work repo.
	_, err = gitmirror.Run(ctx, gitmirror.Config{
		Dir: work, Remote: target.URL, Branch: target.Branch, RemoteEnv: env,
		Redact: redact, Subdir: subdir, Push: false,
	})
	if err == nil {
		// Remote is not diverged: a normal fast-forward push can succeed.
		if req.PreviewID != "" {
			return nil, gitmirror.ErrReconcileStale
		}
		source, srcErr := git("rev-parse", "--verify", gitmirror.SourceBranchRef)
		if srcErr != nil || source != proj.GitCommitID {
			return nil, gitmirror.ErrReconcileStale
		}
		remoteHead, _ := git("rev-parse", "--verify", "refs/mirror/target^{commit}")
		treesMatch := false
		if remoteHead != "" {
			tree, tErr := sourceTree(source)
			remoteTree, rtErr := git("rev-parse", "--verify", remoteHead+"^{tree}")
			if tErr == nil && rtErr == nil {
				treesMatch = tree == remoteTree
			}
		}
		return &corev1.ReconcileSliceGitMirrorResponse{
			Url:              target.URL,
			Branch:           target.Branch,
			RemoteHead:       remoteHead,
			NativeCommit:     native,
			TreesMatch:       treesMatch,
			State:            gitmirror.ReconcileStateAlreadySyncable,
			LastPushedCommit: req.LastPush,
		}, nil
	}
	if !errors.Is(err, gitmirror.ErrDiverged) {
		return nil, err
	}

	source, err := git("rev-parse", "--verify", gitmirror.SourceBranchRef)
	if err != nil || source != proj.GitCommitID {
		return nil, gitmirror.ErrReconcileStale
	}
	remote, err := git("rev-parse", "--verify", "refs/mirror/target^{commit}")
	if err != nil {
		return nil, err
	}

	state := gitmirror.ReconcileStateDiverged
	var ahead int64
	switch {
	case req.LastPush == "":
		state = gitmirror.ReconcileStateNoPriorPush
	case remote == req.LastPush:
		state = gitmirror.ReconcileStateDiverged
	default:
		if _, ancErr := git("merge-base", "--is-ancestor", req.LastPush, remote); ancErr != nil {
			state = gitmirror.ReconcileStateHistoryRewritten
		} else {
			count, countErr := git("rev-list", "--count", req.LastPush+".."+remote)
			if countErr != nil {
				return nil, countErr
			}
			ahead, countErr = strconv.ParseInt(count, 10, 32)
			if countErr != nil {
				return nil, countErr
			}
		}
	}

	tree, err := sourceTree(source)
	if err != nil {
		return nil, err
	}
	remoteTree, err := git("rev-parse", "--verify", remote+"^{tree}")
	if err != nil {
		return nil, err
	}
	treesMatch := tree == remoteTree
	out := &corev1.ReconcileSliceGitMirrorResponse{
		Url:              target.URL,
		Branch:           target.Branch,
		RemoteHead:       remote,
		NativeCommit:     native,
		RemoteCommits:    int32(ahead),
		TreesMatch:       treesMatch,
		State:            state,
		LastPushedCommit: req.LastPush,
	}

	// Snapshot identifiers are domain-separated by mode and bind every server-side
	// input. Both calls require owner access, and every field is recomputed.
	snapshotBase := strings.Join([]string{
		req.Slice.GetId(), req.Slice.GetDefinitionHash(), target.URL, target.Branch,
		target.Username, req.TokenSecret, req.LastPush, remote, source, native, tree, remoteTree, state,
	}, "\x00")
	markerID := fmt.Sprintf("%x", sha256.Sum256([]byte("marker\x00"+snapshotBase)))
	overwriteID := fmt.Sprintf("%x", sha256.Sum256([]byte("overwrite\x00"+snapshotBase)))

	if req.PreviewID == "" {
		if treesMatch {
			out.PreviewId = markerID
		} else {
			out.OverwritePreviewId = overwriteID
		}
		return out, nil
	}

	identity := []string{
		"GIT_AUTHOR_NAME=Gitslice", "GIT_AUTHOR_EMAIL=mirror@gitslice.invalid",
		"GIT_COMMITTER_NAME=Gitslice", "GIT_COMMITTER_EMAIL=mirror@gitslice.invalid",
	}

	if mode == gitmirror.ReconcileModeOverwrite {
		if treesMatch || req.PreviewID != overwriteID {
			return nil, gitmirror.ErrReconcileStale
		}
		if err := check(); err != nil {
			return nil, err
		}
		// Append a single fast-forward sync commit whose tree matches Gitslice
		// and whose sole parent is the reviewed remote tip. This preserves
		// remote history and works under branch rulesets that forbid force-pushes.
		msg := "Sync Gitslice snapshot to mirror\n\nGitslice-Commit: " + native + "\n"
		raw, err := gitOutputInput(ctx, work, identity, []byte(msg), "commit-tree", tree, "-p", remote)
		if err != nil {
			return nil, err
		}
		syncCommit := strings.TrimSpace(raw)
		if hydrate != nil {
			missingOut, err := gitOutputInput(ctx, work, nil, []byte(syncCommit+"\n^"+remote+"\n"), "rev-list", "--objects", "--missing=print", "--stdin")
			if err != nil {
				return nil, err
			}
			var missing []string
			for _, line := range strings.Split(missingOut, "\n") {
				if strings.HasPrefix(line, "?") {
					missing = append(missing, strings.TrimSpace(line[1:]))
				}
			}
			if len(missing) > 0 {
				if err := hydrate(ctx, missing); err != nil {
					return nil, err
				}
			}
		}
		branch := "refs/heads/" + target.Branch
		if _, err = gitOutput(ctx, work, env, "push", "--quiet", "--no-follow-tags", "--force-with-lease="+branch+":"+remote, "--", target.URL, syncCommit+":"+branch); err != nil {
			return nil, gitmirror.ErrReconcilePush
		}
		out.MarkerCommit = syncCommit
		return out, nil
	}

	if !treesMatch {
		return nil, gitmirror.ErrReconcileMismatch
	}
	if req.PreviewID != markerID {
		return nil, gitmirror.ErrReconcileStale
	}
	if err := check(); err != nil {
		return nil, err
	}
	// Use the exact remote tree and the reviewed tip as the sole parent. The
	// explicit lease is a compare-and-swap against concurrent rewinds/deletes
	// as well as new commits. No other ref or tag is part of the push.
	msg := "Reconcile identical Gitslice snapshot\n\nGitslice-Commit: " + native + "\n"
	raw, err := gitOutputInput(ctx, work, identity, []byte(msg), "commit-tree", remoteTree, "-p", remote)
	if err != nil {
		return nil, err
	}
	marker := strings.TrimSpace(raw)
	branch := "refs/heads/" + target.Branch
	if _, err = gitOutput(ctx, work, env, "push", "--quiet", "--no-follow-tags", "--force-with-lease="+branch+":"+remote, "--", target.URL, marker+":"+branch); err != nil {
		return nil, gitmirror.ErrReconcilePush
	}
	out.MarkerCommit = marker
	return out, nil
}
