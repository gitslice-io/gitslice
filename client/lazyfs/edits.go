package lazyfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
)

// Edit is one change of the workspace against its base, file by file, as a
// changeset records it. Directories are not edits: they follow from files.
type Edit struct {
	Op          string // "upsert" or "delete"
	Path        string
	ContentHash string // upsert
	Mode        uint32 // upsert
	// LocalPath is the local file holding an upsert's content, or "" when the
	// content is known by hash only (a moved or re-moded base file, a
	// symlink), which the server already has unless it is a new symlink.
	LocalPath string
}

type pendingHashEdit struct {
	path            string
	local           string
	mode            uint32
	inBase          bool
	baseContentHash string
	baseMode        uint32
	memo            hashMemo
	hasMemo         bool
}

type dirtyStatResult struct {
	size      int64
	modTimeNs int64
	hash      string
	cached    bool
	stale     bool
	err       error
}

type hashJob struct {
	dirtyIdx  int
	item      pendingHashEdit
	size      int64
	modTimeNs int64
}

type hashJobResult struct {
	hash      string
	cacheable bool
	stale     bool
	err       error
}

const parallelHashThreshold = 8

// Edits returns the workspace's changes against its base, sorted by path. It
// costs the size of the local layer, not of the slice: only paths under a
// local entry are compared. Dirty entries are snapshotted under f.mu.RLock(),
// then local files are stated and uncached files are hashed outside f.mu (with
// a bounded worker pool when many files need hashing) so concurrent FUSE
// syscalls never stall behind disk I/O or SHA-256 hashing.
func (f *FS) preloadEditSubtrees(ctx context.Context) error {
	f.mu.RLock()
	base := f.base
	if !base.isLazy() {
		f.mu.RUnlock()
		return nil
	}
	dirs := map[string]struct{}{}
	for p, entry := range f.entries {
		if entry.Kind == entryDir && entry.BaseOrigin != "" {
			dirs[entry.BaseOrigin] = struct{}{}
		}
		if entry.Kind != entryDir || entry.Opaque {
			dirs[p] = struct{}{}
		}
	}
	f.mu.RUnlock()
	for dir := range dirs {
		if err := base.preloadSubtree(ctx, dir); err != nil {
			return err
		}
	}
	return nil
}

func (f *FS) Edits() ([]Edit, error) {
	if err := f.preloadEditSubtrees(context.Background()); err != nil {
		return nil, err
	}
	for {
		edits, dirty, err := f.snapshotEdits()
		if err != nil || len(dirty) == 0 {
			return edits, err
		}

		statResults := f.statDirtyFiles(dirty)
		stale := false
		var needHash []hashJob
		for i, item := range dirty {
			sr := statResults[i]
			if sr.err != nil {
				return nil, sr.err
			}
			if sr.stale {
				stale = true
				break
			}
			if !sr.cached {
				needHash = append(needHash, hashJob{
					dirtyIdx:  i,
					item:      item,
					size:      sr.size,
					modTimeNs: sr.modTimeNs,
				})
			}
		}
		if stale {
			continue
		}

		if len(needHash) > 0 {
			stale, err = f.hashDirtyJobs(needHash, statResults)
			if err != nil {
				return nil, err
			}
			if stale {
				continue
			}
		}

		for i, item := range dirty {
			hash := statResults[i].hash
			if item.inBase && item.baseContentHash == hash && item.baseMode == item.mode {
				continue
			}
			edits = append(edits, Edit{
				Op:          "upsert",
				Path:        item.path,
				Mode:        item.mode,
				ContentHash: hash,
				LocalPath:   f.localPath(item.local),
			})
		}
		sort.Slice(edits, func(i, j int) bool { return edits[i].Path < edits[j].Path })
		return edits, nil
	}
}

