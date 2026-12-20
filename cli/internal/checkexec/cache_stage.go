package checkexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxInlineCacheSlots = 8

var (
	inlineCacheMu     sync.Mutex
	inlineCacheLeased = map[string]struct{}{}
)

// CheckTempDirRoot returns a base directory for temporary runner check
// workspaces on the same host filesystem as CacheRoot() so workspace-relative
// cache directories can be atomically moved into the single /workspace bind
// mount (preserving native link(2) hardlinks for pnpm, uv, Cargo, etc.).
// Falls back to os.TempDir() when CacheRoot() is unavailable.
func CheckTempDirRoot() string {
	cacheRoot, err := CacheRoot()
	if err != nil || strings.TrimSpace(cacheRoot) == "" {
		return os.TempDir()
	}
	runsRoot := filepath.Join(filepath.Dir(cacheRoot), "check-runs")
	if err := os.MkdirAll(runsRoot, 0o700); err != nil {
		return os.TempDir()
	}
	return runsRoot
}

type stagedWorkspaceCache struct {
	cachePath string
	realRoot  string
	relSlash  string
	target    string
	slotDir   string
	flock     *cacheFileLock
}

// stageInlineWorkspaceCaches atomically moves /workspace/... cache directories
// from CacheRoot() into the workspace root before container start so they share
// the exact same container bind mount as /workspace. Linux forbids link(2)
// across distinct bind mounts (EXDEV) even on the same underlying host
// filesystem; inlining workspace-relative caches into the single /workspace
// mount restores native zero-copy hardlinks for package managers like pnpm and
// uv while keeping full cross-run and cross-scope isolation.
//
// Any cache path outside /workspace, overlapping another cache path, pointing
// at a non-empty tracked workspace directory, traversing a symlink, or residing
// on a different host filesystem falls back cleanly to a separate -v bind mount.
func stageInlineWorkspaceCaches(root string, cachePaths []string, cacheDirs map[string]string) (inlined map[string]bool, restore func()) {
	if root == "" || len(cachePaths) == 0 || len(cacheDirs) == 0 {
		return nil, func() {}
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, func() {}
	}

	var staged []stagedWorkspaceCache
	inlined = make(map[string]bool)

	for _, cachePath := range cachePaths {
		rel, ok := strings.CutPrefix(cachePath, containerWorkspacePath+"/")
		if !ok || rel == "" {
			continue
		}
		if hasOverlappingCachePath(cachePath, cachePaths) {
			continue
		}
		baseDir, ok := cacheDirs[cachePath]
		if !ok || baseDir == "" {
			continue
		}
		entry, ok := tryStageOneWorkspaceCache(realRoot, rel, cachePath, baseDir)
		if !ok {
			continue
		}
		staged = append(staged, entry)
		inlined[cachePath] = true
	}

	if len(staged) == 0 {
		return nil, func() {}
	}

	var restoreOnce sync.Once
	restore = func() {
		restoreOnce.Do(func() {
			for i := len(staged) - 1; i >= 0; i-- {
				restoreOneWorkspaceCache(staged[i])
			}
		})
	}
	return inlined, restore
}

func hasOverlappingCachePath(target string, all []string) bool {
	targetPrefix := target + "/"
	for _, other := range all {
		if other == target {
			continue
		}
		if strings.HasPrefix(other, targetPrefix) || strings.HasPrefix(target, other+"/") {
			return true
		}
	}
	return false
}

