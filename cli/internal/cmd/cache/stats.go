package cache

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/clibase"
)

// StatsOutput is the structured JSON output for `gs cache stats` and `gs cache status`.
type StatsOutput struct {
	Path            string     `json:"path"`
	Objects         int64      `json:"objects"`
	Bytes           int64      `json:"bytes"`
	Packs           int64      `json:"packs"`
	PackBytes       int64      `json:"pack_bytes"`
	MaxBytes        int64      `json:"max_bytes"`
	Pinned          int        `json:"pinned"`
	OldestAccess    *time.Time `json:"oldest_access,omitempty"`
	NewestAccess    *time.Time `json:"newest_access,omitempty"`
	Snapshots       int        `json:"snapshots"`
	SnapshotsBytes  int64      `json:"snapshots_bytes"`
	ListingsBytes   int64      `json:"listings_bytes"`
	Trees           int        `json:"trees"`
	CheckCacheBytes int64      `json:"check_cache_bytes"`
	TotalBytes      int64      `json:"total_bytes"`
}

// cachedObject represents one regular, non-temporary object discovered on disk.
type cachedObject struct {
	path        string
	relPath     string
	contentHash string
	size        int64
	lastAccess  time.Time
}

// CacheScan holds raw scan results from inspecting a local object cache root.
type CacheScan struct {
	Objects      int64
	Bytes        int64
	Packs        int64
	PackBytes    int64
	SkippedTemp  int64
	OldestAccess *time.Time
	NewestAccess *time.Time
	Entries      []cachedObject
}

func isTempName(name string) bool {
	return strings.HasSuffix(name, ".tmp") ||
		strings.HasPrefix(name, ".tmp") ||
		strings.Contains(name, ".tmp.") ||
		strings.HasSuffix(name, ".partial")
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ScanCacheStats walks cacheRoot without creating missing directories,
// collecting cached objects, pack bundles (if present), skipped temp file
// counts, and oldest/newest access times.
func ScanCacheStats(cacheRoot string, collectEntries bool) (CacheScan, error) {
	var scan CacheScan
	if strings.TrimSpace(cacheRoot) == "" {
		return scan, nil
	}
	recordTime := func(t time.Time) {
		if t.IsZero() {
			return
		}
		utc := t.UTC()
		if scan.OldestAccess == nil || utc.Before(*scan.OldestAccess) {
			cp := utc
			scan.OldestAccess = &cp
		}
		if scan.NewestAccess == nil || utc.After(*scan.NewestAccess) {
			cp := utc
			scan.NewestAccess = &cp
		}
	}

	// Count any in-progress temp files under <cacheRoot>/tmp.
	if tmpEntries, err := os.ReadDir(filepath.Join(cacheRoot, "tmp")); err == nil {
		for _, e := range tmpEntries {
			if !e.IsDir() {
				scan.SkippedTemp++
			}
		}
	}

	// Scan objects under <cacheRoot>/objects, skipping pack dirs and temp files.
	objectsDir := filepath.Join(cacheRoot, "objects")
	if info, err := os.Lstat(objectsDir); err == nil && info.IsDir() {
		err = filepath.WalkDir(objectsDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) {
					return nil
				}
				return walkErr
			}
			if path == objectsDir {
				return nil
			}
			name := d.Name()
			if d.IsDir() {
				// Pack directories under objects/ are scanned separately below.
				if filepath.Dir(path) == objectsDir && (name == "pack" || name == "packs") {
					return filepath.SkipDir
				}
				if isTempName(name) {
					return filepath.SkipDir
				}
				return nil
			}
			if isTempName(name) {
				scan.SkippedTemp++
				return nil
			}
			// Use Lstat so symlinks are never followed or miscounted as cache objects.
			fi, err := os.Lstat(path)
			if err != nil || !fi.Mode().IsRegular() {
				return nil
			}
			sz := fi.Size()
			mt := fi.ModTime().UTC()
			scan.Objects++
			scan.Bytes += sz
			recordTime(mt)
			if collectEntries {
				rel, relErr := filepath.Rel(cacheRoot, path)
				if relErr != nil {
					rel = path
				}
				contentHash := ""
				if isLowerHex64(name) {
					// Check canonical sha256 shard layout: objects/sha256/<aa>/<bb>/<digest>.
					parts := strings.Split(filepath.ToSlash(rel), "/")
					if len(parts) == 5 && parts[0] == "objects" && parts[1] == "sha256" &&
						parts[2] == name[:2] && parts[3] == name[2:4] {
						contentHash = "sha256:" + name
					}
				}
				scan.Entries = append(scan.Entries, cachedObject{
					path:        path,
					relPath:     filepath.ToSlash(rel),
					contentHash: contentHash,
					size:        sz,
					lastAccess:  mt,
				})
			}
			return nil
		})
		if err != nil {
			return scan, err
		}
	}

	// Scan pack files if present under <cacheRoot>/packs, objects/pack, or objects/packs.
	packDirs := []string{
		filepath.Join(cacheRoot, "packs"),
		filepath.Join(objectsDir, "pack"),
		filepath.Join(objectsDir, "packs"),
	}
	for _, packDir := range packDirs {
		if info, err := os.Lstat(packDir); err != nil || !info.IsDir() {
			continue
		}
		err := filepath.WalkDir(packDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) {
					return nil
				}
				return walkErr
			}
			if path == packDir {
				return nil
			}
			name := d.Name()
			if d.IsDir() {
				if isTempName(name) {
					return filepath.SkipDir
				}
				return nil
			}
			if isTempName(name) {
				scan.SkippedTemp++
				return nil
			}
			fi, err := os.Lstat(path)
			if err != nil || !fi.Mode().IsRegular() {
				return nil
			}
			scan.Packs++
			scan.PackBytes += fi.Size()
			recordTime(fi.ModTime())
			return nil
		})
		if err != nil {
			return scan, err
		}
	}

	return scan, nil
}

