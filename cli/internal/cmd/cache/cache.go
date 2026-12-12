package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/cli/mountd"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
)

// The client object cache (~/.cache/gitslice, or GITSLICE_CACHE_DIR /
// GS_CLIENT_CACHE_DIR) is shared by every workspace and mount on the machine.
// It is pruned, least recently used first, once it grows past a limit
// (GS_CACHE_MAX / GITSLICE_CACHE_MAX_BYTES, default DefaultCacheMax):
// automatically at most once per CachePruneInterval, after a command or from
// the mount supervisor, and on demand with gs cache prune. Content only this
// machine has is pinned: what lazy workspaces' checkpoints, active lazyfs
// entryRefs, and any workspace's sync conflicts name (design/30_lazy_workspaces.md,
// "The client cache"; design/45_warm_build_cache_and_gc.md, Section 5.4).

const (
	DefaultCacheMax    int64 = 10 << 30
	CachePruneInterval       = time.Hour
	// CacheMinAge: an object used this recently is never pruned during automatic
	// background pruning, so a command that saw an object in the cache can still
	// read it.
	CacheMinAge = 6 * time.Hour

	maxRetainedTreeTemplates = 4
	maxRetainedSnapshots     = 8
)

// Deps holds optional callbacks injected by the root cli package.
type Deps struct {
	// Home is an optional explicit home directory override (Runner.Home).
	// When empty, MountsRoot respects XDG_DATA_HOME when MountsRoot is nil.
	Home string
	// MountsRoot optionally overrides the lazy mounts root directory.
	MountsRoot func() string
	// CheckpointHashes optionally returns pinned content hashes from checkpoints
	// for a given lazy workspace mount ID. When nil, checkpoint JSON files under
	// <mountStateDir>/checkpoints are scanned directly.
	CheckpointHashes func(mountID string) ([]string, error)
}

// AuxCacheSummary summarizes non-object caches stored alongside the object cache.
type AuxCacheSummary struct {
	SnapshotsCount  int   `json:"snapshots"`
	SnapshotsBytes  int64 `json:"snapshots_bytes"`
	ListingsBytes   int64 `json:"listings_bytes"`
	TreesCount      int   `json:"trees"`
	CheckCacheBytes int64 `json:"check_cache_bytes"`
}

// AuxPruneResult summarizes entries removed from auxiliary caches during pruning.
type AuxPruneResult struct {
	TreesRemoved           int   `json:"trees_removed,omitempty"`
	SnapshotsRemoved       int   `json:"snapshots_removed,omitempty"`
	CheckCacheRemoved      int   `json:"check_cache_removed,omitempty"`
	CheckCacheFilesRemoved int   `json:"check_cache_files_removed,omitempty"`
	CheckCacheBytes        int64 `json:"check_cache_removed_bytes,omitempty"`
}

