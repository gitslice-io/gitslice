package worktree

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
)

// WorkingFile describes a local file in a workspace snapshot.
type WorkingFile struct {
	workspace.BaseSnapshotFile
	AbsPath string
}

// ScanStats reports workspace walk and hashing telemetry.
type ScanStats struct {
	FileCount    int
	ByteCount    int64
	HashWorkers  int
	WalkDuration time.Duration
	HashDuration time.Duration
}

type scanCandidate struct {
	absPath    string
	globalPath string
	relPath    string
	mode       uint32
	size       int64
	modTime    time.Time
	linkTarget *string // set for symlinks; hashed instead of the file they point to
}

// recordStatCache records the scanned files' stats and hashes, leaving out
// files modified too close to the scan to be trusted later. It writes the
// cache only when something changed.
func recordStatCache(root string, known workspace.StatCache, baseFiles map[string]workspace.BaseSnapshotFile, candidates []scanCandidate, objects []clientcache.Object, scanStarted time.Time) {
	recordBefore := scanStarted.Add(-workspace.StatCacheClockSlack)
	recorded := make(map[string]workspace.StatCacheEntry, len(candidates))
	changed := false
	for i, candidate := range candidates {
		if candidate.linkTarget != nil || !candidate.modTime.Before(recordBefore) {
			continue
		}
		entry := workspace.StatCacheEntry{Size: candidate.size, ModTimeNs: candidate.modTime.UnixNano(), Mode: candidate.mode, ContentHash: objects[i].ContentHash}
		if old, ok := known.Files[candidate.relPath]; !ok || old != entry {
			changed = true
		}
		recorded[candidate.relPath] = entry
	}
	if changed || len(recorded) != len(known.Files) {
		workspace.WriteStatCacheWithBase(root, recorded, baseFiles)
	}
}

// ScanFiles hashes the workspace's files. Untracked paths matched by
// .gitignore files are skipped; tracked adds snapshots whose files count as
// tracked besides the workspace base.
func ScanFiles(h Host, ws workspace.Config, tracked ...map[string]workspace.BaseSnapshotFile) (map[string]WorkingFile, error) {
	files, _, err := ScanFilesWithStats(context.Background(), h, ws, transfer.DefaultCaptureHashConcurrency(), tracked...)
	return files, err
}

// ScanFilesWithStats hashes the workspace's files with explicit concurrency
// and returns scan telemetry.
func ScanFilesWithStats(ctx context.Context, h Host, ws workspace.Config, concurrency int, tracked ...map[string]workspace.BaseSnapshotFile) (map[string]WorkingFile, ScanStats, error) {
	var stats ScanStats
	cache, err := h.objectCache()
	if err != nil {
		return nil, stats, err
	}
	root, err := h.workspaceRoot()
	if err != nil {
		return nil, stats, err
	}
	if len(ws.IncludedPaths) == 0 {
		return nil, stats, fmt.Errorf("workspace has no included paths")
	}
	var trackedSnapshots []map[string]workspace.BaseSnapshotFile
	// statCacheBase is only set when we read .gs/base_snapshot.bin directly.
	// Caller-supplied tracked snapshots may describe a stacked parent changeset
	// rather than the workspace's on-disk base snapshot, so passing them into
	// ReadStatCacheWithBase / WriteStatCacheWithBase would resolve or encode
	// scFlagHashInBase entries against the wrong base.
	var statCacheBase map[string]workspace.BaseSnapshotFile
	if len(tracked) == 0 {
		base, err := h.readBaseSnapshot()
		if err != nil {
			return nil, stats, err
		}
		trackedSnapshots = []map[string]workspace.BaseSnapshotFile{base.Files}
		statCacheBase = base.Files
	} else {
		trackedSnapshots = tracked
	}
	ignore := workspace.NewIgnore(root, ws, trackedSnapshots...)
	walkStarted := time.Now()
	var known workspace.StatCache
	var statCacheWG sync.WaitGroup
	statCacheWG.Add(1)
	go func() {
		defer statCacheWG.Done()
		known = workspace.ReadStatCacheWithBase(root, statCacheBase)
	}()
	candidates, nested, byteCount, err := walkWorkspaceParallel(ctx, root, ws, ignore, concurrency)
	statCacheWG.Wait()
	stats.WalkDuration = time.Since(walkStarted)
	stats.FileCount = len(candidates)
	stats.ByteCount = byteCount
	if err != nil {
		return nil, stats, err
	}
	sort.Strings(nested)
	for _, dir := range nested {
		fmt.Fprintf(h.stderr(), "warning: skipping %s: it is another gs workspace (it has its own .gs); its files are not part of this one\n", dir)
	}

	// Files whose recorded stat still matches are not read again.
	objects := make([]clientcache.Object, len(candidates))
	var toHash []int
	for i, candidate := range candidates {
		if candidate.linkTarget == nil {
			if hash, ok := known.Hash(candidate.relPath, candidate.size, candidate.modTime, candidate.mode); ok {
				objects[i] = clientcache.Object{ContentHash: hash, Size: candidate.size}
				continue
			}
		}
		toHash = append(toHash, i)
	}
	paths := make([]string, len(toHash))
	links := map[string]string{}
	for j, i := range toHash {
		paths[j] = candidates[i].absPath
		if candidates[i].linkTarget != nil {
			links[candidates[i].absPath] = *candidates[i].linkTarget
		}
	}
	hashFile := cache.PutFile
	if len(links) > 0 {
		hashFile = func(path string) (clientcache.Object, error) {
			if link, ok := links[path]; ok {
				return cache.PutBytes([]byte(link))
			}
			return cache.PutFile(path)
		}
	}
	stats.HashWorkers = transfer.BoundedCaptureHashConcurrency(concurrency, len(paths))
	hashStarted := time.Now()
	hashed, err := HashWorkspaceFiles(ctx, paths, stats.HashWorkers, hashFile)
	stats.HashDuration = time.Since(hashStarted)
	if err != nil {
		return nil, stats, err
	}
	for j, i := range toHash {
		objects[i] = hashed[j]
	}
	recordStatCache(root, known, statCacheBase, candidates, objects, walkStarted)

	files := make(map[string]WorkingFile, len(candidates))
	for i, candidate := range candidates {
		cached := objects[i]
		files[candidate.globalPath] = WorkingFile{
			BaseSnapshotFile: workspace.BaseSnapshotFile{
				Path:        candidate.globalPath,
				RelPath:     candidate.relPath,
				ContentHash: cached.ContentHash,
				Mode:        candidate.mode,
				Size:        candidate.size,
			},
			AbsPath: candidate.absPath,
		}
	}
	return files, stats, nil
}