func (f *FS) statDirtyFiles(dirty []pendingHashEdit) []dirtyStatResult {
	results := make([]dirtyStatResult, len(dirty))
	statOne := func(i int) {
		item := dirty[i]
		size, modTime, err := f.statLocal(item.local)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && !f.localStillBound(item.path, item.local) {
				results[i].stale = true
				return
			}
			results[i].err = err
			return
		}
		modTimeNs := modTime.UnixNano()
		results[i].size = size
		results[i].modTimeNs = modTimeNs
		if item.hasMemo && item.memo.size == size && item.memo.modTime == modTimeNs {
			results[i].hash = item.memo.hash
			results[i].cached = true
		}
	}
	if len(dirty) <= parallelHashThreshold {
		for i := range dirty {
			statOne(i)
		}
		return results
	}
	workers := min(runtime.GOMAXPROCS(0), len(dirty))
	if workers < 1 {
		workers = 1
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= len(dirty) {
					return
				}
				statOne(i)
			}
		}()
	}
	wg.Wait()
	return results
}

func (f *FS) hashDirtyJobs(jobs []hashJob, statResults []dirtyStatResult) (bool, error) {
	f.hashMu.Lock()
	defer f.hashMu.Unlock()

	// Re-check bindings and memo cache under RLock in case a concurrent Edits()
	// already hashed these files while we waited for f.hashMu.
	toHash := make([]hashJob, 0, len(jobs))
	f.mu.RLock()
	for _, job := range jobs {
		entry := f.entries[job.item.path]
		if entry == nil || entry.Kind != entryFile || entry.Local != job.item.local {
			f.mu.RUnlock()
			return true, nil
		}
		if memo, ok := f.hashes[job.item.local]; ok && memo.size == job.size && memo.modTime == job.modTimeNs {
			statResults[job.dirtyIdx].hash = memo.hash
			statResults[job.dirtyIdx].cached = true
			continue
		}
		toHash = append(toHash, job)
	}
	f.mu.RUnlock()

	if len(toHash) == 0 {
		return false, nil
	}

	jobResults := make([]hashJobResult, len(toHash))
	hashOne := func(i int) {
		job := toHash[i]
		hash, err := f.content.HashFile(f.localPath(job.item.local))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && !f.localStillBound(job.item.path, job.item.local) {
				jobResults[i].stale = true
				return
			}
			jobResults[i].err = err
			return
		}
		jobResults[i].hash = hash
		if newSize, newModTime, statErr := f.statLocal(job.item.local); statErr == nil && newSize == job.size && newModTime.UnixNano() == job.modTimeNs {
			jobResults[i].cacheable = true
		}
	}

	if len(toHash) <= parallelHashThreshold {
		for i := range toHash {
			hashOne(i)
		}
	} else {
		workers := min(runtime.GOMAXPROCS(0), len(toHash))
		if workers < 1 {
			workers = 1
		}
		var next atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for {
					i := int(next.Add(1) - 1)
					if i >= len(toHash) {
						return
					}
					hashOne(i)
				}
			}()
		}
		wg.Wait()
	}

	var firstErr error
	stale := false
	hasCacheable := false
	for i, res := range jobResults {
		if res.err != nil && firstErr == nil {
			firstErr = res.err
		}
		if res.stale {
			stale = true
		}
		if res.err == nil && !res.stale {
			statResults[toHash[i].dirtyIdx].hash = res.hash
			if res.cacheable {
				hasCacheable = true
			}
		}
	}
	if hasCacheable {
		f.mu.Lock()
		for i, res := range jobResults {
			if !res.cacheable {
				continue
			}
			job := toHash[i]
			if cur := f.entries[job.item.path]; cur != nil && cur.Kind == entryFile && cur.Local == job.item.local {
				f.hashes[job.item.local] = hashMemo{size: job.size, modTime: job.modTimeNs, hash: res.hash}
			}
		}
		f.mu.Unlock()
	}
	if firstErr != nil {
		return false, firstErr
	}
	return stale, nil
}

