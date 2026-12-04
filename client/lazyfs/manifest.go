// Package lazyfs is the two-layer model of a lazy workspace
// (design/30_lazy_workspaces.md): a read-only base layer, the slice at a
// commit, under a local layer that holds every change the user made, on local
// disk only. It has no FUSE in it: a file system adapter calls it, and the
// CLI asks it for the workspace's edits.
//
// Paths are absolute repository paths ("/acme/app/main.go"). Symbolic links
// are never followed: a caller resolves them, as the kernel does before it
// asks a FUSE file system about a path.
package lazyfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"
)

// Kind is what a path is.
type Kind uint8

const (
	KindFile Kind = iota + 1
	KindDir
	KindSymlink
)

func (k Kind) String() string {
	switch k {
	case KindFile:
		return "file"
	case KindDir:
		return "directory"
	case KindSymlink:
		return "symlink"
	}
	return "unknown"
}

// File modes, as Git and the native model record them.
const (
	ModeFile       uint32 = 0o100644
	ModeExecutable uint32 = 0o100755
	ModeSymlink    uint32 = 0o120000
	ModeDir        uint32 = 0o040000
)

// BaseEntry is one path of the base layer.
type BaseEntry struct {
	Path        string
	Kind        Kind
	Mode        uint32
	Size        int64
	ContentHash string // files and symlinks
	Target      string // symlinks
}

// TreeLoader loads the direct children of a base directory on demand for a
// lazy Manifest.
type TreeLoader interface {
	ListDir(ctx context.Context, commitID, dirPath string) ([]BaseEntry, error)
}

type dirLoadFlight struct {
	done chan struct{}
	err  error
}

// Manifest is the base layer: the listing of the slice at one commit. Eager
// manifests (NewManifest) are immutable and lock-free. Lazy manifests
// (NewLazyManifest) populate directories on demand through a TreeLoader and
// support evicting cold subtrees.
type Manifest struct {
	commitID string
	entries  map[string]BaseEntry
	children map[string][]string // directory -> sorted child names

	// Lazy loading state; all nil/zero when created via NewManifest so eager
	// manifests pay zero synchronization overhead.
	loader   TreeLoader
	mu       sync.RWMutex
	loaded   map[string]bool
	inflight map[string]*dirLoadFlight
}

func normalizeBaseEntry(entry BaseEntry) (BaseEntry, error) {
	p, err := cleanWritablePath(entry.Path)
	if err != nil {
		return BaseEntry{}, err
	}
	entry.Path = p
	switch entry.Kind {
	case KindFile:
		entry.Mode = normalizeFileMode(entry.Mode)
	case KindSymlink:
		entry.Mode = ModeSymlink
	case KindDir:
		entry.Mode = ModeDir
	default:
		return BaseEntry{}, fmt.Errorf("lazyfs: %s has no kind", p)
	}
	return entry, nil
}

// NewManifest builds a manifest from a listing. Directories that a path needs
// but the listing leaves out are added.
func NewManifest(commitID string, entries []BaseEntry) (*Manifest, error) {
	m := &Manifest{
		commitID: commitID,
		entries:  make(map[string]BaseEntry, len(entries)+len(entries)/4+1),
		children: make(map[string][]string, max(len(entries)/8, 1)),
	}
	m.entries["/"] = BaseEntry{Path: "/", Kind: KindDir, Mode: ModeDir}
	for _, entry := range entries {
		p, err := cleanWritablePath(entry.Path)
		if err != nil {
			return nil, err
		}
		if p == "/" {
			continue
		}
		entry.Path = p
		switch entry.Kind {
		case KindFile:
			entry.Mode = normalizeFileMode(entry.Mode)
		case KindSymlink:
			entry.Mode = ModeSymlink
		case KindDir:
			entry.Mode = ModeDir
		default:
			return nil, fmt.Errorf("lazyfs: %s has no kind", p)
		}
		if existing, ok := m.entries[p]; ok && !(existing.Kind == KindDir && entry.Kind == KindDir) {
			return nil, fmt.Errorf("lazyfs: %s is listed twice", p)
		}
		m.entries[p] = entry
		for dir := parentPath(p); dir != "/"; dir = parentPath(dir) {
			existing, ok := m.entries[dir]
			if ok && existing.Kind != KindDir {
				return nil, fmt.Errorf("lazyfs: %s is under %s, which is not a directory", p, dir)
			}
			if ok {
				break
			}
			m.entries[dir] = BaseEntry{Path: dir, Kind: KindDir, Mode: ModeDir}
		}
	}
	for p := range m.entries {
		if p == "/" {
			continue
		}
		dir := parentPath(p)
		m.children[dir] = append(m.children[dir], path.Base(p))
	}
	for dir := range m.children {
		sort.Strings(m.children[dir])
	}
	return m, nil
}

