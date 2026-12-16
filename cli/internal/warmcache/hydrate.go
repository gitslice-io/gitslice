package warmcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/contracts/edgeclient"
	"gitslice.io/gitslice/contracts/grpccomp"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	defaultHydrateWorkers       = 16
	defaultStreamFallbackWorker = 32
	hydrateBatchMaxBlobs        = 128
	hydrateBatchMaxBytes        = 4 << 20
)

// Clients bundles the RPC clients, optional edge HTTP read client, and local
// shared object cache used to hydrate and upload warm build-cache snapshots.
type Clients struct {
	Cache       corev1.CacheServiceClient
	Blob        corev1.BlobServiceClient
	ObjectCache *clientcache.ObjectCache
	Edge        *edgeclient.Client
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
// and safely materializes its files (reassembling FastCDC chunked entries when
// needed), directories, confined relative symlinks, and preserved mtimes into
// mount_path. A cache miss returns Hit=false with a nil error.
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

	var resolved *corev1.ResolveCacheResponse
	err = retryTransient(ctx, defaultRPCMaxAttempts, func() error {
		var rpcErr error
		resolved, rpcErr = clients.Cache.ResolveCache(ctx, &corev1.ResolveCacheRequest{
			Slice:        sliceRef,
			MountName:    mount.Name,
			Key:          key,
			FallbackKeys: fallbacks,
			Scope:        normScope,
		})
		return rpcErr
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

	var edgeDisabled atomic.Bool
	edgeAvailable := func() bool {
		return clients.Edge != nil && !edgeDisabled.Load()
	}
	noteEdgeError := func(err error) {
		if transfer.ShouldDisableEdge(err) {
			edgeDisabled.Store(true)
			transfer.MarkEdgeUnavailable(clients.Edge)
		}
	}

	manifestBytes, _, err := fetchVerifiedBlobBytesWithEdge(
		ctx,
		clients.Edge,
		edgeAvailable,
		noteEdgeError,
		clients.Blob,
		clients.ObjectCache,
		sliceRef,
		snap.GetRootTreeId(),
		cachecfg.MaxSnapshotManifestBytes,
	)
	if err != nil {
		return res, fmt.Errorf("fetch cache manifest %s: %w", snap.GetRootTreeId(), err)
	}
	manifest, err := cachecfg.DecodeSnapshotManifest(manifestBytes)
	if err != nil {
		return res, fmt.Errorf("invalid cache manifest %s: %w", snap.GetRootTreeId(), err)
	}

	// Partition unique files into local-cache hits vs remote downloads (raw blobs or FastCDC chunks).
	type blobDownload struct {
		hash string
		size int64
	}
	var cacheHits atomic.Int64
	var cacheMisses atomic.Int64
	var memBlobsMu sync.Mutex
	memBlobs := map[string][]byte{}

	seenFileHashes := map[string]struct{}{}
	seenDownloadHashes := map[string]struct{}{}
	var missingDownloads []blobDownload

	for _, entry := range manifest.Entries {
		if entry.Kind != cachecfg.SnapshotEntryFile {
			continue
		}
		if _, dup := seenFileHashes[entry.ContentHash]; dup {
			continue
		}
		seenFileHashes[entry.ContentHash] = struct{}{}

		if clients.ObjectCache != nil && hasCachedBlobWithSize(clients.ObjectCache, entry.ContentHash, entry.Size) {
			cacheHits.Add(1)
			continue
		}

		if len(entry.Chunks) > 0 {
			allChunksCached := clients.ObjectCache != nil
			for _, ch := range entry.Chunks {
				if clients.ObjectCache != nil && hasCachedBlobWithSize(clients.ObjectCache, ch.ContentHash, ch.Size) {
					continue
				}
				allChunksCached = false
				if _, dup := seenDownloadHashes[ch.ContentHash]; dup {
					continue
				}
				seenDownloadHashes[ch.ContentHash] = struct{}{}
				missingDownloads = append(missingDownloads, blobDownload{
					hash: ch.ContentHash,
					size: ch.Size,
				})
			}
			if allChunksCached {
				cacheHits.Add(1)
			} else {
				cacheMisses.Add(1)
			}
			continue
		}

		if _, dup := seenDownloadHashes[entry.ContentHash]; !dup {
			seenDownloadHashes[entry.ContentHash] = struct{}{}
			missingDownloads = append(missingDownloads, blobDownload{
				hash: entry.ContentHash,
				size: entry.Size,
			})
		}
		cacheMisses.Add(1)
	}

	workers := opts.Workers
	if workers <= 0 {
		workers = defaultHydrateWorkers
	}

	// Download missing blobs & FastCDC chunks using batched ReadBlobs with
	// automatic high-concurrency ReadBlobStream fallback on older servers.
	if len(missingDownloads) > 0 {
		var batchable []blobDownload
		var streamOnly []blobDownload
		for _, dl := range missingDownloads {
			if dl.size > 0 && dl.size <= transfer.StreamThresholdBytes {
				batchable = append(batchable, dl)
			} else if dl.size == 0 {
				batchable = append(batchable, dl)
			} else {
				streamOnly = append(streamOnly, dl)
			}
		}

		var batches [][]blobDownload
		var cur []blobDownload
		var curBytes int64
		for _, dl := range batchable {
			if len(cur) > 0 && (len(cur) >= hydrateBatchMaxBlobs || curBytes+dl.size > hydrateBatchMaxBytes) {
				batches = append(batches, cur)
				cur, curBytes = nil, 0
			}
			cur = append(cur, dl)
			curBytes += dl.size
		}
		if len(cur) > 0 {
			batches = append(batches, cur)
		}

		storeDownloadedBytes := func(hash string, data []byte) error {
			if got := objectid.RawContentHash(data); got != hash {
				return fmt.Errorf("blob integrity mismatch: expected %s, got %s", hash, got)
			}
			if clients.ObjectCache != nil {
				if _, err := clients.ObjectCache.PutBytes(data); err != nil {
					return fmt.Errorf("cache blob %s: %w", hash, err)
				}
				return nil
			}
			memBlobsMu.Lock()
			memBlobs[hash] = data
			memBlobsMu.Unlock()
			return nil
		}

		fetchSingleStream := func(fetchCtx context.Context, hash string) error {
			if clients.ObjectCache != nil {
				return retryTransient(fetchCtx, defaultRPCMaxAttempts, func() error {
					return streamBlobToCache(fetchCtx, clients.Blob, clients.ObjectCache, sliceRef, hash)
				})
			}
			data, _, err := fetchVerifiedBlobBytes(fetchCtx, clients.Blob, nil, sliceRef, hash, 0)
			if err != nil {
				return err
			}
			memBlobsMu.Lock()
			memBlobs[hash] = data
			memBlobsMu.Unlock()
			return nil
		}

		type fallbackItem struct {
			hash      string
			size      int64
			triedEdge bool
		}
		var readBlobsUnsupported atomic.Bool
		var fallbackMu sync.Mutex
		var fallbackItems []fallbackItem

		if len(batches) > 0 {
			batchGroup, batchCtx := errgroup.WithContext(ctx)
			batchGroup.SetLimit(workers)
			for _, batch := range batches {
				batch := batch
				batchGroup.Go(func() error {
					hashes := make([]string, len(batch))
					for i, item := range batch {
						hashes[i] = item.hash
					}

					triedEdge := false
					if edgeAvailable() {
						edgeHashes := make([]string, 0, len(hashes))
						nonEdge := make([]string, 0)
						for _, h := range hashes {
							if transfer.IsValidEdgeObjectID(h) {
								edgeHashes = append(edgeHashes, h)
							} else {
								nonEdge = append(nonEdge, h)
							}
						}
						if len(edgeHashes) > 0 {
							triedEdge = true
							found, _, edgeErr := clients.Edge.GetBlobsBatch(batchCtx, edgeHashes)
							if edgeErr != nil {
								if errors.Is(edgeErr, context.Canceled) {
									return edgeErr
								}
								noteEdgeError(edgeErr)
							} else {
								remaining := nonEdge
								for _, h := range edgeHashes {
									if data, ok := found[h]; ok {
										if err := storeDownloadedBytes(h, data); err != nil {
											return err
										}
									} else {
										remaining = append(remaining, h)
									}
								}
								hashes = remaining
								if len(hashes) == 0 {
									return nil
								}
							}
						}
					}

					if readBlobsUnsupported.Load() {
						fallbackMu.Lock()
						for _, h := range hashes {
							fallbackItems = append(fallbackItems, fallbackItem{hash: h, triedEdge: triedEdge})
						}
						fallbackMu.Unlock()
						return nil
					}
					var resp *corev1.ReadBlobsResponse
					err := retryTransient(batchCtx, defaultRPCMaxAttempts, func() error {
						var rpcErr error
						resp, rpcErr = clients.Blob.ReadBlobs(batchCtx, &corev1.ReadBlobsRequest{
							Slice:         sliceRef,
							ContentHashes: hashes,
						}, grpc.UseCompressor(grpccomp.ZstdName))
						return rpcErr
					})
					if err != nil {
						if grpcstatus.Code(err) == codes.Unimplemented || grpcstatus.Code(err) == codes.ResourceExhausted {
							if grpcstatus.Code(err) == codes.Unimplemented {
								readBlobsUnsupported.Store(true)
							}
							fallbackMu.Lock()
							for _, h := range hashes {
								fallbackItems = append(fallbackItems, fallbackItem{hash: h, triedEdge: triedEdge})
							}
							fallbackMu.Unlock()
							return nil
						}
						return err
					}
					returned := make(map[string]struct{}, len(resp.GetBlobs()))
					for _, entry := range resp.GetBlobs() {
						if err := storeDownloadedBytes(entry.GetContentHash(), entry.GetData()); err != nil {
							return err
						}
						returned[entry.GetContentHash()] = struct{}{}
					}
					for _, h := range hashes {
						if _, ok := returned[h]; !ok {
							return fmt.Errorf("blob %s not found in ReadBlobs response", h)
						}
					}
					return nil
				})
			}
			if err := batchGroup.Wait(); err != nil {
				return res, err
			}
		}

		for _, item := range streamOnly {
			fallbackItems = append(fallbackItems, fallbackItem{
				hash:      item.hash,
				size:      item.size,
				triedEdge: false,
			})
		}

		if len(fallbackItems) > 0 {
			streamWorkers := max(workers, defaultStreamFallbackWorker)
			streamGroup, streamCtx := errgroup.WithContext(ctx)
			streamGroup.SetLimit(streamWorkers)
			for _, item := range fallbackItems {
				item := item
				streamGroup.Go(func() error {
					if !item.triedEdge && edgeAvailable() && transfer.IsValidEdgeObjectID(item.hash) && item.size <= transfer.MaxEdgeBlobBytes {
						data, edgeErr := clients.Edge.GetBlob(streamCtx, item.hash)
						if edgeErr == nil {
							return storeDownloadedBytes(item.hash, data)
						}
						if errors.Is(edgeErr, context.Canceled) {
							return edgeErr
						}
						noteEdgeError(edgeErr)
					}
					return fetchSingleStream(streamCtx, item.hash)
				})
			}
			if err := streamGroup.Wait(); err != nil {
				return res, err
			}
		}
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

	openChunk := func(hash string) (io.ReadCloser, error) {
		if clients.ObjectCache != nil {
			return clients.ObjectCache.Open(hash)
		}
		memBlobsMu.Lock()
		part, ok := memBlobs[hash]
		memBlobsMu.Unlock()
		if !ok {
			return nil, fmt.Errorf("missing chunk %s", hash)
		}
		return io.NopCloser(bytes.NewReader(part)), nil
	}

	nowNs := time.Now().UTC().UnixNano()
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
			var writtenPath string
			if clients.ObjectCache != nil && hasCachedBlobWithSize(clients.ObjectCache, entry.ContentHash, entry.Size) {
				cachePath, err := clients.ObjectCache.Path(entry.ContentHash)
				if err != nil {
					return err
				}
				dstPath, info, cloned, err := writer.CloneFromFile(entry.Path, mode, cachePath)
				if err != nil {
					return fmt.Errorf("materialize %q: %w", entry.Path, err)
				}
				writtenPath = dstPath
				if cloned {
					cowClones.Add(1)
				}
				if info != nil {
					bytesHydrated.Add(info.Size())
				} else {
					bytesHydrated.Add(entry.Size)
				}
			} else if len(entry.Chunks) > 1 {
				// Stream chunked files directly from chunks into mountDir via
				// ConfinedWriter without writing a second reassembled blob into ObjectCache.
				cr := newVerifyingChunkReader(entry.Path, entry.ContentHash, entry.Chunks, openChunk)
				defer cr.Close()
				dstPath, _, n, err := writer.WriteFromReader(entry.Path, mode, cr)
				if err != nil {
					return fmt.Errorf("materialize chunked %q: %w", entry.Path, err)
				}
				writtenPath = dstPath
				bytesHydrated.Add(n)
			} else if len(entry.Chunks) == 1 {
				chunkHash := entry.Chunks[0].ContentHash
				if clients.ObjectCache != nil && chunkHash == entry.ContentHash && hasCachedBlobWithSize(clients.ObjectCache, chunkHash, entry.Size) {
					cachePath, err := clients.ObjectCache.Path(chunkHash)
					if err != nil {
						return err
					}
					dstPath, info, cloned, err := writer.CloneFromFile(entry.Path, mode, cachePath)
					if err != nil {
						return fmt.Errorf("materialize %q: %w", entry.Path, err)
					}
					writtenPath = dstPath
					if cloned {
						cowClones.Add(1)
					}
					if info != nil {
						bytesHydrated.Add(info.Size())
					} else {
						bytesHydrated.Add(entry.Size)
					}
				} else {
					cr := newVerifyingChunkReader(entry.Path, entry.ContentHash, entry.Chunks, openChunk)
					defer cr.Close()
					dstPath, _, n, err := writer.WriteFromReader(entry.Path, mode, cr)
					if err != nil {
						return fmt.Errorf("materialize chunked %q: %w", entry.Path, err)
					}
					writtenPath = dstPath
					bytesHydrated.Add(n)
				}
			} else if clients.ObjectCache != nil {
				cachePath, err := clients.ObjectCache.Path(entry.ContentHash)
				if err != nil {
					return err
				}
				dstPath, info, cloned, err := writer.CloneFromFile(entry.Path, mode, cachePath)
				if err != nil {
					return fmt.Errorf("materialize %q: %w", entry.Path, err)
				}
				writtenPath = dstPath
				if cloned {
					cowClones.Add(1)
				}
				if info != nil {
					bytesHydrated.Add(info.Size())
				} else {
					bytesHydrated.Add(entry.Size)
				}
			} else {
				memBlobsMu.Lock()
				data := memBlobs[entry.ContentHash]
				memBlobsMu.Unlock()
				dstPath, _, n, err := writer.WriteFromReader(entry.Path, mode, bytes.NewReader(data))
				if err != nil {
					return fmt.Errorf("write %q: %w", entry.Path, err)
				}
				writtenPath = dstPath
				bytesHydrated.Add(n)
			}
			if entry.MtimeUnixNano > 0 && writtenPath != "" {
				tsNs := entry.MtimeUnixNano
				if tsNs > nowNs {
					tsNs = nowNs
				}
				mt := time.Unix(0, tsNs)
				_ = os.Chtimes(writtenPath, mt, mt)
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

func hasCachedBlobWithSize(cache *clientcache.ObjectCache, contentHash string, expectedSize int64) bool {
	if cache == nil || !cache.Exists(contentHash) {
		return false
	}
	p, err := cache.Path(contentHash)
	if err != nil {
		return false
	}
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if expectedSize >= 0 && info.Size() != expectedSize {
		return false
	}
	return true
}

func fetchVerifiedBlobBytesWithEdge(
	ctx context.Context,
	edge *edgeclient.Client,
	edgeAvailable func() bool,
	noteEdgeError func(error),
	blobClient corev1.BlobServiceClient,
	cache *clientcache.ObjectCache,
	sliceRef *corev1.SliceRef,
	contentHash string,
	maxBytes int64,
) ([]byte, bool, error) {
	if cache != nil && cache.Exists(contentHash) {
		data, err := cache.Read(contentHash)
		if err == nil && objectid.RawContentHash(data) == contentHash {
			if maxBytes > 0 && int64(len(data)) > maxBytes {
				return nil, true, fmt.Errorf("blob %s exceeds limit of %d bytes", contentHash, maxBytes)
			}
			return data, true, nil
		}
	}
	if edge != nil && (edgeAvailable == nil || edgeAvailable()) && transfer.IsValidEdgeObjectID(contentHash) {
		data, err := edge.GetBlob(ctx, contentHash)
		if err == nil {
			if maxBytes > 0 && int64(len(data)) > maxBytes {
				return nil, false, fmt.Errorf("blob %s exceeds limit of %d bytes", contentHash, maxBytes)
			}
			if got := objectid.RawContentHash(data); got != contentHash {
				return nil, false, fmt.Errorf("blob integrity mismatch: expected %s, got %s", contentHash, got)
			}
			if cache != nil {
				_, _ = cache.PutBytes(data)
			}
			return data, false, nil
		}
		if errors.Is(err, context.Canceled) {
			return nil, false, err
		}
		if noteEdgeError != nil {
			noteEdgeError(err)
		}
	}
	return fetchVerifiedBlobBytes(ctx, blobClient, cache, sliceRef, contentHash, maxBytes)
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
	var data []byte
	err := retryTransient(ctx, defaultRPCMaxAttempts, func() error {
		stream, err := blobClient.ReadBlobStream(ctx, &corev1.ReadBlobStreamRequest{
			Slice:       sliceRef,
			ContentHash: contentHash,
		})
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		h := objectid.NewBlobHasher()
		for {
			chunk, recvErr := stream.Recv()
			if recvErr == io.EOF {
				break
			}
			if recvErr != nil {
				return recvErr
			}
			part := chunk.GetData()
			if maxBytes > 0 && int64(buf.Len()+len(part)) > maxBytes {
				return fmt.Errorf("blob %s exceeds limit of %d bytes", contentHash, maxBytes)
			}
			_, _ = buf.Write(part)
			_, _ = h.Write(part)
		}
		if got := h.RawContentHash(); got != contentHash {
			return fmt.Errorf("blob integrity mismatch: expected %s, got %s", contentHash, got)
		}
		data = buf.Bytes()
		return nil
	})
	if err != nil {
		return nil, false, err
	}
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

// verifyingChunkReader streams a file's FastCDC chunks sequentially while
// verifying each chunk's byte length and the full reassembled file's SHA-256
// content hash before reporting io.EOF.
type verifyingChunkReader struct {
	filePath     string
	expectedHash string
	chunks       []cachecfg.SnapshotManifestChunk
	openChunk    func(hash string) (io.ReadCloser, error)

	idx     int
	cur     io.ReadCloser
	curRead int64
	hasher  *objectid.BlobHasher
	done    bool
}

func newVerifyingChunkReader(
	filePath, expectedHash string,
	chunks []cachecfg.SnapshotManifestChunk,
	openChunk func(hash string) (io.ReadCloser, error),
) *verifyingChunkReader {
	return &verifyingChunkReader{
		filePath:     filePath,
		expectedHash: expectedHash,
		chunks:       chunks,
		openChunk:    openChunk,
		hasher:       objectid.NewBlobHasher(),
	}
}

func (r *verifyingChunkReader) Close() error {
	if r.cur != nil {
		err := r.cur.Close()
		r.cur = nil
		return err
	}
	return nil
}

func (r *verifyingChunkReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	for {
		if r.cur == nil {
			if r.idx >= len(r.chunks) {
				r.done = true
				if got := r.hasher.RawContentHash(); got != r.expectedHash {
					return 0, fmt.Errorf("reassembled %q integrity mismatch: expected %s, got %s", r.filePath, r.expectedHash, got)
				}
				return 0, io.EOF
			}
			rc, err := r.openChunk(r.chunks[r.idx].ContentHash)
			if err != nil {
				return 0, fmt.Errorf("open chunk %s for %q: %w", r.chunks[r.idx].ContentHash, r.filePath, err)
			}
			r.cur = rc
			r.curRead = 0
		}
		n, err := r.cur.Read(p)
		if n > 0 {
			_, _ = r.hasher.Write(p[:n])
			r.curRead += int64(n)
		}
		if err == io.EOF {
			expectedSize := r.chunks[r.idx].Size
			chunkHash := r.chunks[r.idx].ContentHash
			_ = r.cur.Close()
			r.cur = nil
			if r.curRead != expectedSize {
				return n, fmt.Errorf("chunk %s size mismatch for %q: got %d want %d", chunkHash, r.filePath, r.curRead, expectedSize)
			}
			r.idx++
			if n > 0 {
				return n, nil
			}
			continue
		}
		if err != nil {
			_ = r.cur.Close()
			r.cur = nil
			return n, err
		}
		if n > 0 {
			return n, nil
		}
	}
}
