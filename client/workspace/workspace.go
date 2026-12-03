// Package workspace provides a materialized local workspace manager built on
// top of gitslice.io/gitslice/client.Remote, client/cache, and core/diffutil.
//
// It handles checkout initialization, local status detection, unified diffing,
// cache-backed restore, 3-way auto-merging sync, and committing edits back to
// any Remote implementation.
package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/client"
	"gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/core/objectid"
)

const (
	metadataDirName  = ".gitslice-ws"
	stateFileName    = "state.json"
	manifestFileName = "manifest.json"
)

// ChangeKind classifies a local workspace modification against its base snapshot.
type ChangeKind string

const (
	ChangeAdded    ChangeKind = "added"
	ChangeModified ChangeKind = "modified"
	ChangeDeleted  ChangeKind = "deleted"
)

// Change describes one local modification discovered by Status.
type Change struct {
	Path        string
	Kind        ChangeKind
	BaseHash    string
	CurrentHash string
	Mode        uint32
	Size        int64
}

// SyncResult summarizes the outcome of Workspace.Sync.
type SyncResult struct {
	OldCommitID string
	NewCommitID string
	Updated     []string
	Removed     []string
	Merged      []string
	Conflicts   []string
}

type diskState struct {
	View         client.ViewRef `json:"view"`
	BaseCommitID string         `json:"base_commit_id"`
}

type diskManifestEntry struct {
	Path        string `json:"path"`
	ContentHash string `json:"content_hash"`
	Mode        uint32 `json:"mode"`
	Size        int64  `json:"size"`
}

// Workspace manages a checked-out directory backed by a shared local cache and
// a transport-agnostic client.Remote.
type Workspace struct {
	root   string
	remote client.Remote
	cache  *cache.ObjectCache
	state  diskState
	base   map[string]diskManifestEntry
}

// Init checks out view at its latest remote head into dir, hydrating files from
// objectCache and downloading only missing blobs from remote.
func Init(ctx context.Context, dir string, remote client.Remote, objectCache *cache.ObjectCache, view client.ViewRef) (*Workspace, error) {
	if remote == nil || objectCache == nil {
		return nil, fmt.Errorf("workspace: remote and object cache are required")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return nil, err
	}
	head, err := remote.Head(ctx, view)
	if err != nil {
		return nil, err
	}
	manifest, err := remote.ListManifest(ctx, view, head)
	if err != nil {
		return nil, err
	}

	ws := &Workspace{
		root:   absDir,
		remote: remote,
		cache:  objectCache,
		state:  diskState{View: view, BaseCommitID: head},
		base:   map[string]diskManifestEntry{},
	}
	if err := ws.hydrateManifest(ctx, head, manifest); err != nil {
		return nil, err
	}
	if err := ws.saveMetadata(); err != nil {
		return nil, err
	}
	return ws, nil
}