// NewLazyManifest builds a manifest that starts with rootEntries (when non-nil)
// and lazily loads subdirectories on demand via loader. When loader is nil it
// behaves identically to NewManifest.
func NewLazyManifest(commitID string, rootEntries []BaseEntry, loader TreeLoader) (*Manifest, error) {
	m, err := NewManifest(commitID, rootEntries)
	if err != nil {
		return nil, err
	}
	if loader == nil {
		return m, nil
	}
	m.loader = loader
	m.loaded = map[string]bool{}
	m.inflight = map[string]*dirLoadFlight{}
	if rootEntries != nil {
		m.loaded["/"] = true
	}
	return m, nil
}

func (m *Manifest) isLazy() bool {
	return m != nil && m.loader != nil
}

func (m *Manifest) isDirLoaded(dirPath string) bool {
	if m.loader == nil {
		return true
	}
	m.mu.RLock()
	ok := m.loaded[dirPath]
	m.mu.RUnlock()
	return ok
}

// LoadDir ensures the direct children of dirPath are populated when m is backed
// by a TreeLoader, deduplicating concurrent requests for the same directory via
// singleflight. For eager manifests LoadDir is a no-op.
func (m *Manifest) LoadDir(ctx context.Context, dirPath string) error {
	if m.loader == nil {
		return nil
	}
	clean, err := cleanPath(dirPath)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if m.isDirLoaded(clean) {
		return nil
	}

	// Walk ancestors top-down if clean is not yet known in m.entries (or if a
	// concurrent EvictDir dropped an ancestor while loading).
	const maxEvictRetries = 8
	var lastErr error
	for attempt := 0; attempt < maxEvictRetries; attempt++ {
		if clean != "/" {
			if err := m.ensureAncestorsLoaded(ctx, clean); err != nil {
				if errors.Is(err, errDirEvictedDuringLoad) {
					lastErr = err
					continue
				}
				return err
			}
			m.mu.RLock()
			entry, exists := m.entries[clean]
			loaded := m.loaded[clean]
			parentLoaded := m.loaded[parentPath(clean)]
			m.mu.RUnlock()
			if !exists {
				if !parentLoaded {
					lastErr = errDirEvictedDuringLoad
					continue
				}
				return &fs.PathError{Op: "loaddir", Path: clean, Err: fs.ErrNotExist}
			}
			if entry.Kind != KindDir {
				return &fs.PathError{Op: "loaddir", Path: clean, Err: ErrNotDir}
			}
			if loaded {
				return nil
			}
		}
		err := m.loadSingleDir(ctx, clean)
		if errors.Is(err, errDirEvictedDuringLoad) {
			lastErr = err
			continue
		}
		return err
	}
	if lastErr == nil {
		lastErr = errDirEvictedDuringLoad
	}
	return &fs.PathError{Op: "loaddir", Path: clean, Err: lastErr}
}

var errDirEvictedDuringLoad = errors.New("lazyfs: directory evicted during load")

