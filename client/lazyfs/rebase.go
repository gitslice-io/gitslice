package lazyfs

import (
	"context"
	"io"
	"sort"
)

// MergeCase is a path both the user and the new base changed. A nil entry is
// a path that does not exist on that side.
type MergeCase struct {
	Path   string
	Base   *BaseEntry // the old base
	Theirs *BaseEntry // the new base
	Ours   *Edit      // the local change
}

// MergeResult is how a MergeCase resolves.
type MergeResult struct {
	// Keep keeps the local change as it is.
	Keep bool
	// Theirs takes the new base, dropping the local change.
	Theirs bool
	// Delete resolves to no file.
	Delete bool
	// Content and Mode are the file otherwise.
	Content []byte
	Mode    uint32
	// Conflict marks the path as conflicted; the result still stands (it
	// may hold conflict markers) and Rebase reports the path.
	Conflict bool
}

// RebaseResult is what Rebase did.
type RebaseResult struct {
	// Conflicts are the paths merge marked as conflicts, sorted.
	Conflicts []string
	// Changed are the paths whose view may have changed, for a file system
	// adapter to tell the kernel.
	Changed []string
}

// MergeFunc resolves a path both sides changed.
type MergeFunc func(ctx context.Context, c MergeCase) (MergeResult, error)

// rebaseSides returns a path's file in the old base (nil for none, or a
// directory) and its entry in the new base (nil for none).
func rebaseSides(p string, oldBase, newBase *Manifest) (before, after *BaseEntry) {
	if entry, ok := oldBase.Lookup(p); ok && entry.Kind != KindDir {
		before = &entry
	}
	if entry, ok := newBase.Lookup(p); ok {
		after = &entry
	}
	return before, after
}

// NeedsMerge reports whether Rebase onto newBase asks its MergeFunc about an
// edit made over oldBase: the new base changed the path, and not to what the
// edit made it. A caller that resolves merges ahead of time asks the same.
func NeedsMerge(edit Edit, oldBase, newBase *Manifest) bool {
	before, after := rebaseSides(edit.Path, oldBase, newBase)
	return !sameBaseEntry(before, after) && !editMatches(edit, after)
}

