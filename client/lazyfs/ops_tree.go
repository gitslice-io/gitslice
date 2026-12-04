package lazyfs

import (
	"context"
	"io/fs"
	"os"
)

// Mkdir makes the directory p.
func (f *FS) Mkdir(p string) error {
	p, err := cleanWritablePath(p)
	if err != nil {
		return err
	}
	f.preloadLazyBaseDir(context.Background(), p, false)

	var plan *compactPlan
	defer func() {
		f.afterMutation(plan, nil, false)
	}()

	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.resolveParentLocked("mkdir", p); err != nil {
		return err
	}
	if _, exists := f.lookupMetaLocked(p); exists {
		return &fs.PathError{Op: "mkdir", Path: p, Err: fs.ErrExist}
	}
	// A directory made where the base (or an enclosing BaseOrigin) has one
	// (now deleted) must not bring the base's entries back.
	opaque := false
	if basePath, ok := f.mappedBasePathLocked(p); ok {
		if baseEntry, inBase := f.base.Lookup(basePath); inBase && baseEntry.Kind == KindDir {
			opaque = true
		}
	}
	ino := f.inodes.allocIno()
	gen := f.inodes.genForNewPath(p)
	plan, err = f.commitLocked(map[string]*localEntry{
		p: {Kind: entryDir, Opaque: opaque, Ino: ino, Gen: gen},
	})
	if err != nil {
		return err
	}
	f.changes.record("mkdir", p, "")
	return nil
}

// Symlink makes p a symlink to target.
func (f *FS) Symlink(target, p string) error {
	p, err := cleanWritablePath(p)
	if err != nil {
		return err
	}
	f.preloadLazyBaseDir(context.Background(), p, false)

	var plan *compactPlan
	defer func() {
		f.afterMutation(plan, nil, false)
	}()

	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.resolveParentLocked("symlink", p); err != nil {
		return err
	}
	if _, exists := f.lookupMetaLocked(p); exists {
		return &fs.PathError{Op: "symlink", Path: p, Err: fs.ErrExist}
	}
	ino := f.inodes.allocIno()
	gen := f.inodes.genForNewPath(p)
	plan, err = f.commitLocked(map[string]*localEntry{
		p: {Kind: entrySymlink, Mode: ModeSymlink, Target: target, Ino: ino, Gen: gen},
	})
	if err != nil {
		return err
	}
	f.changes.record("symlink", p, "")
	return nil
}

// Chmod sets whether the file p is executable. Directories and symlinks have
// no mode in the native model, so it does nothing for them.
func (f *FS) Chmod(p string, mode uint32) error {
	p, err := cleanWritablePath(p)
	if err != nil {
		return err
	}
	f.preloadLazyBaseDir(context.Background(), p, false)

	var plan *compactPlan
	defer func() {
		f.afterMutation(plan, nil, false)
	}()

	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.resolveMetaLocked("chmod", p)
	if err != nil {
		return err
	}
	if n.kind != KindFile {
		return nil
	}
	mode = normalizeFileMode(mode)
	if mode == n.mode {
		return nil
	}
	var entry *localEntry
	if n.local != "" {
		entry = &localEntry{Kind: entryFile, Mode: mode, Local: n.local, Ino: n.ino, Gen: n.gen}
	} else {
		// A base file only changes its mode: a reference, no copy.
		entry = &localEntry{Kind: entryRef, Mode: mode, Hash: n.hash, Size: n.size, Ino: n.ino, Gen: n.gen}
	}
	plan, err = f.commitLocked(map[string]*localEntry{p: entry})
	if err != nil {
		return err
	}
	f.changes.record("chmod", p, "")
	return nil
}

type removeKind uint8

const (
	removeAny removeKind = iota
	removeNonDir
	removeDir
)

// Remove deletes the file, symlink or empty directory p.
func (f *FS) Remove(p string) error {
	return f.remove("remove", p, removeAny)
}

// Unlink deletes the file or symlink p in a single lock acquisition, returning
// ErrIsDir when p is a directory.
func (f *FS) Unlink(p string) error {
	return f.remove("unlink", p, removeNonDir)
}

// Rmdir deletes the empty directory p in a single lock acquisition, returning
// ErrNotDir when p is not a directory.
func (f *FS) Rmdir(p string) error {
	return f.remove("rmdir", p, removeDir)
}

