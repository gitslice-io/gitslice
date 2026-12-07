package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// EditSource is how a command finds a workspace's edits against a base
// snapshot. An eager workspace walks and hashes its directory tree
// (WalkEditSource). A lazy workspace (design/30_lazy_workspaces.md) reads
// the index of its local layer instead, so the cost follows the number of
// edits rather than the size of the slice. Every command that looks for edits
// (status, diff, create, modify, switch, sync, agent capture) goes through
// SnapshotEditsAgainstBaseWithStats, which asks the workspace's source.
type EditSource interface {
	Edits(ctx context.Context, base workspace.BaseSnapshot, hashConcurrency int) (Edits, error)
}

// Edits is what an EditSource found.
type Edits struct {
	// Edits are sorted by path. Upserts carry their content hash and mode,
	// and no blob id until they are uploaded; their content is in the client
	// object cache, where the upload reads it.
	Edits []*corev1.FileEdit
	// Files holds the workspace's version of every path an upsert names (a
	// walk returns every file it saw), so a command can read the new content.
	Files map[string]WorkingFile
	// BaseCommit and BaseFiles are populated by layer-base lazy edit sources
	// for the k edited paths so callers (status, diff, edit review) never need
	// to read .gs/base_snapshot.json.
	BaseCommit   string
	BaseFiles    map[string]workspace.BaseSnapshotFile
	Scan         ScanStats
	DiffDuration time.Duration
}

// FilterExcludedWorkspaceEdits filters out edits matching any glob in patterns.
func FilterExcludedWorkspaceEdits(ws workspace.Config, found Edits, patterns []string) Edits {
	found.Edits = FilterExcludedEdits(ws, found.Edits, patterns)
	return found
}

// EditSourceFor returns the edit source for a workspace: a walk for an eager
// one, the local layer (through its mount daemon, or local state when
// unmounted) for a lazy one.
func EditSourceFor(h Host, ws workspace.Config) (EditSource, error) {
	root, err := h.workspaceRoot()
	if err != nil {
		return nil, err
	}
	id := h.lazyWorkspaceID(root)
	if id == "" {
		return WalkEditSource{Host: h, WS: ws}, nil
	}
	if h.ReadMountRecord == nil || h.NewDaemonLayerView == nil {
		return nil, fmt.Errorf("lazy workspace mount host callbacks are not configured")
	}
	rec, err := h.ReadMountRecord(id)
	if err != nil {
		return nil, err
	}
	return OverlayEditSource{FS: h.NewDaemonLayerView(rec, root, nil), WS: ws, MountRoot: root}, nil
}

// LazyLayerEditSourceFor returns a layer-base OverlayEditSource for a lazy
// workspace (avoiding .gs/base_snapshot.json), or ok == false for an eager
// checkout workspace.
func LazyLayerEditSourceFor(h Host, ws workspace.Config, ancestorEdits []*corev1.FileEdit) (LayerView, OverlayEditSource, bool, error) {
	root, err := h.workspaceRoot()
	if err != nil {
		return nil, OverlayEditSource{}, false, err
	}
	id := h.lazyWorkspaceID(root)
	if id == "" {
		return nil, OverlayEditSource{}, false, nil
	}
	if h.ReadMountRecord == nil || h.NewDaemonLayerView == nil {
		return nil, OverlayEditSource{}, false, fmt.Errorf("lazy workspace mount host callbacks are not configured")
	}
	rec, err := h.ReadMountRecord(id)
	if err != nil {
		return nil, OverlayEditSource{}, false, err
	}
	view := h.NewDaemonLayerView(rec, root, nil)
	return view, OverlayEditSource{
		FS:            view,
		WS:            ws,
		MountRoot:     root,
		UseLayerBase:  true,
		AncestorEdits: ancestorEdits,
	}, true, nil
}

// WalkEditSource finds edits by hashing every file of an eager workspace (the
// stat cache skips the files whose size, time and mode have not changed) and
// comparing the result with the base.
type WalkEditSource struct {
	Host Host
	WS   workspace.Config
}

// Edits walks and hashes the eager workspace and diffs it against base.
func (s WalkEditSource) Edits(ctx context.Context, base workspace.BaseSnapshot, hashConcurrency int) (Edits, error) {
	current, scanStats, err := ScanFilesWithStats(ctx, s.Host, s.WS, hashConcurrency, base.Files)
	found := Edits{Files: current, Scan: scanStats}
	if err != nil {
		return found, err
	}
	diffStarted := time.Now()
	for p, file := range current {
		baseFile, ok := base.Files[p]
		if ok && baseFile.ContentHash == file.ContentHash && SameWorkspaceMode(baseFile.Mode, file.Mode) {
			continue
		}
		found.Edits = append(found.Edits, &corev1.FileEdit{Op: "upsert", Path: p, ContentHash: file.ContentHash, Mode: file.Mode})
	}
	for p := range base.Files {
		if _, ok := current[p]; !ok {
			found.Edits = append(found.Edits, &corev1.FileEdit{Op: "delete", Path: p})
		}
	}
	SortFileEdits(found.Edits)
	found.DiffDuration = time.Since(diffStarted)
	return found, nil
}

// ReadWorkingFile returns a workspace file's content: from the file on disk
// when there is one (confined without following symlinks), else from the client
// cache by its hash (a lazy workspace's file that was renamed but never read
// has no local copy).
func ReadWorkingFile(file WorkingFile, cache *clientcache.ObjectCache) ([]byte, error) {
	if file.AbsPath != "" {
		rootDir, relPath := splitConfinedWorkingPath(file)
		if workspace.IsSymlinkMode(file.Mode) {
			if dir := filepath.Dir(relPath); dir != "." {
				root, err := os.OpenRoot(rootDir)
				if err != nil {
					return nil, err
				}
				_, statErr := root.Lstat(relPath)
				_ = root.Close()
				if statErr != nil {
					return nil, statErr
				}
			}
			target, err := os.Readlink(file.AbsPath)
			if err != nil {
				return nil, err
			}
			return []byte(target), nil
		}
		root, err := os.OpenRoot(rootDir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && file.ContentHash != "" && cache != nil && cache.Exists(file.ContentHash) {
				return cache.Read(file.ContentHash)
			}
			return nil, err
		}
		f, err := root.Open(relPath)
		if err != nil {
			_ = root.Close()
			if errors.Is(err, fs.ErrNotExist) && file.ContentHash != "" && cache != nil && cache.Exists(file.ContentHash) {
				return cache.Read(file.ContentHash)
			}
			return nil, err
		}
		info, sErr := f.Stat()
		if sErr != nil {
			_ = f.Close()
			_ = root.Close()
			return nil, sErr
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			_ = root.Close()
			return nil, fmt.Errorf("working file %s is not a regular file", file.AbsPath)
		}
		data, rErr := io.ReadAll(f)
		_ = f.Close()
		_ = root.Close()
		return data, rErr
	}
	return cache.Read(file.ContentHash)
}

func splitConfinedWorkingPath(file WorkingFile) (string, string) {
	if file.RelPath != "" {
		if cleanRel, err := CleanConfinedRelPath(file.RelPath); err == nil {
			relSlash := filepath.FromSlash(cleanRel)
			sepSuffix := string(filepath.Separator) + relSlash
			if strings.HasSuffix(file.AbsPath, sepSuffix) {
				rootDir := strings.TrimSuffix(file.AbsPath, sepSuffix)
				if rootDir == "" {
					rootDir = string(filepath.Separator)
				}
				return rootDir, relSlash
			}
		}
	}
	return filepath.Dir(file.AbsPath), filepath.Base(file.AbsPath)
}