func lookupEnv(app clibase.App, key string) string {
	if app != nil {
		if v := strings.TrimSpace(app.Getenv(key)); v != "" {
			return v
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

// DefaultObjectCacheRoot returns the default object cache root for app.
func DefaultObjectCacheRoot(app clibase.App) string {
	var home string
	var getenv func(string) string
	if app != nil {
		home = app.HomeDir()
		getenv = app.Getenv
	}
	if home != "" {
		if userHome, err := os.UserHomeDir(); err == nil && home == userHome {
			home = ""
		}
	}
	return clientcache.DefaultRoot(home, getenv)
}

// ObjectCacheRoot returns where the object cache lives, without creating it.
func ObjectCacheRoot(app clibase.App) string {
	for _, key := range []string{"GS_CLIENT_CACHE_DIR", "GITSLICE_CLIENT_CACHE_DIR", "GITSLICE_CACHE_DIR"} {
		if root := lookupEnv(app, key); root != "" {
			return root
		}
	}
	return DefaultObjectCacheRoot(app)
}

// ObjectCache opens the client object cache at ObjectCacheRoot(app).
func ObjectCache(app clibase.App) (*clientcache.ObjectCache, error) {
	return clientcache.New(ObjectCacheRoot(app))
}

func parseLimitValue(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.EqualFold(trimmed, "off") {
		return 0, nil
	}
	return ParseByteSize(trimmed)
}

func objectCacheLimit(app clibase.App) (int64, string, error) {
	for _, key := range []string{"GS_CACHE_MAX", "GITSLICE_CACHE_MAX_BYTES"} {
		if raw := lookupEnv(app, key); raw != "" {
			v, err := parseLimitValue(raw)
			return v, key, err
		}
	}
	return DefaultCacheMax, "default", nil
}

// ObjectCacheLimit parses GS_CACHE_MAX or GITSLICE_CACHE_MAX_BYTES: a size such
// as 10G, 2GiB, 512MB, or a number of bytes; 0 or "off" turns pruning off.
func ObjectCacheLimit() (int64, error) {
	v, _, err := objectCacheLimit(nil)
	return v, err
}

// ParseByteSize parses human byte sizes such as "512MB", "2GiB", "10G", "500M",
// or raw byte counts.
func ParseByteSize(raw string) (int64, error) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return 0, fmt.Errorf("invalid size %q (use a number of bytes, or 512MB, 2GiB, 10G)", raw)
	}
	mult := int64(1)
	suffixes := []struct {
		suffix string
		mult   int64
	}{
		{"TIB", 1 << 40}, {"TB", 1 << 40}, {"T", 1 << 40},
		{"GIB", 1 << 30}, {"GB", 1 << 30}, {"G", 1 << 30},
		{"MIB", 1 << 20}, {"MB", 1 << 20}, {"M", 1 << 20},
		{"KIB", 1 << 10}, {"KB", 1 << 10}, {"K", 1 << 10},
		{"B", 1},
	}
	for _, item := range suffixes {
		if strings.HasSuffix(s, item.suffix) {
			mult = item.mult
			s = strings.TrimSpace(strings.TrimSuffix(s, item.suffix))
			break
		}
	}
	if s == "" {
		return 0, fmt.Errorf("invalid size %q (use a number of bytes, or 512MB, 2GiB, 10G)", raw)
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("invalid size %q (use a number of bytes, or 512MB, 2GiB, 10G)", raw)
	}
	scaled := v * float64(mult)
	if scaled > float64(math.MaxInt64) {
		return 0, fmt.Errorf("size %q overflows int64 bytes", raw)
	}
	return int64(scaled), nil
}

// ParseDuration parses positive durations for --older-than, supporting standard
// Go duration units (s, m, h, etc.) as well as days ("d") and weeks ("w")
// such as "7d", "2w", or "1d12h".
func ParseDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("invalid duration %q (use a positive duration such as 30m, 24h, 7d, 2w)", raw)
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d <= 0 {
			return 0, fmt.Errorf("duration %q must be positive", raw)
		}
		return d, nil
	}
	var total time.Duration
	rest := s
	for len(rest) > 0 {
		i := 0
		for i < len(rest) && ((rest[i] >= '0' && rest[i] <= '9') || rest[i] == '.') {
			i++
		}
		if i == 0 || i == len(rest) {
			return 0, fmt.Errorf("invalid duration %q (use a positive duration such as 30m, 24h, 7d, 2w)", raw)
		}
		numStr := rest[:i]
		j := i
		for j < len(rest) && !(rest[j] >= '0' && rest[j] <= '9') && rest[j] != '.' {
			j++
		}
		unit := rest[i:j]
		rest = rest[j:]

		switch unit {
		case "w":
			v, err := strconv.ParseFloat(numStr, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return 0, fmt.Errorf("invalid duration %q (use a positive duration such as 30m, 24h, 7d, 2w)", raw)
			}
			total += time.Duration(v * float64(7*24*time.Hour))
		case "d":
			v, err := strconv.ParseFloat(numStr, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return 0, fmt.Errorf("invalid duration %q (use a positive duration such as 30m, 24h, 7d, 2w)", raw)
			}
			total += time.Duration(v * float64(24*time.Hour))
		default:
			part, err := time.ParseDuration(numStr + unit)
			if err != nil || part < 0 {
				return 0, fmt.Errorf("invalid duration %q (use a positive duration such as 30m, 24h, 7d, 2w)", raw)
			}
			total += part
		}
	}
	if total <= 0 {
		return 0, fmt.Errorf("duration %q must be positive", raw)
	}
	return total, nil
}

// cachePinsDir holds one pointer per workspace with sync conflicts: the path
// of its conflicts.json, whose local sides may be only in the cache.
func cachePinsDir(root string) string { return filepath.Join(root, "pins") }

