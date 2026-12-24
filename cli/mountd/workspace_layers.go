//go:build linux || darwin

package mountd

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gitslice.io/gitslice/client/lazyfs"
)

func (w *AttachedWorkspace) prefetch(manifest *lazyfs.Manifest) {
	if len(w.rec.Prefetch) == 0 || w.fetcher == nil || w.fetcher.fetchFn == nil {
		return
	}
	go func() {
		expandManifestDirsForPrefetch(w.ctx, manifest, w.rec.Prefetch)
		entries := PrefetchEntries(manifest, w.rec.Prefetch, w.cache)
		if len(entries) == 0 {
			return
		}
		started := time.Now()
		files, bytes, err := w.fetcher.Prefetch(w.ctx, manifest.CommitID(), entries)
		if err != nil {
			w.logf("prefetch %s: %d of %d files fetched: %v", w.rec.ID, files, len(entries), err)
			return
		}
		w.logf("prefetch %s: %d files (%d B) in %s", w.rec.ID, files, bytes, time.Since(started).Round(time.Millisecond))
	}()
}

// expandManifestDirsForPrefetch loads lazy directory subtrees that could contain
// files matching patterns so PrefetchEntries can discover files below the root.
func expandManifestDirsForPrefetch(ctx context.Context, manifest *lazyfs.Manifest, patterns []string) {
	if manifest == nil || len(patterns) == 0 || !IsLazyManifest(manifest) {
		return
	}
	const maxExpandedDirs = 1024
	queue := []string{"/"}
	visited := map[string]bool{"/": true}
	for len(queue) > 0 && len(visited) < maxExpandedDirs {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		dir := queue[0]
		queue = queue[1:]
		if err := manifest.LoadDir(ctx, dir); err != nil {
			continue
		}
		for _, name := range manifest.Children(dir) {
			child := "/" + name
			if dir != "/" {
				child = dir + "/" + name
			}
			entry, ok := manifest.Lookup(child)
			if !ok || entry.Kind != lazyfs.KindDir || visited[child] {
				continue
			}
			if dirCouldMatchPrefetchPatterns(strings.TrimPrefix(child, "/"), patterns) {
				visited[child] = true
				queue = append(queue, child)
			}
		}
	}
}

func dirCouldMatchPrefetchPatterns(relDir string, patterns []string) bool {
	if relDir == "" {
		return true
	}
	dSegs := strings.Split(relDir, "/")
	for _, raw := range patterns {
		p := strings.TrimPrefix(strings.TrimSpace(raw), "/")
		if p == "" {
			continue
		}
		if ok, _ := doublestar.Match(p, relDir); ok {
			return true
		}
		if ok, _ := doublestar.Match(p, relDir+"/"); ok {
			return true
		}
		pSegs := strings.Split(p, "/")
		matched := true
		for i := 0; i < len(dSegs) && i < len(pSegs); i++ {
			if pSegs[i] == "**" {
				return true
			}
			if ok, _ := doublestar.Match(pSegs[i], dSegs[i]); !ok {
				matched = false
				break
			}
		}
		if matched && len(pSegs) >= len(dSegs) {
			return true
		}
	}
	return false
}

func manifestSummaryForRecord(rec Record, manifest *lazyfs.Manifest) (files int, digest string) {
	if !rec.IsFlat() {
		return ManifestSummary(manifest)
	}
	if manifest == nil {
		return 0, ""
	}
	var sum1, sum2, xor1 uint64
	manifest.Files(func(entry lazyfs.BaseEntry) {
		files++
		s1, s2 := MultisetFileHash(rec.VFSToGlobalPath(entry.Path), entry.ContentHash, entry.Mode)
		sum1 += s1
		sum2 += s2
		xor1 ^= s1
	})
	return files, fmt.Sprintf("%d:%016x:%016x:%016x", files, sum1, sum2, xor1)
}

func (w *AttachedWorkspace) loadCommitManifest(commitID string) (*lazyfs.Manifest, error) {
	recCopy := w.rec
	recCopy.BaseCommit = commitID
	return w.env.loadWorkspaceManifest(w.ctx, recCopy, w.conn, w.rec.Ref())
}

func (w *AttachedWorkspace) mapControlPathsToVFS(paths []string) []string {
	if !w.rec.IsFlat() || len(paths) == 0 {
		return paths
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if vfsPath, ok := w.rec.GlobalToVFSPath(p); ok {
			out = append(out, vfsPath)
		}
	}
	return out
}