// RunStats executes `gs cache stats`.
func RunStats(app clibase.App, deps Deps, opts clibase.Options) error {
	return runStats(app, deps, opts)
}

// RunStatus executes `gs cache` / `gs cache status`.
func RunStatus(app clibase.App, deps Deps, opts clibase.Options) error {
	return runStats(app, deps, opts)
}

func runStats(app clibase.App, deps Deps, opts clibase.Options) error {
	limit, limitSource, err := objectCacheLimit(app)
	if err != nil {
		return clibase.UserError("invalid_cache_max", err.Error(), "Set GITSLICE_CACHE_MAX_BYTES or GS_CACHE_MAX to a size such as 10GiB, 500MB, or off.")
	}
	cacheRoot := ObjectCacheRoot(app)
	scan, err := ScanCacheStats(cacheRoot, false)
	if err != nil {
		return err
	}
	pins := CachePins(app, deps)
	aux := CollectAuxCacheSummary(cacheRoot, checkCacheDir(app, cacheRoot))
	totalBytes := scan.Bytes + scan.PackBytes + aux.SnapshotsBytes + aux.ListingsBytes + aux.CheckCacheBytes
	out := StatsOutput{
		Path:            cacheRoot,
		Objects:         scan.Objects,
		Bytes:           scan.Bytes,
		Packs:           scan.Packs,
		PackBytes:       scan.PackBytes,
		MaxBytes:        limit,
		Pinned:          len(pins),
		OldestAccess:    scan.OldestAccess,
		NewestAccess:    scan.NewestAccess,
		Snapshots:       aux.SnapshotsCount,
		SnapshotsBytes:  aux.SnapshotsBytes,
		ListingsBytes:   aux.ListingsBytes,
		Trees:           aux.TreesCount,
		CheckCacheBytes: aux.CheckCacheBytes,
		TotalBytes:      totalBytes,
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, out)
	}
	maxStr := "off"
	if limit > 0 {
		maxStr = humanBytes(limit)
	}
	limitLabel := "GITSLICE_CACHE_MAX_BYTES / GS_CACHE_MAX"
	if limitSource == "GS_CACHE_MAX" || limitSource == "GITSLICE_CACHE_MAX_BYTES" {
		limitLabel = limitSource
	}
	w := app.Stdout()
	fmt.Fprintf(w, "cache: %s\nobjects: %d (%s)\n", cacheRoot, scan.Objects, humanBytes(scan.Bytes))
	if scan.Packs > 0 {
		fmt.Fprintf(w, "packs: %d (%s)\n", scan.Packs, humanBytes(scan.PackBytes))
	}
	if scan.OldestAccess != nil {
		fmt.Fprintf(w, "oldest access: %s\n", scan.OldestAccess.Format(time.RFC3339))
	}
	if scan.NewestAccess != nil {
		fmt.Fprintf(w, "newest access: %s\n", scan.NewestAccess.Format(time.RFC3339))
	}
	if aux.SnapshotsCount > 0 {
		fmt.Fprintf(w, "snapshots: %d (%s)\n", aux.SnapshotsCount, humanBytes(aux.SnapshotsBytes))
	}
	if aux.TreesCount > 0 {
		fmt.Fprintf(w, "cow trees: %d (APFS templates; shares object blocks)\n", aux.TreesCount)
	}
	if aux.ListingsBytes > 0 {
		fmt.Fprintf(w, "listings: %s\n", humanBytes(aux.ListingsBytes))
	}
	if aux.CheckCacheBytes > 0 {
		fmt.Fprintf(w, "check-cache: %s\n", humanBytes(aux.CheckCacheBytes))
	}
	fmt.Fprintf(w, "total: %s\n", humanBytes(totalBytes))
	fmt.Fprintf(w, "limit: %s (%s)\npinned: %d (sync conflicts and active lazyfs refs; never pruned)\n", maxStr, limitLabel, len(pins))
	return nil
}
