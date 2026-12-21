package mount

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/internal/worktree"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

var emptyBlobContentHash = objectid.RawContentHash(nil)

// runRestoreEager restores modified, mode-changed, symlink-changed, or deleted
// base files and removes locally added non-ignored files in an eager gs init
// workspace. It returns the number of local edits dropped.
func runRestoreEager(app clibase.App, deps Deps, ctx context.Context, root string, reqPaths []string, all bool) (int, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return 0, err
	}

	var ws workspace.Config
	sliceConfigPath := filepath.Join(absRoot, ".gs", "slice.json")
	if err := workspace.ReadJSONFile(sliceConfigPath, &ws); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, translateWorkspaceError(&workspace.DamagedError{GsDir: filepath.Join(absRoot, ".gs")})
		}
		return 0, err
	}

	base, err := workspace.ReadBaseSnapshot(absRoot)
	if err != nil {
		return 0, err
	}

	baseCommitID := strings.TrimSpace(base.CommitID)
	if baseCommitID == "" {
		var state workspace.State
		if stateErr := workspace.ReadJSONFile(filepath.Join(absRoot, ".gs", "state.json"), &state); stateErr == nil {
			baseCommitID = strings.TrimSpace(state.BaseCommitID)
		}
	}
	if baseCommitID == "" {
		baseCommitID = strings.TrimSpace(ws.BaseCommitID)
	}

	osRoot, err := os.OpenRoot(absRoot)
	if err != nil {
		return 0, err
	}
	defer osRoot.Close()

	restoreAll := all
	targetSet := map[string]struct{}{}
	var targets []string
	if !restoreAll {
		for _, p := range reqPaths {
			trimmed := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
			if trimmed == "" || trimmed == "." || trimmed == "/" {
				restoreAll = true
				continue
			}
			rel := strings.TrimPrefix(path.Clean("/"+trimmed), "/")
			if rel == "" || rel == "." {
				restoreAll = true
				continue
			}
			if _, err := cleanConfinedRelPath(rel); err != nil {
				return 0, err
			}
			if err := verifyNoExistingAncestorSymlinks(osRoot, rel); err != nil {
				return 0, err
			}
			if _, seen := targetSet[rel]; !seen {
				targetSet[rel] = struct{}{}
				targets = append(targets, rel)
			}
		}
		sort.Strings(targets)
	}

	inScope := func(rel string) bool {
		if restoreAll {
			return true
		}
		for _, target := range targets {
			if rel == target || strings.HasPrefix(rel, target+"/") {
				return true
			}
		}
		return false
	}

	baseByRel := make(map[string]workspace.BaseSnapshotFile, len(base.Files))
	baseDirs := make(map[string]struct{})
	for globalPath, bf := range base.Files {
		if bf.Path == "" {
			bf.Path = globalPath
		}
		rel := strings.TrimPrefix(filepath.ToSlash(bf.RelPath), "/")
		if rel == "" {
			relPath, relErr := workspace.RelPath(ws, bf.Path)
			if relErr != nil {
				continue
			}
			rel = strings.TrimPrefix(filepath.ToSlash(relPath), "/")
		}
		if rel == "" || rel == "." {
			continue
		}
		bf.RelPath = rel
		baseByRel[rel] = bf
		for dir := path.Dir(rel); dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
			baseDirs[dir] = struct{}{}
		}
	}

	ignore := workspace.NewIgnore(absRoot, ws, base.Files)
	statCache := workspace.ReadStatCacheWithBase(absRoot, base.Files)
	updatedStatCache := make(map[string]workspace.StatCacheEntry, len(statCache.Files))
	maps.Copy(updatedStatCache, statCache.Files)
	statCacheDirty := false

	// 1. Inspect base files in scope for modifications, deletions, mode/symlink
	// changes, or directory type flips.
	baseRels := make([]string, 0, len(baseByRel))
	for rel := range baseByRel {
		if inScope(rel) {
			baseRels = append(baseRels, rel)
		}
	}
	sort.Strings(baseRels)

	var toRestore []workspace.BaseSnapshotFile
	typeFlipDirs := map[string]struct{}{}
	modeOnlyLocalFiles := map[string]bool{}
	for _, rel := range baseRels {
		bf := baseByRel[rel]
		needsRestore, isDirFlip, modeOnly, err := inspectBaseFileForRestore(osRoot, absRoot, rel, bf, statCache)
		if err != nil {
			return 0, err
		}
		if !needsRestore {
			continue
		}
		toRestore = append(toRestore, bf)
		if isDirFlip {
			typeFlipDirs[rel] = struct{}{}
		}
		if modeOnly {
			modeOnlyLocalFiles[rel] = true
		}
	}

	// 2. Discover locally added non-ignored files (and any local file/symlink
	// blocking a base directory we are restoring) within scope.
	addedSet := map[string]struct{}{}
	blockingSet := map[string]struct{}{}
	if restoreAll {
		if err := collectAddedFilesInDir(osRoot, absRoot, "", baseByRel, baseDirs, ignore, addedSet, blockingSet); err != nil {
			return 0, err
		}
	} else {
		for _, target := range targets {
			if err := collectAddedFilesAtTarget(osRoot, absRoot, target, baseByRel, baseDirs, ignore, addedSet, blockingSet); err != nil {
				return 0, err
			}
		}
	}

	// Track unique dropped edit paths for accurate reporting (each restored base
	// file and each removed non-ignored added file counts once).
	droppedEdits := make(map[string]struct{}, len(toRestore)+len(addedSet))
	for _, bf := range toRestore {
		droppedEdits[bf.RelPath] = struct{}{}
	}
	for rel := range addedSet {
		droppedEdits[rel] = struct{}{}
	}

	// 3. Remove locally added files and any file/symlink blocking a base dir.
	removeFiles := make([]string, 0, len(addedSet)+len(blockingSet))
	removeSeen := make(map[string]struct{}, len(addedSet)+len(blockingSet))
	for rel := range addedSet {
		removeSeen[rel] = struct{}{}
		removeFiles = append(removeFiles, rel)
	}
	for rel := range blockingSet {
		if _, dup := removeSeen[rel]; dup {
			continue
		}
		removeSeen[rel] = struct{}{}
		removeFiles = append(removeFiles, rel)
	}
	sort.Strings(removeFiles)

	pruneParents := map[string]struct{}{}
	for _, rel := range removeFiles {
		if err := workspace.RemoveConfinedFile(absRoot, rel); err != nil {
			return 0, translateWorkspaceError(err)
		}
		if _, ok := updatedStatCache[rel]; ok {
			delete(updatedStatCache, rel)
			statCacheDirty = true
		}
		if parent := path.Dir(rel); parent != "." && parent != "" {
			pruneParents[parent] = struct{}{}
		}
	}

	// 4. Remove local directories replacing base files (file -> directory flip).
	if len(typeFlipDirs) > 0 {
		dirs := make([]string, 0, len(typeFlipDirs))
		for dir := range typeFlipDirs {
			dirs = append(dirs, dir)
		}
		sort.Strings(dirs)
		for _, dir := range dirs {
			if err := removeConfinedDirAll(osRoot, dir); err != nil {
				return 0, translateWorkspaceError(err)
			}
			prefix := dir + "/"
			for k := range updatedStatCache {
				if k == dir || strings.HasPrefix(k, prefix) {
					delete(updatedStatCache, k)
					statCacheDirty = true
				}
			}
		}
	}

	// 5. Prune newly empty parent directories of removed files (deepest first).
	if len(pruneParents) > 0 {
		parents := make([]string, 0, len(pruneParents))
		for dir := range pruneParents {
			parents = append(parents, dir)
		}
		sort.Slice(parents, func(i, j int) bool {
			di := strings.Count(parents[i], "/")
			dj := strings.Count(parents[j], "/")
			if di != dj {
				return di > dj
			}
			return parents[i] > parents[j]
		})
		for _, dir := range parents {
			pruneEmptyParentDirsInRoot(osRoot, dir)
		}
	}

	// 6. Restore missing/modified base files offline-first via the shared cache,
	// dialing the server only on cache misses.
	if len(toRestore) > 0 {
		cache, err := deps.objectCache()
		if err != nil {
			return 0, err
		}

		// If a regular file only changed mode and its on-disk bytes already match
		// the base hash, seed the local cache before deciding whether we need the
		// server.
		var misses []workspace.BaseSnapshotFile
		for _, bf := range toRestore {
			if lookupCachedBaseFile(cache, bf) {
				continue
			}
			if modeOnlyLocalFiles[bf.RelPath] && bf.ContentHash != "" {
				if obj, putErr := cache.PutFile(filepath.Join(absRoot, filepath.FromSlash(bf.RelPath))); putErr == nil && obj.ContentHash == bf.ContentHash {
					continue
				}
			}
			misses = append(misses, bf)
		}

		resolvedHashes := map[string]string{}
		if len(misses) > 0 {
			fetchedHashes, err := fetchMissingBaseFilesForRestore(ctx, app, deps, ws, baseCommitID, misses, cache)
			if err != nil {
				return 0, err
			}
			resolvedHashes = fetchedHashes
		}

		writer, err := workspace.NewConfinedWriter(absRoot)
		if err != nil {
			return 0, translateWorkspaceError(err)
		}
		defer writer.Close()

		for _, bf := range toRestore {
			hash := bf.ContentHash
			if hash == "" {
				hash = resolvedHashes[bf.RelPath]
			}
			srcPath, srcInfo, ok := cache.Lookup(hash)
			if !ok {
				return 0, fmt.Errorf("missing cached content %s for %s", hash, bf.RelPath)
			}
			mode := worktree.NormalizedSnapshotMode(bf.Mode)
			_, dstInfo, _, err := writer.CloneFromFileWithInfo(bf.RelPath, mode, srcPath, srcInfo)
			if err != nil {
				return 0, translateWorkspaceError(err)
			}
			if workspace.IsSymlinkMode(mode) {
				if _, ok := updatedStatCache[bf.RelPath]; ok {
					delete(updatedStatCache, bf.RelPath)
					statCacheDirty = true
				}
				continue
			}
			if dstInfo == nil {
				dstInfo, _ = osRoot.Lstat(filepath.FromSlash(bf.RelPath))
			}
			if dstInfo != nil {
				if entry, ok := workspace.StatCacheEntryFor(dstInfo, hash); ok {
					updatedStatCache[bf.RelPath] = entry
					statCacheDirty = true
				}
			}
		}
	}

	// 7. Persist stat cache updates for restored/removed entries.
	if statCacheDirty {
		workspace.WriteStatCacheWithBase(absRoot, updatedStatCache, base.Files)
	}

	// 8. Clear or prune .gs/conflicts.json for restored paths.
	if err := cleanupConflictsAfterRestore(absRoot, ws, restoreAll, inScope); err != nil {
		return 0, err
	}

	return len(droppedEdits), nil
}

