package warmcache

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
)

const defaultHydrateWorkers = 8

// Clients bundles the RPC clients and local shared object cache used to
// hydrate and upload warm build-cache snapshots.
type Clients struct {
	Cache       corev1.CacheServiceClient
	Blob        corev1.BlobServiceClient
	ObjectCache *clientcache.ObjectCache
}

// MountOptions customizes warm build-cache hydration.
type MountOptions struct {
	OS      string
	Arch    string
	Workers int
}

// MountResult reports the outcome of hydrating one warm build-cache mount.
type MountResult struct {
	MountName             string `json:"mount_name"`
	MountPath             string `json:"mount_path"`
	RelMountPath          string `json:"rel_mount_path"`
	ConfigPath            string `json:"config_path,omitempty"`
	Scope                 string `json:"scope"`
	Key                   string `json:"key"`
	Hit                   bool   `json:"hit"`
	ExactMatch            bool   `json:"exact_match,omitempty"`
	MatchedKey            string `json:"matched_key,omitempty"`
	MatchedFallbackPrefix string `json:"matched_fallback_prefix,omitempty"`
	SnapshotID            string `json:"snapshot_id,omitempty"`
	RootTreeID            string `json:"root_tree_id,omitempty"`
	FilesHydrated         int    `json:"files_hydrated"`
	CacheHits             int    `json:"cache_hits"`
	CacheMisses           int    `json:"cache_misses"`
	CowClones             int    `json:"cow_clones,omitempty"`
	BytesHydrated         int64  `json:"bytes_hydrated"`
	Warning               string `json:"warning,omitempty"`
}

