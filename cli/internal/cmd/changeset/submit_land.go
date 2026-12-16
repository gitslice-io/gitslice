package changeset

import (
	"context"
	"os"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// LandedByServerMerge reports whether the changeset landed as a patchset the
// server made by merging submitted onto a newer base, rather than as
// submitted itself.
func LandedByServerMerge(cs *corev1.Changeset, submitted string) bool {
	current := CurrentPatchset(cs)
	if current == nil || submitted == "" || current.GetId() == submitted {
		return false
	}
	return current.GetKind() == model.SubmitMergeKind || current.GetKind() == model.SubmitRegenerateKind
}

// LandedPatchset returns the patchset a submit landed: the one it expected,
// else the changeset's current one.
func LandedPatchset(cs *corev1.Changeset, patchsetID string) *corev1.Patchset {
	for _, patchset := range cs.GetPatchsets() {
		if patchset.GetId() == patchsetID {
			return patchset
		}
	}
	return CurrentPatchset(cs)
}

// PostSubmitBaseSnapshot computes the new eager workspace BaseSnapshot after a
// clean submit by applying the submitted patchset's FileEdits to the prior base
// snapshot rather than scanning the potentially dirty working tree.
func PostSubmitBaseSnapshot(app clibase.App, deps Deps, ws workspace.Config, landed *corev1.Patchset, refCommitID string) (workspace.BaseSnapshot, error) {
	prior, err := deps.readBaseSnapshot(app)
	if err != nil {
		return workspace.BaseSnapshot{}, err
	}
	cloned := make(map[string]workspace.BaseSnapshotFile, len(prior.Files))
	for p, f := range prior.Files {
		cloned[p] = f
	}
	next := workspace.BaseSnapshot{CommitID: refCommitID, Files: cloned}
	if landed != nil {
		if err := worktree.ApplyFileEditsToSnapshot(ws, &next, landed.GetFileEdits()); err != nil {
			return workspace.BaseSnapshot{}, err
		}
	}
	return next, nil
}

// ManifestSnapshot converts manifest into a workspace.BaseSnapshot.
func ManifestSnapshot(manifest *lazyfs.Manifest) workspace.BaseSnapshot {
	return ManifestSnapshotForWorkspace(workspace.Config{}, manifest)
}

// ManifestSnapshotForWorkspace converts manifest into a workspace.BaseSnapshot
// using ws's layout (flat or nested) for each entry's RelPath.
func ManifestSnapshotForWorkspace(ws workspace.Config, manifest *lazyfs.Manifest) workspace.BaseSnapshot {
	snapshot := workspace.BaseSnapshot{CommitID: manifest.CommitID(), Files: map[string]workspace.BaseSnapshotFile{}}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		rel := strings.TrimPrefix(entry.Path, "/")
		if ws.Layout != "" || len(ws.IncludedPaths) > 0 {
			if computed, err := worktree.RelPath(ws, entry.Path); err == nil {
				rel = computed
			}
		}
		snapshot.Files[entry.Path] = workspace.BaseSnapshotFile{
			Path:        entry.Path,
			RelPath:     rel,
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
			Size:        entry.Size,
		}
	})
	return snapshot
}

// LandLazyWorkspace moves a lazy workspace onto the commit its changeset
// landed in. Local changes the changeset carried leave the local layer: the
// new base has them, merged with whatever landed meanwhile. Changes made
// since the last gs create or gs modify stay local.
func LandLazyWorkspace(app clibase.App, deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, lazy LazyWorkspace, landed *corev1.Patchset, commitID string, state workspace.State) error {
	manifest, ok := PatchLazyManifestForCleanSubmit(deps, ctx, conn, cfg, ws, lazy, landed, commitID)
	if !ok {
		var err error
		manifest, err = lazy.ListingAt(ctx, conn, cfg, commitID)
		if err != nil {
			return err
		}
	}
	carried := map[string]string{}
	for _, edit := range landed.GetFileEdits() {
		switch edit.GetOp() {
		case "delete":
			carried[edit.GetPath()] = "delete"
		case "mkdir":
		default:
			if edit.GetOp() == "rename" {
				carried[edit.GetOldPath()] = "delete"
			}
			if edit.GetContentHash() != "" {
				carried[edit.GetPath()] = mountd.EditFingerprint(lazyfs.Edit{Op: "upsert", ContentHash: edit.GetContentHash(), Mode: edit.GetMode()})
			}
		}
	}
	if _, err := lazy.Rebase(manifest, func(edit lazyfs.Edit) mountd.Resolution {
		if carried[edit.Path] == mountd.EditFingerprint(edit) {
			return mountd.Resolution{Theirs: true}
		}
		return mountd.Resolution{Keep: true}
	}); err != nil {
		return err
	}
	return deps.commitWorkspaceBase(app, ws, state, ManifestSnapshotForWorkspace(ws, manifest))
}