// Rebase moves the workspace onto newBase. Paths the user did not change take
// the new base with no work at all; changed paths the new base left alone keep
// the user's change; paths both changed go to merge, unless both ended up the
// same. The caller must keep newBase's manifest: Open needs it from now on.
func (f *FS) Rebase(ctx context.Context, newBase *Manifest, merge MergeFunc) (RebaseResult, error) {
	if err := f.preloadEditSubtrees(ctx); err != nil {
		return RebaseResult{}, err
	}
	if newBase.isLazy() {
		f.mu.RLock()
		var preloadNew []string
		for p, entry := range f.entries {
			if entry.Kind != entryDir || entry.Opaque {
				preloadNew = append(preloadNew, p)
			}
		}
		f.mu.RUnlock()
		for _, p := range preloadNew {
			if err := newBase.preloadSubtree(ctx, p); err != nil {
				return RebaseResult{}, err
			}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	edits, err := f.editsLocked(ctx)
	if err != nil {
		return RebaseResult{}, err
	}
	oldBase := f.base
	next := newNextIndex(len(edits))
	usedLocal := map[string]bool{}
	mergedPaths := map[string]bool{}
	conflictSet := map[string]bool{}
	var written []string
	for _, edit := range edits {
		edit := edit
		before, after := rebaseSides(edit.Path, oldBase, newBase)
		ours := f.entryForEditLocked(edit)
		switch {
		case sameBaseEntry(before, after):
			// The new base left the path alone: keep the change.
		case editMatches(edit, after):
			// Both sides made the same change.
			ours = nil
		default:
			mergedPaths[edit.Path] = true
			result, err := merge(ctx, MergeCase{Path: edit.Path, Base: before, Theirs: after, Ours: &edit})
			if err != nil {
				f.discard(written)
				return RebaseResult{}, err
			}
			if result.Conflict {
				conflictSet[edit.Path] = true
			}
			switch {
			case result.Keep:
			case result.Theirs:
				ours = nil
			case result.Delete:
				ours = &localEntry{Kind: entryWhiteout}
			default:
				name, err := f.writeLocalLocked(func(w io.Writer) error {
					_, err := w.Write(result.Content)
					return err
				})
				if err != nil {
					f.discard(written)
					return RebaseResult{}, err
				}
				written = append(written, name)
				ino := f.inodes.allocIno()
				var prevGen uint64
				if ours != nil && ours.Kind != entryWhiteout && ours.Kind != entryDir {
					if ours.Ino > 0 {
						ino = ours.Ino
					}
					prevGen = ours.Gen
				}
				gen := max(f.inodes.genForNewPath(edit.Path), prevGen) + 1
				ours = &localEntry{Kind: entryFile, Mode: normalizeFileMode(result.Mode), Local: name, Ino: ino, Gen: gen}
			}
		}
		if ours == nil {
			continue
		}
		if ours.Kind == entryWhiteout && after == nil {
			continue // deleted on both sides
		}
		if ours.Kind == entryWhiteout && after != nil && after.Kind == KindDir {
			continue // the new base has a directory there now
		}
		next.set(edit.Path, ours)
		if ours.Kind == entryFile {
			usedLocal[ours.Local] = true
		}
	}
	// Resolve local directories (both explicit local dirs and parent dirs needed
	// by local entries in next) top-down so a remote non-directory at the same
	// path triggers merge/conflict instead of being silently shadowed.
	candidateDirs := map[string]bool{}
	for p, entry := range f.entries {
		if entry.Kind == entryDir && f.isVisibleLocked(p) {
			candidateDirs[p] = true
			if entry.BaseOrigin != "" {
				subs, err := oldBase.dirsUnder(ctx, entry.BaseOrigin)
				if err != nil {
					f.discard(written)
					return RebaseResult{}, err
				}
				for _, sub := range subs {
					dst := p + sub[len(entry.BaseOrigin):]
					if f.isVisibleLocked(dst) {
						candidateDirs[dst] = true
					}
				}
			}
		}
	}
	for p, entry := range next.entries {
		if entry.Kind == entryWhiteout {
			continue
		}
		for dir := parentPath(p); dir != "/"; dir = parentPath(dir) {
			candidateDirs[dir] = true
		}
	}
	sortedDirs := make([]string, 0, len(candidateDirs))
	for dir := range candidateDirs {
		sortedDirs = append(sortedDirs, dir)
	}
	sort.Slice(sortedDirs, func(i, j int) bool {
		if len(sortedDirs[i]) != len(sortedDirs[j]) {
			return len(sortedDirs[i]) < len(sortedDirs[j])
		}
		return sortedDirs[i] < sortedDirs[j]
	})
	droppedSubtrees := map[string]bool{}
	isDropped := func(p string) bool {
		for cur := p; cur != "/"; cur = parentPath(cur) {
			if droppedSubtrees[cur] {
				return true
			}
		}
		return false
	}
	for _, dir := range sortedDirs {
		if isDropped(dir) {
			continue
		}
		baseEntry, inNewBase := newBase.Lookup(dir)
		if inNewBase && baseEntry.Kind == KindDir {
			if existing := next.entries[dir]; existing != nil && existing.Kind == entryWhiteout && next.hasNonWhiteoutUnder(dir) {
				next.set(dir, f.dirEntryForRebaseLocked(dir))
			}
			continue
		}
		if inNewBase && baseEntry.Kind != KindDir {
			if mergedPaths[dir] {
				if existing := next.entries[dir]; existing != nil && existing.Kind == entryWhiteout {
					next.set(dir, f.dirEntryForRebaseLocked(dir))
					continue
				}
				// The file/symlink at dir was already merged to Theirs or a
				// merged file; do not overwrite it with a directory.
				conflictSet[dir] = true
				next.dropUnder(dir, usedLocal)
				droppedSubtrees[dir] = true
				continue
			}
			before, _ := rebaseSides(dir, oldBase, newBase)
			if sameBaseEntry(before, &baseEntry) {
				next.set(dir, f.dirEntryForRebaseLocked(dir))
				continue
			}
			if merge == nil {
				conflictSet[dir] = true
				next.set(dir, f.dirEntryForRebaseLocked(dir))
				continue
			}
			oursDir := &Edit{Op: "mkdir", Path: dir}
			result, err := merge(ctx, MergeCase{Path: dir, Base: before, Theirs: &baseEntry, Ours: oursDir})
			if err != nil {
				f.discard(written)
				return RebaseResult{}, err
			}
			if result.Conflict {
				conflictSet[dir] = true
			}
			switch {
			case result.Keep:
				next.set(dir, f.dirEntryForRebaseLocked(dir))
			case result.Theirs:
				next.del(dir)
				next.dropUnder(dir, usedLocal)
				droppedSubtrees[dir] = true
			case result.Delete:
				next.set(dir, &localEntry{Kind: entryWhiteout})
				next.dropUnder(dir, usedLocal)
				droppedSubtrees[dir] = true
			default:
				name, err := f.writeLocalLocked(func(w io.Writer) error {
					_, err := w.Write(result.Content)
					return err
				})
				if err != nil {
					f.discard(written)
					return RebaseResult{}, err
				}
				written = append(written, name)
				gen := max(f.inodes.genForNewPath(dir), 1) + 1
				next.set(dir, &localEntry{
					Kind:  entryFile,
					Mode:  normalizeFileMode(result.Mode),
					Local: name,
					Ino:   f.inodes.allocIno(),
					Gen:   gen,
				})
				usedLocal[name] = true
				next.dropUnder(dir, usedLocal)
				droppedSubtrees[dir] = true
			}
			continue
		}
		next.set(dir, f.dirEntryForRebaseLocked(dir))
	}
	// A base directory the user deleted stays deleted as a whole, unless the
	// new base added files to it (they show, as they would in an eager
	// workspace) or the user made new files in it.
	for p := range f.entries {
		before, ok := oldBase.Lookup(p)
		if !ok || before.Kind != KindDir || f.isVisibleLocked(p) {
			continue
		}
		after, ok := newBase.Lookup(p)
		if !ok || after.Kind != KindDir {
			continue
		}
		if next.hasNonWhiteoutUnder(p) {
			continue
		}
		whole := true
		newFiles, err := newBase.filesUnder(ctx, p)
		if err != nil {
			f.discard(written)
			return RebaseResult{}, err
		}
		for _, file := range newFiles {
			if entry := next.entries[file.Path]; entry == nil || entry.Kind != entryWhiteout {
				whole = false
				break
			}
		}
		if !whole {
			continue
		}
		next.dropUnder(p, nil)
		next.set(p, &localEntry{Kind: entryWhiteout, Gen: f.inodes.genForNewPath(p)})
	}
	addParentDirs(next.entries, newBase, f.entries, f.inodes)
	changed, committed, err := f.replaceLayerLocked(newBase, next.entries, usedLocal, "rebase")
	if err != nil {
		if !committed {
			f.discard(written)
		}
		return RebaseResult{}, err
	}
	conflicts := make([]string, 0, len(conflictSet))
	for p := range conflictSet {
		conflicts = append(conflicts, p)
	}
	sort.Strings(conflicts)
	return RebaseResult{Conflicts: conflicts, Changed: changed}, nil
}

func (f *FS) dirEntryForRebaseLocked(dir string) *localEntry {
	if prev := f.entries[dir]; prev != nil && prev.Kind == entryDir && prev.Ino > 0 {
		gen := prev.Gen
		if gen == 0 {
			gen = 1
		}
		return &localEntry{Kind: entryDir, Opaque: prev.Opaque && prev.BaseOrigin == "", Ino: prev.Ino, Gen: gen}
	}
	if n, ok := f.lookupMetaLocked(dir); ok && n.kind == KindDir && n.ino > 0 {
		return &localEntry{Kind: entryDir, Ino: n.ino, Gen: n.gen}
	}
	return &localEntry{Kind: entryDir, Ino: f.inodes.allocIno(), Gen: f.inodes.genForNewPath(dir)}
}

// nextIndex tracks the next localEntry map during Rebase along with a child
// tree and descendant non-whiteout counts so subtree checks and drops run in
// O(1) / O(|subtree|) instead of scanning the entire map.
type nextIndex struct {
	entries  map[string]*localEntry
	children map[string]map[string]struct{} // dir -> direct child full paths with entries or descendants
	nonWhite map[string]int                 // dir -> count of non-whiteout entries strictly below dir
}

func newNextIndex(hint int) *nextIndex {
	return &nextIndex{
		entries:  make(map[string]*localEntry, hint),
		children: map[string]map[string]struct{}{},
		nonWhite: map[string]int{},
	}
}

func (x *nextIndex) set(p string, entry *localEntry) {
	if entry == nil {
		x.del(p)
		return
	}
	old := x.entries[p]
	x.entries[p] = entry
	delta := 0
	if old != nil && old.Kind != entryWhiteout {
		delta--
	}
	if entry.Kind != entryWhiteout {
		delta++
	}
	if delta != 0 {
		for dir := parentPath(p); ; dir = parentPath(dir) {
			x.nonWhite[dir] += delta
			if x.nonWhite[dir] == 0 {
				delete(x.nonWhite, dir)
			}
			if dir == "/" {
				break
			}
		}
	}
	if old == nil {
		for cur := p; cur != "/"; {
			dir := parentPath(cur)
			set := x.children[dir]
			if set == nil {
				set = map[string]struct{}{}
				x.children[dir] = set
			}
			if _, exists := set[cur]; exists {
				break
			}
			set[cur] = struct{}{}
			cur = dir
		}
	}
}

func (x *nextIndex) del(p string) {
	old, ok := x.entries[p]
	if !ok {
		return
	}
	delete(x.entries, p)
	if old != nil && old.Kind != entryWhiteout {
		for dir := parentPath(p); ; dir = parentPath(dir) {
			x.nonWhite[dir]--
			if x.nonWhite[dir] == 0 {
				delete(x.nonWhite, dir)
			}
			if dir == "/" {
				break
			}
		}
	}
	for cur := p; cur != "/"; {
		if _, hasEntry := x.entries[cur]; hasEntry || len(x.children[cur]) > 0 {
			break
		}
		dir := parentPath(cur)
		if set := x.children[dir]; set != nil {
			delete(set, cur)
			if len(set) == 0 {
				delete(x.children, dir)
			}
		}
		cur = dir
	}
}

func (x *nextIndex) hasNonWhiteoutUnder(dir string) bool {
	return x.nonWhite[dir] > 0
}

func (x *nextIndex) dropUnder(dir string, usedLocal map[string]bool) {
	if len(x.children[dir]) == 0 {
		return
	}
	var toDrop []string
	var walk func(d string)
	walk = func(d string) {
		for child := range x.children[d] {
			if _, ok := x.entries[child]; ok {
				toDrop = append(toDrop, child)
			}
			walk(child)
		}
	}
	walk(dir)
	for _, q := range toDrop {
		if entry := x.entries[q]; entry != nil && entry.Kind == entryFile && usedLocal != nil {
			delete(usedLocal, entry.Local)
		}
		x.del(q)
	}
}

// addParentDirs gives every entry of next but a whiteout the directories it
// needs: the base's where they are directories there, entries elsewhere
// (replacing a whiteout, or a base file the directory takes the place of).
func addParentDirs(next map[string]*localEntry, base *Manifest, prev map[string]*localEntry, inodes *InodeTable) {
	for p, entry := range next {
		if entry.Kind == entryWhiteout {
			continue
		}
		for dir := parentPath(p); dir != "/"; dir = parentPath(dir) {
			existing := next[dir]
			if existing != nil && existing.Kind == entryDir {
				continue
			}
			if baseEntry, ok := base.Lookup(dir); existing == nil && ok && baseEntry.Kind == KindDir {
				continue
			}
			if oldDir := prev[dir]; oldDir != nil && oldDir.Kind == entryDir && oldDir.Ino > 0 {
				gen := oldDir.Gen
				if gen == 0 {
					gen = 1
				}
				next[dir] = &localEntry{Kind: entryDir, Ino: oldDir.Ino, Gen: gen}
				continue
			}
			next[dir] = &localEntry{Kind: entryDir, Ino: inodes.allocIno(), Gen: inodes.genForNewPath(dir)}
		}
	}
}

// replaceLayerLocked makes next the local layer over newBase, on disk first,
// and deletes the local files of the old layer that next does not use (used
// names them). It returns the paths whose view may have changed and whether
// the snapshot rename committed on disk.
func (f *FS) replaceLayerLocked(newBase *Manifest, next map[string]*localEntry, used map[string]bool, changeOp string) ([]string, bool, error) {
	oldBase, previous := f.base, f.entries
	changed := changedPaths(oldBase, previous, newBase, next)

	// Record prior generations before mutating next or in-memory state so every
	// changed path gets a strictly higher Gen (preventing stale kernel cache
	// aliasing across Rebase/Switch).
	prevGens := make(map[string]uint64, len(changed))
	for _, p := range changed {
		var pg uint64
		if oldEntry := previous[p]; oldEntry != nil && oldEntry.Gen > 0 {
			pg = oldEntry.Gen
		} else {
			pg = f.inodes.genForBase(p)
		}
		prevGens[p] = pg
		if entry := next[p]; entry != nil {
			bumped := max(f.inodes.genForNewPath(p), pg) + 1
			if entry.Gen <= pg {
				entry.Gen = bumped
			}
		}
	}
	for p, entry := range next {
		if entry == nil || entry.Kind == entryWhiteout {
			continue
		}
		if entry.Ino == 0 {
			entry.Ino = f.inodes.allocIno()
		}
		if entry.Gen == 0 {
			entry.Gen = f.inodes.genForNewPath(p)
		}
	}

	// Abort any concurrent runtime compaction targeting the previous layer.
	f.compactEpoch++
	f.compacting = false
	f.compactionTail = nil

	committed, err := f.writeSnapshotEntries(newBase.CommitID(), next)
	if !committed {
		return nil, false, err
	}
	f.base = newBase
	f.reset(next)
	for _, p := range changed {
		f.inodes.dropBasePath(p)
		if entry := next[p]; entry != nil {
			f.inodes.ensurePathGen(p, entry.Gen)
		} else {
			f.inodes.bumpGen(p, prevGens[p])
		}
	}
	if len(changed) > 0 || oldBase.CommitID() != newBase.CommitID() {
		f.inodes.bumpRootGen()
	}
	if changeOp != "" {
		f.changes.recordBatch(changeOp, changed)
	}
	var garbage []string
	for _, entry := range previous {
		if entry.Kind == entryFile && !used[entry.Local] {
			garbage = append(garbage, entry.Local)
		}
	}
	f.deleteLocal(garbage)
	if err != nil {
		return nil, true, err
	}
	return changed, true, nil
}

// changedPaths lists the paths whose merged view may differ between two
// states of the layers: every path whose local entry differs, and every path
// the two bases list differently. Sorted.
func changedPaths(oldBase *Manifest, oldEntries map[string]*localEntry, newBase *Manifest, newEntries map[string]*localEntry) []string {
	set := map[string]struct{}{}
	for p, entry := range oldEntries {
		if other := newEntries[p]; other == nil || *other != *entry {
			set[p] = struct{}{}
		}
	}
	for p := range newEntries {
		if oldEntries[p] == nil {
			set[p] = struct{}{}
		}
	}
	if oldBase != newBase {
		oldBaseEntries := oldBase.snapshotEntries()
		newBaseEntries := newBase.snapshotEntries()
		for p, entry := range oldBaseEntries {
			if other, ok := newBaseEntries[p]; !ok ||
				entry.Kind != other.Kind ||
				entry.Mode != other.Mode ||
				entry.ContentHash != other.ContentHash ||
				entry.Target != other.Target {
				set[p] = struct{}{}
			}
		}
		for p := range newBaseEntries {
			if _, ok := oldBaseEntries[p]; !ok {
				set[p] = struct{}{}
			}
		}
	}
	delete(set, "/")
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// entryForEditLocked returns the local entry that makes an edit, reusing the
// local file and inode identity that hold it.
func (f *FS) entryForEditLocked(edit Edit) *localEntry {
	if edit.Op == "delete" {
		if prev := f.entries[edit.Path]; prev != nil && prev.Kind == entryWhiteout {
			return &localEntry{Kind: entryWhiteout, Gen: prev.Gen}
		}
		return &localEntry{Kind: entryWhiteout, Gen: f.inodes.genForNewPath(edit.Path)}
	}
	n, _ := f.lookupMetaLocked(edit.Path)
	gen := n.gen
	if gen == 0 {
		gen = 1
	}
	switch {
	case n.kind == KindSymlink:
		return &localEntry{Kind: entrySymlink, Mode: ModeSymlink, Target: n.target, Ino: n.ino, Gen: gen}
	case n.local != "":
		return &localEntry{Kind: entryFile, Mode: n.mode, Local: n.local, Ino: n.ino, Gen: gen}
	}
	return &localEntry{Kind: entryRef, Mode: n.mode, Hash: n.hash, Size: n.size, Ino: n.ino, Gen: gen}
}

func (f *FS) isVisibleLocked(p string) bool {
	_, ok := f.lookupMetaLocked(p)
	return ok
}

func (f *FS) discard(names []string) {
	for _, name := range names {
		_ = f.filesRoot.Remove(name)
	}
}

func sameBaseEntry(a, b *BaseEntry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Kind == b.Kind && a.Mode == b.Mode && a.ContentHash == b.ContentHash && a.Target == b.Target
}

func editMatches(edit Edit, entry *BaseEntry) bool {
	if edit.Op == "delete" {
		return entry == nil
	}
	return entry != nil && entry.Kind != KindDir && entry.ContentHash == edit.ContentHash && entry.Mode == edit.Mode
}
