package cache

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/clibase"
)

const maxDryRunTextEntries = 20

// PruneOptions configures explicit `gs cache prune` execution.
type PruneOptions struct {
	// MaxSize overrides the configured size limit (e.g. "512MB", "2GiB", "10G").
	// When empty and OlderThan is empty, the limit defaults to GITSLICE_CACHE_MAX_BYTES /
	// GS_CACHE_MAX (or DefaultCacheMax = 10 GiB).
	MaxSize string
	// OlderThan evicts objects whose last access time is older than this duration
	// (e.g. "30m", "24h", "7d").
	OlderThan string
	// DryRun reports what would be evicted without deleting anything on disk.
	DryRun bool
}

// PruneEntry describes a cached object selected for eviction (or evicted).
type PruneEntry struct {
	ContentHash string    `json:"content_hash,omitempty"`
	Path        string    `json:"path"`
	Bytes       int64     `json:"bytes"`
	LastAccess  time.Time `json:"last_access"`
	Reason      string    `json:"reason"`
}

// PruneOutput is the structured JSON output for `gs cache prune`.
type PruneOutput struct {
	Path                   string       `json:"path"`
	Objects                int64        `json:"objects"`
	Bytes                  int64        `json:"bytes"`
	RemainingObjects       int64        `json:"remaining_objects"`
	RemainingBytes         int64        `json:"remaining_bytes"`
	MaxBytes               int64        `json:"max_bytes"`
	OlderThan              string       `json:"older_than,omitempty"`
	Removed                int64        `json:"removed"`
	RemovedBytes           int64        `json:"removed_bytes"`
	Pinned                 int64        `json:"pinned"`
	SkippedTemp            int64        `json:"skipped_temp,omitempty"`
	DryRun                 bool         `json:"dry_run"`
	Entries                []PruneEntry `json:"entries,omitempty"`
	TreesRemoved           int          `json:"trees_removed,omitempty"`
	SnapshotsRemoved       int          `json:"snapshots_removed,omitempty"`
	ListingsRemoved        int          `json:"listings_removed,omitempty"`
	ListingsRemovedBytes   int64        `json:"listings_removed_bytes,omitempty"`
	StaleMountsRemoved     int          `json:"stale_mounts_removed,omitempty"`
	CheckCacheRemoved      int          `json:"check_cache_removed,omitempty"`
	CheckCacheFilesRemoved int          `json:"check_cache_files_removed,omitempty"`
	CheckCacheRemovedBytes int64        `json:"check_cache_removed_bytes,omitempty"`
}

// RunPrune executes `gs cache prune` with maxSize and dryRun options.
func RunPrune(app clibase.App, deps Deps, opts clibase.Options, maxSize string, dryRun bool) error {
	return RunPruneWithOptions(app, deps, opts, PruneOptions{
		MaxSize: maxSize,
		DryRun:  dryRun,
	})
}

