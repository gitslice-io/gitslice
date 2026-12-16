package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// OverlayEditSource finds a lazy workspace's edits in its local layer
// (design/30_lazy_workspaces.md) instead of walking a directory. It compares
// only the paths the local layer touches, plus, when the base asked about is
// not the layer's own (a changeset lower in a dependency tree), the paths
// where the two bases differ. Untracked files that .gitignore covers are left
// out, as a walk leaves them out.
type OverlayEditSource struct {
	FS LayerView
	WS workspace.Config
	// MountRoot, when the layers are mounted, is where commands read a
	// changed file's content (through the mount, which fetches what a moved
	// base file needs); otherwise the local layer's file, or the cache.
	MountRoot string
	// UseLayerBase asks for edits directly against the layer's own base
	// without materializing a full BaseSnapshot on the client.
	UseLayerBase bool
	// AncestorEdits, when non-empty with UseLayerBase, are the ordered file
	// edits of ancestor changesets on top of the layer's base commit.
	AncestorEdits []*corev1.FileEdit
	// IgnoreUntouchedAncestors skips ancestor paths that have no local overlay
	// edit when stacking from a workspace that has not materialized the parent.
	IgnoreUntouchedAncestors bool
	// Redirects, when set (or provided by FS via RedirectView), excludes build
	// output redirections (such as redirection symlinks) from workspace edits.
	Redirects []mountd.Redirect
}

// LayerView is what an OverlayEditSource needs of a lazy workspace's layers:
// a *lazyfs.FS, a mounted workspace's *mount.DaemonLayerView, or a
// mount.CachedLayerView.
type LayerView interface {
	Edits() ([]lazyfs.Edit, error)
	Base() *lazyfs.Manifest
	ReadFile(ctx context.Context, p string) ([]byte, error)
}

// RedirectView is an optional LayerView extension returning active redirects.
type RedirectView interface {
	Redirects() []mountd.Redirect
}

// BaseLookupView is an optional LayerView extension returning daemon-side base
// file metadata alongside raw edits to avoid loading the full manifest.
type BaseLookupView interface {
	EditsWithBase() (edits []lazyfs.Edit, baseCommit string, baseFiles map[string]workspace.BaseSnapshotFile, baseDigest string, liveMount bool, err error)
}

type overlayState struct {
	exists    bool
	hash      string
	mode      uint32
	localPath string
}