func verifyNoExistingAncestorSymlinks(osRoot *os.Root, rel string) error {
	parentRel := path.Dir(rel)
	if parentRel == "." || parentRel == "" {
		return nil
	}
	var cur string
	for _, part := range strings.Split(parentRel, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." || part == ".gs" {
			return clibase.UserError("outside_workspace", fmt.Sprintf("refusing confined path component %q", part), "Name paths inside the workspace outside .gs.")
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		info, err := osRoot.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return clibase.UserError("outside_workspace", fmt.Sprintf("refusing to traverse symlink directory %q", filepath.ToSlash(cur)), "Restore the symlink itself or name paths without symlink ancestors.")
		}
		if !info.IsDir() {
			return nil
		}
	}
	return nil
}

// lstatConfinedLeaf stats rel inside osRoot without following any ancestor
// symlinks or leaf symlinks. If an ancestor is missing or is not a real
// directory, it returns (nil, os.ErrNotExist, nil).
func lstatConfinedLeaf(osRoot *os.Root, rel string) (fs.FileInfo, error) {
	parentRel := path.Dir(rel)
	if parentRel != "." && parentRel != "" {
		if err := workspace.EnsureNoAncestorSymlinksInRoot(osRoot, filepath.FromSlash(parentRel)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, os.ErrNotExist
			}
			// Ancestor is a symlink or a regular file blocking this base path.
			return nil, os.ErrNotExist
		}
	}
	return osRoot.Lstat(filepath.FromSlash(rel))
}