// RunPruneWithOptions executes `gs cache prune` supporting `--max-size`,
// `--older-than`, `--dry-run`, and `--json`.
func RunPruneWithOptions(app clibase.App, deps Deps, opts clibase.Options, pruneOpts PruneOptions) error {
	var (
		hasExplicitMax bool
		maxBytes       int64
		olderThan      time.Duration
	)
	if raw := strings.TrimSpace(pruneOpts.MaxSize); raw != "" {
		v, err := parseLimitValue(raw)
		if err != nil {
			return clibase.UserError("invalid_cache_max", err.Error(), "Pass --max-size as a size such as 512MB, 2GiB, 10G, or off.")
		}
		hasExplicitMax = true
		maxBytes = v
	}
	if raw := strings.TrimSpace(pruneOpts.OlderThan); raw != "" {
		d, err := ParseDuration(raw)
		if err != nil {
			return clibase.UserError("invalid_duration", err.Error(), "Pass --older-than as a positive duration such as 30m, 24h, 7d, or 2w.")
		}
		olderThan = d
	}

	if !hasExplicitMax {
		limit, _, err := objectCacheLimit(app)
		if err != nil {
			return clibase.UserError("invalid_cache_max", err.Error(), "Set GITSLICE_CACHE_MAX_BYTES or GS_CACHE_MAX to a size such as 10GiB, 500MB, or off.")
		}
		maxBytes = limit
	}

	enforceMaxSize := hasExplicitMax || olderThan == 0
	if !enforceMaxSize {
		// When only --older-than is specified without --max-size, evict strictly
		// by the age cutoff rather than surprising the user with an implicit env cap.
		maxBytes = 0
	}

	cacheRoot := ObjectCacheRoot(app)
	scan, err := ScanCacheStats(cacheRoot, true)
	if err != nil {
		return err
	}

	// Sort all discovered objects oldest-first (LRU order) with deterministic tie-breaking.
	slices.SortFunc(scan.Entries, func(a, b cachedObject) int {
		if a.lastAccess.Before(b.lastAccess) {
			return -1
		}
		if a.lastAccess.After(b.lastAccess) {
			return 1
		}
		return strings.Compare(a.relPath, b.relPath)
	})

	var (
		pinsOnce sync.Once
		pins     map[string]bool
	)
	isPinned := func(contentHash string) bool {
		if contentHash == "" {
			return false
		}
		pinsOnce.Do(func() {
			pins = CachePins(app, deps)
		})
		return pins[contentHash]
	}

	now := time.Now()
	remainingBytes := scan.Bytes
	remainingObjects := scan.Objects
	selected := make([]bool, len(scan.Entries))
	pinnedCounted := make([]bool, len(scan.Entries))
	var (
		toRemove []struct {
			obj    cachedObject
			reason string
		}
		pinnedCount int64
	)

	// Pass 1: Evict unpinned objects strictly older than --older-than.
	if olderThan > 0 {
		cutoff := now.Add(-olderThan)
		for i, obj := range scan.Entries {
			if !obj.lastAccess.Before(cutoff) {
				break
			}
			if isPinned(obj.contentHash) {
				if !pinnedCounted[i] {
					pinnedCounted[i] = true
					pinnedCount++
				}
				continue
			}
			selected[i] = true
			remainingBytes -= obj.size
			remainingObjects--
			toRemove = append(toRemove, struct {
				obj    cachedObject
				reason string
			}{obj: obj, reason: "older_than"})
		}
	}

	// Pass 2: Evict least-recently-used unpinned objects until remainingBytes <= maxBytes.
	if enforceMaxSize && maxBytes > 0 && remainingBytes > maxBytes {
		for i, obj := range scan.Entries {
			if remainingBytes <= maxBytes {
				break
			}
			if selected[i] {
				continue
			}
			if isPinned(obj.contentHash) {
				if !pinnedCounted[i] {
					pinnedCounted[i] = true
					pinnedCount++
				}
				continue
			}
			selected[i] = true
			remainingBytes -= obj.size
			remainingObjects--
			toRemove = append(toRemove, struct {
				obj    cachedObject
				reason string
			}{obj: obj, reason: "max_size"})
		}
	}

	var (
		removed      int64
		removedBytes int64
		entriesOut   []PruneEntry
	)

	if pruneOpts.DryRun {
		entriesOut = make([]PruneEntry, 0, len(toRemove))
		for _, item := range toRemove {
			removed++
			removedBytes += item.obj.size
			entriesOut = append(entriesOut, PruneEntry{
				ContentHash: item.obj.contentHash,
				Path:        item.obj.relPath,
				Bytes:       item.obj.size,
				LastAccess:  item.obj.lastAccess,
				Reason:      item.reason,
			})
		}
	} else {
		dirtyDirs := make(map[string]struct{})
		objectsRoot := filepath.Join(cacheRoot, "objects")
		entriesOut = make([]PruneEntry, 0, len(toRemove))
		for _, item := range toRemove {
			if err := unlinkCacheObjectSafe(item.obj.path); err != nil {
				if !os.IsNotExist(err) {
					// Leave remaining counters accurate when an unlink fails.
					remainingBytes += item.obj.size
					remainingObjects++
					continue
				}
			}
			removed++
			removedBytes += item.obj.size
			entriesOut = append(entriesOut, PruneEntry{
				ContentHash: item.obj.contentHash,
				Path:        item.obj.relPath,
				Bytes:       item.obj.size,
				LastAccess:  item.obj.lastAccess,
				Reason:      item.reason,
			})
			dirtyDirs[filepath.Dir(item.obj.path)] = struct{}{}
		}
		cleanupEmptyObjectDirs(objectsRoot, dirtyDirs)
	}

	auxMinAge := CacheMinAge
	if olderThan > 0 {
		auxMinAge = olderThan
	}
	auxLimit := maxBytes
	if !enforceMaxSize {
		auxLimit = 0
	}
	aux := PruneAuxCaches(cacheRoot, checkCacheDir(app, cacheRoot), auxLimit, remainingBytes, auxMinAge, pruneOpts.DryRun)
	aux.StaleMountsRemoved = PruneStaleMounts(resolveMountsRoot(app, deps), StaleMountMaxAge, pruneOpts.DryRun)

	out := PruneOutput{
		Path:                   cacheRoot,
		Objects:                scan.Objects,
		Bytes:                  scan.Bytes,
		RemainingObjects:       remainingObjects,
		RemainingBytes:         remainingBytes,
		MaxBytes:               maxBytes,
		OlderThan:              strings.TrimSpace(pruneOpts.OlderThan),
		Removed:                removed,
		RemovedBytes:           removedBytes,
		Pinned:                 pinnedCount,
		SkippedTemp:            scan.SkippedTemp,
		DryRun:                 pruneOpts.DryRun,
		Entries:                entriesOut,
		TreesRemoved:           aux.TreesRemoved,
		SnapshotsRemoved:       aux.SnapshotsRemoved,
		ListingsRemoved:        aux.ListingsRemoved,
		ListingsRemovedBytes:   aux.ListingsRemovedBytes,
		StaleMountsRemoved:     aux.StaleMountsRemoved,
		CheckCacheRemoved:      aux.CheckCacheRemoved,
		CheckCacheFilesRemoved: aux.CheckCacheFilesRemoved,
		CheckCacheRemovedBytes: aux.CheckCacheBytes,
	}

	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}

	verb := "removed"
	if pruneOpts.DryRun {
		verb = "would remove"
	}
	w := app.Stdout()
	auxChanged := aux.CheckCacheRemoved > 0 || aux.CheckCacheFilesRemoved > 0 || aux.TreesRemoved > 0 || aux.SnapshotsRemoved > 0 || aux.ListingsRemoved > 0 || aux.StaleMountsRemoved > 0
	switch {
	case olderThan == 0 && maxBytes <= 0:
		fmt.Fprintf(w, "cache limit is off; %d objects (%s) kept\n", scan.Objects, humanBytes(scan.Bytes))
	case removed == 0 && !auxChanged && (maxBytes <= 0 || scan.Bytes <= maxBytes):
		if olderThan > 0 && maxBytes <= 0 {
			fmt.Fprintf(w, "no cached objects older than %s (%d objects, %s); nothing to prune\n", strings.TrimSpace(pruneOpts.OlderThan), scan.Objects, humanBytes(scan.Bytes))
		} else {
			fmt.Fprintf(w, "cache is %s, under its %s limit; nothing to prune\n", humanBytes(scan.Bytes), humanBytes(maxBytes))
		}
	default:
		if removed > 0 || (maxBytes > 0 && scan.Bytes > maxBytes) {
			suffix := ""
			if pruneOpts.DryRun {
				suffix = " (dry-run; CoW/hardlink-safe unlink leaves active workspaces intact)"
			}
			switch {
			case olderThan > 0 && maxBytes > 0:
				fmt.Fprintf(w, "%s %d objects (%s) of %s; older than %s, limit %s%s\n", verb, removed, humanBytes(removedBytes), humanBytes(scan.Bytes), strings.TrimSpace(pruneOpts.OlderThan), humanBytes(maxBytes), suffix)
			case olderThan > 0:
				fmt.Fprintf(w, "%s %d objects (%s) of %s; older than %s%s\n", verb, removed, humanBytes(removedBytes), humanBytes(scan.Bytes), strings.TrimSpace(pruneOpts.OlderThan), suffix)
			default:
				fmt.Fprintf(w, "%s %d objects (%s) of %s; limit %s%s\n", verb, removed, humanBytes(removedBytes), humanBytes(scan.Bytes), humanBytes(maxBytes), suffix)
			}
			if maxBytes > 0 && remainingBytes > maxBytes {
				fmt.Fprintf(w, "still %s: remaining objects are pinned\n", humanBytes(remainingBytes))
			}
		}
		if pruneOpts.DryRun && len(entriesOut) > 0 {
			shown := len(entriesOut)
			if shown > maxDryRunTextEntries {
				shown = maxDryRunTextEntries
			}
			for _, e := range entriesOut[:shown] {
				label := e.ContentHash
				if label == "" {
					label = e.Path
				}
				fmt.Fprintf(w, "  %s %s (%s, last accessed %s, reason: %s)\n", verb, label, humanBytes(e.Bytes), e.LastAccess.Format(time.RFC3339), e.Reason)
			}
			if len(entriesOut) > shown {
				fmt.Fprintf(w, "  ... and %d more object(s)\n", len(entriesOut)-shown)
			}
		}
		if aux.CheckCacheRemoved > 0 || aux.CheckCacheFilesRemoved > 0 {
			switch {
			case aux.CheckCacheRemoved > 0 && aux.CheckCacheFilesRemoved > 0:
				fmt.Fprintf(w, "%s %d check-cache dir(s) and %d file(s) (%s)\n", verb, aux.CheckCacheRemoved, aux.CheckCacheFilesRemoved, humanBytes(aux.CheckCacheBytes))
			case aux.CheckCacheRemoved > 0:
				fmt.Fprintf(w, "%s %d check-cache dir(s) (%s)\n", verb, aux.CheckCacheRemoved, humanBytes(aux.CheckCacheBytes))
			default:
				fmt.Fprintf(w, "%s %d check-cache file(s) (%s)\n", verb, aux.CheckCacheFilesRemoved, humanBytes(aux.CheckCacheBytes))
			}
		}
		if aux.TreesRemoved > 0 {
			fmt.Fprintf(w, "%s %d old CoW tree template(s)\n", verb, aux.TreesRemoved)
		}
		if aux.SnapshotsRemoved > 0 {
			fmt.Fprintf(w, "%s %d old base snapshot(s)\n", verb, aux.SnapshotsRemoved)
		}
	}
	return nil
}