func (f *FS) snapshotEdits() ([]Edit, []pendingHashEdit, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	paths, err := f.candidateEditPathsLocked(context.Background())
	if err != nil {
		return nil, nil, err
	}
	var edits []Edit
	var pending []pendingHashEdit
	for _, p := range paths {
		baseEntry, inBase := f.base.Lookup(p)
		inBase = inBase && baseEntry.Kind != KindDir
		n, exists := f.lookupMetaLocked(p)
		exists = exists && n.kind != KindDir
		if !exists {
			if inBase {
				edits = append(edits, Edit{Op: "delete", Path: p})
			}
			continue
		}
		if n.base {
			continue // unchanged base content
		}
		edit := Edit{Op: "upsert", Path: p, Mode: n.mode, ContentHash: n.hash}
		switch {
		case n.kind == KindSymlink:
			hash, err := f.content.HashBytes([]byte(n.target))
			if err != nil {
				return nil, nil, err
			}
			edit.ContentHash = hash
		case n.local != "":
			memo, hasMemo := f.hashes[n.local]
			pending = append(pending, pendingHashEdit{
				path:            p,
				local:           n.local,
				mode:            n.mode,
				inBase:          inBase,
				baseContentHash: baseEntry.ContentHash,
				baseMode:        baseEntry.Mode,
				memo:            memo,
				hasMemo:         hasMemo,
			})
			continue
		}
		if inBase && baseEntry.ContentHash == edit.ContentHash && baseEntry.Mode == edit.Mode {
			continue // changed back, or copied up and left as it was
		}
		edits = append(edits, edit)
	}
	return edits, pending, nil
}

func (f *FS) localStillBound(p, local string) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	entry := f.entries[p]
	return entry != nil && entry.Kind == entryFile && entry.Local == local
}

func (f *FS) candidateEditPathsLocked(ctx context.Context) ([]string, error) {
	candidates := map[string]struct{}{}
	for p, entry := range f.entries {
		candidates[p] = struct{}{}
		if entry.Kind == entryDir && entry.BaseOrigin != "" {
			files, err := f.base.filesUnder(ctx, entry.BaseOrigin)
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				candidates[p+file.Path[len(entry.BaseOrigin):]] = struct{}{}
			}
		}
		if entry.Kind == entryDir && !entry.Opaque {
			continue
		}
		// Whatever hides or replaces a base directory hides the files in it.
		if baseEntry, ok := f.base.Lookup(p); ok && baseEntry.Kind == KindDir {
			files, err := f.base.filesUnder(ctx, p)
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				candidates[file.Path] = struct{}{}
			}
		}
	}
	paths := make([]string, 0, len(candidates))
	for p := range candidates {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}

func (f *FS) editsLocked(ctx context.Context) ([]Edit, error) {
	paths, err := f.candidateEditPathsLocked(ctx)
	if err != nil {
		return nil, err
	}
	var edits []Edit
	for _, p := range paths {
		baseEntry, inBase := f.base.Lookup(p)
		inBase = inBase && baseEntry.Kind != KindDir
		n, exists := f.lookupMetaLocked(p)
		exists = exists && n.kind != KindDir
		if !exists {
			if inBase {
				edits = append(edits, Edit{Op: "delete", Path: p})
			}
			continue
		}
		if n.base {
			continue // unchanged base content
		}
		edit := Edit{Op: "upsert", Path: p, Mode: n.mode, ContentHash: n.hash}
		switch {
		case n.kind == KindSymlink:
			hash, err := f.content.HashBytes([]byte(n.target))
			if err != nil {
				return nil, err
			}
			edit.ContentHash = hash
		case n.local != "":
			hash, err := f.hashLocalLocked(n.local)
			if err != nil {
				return nil, err
			}
			edit.ContentHash = hash
			edit.LocalPath = f.localPath(n.local)
		}
		if inBase && baseEntry.ContentHash == edit.ContentHash && baseEntry.Mode == edit.Mode {
			continue // changed back, or copied up and left as it was
		}
		edits = append(edits, edit)
	}
	return edits, nil
}