func inspectBaseFileForRestore(osRoot *os.Root, absRoot, rel string, bf workspace.BaseSnapshotFile, statCache workspace.StatCache) (needsRestore bool, isDirFlip bool, modeOnly bool, err error) {
	info, statErr := lstatConfinedLeaf(osRoot, rel)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return true, false, false, nil
		}
		return false, false, false, statErr
	}

	if info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
		return true, true, false, nil
	}

	baseMode := worktree.NormalizedSnapshotMode(bf.Mode)
	if info.Mode()&fs.ModeSymlink != 0 {
		linkTarget, readErr := os.Readlink(filepath.Join(absRoot, filepath.FromSlash(rel)))
		if readErr != nil {
			return false, false, false, readErr
		}
		linkHash := objectid.RawContentHash([]byte(linkTarget))
		if worktree.SameWorkspaceMode(baseMode, 0o120000) && linkHash == bf.ContentHash {
			return false, false, false, nil
		}
		return true, false, false, nil
	}

	if !info.Mode().IsRegular() {
		return true, false, false, nil
	}

	localMode := uint32(0o100644)
	if info.Mode()&0o111 != 0 {
		localMode = 0o100755
	}
	modeMatches := worktree.SameWorkspaceMode(baseMode, localMode)

	if modeMatches {
		if cachedHash, ok := statCache.Hash(rel, info.Size(), info.ModTime(), localMode); ok {
			return cachedHash != bf.ContentHash, false, false, nil
		}
	}

	localHash, hashErr := hashRegularFileInRoot(osRoot, rel)
	if hashErr != nil {
		return false, false, false, hashErr
	}
	if localHash != bf.ContentHash {
		return true, false, false, nil
	}
	if !modeMatches {
		return true, false, !workspace.IsSymlinkMode(baseMode), nil
	}
	return false, false, false, nil
}

