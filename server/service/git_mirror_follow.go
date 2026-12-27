package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/contracts/keylock"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitcompat"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/gitimport"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/storage"
)

// GitMirrorPuller ingests commits from a followed Git repository into a
// Gitslice slice via gitmirror.FollowRepo + gitimport + PublishGitImportBatch,
// automatically hydrating Git LFS objects and pinned Git submodules.
type GitMirrorPuller struct {
	Auth                storage.AccountRefLookup
	Slices              storage.SliceStore
	Repository          storage.RepositoryStore
	Blobs               storage.BlobStore
	Changesets          storage.ChangesetStore
	ObjectStore         ObjectStore
	CacheRoot           string
	MaxCommits          int
	OutboundPolicy      outbound.Policy
	AllowPrivateTargets bool
	OnCommitPublished   func(targetRef string)

	workLocks keylock.Locker
}

func (p *GitMirrorPuller) policy(target gitmirror.Target) outbound.Policy {
	pol := p.OutboundPolicy
	if p.AllowPrivateTargets || target.AllowLocal {
		pol.AllowPrivate = true
	}
	return pol
}

// Pull implements gitmirror.PullFunc.
func (p *GitMirrorPuller) Pull(ctx context.Context, account, sliceSlug string, target gitmirror.Target, state gitmirror.FollowState) (*gitmirror.PullResult, error) {
	if p == nil || p.Slices == nil || p.Repository == nil || p.Blobs == nil || p.Changesets == nil || p.ObjectStore == nil {
		return nil, errors.New("follower puller is not configured")
	}
	if strings.TrimSpace(p.CacheRoot) == "" {
		return nil, errors.New("follower cache root is required")
	}

	slice, err := p.Slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: sliceSlug})
	if err != nil {
		return nil, err
	}
	subdir, err := gitcompat.MirrorSubdir(slice)
	if err != nil {
		return nil, err
	}
	if subdir == "" {
		return nil, errors.New("follow mode requires a slice with a single root folder")
	}
	mountPath, err := paths.Canonical("/" + subdir)
	if err != nil {
		return nil, err
	}

	workDir := filepath.Join(p.CacheRoot, ".followers", account, sliceSlug+".git")
	subCacheBase := filepath.Join(p.CacheRoot, ".followers", account, sliceSlug+".submodules")
	unlock := p.workLocks.Lock(workDir)
	defer unlock()

	env, redact := gitmirror.RemoteEnv(target)
	followRes, err := gitmirror.FollowRepo(ctx, gitmirror.FollowConfig{
		WorkDir:    workDir,
		Remote:     target.URL,
		Branch:     target.Branch,
		LastGitSHA: state.LastGitSHA,
		MaxCommits: p.MaxCommits,
		RemoteEnv:  env,
		Redact:     redact,
	})
	if err != nil {
		return nil, err
	}
	if followRes.RemoteHead == "" {
		return &gitmirror.PullResult{Subdir: subdir}, nil
	}
	if followRes.UpToDate {
		return &gitmirror.PullResult{
			Head:           followRes.RemoteHead,
			NativeCommitID: state.LastNativeCommitID,
			Subdir:         subdir,
		}, nil
	}

	var specs []storage.GitImportCommitSpec
	known := gitimport.KnownBlobs{}

	if followRes.SnapshotOnly {
		spec, curNative, noChanges, err := p.buildSnapshotCommitSpec(ctx, slice, workDir, subCacheBase, mountPath, target, followRes.RemoteHead, known)
		if err != nil {
			return nil, err
		}
		if noChanges {
			return &gitmirror.PullResult{
				Head:           followRes.RemoteHead,
				NativeCommitID: curNative,
				ForceReset:     followRes.ForceReset,
				Subdir:         subdir,
			}, nil
		}
		specs = []storage.GitImportCommitSpec{spec}
	} else {
		specs, err = p.buildIncrementalCommitSpecs(ctx, slice, workDir, subCacheBase, mountPath, target, state.LastGitSHA, followRes.Commits, known)
		if err != nil {
			return nil, err
		}
	}

	targetRef, err := storage.ResolveSliceDefaultTargetRef(ctx, p.Auth, slice)
	if err != nil {
		return nil, err
	}

	if len(specs) == 0 {
		ref, err := p.Repository.GetRef(ctx, targetRef)
		if err != nil {
			return nil, err
		}
		return &gitmirror.PullResult{
			Head:           followRes.RemoteHead,
			NativeCommitID: ref.GetCommitId(),
			MoreRemaining:  followRes.MoreRemaining,
			ForceReset:     followRes.ForceReset,
			Subdir:         subdir,
		}, nil
	}

	authorSubject := strings.TrimSpace(state.AuthorSubjectID)
	var importID string
	if authorSubject != "" {
		rec, err := p.Repository.GetOrCreateGitImport(
			ctx,
			authorSubject,
			target.URL,
			mountPath,
			slice.GetRef(),
			slice.GetId(),
			targetRef,
			storage.GitMirrorModeFollow,
			len(specs),
		)
		if err != nil {
			return nil, fmt.Errorf("create follow import record: %w", err)
		}
		importID = rec.ID
	}

	published, err := p.Changesets.PublishGitImportBatch(ctx, storage.GitImportBatchInput{
		ImportID:  importID,
		SubjectID: authorSubject,
		SliceID:   slice.GetId(),
		TargetRef: targetRef,
		Commits:   specs,
	})
	if err != nil {
		return nil, fmt.Errorf("publish followed commits: %w", err)
	}
	if len(published) > 0 && p.OnCommitPublished != nil {
		p.OnCommitPublished(targetRef)
	}
	if drainer, ok := p.Changesets.(storage.DerivedIndexStore); ok {
		if err := drainer.WaitForOutboxDrain(ctx); err != nil {
			return nil, fmt.Errorf("drain follow index outbox: %w", err)
		}
	}

	finalNative := state.LastNativeCommitID
	var importedCommits []gitmirror.ImportedCommit
	if len(published) > 0 {
		finalNative = published[len(published)-1].NativeCommitID
		if importID != "" {
			_ = p.Repository.CompleteGitImport(ctx, importID, finalNative)
		}
		msgBySHA := make(map[string]string, len(specs))
		for _, spec := range specs {
			msgBySHA[spec.GitCommitID] = spec.FullMessage
		}
		importedCommits = make([]gitmirror.ImportedCommit, 0, len(published))
		for _, pub := range published {
			importedCommits = append(importedCommits, gitmirror.ImportedCommit{
				GitSHA:         pub.GitCommitID,
				NativeCommitID: pub.NativeCommitID,
				FullMessage:    msgBySHA[pub.GitCommitID],
			})
		}
	}
	return &gitmirror.PullResult{
		Head:            followRes.RemoteHead,
		NativeCommitID:  finalNative,
		Imported:        len(published),
		ImportedCommits: importedCommits,
		MoreRemaining:   followRes.MoreRemaining,
		ForceReset:      followRes.ForceReset,
		Subdir:          subdir,
	}, nil
}