func tryStageOneWorkspaceCache(realRoot, relSlash, cachePath, baseDir string) (stagedWorkspaceCache, bool) {
	parentRel := path.Dir(relSlash)
	if parentRel != "." && parentRel != "" {
		if err := ensureRealDirChain(realRoot, parentRel); err != nil {
			return stagedWorkspaceCache{}, false
		}
	}

	target := filepath.Join(realRoot, filepath.FromSlash(relSlash))
	hadEmptyDir := false
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return stagedWorkspaceCache{}, false
		}
		entries, readErr := os.ReadDir(target)
		if readErr != nil || len(entries) > 0 {
			return stagedWorkspaceCache{}, false
		}
		if rmErr := os.Remove(target); rmErr != nil {
			return stagedWorkspaceCache{}, false
		}
		hadEmptyDir = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return stagedWorkspaceCache{}, false
	}

	slotDir, flock, ok := acquireInlineCacheSlot(baseDir)
	if !ok {
		if hadEmptyDir {
			_ = os.Mkdir(target, 0o755)
		}
		return stagedWorkspaceCache{}, false
	}

	if err := os.MkdirAll(slotDir, 0o755); err != nil {
		releaseInlineCacheSlot(slotDir, flock)
		if hadEmptyDir {
			_ = os.Mkdir(target, 0o755)
		}
		return stagedWorkspaceCache{}, false
	}

	if err := os.Rename(slotDir, target); err != nil {
		releaseInlineCacheSlot(slotDir, flock)
		if hadEmptyDir {
			_ = os.Mkdir(target, 0o755)
		}
		return stagedWorkspaceCache{}, false
	}

	return stagedWorkspaceCache{
		cachePath: cachePath,
		realRoot:  realRoot,
		relSlash:  relSlash,
		target:    target,
		slotDir:   slotDir,
		flock:     flock,
	}, true
}

func restoreOneWorkspaceCache(s stagedWorkspaceCache) {
	defer releaseInlineCacheSlot(s.slotDir, s.flock)

	parentRel := path.Dir(s.relSlash)
	parentOK := parentRel == "." || parentRel == "" || verifyRealDirChain(s.realRoot, parentRel) == nil
	restored := false
	if parentOK {
		if info, err := os.Lstat(s.target); err == nil && info.Mode()&fs.ModeSymlink == 0 && info.IsDir() {
			// Remove any empty placeholder at slotDir before renaming back.
			if slotInfo, slotErr := os.Lstat(s.slotDir); slotErr == nil && slotInfo.IsDir() {
				if entries, readErr := os.ReadDir(s.slotDir); readErr == nil && len(entries) == 0 {
					_ = os.Remove(s.slotDir)
				}
			}
			if err := os.Rename(s.target, s.slotDir); err == nil {
				now := time.Now()
				_ = os.Chtimes(s.slotDir, now, now)
				restored = true
			}
		}
	}
	if !restored {
		_ = os.MkdirAll(s.slotDir, 0o755)
	}
}

func acquireInlineCacheSlot(baseDir string) (string, *cacheFileLock, bool) {
	for slot := 0; slot < maxInlineCacheSlots; slot++ {
		candidate := baseDir
		if slot > 0 {
			candidate = baseDir + ".s" + strconv.Itoa(slot)
		}
		inlineCacheMu.Lock()
		if _, busy := inlineCacheLeased[candidate]; busy {
			inlineCacheMu.Unlock()
			continue
		}
		inlineCacheLeased[candidate] = struct{}{}
		inlineCacheMu.Unlock()

		flock, ok := tryLockCacheSlot(candidate + ".lock")
		if !ok {
			inlineCacheMu.Lock()
			delete(inlineCacheLeased, candidate)
			inlineCacheMu.Unlock()
			continue
		}
		return candidate, flock, true
	}
	return "", nil, false
}

func releaseInlineCacheSlot(slotDir string, flock *cacheFileLock) {
	flock.Unlock()
	inlineCacheMu.Lock()
	delete(inlineCacheLeased, slotDir)
	inlineCacheMu.Unlock()
}

func ensureRealDirChain(base, relSlash string) error {
	cur := base
	for _, seg := range strings.Split(relSlash, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return fmt.Errorf("invalid relative path %q", relSlash)
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.Mkdir(cur, 0o755); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("path %s is not a real directory", cur)
		}
	}
	return nil
}

func verifyRealDirChain(base, relSlash string) error {
	cur := base
	for _, seg := range strings.Split(relSlash, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return fmt.Errorf("invalid relative path %q", relSlash)
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("path %s is not a real directory", cur)
		}
	}
	return nil
}
