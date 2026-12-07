package mount

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

// LazyCheckpointEditsDiff builds a lazyfs.FS.Switch diff directly from k
// checkpoint edits in O(k) without expanding an N-entry BaseSnapshot. It avoids
// reading the base manifest from disk whenever all file sizes are known in the
// local object cache.
func LazyCheckpointEditsDiff(
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	lw *LazyWorkspace,
	targetManifest *lazyfs.Manifest,
	edits []CheckpointEdit,
) (map[string]*lazyfs.BaseEntry, error) {
	if len(edits) == 0 {
		return map[string]*lazyfs.BaseEntry{}, nil
	}
	cache, err := deps.objectCache()
	if err != nil {
		return nil, err
	}
	diff := make(map[string]*lazyfs.BaseEntry, len(edits))
	sizes := make(map[string]int64, len(edits))
	var unknown []string
	var blob corev1.BlobServiceClient
	if conn != nil {
		blob = corev1.NewBlobServiceClient(conn)
	}
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	for _, edit := range edits {
		if err := ensureNotReservedGsPath(edit.Path); err != nil {
			return nil, err
		}
		if edit.Op == "delete" {
			diff[edit.Path] = nil
			continue
		}
		if workspace.IsSymlinkMode(edit.Mode) {
			target, err := ReadSnapshotContent(deps.authContext(ctx, cfg), blob, cache, sliceRef, edit.ContentHash)
			if err != nil {
				return nil, fmt.Errorf("symlink %s: %w", edit.Path, err)
			}
			diff[edit.Path] = &lazyfs.BaseEntry{
				Path:        edit.Path,
				Kind:        lazyfs.KindSymlink,
				Mode:        lazyfs.ModeSymlink,
				Size:        int64(len(target)),
				ContentHash: edit.ContentHash,
				Target:      string(target),
			}
			continue
		}
		diff[edit.Path] = &lazyfs.BaseEntry{
			Path:        edit.Path,
			Kind:        lazyfs.KindFile,
			Mode:        normalizedSnapshotMode(edit.Mode),
			ContentHash: edit.ContentHash,
		}
		recordLazyEntrySizeCandidate(cache, sizes, &unknown, edit.ContentHash)
	}
	loadManifest := func() (*lazyfs.Manifest, error) {
		if targetManifest != nil {
			return targetManifest, nil
		}
		if lw == nil {
			return nil, nil
		}
		return lw.BaseManifest()
	}
	if err := resolveLazyDiffSizes(deps, ctx, conn, cfg, ws, loadManifest, diff, sizes, unknown); err != nil {
		return nil, err
	}
	return diff, nil
}