func hashRegularFileInRoot(osRoot *os.Root, rel string) (string, error) {
	f, err := osRoot.Open(filepath.FromSlash(rel))
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func collectAddedFilesAtTarget(
	osRoot *os.Root,
	absRoot, target string,
	baseByRel map[string]workspace.BaseSnapshotFile,
	baseDirs map[string]struct{},
	ignore *workspace.Ignore,
	addedSet, blockingSet map[string]struct{},
) error {
	info, err := lstatConfinedLeaf(osRoot, target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
		if worktree.ShouldSkip(target, nil) {
			return nil
		}
		if _, isBaseFile := baseByRel[target]; !isBaseFile && ignore.Skip(target, true) {
			return nil
		}
		return collectAddedFilesInDir(osRoot, absRoot, target, baseByRel, baseDirs, ignore, addedSet, blockingSet)
	}
	if _, isBase := baseByRel[target]; isBase {
		return nil
	}
	if _, blocksBaseDir := baseDirs[target]; blocksBaseDir {
		blockingSet[target] = struct{}{}
	}
	if !worktree.ShouldSkip(target, nil) && !ignore.Skip(target, false) {
		addedSet[target] = struct{}{}
	}
	return nil
}

func collectAddedFilesInDir(
	osRoot *os.Root,
	absRoot, dirRel string,
	baseByRel map[string]workspace.BaseSnapshotFile,
	baseDirs map[string]struct{},
	ignore *workspace.Ignore,
	addedSet, blockingSet map[string]struct{},
) error {
	var entries []os.DirEntry
	var err error
	if dirRel == "" {
		entries, err = os.ReadDir(absRoot)
	} else {
		f, openErr := osRoot.Open(filepath.FromSlash(dirRel))
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				return nil
			}
			return openErr
		}
		entries, err = f.ReadDir(-1)
		_ = f.Close()
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	for _, entry := range entries {
		name := entry.Name()
		rel := name
		if dirRel != "" {
			rel = dirRel + "/" + name
		}
		isSymlink := entry.Type()&fs.ModeSymlink != 0
		isDir := entry.IsDir() && !isSymlink

		if worktree.ShouldSkip(rel, entry) {
			continue
		}
		if isDir {
			// Skip nested workspaces so gs restore never touches another workspace's files.
			if !ignore.IsTrackedDir(rel) {
				if gsInfo, lerr := osRoot.Lstat(filepath.FromSlash(rel + "/.gs")); lerr == nil && gsInfo.IsDir() {
					if _, serr := osRoot.Lstat(filepath.FromSlash(rel + "/.gs/slice.json")); serr == nil {
						continue
					}
				}
			}
			// Do not skip a directory that is replacing a base file so its non-ignored
			// contents are accounted for properly.
			if _, isBaseFile := baseByRel[rel]; !isBaseFile && ignore.Skip(rel, true) {
				continue
			}
			if err := collectAddedFilesInDir(osRoot, absRoot, rel, baseByRel, baseDirs, ignore, addedSet, blockingSet); err != nil {
				return err
			}
			continue
		}

		if _, isBase := baseByRel[rel]; isBase {
			continue
		}
		if _, blocksBaseDir := baseDirs[rel]; blocksBaseDir {
			blockingSet[rel] = struct{}{}
		}
		if ignore.Skip(rel, false) {
			continue
		}
		addedSet[rel] = struct{}{}
	}
	return nil
}