func (p *GitMirrorPuller) buildSnapshotCommitSpec(
	ctx context.Context,
	slice *corev1.Slice,
	workDir, subCacheBase, mountPath string,
	target gitmirror.Target,
	commitSHA string,
	known gitimport.KnownBlobs,
) (storage.GitImportCommitSpec, string, bool, error) {
	targetRef, err := storage.ResolveSliceDefaultTargetRef(ctx, p.Auth, slice)
	if err != nil {
		return storage.GitImportCommitSpec{}, "", false, err
	}
	ref, err := p.Repository.GetRef(ctx, targetRef)
	if err != nil {
		return storage.GitImportCommitSpec{}, "", false, err
	}
	files, err := p.Repository.ListFiles(ctx, ref.GetCommitId(), mountPath)
	if err != nil {
		return storage.GitImportCommitSpec{}, "", false, err
	}
	previous := make(gitimport.Snapshot, len(files))
	for _, f := range files {
		previous[f.Path] = gitimport.File{
			Path:        f.Path,
			BlobID:      f.BlobID,
			ContentHash: f.ContentHash,
			Mode:        f.Mode,
			Size:        f.Size,
		}
	}

	meta, err := gitimport.ReadCommitMetadata(ctx, workDir, commitSHA)
	if err != nil {
		return storage.GitImportCommitSpec{}, "", false, fmt.Errorf("read git commit %s metadata: %w", commitSHA, err)
	}
	snapshot, blobIDs, err := gitimport.SnapshotMetadata(ctx, workDir, commitSHA, mountPath)
	if err != nil {
		return storage.GitImportCommitSpec{}, "", false, fmt.Errorf("read git tree %s: %w", commitSHA, err)
	}
	if err := gitimport.StreamAndUploadBlobs(ctx, p.Blobs, p.ObjectStore, workDir, slice.GetId(), snapshot, blobIDs, known, nil); err != nil {
		return storage.GitImportCommitSpec{}, "", false, fmt.Errorf("upload blobs for %s: %w", commitSHA, err)
	}
	if err := p.hydrateSnapshotLFS(ctx, slice.GetId(), workDir, commitSHA, target, snapshot, known); err != nil {
		return storage.GitImportCommitSpec{}, "", false, fmt.Errorf("hydrate LFS for %s: %w", commitSHA, err)
	}
	if err := p.materializeSubmodules(ctx, slice, workDir, commitSHA, mountPath, target, subCacheBase, snapshot, known, 0, map[string]bool{}); err != nil {
		return storage.GitImportCommitSpec{}, "", false, fmt.Errorf("materialize submodules for %s: %w", commitSHA, err)
	}

	// Preserve Gitslice-native .gitslice/** files that are absent from the
	// upstream Git tree so snapshot fallbacks (initial sync or force-push)
	// never wipe automations, checks, owners, or codeintel configs.
	for path, file := range previous {
		if !gitslicecfg.TouchesGitslice(path) {
			continue
		}
		if _, existsInGit := snapshot[path]; !existsInGit {
			snapshot[path] = file
		}
	}

	edits := gitimport.DiffSnapshots(previous, snapshot)
	if len(edits) == 0 {
		return storage.GitImportCommitSpec{}, ref.GetCommitId(), true, nil
	}
	return buildFollowCommitSpec(commitSHA, 1, meta, edits), ref.GetCommitId(), false, nil
}

