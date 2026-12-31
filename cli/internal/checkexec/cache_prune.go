package checkexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
)

const (
	// CheckCacheMaxEnv overrides the per-machine byte cap on check-cache
	// (e.g. "4g", "2048m", or "off"/"0" to disable).
	CheckCacheMaxEnv = "GITSLICE_CHECK_CACHE_MAX"

	// DefaultCheckCacheMaxBytes caps the runner's check-cache directory so
	// append-only caches such as Go's GOCACHE (which only trims after 5 days
	// and has no size limit) cannot grow unbounded across CI runs.
	DefaultCheckCacheMaxBytes int64 = 4 << 30

	// DefaultCheckCacheMinFileAge protects files written or touched recently
	// so concurrent check runs never see their fresh build outputs evicted.
	DefaultCheckCacheMinFileAge = 15 * time.Minute

	// DefaultOrphanTempMaxAge bounds how long legacy untagged check temp
	// directories may sit in os.TempDir() before startup/maintenance sweeps
	// them. Tagged entries (gitslice-check-p<pid>-*) are removed as soon as
	// their owning PID is no longer alive.
	DefaultOrphanTempMaxAge = 2 * time.Hour

	// DefaultOrphanAgentTempMaxAge bounds how long legacy untagged
	// gitslice-agent-*, gitslice-runner-*, and gitslice-image-build-* temp
	// directories may sit before cleanup sweeps them (longer than check temp
	// dirs because agent runs may legitimately run for several hours).
	DefaultOrphanAgentTempMaxAge = 6 * time.Hour
)

// CheckCachePruneResult summarizes a PruneCheckCache pass.
type CheckCachePruneResult struct {
	TotalBytes   int64
	RemovedFiles int
	RemovedBytes int64
}

// CheckCacheMaxBytes returns the configured byte limit for check-cache
// (DefaultCheckCacheMaxBytes when unset, 0 when disabled via "0" or "off").
func CheckCacheMaxBytes() (int64, error) {
	raw := strings.TrimSpace(os.Getenv(CheckCacheMaxEnv))
	if raw == "" {
		return DefaultCheckCacheMaxBytes, nil
	}
	if strings.EqualFold(raw, "off") || raw == "0" {
		return 0, nil
	}
	return workflowspec.ParseMemoryBytes(raw)
}

// CheckCacheUsedBytes returns the total regular-file bytes currently stored
// under root (typically the runner's check-cache directory). A non-existent
// directory reports (0, true); an empty path or non-directory reports (0, false).
func CheckCacheUsedBytes(root string) (int64, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return 0, false
	}
	info, err := os.Stat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, true
		}
		return 0, false
	}
	if !info.IsDir() {
		return 0, false
	}
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		if fi, infoErr := d.Info(); infoErr == nil && fi.Size() > 0 {
			total += fi.Size()
		}
		return nil
	})
	return total, true
}

// CheckTempDirPattern returns an os.MkdirTemp pattern stamped with the current
// process PID so orphaned temp directories from crashed runners can be
// identified and removed safely without touching live sibling runners.
func CheckTempDirPattern(prefix string) string {
	return fmt.Sprintf("%s-p%d-*", prefix, currentPIDFn())
}

// PruneCheckCache trims individual files inside root (typically check-cache/)
// oldest-mtime-first until total regular-file bytes fit under maxBytes.
// Files modified more recently than minFileAge and top-level Go cache metadata
// files (README, trim.txt) are preserved.
func PruneCheckCache(root string, maxBytes int64, minFileAge time.Duration, dryRun bool) CheckCachePruneResult {
	var res CheckCachePruneResult
	if maxBytes <= 0 || strings.TrimSpace(root) == "" {
		return res
	}
	if _, err := os.Stat(root); err != nil {
		return res
	}

	type cacheFile struct {
		path    string
		size    int64
		modTime time.Time
	}
	type cacheDir struct {
		path    string
		modTime time.Time
	}
	var files []cacheFile
	var dirs []cacheDir

	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root {
				if info, infoErr := d.Info(); infoErr == nil {
					dirs = append(dirs, cacheDir{path: p, modTime: info.ModTime()})
				}
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		res.TotalBytes += info.Size()
		if isProtectedCheckCacheMetadata(root, p) {
			return nil
		}
		files = append(files, cacheFile{
			path:    p,
			size:    info.Size(),
			modTime: info.ModTime(),
		})
		return nil
	})

	if res.TotalBytes <= maxBytes {
		return res
	}

	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.Before(files[j].modTime)
		}
		return files[i].path < files[j].path
	})

	now := time.Now()
	remaining := res.TotalBytes
	for _, f := range files {
		if remaining <= maxBytes {
			break
		}
		if minFileAge > 0 && now.Sub(f.modTime) < minFileAge {
			continue
		}
		if !dryRun {
			if err := removeFileWritable(f.path); err != nil {
				continue
			}
		}
		res.RemovedFiles++
		res.RemovedBytes += f.size
		remaining -= f.size
	}

	if !dryRun && res.RemovedFiles > 0 {
		// Remove empty leaf subdirectories deepest-first, leaving recently
		// touched directories and top-level cache-bucket roots intact.
		sort.Slice(dirs, func(i, j int) bool {
			return len(dirs[i].path) > len(dirs[j].path)
		})
		for _, dir := range dirs {
			rel, err := filepath.Rel(root, dir.path)
			if err != nil || rel == "." || !strings.Contains(rel, string(filepath.Separator)) {
				continue
			}
			if minFileAge > 0 && now.Sub(dir.modTime) < minFileAge {
				continue
			}
			if err := os.Remove(dir.path); err != nil {
				_ = os.Chmod(dir.path, 0o700)
				_ = os.Remove(dir.path)
			}
		}
	}

	return res
}

