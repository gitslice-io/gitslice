package lazyfs

import (
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"
)

// node is a path in the merged view.
type node struct {
	kind     Kind
	mode     uint32
	size     int64
	modTime  time.Time // local files
	hash     string    // base files and symlinks, references
	local    string    // a local file's name under files/
	target   string    // symlinks
	ino      uint64
	gen      uint64
	base     bool   // the unmodified base layer at the exact same path shows through
	basePath string // mapped path in f.base when backed by base (directly or via BaseOrigin)
	opaque   bool
}

// baseVisibleLocked reports whether the base layer shows through directly at p:
// no proper ancestor has a local entry other than a plain (not opaque) directory.
func (f *FS) baseVisibleLocked(p string) bool {
	for dir := parentPath(p); dir != "/"; dir = parentPath(dir) {
		entry := f.entries[dir]
		if entry != nil && !(entry.Kind == entryDir && !entry.Opaque) {
			return false
		}
	}
	return true
}

// mappedBasePathLocked maps p through any enclosing BaseOrigin directory.
// It returns (basePath, true) when the base layer shows through at p (either
// directly or via an ancestor's BaseOrigin), or ("", false) when a proper
// ancestor hides the base layer with a plain opaque dir or non-dir local entry.
func (f *FS) mappedBasePathLocked(p string) (string, bool) {
	for cur := parentPath(p); cur != "/"; cur = parentPath(cur) {
		entry := f.entries[cur]
		if entry == nil {
			continue
		}
		if entry.Kind != entryDir {
			return "", false
		}
		if entry.BaseOrigin != "" {
			return entry.BaseOrigin + p[len(cur):], true
		}
		if entry.Opaque {
			return "", false
		}
	}
	return p, true
}

// originClaimedElsewhereLocked reports whether originPath's deterministic base
// inode belongs to another active BaseOrigin subtree (for example after a
// moved directory's original path was restored).
func (f *FS) originClaimedElsewhereLocked(livePath, originPath string) bool {
	if len(f.baseOrigins) == 0 || livePath != originPath {
		return false
	}
	for liveDir, origDir := range f.baseOrigins {
		if liveDir == origDir {
			continue
		}
		if originPath == origDir || isUnder(originPath, origDir) {
			return true
		}
	}
	return false
}

func (f *FS) statLocal(name string) (int64, time.Time, error) {
	f.mu.RLock()
	filesRoot := f.filesRoot
	f.mu.RUnlock()
	return statLocalWithRoot(filesRoot, name)
}

func (f *FS) statLocalLocked(name string) (int64, time.Time, error) {
	return statLocalWithRoot(f.filesRoot, name)
}

func statLocalWithRoot(filesRoot *os.Root, name string) (int64, time.Time, error) {
	if filesRoot == nil {
		return 0, time.Time{}, fs.ErrClosed
	}
	if !isValidLocalName(name) {
		return 0, time.Time{}, fmt.Errorf("lazyfs: invalid local content name %q: %w", name, fs.ErrInvalid)
	}
	info, err := filesRoot.Lstat(name)
	if err != nil {
		return 0, time.Time{}, err
	}
	if !info.Mode().IsRegular() {
		return 0, time.Time{}, fmt.Errorf("lazyfs: local content %q is not a regular file: %w", name, fs.ErrInvalid)
	}
	return info.Size(), info.ModTime(), nil
}

// lookupMetaLocked returns the merged view at p without stating local content
// files on disk.
func (f *FS) lookupMetaLocked(p string) (node, bool) {
	if p == "/" {
		return node{kind: KindDir, mode: ModeDir, ino: RootIno, gen: f.inodes.rootGenNow()}, true
	}
	if entry := f.entries[p]; entry != nil {
		gen := entry.Gen
		if gen == 0 {
			gen = 1
		}
		switch entry.Kind {
		case entryWhiteout:
			return node{}, false
		case entryFile:
			return node{kind: KindFile, mode: entry.Mode, local: entry.Local, ino: entry.Ino, gen: gen}, true
		case entryRef:
			return node{kind: KindFile, mode: entry.Mode, size: entry.Size, hash: entry.Hash, ino: entry.Ino, gen: gen}, true
		case entryDir:
			return node{kind: KindDir, mode: ModeDir, opaque: entry.Opaque, basePath: entry.BaseOrigin, ino: entry.Ino, gen: gen}, true
		case entrySymlink:
			return node{kind: KindSymlink, mode: ModeSymlink, size: int64(len(entry.Target)), target: entry.Target, ino: entry.Ino, gen: gen}, true
		}
	}
	basePath, ok := f.mappedBasePathLocked(p)
	if !ok {
		return node{}, false
	}
	entry, ok := f.base.Lookup(basePath)
	if !ok {
		return node{}, false
	}
	ino, gen := f.inodes.baseInoAndGen(p, basePath, f.originClaimedElsewhereLocked(p, basePath))
	return node{
		kind:     entry.Kind,
		mode:     entry.Mode,
		size:     entry.Size,
		hash:     entry.ContentHash,
		target:   entry.Target,
		ino:      ino,
		gen:      gen,
		base:     basePath == p,
		basePath: basePath,
	}, true
}

// lookupLocked returns the merged view at p, including local file size/mtime.
func (f *FS) lookupLocked(p string) (node, bool) {
	n, ok := f.lookupMetaLocked(p)
	if ok && n.local != "" {
		if size, modTime, err := f.statLocalLocked(n.local); err == nil {
			n.size, n.modTime = size, modTime
		}
	}
	return n, ok
}

