package cli

import (
	"context"
	"errors"
	"fmt"
	"gitslice.io/gitslice/internal/workspace"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/internal/mountd"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// overlayEditSource finds a lazy workspace's edits in its local layer
// (design/30_lazy_workspaces.md) instead of walking a directory. It compares
// only the paths the local layer touches, plus, when the base asked about is
// not the layer's own (a changeset lower in a dependency tree), the paths
// where the two bases differ. Untracked files that .gitignore covers are left
// out, as a walk leaves them out.
type overlayEditSource struct {
	fs layerView
	ws WorkspaceConfig
	// mountRoot, when the layers are mounted, is where commands read a
	// changed file's content (through the mount, which fetches what a moved
	// base file needs); otherwise the local layer's file, or the cache.
	mountRoot string
	// useLayerBase asks for edits directly against the layer's own base
	// without materializing a full BaseSnapshot on the client.
	useLayerBase bool
	// ancestorEdits, when non-empty with useLayerBase, are the ordered file
	// edits of ancestor changesets on top of the layer's base commit.
	ancestorEdits []*corev1.FileEdit
	// ignoreUntouchedAncestors skips ancestor paths that have no local overlay
	// edit when stacking from a workspace that has not materialized the parent.
	ignoreUntouchedAncestors bool
	// redirects, when set (or provided by fs via redirectView), excludes build
	// output redirections (such as redirection symlinks) from workspace edits.
	redirects []mountd.Redirect
}

// layerView is what an overlay edit source needs of a lazy workspace's
// layers: a *lazyfs.FS, or a mounted workspace's daemon (*daemonLayerView).
type layerView interface {
	Edits() ([]lazyfs.Edit, error)
	Base() *lazyfs.Manifest
	ReadFile(ctx context.Context, p string) ([]byte, error)
}

type redirectView interface {
	Redirects() []mountd.Redirect
}

type baseLookupView interface {
	EditsWithBase() (edits []lazyfs.Edit, baseCommit string, baseFiles map[string]BaseSnapshotFile, baseDigest string, liveMount bool, err error)
}

type overlayState struct {
	exists    bool
	hash      string
	mode      uint32
	localPath string
}

func (s overlayEditSource) edits(ctx context.Context, base BaseSnapshot, _ int) (workspaceEdits, error) {
	started := time.Now()
	var found workspaceEdits
	var (
		layerEdits []lazyfs.Edit
		baseCommit string
		baseFiles  map[string]BaseSnapshotFile
		baseDigest string
		liveMount  = s.mountRoot != ""
		err        error
	)
	if view, ok := s.fs.(baseLookupView); ok {
		layerEdits, baseCommit, baseFiles, baseDigest, liveMount, err = view.EditsWithBase()
	} else {
		layerEdits, err = s.fs.Edits()
	}
	if err != nil {
		return found, err
	}

	states := map[string]overlayState{}
	for _, edit := range layerEdits {
		if err := ensureNotReservedGsPath(edit.Path); err != nil {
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
		manifest = s.fs.Base()
		if manifest == nil {
			return nil, fmt.Errorf("lazy workspace base manifest is unavailable")
		}
		return manifest, nil
	}

	useDaemonBase := false
	if liveMount {
		if s.useLayerBase {
			useDaemonBase = true
		} else if baseCommit != "" && baseDigest != "" && base.CommitID == baseCommit && snapshotDigest(base) == baseDigest {
			useDaemonBase = true
		}
	}
	if !useDaemonBase {
		m, err := loadManifest()
		if err != nil {
			return found, err
		}
		if s.useLayerBase {
			baseFiles = make(map[string]BaseSnapshotFile, len(states))
			for p := range states {
				if entry, ok := m.Lookup(p); ok && entry.Kind != lazyfs.KindDir {
					baseFiles[p] = BaseSnapshotFile{
						Path:        entry.Path,
						RelPath:     strings.TrimPrefix(entry.Path, "/"),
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
				case entry.ContentHash != file.ContentHash || !sameWorkspaceMode(file.Mode, entry.Mode):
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

	var delta map[string]*BaseSnapshotFile
	if s.useLayerBase && len(s.ancestorEdits) > 0 {
		delta, err = s.applyAncestorEditsDelta(loadManifest, baseFiles, liveMount)
		if err != nil {
			return found, err
		}
		if !s.ignoreUntouchedAncestors {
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

	lookupBase := func(p string) (BaseSnapshotFile, bool) {
		if s.useLayerBase {
			if len(delta) > 0 {
				if entry, inDelta := delta[p]; inDelta {
					if entry == nil {
						return BaseSnapshotFile{}, false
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
		return BaseSnapshotFile{}, false
	}

	paths := make([]string, 0, len(states))
	for p := range states {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	redirects := s.redirects
	if len(redirects) == 0 {
		if rv, ok := s.fs.(redirectView); ok {
			redirects = rv.Redirects()
		}
	}
	found.files = map[string]workingFile{}
	var ignore *workspace.Ignore
	for _, p := range paths {
		if len(redirects) > 0 && mountd.IsRedirectedPath(redirects, p) {
			continue
		}
		state := states[p]
		baseFile, tracked := lookupBase(p)
		rel, err := workspaceRelPath(s.ws, p)
		if err != nil {
			return found, err
		}
		if state.exists && !tracked {
			if shouldSkip(rel, nil) {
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
			found.edits = append(found.edits, &corev1.FileEdit{Op: "delete", Path: p})
		case state.exists && (!tracked || baseFile.ContentHash != state.hash || !sameWorkspaceMode(baseFile.Mode, state.mode)):
			found.edits = append(found.edits, &corev1.FileEdit{Op: "upsert", Path: p, ContentHash: state.hash, Mode: state.mode})
			absPath := state.localPath
			if workspace.IsSymlinkMode(state.mode) {
				absPath = ""
			} else if absPath == "" && liveMount && s.mountRoot != "" {
				absPath = filepath.Join(s.mountRoot, filepath.FromSlash(rel))
			}
			found.files[p] = workingFile{
				BaseSnapshotFile: BaseSnapshotFile{Path: p, RelPath: rel, ContentHash: state.hash, Mode: state.mode},
				AbsPath:          absPath,
			}
		}
	}
	sortFileEdits(found.edits)
	if s.useLayerBase {
		if baseCommit == "" && manifest != nil {
			baseCommit = manifest.CommitID()
		}
		found.baseCommit = baseCommit
		if len(delta) == 0 {
			found.baseFiles = baseFiles
		} else {
			effectiveBase := make(map[string]BaseSnapshotFile, len(found.edits))
			for _, edit := range found.edits {
				if bf, ok := lookupBase(edit.Path); ok {
					effectiveBase[edit.Path] = bf
				}
			}
			found.baseFiles = effectiveBase
		}
	}
	found.diffDuration = time.Since(started)
	return found, nil
}

// applyAncestorEditsDelta applies ordered ancestor changeset edits as a sparse
// delta over the layer's base manifest (nil entry means deleted in the target
// base). It avoids reading the base manifest unless an edit deletes an unknown
// path that could be a directory, or renames/copies paths.
func (s overlayEditSource) applyAncestorEditsDelta(loadManifest func() (*lazyfs.Manifest, error), baseFiles map[string]BaseSnapshotFile, liveMount bool) (map[string]*BaseSnapshotFile, error) {
	delta := make(map[string]*BaseSnapshotFile, len(s.ancestorEdits))
	for _, edit := range s.ancestorEdits {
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
			moved := make(map[string]*BaseSnapshotFile, len(matches))
			oldTrim := strings.TrimRight(edit.OldPath, "/")
			newTrim := strings.TrimRight(edit.Path, "/")
			for existing, file := range matches {
				nextPath := edit.Path
				if existing != edit.OldPath {
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				}
				rel, err := workspaceRelPath(s.ws, nextPath)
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
				rel, err := workspaceRelPath(s.ws, edit.Path)
				if err != nil {
					return nil, err
				}
				mode := edit.Mode
				if mode == 0 {
					mode = 0o100644
				}
				delta[edit.Path] = &BaseSnapshotFile{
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
			copiedMap := make(map[string]*BaseSnapshotFile, len(matches))
			oldTrim := strings.TrimRight(edit.OldPath, "/")
			newTrim := strings.TrimRight(edit.Path, "/")
			for existing, file := range matches {
				nextPath := edit.Path
				if existing != edit.OldPath {
					nextPath = newTrim + strings.TrimPrefix(existing, oldTrim)
				}
				rel, err := workspaceRelPath(s.ws, nextPath)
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
				return nil, userError("invalid_patchset", "patchset file edit has no content hash", "Run gs update-dependents before switching or modifying it.")
			}
			rel, err := workspaceRelPath(s.ws, edit.Path)
			if err != nil {
				return nil, err
			}
			mode := edit.Mode
			if mode == 0 {
				mode = 0o100644
			}
			delta[edit.Path] = &BaseSnapshotFile{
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

func collectBaseEntriesMatching(m *lazyfs.Manifest, delta map[string]*BaseSnapshotFile, oldPath string) map[string]BaseSnapshotFile {
	out := map[string]BaseSnapshotFile{}
	oldPrefix := strings.TrimRight(oldPath, "/") + "/"
	if entry, ok := m.Lookup(oldPath); ok {
		if entry.Kind == lazyfs.KindDir {
			for _, child := range manifestFilesUnderDir(m, oldPath) {
				if _, overridden := delta[child.Path]; overridden {
					continue
				}
				out[child.Path] = BaseSnapshotFile{
					Path:        child.Path,
					RelPath:     strings.TrimPrefix(child.Path, "/"),
					ContentHash: child.ContentHash,
					Mode:        child.Mode,
					Size:        child.Size,
				}
			}
		} else if _, overridden := delta[entry.Path]; !overridden {
			out[entry.Path] = BaseSnapshotFile{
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

// ignoreRules builds the .gitignore matcher over the workspace's layers.
// Callers verify tracked status in O(1) before calling ignore.Skip(rel, false),
// so no N-entry tracked map is built.
func (s overlayEditSource) ignoreRules(ctx context.Context) *workspace.Ignore {
	ig := workspace.NewIgnore("", s.ws)
	ig.Read = func(dir string) []byte {
		globalPath, err := workspaceRelativePathToGlobalPath(s.ws, path.Join(dir, ".gitignore"))
		if err != nil {
			return nil
		}
		data, err := s.fs.ReadFile(ctx, globalPath)
		if err != nil {
			return nil
		}
		return data
	}
	return ig
}

// sameFiles reports whether base lists exactly the manifest's files.
func sameFiles(base BaseSnapshot, manifest *lazyfs.Manifest) bool {
	count := 0
	same := true
	manifest.Files(func(entry lazyfs.BaseEntry) {
		count++
		file, ok := base.Files[entry.Path]
		if !ok || file.ContentHash != entry.ContentHash || !sameWorkspaceMode(file.Mode, entry.Mode) {
			same = false
		}
	})
	return same && count == len(base.Files)
}

// cacheContent is lazyfs.Content over the client object cache: base content is
// read from the cache, and local files are hashed into it, where an upload
// finds them. Fetching what the cache lacks comes with gs mount (phase 2).
type cacheContent struct {
	cache *clientcache.ObjectCache
}

func (c cacheContent) Open(ctx context.Context, hash string) (io.ReadCloser, error) {
	file, err := c.cache.Open(hash)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("content %s is not in the client cache: %w", hash, err)
	}
	return file, err
}

func (c cacheContent) HashFile(p string) (string, error) {
	object, err := c.cache.PutFile(p)
	return object.ContentHash, err
}

func (c cacheContent) HashBytes(data []byte) (string, error) {
	object, err := c.cache.PutBytes(data)
	return object.ContentHash, err
}