// unlinkCacheObjectSafe removes a single cached object by unlinking its
// directory entry without ever modifying or truncating its file contents.
// On APFS (clonefile), XFS/Btrfs (FICLONE), and ext4 (hardlinks), unlinking
// the cache entry leaves any active workspace CoW clone or hardlink intact.
// On POSIX, os.Remove unlinks read-only (0400) files via the writable parent
// shard directory without altering shared inode permissions; only Windows
// needs the read-only attribute cleared before removal.
func unlinkCacheObjectSafe(path string) error {
	err := os.Remove(path)
	if err != nil && runtime.GOOS == "windows" && os.IsPermission(err) {
		_ = os.Chmod(path, 0o600)
		err = os.Remove(path)
	}
	return err
}

// cleanupEmptyObjectDirs removes empty shard subdirectories up to (but never
// including) objectsRoot. os.Remove only succeeds on empty directories, so any
// remaining sibling objects or .tmp files are preserved safely.
func cleanupEmptyObjectDirs(objectsRoot string, dirtyDirs map[string]struct{}) {
	cleanRoot := filepath.Clean(objectsRoot)
	for dir := range dirtyDirs {
		cur := filepath.Clean(dir)
		for cur != cleanRoot && cur != "." && cur != string(filepath.Separator) && strings.HasPrefix(cur, cleanRoot+string(filepath.Separator)) {
			if err := os.Remove(cur); err != nil {
				break
			}
			cur = filepath.Dir(cur)
		}
	}
}
