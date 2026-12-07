package cache

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The cache is content addressed and every object in it can be fetched
// again, except content only this machine has: a lazy workspace's
// checkpoints and the local side of a sync conflict. Prune removes the least
// recently used objects once the cache grows past a limit, keeping what the
// caller pins and anything used recently (design/30_lazy_workspaces.md,
// "The client cache").

// touchInterval is how stale an object's modification time may get before a
// use refreshes it. The time marks the last use, for Prune; refreshing it at
// most this often keeps reads from writing to the disk each time.
const touchInterval = time.Hour

// touch marks an object as used now when its last mark is older than
// touchInterval.
func touch(path string, info os.FileInfo) {
	now := time.Now()
	if now.Sub(info.ModTime()) < touchInterval {
		return
	}
	_ = os.Chtimes(path, now, now)
}

// PruneOptions says how far Prune goes.
type PruneOptions struct {
	// MaxBytes is the size the cache may reach; Prune does nothing below it
	// and, above it, removes objects until the cache is at TargetBytes.
	MaxBytes int64
	// TargetBytes is where pruning stops; MaxBytes*4/5 when 0, so the next
	// few commands do not prune again.
	TargetBytes int64
	// MinAge keeps every object used more recently, whatever the size: a
	// command that checked an object is there and is about to read it keeps
	// it. At least twice touchInterval.
	MinAge time.Duration
	// Keep reports objects that must stay: content only this machine has.
	Keep func(contentHash string) bool
	// DryRun reports what would be removed without removing it.
	DryRun bool
}

// PruneResult is what the cache held and what Prune removed.
type PruneResult struct {
	Objects      int64 `json:"objects"`
	Bytes        int64 `json:"bytes"`
	Kept         int64 `json:"pinned"`
	Removed      int64 `json:"removed"`
	RemovedBytes int64 `json:"removed_bytes"`
}

type cachedObject struct {
	hash, path string
	size       int64
	used       time.Time
}

// Usage reports how many objects the cache holds and their size.
func (c *ObjectCache) Usage() (objects, bytes int64, err error) {
	all, err := c.objects()
	for _, object := range all {
		objects++
		bytes += object.size
	}
	return objects, bytes, err
}

// Prune removes least recently used objects while the cache is over
// opts.MaxBytes, down to opts.TargetBytes. Objects opts.Keep reports and
// objects used within opts.MinAge stay, even if that leaves the cache over
// the limit.
func (c *ObjectCache) Prune(opts PruneOptions) (PruneResult, error) {
	var result PruneResult
	all, err := c.objects()
	if err != nil {
		return result, err
	}
	for _, object := range all {
		result.Objects++
		result.Bytes += object.size
	}
	c.removeStaleTemp()
	if opts.MaxBytes <= 0 || result.Bytes <= opts.MaxBytes {
		return result, nil
	}
	target := opts.TargetBytes
	if target <= 0 || target > opts.MaxBytes {
		target = opts.MaxBytes / 5 * 4
	}
	minAge := max(opts.MinAge, 2*touchInterval)
	cutoff := time.Now().Add(-minAge)
	sort.Slice(all, func(i, j int) bool { return all[i].used.Before(all[j].used) })
	size := result.Bytes
	var dirtyDirs map[string]struct{}
	for _, object := range all {
		if size <= target {
			break
		}
		if !object.used.Before(cutoff) {
			break // sorted by last use: everything after is newer still
		}
		if opts.Keep != nil && opts.Keep(object.hash) {
			result.Kept++
			continue
		}
		if !opts.DryRun {
			// Read-only objects are removed through their writable directory on
			// POSIX; on Windows, clear the read-only attribute first.
			if err := removeCacheFile(object.path); err != nil && !os.IsNotExist(err) {
				continue
			}
			if dirtyDirs == nil {
				dirtyDirs = make(map[string]struct{})
			}
			dirtyDirs[filepath.Dir(object.path)] = struct{}{}
		}
		size -= object.size
		result.Removed++
		result.RemovedBytes += object.size
	}
	if !opts.DryRun && len(dirtyDirs) > 0 {
		parentDirs := make(map[string]struct{})
		for dir := range dirtyDirs {
			if err := os.Remove(dir); err == nil || os.IsNotExist(err) {
				parentDirs[filepath.Dir(dir)] = struct{}{}
			}
		}
		for parent := range parentDirs {
			_ = os.Remove(parent)
		}
	}
	return result, nil
}

func readDirNames(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	return names, err
}

// objects lists every object: objects/sha256/aa/bb/<digest>.
func (c *ObjectCache) objects() ([]cachedObject, error) {
	base := c.objectsSHA256Dir()
	first, err := readDirNames(base)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []cachedObject
	for _, a := range first {
		aDir := base + pathSep + a
		second, err := readDirNames(aDir)
		if err != nil {
			continue
		}
		for _, b := range second {
			bDir := aDir + pathSep + b
			files, err := readDirNames(bDir)
			if err != nil {
				continue
			}
			prefix := a + b
			for _, name := range files {
				if len(name) != 64 || !strings.HasPrefix(name, prefix) {
					continue
				}
				p := bDir + pathSep + name
				info, err := os.Lstat(p)
				if err != nil || info.IsDir() {
					continue
				}
				out = append(out, cachedObject{hash: "sha256:" + name, path: p, size: info.Size(), used: info.ModTime()})
			}
		}
	}
	return out, nil
}

// removeStaleTemp deletes temporary files a crashed write left behind.
func (c *ObjectCache) removeStaleTemp() {
	dir := c.tempDir()
	names, err := readDirNames(dir)
	if err != nil || len(names) == 0 {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, name := range names {
		p := dir + pathSep + name
		if info, err := os.Lstat(p); err == nil && info.ModTime().Before(cutoff) {
			_ = removeCacheFile(p)
		}
	}
}