func (f *FS) hashLocalLocked(name string) (string, error) {
	size, modTime, err := f.statLocalLocked(name)
	if err != nil {
		return "", err
	}
	modTimeNs := modTime.UnixNano()
	memo, ok := f.hashes[name]
	if ok && memo.size == size && memo.modTime == modTimeNs {
		return memo.hash, nil
	}
	hash, err := f.content.HashFile(f.localPath(name))
	if err != nil {
		return "", err
	}
	f.hashes[name] = hashMemo{size: size, modTime: modTimeNs, hash: hash}
	return hash, nil
}

// Restore drops the local changes at and under p, so the base shows again. A
// path inside a directory that is itself deleted or replaced cannot be
// restored on its own: restore that directory.
func (f *FS) Restore(p string) error {
	p, err := cleanWritablePath(p)
	if err != nil {
		return err
	}
	// Preload any base directories hidden under p outside f.mu when base is lazy.
	f.mu.RLock()
	base := f.base
	var preloadDirs []string
	if base.isLazy() {
		for _, q := range f.localEntriesUnderLocked(p) {
			if entry := f.entries[q]; entry != nil && (entry.Kind != entryDir || entry.Opaque) {
				preloadDirs = append(preloadDirs, q)
			}
		}
	}
	f.mu.RUnlock()
	for _, dir := range preloadDirs {
		if err := base.preloadSubtree(context.Background(), dir); err != nil {
			return err
		}
	}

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
	if !f.baseVisibleLocked(p) {
		for dir := parentPath(p); dir != "/"; dir = parentPath(dir) {
			if entry := f.entries[dir]; entry != nil && !(entry.Kind == entryDir && !entry.Opaque) {
				return &fs.PathError{Op: "restore", Path: p, Err: fmt.Errorf("%w: %s is deleted or replaced; restore it instead", fs.ErrInvalid, dir)}
			}
		}
	}
	restored := f.localEntriesUnderLocked(p)
	if len(restored) == 0 {
		return nil
	}
	set := map[string]*localEntry{}
	var g []string
	type bumpItem struct {
		path    string
		prevGen uint64
	}
	var toBump []bumpItem
	for _, q := range restored {
		entry := f.entries[q]
		if entry.Kind == entryFile {
			g = append(g, entry.Local)
		}
		prevGen := entry.Gen
		if prevGen == 0 {
			prevGen = 1
		}
		toBump = append(toBump, bumpItem{path: q, prevGen: prevGen})
		// If q hid/replaced a base directory, bump its base children too so
		// restored paths never alias stale kernel entries.
		if entry.Kind != entryDir || entry.Opaque {
			if baseEntry, ok := f.base.Lookup(q); ok && baseEntry.Kind == KindDir {
				files, err := f.base.filesUnder(context.Background(), q)
				if err != nil {
					return err
				}
				for _, file := range files {
					toBump = append(toBump, bumpItem{path: file.Path, prevGen: f.inodes.genForBase(file.Path)})
				}
				subs, err := f.base.dirsUnder(context.Background(), q)
				if err != nil {
					return err
				}
				for _, sub := range subs {
					toBump = append(toBump, bumpItem{path: sub, prevGen: f.inodes.genForBase(sub)})
				}
			}
		}
		set[q] = nil
	}
	plan, err = f.commitLocked(set)
	if err != nil {
		return err
	}
	for _, name := range g {
		delete(f.hashes, name)
	}
	f.inodes.dropBaseSubtree(p)
	for _, item := range toBump {
		f.inodes.bumpGen(item.path, item.prevGen)
	}
	if p == "/" {
		f.inodes.bumpRootGen()
	}
	f.changes.recordBatch("restore", restored)
	garbage = g
	checkApplied = true
	return nil
}

// RestoreAll drops every local change.
func (f *FS) RestoreAll() error {
	return f.Restore("/")
}