// LazyCrossBaseCheckpointDiff computes the lazyfs.FS.Switch diff to display
// (sourceManifest + edits) on top of targetManifest without allocating an
// N-entry BaseSnapshot copy.
func LazyCrossBaseCheckpointDiff(
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	sourceManifest, targetManifest *lazyfs.Manifest,
	edits []CheckpointEdit,
) (map[string]*lazyfs.BaseEntry, error) {
	if sourceManifest == nil || targetManifest == nil {
		return nil, fmt.Errorf("source and target manifests are required")
	}
	if sourceManifest.CommitID() == targetManifest.CommitID() {
		return LazyCheckpointEditsDiff(deps, ctx, conn, cfg, ws, nil, targetManifest, edits)
	}
	editByPath := make(map[string]CheckpointEdit, len(edits))
	for _, edit := range edits {
		if err := ensureNotReservedGsPath(edit.Path); err != nil {
			return nil, err
		}
		editByPath[edit.Path] = edit
	}
	diff := map[string]*lazyfs.BaseEntry{}
	sourceManifest.Files(func(src lazyfs.BaseEntry) {
		if _, overridden := editByPath[src.Path]; overridden {
			return
		}
		dst, inDst := targetManifest.Lookup(src.Path)
		if inDst && dst.Kind == src.Kind && dst.ContentHash == src.ContentHash && sameWorkspaceMode(dst.Mode, src.Mode) {
			return
		}
		copied := src
		diff[src.Path] = &copied
	})
	targetManifest.Files(func(dst lazyfs.BaseEntry) {
		if _, overridden := editByPath[dst.Path]; overridden {
			return
		}
		if src, inSrc := sourceManifest.Lookup(dst.Path); !inSrc || src.Kind == lazyfs.KindDir {
			diff[dst.Path] = nil
		}
	})
	if len(edits) == 0 {
		return diff, nil
	}
	cache, err := deps.objectCache()
	if err != nil {
		return nil, err
	}
	sizes := make(map[string]int64, len(edits))
	var unknown []string
	var blob corev1.BlobServiceClient
	if conn != nil {
		blob = corev1.NewBlobServiceClient(conn)
	}
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	for _, edit := range edits {
		dst, inDst := targetManifest.Lookup(edit.Path)
		if edit.Op == "delete" {
			if inDst && dst.Kind != lazyfs.KindDir {
				diff[edit.Path] = nil
			}
			continue
		}
		if workspace.IsSymlinkMode(edit.Mode) {
			if inDst && dst.Kind == lazyfs.KindSymlink && dst.ContentHash == edit.ContentHash {
				continue
			}
			target, err := ReadSnapshotContent(deps.authContext(ctx, cfg), blob, cache, sliceRef, edit.ContentHash)
			if err != nil {
				return nil, fmt.Errorf("symlink %s: %w", edit.Path, err)
			}
			diff[edit.Path] = &lazyfs.BaseEntry{
				Path:        edit.Path,
				Kind:        lazyfs.KindSymlink,
				Mode:        lazyfs.ModeSymlink,
				Size:        int64(len(target)),
				ContentHash: edit.ContentHash,
				Target:      string(target),
			}
			continue
		}
		if inDst && dst.Kind == lazyfs.KindFile && dst.ContentHash == edit.ContentHash && sameWorkspaceMode(dst.Mode, edit.Mode) {
			continue
		}
		diff[edit.Path] = &lazyfs.BaseEntry{
			Path:        edit.Path,
			Kind:        lazyfs.KindFile,
			Mode:        normalizedSnapshotMode(edit.Mode),
			ContentHash: edit.ContentHash,
		}
		if src, inSrc := sourceManifest.Lookup(edit.Path); inSrc && src.Kind == lazyfs.KindFile && src.ContentHash == edit.ContentHash {
			sizes[edit.ContentHash] = src.Size
		} else {
			recordLazyEntrySizeCandidate(cache, sizes, &unknown, edit.ContentHash)
		}
	}
	loadManifest := func() (*lazyfs.Manifest, error) {
		return targetManifest, nil
	}
	if err := resolveLazyDiffSizes(deps, ctx, conn, cfg, ws, loadManifest, diff, sizes, unknown); err != nil {
		return nil, err
	}
	return diff, nil
}

// LazyFileEditsDiff converts ordered changeset FileEdits (e.g. ancestor edits
// in a dependency stack) into a lazyfs.FS.Switch diff in O(k) without building
// an N-entry BaseSnapshot.
func LazyFileEditsDiff(
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	lw *LazyWorkspace,
	targetManifest *lazyfs.Manifest,
	edits []*corev1.FileEdit,
) (map[string]*lazyfs.BaseEntry, error) {
	if len(edits) == 0 {
		return map[string]*lazyfs.BaseEntry{}, nil
	}
	loadManifest := func() (*lazyfs.Manifest, error) {
		if targetManifest != nil {
			return targetManifest, nil
		}
		if lw == nil {
			return nil, fmt.Errorf("lazy workspace base manifest is unavailable")
		}
		return lw.BaseManifest()
	}
	delta, err := ApplyAncestorEditsDelta(ws, edits, loadManifest, nil, false)
	if err != nil {
		return nil, err
	}
	cache, err := deps.objectCache()
	if err != nil {
		return nil, err
	}
	diff := make(map[string]*lazyfs.BaseEntry, len(delta))
	sizes := make(map[string]int64, len(delta))
	var unknown []string
	var blob corev1.BlobServiceClient
	if conn != nil {
		blob = corev1.NewBlobServiceClient(conn)
	}
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	for p, file := range delta {
		if err := ensureNotReservedGsPath(p); err != nil {
			return nil, err
		}
		if file == nil {
			diff[p] = nil
			continue
		}
		if workspace.IsSymlinkMode(file.Mode) {
			target, err := ReadSnapshotContent(deps.authContext(ctx, cfg), blob, cache, sliceRef, file.ContentHash)
			if err != nil {
				return nil, fmt.Errorf("symlink %s: %w", p, err)
			}
			diff[p] = &lazyfs.BaseEntry{
				Path:        p,
				Kind:        lazyfs.KindSymlink,
				Mode:        lazyfs.ModeSymlink,
				Size:        int64(len(target)),
				ContentHash: file.ContentHash,
				Target:      string(target),
			}
			continue
		}
		diff[p] = &lazyfs.BaseEntry{
			Path:        p,
			Kind:        lazyfs.KindFile,
			Mode:        normalizedSnapshotMode(file.Mode),
			ContentHash: file.ContentHash,
		}
		recordLazyEntrySizeCandidate(cache, sizes, &unknown, file.ContentHash)
	}
	if err := resolveLazyDiffSizes(deps, ctx, conn, cfg, ws, loadManifest, diff, sizes, unknown); err != nil {
		return nil, err
	}
	return diff, nil
}