// Edits computes the workspace edits from the local overlay layer.
func (s OverlayEditSource) Edits(ctx context.Context, base workspace.BaseSnapshot, _ int) (Edits, error) {
	started := time.Now()
	var found Edits
	var (
		layerEdits []lazyfs.Edit
		baseCommit string
		baseFiles  map[string]workspace.BaseSnapshotFile
		baseDigest string
		liveMount  = s.MountRoot != ""
		err        error
	)
	if view, ok := s.FS.(BaseLookupView); ok {
		layerEdits, baseCommit, baseFiles, baseDigest, liveMount, err = view.EditsWithBase()
	} else {
		layerEdits, err = s.FS.Edits()
	}
	if err != nil {
		return found, err
	}

	states := map[string]overlayState{}
	for _, edit := range layerEdits {
		if err := EnsureNotReservedGsPath(edit.Path); err != nil {
			return found, err
		}
		if edit.Op == "delete" {
			states[edit.Path] = overlayState{}
			continue
		}
		states[edit.Path] = overlayState{exists: true, hash: edit.ContentHash, mode: edit.Mode, localPath: edit.LocalPath}
	}

	var manifest *lazyfs.Manifest
	loadManifest := func() (*lazyfs.Manifest, error) {
		if manifest != nil {
			return manifest, nil
		}
		manifest = s.FS.Base()
		if manifest == nil {
			return nil, fmt.Errorf("lazy workspace base manifest is unavailable")
		}
		return manifest, nil
	}

	useDaemonBase := false
	if liveMount {
		if s.UseLayerBase {
			useDaemonBase = true
		} else if baseCommit != "" && baseDigest != "" && base.CommitID == baseCommit && SnapshotDigest(base) == baseDigest {
			useDaemonBase = true
		}
	}
	if !useDaemonBase {
		m, err := loadManifest()
		if err != nil {
			return found, err
		}
		if s.UseLayerBase {
			baseFiles = make(map[string]workspace.BaseSnapshotFile, len(states))
			for p := range states {
				if entry, ok := m.Lookup(p); ok && entry.Kind != lazyfs.KindDir {
					relPath, relErr := RelPath(s.WS, entry.Path)
					if relErr != nil {
						relPath = strings.TrimPrefix(entry.Path, "/")
					}
					baseFiles[p] = workspace.BaseSnapshotFile{
						Path:        entry.Path,
						RelPath:     relPath,
						ContentHash: entry.ContentHash,
						Mode:        entry.Mode,
						Size:        entry.Size,
					}
				}
			}
		} else if base.CommitID != m.CommitID() || !sameFiles(base, m) {
			// Where the base asked about differs from the layer's base, the
			// workspace shows the layer's base unless the layer changed the path.
			for p, file := range base.Files {
				if _, ok := states[p]; ok {
					continue
				}
				entry, ok := m.Lookup(p)
				switch {
				case !ok || entry.Kind == lazyfs.KindDir:
					states[p] = overlayState{}
				case entry.ContentHash != file.ContentHash || !SameWorkspaceMode(file.Mode, entry.Mode):
					states[p] = overlayState{exists: true, hash: entry.ContentHash, mode: entry.Mode}
				}
			}
			m.Files(func(entry lazyfs.BaseEntry) {
				if _, ok := states[entry.Path]; ok {
					return
				}
				if _, ok := base.Files[entry.Path]; !ok {
					states[entry.Path] = overlayState{exists: true, hash: entry.ContentHash, mode: entry.Mode}
				}
			})
		}
	}

	var delta map[string]*workspace.BaseSnapshotFile
	if s.UseLayerBase && len(s.AncestorEdits) > 0 {
		delta, err = s.applyAncestorEditsDelta(loadManifest, baseFiles, liveMount)
		if err != nil {
			return found, err
		}
		if !s.IgnoreUntouchedAncestors {
			for p := range delta {
				if _, ok := states[p]; ok {
					continue
				}
				m, err := loadManifest()
				if err != nil {
					return found, err
				}
				if entry, ok := m.Lookup(p); ok && entry.Kind != lazyfs.KindDir {
					states[p] = overlayState{exists: true, hash: entry.ContentHash, mode: entry.Mode}
				} else {
					states[p] = overlayState{}
				}
			}
		}
	}

	lookupBase := func(p string) (workspace.BaseSnapshotFile, bool) {
		if s.UseLayerBase {
			if len(delta) > 0 {
				if entry, inDelta := delta[p]; inDelta {
					if entry == nil {
						return workspace.BaseSnapshotFile{}, false
					}
					return *entry, true
				}
			}
			f, ok := baseFiles[p]
			return f, ok
		}
		if f, ok := base.Files[p]; ok {
			return f, true
		}
		if useDaemonBase && baseFiles != nil {
			f, ok := baseFiles[p]
			return f, ok
		}
		return workspace.BaseSnapshotFile{}, false
	}

	paths := make([]string, 0, len(states))
	for p := range states {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	redirects := s.Redirects
	if len(redirects) == 0 {
		if rv, ok := s.FS.(RedirectView); ok {
			redirects = rv.Redirects()
		}
	}
	found.Files = map[string]WorkingFile{}
	var ignore *workspace.Ignore
	for _, p := range paths {
		state := states[p]
		baseFile, tracked := lookupBase(p)
		rel, err := RelPath(s.WS, p)
		if err != nil {
			if len(redirects) > 0 && mountd.IsRedirectedPath(redirects, p) {
				continue
			}
			return found, err
		}
		if len(redirects) > 0 && mountd.IsRedirectedPath(redirects, rel) {
			continue
		}
		if state.exists && !tracked {
			if ShouldSkip(rel, nil) {
				continue
			}
			trackedInLayerBase := false
			if manifest != nil {
				entry, ok := manifest.Lookup(p)
				trackedInLayerBase = ok && entry.Kind != lazyfs.KindDir
			} else if baseFiles != nil {
				_, trackedInLayerBase = baseFiles[p]
			}
			if !trackedInLayerBase {
				if ignore == nil {
					ignore = s.ignoreRules(ctx)
				}
				if ignore.Skip(rel, false) {
					continue
				}
			}
		}
		switch {
		case !state.exists && tracked:
			found.Edits = append(found.Edits, &corev1.FileEdit{Op: "delete", Path: p})
		case state.exists && (!tracked || baseFile.ContentHash != state.hash || !SameWorkspaceMode(baseFile.Mode, state.mode)):
			found.Edits = append(found.Edits, &corev1.FileEdit{Op: "upsert", Path: p, ContentHash: state.hash, Mode: state.mode})
			absPath := state.localPath
			if workspace.IsSymlinkMode(state.mode) {
				absPath = ""
			} else if absPath == "" && liveMount && s.MountRoot != "" {
				absPath = filepath.Join(s.MountRoot, filepath.FromSlash(rel))
			}
			found.Files[p] = WorkingFile{
				BaseSnapshotFile: workspace.BaseSnapshotFile{Path: p, RelPath: rel, ContentHash: state.hash, Mode: state.mode},
				AbsPath:          absPath,
			}
		}
	}
	SortFileEdits(found.Edits)
	if s.UseLayerBase {
		if baseCommit == "" && manifest != nil {
			baseCommit = manifest.CommitID()
		}
		found.BaseCommit = baseCommit
		if len(delta) == 0 {
			found.BaseFiles = baseFiles
		} else {
			effectiveBase := make(map[string]workspace.BaseSnapshotFile, len(found.Edits))
			for _, edit := range found.Edits {
				if bf, ok := lookupBase(edit.Path); ok {
					effectiveBase[edit.Path] = bf
				}
			}
			found.BaseFiles = effectiveBase
		}
	}
	found.DiffDuration = time.Since(started)
	return found, nil
}

// applyAncestorEditsDelta applies ordered ancestor changeset edits as a sparse
// delta over the layer's base manifest (nil entry means deleted in the target
// base). It avoids reading the base manifest unless an edit deletes an unknown
// path that could be a directory, or renames/copies paths.
func (s OverlayEditSource) applyAncestorEditsDelta(loadManifest func() (*lazyfs.Manifest, error), baseFiles map[string]workspace.BaseSnapshotFile, liveMount bool) (map[string]*workspace.BaseSnapshotFile, error) {
	delta := make(map[string]*workspace.BaseSnapshotFile, len(s.AncestorEdits))
	for _, edit := range s.AncestorEdits {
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
			matches := collectBaseEntriesMatching(s.WS, m, delta, edit.OldPath)
			moved := make(map[string]*workspace.BaseSnapshotFile, len(matches))
			oldTrim := strings.TrimRight(edit.OldPath, "/")
			newTrim := strings.TrimRight(edit.Path, "/")
			for existing, file := range matches {
				nextPath := edit.Path
				if existing != edit.OldPath {
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				}
				rel, err := RelPath(s.WS, nextPath)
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
				rel, err := RelPath(s.WS, edit.Path)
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
			matches := collectBaseEntriesMatching(s.WS, m, delta, edit.OldPath)
			copiedMap := make(map[string]*workspace.BaseSnapshotFile, len(matches))
			oldTrim := strings.TrimRight(edit.OldPath, "/")
			newTrim := strings.TrimRight(edit.Path, "/")
			for existing, file := range matches {
				nextPath := edit.Path
				if existing != edit.OldPath {
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				}
				rel, err := RelPath(s.WS, nextPath)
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
				return nil, UserError("invalid_patchset", "patchset file edit has no content hash", "Run gs update-dependents before switching or modifying it.")
			}
			rel, err := RelPath(s.WS, edit.Path)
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

// manifestFilesUnderDir walks only the subtree below dir using manifest.Children.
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

func collectBaseEntriesMatching(ws workspace.Config, m *lazyfs.Manifest, delta map[string]*workspace.BaseSnapshotFile, oldPath string) map[string]workspace.BaseSnapshotFile {
	out := map[string]workspace.BaseSnapshotFile{}
	oldPrefix := strings.TrimRight(oldPath, "/") + "/"
	relFor := func(p string) string {
		if r, err := RelPath(ws, p); err == nil {
			return r
		}
		return strings.TrimPrefix(p, "/")
	}
	if entry, ok := m.Lookup(oldPath); ok {
		if entry.Kind == lazyfs.KindDir {
			for _, child := range manifestFilesUnderDir(m, oldPath) {
				if _, overridden := delta[child.Path]; overridden {
					continue
				}
				out[child.Path] = workspace.BaseSnapshotFile{
					Path:        child.Path,
					RelPath:     relFor(child.Path),
					ContentHash: child.ContentHash,
					Mode:        child.Mode,
					Size:        child.Size,
				}
			}
		} else if _, overridden := delta[entry.Path]; !overridden {
			out[entry.Path] = workspace.BaseSnapshotFile{
				Path:        entry.Path,
				RelPath:     relFor(entry.Path),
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

// ignoreRules builds the .gitignore matcher over the workspace's layers.
// Callers verify tracked status in O(1) before calling ignore.Skip(rel, false),
// so no N-entry tracked map is built.
func (s OverlayEditSource) ignoreRules(ctx context.Context) *workspace.Ignore {
	ig := workspace.NewIgnore("", s.WS)
	ig.Read = func(dir string) []byte {
		globalPath, err := RelativePathToGlobalPath(s.WS, path.Join(dir, ".gitignore"))
		if err != nil {
			return nil
		}
		data, err := s.FS.ReadFile(ctx, globalPath)
		if err != nil {
			return nil
		}
		return data
	}
	return ig
}

// sameFiles reports whether base lists exactly the manifest's files.
func sameFiles(base workspace.BaseSnapshot, manifest *lazyfs.Manifest) bool {
	count := 0
	same := true
	manifest.Files(func(entry lazyfs.BaseEntry) {
		count++
		file, ok := base.Files[entry.Path]
		if !ok || file.ContentHash != entry.ContentHash || !SameWorkspaceMode(file.Mode, entry.Mode) {
			same = false
		}
	})
	return same && count == len(base.Files)
}

// CacheContent implements lazyfs.Content over a client ObjectCache.
type CacheContent struct {
	Cache *clientcache.ObjectCache
}

// Open opens a cached object by content hash.
func (c CacheContent) Open(_ context.Context, hash string) (io.ReadCloser, error) {
	file, err := c.Cache.Open(hash)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("content %s is not in the client cache: %w", hash, err)
	}
	return file, err
}

// HashFile stores p in Cache and returns its content hash.
func (c CacheContent) HashFile(p string) (string, error) {
	object, err := c.Cache.PutFile(p)
	return object.ContentHash, err
}

// HashBytes stores data in Cache and returns its content hash.
func (c CacheContent) HashBytes(data []byte) (string, error) {
	object, err := c.Cache.PutBytes(data)
	return object.ContentHash, err
}