func (p *GitMirrorPuller) buildIncrementalCommitSpecs(
	ctx context.Context,
	slice *corev1.Slice,
	workDir, subCacheBase, mountPath string,
	target gitmirror.Target,
	prevSHA string,
	commits []string,
	known gitimport.KnownBlobs,
) ([]storage.GitImportCommitSpec, error) {
	specs := make([]storage.GitImportCommitSpec, 0, len(commits))
	currentPrev := prevSHA
	for i, sha := range commits {
		meta, err := gitimport.ReadCommitMetadata(ctx, workDir, sha)
		if err != nil {
			return nil, fmt.Errorf("read git commit %s metadata: %w", sha, err)
		}
		deleted, upsertGitPaths, snapshot, blobIDs, err := gitimport.DeltaMetadata(ctx, workDir, currentPrev, sha, mountPath)
		if err != nil {
			return nil, fmt.Errorf("read git delta %s..%s: %w", currentPrev, sha, err)
		}
		if err := gitimport.StreamAndUploadBlobs(ctx, p.Blobs, p.ObjectStore, workDir, slice.GetId(), snapshot, blobIDs, known, nil); err != nil {
			return nil, fmt.Errorf("upload blobs for %s: %w", sha, err)
		}
		if err := p.hydrateSnapshotLFS(ctx, slice.GetId(), workDir, sha, target, snapshot, known); err != nil {
			return nil, fmt.Errorf("hydrate LFS for %s: %w", sha, err)
		}
		edits, err := gitimport.DeltaEditsFromSnapshot(mountPath, deleted, upsertGitPaths, snapshot)
		if err != nil {
			return nil, fmt.Errorf("build edits for %s: %w", sha, err)
		}

		subEdits, err := p.incrementalSubmoduleEdits(ctx, slice, workDir, subCacheBase, mountPath, target, currentPrev, sha, known)
		if err != nil {
			return nil, fmt.Errorf("sync submodules for %s: %w", sha, err)
		}
		if len(subEdits) > 0 {
			edits = mergeFollowFileEdits(edits, subEdits)
		}

		currentPrev = sha
		if len(edits) == 0 {
			continue
		}
		specs = append(specs, buildFollowCommitSpec(sha, i+1, meta, edits))
	}
	return specs, nil
}