// PinConflictContent records where a workspace keeps its conflicts, so a
// prune reads them and keeps the content they name. Failing is not an error:
// the object stays at least CacheMinAge after its last use anyway.
func PinConflictContent(app clibase.App, conflictsPath string) {
	abs, err := filepath.Abs(conflictsPath)
	if err != nil {
		return
	}
	dir := cachePinsDir(ObjectCacheRoot(app))
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	sum := sha256.Sum256([]byte(abs))
	name := filepath.Join(dir, "conflicts-"+hex.EncodeToString(sum[:8]))
	if current, err := os.ReadFile(name); err == nil && string(current) == abs {
		return
	}
	_ = os.WriteFile(name, []byte(abs), 0o600)
}

// cachePinsHook is an optional test hook invoked when CachePins() runs.
var cachePinsHook func()

// SetCachePinsHookForTest registers a hook invoked whenever CachePins runs and
// returns a cleanup function that restores the previous hook.
func SetCachePinsHookForTest(fn func()) func() {
	prev := cachePinsHook
	cachePinsHook = fn
	return func() {
		cachePinsHook = prev
	}
}

func resolveMountsRoot(app clibase.App, deps Deps) string {
	if deps.MountsRoot != nil {
		return deps.MountsRoot()
	}
	if app != nil {
		if dataHome := app.Getenv("XDG_DATA_HOME"); dataHome != "" && deps.Home == "" {
			return filepath.Join(dataHome, "gitslice", "mounts")
		}
		return filepath.Join(app.HomeDir(), ".local", "share", "gitslice", "mounts")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "gitslice", "mounts")
}

func readCheckpointHashes(stateDir string) []string {
	cpDir := filepath.Join(stateDir, "checkpoints")
	entries, err := os.ReadDir(cpDir)
	if err != nil {
		return nil
	}
	var hashes []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var cp struct {
			Edits []struct {
				ContentHash string `json:"content_hash"`
			} `json:"edits"`
		}
		if err := workspace.ReadJSONFile(filepath.Join(cpDir, entry.Name()), &cp); err != nil {
			continue
		}
		for _, edit := range cp.Edits {
			if edit.ContentHash != "" {
				hashes = append(hashes, edit.ContentHash)
			}
		}
	}
	return hashes
}

// CachePins returns the content hashes the cache must keep: lazy workspaces'
// checkpoints, active lazyfs entryRefs, and the sides of every recorded sync
// conflict. A pointer to a workspace whose .gs is gone is dropped.
func CachePins(app clibase.App, deps Deps) map[string]bool {
	if cachePinsHook != nil {
		cachePinsHook()
	}
	pins := map[string]bool{}
	addConflicts := func(path string) bool {
		var state workspace.ConflictState
		if err := workspace.ReadJSONFile(path, &state); err != nil {
			return false
		}
		for _, c := range state.Conflicts {
			for _, h := range []string{c.BaseContentHash, c.LocalContentHash, c.RemoteContentHash} {
				if h != "" {
					pins[h] = true
				}
			}
		}
		return true
	}
	mountsRoot := resolveMountsRoot(app, deps)
	if workspaces, err := os.ReadDir(mountsRoot); err == nil {
		for _, ws := range workspaces {
			if !ws.IsDir() || !mountd.IsValidID(ws.Name()) {
				continue
			}
			addConflicts(filepath.Join(mountd.GsDir(mountsRoot, ws.Name()), "conflicts.json"))
			stateDir := mountd.StateDir(mountsRoot, ws.Name())
			var cpHashes []string
			if deps.CheckpointHashes != nil {
				cpHashes, _ = deps.CheckpointHashes(ws.Name())
			} else {
				cpHashes = readCheckpointHashes(stateDir)
			}
			for _, h := range cpHashes {
				if h != "" {
					pins[h] = true
				}
			}
			if hashes, err := lazyfs.ReferencedHashes(filepath.Join(stateDir, "local")); err == nil {
				for _, h := range hashes {
					if h != "" {
						pins[h] = true
					}
				}
			}
		}
	}
	dir := cachePinsDir(ObjectCacheRoot(app))
	pointers, _ := os.ReadDir(dir)
	for _, p := range pointers {
		name := filepath.Join(dir, p.Name())
		target, err := os.ReadFile(name)
		if err != nil {
			continue
		}
		if !addConflicts(string(target)) {
			if _, err := os.Stat(filepath.Dir(string(target))); os.IsNotExist(err) {
				_ = os.Remove(name) // the workspace is gone
			}
		}
	}
	return pins
}