func (w *AttachedWorkspace) moveLayers(req ControlRequest, reply *ControlReply) error {
	var (
		loadedBase   *lazyfs.Manifest
		loadedFiles  int
		loadedDigest string
	)
	if req.Commit != "" && req.Commit != w.layer.Base().CommitID() {
		m, err := w.loadCommitManifest(req.Commit)
		if err != nil {
			return fmt.Errorf("no listing of %s for this workspace: %w", req.Commit, err)
		}
		loadedBase = m
		loadedFiles, loadedDigest = manifestSummaryForRecord(w.rec, m)
	}

	w.moveMu.Lock()
	newBase := w.layer.Base()
	var newFiles int
	var newDigest string
	if req.Commit != "" && req.Commit != newBase.CommitID() {
		if loadedBase != nil && loadedBase.CommitID() == req.Commit {
			newBase = loadedBase
			newFiles, newDigest = loadedFiles, loadedDigest
		} else {
			w.moveMu.Unlock()
			m, err := w.loadCommitManifest(req.Commit)
			if err != nil {
				return fmt.Errorf("no listing of %s for this workspace: %w", req.Commit, err)
			}
			loadedBase = m
			loadedFiles, loadedDigest = manifestSummaryForRecord(w.rec, m)
			w.moveMu.Lock()
			newBase = w.layer.Base()
			if req.Commit != newBase.CommitID() {
				newBase = loadedBase
				newFiles, newDigest = loadedFiles, loadedDigest
			} else {
				newFiles, newDigest = w.rec.Files, w.cachedBaseDigest
				if newDigest == "" {
					newFiles, newDigest = manifestSummaryForRecord(w.rec, newBase)
				}
			}
		}
	} else {
		newFiles, newDigest = w.rec.Files, w.cachedBaseDigest
		if newDigest == "" {
			newFiles, newDigest = manifestSummaryForRecord(w.rec, newBase)
		}
	}

	var changed []string
	if req.Op == "rebase" {
		result, err := w.layer.Rebase(context.Background(), newBase, func(ctx context.Context, c lazyfs.MergeCase) (lazyfs.MergeResult, error) {
			globalPath := w.rec.VFSToGlobalPath(c.Path)
			res, ok := req.Resolutions[globalPath]
			if !ok {
				res, ok = req.Resolutions[c.Path]
			}
			if !ok || c.Ours == nil {
				return lazyfs.MergeResult{}, fmt.Errorf("%w: %s", lazyfs.ErrChanged, globalPath)
			}
			oursCanon := *c.Ours
			oursCanon.Path = globalPath
			if res.Ours != EditFingerprint(oursCanon) && res.Ours != EditFingerprint(*c.Ours) {
				return lazyfs.MergeResult{}, fmt.Errorf("%w: %s", lazyfs.ErrChanged, globalPath)
			}
			return res.Result(), nil
		})
		if err != nil {
			w.moveMu.Unlock()
			return err
		}
		if w.rec.IsFlat() && len(result.Conflicts) > 0 {
			conflicts := make([]string, len(result.Conflicts))
			for i, p := range result.Conflicts {
				conflicts[i] = w.rec.VFSToGlobalPath(p)
			}
			reply.Conflicts = conflicts
		} else {
			reply.Conflicts = result.Conflicts
		}
		changed = result.Changed
	} else {
		diff := req.Diff
		keep := req.Keep
		expect := req.Expect
		if w.rec.IsFlat() {
			if len(req.Diff) > 0 {
				diff = make(map[string]*lazyfs.BaseEntry, len(req.Diff))
				for p, entry := range req.Diff {
					vfsPath, ok := w.rec.GlobalToVFSPath(p)
					if !ok || vfsPath == "/" {
						continue
					}
					if entry == nil {
						diff[vfsPath] = nil
						continue
					}
					copied := *entry
					copied.Path = vfsPath
					diff[vfsPath] = &copied
				}
			}
			if len(req.Keep) > 0 {
				keep = w.mapControlPathsToVFS(req.Keep)
			}
			if len(req.Expect) > 0 {
				expect = make([]lazyfs.Edit, 0, len(req.Expect))
				for _, ed := range req.Expect {
					vfsPath, ok := w.rec.GlobalToVFSPath(ed.Path)
					if !ok || vfsPath == "/" {
						continue
					}
					ed.Path = vfsPath
					expect = append(expect, ed)
				}
			}
		}
		var err error
		if changed, err = w.layer.Switch(newBase, diff, keep, expect); err != nil {
			w.moveMu.Unlock()
			return err
		}
	}
	if w.fetcher != nil {
		w.fetcher.SetBase(newBase)
	}
	w.cachedBaseDigest = newDigest
	var staleKeepNew, staleKeepPrev string
	if newBase.CommitID() != w.rec.BaseCommit {
		previous := w.rec.BaseCommit
		w.rec.BaseCommit, w.rec.Files = newBase.CommitID(), newFiles
		if err := WriteRecord(w.env.MountsRoot, w.rec); err != nil {
			w.moveMu.Unlock()
			return err
		}
		staleKeepNew, staleKeepPrev = w.rec.BaseCommit, previous
	}
	w.moveMu.Unlock()

	if staleKeepNew != "" {
		RemoveStaleManifests(w.env.MountsRoot, w.rec.ID, staleKeepNew, staleKeepPrev)
	}
	reqPaths := w.mapControlPathsToVFS(req.Paths)
	if len(reqPaths) > 0 {
		seen := make(map[string]struct{}, len(changed)+len(reqPaths))
		for _, p := range changed {
			seen[p] = struct{}{}
		}
		for _, p := range reqPaths {
			if p == "" {
				continue
			}
			if _, ok := seen[p]; !ok {
				seen[p] = struct{}{}
				changed = append(changed, p)
			}
		}
		sort.Strings(changed)
	}
	w.invalidatePaths(changed)
	if w.hasRedirects() {
		w.applyAllRedirects()
	}
	w.prefetch(newBase)
	reply.Changed = len(changed)
	reply.BaseCommit = newBase.CommitID()
	return nil
}

func (w *AttachedWorkspace) invalidatePaths(paths []string) {
	if len(paths) == 0 {
		return
	}
	if w.onInvalidatePaths != nil {
		w.onInvalidatePaths(paths)
		return
	}
	if w.mounted != nil {
		w.mounted.InvalidatePaths(paths)
	}
}
