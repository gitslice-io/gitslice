package gitcompat

import (
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// SetMaxCacheBytes configures a soft upper bound on the local Git projection
// cache directory (GITSLICE_GIT_CACHE_MAX_BYTES). When total cached repository
// bytes exceed maxBytes, least-recently-used idle repositories are removed from
// local disk (they remain mirrored in durable object storage via PackMirror).
// Zero or negative disables eviction.
func (p *Projector) SetMaxCacheBytes(maxBytes int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.maxCacheBytes = maxBytes
}

func (p *Projector) touchCache(repoPath string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastAccess == nil {
		p.lastAccess = map[string]time.Time{}
	}
	if _, exists := p.lastAccess[repoPath]; !exists && len(p.lastAccess) >= maxTrackedRepos {
		for k := range p.lastAccess {
			delete(p.lastAccess, k)
			break
		}
	}
	p.lastAccess[repoPath] = time.Now()
}

func (p *Projector) maybePruneCache(keepRepoPath string) {
	p.mu.Lock()
	maxBytes := p.maxCacheBytes
	p.mu.Unlock()
	if maxBytes <= 0 {
		return
	}
	if _, err := p.pruneCache(maxBytes, keepRepoPath); err != nil {
		slog.Warn("git cache eviction failed", "error", err)
	}
}

// PruneCache evicts least-recently-used idle projected repositories until total
// disk usage under CacheRoot is at or below the configured max cache size.
// Returns the number of repositories evicted.
func (p *Projector) PruneCache() (int, error) {
	p.mu.Lock()
	maxBytes := p.maxCacheBytes
	p.mu.Unlock()
	if maxBytes <= 0 {
		return 0, nil
	}
	return p.pruneCache(maxBytes, "")
}

type cachedRepoEntry struct {
	path       string
	size       int64
	lastAccess time.Time
}

func (p *Projector) pruneCache(maxBytes int64, keepRepoPath string) (int, error) {
	p.evictMu.Lock()
	defer p.evictMu.Unlock()

	if p.cacheRoot == "" || maxBytes <= 0 {
		return 0, nil
	}
	accounts, err := os.ReadDir(p.cacheRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	var (
		entries    []cachedRepoEntry
		totalBytes int64
	)
	for _, acct := range accounts {
		if !acct.IsDir() || strings.HasPrefix(acct.Name(), ".") {
			continue
		}
		acctDir := filepath.Join(p.cacheRoot, acct.Name())
		repos, err := os.ReadDir(acctDir)
		if err != nil {
			continue
		}
		for _, repo := range repos {
			if !repo.IsDir() || !strings.HasSuffix(repo.Name(), ".git") || strings.HasPrefix(repo.Name(), ".") {
				continue
			}
			repoPath := filepath.Join(acctDir, repo.Name())
			size := dirSizeBytes(repoPath)
			totalBytes += size

			p.mu.Lock()
			ts := p.lastAccess[repoPath]
			p.mu.Unlock()
			if ts.IsZero() {
				if info, err := repo.Info(); err == nil {
					ts = info.ModTime()
				}
			}
			entries = append(entries, cachedRepoEntry{
				path:       repoPath,
				size:       size,
				lastAccess: ts,
			})
		}
	}

	if totalBytes <= maxBytes {
		return 0, nil
	}

	// Evict least-recently-used repositories first.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].lastAccess.Equal(entries[j].lastAccess) {
			return entries[i].path < entries[j].path
		}
		return entries[i].lastAccess.Before(entries[j].lastAccess)
	})

	evicted := 0
	cleanKeep := ""
	if keepRepoPath != "" {
		cleanKeep = filepath.Clean(keepRepoPath)
	}
	for _, entry := range entries {
		if totalBytes <= maxBytes {
			break
		}
		if cleanKeep != "" && filepath.Clean(entry.path) == cleanKeep {
			continue
		}
		unlock := p.tryAcquireIdleForEvict(entry.path)
		if unlock == nil {
			continue
		}
		err := os.RemoveAll(entry.path)
		if err == nil {
			p.mu.Lock()
			delete(p.published, entry.path)
			delete(p.complete, entry.path)
			delete(p.lastAccess, entry.path)
			delete(p.coverAsked, entry.path)
			delete(p.fullFetches, entry.path)
			p.mu.Unlock()
			totalBytes -= entry.size
			evicted++
			// Best-effort removal of now-empty account parent directory.
			_ = os.Remove(filepath.Dir(entry.path))
		}
		unlock()
	}
	if evicted > 0 {
		slog.Info("pruned local git projection cache", "evicted", evicted, "remaining_bytes", totalBytes, "max_bytes", maxBytes)
	}
	return evicted, nil
}

// tryAcquireIdleForEvict claims both the projection mutex and serve RW lock
// exclusively if and only if no other goroutine currently holds or waits on
// repoPath. Returns nil if the repository is busy.
func (p *Projector) tryAcquireIdleForEvict(repoPath string) func() {
	p.mu.Lock()
	if p.locks[repoPath] != nil || p.serveLocks[repoPath] != nil {
		p.mu.Unlock()
		return nil
	}
	if p.locks == nil {
		p.locks = map[string]*refMutex{}
	}
	if p.serveLocks == nil {
		p.serveLocks = map[string]*refRWMutex{}
	}
	lockEntry := &refMutex{refs: 1}
	serveEntry := &refRWMutex{refs: 1}
	p.locks[repoPath] = lockEntry
	p.serveLocks[repoPath] = serveEntry
	lockEntry.mu.Lock()
	serveEntry.mu.Lock()
	p.mu.Unlock()

	return func() {
		serveEntry.mu.Unlock()
		lockEntry.mu.Unlock()
		p.mu.Lock()
		serveEntry.refs--
		if serveEntry.refs == 0 && p.serveLocks[repoPath] == serveEntry {
			delete(p.serveLocks, repoPath)
		}
		lockEntry.refs--
		if lockEntry.refs == 0 && p.locks[repoPath] == lockEntry {
			delete(p.locks, repoPath)
		}
		p.mu.Unlock()
	}
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}