// PatchLazyManifestForCleanSubmit builds and persists manifest-<commitID>
// locally by patching the workspace's current manifest with landed's FileEdits
// when the landed commit is a clean, non-merge fast-forward directly on top of
// lazy.BaseCommit(). Returns (nil, false) to fall back to Checkout whenever
// concurrent commits landed, the server merged/rewrote files, or local size or
// symlink metadata is unavailable.
func PatchLazyManifestForCleanSubmit(
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	lazy LazyWorkspace,
	landed *corev1.Patchset,
	commitID string,
) (*lazyfs.Manifest, bool) {
	oldCommitID := lazy.BaseCommit()
	if commitID == "" || oldCommitID == "" || commitID == oldCommitID || landed == nil || conn == nil {
		return nil, false
	}
	if landed.GetKind() == model.SubmitMergeKind || landed.GetKind() == model.SubmitRegenerateKind {
		return nil, false
	}
	if baseCommit := landed.GetBaseCommitId(); baseCommit != "" && baseCommit != oldCommitID {
		return nil, false
	}
	commit, err := corev1.NewRepositoryServiceClient(conn).GetCommit(deps.authContext(ctx, cfg), &corev1.GetCommitRequest{CommitId: commitID})
	if err != nil || commit == nil {
		return nil, false
	}
	parents := commit.GetParentIds()
	if len(parents) != 1 || parents[0] != oldCommitID {
		return nil, false
	}
	oldManifest, err := lazy.BaseManifest()
	if err != nil {
		return nil, false
	}
	cache, err := deps.objectCache()
	if err != nil {
		return nil, false
	}

	entriesByPath := map[string]lazyfs.BaseEntry{}
	sizeByHash := map[string]int64{}
	var walkManifest func(dir string)
	walkManifest = func(dir string) {
		children := oldManifest.Children(dir)
		if dir != "/" && len(children) == 0 {
			if dirEntry, ok := oldManifest.Lookup(dir); ok && dirEntry.Kind == lazyfs.KindDir {
				entriesByPath[dir] = dirEntry
			}
			return
		}
		for _, name := range children {
			child := "/" + name
			if dir != "/" {
				child = dir + "/" + name
			}
			entry, ok := oldManifest.Lookup(child)
			if !ok {
				continue
			}
			if entry.Kind == lazyfs.KindDir {
				walkManifest(child)
				continue
			}
			entriesByPath[entry.Path] = entry
			if entry.Kind == lazyfs.KindFile {
				sizeByHash[entry.ContentHash] = entry.Size
			}
		}
	}
	walkManifest("/")

	for _, edit := range landed.GetFileEdits() {
		if edit == nil {
			continue
		}
		p := edit.GetPath()
		if err := worktree.EnsureNotReservedGsPath(p); err != nil {
			return nil, false
		}
		if len(ws.IncludedPaths) > 0 && !paths.InAnyPrefix(ws.IncludedPaths, p) {
			return nil, false
		}
		if oldPath := edit.GetOldPath(); oldPath != "" {
			if err := worktree.EnsureNotReservedGsPath(oldPath); err != nil {
				return nil, false
			}
			if len(ws.IncludedPaths) > 0 && !paths.InAnyPrefix(ws.IncludedPaths, oldPath) {
				return nil, false
			}
		}
		switch edit.GetOp() {
		case "delete":
			delete(entriesByPath, p)
			prefix := strings.TrimRight(p, "/") + "/"
			for existing := range entriesByPath {
				if strings.HasPrefix(existing, prefix) {
					delete(entriesByPath, existing)
				}
			}
		case "mkdir":
			return nil, false
		case "rename":
			oldPath := edit.GetOldPath()
			oldTrim := strings.TrimRight(oldPath, "/")
			oldPrefix := oldTrim + "/"
			newTrim := strings.TrimRight(p, "/")
			moved := map[string]lazyfs.BaseEntry{}
			for existing, entry := range entriesByPath {
				var nextPath string
				switch {
				case existing == oldPath:
					nextPath = p
				case strings.HasPrefix(existing, oldPrefix):
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				default:
					continue
				}
				delete(entriesByPath, existing)
				entry.Path = nextPath
				moved[nextPath] = entry
			}
			for np, entry := range moved {
				entriesByPath[np] = entry
			}
			if edit.GetContentHash() != "" {
				entry, ok := BuildPatchedBaseEntry(p, edit.GetContentHash(), edit.GetMode(), sizeByHash, cache)
				if !ok {
					return nil, false
				}
				entriesByPath[p] = entry
			}
		case "copy":
			oldPath := edit.GetOldPath()
			oldTrim := strings.TrimRight(oldPath, "/")
			oldPrefix := oldTrim + "/"
			newTrim := strings.TrimRight(p, "/")
			copied := map[string]lazyfs.BaseEntry{}
			for existing, entry := range entriesByPath {
				var nextPath string
				switch {
				case existing == oldPath:
					nextPath = p
				case strings.HasPrefix(existing, oldPrefix):
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				default:
					continue
				}
				entry.Path = nextPath
				copied[nextPath] = entry
			}
			for np, entry := range copied {
				entriesByPath[np] = entry
			}
		default:
			entry, ok := BuildPatchedBaseEntry(p, edit.GetContentHash(), edit.GetMode(), sizeByHash, cache)
			if !ok {
				return nil, false
			}
			entriesByPath[p] = entry
		}
	}

	newEntries := make([]lazyfs.BaseEntry, 0, len(entriesByPath))
	for _, entry := range entriesByPath {
		newEntries = append(newEntries, entry)
	}
	sort.Slice(newEntries, func(i, j int) bool { return newEntries[i].Path < newEntries[j].Path })
	manifest, err := lazyfs.NewManifest(commitID, newEntries)
	if err != nil {
		return nil, false
	}
	if err := mountd.WriteManifest(lazy.ManifestPath(commitID), newEntries); err != nil {
		return nil, false
	}
	return manifest, true
}