func (m *Manifest) ensureAncestorsLoaded(ctx context.Context, p string) error {
	// Fast check: if p itself is already known in m.entries, ancestors don't
	// need to be reloaded.
	m.mu.RLock()
	_, known := m.entries[p]
	m.mu.RUnlock()
	if known {
		return nil
	}
	var chain []string
	for dir := parentPath(p); ; dir = parentPath(dir) {
		chain = append(chain, dir)
		if dir == "/" {
			break
		}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		anc := chain[i]
		if !m.isDirLoaded(anc) {
			if err := m.loadSingleDir(ctx, anc); err != nil {
				return err
			}
		}
		// Check that the next segment along the chain exists and is a dir.
		if i > 0 {
			next := chain[i-1]
			m.mu.RLock()
			entry, ok := m.entries[next]
			ancLoaded := m.loaded[anc]
			m.mu.RUnlock()
			if !ok {
				if !ancLoaded {
					return errDirEvictedDuringLoad
				}
				return &fs.PathError{Op: "loaddir", Path: p, Err: fs.ErrNotExist}
			}
			if entry.Kind != KindDir {
				return &fs.PathError{Op: "loaddir", Path: p, Err: ErrNotDir}
			}
		}
	}
	return nil
}

func (m *Manifest) loadSingleDir(ctx context.Context, dirPath string) error {
	for {
		m.mu.Lock()
		if m.loaded[dirPath] {
			m.mu.Unlock()
			return nil
		}
		if dirPath != "/" {
			entry, ok := m.entries[dirPath]
			if !ok {
				m.mu.Unlock()
				return errDirEvictedDuringLoad
			}
			if entry.Kind != KindDir {
				m.mu.Unlock()
				return &fs.PathError{Op: "loaddir", Path: dirPath, Err: ErrNotDir}
			}
		}
		if fl, ok := m.inflight[dirPath]; ok {
			m.mu.Unlock()
			select {
			case <-fl.done:
				if fl.err == nil {
					return nil
				}
				// If a peer flight failed only because another caller canceled
				// or timed out its context while our context is still active,
				// retry so healthy followers are not failed by a short-deadline leader.
				if (errors.Is(fl.err, context.Canceled) || errors.Is(fl.err, context.DeadlineExceeded)) && ctx.Err() == nil {
					continue
				}
				return fl.err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		fl := &dirLoadFlight{done: make(chan struct{})}
		m.inflight[dirPath] = fl
		m.mu.Unlock()

		rawEntries, err := m.loader.ListDir(ctx, m.commitID, dirPath)
		var normalized []BaseEntry
		var names []string
		if err == nil {
			normalized, names, err = validateLoadedDirEntries(dirPath, rawEntries)
		}

		m.mu.Lock()
		if err == nil {
			// Guard against an ancestor EvictDir having dropped dirPath while
			// ListDir was in flight so we never insert orphaned entries.
			dirEntry, stillExists := m.entries[dirPath]
			if stillExists && dirEntry.Kind == KindDir {
				for _, entry := range normalized {
					if existing, ok := m.entries[entry.Path]; ok && existing.Kind == KindDir && entry.Kind == KindDir {
						continue
					}
					m.entries[entry.Path] = entry
				}
				m.children[dirPath] = names
				m.loaded[dirPath] = true
			} else {
				err = errDirEvictedDuringLoad
			}
		}
		fl.err = err
		delete(m.inflight, dirPath)
		close(fl.done)
		m.mu.Unlock()
		return err
	}
}

func validateLoadedDirEntries(dirPath string, rawEntries []BaseEntry) ([]BaseEntry, []string, error) {
	if len(rawEntries) == 0 {
		return nil, nil, nil
	}
	seen := make(map[string]BaseEntry, len(rawEntries))
	normalized := make([]BaseEntry, 0, len(rawEntries))
	names := make([]string, 0, len(rawEntries))
	for _, raw := range rawEntries {
		entry, err := normalizeBaseEntry(raw)
		if err != nil {
			return nil, nil, err
		}
		if entry.Path == "/" || entry.Path == dirPath {
			continue
		}
		if parentPath(entry.Path) != dirPath {
			return nil, nil, fmt.Errorf("lazyfs: loaded entry %s is not a direct child of %s: %w", entry.Path, dirPath, fs.ErrInvalid)
		}
		if existing, dup := seen[entry.Path]; dup {
			if existing.Kind == KindDir && entry.Kind == KindDir {
				continue
			}
			return nil, nil, fmt.Errorf("lazyfs: %s is listed twice", entry.Path)
		}
		seen[entry.Path] = entry
		normalized = append(normalized, entry)
		names = append(names, path.Base(entry.Path))
	}
	sort.Strings(names)
	return normalized, names, nil
}

// EvictDir drops all cached descendants strictly beneath dirPath in a lazy
// Manifest so memory can be reclaimed under pressure. The directory entry for
// dirPath itself stays intact in its parent and is marked unloaded so the next
// access reloads its children via the TreeLoader. Returns the number of cached
// entries evicted (always 0 for eager manifests).
func (m *Manifest) EvictDir(dirPath string) int {
	if m.loader == nil {
		return 0
	}
	clean, err := cleanPath(dirPath)
	if err != nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	evicted := 0
	var walk func(dir string)
	walk = func(dir string) {
		for _, name := range m.children[dir] {
			child := joinPath(dir, name)
			if entry, ok := m.entries[child]; ok {
				if entry.Kind == KindDir {
					walk(child)
				}
				delete(m.entries, child)
				evicted++
			}
		}
		delete(m.children, dir)
		delete(m.loaded, dir)
	}
	walk(clean)
	return evicted
}

// ensureDir best-effort loads dirPath (and ancestors) outside f.mu when m is lazy.
func (m *Manifest) ensureDir(ctx context.Context, dirPath string) {
	if m == nil || m.loader == nil {
		return
	}
	if !m.isDirLoaded(dirPath) {
		_ = m.LoadDir(ctx, dirPath)
	}
}

// CommitID is the commit the manifest lists.
func (m *Manifest) CommitID() string { return m.commitID }

// Lookup returns the base entry at p. On a lazy manifest it loads p's parent
// directory on demand if not yet cached.
func (m *Manifest) Lookup(p string) (BaseEntry, bool) {
	if m.loader == nil {
		entry, ok := m.entries[p]
		return entry, ok
	}
	m.mu.RLock()
	if entry, ok := m.entries[p]; ok {
		m.mu.RUnlock()
		return entry, true
	}
	if p == "/" {
		m.mu.RUnlock()
		return BaseEntry{}, false
	}
	parent := parentPath(p)
	if m.loaded[parent] {
		m.mu.RUnlock()
		return BaseEntry{}, false
	}
	m.mu.RUnlock()

	for attempt := 0; attempt < 4; attempt++ {
		if err := m.LoadDir(context.Background(), parent); err != nil {
			break
		}
		m.mu.RLock()
		entry, ok := m.entries[p]
		loaded := m.loaded[parent]
		m.mu.RUnlock()
		if ok || loaded {
			return entry, ok
		}
	}

	m.mu.RLock()
	entry, ok := m.entries[p]
	m.mu.RUnlock()
	return entry, ok
}

// Children returns the names directly under the directory p, sorted. On a lazy
// manifest it loads p on demand if not yet cached.
func (m *Manifest) Children(p string) []string {
	if m.loader == nil {
		return m.children[p]
	}
	m.mu.RLock()
	if m.loaded[p] {
		out := m.children[p]
		m.mu.RUnlock()
		return out
	}
	m.mu.RUnlock()

	for attempt := 0; attempt < 4; attempt++ {
		if err := m.LoadDir(context.Background(), p); err != nil {
			break
		}
		m.mu.RLock()
		if m.loaded[p] {
			out := m.children[p]
			m.mu.RUnlock()
			return out
		}
		m.mu.RUnlock()
	}

	m.mu.RLock()
	out := m.children[p]
	m.mu.RUnlock()
	return out
}

// childrenEntries returns the sorted direct child BaseEntries under p
// atomically, safe against concurrent EvictDir on lazy manifests and lock-free
// on eager manifests.
func (m *Manifest) childrenEntries(p string) []BaseEntry {
	if m.loader == nil {
		names := m.children[p]
		if len(names) == 0 {
			return nil
		}
		out := make([]BaseEntry, len(names))
		for i, name := range names {
			out[i] = m.entries[joinPath(p, name)]
		}
		return out
	}
	for attempt := 0; attempt < 4; attempt++ {
		m.mu.RLock()
		if m.loaded[p] {
			names := m.children[p]
			if len(names) == 0 {
				m.mu.RUnlock()
				return nil
			}
			out := make([]BaseEntry, 0, len(names))
			for _, name := range names {
				if be, ok := m.entries[joinPath(p, name)]; ok {
					out = append(out, be)
				}
			}
			m.mu.RUnlock()
			return out
		}
		m.mu.RUnlock()
		if err := m.LoadDir(context.Background(), p); err != nil {
			return nil
		}
	}
	return nil
}

// snapshotEntries returns a read-only map view of cached entries (zero-copy for
// eager manifests, locked snapshot copy for lazy manifests).
func (m *Manifest) snapshotEntries() map[string]BaseEntry {
	if m.loader == nil {
		return m.entries
	}
	m.mu.RLock()
	out := make(map[string]BaseEntry, len(m.entries))
	for k, v := range m.entries {
		out[k] = v
	}
	m.mu.RUnlock()
	return out
}

// Files calls fn for every file and symlink currently in the manifest, in no order.
func (m *Manifest) Files(fn func(BaseEntry)) {
	if m.loader == nil {
		for _, entry := range m.entries {
			if entry.Kind != KindDir {
				fn(entry)
			}
		}
		return
	}
	m.mu.RLock()
	snapshot := make([]BaseEntry, 0, len(m.entries))
	for _, entry := range m.entries {
		if entry.Kind != KindDir {
			snapshot = append(snapshot, entry)
		}
	}
	m.mu.RUnlock()
	for _, entry := range snapshot {
		fn(entry)
	}
}

// childrenEntriesErr loads p (when lazy) and returns its direct child
// BaseEntries atomically, propagating any real loader error (while treating
// ErrNotExist / ErrNotDir as empty).
func (m *Manifest) childrenEntriesErr(ctx context.Context, p string) ([]BaseEntry, error) {
	if m.loader == nil {
		names := m.children[p]
		if len(names) == 0 {
			return nil, nil
		}
		out := make([]BaseEntry, len(names))
		for i, name := range names {
			out[i] = m.entries[joinPath(p, name)]
		}
		return out, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	const maxRetries = 8
	for attempt := 0; attempt < maxRetries; attempt++ {
		m.mu.RLock()
		if m.loaded[p] {
			names := m.children[p]
			if len(names) == 0 {
				m.mu.RUnlock()
				return nil, nil
			}
			out := make([]BaseEntry, 0, len(names))
			for _, name := range names {
				if be, ok := m.entries[joinPath(p, name)]; ok {
					out = append(out, be)
				}
			}
			m.mu.RUnlock()
			return out, nil
		}
		m.mu.RUnlock()
		if err := m.LoadDir(ctx, p); err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotDir) {
				return nil, nil
			}
			return nil, err
		}
	}
	return nil, &fs.PathError{Op: "loaddir", Path: p, Err: errDirEvictedDuringLoad}
}

// preloadSubtree recursively ensures all directories at and below p are loaded
// when m is lazy, so subsequent operations under f.mu do not perform RPCs.
func (m *Manifest) preloadSubtree(ctx context.Context, p string) error {
	if m == nil || m.loader == nil {
		return nil
	}
	entries, err := m.childrenEntriesErr(ctx, p)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Kind == KindDir {
			if err := m.preloadSubtree(ctx, entry.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

// filesUnder returns every file and symlink under the directory p. On a lazy
// manifest it loads unloaded or evicted subdirectories on demand and
// propagates loader errors rather than silently dropping entries.
func (m *Manifest) filesUnder(ctx context.Context, p string) ([]BaseEntry, error) {
	if m.loader == nil {
		var out []BaseEntry
		var walk func(dir string)
		walk = func(dir string) {
			for _, name := range m.children[dir] {
				child := joinPath(dir, name)
				entry, ok := m.entries[child]
				if !ok {
					continue
				}
				if entry.Kind == KindDir {
					walk(child)
					continue
				}
				out = append(out, entry)
			}
		}
		walk(p)
		return out, nil
	}
	var out []BaseEntry
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := m.childrenEntriesErr(ctx, dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Kind == KindDir {
				if err := walk(entry.Path); err != nil {
					return err
				}
				continue
			}
			out = append(out, entry)
		}
		return nil
	}
	if err := walk(p); err != nil {
		return nil, err
	}
	return out, nil
}

// dirsUnder returns every subdirectory strictly under p. On a lazy manifest it
// loads unloaded or evicted subdirectories on demand and propagates loader errors.
func (m *Manifest) dirsUnder(ctx context.Context, p string) ([]string, error) {
	if m.loader == nil {
		var out []string
		var walk func(dir string)
		walk = func(dir string) {
			for _, name := range m.children[dir] {
				child := joinPath(dir, name)
				entry, ok := m.entries[child]
				if !ok || entry.Kind != KindDir {
					continue
				}
				out = append(out, child)
				walk(child)
			}
		}
		walk(p)
		return out, nil
	}
	var out []string
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := m.childrenEntriesErr(ctx, dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Kind != KindDir {
				continue
			}
			out = append(out, entry.Path)
			if err := walk(entry.Path); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(p); err != nil {
		return nil, err
	}
	return out, nil
}

// cleanPath checks an absolute repository path and returns its clean form.
func cleanPath(p string) (string, error) {
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("lazyfs: path %q is not absolute: %w", p, fs.ErrInvalid)
	}
	clean := path.Clean(p)
	if clean != p && clean+"/" != p {
		return "", fmt.Errorf("lazyfs: path %q is not clean: %w", p, fs.ErrInvalid)
	}
	return clean, nil
}

// hasReservedGsSegment reports whether clean (a clean slash path) names .gs or
// anything beneath a .gs directory at any depth.
func hasReservedGsSegment(clean string) bool {
	if clean == "/.gs" || strings.HasPrefix(clean, "/.gs/") || strings.HasSuffix(clean, "/.gs") || strings.Contains(clean, "/.gs/") {
		return true
	}
	return false
}

// cleanWritablePath checks an absolute repository path and rejects .gs and
// .gs/* segments so neither manifests nor local overlay mutations can shadow
// workspace control metadata.
func cleanWritablePath(p string) (string, error) {
	clean, err := cleanPath(p)
	if err != nil {
		return "", err
	}
	if hasReservedGsSegment(clean) {
		return "", fmt.Errorf("lazyfs: path %q uses reserved .gs segment: %w", p, fs.ErrInvalid)
	}
	return clean, nil
}

func parentPath(p string) string {
	if p == "/" {
		return "/"
	}
	return path.Dir(p)
}

func joinPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

// isUnder reports whether p is strictly below dir.
func isUnder(p, dir string) bool {
	if dir == "/" {
		return p != "/"
	}
	return strings.HasPrefix(p, dir+"/")
}

func normalizeFileMode(mode uint32) uint32 {
	if mode&0o111 != 0 {
		return ModeExecutable
	}
	return ModeFile
}