// ApplyAncestorEditsDelta applies ordered ancestor changeset edits as a sparse
// delta over a base manifest (nil entry means deleted in the target base).
func ApplyAncestorEditsDelta(
	ws workspace.Config,
	ancestorEdits []*corev1.FileEdit,
	loadManifest func() (*lazyfs.Manifest, error),
	baseFiles map[string]workspace.BaseSnapshotFile,
	liveMount bool,
) (map[string]*workspace.BaseSnapshotFile, error) {
	delta := make(map[string]*workspace.BaseSnapshotFile, len(ancestorEdits))
	for _, edit := range ancestorEdits {
		if edit == nil {
			continue
		}
		switch edit.Op {
		case "delete":
			prefix := strings.TrimRight(edit.Path, "/") + "/"
			for existing := range delta {
				if strings.HasPrefix(existing, prefix) {
					delta[existing] = nil
				}
			}
			knownFile := false
			if liveMount && baseFiles != nil {
				_, knownFile = baseFiles[edit.Path]
			}
			if !knownFile {
				if prev, ok := delta[edit.Path]; ok && prev != nil {
					knownFile = true
				}
			}
			if !knownFile {
				m, err := loadManifest()
				if err != nil {
					return nil, err
				}
				if entry, ok := m.Lookup(edit.Path); ok && entry.Kind == lazyfs.KindDir {
					for _, child := range manifestFilesUnderDir(m, edit.Path) {
						delta[child.Path] = nil
					}
				}
			}
			delta[edit.Path] = nil
		case "rename":
			m, err := loadManifest()
			if err != nil {
				return nil, err
			}
			matches := collectBaseEntriesMatching(m, delta, edit.OldPath)
			moved := make(map[string]*workspace.BaseSnapshotFile, len(matches))
			oldTrim := strings.TrimRight(edit.OldPath, "/")
			newTrim := strings.TrimRight(edit.Path, "/")
			for existing, file := range matches {
				nextPath := edit.Path
				if existing != edit.OldPath {
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				}
				rel, err := workspaceRelPath(ws, nextPath)
				if err != nil {
					return nil, err
				}
				delta[existing] = nil
				copied := file
				copied.Path = nextPath
				copied.RelPath = rel
				moved[nextPath] = &copied
			}
			for p, f := range moved {
				delta[p] = f
			}
			if edit.ContentHash != "" {
				rel, err := workspaceRelPath(ws, edit.Path)
				if err != nil {
					return nil, err
				}
				mode := edit.Mode
				if mode == 0 {
					mode = 0o100644
				}
				delta[edit.Path] = &workspace.BaseSnapshotFile{
					Path:        edit.Path,
					RelPath:     rel,
					ContentHash: edit.ContentHash,
					Mode:        mode,
				}
			}
		case "copy":
			m, err := loadManifest()
			if err != nil {
				return nil, err
			}
			matches := collectBaseEntriesMatching(m, delta, edit.OldPath)
			copiedMap := make(map[string]*workspace.BaseSnapshotFile, len(matches))
			oldTrim := strings.TrimRight(edit.OldPath, "/")
			newTrim := strings.TrimRight(edit.Path, "/")
			for existing, file := range matches {
				nextPath := edit.Path
				if existing != edit.OldPath {
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				}
				rel, err := workspaceRelPath(ws, nextPath)
				if err != nil {
					return nil, err
				}
				copied := file
				copied.Path = nextPath
				copied.RelPath = rel
				copiedMap[nextPath] = &copied
			}
			for p, f := range copiedMap {
				delta[p] = f
			}
		case "mkdir":
			continue
		default:
			if edit.ContentHash == "" {
				return nil, clibase.UserError("invalid_patchset", "patchset file edit has no content hash", "Run gs update-dependents before switching or modifying it.")
			}
			rel, err := workspaceRelPath(ws, edit.Path)
			if err != nil {
				return nil, err
			}
			mode := edit.Mode
			if mode == 0 {
				mode = 0o100644
			}
			delta[edit.Path] = &workspace.BaseSnapshotFile{
				Path:        edit.Path,
				RelPath:     rel,
				ContentHash: edit.ContentHash,
				Mode:        mode,
			}
		}
	}
	return delta, nil
}

