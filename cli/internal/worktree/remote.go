package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/grpccomp"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// RemoteFile describes a file entry fetched from the remote repository tree.
type RemoteFile struct {
	workspace.BaseSnapshotFile
	Entry *corev1.TreeEntry
}

// MergedFile holds the resolved bytes and file mode of a merged workspace file.
type MergedFile struct {
	Path string
	Data []byte
	Mode uint32
}

// ListDirectoryAll reads all paginated entries for req.
func ListDirectoryAll(ctx context.Context, repo corev1.RepositoryServiceClient, req *corev1.ListDirectoryRequest) ([]*corev1.TreeEntry, error) {
	entries, _, err := ListDirectoryPages(ctx, repo, req)
	return entries, err
}

// ListDirectoryPages reads every page of a listing. recursive reports whether
// the server listed recursively, as req.Recursive asks; a server older than
// recursive listing lists one level.
func ListDirectoryPages(ctx context.Context, repo corev1.RepositoryServiceClient, req *corev1.ListDirectoryRequest) ([]*corev1.TreeEntry, bool, error) {
	if req == nil {
		req = &corev1.ListDirectoryRequest{}
	}
	pageReq := &corev1.ListDirectoryRequest{
		CommitId:   req.CommitId,
		Path:       req.Path,
		Cursor:     req.Cursor,
		PageSize:   req.PageSize,
		Slice:      req.Slice,
		RootTreeId: req.RootTreeId,
		Recursive:  req.Recursive,
	}
	var entries []*corev1.TreeEntry
	recursive := true
	for {
		page, err := repo.ListDirectory(ctx, pageReq)
		if err != nil {
			return nil, false, err
		}
		entries = append(entries, page.Entries...)
		recursive = recursive && page.Recursive
		if strings.TrimSpace(page.NextCursor) == "" {
			return entries, recursive, nil
		}
		if page.NextCursor == pageReq.Cursor {
			return nil, false, fmt.Errorf("directory pagination did not advance for %s", pageReq.Path)
		}
		pageReq.Cursor = page.NextCursor
	}
}