// hydrateSnapshotLFS detects Git LFS pointer files in snapshot, resolves their
// real binary objects via Git LFS Batch API (or local LFS store), and swaps the
// snapshot entries to point at the hydrated Gitslice blobs.
func (p *GitMirrorPuller) hydrateSnapshotLFS(
	ctx context.Context,
	sliceID, repoDir, commitSHA string,
	target gitmirror.Target,
	snapshot gitimport.Snapshot,
	known gitimport.KnownBlobs,
) error {
	if len(snapshot) == 0 {
		return nil
	}
	candidateIDs := make([]string, 0)
	seenCand := map[string]struct{}{}
	for _, f := range snapshot {
		if f.GitBlobID == "" || f.Mode == 0o120000 || f.Size <= 0 || f.Size > gitmirror.MaxLFSPointerBytes {
			continue
		}
		if _, dup := seenCand[f.GitBlobID]; dup {
			continue
		}
		seenCand[f.GitBlobID] = struct{}{}
		candidateIDs = append(candidateIDs, f.GitBlobID)
	}
	if len(candidateIDs) == 0 {
		return nil
	}
	rawBlobs, err := gitimport.BlobContents(ctx, repoDir, candidateIDs)
	if err != nil {
		return err
	}
	pointersByGitBlob := map[string]gitmirror.LFSPointer{}
	var pointers []gitmirror.LFSPointer
	for gitBlobID, data := range rawBlobs {
		if ptr, ok := gitmirror.ParseLFSPointer(data); ok {
			pointersByGitBlob[gitBlobID] = ptr
			pointers = append(pointers, ptr)
		}
	}
	if len(pointers) == 0 {
		return nil
	}

	var lfsConfigURL string
	if cfgBytes, err := gitimport.OutputBytes(ctx, repoDir, "show", commitSHA+":.lfsconfig"); err == nil {
		lfsConfigURL = gitmirror.ParseLFSConfigURL(cfgBytes)
	}

	hydrated, err := gitmirror.HydrateLFS(ctx, gitmirror.LFSHydrateConfig{
		Target:       target,
		LFSConfigURL: lfsConfigURL,
		Policy:       p.policy(target),
		SliceID:      sliceID,
		Blobs:        p.Blobs,
		Objects:      p.ObjectStore,
	}, pointers)
	if err != nil {
		return err
	}

	for pathKey, f := range snapshot {
		ptr, ok := pointersByGitBlob[f.GitBlobID]
		if !ok {
			continue
		}
		h, ok := hydrated[ptr.OID]
		if !ok {
			continue
		}
		f.BlobID = h.BlobID
		f.ContentHash = h.ContentHash
		f.Size = h.Size
		snapshot[pathKey] = f
		if known != nil {
			known[f.GitBlobID] = gitimport.File{
				BlobID:      h.BlobID,
				ContentHash: h.ContentHash,
				Size:        h.Size,
			}
		}
	}
	return nil
}

// materializeSubmodules recursively fetches pinned 160000 submodule commits and
// merges their files (with LFS hydration) into snapshot under mountPath.
func (p *GitMirrorPuller) materializeSubmodules(
	ctx context.Context,
	slice *corev1.Slice,
	repoDir, commitSHA, mountPath string,
	parentTarget gitmirror.Target,
	subCacheBase string,
	snapshot gitimport.Snapshot,
	known gitimport.KnownBlobs,
	depth int,
	visited map[string]bool,
) error {
	if depth >= gitmirror.MaxSubmoduleDepth {
		return nil
	}
	rawTree, err := gitimport.OutputBytes(ctx, repoDir, "ls-tree", "-r", "-z", "--full-tree", commitSHA)
	if err != nil {
		return err
	}
	gitlinks := gitmirror.ParseGitlinks(rawTree)
	if len(gitlinks) == 0 {
		return nil
	}
	modBytes, err := gitimport.OutputBytes(ctx, repoDir, "show", commitSHA+":.gitmodules")
	if err != nil {
		slog.WarnContext(ctx, "submodule entries present without .gitmodules; skipping", "commit", commitSHA, "count", len(gitlinks))
		return nil
	}
	modURLs := gitmirror.ParseGitmodules(modBytes)
	policy := p.policy(parentTarget)

	for _, gl := range gitlinks {
		rawURL := modURLs[gl.Path]
		if rawURL == "" {
			slog.WarnContext(ctx, "skipping submodule missing from .gitmodules", "path", gl.Path, "commit", gl.CommitSHA)
			continue
		}
		subSnap, err := p.loadSubmoduleSnapshot(ctx, slice, parentTarget, policy, subCacheBase, mountPath, gl.Path, rawURL, gl.CommitSHA, known, depth+1, visited)
		if err != nil {
			return err
		}
		for k, v := range subSnap {
			snapshot[k] = v
		}
	}
	return nil
}

