//go:build darwin

package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// TryCloneCachedTree clones a cached full-slice directory template from
// <cacheRoot>/trees/v1/<key>/ into wsRoot using APFS directory-level
// clonefile(2), along with CoW-cloned .gs/base_snapshot.bin and
// .gs/stat_cache.bin metadata. On miss, EXDEV, or unsupported filesystems, it
// cleans up any partial entries and returns (zero, false, nil) so callers fall
// back transparently to per-file hydration.
func TryCloneCachedTree(cacheRoot, key, wsRoot string) (TreeTemplateMeta, bool, error) {
	if treeCloneDisabled() || cacheRoot == "" || key == "" || wsRoot == "" {
		return TreeTemplateMeta{}, false, nil
	}
	tmplDir := filepath.Join(cacheRoot, "trees", "v1", key)
	readyPath := filepath.Join(tmplDir, "ready.json")
	raw, err := os.ReadFile(readyPath)
	if err != nil {
		return TreeTemplateMeta{}, false, nil
	}
	var meta TreeTemplateMeta
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Version != treeTemplateVersion || meta.FileCount <= 0 {
		return TreeTemplateMeta{}, false, nil
	}
	filesDir := filepath.Join(tmplDir, "files")
	metaDir := filepath.Join(tmplDir, "meta")
	entries, err := os.ReadDir(filesDir)
	if err != nil || len(entries) == 0 {
		return TreeTemplateMeta{}, false, nil
	}
	snapSrc := filepath.Join(metaDir, baseSnapshotBinFile)
	statSrc := filepath.Join(metaDir, statCacheBinFile)
	if _, err := os.Stat(snapSrc); err != nil {
		return TreeTemplateMeta{}, false, nil
	}
	if _, err := os.Stat(statSrc); err != nil {
		return TreeTemplateMeta{}, false, nil
	}

	absRoot, err := filepath.Abs(wsRoot)
	if err != nil {
		return TreeTemplateMeta{}, false, nil
	}
	created := make([]string, 0, len(entries))
	rollback := func() {
		for _, p := range created {
			_ = os.RemoveAll(p)
		}
	}

	for _, entry := range entries {
		name := entry.Name()
		if name == ".gs" || name == "." || name == ".." {
			continue
		}
		src := filepath.Join(filesDir, name)
		dst := filepath.Join(absRoot, name)
		if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
			rollback()
			return TreeTemplateMeta{}, false, nil
		}
		created = append(created, dst)
	}

	gsDir := filepath.Join(absRoot, ".gs")
	if err := os.MkdirAll(gsDir, 0o755); err != nil {
		rollback()
		return TreeTemplateMeta{}, false, nil
	}
	if err := cloneMetadataFile(snapSrc, BaseSnapshotBinPath(absRoot), 0o644); err != nil {
		rollback()
		return TreeTemplateMeta{}, false, nil
	}
	_ = os.Remove(BaseSnapshotJSONPath(absRoot))
	statDst := StatCachePath(absRoot)
	if err := cloneMetadataFile(statSrc, statDst, 0o644); err != nil {
		rollback()
		return TreeTemplateMeta{}, false, nil
	}
	_ = os.Remove(statCacheJSONPath(absRoot))

	// Touch stat_cache.bin to the current time (never in the future) so entries
	// cloned from an earlier template satisfy modTime.Before(writtenAt) without
	// masking subsequent rapid edits.
	now := time.Now()
	_ = os.Chtimes(statDst, now, now)
	// Touch ready.json for LRU cache pruning.
	_ = os.Chtimes(readyPath, now, now)

	return meta, true, nil
}

// SaveCachedTree snapshots a freshly hydrated workspace into
// <cacheRoot>/trees/v1/<key>/ using APFS clonefile(2) (0 extra data blocks) so
// subsequent workspaces at the same (slice, definition, commit) clone in a
// single kernel call per top-level entry. Best-effort: failures are ignored.
func SaveCachedTree(cacheRoot, key, wsRoot string, meta TreeTemplateMeta) {
	if treeCloneDisabled() || cacheRoot == "" || key == "" || wsRoot == "" || meta.FileCount <= 0 {
		return
	}
	treesDir := filepath.Join(cacheRoot, "trees", "v1")
	finalDir := filepath.Join(treesDir, key)
	if _, err := os.Stat(filepath.Join(finalDir, "ready.json")); err == nil {
		return
	}
	if err := os.MkdirAll(treesDir, 0o700); err != nil {
		return
	}
	absRoot, err := filepath.Abs(wsRoot)
	if err != nil {
		return
	}
	snapSrc := BaseSnapshotBinPath(absRoot)
	statSrc := StatCachePath(absRoot)
	if _, err := os.Stat(snapSrc); err != nil {
		return
	}
	if _, err := os.Stat(statSrc); err != nil {
		return
	}
	entries, err := os.ReadDir(absRoot)
	if err != nil || len(entries) == 0 {
		return
	}

	var suffix [8]byte
	_, _ = rand.Read(suffix[:])
	tmpDir := filepath.Join(treesDir, ".tmp-"+hex.EncodeToString(suffix[:]))
	filesDir := filepath.Join(tmpDir, "files")
	metaDir := filepath.Join(tmpDir, "meta")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if err := os.MkdirAll(metaDir, 0o700); err != nil {
		return
	}

	clonedAny := false
	for _, entry := range entries {
		name := entry.Name()
		if name == ".gs" || name == "." || name == ".." {
			continue
		}
		src := filepath.Join(absRoot, name)
		dst := filepath.Join(filesDir, name)
		if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
			return
		}
		clonedAny = true
	}
	if !clonedAny {
		return
	}

	if err := cloneMetadataFile(snapSrc, filepath.Join(metaDir, baseSnapshotBinFile), 0o400); err != nil {
		return
	}
	if err := cloneMetadataFile(statSrc, filepath.Join(metaDir, statCacheBinFile), 0o400); err != nil {
		return
	}

	meta.Version = treeTemplateVersion
	meta.CreatedAtUnixNs = time.Now().UnixNano()
	raw, err := json.Marshal(meta)
	if err != nil {
		return
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "ready.json"), raw, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		// Another process populated finalDir concurrently.
		return
	}
	cleanup = false
}
