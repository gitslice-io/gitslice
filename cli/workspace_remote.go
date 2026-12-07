package cli

import (
	"bytes"
	"context"
	fscmd "gitslice.io/gitslice/cli/internal/cmd/fs"
	"gitslice.io/gitslice/contracts/workspace"
	"path/filepath"

	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func (r Runner) remoteWorkspaceFiles(ctx context.Context, repo corev1.RepositoryServiceClient, ws WorkspaceConfig, commitID string) (map[string]remoteWorkspaceFile, error) {
	out := map[string]remoteWorkspaceFile{}
	for _, includedPath := range ws.IncludedPaths {
		listed, err := r.listRemoteWorkspacePath(ctx, repo, ws, commitID, includedPath, out)
		if err != nil {
			return nil, err
		}
		if listed {
			continue
		}
		if err := r.collectRemoteWorkspacePath(ctx, repo, ws, commitID, includedPath, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// listRemoteWorkspacePath adds the files at and under globalPath from one
// recursive listing, as gs init reads them (a file lists as itself). Walking
// the tree instead took one round trip per file and directory: 6,813 files
// made gs sync take over two hours (feedback fb_9e9ee3c7). listed is false
// when the server listed one level only (or cannot list), or the listing came back empty
// (an empty directory, or nothing there); the caller then walks the path.
func (r Runner) listRemoteWorkspacePath(ctx context.Context, repo corev1.RepositoryServiceClient, ws WorkspaceConfig, commitID, globalPath string, out map[string]remoteWorkspaceFile) (bool, error) {
	entries, recursive, err := fscmd.ListDirectoryPages(ctx, repo, &corev1.ListDirectoryRequest{
		CommitId:  commitID,
		Path:      globalPath,
		PageSize:  10000,
		Slice:     &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
		Recursive: true,
	})
	if grpcstatus.Code(err) == codes.NotFound {
		return true, nil
	}
	if grpcstatus.Code(err) == codes.Unimplemented {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !recursive || len(entries) == 0 {
		return false, nil
	}
	for _, entry := range entries {
		if entry.GetKind() != corev1.EntryKind_ENTRY_KIND_FILE {
			continue
		}
		rel, err := workspaceRelPath(ws, entry.Path)
		if err != nil {
			return false, err
		}
		out[entry.Path] = remoteWorkspaceFile{
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        entry.Path,
				RelPath:     rel,
				ContentHash: entry.ContentHash,
				Mode:        normalizedSnapshotMode(entry.Mode),
				Size:        entry.Size,
			},
			Entry: entry,
		}
	}
	return true, nil
}

func (r Runner) collectRemoteWorkspacePath(ctx context.Context, repo corev1.RepositoryServiceClient, ws WorkspaceConfig, commitID, globalPath string, out map[string]remoteWorkspaceFile) error {
	resolved, err := repo.ResolvePath(ctx, &corev1.ResolvePathRequest{CommitId: commitID, Path: globalPath})
	if grpcstatus.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if resolved.Entry == nil {
		return nil
	}
	switch resolved.Entry.Kind {
	case corev1.EntryKind_ENTRY_KIND_FILE:
		rel, err := workspaceRelPath(ws, resolved.Entry.Path)
		if err != nil {
			return err
		}
		out[resolved.Entry.Path] = remoteWorkspaceFile{
			BaseSnapshotFile: BaseSnapshotFile{
				Path:        resolved.Entry.Path,
				RelPath:     rel,
				ContentHash: resolved.Entry.ContentHash,
				Mode:        normalizedSnapshotMode(resolved.Entry.Mode),
				Size:        resolved.Entry.Size,
			},
			Entry: resolved.Entry,
		}
	case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
		entries, err := fscmd.ListDirectoryAll(ctx, repo, &corev1.ListDirectoryRequest{
			CommitId: commitID,
			Path:     resolved.Entry.Path,
			PageSize: 1000,
			Slice:    &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
		})
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry == nil {
				continue
			}
			if err := r.collectRemoteWorkspacePath(ctx, repo, ws, commitID, entry.Path, out); err != nil {
				return err
			}
		}
	}
	return nil
}

func remoteBaseSnapshotFiles(files map[string]remoteWorkspaceFile) map[string]BaseSnapshotFile {
	out := make(map[string]BaseSnapshotFile, len(files))
	for p, file := range files {
		out[p] = file.BaseSnapshotFile
	}
	return out
}

func resolveConfinedWorkspaceRel(root string, ws WorkspaceConfig, current map[string]workingFile, globalPath string) (string, error) {
	if file, ok := current[globalPath]; ok && file.AbsPath != "" {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			return "", err
		}
		absLocal, err := filepath.Abs(file.AbsPath)
		if err != nil {
			return "", err
		}
		rel, err := filepath.Rel(absRoot, absLocal)
		if err != nil {
			return "", err
		}
		if _, err := cleanConfinedRelPath(rel); err != nil {
			return "", err
		}
		return filepath.ToSlash(rel), nil
	}
	return workspaceRelPath(ws, globalPath)
}

func removeWorkspaceFile(root string, ws WorkspaceConfig, current map[string]workingFile, globalPath string) error {
	rel, err := resolveConfinedWorkspaceRel(root, ws, current, globalPath)
	if err != nil {
		return err
	}
	return removeConfinedWorkspaceFile(root, rel)
}

func (r Runner) writeWorkspaceRemoteFile(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root string, ws WorkspaceConfig, current map[string]workingFile, commitID string, file remoteWorkspaceFile) error {
	rel, err := resolveConfinedWorkspaceRel(root, ws, current, file.Path)
	if err != nil {
		return err
	}
	mode := normalizedSnapshotMode(file.Mode)
	if cache != nil && file.ContentHash != "" && !workspace.IsSymlinkMode(mode) {
		if srcPath, _, ok := cache.Lookup(file.ContentHash); ok {
			_, _, _, err = cloneConfinedWorkspaceFile(root, rel, mode, srcPath)
			return err
		}
	}
	data, exists, err := r.remoteFileBytes(ctx, repo, cache, commitID, file.BaseSnapshotFile, true)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if cache != nil && file.ContentHash != "" && !workspace.IsSymlinkMode(mode) {
		if srcPath, _, ok := cache.Lookup(file.ContentHash); ok {
			_, _, _, err = cloneConfinedWorkspaceFile(root, rel, mode, srcPath)
			return err
		}
	}
	_, _, err = writeConfinedWorkspaceFile(root, rel, mode, bytes.NewReader(data))
	return err
}

func (r Runner) writeWorkspaceMergedFile(root string, ws WorkspaceConfig, current map[string]workingFile, file mergedWorkspaceFile) error {
	rel, err := resolveConfinedWorkspaceRel(root, ws, current, file.Path)
	if err != nil {
		return err
	}
	mode := normalizedSnapshotMode(file.Mode)
	if workspace.IsSymlinkMode(mode) {
		mode = 0o100644
	}
	_, _, err = writeConfinedWorkspaceFile(root, rel, mode, bytes.NewReader(file.Data))
	return err
}