// Open opens an existing workspace previously created by Init.
func Open(dir string, remote client.Remote, objectCache *cache.ObjectCache) (*Workspace, error) {
	if remote == nil || objectCache == nil {
		return nil, fmt.Errorf("workspace: remote and object cache are required")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	metaDir := filepath.Join(absDir, metadataDirName)
	stateBytes, err := os.ReadFile(filepath.Join(metaDir, stateFileName))
	if err != nil {
		return nil, err
	}
	var st diskState
	if err := json.Unmarshal(stateBytes, &st); err != nil {
		return nil, err
	}
	manifestBytes, err := os.ReadFile(filepath.Join(metaDir, manifestFileName))
	if err != nil {
		return nil, err
	}
	var entries []diskManifestEntry
	if err := json.Unmarshal(manifestBytes, &entries); err != nil {
		return nil, err
	}
	base := make(map[string]diskManifestEntry, len(entries))
	for _, e := range entries {
		base[e.Path] = e
	}
	return &Workspace{
		root:   absDir,
		remote: remote,
		cache:  objectCache,
		state:  st,
		base:   base,
	}, nil
}

// Root returns the workspace's absolute directory on disk.
func (w *Workspace) Root() string { return w.root }

// BaseCommitID returns the remote commit ID currently checked out.
func (w *Workspace) BaseCommitID() string { return w.state.BaseCommitID }

// View returns the ViewRef tracked by this workspace.
func (w *Workspace) View() client.ViewRef { return w.state.View }

// Status scans disk and returns all local additions, modifications, and deletions
// relative to the workspace's base manifest.
func (w *Workspace) Status() ([]Change, error) {
	onDisk := map[string]struct {
		hash string
		mode uint32
		size int64
	}{}

	err := filepath.WalkDir(w.root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if p != w.root && d.Name() == metadataDirName {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(w.root, p)
		if err != nil {
			return err
		}
		repoPath := "/" + filepath.ToSlash(rel)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := uint32(0o100644)
		if info.Mode().Perm()&0o111 != 0 {
			mode = 0o100755
		}
		onDisk[repoPath] = struct {
			hash string
			mode uint32
			size int64
		}{
			hash: objectid.RawContentHash(data),
			mode: mode,
			size: int64(len(data)),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var changes []Change
	for repoPath, cur := range onDisk {
		baseEntry, ok := w.base[repoPath]
		if !ok {
			changes = append(changes, Change{
				Path:        repoPath,
				Kind:        ChangeAdded,
				CurrentHash: cur.hash,
				Mode:        cur.mode,
				Size:        cur.size,
			})
			continue
		}
		if cur.hash != baseEntry.ContentHash || (baseEntry.Mode != 0 && cur.mode != baseEntry.Mode) {
			changes = append(changes, Change{
				Path:        repoPath,
				Kind:        ChangeModified,
				BaseHash:    baseEntry.ContentHash,
				CurrentHash: cur.hash,
				Mode:        cur.mode,
				Size:        cur.size,
			})
		}
	}
	for repoPath, baseEntry := range w.base {
		if _, ok := onDisk[repoPath]; !ok {
			changes = append(changes, Change{
				Path:     repoPath,
				Kind:     ChangeDeleted,
				BaseHash: baseEntry.ContentHash,
			})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, nil
}

// Diff renders a unified diff of all local workspace changes against the base snapshot.
func (w *Workspace) Diff() (string, error) {
	changes, err := w.Status()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, ch := range changes {
		var oldFile, newFile diffutil.File
		if ch.BaseHash != "" {
			data, err := w.readCachedBlob(ch.BaseHash)
			if err != nil {
				return "", err
			}
			oldFile = diffutil.File{Path: ch.Path, Data: data, Exists: true}
		}
		if ch.Kind != ChangeDeleted {
			data, err := os.ReadFile(w.diskPath(ch.Path))
			if err != nil {
				return "", err
			}
			newFile = diffutil.File{Path: ch.Path, Data: data, Exists: true}
		}
		b.WriteString(diffutil.UnifiedFileDiff(oldFile, newFile))
	}
	return b.String(), nil
}

// Restore resets local changes for the specified canonical paths (or all paths
// if none are provided) back to the workspace's base snapshot.
func (w *Workspace) Restore(repoPaths ...string) error {
	changes, err := w.Status()
	if err != nil {
		return err
	}
	filter := map[string]bool{}
	for _, p := range repoPaths {
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		filter[p] = true
	}
	for _, ch := range changes {
		if len(filter) > 0 && !filter[ch.Path] {
			continue
		}
		target := w.diskPath(ch.Path)
		if ch.Kind == ChangeAdded {
			if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		baseEntry := w.base[ch.Path]
		data, err := w.readCachedBlob(baseEntry.ContentHash)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(target, data, filePerm(baseEntry.Mode)); err != nil {
			return err
		}
	}
	return nil
}

// Sync updates the workspace to the latest remote Head, preserving local edits
// and performing 3-way line-level merges when autoMerge is true.
func (w *Workspace) Sync(ctx context.Context, autoMerge bool) (SyncResult, error) {
	oldCommit := w.state.BaseCommitID
	newCommit, err := w.remote.Head(ctx, w.state.View)
	if err != nil {
		return SyncResult{}, err
	}
	if newCommit == oldCommit {
		return SyncResult{OldCommitID: oldCommit, NewCommitID: newCommit}, nil
	}

	localChanges, err := w.Status()
	if err != nil {
		return SyncResult{}, err
	}
	dirty := make(map[string]Change, len(localChanges))
	for _, ch := range localChanges {
		dirty[ch.Path] = ch
	}

	newManifest, err := w.remote.ListManifest(ctx, w.state.View, newCommit)
	if err != nil {
		return SyncResult{}, err
	}
	nextEntries := map[string]diskManifestEntry{}
	var missing []lazyfs.BaseEntry
	seenMissing := map[string]bool{}
	newManifest.Files(func(entry lazyfs.BaseEntry) {
		if entry.Kind == lazyfs.KindDir {
			return
		}
		nextEntries[entry.Path] = diskManifestEntry{
			Path:        entry.Path,
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
			Size:        entry.Size,
		}
		if entry.ContentHash != "" && !w.cache.Exists(entry.ContentHash) && !seenMissing[entry.ContentHash] {
			seenMissing[entry.ContentHash] = true
			missing = append(missing, entry)
		}
	})
	if len(missing) > 0 {
		if _, _, err := w.remote.FetchBlobs(ctx, w.state.View, newCommit, missing, w.cache); err != nil {
			return SyncResult{}, err
		}
	}

	res := SyncResult{OldCommitID: oldCommit, NewCommitID: newCommit}

	// Apply remote additions and updates.
	for repoPath, nextEntry := range nextEntries {
		prevEntry, hadPrev := w.base[repoPath]
		if hadPrev && prevEntry.ContentHash == nextEntry.ContentHash && prevEntry.Mode == nextEntry.Mode {
			continue
		}
		theirsData, err := w.readCachedBlob(nextEntry.ContentHash)
		if err != nil {
			return SyncResult{}, err
		}
		target := w.diskPath(repoPath)
		if ch, isDirty := dirty[repoPath]; isDirty && ch.Kind != ChangeDeleted {
			oursData, err := os.ReadFile(target)
			if err != nil {
				return SyncResult{}, err
			}
			var baseData []byte
			if hadPrev {
				baseData, err = w.readCachedBlob(prevEntry.ContentHash)
				if err != nil {
					return SyncResult{}, err
				}
			}
			if autoMerge {
				merged, clean := diffutil.Merge3(baseData, oursData, theirsData, "local", "remote")
				if err := writeFileAtomic(target, merged, filePerm(nextEntry.Mode)); err != nil {
					return SyncResult{}, err
				}
				if clean {
					res.Merged = append(res.Merged, repoPath)
				} else {
					res.Conflicts = append(res.Conflicts, repoPath)
				}
			} else {
				res.Conflicts = append(res.Conflicts, repoPath)
			}
			continue
		}
		if err := writeFileAtomic(target, theirsData, filePerm(nextEntry.Mode)); err != nil {
			return SyncResult{}, err
		}
		res.Updated = append(res.Updated, repoPath)
	}

	// Remove files deleted remotely (unless locally modified).
	for repoPath := range w.base {
		if _, stillPresent := nextEntries[repoPath]; stillPresent {
			continue
		}
		if ch, isDirty := dirty[repoPath]; isDirty && ch.Kind != ChangeDeleted {
			res.Conflicts = append(res.Conflicts, repoPath)
			continue
		}
		if err := os.Remove(w.diskPath(repoPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return SyncResult{}, err
		}
		res.Removed = append(res.Removed, repoPath)
	}

	w.state.BaseCommitID = newCommit
	w.base = nextEntries
	if err := w.saveMetadata(); err != nil {
		return SyncResult{}, err
	}

	sort.Strings(res.Updated)
	sort.Strings(res.Removed)
	sort.Strings(res.Merged)
	sort.Strings(res.Conflicts)
	return res, nil
}

// Commit stages all local edits into the shared object cache, submits them to
// Remote.Commit, and refreshes the workspace's base state on success.
func (w *Workspace) Commit(ctx context.Context, author, message string, autoMerge bool) (client.CommitResult, error) {
	changes, err := w.Status()
	if err != nil {
		return client.CommitResult{}, err
	}
	if len(changes) == 0 {
		return client.CommitResult{}, fmt.Errorf("workspace: no local changes to commit")
	}

	edits := make([]client.Edit, 0, len(changes))
	for _, ch := range changes {
		if ch.Kind == ChangeDeleted {
			edits = append(edits, client.Edit{Path: ch.Path, Delete: true})
			continue
		}
		obj, err := w.cache.PutFile(w.diskPath(ch.Path))
		if err != nil {
			return client.CommitResult{}, err
		}
		edits = append(edits, client.Edit{
			Path:        ch.Path,
			ContentHash: obj.ContentHash,
			Size:        obj.Size,
			Mode:        ch.Mode,
		})
	}

	res, err := w.remote.Commit(ctx, client.CommitRequest{
		View:         w.state.View,
		BaseCommitID: w.state.BaseCommitID,
		Edits:        edits,
		Author:       author,
		Message:      message,
		AutoMerge:    autoMerge,
	})
	if err != nil {
		return client.CommitResult{}, err
	}

	manifest, err := w.remote.ListManifest(ctx, w.state.View, res.CommitID)
	if err != nil {
		return res, err
	}
	if err := w.hydrateManifest(ctx, res.CommitID, manifest); err != nil {
		return res, err
	}
	w.state.BaseCommitID = res.CommitID
	if err := w.saveMetadata(); err != nil {
		return res, err
	}
	return res, nil
}

func (w *Workspace) hydrateManifest(ctx context.Context, commitID string, manifest *lazyfs.Manifest) error {
	var missing []lazyfs.BaseEntry
	seen := map[string]bool{}
	nextBase := map[string]diskManifestEntry{}

	manifest.Files(func(entry lazyfs.BaseEntry) {
		if entry.Kind == lazyfs.KindDir {
			return
		}
		nextBase[entry.Path] = diskManifestEntry{
			Path:        entry.Path,
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
			Size:        entry.Size,
		}
		if entry.ContentHash != "" && !w.cache.Exists(entry.ContentHash) && !seen[entry.ContentHash] {
			seen[entry.ContentHash] = true
			missing = append(missing, entry)
		}
	})
	if len(missing) > 0 {
		if _, _, err := w.remote.FetchBlobs(ctx, w.state.View, commitID, missing, w.cache); err != nil {
			return err
		}
	}

	// Remove stale files no longer in the manifest.
	for oldPath := range w.base {
		if _, exists := nextBase[oldPath]; !exists {
			_ = os.Remove(w.diskPath(oldPath))
		}
	}
	for repoPath, entry := range nextBase {
		data, err := w.readCachedBlob(entry.ContentHash)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(w.diskPath(repoPath), data, filePerm(entry.Mode)); err != nil {
			return err
		}
	}
	w.base = nextBase
	return nil
}

func (w *Workspace) saveMetadata() error {
	metaDir := filepath.Join(w.root, metadataDirName)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return err
	}
	stateBytes, err := json.MarshalIndent(w.state, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(metaDir, stateFileName), stateBytes, 0o644); err != nil {
		return err
	}
	entries := make([]diskManifestEntry, 0, len(w.base))
	for _, e := range w.base {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	manifestBytes, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(metaDir, manifestFileName), manifestBytes, 0o644)
}

func (w *Workspace) readCachedBlob(hash string) ([]byte, error) {
	p, err := w.cache.Path(hash)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

func (w *Workspace) diskPath(repoPath string) string {
	return filepath.Join(w.root, filepath.FromSlash(strings.TrimPrefix(repoPath, "/")))
}

func filePerm(mode uint32) os.FileMode {
	if mode&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func writeFileAtomic(target string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, target)
}