// RemoteWorkspaceFiles lists all files in ws at commitID, using streaming
// Checkout(IncludeContent: false) with zstd compression when supported and
// falling back to paginated ListDirectory / tree walk otherwise.
func RemoteWorkspaceFiles(ctx context.Context, repo corev1.RepositoryServiceClient, ws workspace.Config, commitID string) (map[string]RemoteFile, error) {
	if out, ok, err := checkoutRemoteWorkspaceFiles(ctx, repo, ws, commitID); err != nil {
		return nil, err
	} else if ok {
		return out, nil
	}
	out := map[string]RemoteFile{}
	for _, includedPath := range ws.IncludedPaths {
		listed, err := listRemoteWorkspacePath(ctx, repo, ws, commitID, includedPath, out)
		if err != nil {
			return nil, err
		}
		if listed {
			continue
		}
		if err := collectRemoteWorkspacePath(ctx, repo, ws, commitID, includedPath, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func safeCheckout(ctx context.Context, repo corev1.RepositoryServiceClient, req *corev1.CheckoutRequest, opts ...grpc.CallOption) (stream corev1.RepositoryService_CheckoutClient, err error) {
	defer func() {
		if recover() != nil {
			stream = nil
			err = grpcstatus.Error(codes.Unimplemented, "checkout unavailable")
		}
	}()
	return repo.Checkout(ctx, req, opts...)
}

func checkoutRemoteWorkspaceFiles(ctx context.Context, repo corev1.RepositoryServiceClient, ws workspace.Config, commitID string) (map[string]RemoteFile, bool, error) {
	if repo == nil || strings.TrimSpace(ws.Account) == "" || strings.TrimSpace(ws.Slice) == "" {
		return nil, false, nil
	}
	stream, err := safeCheckout(ctx, repo, &corev1.CheckoutRequest{
		Slice:          &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice},
		CommitId:       commitID,
		IncludeContent: false,
	}, grpc.UseCompressor(grpccomp.ZstdName))
	if err != nil {
		switch grpcstatus.Code(err) {
		case codes.Unimplemented, codes.InvalidArgument, codes.NotFound:
			return nil, false, nil
		default:
			return nil, false, err
		}
	}
	if stream == nil {
		return nil, false, nil
	}
	out := map[string]RemoteFile{}
	sawHeader := false
	for {
		msg, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			switch grpcstatus.Code(recvErr) {
			case codes.Unimplemented, codes.InvalidArgument, codes.NotFound:
				return nil, false, nil
			default:
				return nil, false, recvErr
			}
		}
		switch part := msg.GetPart().(type) {
		case *corev1.CheckoutResponse_Header:
			if part.Header != nil {
				sawHeader = true
			}
		case *corev1.CheckoutResponse_Entries:
			for _, entry := range part.Entries.GetEntries() {
				if entry.GetKind() != corev1.EntryKind_ENTRY_KIND_FILE {
					continue
				}
				rel, err := RelPath(ws, entry.Path)
				if err != nil {
					return nil, false, err
				}
				out[entry.Path] = RemoteFile{
					BaseSnapshotFile: workspace.BaseSnapshotFile{
						Path:        entry.Path,
						RelPath:     rel,
						ContentHash: entry.ContentHash,
						Mode:        NormalizedSnapshotMode(entry.Mode),
						Size:        entry.Size,
					},
					Entry: entry,
				}
			}
		}
	}
	if !sawHeader {
		return nil, false, nil
	}
	return out, true, nil
}

// listRemoteWorkspacePath adds the files at and under globalPath from one
// recursive listing, as gs init reads them (a file lists as itself). Walking
// the tree instead took one round trip per file and directory: 6,813 files
// made gs sync take over two hours (feedback fb_9e9ee3c7). listed is false
// when the server listed one level only (or cannot list), or the listing came back empty
// (an empty directory, or nothing there); the caller then walks the path.
func listRemoteWorkspacePath(ctx context.Context, repo corev1.RepositoryServiceClient, ws workspace.Config, commitID, globalPath string, out map[string]RemoteFile) (bool, error) {
	entries, recursive, err := ListDirectoryPages(ctx, repo, &corev1.ListDirectoryRequest{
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
		rel, err := RelPath(ws, entry.Path)
		if err != nil {
			return false, err
		}
		out[entry.Path] = RemoteFile{
			BaseSnapshotFile: workspace.BaseSnapshotFile{
				Path:        entry.Path,
				RelPath:     rel,
				ContentHash: entry.ContentHash,
				Mode:        NormalizedSnapshotMode(entry.Mode),
				Size:        entry.Size,
			},
			Entry: entry,
		}
	}
	return true, nil
}

func collectRemoteWorkspacePath(ctx context.Context, repo corev1.RepositoryServiceClient, ws workspace.Config, commitID, globalPath string, out map[string]RemoteFile) error {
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
		rel, err := RelPath(ws, resolved.Entry.Path)
		if err != nil {
			return err
		}
		out[resolved.Entry.Path] = RemoteFile{
			BaseSnapshotFile: workspace.BaseSnapshotFile{
				Path:        resolved.Entry.Path,
				RelPath:     rel,
				ContentHash: resolved.Entry.ContentHash,
				Mode:        NormalizedSnapshotMode(resolved.Entry.Mode),
				Size:        resolved.Entry.Size,
			},
			Entry: resolved.Entry,
		}
	case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
		entries, err := ListDirectoryAll(ctx, repo, &corev1.ListDirectoryRequest{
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
			if err := collectRemoteWorkspacePath(ctx, repo, ws, commitID, entry.Path, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// RemoteBaseSnapshotFiles projects a RemoteFile map down to BaseSnapshotFile values.
func RemoteBaseSnapshotFiles(files map[string]RemoteFile) map[string]workspace.BaseSnapshotFile {
	out := make(map[string]workspace.BaseSnapshotFile, len(files))
	for p, file := range files {
		out[p] = file.BaseSnapshotFile
	}
	return out
}

// ResolveConfinedWorkspaceRel resolves globalPath to a confined relative path
// inside root, preferring the scanned working file path when present.
func ResolveConfinedWorkspaceRel(root string, ws workspace.Config, current map[string]WorkingFile, globalPath string) (string, error) {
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
		if _, err := CleanConfinedRelPath(rel); err != nil {
			return "", err
		}
		return filepath.ToSlash(rel), nil
	}
	return RelPath(ws, globalPath)
}

// RemoveWorkspaceFile removes globalPath from root with workspace confinement.
func RemoveWorkspaceFile(root string, ws workspace.Config, current map[string]WorkingFile, globalPath string) error {
	rel, err := ResolveConfinedWorkspaceRel(root, ws, current, globalPath)
	if err != nil {
		return err
	}
	return RemoveConfinedFile(root, rel)
}

// WriteWorkspaceRemoteFile writes file from cache or repo into root with confinement.
func WriteWorkspaceRemoteFile(ctx context.Context, repo corev1.RepositoryServiceClient, cache *clientcache.ObjectCache, root string, ws workspace.Config, current map[string]WorkingFile, commitID string, file RemoteFile) error {
	rel, err := ResolveConfinedWorkspaceRel(root, ws, current, file.Path)
	if err != nil {
		return err
	}
	mode := NormalizedSnapshotMode(file.Mode)
	if cache != nil && file.ContentHash != "" && !workspace.IsSymlinkMode(mode) {
		if srcPath, _, ok := cache.Lookup(file.ContentHash); ok {
			_, _, _, err = CloneConfinedFile(root, rel, mode, srcPath)
			return err
		}
	}
	data, exists, err := RemoteFileBytes(ctx, repo, cache, commitID, file.BaseSnapshotFile, true)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if cache != nil && file.ContentHash != "" && !workspace.IsSymlinkMode(mode) {
		if srcPath, _, ok := cache.Lookup(file.ContentHash); ok {
			_, _, _, err = CloneConfinedFile(root, rel, mode, srcPath)
			return err
		}
	}
	_, _, err = WriteConfinedFile(root, rel, mode, bytes.NewReader(data))
	return err
}

// WriteWorkspaceMergedFile writes merged file bytes into root with confinement.
func WriteWorkspaceMergedFile(root string, ws workspace.Config, current map[string]WorkingFile, file MergedFile) error {
	rel, err := ResolveConfinedWorkspaceRel(root, ws, current, file.Path)
	if err != nil {
		return err
	}
	mode := NormalizedSnapshotMode(file.Mode)
	if workspace.IsSymlinkMode(mode) {
		mode = 0o100644
	}
	_, _, err = WriteConfinedFile(root, rel, mode, bytes.NewReader(file.Data))
	return err
}