// HydrateMount resolves the best matching warm build-cache snapshot for mount
// and safely materializes its files, directories, and confined relative
// symlinks into mount_path. A cache miss returns Hit=false with a nil error.
func HydrateMount(
	ctx context.Context,
	clients Clients,
	workspaceRoot string,
	loc ConfigLocation,
	mount cachecfg.Mount,
	sliceRef *corev1.SliceRef,
	scope string,
	opts MountOptions,
) (MountResult, error) {
	if clients.Cache == nil || clients.Blob == nil {
		return MountResult{}, fmt.Errorf("cache and blob clients are required")
	}
	if sliceRef == nil || strings.TrimSpace(sliceRef.GetAccount()) == "" || strings.TrimSpace(sliceRef.GetSlice()) == "" {
		return MountResult{}, fmt.Errorf("slice reference is required")
	}
	normScope, err := ResolveScope(scope, "")
	if err != nil {
		return MountResult{}, err
	}
	mountDir, err := ConfinedMountDir(workspaceRoot, loc, mount)
	if err != nil {
		return MountResult{}, err
	}
	key, fallbacks, err := ExpandMountKeys(workspaceRoot, loc.BaseDir, mount, opts.OS, opts.Arch)
	if err != nil {
		return MountResult{}, err
	}

	res := MountResult{
		MountName:    mount.Name,
		MountPath:    mount.MountPath,
		RelMountPath: RelMountPath(loc, mount),
		ConfigPath:   loc.ConfigPath,
		Scope:        normScope,
		Key:          key,
	}

	resolved, err := clients.Cache.ResolveCache(ctx, &corev1.ResolveCacheRequest{
		Slice:        sliceRef,
		MountName:    mount.Name,
		Key:          key,
		FallbackKeys: fallbacks,
		Scope:        normScope,
	})
	if err != nil {
		return res, err
	}
	if !resolved.GetHit() || resolved.GetSnapshot() == nil {
		return res, nil
	}

	snap := resolved.GetSnapshot()
	res.Hit = true
	res.ExactMatch = resolved.GetExactMatch()
	res.MatchedKey = resolved.GetMatchedKey()
	res.MatchedFallbackPrefix = resolved.GetMatchedFallbackPrefix()
	res.SnapshotID = snap.GetId()
	res.RootTreeID = snap.GetRootTreeId()

	manifestBytes, _, err := fetchVerifiedBlobBytes(ctx, clients.Blob, clients.ObjectCache, sliceRef, snap.GetRootTreeId(), cachecfg.MaxSnapshotManifestBytes)
	if err != nil {
		return res, fmt.Errorf("fetch cache manifest %s: %w", snap.GetRootTreeId(), err)
	}
	manifest, err := cachecfg.DecodeSnapshotManifest(manifestBytes)
	if err != nil {
		return res, fmt.Errorf("invalid cache manifest %s: %w", snap.GetRootTreeId(), err)
	}

	// Collect unique file content hashes to download into ObjectCache (or memory when cache is nil).
	uniqueHashes := make([]string, 0)
	seenHashes := map[string]struct{}{}
	for _, entry := range manifest.Entries {
		if entry.Kind != cachecfg.SnapshotEntryFile {
			continue
		}
		if _, dup := seenHashes[entry.ContentHash]; dup {
			continue
		}
		seenHashes[entry.ContentHash] = struct{}{}
		uniqueHashes = append(uniqueHashes, entry.ContentHash)
	}

	workers := opts.Workers
	if workers <= 0 {
		workers = defaultHydrateWorkers
	}

	var cacheHits atomic.Int64
	var cacheMisses atomic.Int64
	var memBlobsMu sync.Mutex
	memBlobs := map[string][]byte{}

	fetchGroup, fetchCtx := errgroup.WithContext(ctx)
	fetchGroup.SetLimit(workers)
	for _, hash := range uniqueHashes {
		hash := hash
		fetchGroup.Go(func() error {
			if clients.ObjectCache != nil {
				if verified, ok := hasVerifiedCachedBlob(clients.ObjectCache, hash); ok && verified {
					cacheHits.Add(1)
					return nil
				}
				if err := streamBlobToCache(fetchCtx, clients.Blob, clients.ObjectCache, sliceRef, hash); err != nil {
					return err
				}
				cacheMisses.Add(1)
				return nil
			}
			data, _, err := fetchVerifiedBlobBytes(fetchCtx, clients.Blob, nil, sliceRef, hash, 0)
			if err != nil {
				return err
			}
			cacheMisses.Add(1)
			memBlobsMu.Lock()
			memBlobs[hash] = data
			memBlobsMu.Unlock()
			return nil
		})
	}
	if err := fetchGroup.Wait(); err != nil {
		return res, err
	}

	// Ensure mountDir exists with confined ancestor checks before opening ConfinedWriter.
	// Resolve workspaceRoot through Abs + EvalSymlinks to match ConfinedMountDir
	// (critical on macOS where /var -> /private/var and for symlinked/relative workspace roots).
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return res, err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		realRoot = absRoot
	}
	relMountFromRoot, err := filepath.Rel(realRoot, mountDir)
	if err != nil {
		return res, err
	}
	if _, err := workspace.EnsureConfinedDir(realRoot, filepath.ToSlash(relMountFromRoot)); err != nil {
		return res, fmt.Errorf("prepare mount directory %q: %w", mount.MountPath, err)
	}

	writer, err := workspace.NewConfinedWriter(mountDir)
	if err != nil {
		return res, fmt.Errorf("open confined mount writer %q: %w", mount.MountPath, err)
	}
	defer writer.Close()

	// Remove stale files/symlinks/dirs not present in the target manifest so
	// builds never observe leftover artifacts from a previous snapshot.
	keepPaths := make(map[string]struct{}, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		keepPaths[entry.Path] = struct{}{}
		for dir := filepath.ToSlash(filepath.Dir(filepath.FromSlash(entry.Path))); dir != "." && dir != "" && dir != "/"; dir = filepath.ToSlash(filepath.Dir(filepath.FromSlash(dir))) {
			keepPaths[dir] = struct{}{}
		}
	}
	if err := removeStaleMountEntries(mountDir, keepPaths); err != nil {
		return res, fmt.Errorf("clean stale entries in %q: %w", mount.MountPath, err)
	}

	// Materialize directories first, then regular files, then confined relative symlinks.
	var files []cachecfg.SnapshotManifestEntry
	var symlinks []cachecfg.SnapshotManifestEntry
	for _, entry := range manifest.Entries {
		switch entry.Kind {
		case cachecfg.SnapshotEntryDir:
			if _, err := writer.EnsureDir(entry.Path); err != nil {
				return res, fmt.Errorf("create dir %q: %w", entry.Path, err)
			}
		case cachecfg.SnapshotEntryFile:
			files = append(files, entry)
		case cachecfg.SnapshotEntrySymlink:
			symlinks = append(symlinks, entry)
		}
	}

	var cowClones atomic.Int64
	var bytesHydrated atomic.Int64
	writeGroup, writeCtx := errgroup.WithContext(ctx)
	writeGroup.SetLimit(workers)
	for _, entry := range files {
		entry := entry
		writeGroup.Go(func() error {
			if err := writeCtx.Err(); err != nil {
				return err
			}
			mode := entry.Mode
			if mode == 0 {
				mode = 0o644
			}
			if clients.ObjectCache != nil {
				cachePath, err := clients.ObjectCache.Path(entry.ContentHash)
				if err != nil {
					return err
				}
				_, info, cloned, err := writer.CloneFromFile(entry.Path, mode, cachePath)
				if err != nil {
					return fmt.Errorf("materialize %q: %w", entry.Path, err)
				}
				if cloned {
					cowClones.Add(1)
				}
				if info != nil {
					bytesHydrated.Add(info.Size())
				} else {
					bytesHydrated.Add(entry.Size)
				}
				return nil
			}
			data := memBlobs[entry.ContentHash]
			if _, _, n, err := writer.WriteFromReader(entry.Path, mode, bytes.NewReader(data)); err != nil {
				return fmt.Errorf("write %q: %w", entry.Path, err)
			} else {
				bytesHydrated.Add(n)
			}
			return nil
		})
	}
	if err := writeGroup.Wait(); err != nil {
		return res, err
	}

	for _, entry := range symlinks {
		if err := materializeConfinedSymlink(mountDir, writer, entry.Path, entry.LinkTarget); err != nil {
			return res, err
		}
	}

	res.FilesHydrated = len(files) + len(symlinks)
	res.CacheHits = int(cacheHits.Load())
	res.CacheMisses = int(cacheMisses.Load())
	res.CowClones = int(cowClones.Load())
	res.BytesHydrated = bytesHydrated.Load()
	return res, nil
}