func (p *GitMirrorPuller) loadSubmoduleSnapshot(
	ctx context.Context,
	slice *corev1.Slice,
	parentTarget gitmirror.Target,
	policy outbound.Policy,
	subCacheBase, mountPath, subRelPath, rawURL, commitSHA string,
	known gitimport.KnownBlobs,
	depth int,
	visited map[string]bool,
) (gitimport.Snapshot, error) {
	subURL, err := gitmirror.ResolveSubmoduleURL(parentTarget.URL, rawURL, policy)
	if err != nil {
		return nil, fmt.Errorf("submodule %s: %w", subRelPath, err)
	}
	visitKey := subURL + "\x00" + commitSHA
	if visited[visitKey] {
		return nil, nil
	}
	visited[visitKey] = true
	defer delete(visited, visitKey)

	subTarget, err := gitmirror.SubmoduleTarget(ctx, parentTarget, subURL, policy)
	if err != nil {
		return nil, fmt.Errorf("submodule %s (%s): %w", subRelPath, subURL, err)
	}
	subWorkDir := gitmirror.SubmoduleCacheDir(subCacheBase, subURL)
	unlock := p.workLocks.Lock(subWorkDir)
	fetchErr := gitmirror.FetchSubmoduleCommit(ctx, subWorkDir, subTarget, commitSHA)
	unlock()
	if fetchErr != nil {
		return nil, fmt.Errorf("submodule %s (%s@%s): %w", subRelPath, subURL, commitSHA, fetchErr)
	}

	subMountPath, err := paths.FromWorkspacePath(mountPath, subRelPath)
	if err != nil {
		return nil, err
	}
	subSnap, blobIDs, err := gitimport.SnapshotMetadata(ctx, subWorkDir, commitSHA, subMountPath)
	if err != nil {
		return nil, fmt.Errorf("read submodule %s tree %s: %w", subRelPath, commitSHA, err)
	}
	if err := gitimport.StreamAndUploadBlobs(ctx, p.Blobs, p.ObjectStore, subWorkDir, slice.GetId(), subSnap, blobIDs, known, nil); err != nil {
		return nil, fmt.Errorf("upload submodule %s blobs: %w", subRelPath, err)
	}
	if err := p.hydrateSnapshotLFS(ctx, slice.GetId(), subWorkDir, commitSHA, subTarget, subSnap, known); err != nil {
		return nil, fmt.Errorf("hydrate submodule %s LFS: %w", subRelPath, err)
	}
	if err := p.materializeSubmodules(ctx, slice, subWorkDir, commitSHA, subMountPath, subTarget, subCacheBase, subSnap, known, depth, visited); err != nil {
		return nil, err
	}
	return subSnap, nil
}

type submoduleDelta struct {
	path   string
	oldSHA string
	newSHA string
}

// parseSubmoduleDiffRaw parses `git diff-tree -r -z --no-commit-id --raw` output
// and returns every added, updated, or deleted 160000 submodule entry.
func parseSubmoduleDiffRaw(raw []byte) []submoduleDelta {
	parts := bytes.Split(raw, []byte{0})
	var out []submoduleDelta
	for i := 0; i+1 < len(parts); i += 2 {
		meta := strings.TrimSpace(string(parts[i]))
		if !strings.HasPrefix(meta, ":") {
			continue
		}
		fields := strings.Fields(meta[1:])
		if len(fields) < 5 {
			continue
		}
		oldMode, newMode, oldSHA, newSHA := fields[0], fields[1], fields[2], fields[3]
		if oldMode != "160000" && newMode != "160000" {
			continue
		}
		p := strings.Trim(string(parts[i+1]), "/")
		if p == "" {
			continue
		}
		delta := submoduleDelta{path: p}
		if oldMode == "160000" {
			delta.oldSHA = oldSHA
		}
		if newMode == "160000" {
			delta.newSHA = newSHA
		}
		out = append(out, delta)
	}
	return out
}