// BuildPatchedBaseEntry builds a lazyfs.BaseEntry for p using cached object
// size/symlink metadata.
func BuildPatchedBaseEntry(p, contentHash string, mode uint32, sizeByHash map[string]int64, cache interface {
	Exists(string) bool
	Path(string) (string, error)
	Read(string) ([]byte, error)
}) (lazyfs.BaseEntry, bool) {
	if contentHash == "" {
		return lazyfs.BaseEntry{}, false
	}
	if workspace.IsSymlinkMode(mode) {
		if !cache.Exists(contentHash) {
			return lazyfs.BaseEntry{}, false
		}
		data, err := cache.Read(contentHash)
		if err != nil {
			return lazyfs.BaseEntry{}, false
		}
		return lazyfs.BaseEntry{
			Path:        p,
			Kind:        lazyfs.KindSymlink,
			Mode:        lazyfs.ModeSymlink,
			Size:        int64(len(data)),
			ContentHash: contentHash,
			Target:      string(data),
		}, true
	}
	size, ok := sizeByHash[contentHash]
	if !ok {
		cachePath, err := cache.Path(contentHash)
		if err != nil || !cache.Exists(contentHash) {
			return lazyfs.BaseEntry{}, false
		}
		info, err := os.Stat(cachePath)
		if err != nil {
			return lazyfs.BaseEntry{}, false
		}
		size = info.Size()
		sizeByHash[contentHash] = size
	}
	return lazyfs.BaseEntry{
		Path:        p,
		Kind:        lazyfs.KindFile,
		Mode:        worktree.NormalizedSnapshotMode(mode),
		Size:        size,
		ContentHash: contentHash,
	}, true
}