func (f *FS) remove(op, p string, filter removeKind) error {
	p, err := cleanWritablePath(p)
	if err != nil {
		return err
	}
	f.preloadLazyBaseDir(context.Background(), p, false)
	f.preloadLazyBaseDir(context.Background(), p, true)

	var (
		plan         *compactPlan
		garbage      []string
		checkApplied bool
	)
	defer func() {
		f.afterMutation(plan, garbage, checkApplied)
	}()

	f.mu.Lock()
	defer f.mu.Unlock()
	if p == "/" {
		return &fs.PathError{Op: op, Path: p, Err: fs.ErrInvalid}
	}
	if err := f.resolveParentLocked(op, p); err != nil {
		return err
	}
	n, ok := f.lookupMetaLocked(p)
	if !ok {
		return &fs.PathError{Op: op, Path: p, Err: fs.ErrNotExist}
	}
	switch filter {
	case removeNonDir:
		if n.kind == KindDir {
			return &fs.PathError{Op: op, Path: p, Err: ErrIsDir}
		}
	case removeDir:
		if n.kind != KindDir {
			return &fs.PathError{Op: op, Path: p, Err: ErrNotDir}
		}
	}
	if n.kind == KindDir && f.hasChildrenLocked(p, n) {
		return &fs.PathError{Op: op, Path: p, Err: ErrNotEmpty}
	}
	nextGen := max(f.inodes.genForNewPath(p), n.gen) + 1
	set, g := f.removalLocked(p, nextGen)
	plan, err = f.commitLocked(set)
	if err != nil {
		return err
	}
	for _, name := range g {
		delete(f.hashes, name)
	}
	f.inodes.ensurePathGen(p, nextGen)
	if n.kind == KindDir {
		f.inodes.dropBaseSubtree(p)
		f.changes.record("rmdir", p, "")
	} else {
		f.inodes.dropBasePath(p)
		f.changes.record("unlink", p, "")
	}
	garbage = g
	checkApplied = true
	return nil
}

// removalLocked returns the changes that delete p and everything under it, and
// the local content files that become garbage.
func (f *FS) removalLocked(p string, whiteoutGen uint64) (map[string]*localEntry, []string) {
	set := map[string]*localEntry{}
	var garbage []string
	for _, q := range f.localEntriesUnderLocked(p) {
		if entry := f.entries[q]; entry.Kind == entryFile {
			garbage = append(garbage, entry.Local)
		}
		set[q] = nil
	}
	if basePath, ok := f.mappedBasePathLocked(p); ok {
		if _, inBase := f.base.Lookup(basePath); inBase {
			set[p] = &localEntry{Kind: entryWhiteout, Gen: whiteoutGen}
		}
	}
	return set, garbage
}

// whiteoutNeededInMovedSubtreeLocked reports whether a whiteout at q strictly
// under oldPath must be preserved when moving oldPath (which carries
// srcBaseOrigin) to newPath.
func (f *FS) whiteoutNeededInMovedSubtreeLocked(q, oldPath, srcBaseOrigin string) bool {
	for cur := parentPath(q); ; cur = parentPath(cur) {
		if cur == oldPath {
			return srcBaseOrigin != ""
		}
		if anc := f.entries[cur]; anc != nil && anc.Kind == entryDir {
			if anc.BaseOrigin != "" {
				return true
			}
			if anc.Opaque {
				return false
			}
		}
	}
}

