package lazyfs

import (
	"context"
	"errors"
)

// ErrChanged is returned when the workspace's edits are not the ones the
// caller based an operation on: something wrote to it meanwhile.
var ErrChanged = errors.New("the workspace changed meanwhile")

// Switch makes the workspace show newBase changed by diff, as switching to a
// changeset does: a path diff maps to an entry shows that file or symlink, as
// a reference, so nothing is fetched; a path it maps to nil is deleted; every
// other path shows newBase. Local entries at the paths in keep (untracked
// files, such as build output, that a switch leaves alone) stay as they are,
// unless diff or newBase has the path; every other local change is dropped.
//
// expect is the workspace's edits as the caller saw them: if they are not the
// edits any more, Switch changes nothing and returns ErrChanged, so a write
// made meanwhile is never dropped. It returns the paths whose view may have
// changed.
func (f *FS) Switch(newBase *Manifest, diff map[string]*BaseEntry, keep []string, expect []Edit) ([]string, error) {
	if err := f.preloadEditSubtrees(context.Background()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	current, err := f.editsLocked(context.Background())
	if err != nil {
		return nil, err
	}
	if !sameEdits(current, expect) {
		return nil, ErrChanged
	}
	next := make(map[string]*localEntry, len(diff)+len(keep))
	cleanDiff := make(map[string]*BaseEntry, len(diff))
	for p, entry := range diff {
		p, err := cleanWritablePath(p)
		if err != nil {
			return nil, err
		}
		if p == "/" {
			continue
		}
		cleanDiff[p] = entry
		base, inBase := newBase.Lookup(p)
		switch {
		case entry == nil:
			if inBase && base.Kind != KindDir {
				next[p] = &localEntry{Kind: entryWhiteout}
			}
		case entry.Kind == KindSymlink:
			if inBase && base.Kind == KindSymlink && base.Target == entry.Target {
				continue
			}
			ino := f.inodes.allocIno()
			if prev, ok := f.lookupMetaLocked(p); ok && prev.kind == KindSymlink && prev.ino > 0 {
				ino = prev.ino
			}
			next[p] = &localEntry{Kind: entrySymlink, Mode: ModeSymlink, Target: entry.Target, Ino: ino, Gen: f.inodes.genForNewPath(p)}
		case entry.Kind == KindFile:
			mode := normalizeFileMode(entry.Mode)
			if inBase && base.Kind == KindFile && base.ContentHash == entry.ContentHash && base.Mode == mode {
				continue
			}
			ino := f.inodes.allocIno()
			if prev, ok := f.lookupMetaLocked(p); ok && prev.kind == KindFile && prev.ino > 0 {
				ino = prev.ino
			}
			next[p] = &localEntry{Kind: entryRef, Mode: mode, Hash: entry.ContentHash, Size: entry.Size, Ino: ino, Gen: f.inodes.genForNewPath(p)}
		}
	}
	used := map[string]bool{}
	for _, p := range keep {
		p, err := cleanWritablePath(p)
		if err != nil {
			return nil, err
		}
		entry := f.entries[p]
		if entry == nil || entry.Kind == entryDir || entry.Kind == entryWhiteout {
			continue
		}
		if _, listed := cleanDiff[p]; listed {
			continue
		}
		if _, inBase := newBase.Lookup(p); inBase {
			continue
		}
		kept := *entry
		next[p] = &kept
		if kept.Kind == entryFile {
			used[kept.Local] = true
		}
	}
	addParentDirs(next, newBase, f.entries, f.inodes)
	changed, _, err := f.replaceLayerLocked(newBase, next, used, "switch")
	return changed, err
}

// sameEdits reports whether two sorted edit lists make the same changes.
func sameEdits(a, b []Edit) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Op != b[i].Op || a[i].Path != b[i].Path || a[i].ContentHash != b[i].ContentHash || a[i].Mode != b[i].Mode {
			return false
		}
	}
	return true
}