// isProtectedCheckCacheMetadata keeps Go's GOCACHE sentinel files directly
// inside each check-cache/<bucket>/ directory intact so Go does not treat the
// cache directory as corrupt.
func isProtectedCheckCacheMetadata(root, filePath string) bool {
	rel, err := filepath.Rel(root, filePath)
	if err != nil {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 1 && strings.HasSuffix(parts[0], ".lock") {
		return true
	}
	if len(parts) != 2 {
		return false
	}
	switch parts[1] {
	case "README", "trim.txt":
		return true
	default:
		return false
	}
}

func removeFileWritable(p string) error {
	if err := os.Remove(p); err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	parent := filepath.Dir(p)
	if info, err := os.Lstat(parent); err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		_ = os.Chmod(parent, 0o700)
	}
	if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
		_ = os.Chmod(p, 0o600)
	}
	err := os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveAllWritable removes root and any owned children even when subdirectories
// or files are read-only (such as Go module cache trees). It never follows
// symbolic links or modifies external targets.
func RemoveAllWritable(root string) error {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		if rmErr := os.Remove(root); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
			return nil
		} else {
			return rmErr
		}
	}
	if err := os.RemoveAll(root); err == nil {
		return nil
	}
	info, lerr := os.Lstat(root)
	if errors.Is(lerr, os.ErrNotExist) {
		return nil
	}
	if lerr == nil {
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			if rmErr := os.Remove(root); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
				return nil
			} else {
				return rmErr
			}
		case info.IsDir():
			_ = os.Chmod(root, 0o700)
			_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
				if d != nil && d.Type()&fs.ModeSymlink != 0 {
					return nil
				}
				linfo, statErr := os.Lstat(p)
				if statErr != nil || linfo.Mode()&os.ModeSymlink != 0 {
					return nil
				}
				if linfo.IsDir() {
					_ = os.Chmod(p, 0o700)
				} else if linfo.Mode().IsRegular() {
					_ = os.Chmod(p, 0o600)
				}
				return nil
			})
		case info.Mode().IsRegular():
			_ = os.Chmod(root, 0o600)
		}
	}
	err = os.RemoveAll(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

var pidTaggedTempPrefixes = []string{
	"gitslice-check-",
	"gs-check-home-",
	"gitslice-agent-",
	"gitslice-runner-",
	"gitslice-image-build-",
	"gitslice-ci-build-",
	"gitslice-ci-context-",
}

var legacyTempPrefixes = []string{
	"gitslice-check-",
	"gs-check-home-",
	"gitslice-ci-env-",
	"gitslice-ci-build-",
	"gitslice-ci-context-",
}

var longRunningLegacyTempPrefixes = []string{
	"gitslice-agent-",
	"gitslice-runner-",
	"gitslice-image-build-",
}

// CleanupOrphanedTempDirs sweeps leaked runner temp workspaces and helper
// files in tempRoot. Entries carrying a dead owner PID (e.g.
// gitslice-check-p<pid>-*, gitslice-agent-p<pid>-*, gitslice-runner-p<pid>-*,
// gitslice-image-build-p<pid>-*, gs-check-home-p<pid>-*) are removed
// immediately; legacy untagged check entries are removed once older than
// legacyMaxAge; legacy untagged agent/runner/image-build entries are removed
// once older than max(legacyMaxAge, DefaultOrphanAgentTempMaxAge). Entries
// owned by the current process or another live PID are never removed.
func CleanupOrphanedTempDirs(tempRoot string, legacyMaxAge time.Duration) int {
	if strings.TrimSpace(tempRoot) == "" {
		tempRoot = os.TempDir()
	}
	entries, err := os.ReadDir(tempRoot)
	if err != nil {
		return 0
	}
	selfPID := currentPIDFn()
	now := time.Now()
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		if pid, ok := parseTaggedTempOwnerPID(name); ok {
			if pid == selfPID || pidAliveFunc(pid) {
				continue
			}
			if RemoveAllWritable(filepath.Join(tempRoot, name)) == nil {
				removed++
			}
			continue
		}
		var maxAge time.Duration
		switch {
		case matchesLegacyTempPrefix(name):
			maxAge = legacyMaxAge
		case matchesLongRunningLegacyTempPrefix(name):
			maxAge = DefaultOrphanAgentTempMaxAge
			if legacyMaxAge > maxAge {
				maxAge = legacyMaxAge
			}
		default:
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if maxAge > 0 && now.Sub(info.ModTime()) < maxAge {
			continue
		}
		if RemoveAllWritable(filepath.Join(tempRoot, name)) == nil {
			removed++
		}
	}
	return removed
}

func parseTaggedTempOwnerPID(name string) (int, bool) {
	for _, prefix := range pidTaggedTempPrefixes {
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok || !strings.HasPrefix(rest, "p") {
			continue
		}
		rest = rest[1:]
		pidStr, _, hasDash := strings.Cut(rest, "-")
		if !hasDash || pidStr == "" {
			continue
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			continue
		}
		return pid, true
	}
	return 0, false
}

func matchesLegacyTempPrefix(name string) bool {
	for _, prefix := range legacyTempPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func matchesLongRunningLegacyTempPrefix(name string) bool {
	for _, prefix := range longRunningLegacyTempPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