func (p *GitMirrorPuller) incrementalSubmoduleEdits(
	ctx context.Context,
	slice *corev1.Slice,
	workDir, subCacheBase, mountPath string,
	parentTarget gitmirror.Target,
	prevSHA, commitSHA string,
	known gitimport.KnownBlobs,
) ([]*corev1.FileEdit, error) {
	rawDiff, err := gitimport.OutputBytes(ctx, workDir, "diff-tree", "-r", "-z", "--no-commit-id", "--raw", prevSHA, commitSHA)
	if err != nil {
		return nil, err
	}
	deltas := parseSubmoduleDiffRaw(rawDiff)
	if len(deltas) == 0 {
		return nil, nil
	}

	var oldMods, newMods map[string]string
	if b, err := gitimport.OutputBytes(ctx, workDir, "show", prevSHA+":.gitmodules"); err == nil {
		oldMods = gitmirror.ParseGitmodules(b)
	}
	if b, err := gitimport.OutputBytes(ctx, workDir, "show", commitSHA+":.gitmodules"); err == nil {
		newMods = gitmirror.ParseGitmodules(b)
	}
	policy := p.policy(parentTarget)

	var allEdits []*corev1.FileEdit
	for _, d := range deltas {
		oldSnap := gitimport.Snapshot{}
		newSnap := gitimport.Snapshot{}
		if d.oldSHA != "" {
			rawURL := oldMods[d.path]
			if rawURL == "" {
				rawURL = newMods[d.path]
			}
			if rawURL != "" {
				loaded, err := p.loadSubmoduleSnapshot(ctx, slice, parentTarget, policy, subCacheBase, mountPath, d.path, rawURL, d.oldSHA, known, 1, map[string]bool{})
				if err != nil {
					return nil, err
				}
				oldSnap = loaded
			}
		}
		if d.newSHA != "" {
			rawURL := newMods[d.path]
			if rawURL == "" {
				rawURL = oldMods[d.path]
			}
			if rawURL == "" {
				slog.WarnContext(ctx, "skipping submodule update missing from .gitmodules", "path", d.path, "commit", d.newSHA)
				continue
			}
			loaded, err := p.loadSubmoduleSnapshot(ctx, slice, parentTarget, policy, subCacheBase, mountPath, d.path, rawURL, d.newSHA, known, 1, map[string]bool{})
			if err != nil {
				return nil, err
			}
			newSnap = loaded
		}
		allEdits = append(allEdits, gitimport.DiffSnapshots(oldSnap, newSnap)...)
	}
	return allEdits, nil
}

func mergeFollowFileEdits(base, extra []*corev1.FileEdit) []*corev1.FileEdit {
	byPath := make(map[string]*corev1.FileEdit, len(base)+len(extra))
	for _, e := range base {
		if e != nil && e.Path != "" {
			byPath[e.Path] = e
		}
	}
	for _, e := range extra {
		if e != nil && e.Path != "" {
			byPath[e.Path] = e
		}
	}
	out := make([]*corev1.FileEdit, 0, len(byPath))
	for _, e := range byPath {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path == out[j].Path {
			return out[i].Op < out[j].Op
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func buildFollowCommitSpec(sha string, pos int, meta gitimport.CommitMeta, edits []*corev1.FileEdit) storage.GitImportCommitSpec {
	changedSet := make(map[string]struct{}, len(edits))
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		if edit.Path != "" {
			changedSet[edit.Path] = struct{}{}
		}
		if edit.OldPath != "" {
			changedSet[edit.OldPath] = struct{}{}
		}
	}
	changedPaths := make([]string, 0, len(changedSet))
	for p := range changedSet {
		changedPaths = append(changedPaths, p)
	}
	sort.Strings(changedPaths)
	title := strings.TrimSpace(meta.Subject)
	if title == "" {
		title = "Sync git commit " + gitimport.ShortCommit(sha)
	}
	return storage.GitImportCommitSpec{
		GitCommitID:  sha,
		Position:     pos,
		Title:        title,
		Description:  meta.Body,
		FullMessage:  meta.FullMessage,
		AuthorName:   meta.AuthorName,
		AuthorEmail:  meta.AuthorEmail,
		AuthoredAt:   meta.AuthoredAt,
		ChangedPaths: changedPaths,
		FileEdits:    edits,
	}
}
