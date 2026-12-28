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

// ReconcileMirror never publishes a projection or speculative commits. Only
// a confirmed match can append a single, tree-preserving remote commit.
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
	return reconcileRepo(ctx, repo, work, subdir, proj, req, check)
}

func reconcileRepo(ctx context.Context, repo, work, subdir string, proj *Projection, req gitmirror.Reconciliation, check func() error) (*corev1.ReconcileSliceGitMirrorResponse, error) {
	native, ok := proj.NativeCommitFor(proj.GitCommitID)
	if !ok || native == "" || req.LastPush == "" {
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
	// The exporter fetches the remote into the isolated work repo. A normal
	// fast-forward, missing branch, or network error is never a reconciliation.
	_, err := gitmirror.Run(ctx, gitmirror.Config{
		Dir: work, Remote: target.URL, Branch: target.Branch, RemoteEnv: env,
		Redact: redact, Subdir: subdir, Push: false,
	})
	if err == nil {
		return nil, gitmirror.ErrReconcileUnsafe
	}
	if !errors.Is(err, gitmirror.ErrDiverged) {
		return nil, err
	}
	git := func(args ...string) (string, error) {
		out, err := gitOutput(ctx, work, nil, args...)
		return strings.TrimSpace(out), err
	}
	source, err := git("rev-parse", "--verify", gitmirror.SourceBranchRef)
	if err != nil || source != proj.GitCommitID {
		return nil, gitmirror.ErrReconcileStale
	}
	remote, err := git("rev-parse", "--verify", "refs/mirror/target^{commit}")
	if err != nil {
		return nil, err
	}
	if remote == req.LastPush {
		return nil, gitmirror.ErrReconcileUnsafe
	}
	if _, err = git("merge-base", "--is-ancestor", req.LastPush, remote); err != nil {
		return nil, gitmirror.ErrReconcileUnsafe
	}
	count, err := git("rev-list", "--count", req.LastPush+".."+remote)
	if err != nil {
		return nil, err
	}
	ahead, err := strconv.ParseInt(count, 10, 32)
	if err != nil {
		return nil, err
	}
	spec := source + "^{tree}"
	if subdir != "" {
		spec = source + ":" + subdir
	}
	tree, err := git("rev-parse", "--verify", spec)
	if err != nil {
		return nil, err
	}
	remoteTree, err := git("rev-parse", "--verify", remote+"^{tree}")
	if err != nil {
		return nil, err
	}
	out := &corev1.ReconcileSliceGitMirrorResponse{
		Url: target.URL, Branch: target.Branch, RemoteHead: remote,
		NativeCommit: native, RemoteCommits: int32(ahead), TreesMatch: tree == remoteTree,
	}
	if !out.TreesMatch {
		if req.PreviewID != "" {
			return nil, gitmirror.ErrReconcileMismatch
		}
		return out, nil
	}
	// This is a snapshot identifier, not authorization. Both calls require
	// owner access, and every field is recomputed on the server.
	snapshot := strings.Join([]string{
		req.Slice.GetId(), req.Slice.GetDefinitionHash(), target.URL, target.Branch,
		target.Username, req.TokenSecret, req.LastPush, remote, source, native, tree,
	}, "\x00")
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(snapshot)))
	if req.PreviewID == "" {
		out.PreviewId = id
		return out, nil
	}
	if req.PreviewID != id {
		return nil, gitmirror.ErrReconcileStale
	}
	if err := check(); err != nil {
		return nil, err
	}
	// Use the exact remote tree and the reviewed tip as the sole parent. The
	// explicit lease is a compare-and-swap against concurrent rewinds/deletes
	// as well as new commits. No other ref or tag is part of the push.
	msg := "Reconcile identical Gitslice snapshot\n\nGitslice-Commit: " + native + "\n"
	identity := []string{
		"GIT_AUTHOR_NAME=Gitslice", "GIT_AUTHOR_EMAIL=mirror@gitslice.invalid",
		"GIT_COMMITTER_NAME=Gitslice", "GIT_COMMITTER_EMAIL=mirror@gitslice.invalid",
	}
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