func manifestFilesUnderDir(m *lazyfs.Manifest, dir string) []lazyfs.BaseEntry {
	var out []lazyfs.BaseEntry
	stack := []string{dir}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, name := range m.Children(cur) {
			child := "/" + name
			if cur != "/" {
				child = cur + "/" + name
			}
			entry, ok := m.Lookup(child)
			if !ok {
				continue
			}
			if entry.Kind == lazyfs.KindDir {
				stack = append(stack, child)
				continue
			}
			out = append(out, entry)
		}
	}
	return out
}

func collectBaseEntriesMatching(m *lazyfs.Manifest, delta map[string]*workspace.BaseSnapshotFile, oldPath string) map[string]workspace.BaseSnapshotFile {
	out := map[string]workspace.BaseSnapshotFile{}
	oldPrefix := strings.TrimRight(oldPath, "/") + "/"
	if entry, ok := m.Lookup(oldPath); ok {
		if entry.Kind == lazyfs.KindDir {
			for _, child := range manifestFilesUnderDir(m, oldPath) {
				if _, overridden := delta[child.Path]; overridden {
					continue
				}
				out[child.Path] = workspace.BaseSnapshotFile{
					Path:        child.Path,
					RelPath:     strings.TrimPrefix(child.Path, "/"),
					ContentHash: child.ContentHash,
					Mode:        child.Mode,
					Size:        child.Size,
				}
			}
		} else if _, overridden := delta[entry.Path]; !overridden {
			out[entry.Path] = workspace.BaseSnapshotFile{
				Path:        entry.Path,
				RelPath:     strings.TrimPrefix(entry.Path, "/"),
				ContentHash: entry.ContentHash,
				Mode:        entry.Mode,
				Size:        entry.Size,
			}
		}
	}
	for p, f := range delta {
		if f == nil {
			continue
		}
		if p == oldPath || strings.HasPrefix(p, oldPrefix) {
			out[p] = *f
		}
	}
	return out
}

func recordLazyEntrySizeCandidate(cache *clientcache.ObjectCache, sizes map[string]int64, unknown *[]string, hash string) {
	if _, known := sizes[hash]; known {
		return
	}
	if p, err := cache.Path(hash); err == nil && cache.Exists(hash) {
		if info, err := os.Stat(p); err == nil {
			sizes[hash] = info.Size()
			return
		}
	}
	sizes[hash] = -1
	*unknown = append(*unknown, hash)
}

func resolveLazyDiffSizes(
	deps Deps,
	ctx context.Context,
	conn *grpc.ClientConn,
	cfg workspace.UserConfig,
	ws workspace.Config,
	loadManifest func() (*lazyfs.Manifest, error),
	diff map[string]*lazyfs.BaseEntry,
	sizes map[string]int64,
	unknown []string,
) error {
	if len(unknown) > 0 && loadManifest != nil {
		if m, err := loadManifest(); err == nil && m != nil {
			// Check direct paths first in O(k), only scanning the full manifest
			// if any hash still remains unknown (e.g., renamed/copied content).
			for p, entry := range diff {
				if entry == nil || entry.Kind != lazyfs.KindFile || sizes[entry.ContentHash] >= 0 {
					continue
				}
				if baseEntry, ok := m.Lookup(p); ok && baseEntry.Kind == lazyfs.KindFile && baseEntry.ContentHash == entry.ContentHash {
					sizes[entry.ContentHash] = baseEntry.Size
				}
			}
			remaining := unknown[:0]
			for _, h := range unknown {
				if sizes[h] < 0 {
					remaining = append(remaining, h)
				}
			}
			if len(remaining) > 0 {
				m.Files(func(entry lazyfs.BaseEntry) {
					if entry.Kind == lazyfs.KindFile {
						if prev, exists := sizes[entry.ContentHash]; exists && prev < 0 {
							sizes[entry.ContentHash] = entry.Size
						}
					}
				})
				stillUnknown := remaining[:0]
				for _, h := range remaining {
					if sizes[h] < 0 {
						stillUnknown = append(stillUnknown, h)
					}
				}
				unknown = stillUnknown
			} else {
				unknown = nil
			}
		}
	}
	if len(unknown) > 0 {
		if conn == nil {
			return fmt.Errorf("connection is required to resolve file sizes")
		}
		blob := corev1.NewBlobServiceClient(conn)
		sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
		sort.Strings(unknown)
		const batchSize = 512
		for start := 0; start < len(unknown); start += batchSize {
			end := min(start+batchSize, len(unknown))
			res, err := blob.GetBlobStatus(deps.authContext(ctx, cfg), &corev1.GetBlobStatusRequest{ContentHashes: unknown[start:end], Slice: sliceRef})
			if err != nil {
				return err
			}
			for _, record := range res.GetBlobs() {
				sizes[record.GetContentHash()] = record.GetSize()
			}
		}
	}
	for p, entry := range diff {
		if entry == nil || entry.Kind != lazyfs.KindFile {
			continue
		}
		size, ok := sizes[entry.ContentHash]
		if !ok {
			// Cross-base entries copied directly from sourceManifest already carry Size.
			continue
		}
		if size < 0 {
			return clibase.UserError("content_unavailable", "the server has no content "+entry.ContentHash+" for "+p, "Run gs deps and gs cs show to check the changeset.")
		}
		entry.Size = size
	}
	return nil
}