// Rename moves oldPath to newPath, replacing a file, or an empty directory,
// there. Moving base content records references or O(1) BaseOrigin directory
// redirects: nothing is fetched, and inode identity is preserved.
func (f *FS) Rename(oldPath, newPath string) error {
	oldPath, err := cleanWritablePath(oldPath)
	if err != nil {
		return err
	}
	newPath, err = cleanWritablePath(newPath)
	if err != nil {
		return err
	}
	f.preloadLazyBaseDir(context.Background(), oldPath, false)
	f.preloadLazyBaseDir(context.Background(), newPath, false)
	f.preloadLazyBaseDir(context.Background(), newPath, true)

	var (
		plan         *compactPlan
		garbage      []string
		checkApplied bool
	)
	defer func() {
		f.afterMutation(plan, garbage, checkApplied)
	}()

	f.mu.Lock()
	defer f.mu.Unlock()
	if oldPath == "/" || newPath == "/" {
		return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: fs.ErrInvalid}
	}
	// rename(2) resolves both parents before it looks for the source.
	if err := f.resolveParentLocked("rename", oldPath); err != nil {
		return err
	}
	if err := f.resolveParentLocked("rename", newPath); err != nil {
		return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: errorOf(err)}
	}
	src, ok := f.lookupMetaLocked(oldPath)
	if !ok {
		return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: fs.ErrNotExist}
	}
	if oldPath == newPath {
		return nil
	}
	// As rename(2): a directory cannot move under itself, and nothing can
	// replace one of its own ancestors.
	if isUnder(newPath, oldPath) {
		return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: fs.ErrInvalid}
	}
	if isUnder(oldPath, newPath) {
		return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: ErrNotEmpty}
	}
	dst, dstExists := f.lookupMetaLocked(newPath)
	if dstExists {
		switch {
		case dst.kind == KindDir && src.kind != KindDir:
			return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: ErrIsDir}
		case dst.kind != KindDir && src.kind == KindDir:
			return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: ErrNotDir}
		case dst.kind == KindDir && f.hasChildrenLocked(newPath, dst):
			return &os.LinkError{Op: "rename", Old: oldPath, New: newPath, Err: ErrNotEmpty}
		}
	}

	existingDstGen := f.inodes.genForNewPath(newPath)
	dstGen := max(src.gen, existingDstGen)
	if dstExists {
		dstGen = max(dstGen, dst.gen) + 1
	}
	if dstGen == 0 {
		dstGen = 1
	}
	oldNextGen := max(f.inodes.genForNewPath(oldPath), src.gen) + 1

	moved := map[string]*localEntry{}
	kept := map[string]bool{}
	switch src.kind {
	case KindFile:
		if src.local != "" {
			moved[newPath] = &localEntry{Kind: entryFile, Mode: src.mode, Local: src.local, Ino: src.ino, Gen: dstGen}
			kept[src.local] = true
		} else {
			moved[newPath] = &localEntry{Kind: entryRef, Mode: src.mode, Hash: src.hash, Size: src.size, Ino: src.ino, Gen: dstGen}
		}
	case KindSymlink:
		moved[newPath] = &localEntry{Kind: entrySymlink, Mode: ModeSymlink, Target: src.target, Ino: src.ino, Gen: dstGen}
	case KindDir:
		// Directory rename is O(1 + |local entries under oldPath|): untouched
		// base subtrees redirect via BaseOrigin, preserving all descendant
		// inode numbers without expanding the base manifest.
		srcBaseOrigin, _ := f.baseDirPathLocked(oldPath, src)
		moved[newPath] = &localEntry{
			Kind:       entryDir,
			Opaque:     true,
			BaseOrigin: srcBaseOrigin,
			Ino:        src.ino,
			Gen:        dstGen,
		}
		for _, q := range f.localEntriesUnderLocked(oldPath) {
			if q == oldPath {
				continue
			}
			entry := f.entries[q]
			if entry.Kind == entryWhiteout && !f.whiteoutNeededInMovedSubtreeLocked(q, oldPath, srcBaseOrigin) {
				continue
			}
			cp := *entry
			if cp.Kind == entryFile {
				kept[cp.Local] = true
			}
			dstQ := newPath + q[len(oldPath):]
			moved[dstQ] = &cp
		}
	}

	// Clear the destination, then the source, then place the moved entries.
	set := map[string]*localEntry{}
	var g []string
	for _, q := range f.localEntriesUnderLocked(newPath) {
		if entry := f.entries[q]; entry.Kind == entryFile && !kept[entry.Local] {
			g = append(g, entry.Local)
		}
		set[q] = nil
	}
	sourceSet, sourceGarbage := f.removalLocked(oldPath, oldNextGen)
	for q, entry := range sourceSet {
		set[q] = entry
	}
	for _, name := range sourceGarbage {
		if !kept[name] {
			g = append(g, name)
		}
	}
	for target, entry := range moved {
		set[target] = entry
	}
	plan, err = f.commitLocked(set)
	if err != nil {
		return err
	}
	for _, name := range g {
		delete(f.hashes, name)
	}
	if src.kind == KindDir {
		f.inodes.transferBaseSubtree(oldPath, newPath)
	} else {
		f.inodes.dropBasePath(oldPath)
		f.inodes.dropBasePath(newPath)
	}
	f.inodes.ensurePathGen(oldPath, oldNextGen)
	f.inodes.ensurePathGen(newPath, dstGen)
	f.changes.record("rename", newPath, oldPath)
	garbage = g
	checkApplied = true
	return nil
}

// errorOf unwraps a *fs.PathError to its error.
func errorOf(err error) error {
	if pathErr, ok := err.(*fs.PathError); ok {
		return pathErr.Err
	}
	return err
}