// PruneObjectCache prunes the cache to max (ObjectCacheLimit when max < 0)
// respecting CacheMinAge for safe background pruning.
func PruneObjectCache(app clibase.App, deps Deps, max int64, dryRun bool) (clientcache.PruneResult, int64, error) {
	if max < 0 {
		limit, _, err := objectCacheLimit(app)
		if err != nil {
			return clientcache.PruneResult{}, 0, err
		}
		max = limit
	}
	c, err := ObjectCache(app)
	if err != nil {
		return clientcache.PruneResult{}, max, err
	}
	var (
		pinsOnce sync.Once
		pins     map[string]bool
	)
	res, err := c.Prune(clientcache.PruneOptions{
		MaxBytes: max,
		MinAge:   CacheMinAge,
		Keep: func(hash string) bool {
			pinsOnce.Do(func() {
				pins = CachePins(app, deps)
			})
			return pins[hash]
		},
		DryRun: dryRun,
	})
	return res, max, err
}

// MaybePruneObjectCache prunes the cache when the last prune was more than
// CachePruneInterval ago. It never creates the cache, and it says nothing:
// a failure leaves the cache as it was.
func MaybePruneObjectCache(app clibase.App, deps Deps) {
	root := ObjectCacheRoot(app)
	if _, err := os.Stat(filepath.Join(root, "objects")); err != nil {
		return
	}
	stamp := filepath.Join(root, "prune.stamp")
	if info, err := os.Stat(stamp); err == nil && time.Since(info.ModTime()) < CachePruneInterval {
		return
	}
	if f, err := os.OpenFile(stamp, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_ = f.Close()
	}
	now := time.Now()
	_ = os.Chtimes(stamp, now, now)
	res, limit, err := PruneObjectCache(app, deps, -1, false)
	if err == nil && limit > 0 {
		_ = PruneAuxCaches(root, checkCacheDir(app, root), limit, res.Bytes-res.RemovedBytes, CacheMinAge, false)
	}
}

func checkCacheDir(app clibase.App, cacheRoot string) string {
	// Only inspect the real check-cache when using the default cache root (or
	// when GITSLICE_CHECK_CACHE_DIR is explicitly set), so isolated test
	// cache directories do not touch the user's host check-cache.
	for _, key := range []string{"GS_CLIENT_CACHE_DIR", "GITSLICE_CLIENT_CACHE_DIR", "GITSLICE_CACHE_DIR"} {
		if lookupEnv(app, key) != "" {
			return filepath.Join(cacheRoot, "check-cache")
		}
	}
	if dir, err := checkexec.CacheRoot(); err == nil && dir != "" {
		return dir
	}
	return filepath.Join(cacheRoot, "check-cache")
}

func dirTreeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// RemoveAllWritable removes root, making read-only subdirectories and files
// writable first if needed (for example Go module caches marked 0555).
func RemoveAllWritable(root string) error {
	if err := os.RemoveAll(root); err == nil {
		return nil
	}
	// Go module caches inside check-cache often mark directories 0555.
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	return os.RemoveAll(root)
}

// CollectAuxCacheSummary inspects snapshots, listings, CoW tree templates, and
// check-cache sizes under cacheRoot and checkCacheRoot.
func CollectAuxCacheSummary(cacheRoot, checkCacheRoot string) AuxCacheSummary {
	var sum AuxCacheSummary
	if entries, err := os.ReadDir(filepath.Join(cacheRoot, "snapshots", "v1")); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".bin") {
				continue
			}
			if info, err := e.Info(); err == nil {
				sum.SnapshotsCount++
				sum.SnapshotsBytes += info.Size()
			}
		}
	}
	sum.ListingsBytes = dirTreeBytes(filepath.Join(cacheRoot, "listings"))
	if entries, err := os.ReadDir(filepath.Join(cacheRoot, "trees", "v1")); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".tmp-") {
				sum.TreesCount++
			}
		}
	}
	if checkCacheRoot != "" {
		if _, err := os.Stat(checkCacheRoot); err == nil {
			sum.CheckCacheBytes = dirTreeBytes(checkCacheRoot)
		}
	}
	return sum
}