// HashWorkspaceFiles hashes paths concurrently with hashFile, preserving order.
func HashWorkspaceFiles(ctx context.Context, paths []string, concurrency int, hashFile func(string) (clientcache.Object, error)) ([]clientcache.Object, error) {
	if len(paths) == 0 {
		return []clientcache.Object{}, nil
	}
	concurrency = transfer.BoundedCaptureHashConcurrency(concurrency, len(paths))
	type result struct {
		index  int
		object clientcache.Object
		err    error
	}
	jobs := make(chan int)
	results := make(chan result, len(paths))
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				if err := ctx.Err(); err != nil {
					results <- result{index: index, err: err}
					continue
				}
				object, err := hashFile(paths[index])
				if err != nil {
					err = fmt.Errorf("hash workspace file %s: %w", paths[index], err)
				}
				results <- result{index: index, object: object, err: err}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for index := range paths {
			select {
			case <-ctx.Done():
				return
			case jobs <- index:
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()

	objects := make([]clientcache.Object, len(paths))
	var firstErr error
	for result := range results {
		if result.err != nil {
			if firstErr == nil {
				firstErr = result.err
			}
			continue
		}
		objects[result.index] = result.object
	}
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return objects, nil
}

// WalkWorkers returns the bounded worker count for parallel workspace directory walks.
func WalkWorkers(hint int) int {
	n := hint
	if n <= 0 {
		n = runtime.GOMAXPROCS(0)
	}
	maxWorkers := 16
	if runtime.GOOS == "darwin" {
		maxWorkers = 8
	}
	if n < 2 {
		return 2
	}
	if n > maxWorkers {
		return maxWorkers
	}
	return n
}

func walkWorkspaceParallel(ctx context.Context, root string, ws workspace.Config, ignore *workspace.Ignore, concurrency int) ([]scanCandidate, []string, int64, error) {
	type dirTask struct {
		absPath   string
		relPrefix string
	}
	workers := WalkWorkers(concurrency)

	var (
		qmu      sync.Mutex
		qcond    = sync.NewCond(&qmu)
		queue    = []dirTask{{absPath: root, relPrefix: ""}}
		inFlight = 1
		firstErr error
	)
	stopCancel := context.AfterFunc(ctx, func() {
		qmu.Lock()
		qcond.Broadcast()
		qmu.Unlock()
	})
	defer stopCancel()
	setErr := func(err error) {
		if err == nil {
			return
		}
		qmu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		qcond.Broadcast()
		qmu.Unlock()
	}

	var (
		resMu         sync.Mutex
		allCandidates []scanCandidate
		allNested     []string
		totalBytes    int64
	)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var (
				localCandidates []scanCandidate
				localNested     []string
				localBytes      int64
			)
			for {
				qmu.Lock()
				for len(queue) == 0 && inFlight > 0 && firstErr == nil && ctx.Err() == nil {
					qcond.Wait()
				}
				if firstErr != nil || ctx.Err() != nil || (len(queue) == 0 && inFlight == 0) {
					qmu.Unlock()
					break
				}
				task := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				qmu.Unlock()

				entries, err := os.ReadDir(task.absPath)
				if err != nil {
					setErr(err)
					qmu.Lock()
					inFlight--
					qcond.Broadcast()
					qmu.Unlock()
					break
				}

				var subdirs []dirTask
				var walkErr error
				for _, entry := range entries {
					if err := ctx.Err(); err != nil {
						walkErr = err
						break
					}
					name := entry.Name()
					rel := name
					if task.relPrefix != "" {
						rel = task.relPrefix + "/" + name
					}
					isDir := entry.IsDir()
					if ShouldSkip(rel, entry) || ignore.Skip(rel, isDir) {
						continue
					}
					p := filepath.Join(task.absPath, name)
					if isDir {
						if !ignore.IsTrackedDir(rel) {
							if gsInfo, err := os.Lstat(filepath.Join(p, ".gs")); err == nil && gsInfo.IsDir() {
								if _, err := os.Stat(filepath.Join(p, ".gs", "slice.json")); err == nil {
									localNested = append(localNested, rel)
									continue
								}
							}
						}
						subdirs = append(subdirs, dirTask{absPath: p, relPrefix: rel})
						continue
					}
					info, err := entry.Info()
					if err != nil {
						walkErr = err
						break
					}
					globalPath, err := RelativePathToGlobalPath(ws, rel)
					if err != nil {
						walkErr = err
						break
					}
					if info.Mode()&fs.ModeSymlink != 0 {
						link, err := os.Readlink(p)
						if err != nil {
							walkErr = err
							break
						}
						localCandidates = append(localCandidates, scanCandidate{
							absPath:    p,
							globalPath: globalPath,
							relPath:    rel,
							mode:       0o120000,
							size:       int64(len(link)),
							linkTarget: &link,
						})
						localBytes += int64(len(link))
						continue
					}
					mode := uint32(0o100644)
					if info.Mode()&0o111 != 0 {
						mode = 0o100755
					}
					localCandidates = append(localCandidates, scanCandidate{
						absPath:    p,
						globalPath: globalPath,
						relPath:    rel,
						mode:       mode,
						size:       info.Size(),
						modTime:    info.ModTime(),
					})
					localBytes += info.Size()
				}

				if walkErr != nil {
					setErr(walkErr)
				}
				qmu.Lock()
				if walkErr == nil && len(subdirs) > 0 {
					queue = append(queue, subdirs...)
					inFlight += len(subdirs)
				}
				inFlight--
				qcond.Broadcast()
				qmu.Unlock()
				if walkErr != nil {
					break
				}
			}
			if len(localCandidates) > 0 || len(localNested) > 0 {
				resMu.Lock()
				allCandidates = append(allCandidates, localCandidates...)
				allNested = append(allNested, localNested...)
				totalBytes += localBytes
				resMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, nil, 0, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	// Preserve filepath.WalkDir's lexicographic traversal order so callers
	// relying on deterministic precedence (such as root-relative vs.
	// slice-prefixed aliases) behave identically to a serial walk.
	sort.Slice(allCandidates, func(i, j int) bool {
		return allCandidates[i].relPath < allCandidates[j].relPath
	})
	return allCandidates, allNested, totalBytes, nil
}

// ShouldSkip reports whether a workspace-relative path is local VCS/agent
// metadata that should never be scanned as source.
func ShouldSkip(rel string, _ fs.DirEntry) bool {
	if !strings.Contains(rel, "/") && (rel == ".agent-meta.json" || strings.HasPrefix(rel, ".agent-meta-") && strings.HasSuffix(rel, ".tmp")) {
		return true
	}
	// A workspace's .gs holds its local state, and a copied or nested
	// workspace has one too, at any depth. None of it is source.
	if name := rel[strings.LastIndex(rel, "/")+1:]; name == ".gs" {
		return true
	}
	first := rel
	if idx := strings.Index(first, "/"); idx >= 0 {
		first = first[:idx]
	}
	switch first {
	case ".git", ".gs", ".gitslice":
		return true
	default:
		return false
	}
}