// baseDirPathLocked returns the base manifest directory whose children show
// through under directory p in the merged view, if any.
func (f *FS) baseDirPathLocked(p string, n node) (string, bool) {
	if p == "/" {
		return "/", true
	}
	if entry := f.entries[p]; entry != nil {
		if entry.Kind != entryDir {
			return "", false
		}
		if entry.BaseOrigin != "" {
			if baseEntry, ok := f.base.Lookup(entry.BaseOrigin); ok && baseEntry.Kind == KindDir {
				return entry.BaseOrigin, true
			}
			return "", false
		}
		if entry.Opaque {
			return "", false
		}
	}
	basePath, ok := f.mappedBasePathLocked(p)
	if !ok {
		return "", false
	}
	baseEntry, ok := f.base.Lookup(basePath)
	if !ok || baseEntry.Kind != KindDir {
		return "", false
	}
	return basePath, true
}

// hasChildrenLocked reports whether directory p has any visible entries without
// allocating or sorting.
func (f *FS) hasChildrenLocked(p string, n node) bool {
	localChildren := f.children[p]
	for name := range localChildren {
		if entry := f.entries[joinPath(p, name)]; entry != nil && entry.Kind != entryWhiteout {
			return true
		}
	}
	if baseDir, ok := f.baseDirPathLocked(p, n); ok {
		for _, name := range f.base.Children(baseDir) {
			if _, shadowed := localChildren[name]; !shadowed {
				return true
			}
		}
	}
	return false
}

// childNamesLocked lists the names under the directory p in the merged view.
func (f *FS) childNamesLocked(p string, n node) []string {
	localChildren := f.children[p]
	baseDir, hasBase := f.baseDirPathLocked(p, n)
	if len(localChildren) == 0 {
		if !hasBase {
			return nil
		}
		baseNames := f.base.Children(baseDir)
		names := make([]string, len(baseNames))
		copy(names, baseNames)
		return names
	}
	var baseNames []string
	if hasBase {
		baseNames = f.base.Children(baseDir)
	}
	names := make([]string, 0, len(baseNames)+len(localChildren))
	for _, name := range baseNames {
		if _, shadowed := localChildren[name]; !shadowed {
			names = append(names, name)
		}
	}
	for name := range localChildren {
		if entry := f.entries[joinPath(p, name)]; entry != nil && entry.Kind != entryWhiteout {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// resolveParentLocked checks that the parent of p exists and is a directory,
// failing as a file system would: ENOENT for a missing component, ENOTDIR for
// one that is not a directory.
func (f *FS) resolveParentLocked(op, p string) error {
	if p == "/" {
		return &fs.PathError{Op: op, Path: p, Err: fs.ErrInvalid}
	}
	parent := parentPath(p)
	var walk []string
	for dir := parent; dir != "/"; dir = parentPath(dir) {
		walk = append(walk, dir)
	}
	for i := len(walk) - 1; i >= 0; i-- {
		n, ok := f.lookupMetaLocked(walk[i])
		if !ok {
			return &fs.PathError{Op: op, Path: p, Err: fs.ErrNotExist}
		}
		if n.kind != KindDir {
			return &fs.PathError{Op: op, Path: p, Err: ErrNotDir}
		}
	}
	return nil
}

// resolveMetaLocked looks p up as a file system would without stating local
// content on disk.
func (f *FS) resolveMetaLocked(op, p string) (node, error) {
	if p == "/" {
		n, _ := f.lookupMetaLocked(p)
		return n, nil
	}
	if err := f.resolveParentLocked(op, p); err != nil {
		return node{}, err
	}
	n, ok := f.lookupMetaLocked(p)
	if !ok {
		return node{}, &fs.PathError{Op: op, Path: p, Err: fs.ErrNotExist}
	}
	return n, nil
}

// resolveLocked looks p up as a file system would: ENOTDIR when a component
// on the way is not a directory, ENOENT when p or a component is missing.
func (f *FS) resolveLocked(op, p string) (node, error) {
	n, err := f.resolveMetaLocked(op, p)
	if err != nil {
		return node{}, err
	}
	if n.local != "" {
		size, modTime, err := f.statLocalLocked(n.local)
		if err != nil {
			return node{}, &fs.PathError{Op: op, Path: p, Err: err}
		}
		n.size, n.modTime = size, modTime
	}
	return n, nil
}

// localEntriesUnderLocked returns the local paths at and below p.
//
// It walks f.localTree only (which tracks directories that contain local
// entries or descendants), so its cost is strictly O(|local entries under p|)
// regardless of the size of the base manifest or BaseOrigin subtrees.
func (f *FS) localEntriesUnderLocked(p string) []string {
	var out []string
	if _, ok := f.entries[p]; ok {
		out = append(out, p)
	}
	var walk func(dir string)
	walk = func(dir string) {
		for child := range f.localTree[dir] {
			f.subtreeWalkVisits++
			if _, ok := f.entries[child]; ok {
				out = append(out, child)
			}
			walk(child)
		}
	}
	walk(p)
	sort.Strings(out)
	if checkSubtreeWalk {
		var want []string
		for q := range f.entries {
			if q == p || isUnder(q, p) {
				want = append(want, q)
			}
		}
		sort.Strings(want)
		if strings.Join(want, "\n") != strings.Join(out, "\n") {
			panic(fmt.Sprintf("lazyfs: entries under %s: walked %v, want %v", p, out, want))
		}
	}
	return out
}

// checkSubtreeWalk makes localEntriesUnderLocked compare its walk with a scan
// of every entry. Tests turn it on.
var checkSubtreeWalk = false
