package mount

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	"gitslice.io/gitslice/client/lazyfs"
)

// LazyMarker is written to .gs/lazy.json in lazy workspaces.
type LazyMarker struct {
	ID string `json:"id"`
}

// WriteLazyWorkspaceState initializes .gs metadata for rec if slice.json is not yet present.
func WriteLazyWorkspaceState(mountsRoot string, rec mountd.Record, manifest *lazyfs.Manifest) error {
	dir := mountd.GsDir(mountsRoot, rec.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "slice.json")); err == nil {
		return nil
	}
	ws := workspace.Config{
		Account:        rec.Account,
		Slice:          rec.Slice,
		SliceID:        rec.SliceID,
		DefinitionHash: rec.DefinitionHash,
		IncludedPaths:  rec.IncludedPaths,
		BaseCommitID:   rec.BaseCommit,
		Layout:         rec.Layout,
		RootPrefix:     rec.RootPrefix,
		ConversationID: rec.ConversationID,
	}
	base := manifestSnapshotForRecord(rec, ws, manifest)
	if err := workspace.WriteCompactJSONFile(filepath.Join(dir, "base_snapshot.json"), base, 0o644); err != nil {
		return err
	}
	for _, file := range []struct {
		name  string
		value any
	}{
		{"state.json", workspace.State{BaseCommitID: rec.BaseCommit}},
		{"lazy.json", LazyMarker{ID: rec.ID}},
		{"slice.json", ws},
	} {
		if err := workspace.WriteJSONFile(filepath.Join(dir, file.name), file.value, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// RefuseInLazyWorkspace returns an error if cwd is inside a lazy workspace.
func RefuseInLazyWorkspace(cwd, what, instead string) error {
	root, err := workspaceRootFrom(cwd)
	if err != nil || mountd.LazyWorkspaceID(root) == "" {
		return nil
	}
	return clibase.UserError("lazy_workspace_unsupported", what+" does not apply to a lazy workspace (gs mount)", instead)
}

func manifestSnapshotForRecord(rec mountd.Record, ws workspace.Config, manifest *lazyfs.Manifest) workspace.BaseSnapshot {
	snapshot := workspace.BaseSnapshot{CommitID: manifest.CommitID(), Files: map[string]workspace.BaseSnapshotFile{}}
	prefix := rec.EffectiveRootPrefix()
	manifest.Files(func(entry lazyfs.BaseEntry) {
		globalPath := entry.Path
		if prefix != "" && !strings.HasPrefix(globalPath, prefix+"/") && globalPath != prefix {
			globalPath = rec.VFSToGlobalPath(globalPath)
		}
		relPath, err := workspace.RelPath(ws, globalPath)
		if err != nil {
			relPath = strings.TrimPrefix(globalPath, "/")
		}
		snapshot.Files[globalPath] = workspace.BaseSnapshotFile{
			Path:        globalPath,
			RelPath:     relPath,
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
			Size:        entry.Size,
		}
	})
	return snapshot
}

// ManifestSnapshot converts manifest into a workspace.BaseSnapshot.
func ManifestSnapshot(manifest *lazyfs.Manifest) workspace.BaseSnapshot {
	snapshot := workspace.BaseSnapshot{CommitID: manifest.CommitID(), Files: map[string]workspace.BaseSnapshotFile{}}
	manifest.Files(func(entry lazyfs.BaseEntry) {
		snapshot.Files[entry.Path] = workspace.BaseSnapshotFile{
			Path:        entry.Path,
			RelPath:     strings.TrimPrefix(entry.Path, "/"),
			ContentHash: entry.ContentHash,
			Mode:        entry.Mode,
			Size:        entry.Size,
		}
	})
	return snapshot
}

// SnapshotDigest computes an order-independent digest of base's tracked files.
func SnapshotDigest(base workspace.BaseSnapshot) string {
	var count int
	var sum1, sum2, xor1 uint64
	for p, file := range base.Files {
		count++
		s1, s2 := mountd.MultisetFileHash(p, file.ContentHash, file.Mode)
		sum1 += s1
		sum2 += s2
		xor1 ^= s1
	}
	return fmt.Sprintf("%d:%016x:%016x:%016x", count, sum1, sum2, xor1)
}

// DaemonLayerView reads a lazy workspace's edits and files through its mount
// daemon, falling back to offline local-layer inspection when unmounted.
type DaemonLayerView struct {
	app         clibase.App
	deps        Deps
	rec         mountd.Record
	id          string
	manifest    *lazyfs.Manifest
	mountRoot   string
	offlineRead func(ctx context.Context, p string) ([]byte, error)
}

// NewDaemonLayerView creates a DaemonLayerView for rec.
func NewDaemonLayerView(app clibase.App, deps Deps, rec mountd.Record, mountRoot string, manifest *lazyfs.Manifest) *DaemonLayerView {
	return &DaemonLayerView{
		app:       app,
		deps:      deps,
		rec:       rec,
		id:        rec.ID,
		manifest:  manifest,
		mountRoot: mountRoot,
	}
}

// Manifest returns the currently cached manifest on this view, if loaded.
func (v *DaemonLayerView) Manifest() *lazyfs.Manifest {
	return v.manifest
}

// Record returns the mountd record backing this layer view.
func (v *DaemonLayerView) Record() mountd.Record {
	return v.rec
}

// EditsWithBase fetches raw local-layer edits and base file metadata from the
// daemon (or offline local layer when unreachable).
func (v *DaemonLayerView) EditsWithBase() ([]lazyfs.Edit, string, map[string]workspace.BaseSnapshotFile, string, bool, error) {
	reply, err := CallDaemon(v.app, v.deps, v.id, mountd.ControlRequest{Op: "edits"})
	if errors.Is(err, mountd.ErrUnreachable) {
		edits, m, oerr := v.offlineEdits()
		if oerr == nil {
			v.manifest = m
			return edits, m.CommitID(), nil, "", false, nil
		}
		return nil, "", nil, "", false, clibase.UserError("lazy_workspace_not_mounted", "cannot reach the mount of this lazy workspace: "+err.Error(), "Mount it again: gs mount <slice> "+v.mountRoot+".")
	}
	if err != nil {
		return nil, "", nil, "", false, err
	}
	if v.manifest != nil && reply.BaseCommit != "" && reply.BaseCommit != v.manifest.CommitID() {
		return nil, "", nil, "", false, clibase.UserError("workspace_changed", "the lazy workspace moved to another base meanwhile", "Run the command again.")
	}
	if reply.BaseCommit != "" {
		v.rec.BaseCommit = reply.BaseCommit
	}
	var baseFiles map[string]workspace.BaseSnapshotFile
	if len(reply.BaseFiles) > 0 {
		baseFiles = make(map[string]workspace.BaseSnapshotFile, len(reply.BaseFiles))
		for k, f := range reply.BaseFiles {
			baseFiles[k] = workspace.BaseSnapshotFile{
				Path:        f.Path,
				RelPath:     f.RelPath,
				ContentHash: f.ContentHash,
				Mode:        f.Mode,
				Size:        f.Size,
			}
		}
	}
	return reply.Edits, reply.BaseCommit, baseFiles, reply.BaseFilesDigest, true, nil
}

func (v *DaemonLayerView) offlineEdits() ([]lazyfs.Edit, *lazyfs.Manifest, error) {
	if !mountd.IsValidID(v.id) {
		return nil, nil, mountd.ErrInvalidID
	}
	local := filepath.Join(StateDir(v.app, v.deps, v.id), "local")
	info, err := os.Lstat(local)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("local layer is not a real directory")
	}
	rec := v.rec
	if rec.ID == "" {
		rec, err = ReadRecord(v.app, v.deps, v.id)
		if err != nil {
			return nil, nil, err
		}
	}
	if recorded, rErr := lazyfs.RecordedBase(local); rErr == nil && recorded != "" && recorded != rec.BaseCommit {
		if _, sErr := os.Stat(ManifestPath(v.app, v.deps, v.id, recorded)); sErr == nil {
			rec.BaseCommit = recorded
		}
	}
	manifest := v.manifest
	if manifest == nil || manifest.CommitID() != rec.BaseCommit {
		manifest, err = LoadManifest(v.app, v.deps, rec)
		if err != nil {
			return nil, nil, err
		}
	}
	layerManifest := manifest
	if prefix := rec.EffectiveRootPrefix(); prefix != "" {
		var entries []lazyfs.BaseEntry
		manifest.Files(func(entry lazyfs.BaseEntry) {
			entries = append(entries, entry)
		})
		vfsEntries := mountd.FilterEntriesForRootPrefix(prefix, entries)
		layerManifest, err = lazyfs.NewManifest(manifest.CommitID(), vfsEntries)
		if err != nil {
			return nil, nil, err
		}
	}
	cache, err := v.deps.objectCache()
	if err != nil {
		return nil, nil, err
	}
	layer, err := lazyfs.Open(local, layerManifest, mountd.CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		return nil, nil, err
	}
	defer layer.Close()
	rawEdits, err := layer.Edits()
	if err != nil {
		return nil, nil, err
	}
	edits := rawEdits
	if rec.IsFlat() && len(rawEdits) > 0 {
		edits = make([]lazyfs.Edit, len(rawEdits))
		for i, ed := range rawEdits {
			ed.Path = rec.VFSToGlobalPath(ed.Path)
			edits[i] = ed
		}
	}
	editByPath := make(map[string]lazyfs.Edit, len(edits))
	for _, edit := range edits {
		editByPath[edit.Path] = edit
	}
	v.offlineRead = func(ctx context.Context, p string) ([]byte, error) {
		if edit, ok := editByPath[p]; ok {
			if edit.Op == "delete" || workspace.IsSymlinkMode(edit.Mode) {
				return nil, fs.ErrNotExist
			}
			if edit.LocalPath != "" {
				return os.ReadFile(edit.LocalPath)
			}
			return cache.Read(edit.ContentHash)
		}
		entry, ok := manifest.Lookup(p)
		if !ok || entry.Kind != lazyfs.KindFile {
			return nil, fs.ErrNotExist
		}
		return cache.Read(entry.ContentHash)
	}
	return edits, manifest, nil
}

// Edits returns raw local-layer edits.
func (v *DaemonLayerView) Edits() ([]lazyfs.Edit, error) {
	edits, _, _, _, _, err := v.EditsWithBase()
	return edits, err
}

// Redirects returns rec's configured build-output redirections.
func (v *DaemonLayerView) Redirects() []mountd.Redirect {
	return v.rec.Redirects
}

// Base returns the loaded base manifest, loading it lazily if needed.
func (v *DaemonLayerView) Base() *lazyfs.Manifest {
	if v.manifest != nil {
		return v.manifest
	}
	rec := v.rec
	if rec.ID == "" {
		if loaded, err := ReadRecord(v.app, v.deps, v.id); err == nil {
			rec = loaded
		}
	}
	if m, err := LoadManifest(v.app, v.deps, rec); err == nil {
		v.manifest = m
	}
	return v.manifest
}

// ReadFile reads a non-reserved regular file from the mount (or offline layer).
func (v *DaemonLayerView) ReadFile(ctx context.Context, p string) ([]byte, error) {
	if err := ensureNotReservedGsPath(p); err != nil {
		return nil, err
	}
	if v.offlineRead != nil {
		return v.offlineRead(ctx, p)
	}
	vfsPath, ok := v.rec.GlobalToVFSPath(p)
	if !ok {
		return nil, fs.ErrNotExist
	}
	rel, err := cleanConfinedRelPath(strings.TrimPrefix(vfsPath, "/"))
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(v.mountRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrInvalid
	}
	return io.ReadAll(file)
}