func materializeConfinedSymlink(mountDir string, writer *workspace.ConfinedWriter, relPath, linkTarget string) error {
	if err := cachecfg.ValidateManifestSymlinkTarget(relPath, linkTarget); err != nil {
		return fmt.Errorf("unsafe symlink %q -> %q: %w", relPath, linkTarget, err)
	}
	parent := filepath.ToSlash(filepath.Dir(filepath.FromSlash(relPath)))
	if parent != "." && parent != "" {
		if _, err := writer.EnsureDir(parent); err != nil {
			return fmt.Errorf("ensure parent dir for symlink %q: %w", relPath, err)
		}
	}
	absTarget := filepath.Join(mountDir, filepath.FromSlash(relPath))
	if !workspace.IsSafeRelativeSymlink(mountDir, absTarget, linkTarget) {
		return fmt.Errorf("symlink %q -> %q escapes cache mount %q", relPath, linkTarget, mountDir)
	}
	if err := os.Remove(absTarget); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("replace existing path %q for symlink: %w", relPath, err)
	}
	if err := os.Symlink(filepath.FromSlash(linkTarget), absTarget); err != nil {
		return fmt.Errorf("create symlink %q -> %q: %w", relPath, linkTarget, err)
	}
	return nil
}

func removeStaleMountEntries(mountDir string, keep map[string]struct{}) error {
	var paths []string
	err := filepath.WalkDir(mountDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if p == mountDir {
			return nil
		}
		rel, err := filepath.Rel(mountDir, p)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if _, ok := keep[slashRel]; !ok {
			paths = append(paths, p)
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Remove deepest first for determinism.
	sort.Slice(paths, func(i, j int) bool {
		return len(paths[i]) > len(paths[j])
	})
	for _, p := range paths {
		if err := os.RemoveAll(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func hasVerifiedCachedBlob(cache *clientcache.ObjectCache, contentHash string) (bool, bool) {
	if cache == nil || !cache.Exists(contentHash) {
		return false, false
	}
	f, err := cache.Open(contentHash)
	if err != nil {
		return false, false
	}
	defer f.Close()
	h := objectid.NewBlobHasher()
	if _, err := io.Copy(h, f); err != nil {
		return false, false
	}
	if h.RawContentHash() != contentHash {
		return false, false
	}
	return true, true
}

func fetchVerifiedBlobBytes(ctx context.Context, blobClient corev1.BlobServiceClient, cache *clientcache.ObjectCache, sliceRef *corev1.SliceRef, contentHash string, maxBytes int64) ([]byte, bool, error) {
	if cache != nil && cache.Exists(contentHash) {
		data, err := cache.Read(contentHash)
		if err == nil && objectid.RawContentHash(data) == contentHash {
			if maxBytes > 0 && int64(len(data)) > maxBytes {
				return nil, true, fmt.Errorf("blob %s exceeds limit of %d bytes", contentHash, maxBytes)
			}
			return data, true, nil
		}
	}
	stream, err := blobClient.ReadBlobStream(ctx, &corev1.ReadBlobStreamRequest{
		Slice:       sliceRef,
		ContentHash: contentHash,
	})
	if err != nil {
		return nil, false, err
	}
	var buf bytes.Buffer
	h := objectid.NewBlobHasher()
	for {
		chunk, recvErr := stream.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			return nil, false, recvErr
		}
		data := chunk.GetData()
		if maxBytes > 0 && int64(buf.Len()+len(data)) > maxBytes {
			return nil, false, fmt.Errorf("blob %s exceeds limit of %d bytes", contentHash, maxBytes)
		}
		_, _ = buf.Write(data)
		_, _ = h.Write(data)
	}
	if got := h.RawContentHash(); got != contentHash {
		return nil, false, fmt.Errorf("blob integrity mismatch: expected %s, got %s", contentHash, got)
	}
	data := buf.Bytes()
	if cache != nil {
		_, _ = cache.PutBytes(data)
	}
	return data, false, nil
}

func streamBlobToCache(ctx context.Context, blobClient corev1.BlobServiceClient, cache *clientcache.ObjectCache, sliceRef *corev1.SliceRef, contentHash string) error {
	stream, err := blobClient.ReadBlobStream(ctx, &corev1.ReadBlobStreamRequest{
		Slice:       sliceRef,
		ContentHash: contentHash,
	})
	if err != nil {
		return fmt.Errorf("read blob %s: %w", contentHash, err)
	}
	pr, pw := io.Pipe()
	var recvErr error
	go func() {
		defer pw.Close()
		for {
			chunk, err := stream.Recv()
			if err == io.EOF {
				return
			}
			if err != nil {
				recvErr = err
				_ = pw.CloseWithError(err)
				return
			}
			if data := chunk.GetData(); len(data) > 0 {
				if _, werr := pw.Write(data); werr != nil {
					return
				}
			}
		}
	}()
	obj, err := cache.PutReader(pr)
	_ = pr.Close()
	if recvErr != nil {
		return fmt.Errorf("stream blob %s: %w", contentHash, recvErr)
	}
	if err != nil {
		return fmt.Errorf("cache blob %s: %w", contentHash, err)
	}
	if obj.ContentHash != contentHash {
		return fmt.Errorf("blob integrity mismatch: expected %s, got %s", contentHash, obj.ContentHash)
	}
	return nil
}