// PruneAuxCaches trims old CoW tree templates, cached base snapshots, and
// check-cache directories/files beyond retention and size limits.
func PruneAuxCaches(cacheRoot, checkCacheRoot string, maxBytes, objectBytesRemaining int64, minAge time.Duration, dryRun bool) AuxPruneResult {
	var res AuxPruneResult
	now := time.Now()

	// 1. Prune oldest APFS tree templates beyond maxRetainedTreeTemplates.
	treesDir := filepath.Join(cacheRoot, "trees", "v1")
	if entries, err := os.ReadDir(treesDir); err == nil {
		type tmplItem struct {
			path    string
			modTime time.Time
		}
		var items []tmplItem
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			p := filepath.Join(treesDir, e.Name())
			if strings.HasPrefix(e.Name(), ".tmp-") {
				if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > minAge {
					if !dryRun {
						_ = os.RemoveAll(p)
					}
				}
				continue
			}
			mt := time.Time{}
			if info, err := os.Stat(filepath.Join(p, "ready.json")); err == nil {
				mt = info.ModTime()
			} else if info, err := e.Info(); err == nil {
				mt = info.ModTime()
			}
			items = append(items, tmplItem{path: p, modTime: mt})
		}
		sort.Slice(items, func(i, j int) bool { return items[i].modTime.After(items[j].modTime) })
		for idx := maxRetainedTreeTemplates; idx < len(items); idx++ {
			if now.Sub(items[idx].modTime) < minAge {
				continue
			}
			res.TreesRemoved++
			if !dryRun {
				_ = os.RemoveAll(items[idx].path)
			}
		}
	}

	// 2. Prune oldest cached base snapshots beyond maxRetainedSnapshots.
	snapsDir := filepath.Join(cacheRoot, "snapshots", "v1")
	if entries, err := os.ReadDir(snapsDir); err == nil {
		type snapItem struct {
			path    string
			modTime time.Time
		}
		var items []snapItem
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".bin") {
				continue
			}
			if info, err := e.Info(); err == nil {
				items = append(items, snapItem{path: filepath.Join(snapsDir, e.Name()), modTime: info.ModTime()})
			}
		}
		sort.Slice(items, func(i, j int) bool { return items[i].modTime.After(items[j].modTime) })
		for idx := maxRetainedSnapshots; idx < len(items); idx++ {
			if now.Sub(items[idx].modTime) < minAge {
				continue
			}
			res.SnapshotsRemoved++
			if !dryRun {
				_ = os.Remove(items[idx].path)
			}
		}
	}

	// 3. Prune oldest check-cache subdirectories when combined cache exceeds maxBytes.
	if maxBytes > 0 && checkCacheRoot != "" {
		if entries, err := os.ReadDir(checkCacheRoot); err == nil && len(entries) > 0 {
			type checkItem struct {
				path    string
				modTime time.Time
				bytes   int64
			}
			var items []checkItem
			var totalCheckBytes int64
			for _, e := range entries {
				p := filepath.Join(checkCacheRoot, e.Name())
				info, err := e.Info()
				if err != nil {
					continue
				}
				sz := info.Size()
				if e.IsDir() {
					sz = dirTreeBytes(p)
				}
				totalCheckBytes += sz
				items = append(items, checkItem{path: p, modTime: info.ModTime(), bytes: sz})
			}
			// Oldest first.
			sort.Slice(items, func(i, j int) bool { return items[i].modTime.Before(items[j].modTime) })
			combined := objectBytesRemaining + totalCheckBytes
			for _, item := range items {
				if combined <= maxBytes {
					break
				}
				if now.Sub(item.modTime) < minAge {
					continue
				}
				res.CheckCacheRemoved++
				res.CheckCacheBytes += item.bytes
				combined -= item.bytes
				if !dryRun {
					_ = RemoveAllWritable(item.path)
				}
			}
			// If an active check-cache directory (e.g. a single-project Go
			// build cache) still pushes combined cache over maxBytes because
			// its top-level mtime is fresher than minAge, trim oldest
			// individual files inside check-cache instead of skipping it.
			if combined > maxBytes {
				checkBudget := maxBytes - objectBytesRemaining
				if checkBudget < 0 {
					checkBudget = 0
				}
				// Reserve a floor so we still enforce a positive budget cap
				// when object cache alone doesn't exceed maxBytes; when
				// checkBudget == 0, pass 1 byte so PruneCheckCache trims
				// eligible old files down as far as minFileAge allows.
				if checkBudget == 0 {
					checkBudget = 1
				}
				fileMinAge := checkexec.DefaultCheckCacheMinFileAge
				if minAge > 0 && minAge < fileMinAge {
					fileMinAge = minAge
				}
				filePrune := checkexec.PruneCheckCache(checkCacheRoot, checkBudget, fileMinAge, dryRun)
				res.CheckCacheFilesRemoved += filePrune.RemovedFiles
				res.CheckCacheBytes += filePrune.RemovedBytes
			}
		}
	}
	return res
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