// LazySnapshotDiff returns where snapshot differs from manifest, as
// lazyfs.FS.Switch takes it: files and symlinks the snapshot has differently,
// and nil for the manifest's files it does not have.
func LazySnapshotDiff(deps Deps, ctx context.Context, conn *grpc.ClientConn, cfg workspace.UserConfig, ws workspace.Config, manifest *lazyfs.Manifest, snapshot workspace.BaseSnapshot) (map[string]*lazyfs.BaseEntry, error) {
	cache, err := deps.objectCache()
	if err != nil {
		return nil, err
	}
	sizes := map[string]int64{}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		sizes[entry.ContentHash] = entry.Size
	})
	diff := map[string]*lazyfs.BaseEntry{}
	var unknown []string
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}
	var blob corev1.BlobServiceClient
	if conn != nil {
		blob = corev1.NewBlobServiceClient(conn)
	}
	for p, file := range snapshot.Files {
		if err := ensureNotReservedGsPath(p); err != nil {
			return nil, err
		}
		entry, inBase := manifest.Lookup(p)
		if workspace.IsSymlinkMode(file.Mode) {
			if inBase && entry.Kind == lazyfs.KindSymlink && entry.ContentHash == file.ContentHash {
				continue
			}
			target, err := ReadSnapshotContent(deps.authContext(ctx, cfg), blob, cache, sliceRef, file.ContentHash)
			if err != nil {
				return nil, fmt.Errorf("symlink %s: %w", p, err)
			}
			diff[p] = &lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindSymlink, Mode: lazyfs.ModeSymlink, Size: int64(len(target)), ContentHash: file.ContentHash, Target: string(target)}
			continue
		}
		if inBase && entry.Kind == lazyfs.KindFile && entry.ContentHash == file.ContentHash && sameWorkspaceMode(entry.Mode, file.Mode) {
			continue
		}
		diff[p] = &lazyfs.BaseEntry{Path: p, Kind: lazyfs.KindFile, Mode: normalizedSnapshotMode(file.Mode), ContentHash: file.ContentHash}
		recordLazyEntrySizeCandidate(cache, sizes, &unknown, file.ContentHash)
	}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		if _, ok := snapshot.Files[entry.Path]; !ok {
			diff[entry.Path] = nil
		}
	})
	if err := resolveLazyDiffSizes(deps, ctx, conn, cfg, ws, nil, diff, sizes, unknown); err != nil {
		return nil, err
	}
	return diff, nil
}

// ReadSnapshotContent reads content by its hash: from the cache, else from
// the server, keeping a copy.
func ReadSnapshotContent(ctx context.Context, blob corev1.BlobServiceClient, cache *clientcache.ObjectCache, sliceRef *corev1.SliceRef, hash string) ([]byte, error) {
	if cache.Exists(hash) {
		return cache.Read(hash)
	}
	data, err := transfer.ReadBlobStreamBytes(ctx, blob, sliceRef, hash, 0, 0)
	if err != nil {
		return nil, err
	}
	cached, err := cache.PutBytes(data)
	if err != nil {
		return nil, err
	}
	if cached.ContentHash != hash {
		return nil, fmt.Errorf("content hash mismatch: got %s, want %s", cached.ContentHash, hash)
	}
	return data, nil
}