// removeConfinedDirAll recursively removes relDir strictly inside osRoot without
// ever following symlinks or touching .gs.
func removeConfinedDirAll(osRoot *os.Root, relDir string) error {
	osRel, err := workspace.CleanConfinedRelPath(relDir)
	if err != nil {
		return err
	}
	info, err := osRoot.Lstat(osRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		if err := osRoot.Remove(osRel); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}

	f, err := osRoot.Open(osRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	for _, entry := range entries {
		childRel := relDir + "/" + entry.Name()
		if workspace.HasReservedGsSegment(childRel) {
			return workspace.EnsureNotReservedGsPath(childRel)
		}
		childOSRel := filepath.Join(osRel, entry.Name())
		childInfo, lerr := osRoot.Lstat(childOSRel)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				continue
			}
			return lerr
		}
		if childInfo.IsDir() && childInfo.Mode()&fs.ModeSymlink == 0 {
			if err := removeConfinedDirAll(osRoot, childRel); err != nil {
				return err
			}
		} else {
			if err := osRoot.Remove(childOSRel); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if err := osRoot.Remove(osRel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func pruneEmptyParentDirsInRoot(osRoot *os.Root, dirRel string) {
	for cur := dirRel; cur != "" && cur != "." && cur != "/"; cur = path.Dir(cur) {
		if workspace.HasReservedGsSegment(cur) {
			return
		}
		osRel, err := workspace.CleanConfinedRelPath(cur)
		if err != nil {
			return
		}
		info, err := osRoot.Lstat(osRel)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return
		}
		if err := osRoot.Remove(osRel); err != nil {
			return
		}
	}
}

func lookupCachedBaseFile(cache *clientcache.ObjectCache, bf workspace.BaseSnapshotFile) bool {
	if cache == nil || bf.ContentHash == "" {
		return false
	}
	_, info, ok := cache.Lookup(bf.ContentHash)
	if !ok {
		return false
	}
	if bf.Size > 0 && info.Size() != bf.Size {
		return false
	}
	if bf.Size == 0 && bf.ContentHash == emptyBlobContentHash && info.Size() != 0 {
		return false
	}
	return true
}

func fetchMissingBaseFilesForRestore(
	ctx context.Context,
	app clibase.App,
	deps Deps,
	ws workspace.Config,
	baseCommitID string,
	misses []workspace.BaseSnapshotFile,
	cache *clientcache.ObjectCache,
) (map[string]string, error) {
	cfg, err := app.ReadUserConfig()
	if err != nil {
		return nil, err
	}
	serverAddr := strings.TrimSpace(cfg.ServerAddr)
	if serverAddr == "" {
		serverAddr = envServerAddrOverride(app)
	}
	conn, err := app.DialServer(ctx, serverAddr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	callCtx := deps.authContext(ctx, cfg)
	repo := corev1.NewRepositoryServiceClient(conn)
	blob := corev1.NewBlobServiceClient(conn)
	sliceRef := &corev1.SliceRef{Account: ws.Account, Slice: ws.Slice}

	targets := make([]transfer.RemoteReadTarget, 0, len(misses))
	for _, bf := range misses {
		targets = append(targets, transfer.RemoteReadTarget{
			Path:        bf.Path,
			ContentHash: bf.ContentHash,
			Size:        bf.Size,
		})
	}

	var batchErr error
	if baseCommitID != "" {
		tm := transfer.NewManager(repo, blob, sliceRef, cache)
		tm.Edge = transfer.EdgeClientFromContext(callCtx)
		if _, ferr := tm.FetchFilesToCache(callCtx, transfer.FetchRequest{
			CommitID:          baseCommitID,
			Targets:           targets,
			SkipExistingCheck: true,
		}); ferr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			batchErr = ferr
		}
	}

	resolvedHashes := make(map[string]string)
	for _, bf := range misses {
		if lookupCachedBaseFile(cache, bf) {
			continue
		}
		var data []byte
		haveData := false
		var lastErr error
		if bf.ContentHash != "" {
			if streamed, serr := transfer.ReadBlobStreamBytes(callCtx, blob, sliceRef, bf.ContentHash, 0, 0); serr == nil {
				data = streamed
				haveData = true
			} else {
				lastErr = serr
			}
		}
		if !haveData && baseCommitID != "" && bf.Path != "" {
			resp, rerr := repo.ReadFile(callCtx, &corev1.ReadFileRequest{
				CommitId: baseCommitID,
				Path:     bf.Path,
			})
			if rerr == nil {
				data = resp.GetData()
				haveData = true
				lastErr = nil
			} else {
				lastErr = rerr
			}
		}
		if !haveData {
			if lastErr != nil {
				return nil, fmt.Errorf("fetch %s: %w", bf.RelPath, lastErr)
			}
			if batchErr != nil {
				return nil, fmt.Errorf("fetch %s: %w", bf.RelPath, batchErr)
			}
			return nil, fmt.Errorf("fetch %s: content unavailable", bf.RelPath)
		}
		gotHash := objectid.RawContentHash(data)
		if bf.ContentHash != "" && gotHash != bf.ContentHash {
			return nil, fmt.Errorf("content hash mismatch for %s: got %s, want %s", bf.RelPath, gotHash, bf.ContentHash)
		}
		obj, putErr := cache.PutBytes(data)
		if putErr != nil {
			return nil, putErr
		}
		resolvedHashes[bf.RelPath] = obj.ContentHash
	}
	return resolvedHashes, nil
}

func cleanupConflictsAfterRestore(absRoot string, ws workspace.Config, restoreAll bool, inScope func(string) bool) error {
	conflictsPath := filepath.Join(absRoot, ".gs", "conflicts.json")
	if restoreAll {
		err := os.Remove(conflictsPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}

	var state workspace.ConflictState
	if err := workspace.ReadJSONFile(conflictsPath, &state); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(state.Conflicts) == 0 {
		return nil
	}
	remaining := make([]workspace.Conflict, 0, len(state.Conflicts))
	for _, c := range state.Conflicts {
		cRel := ""
		if mapped, err := workspace.RelPath(ws, c.Path); err == nil && mapped != "" {
			cRel = strings.TrimPrefix(filepath.ToSlash(mapped), "/")
		} else {
			cRel = strings.TrimPrefix(filepath.ToSlash(c.Path), "/")
		}
		if inScope(cRel) {
			continue
		}
		remaining = append(remaining, c)
	}
	if len(remaining) == len(state.Conflicts) {
		return nil
	}
	if len(remaining) == 0 {
		err := os.Remove(conflictsPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	state.Conflicts = remaining
	return workspace.WriteJSONFile(conflictsPath, state, 0o644)
}
