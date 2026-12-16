package warmcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/contracts/grpccomp"
	"gitslice.io/gitslice/core/cdc"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	blobStatusBatchSize = 1000
	uploadBatchMaxBlobs = 256
	uploadBatchMaxBytes = 4 << 20
	defaultPushWorkers  = 8
	chunkThresholdBytes = int64(cdc.DefaultThreshold)
)

// PushOptions customizes warm build-cache snapshot capture and upload.
type PushOptions struct {
	OS             string
	Arch           string
	ChangesetID    string
	Trigger        cachecfg.WriteOn
	Force          bool
	BaseRootTreeID string
	AllowMissing   bool
	Workers        int
}

// PushResult reports the outcome of capturing and pushing one warm build-cache mount.
type PushResult struct {
	MountName            string `json:"mount_name"`
	MountPath            string `json:"mount_path"`
	RelMountPath         string `json:"rel_mount_path"`
	ConfigPath           string `json:"config_path,omitempty"`
	Scope                string `json:"scope"`
	Key                  string `json:"key"`
	SnapshotID           string `json:"snapshot_id,omitempty"`
	RootTreeID           string `json:"root_tree_id,omitempty"`
	FileCount            int64  `json:"file_count"`
	TotalBytes           int64  `json:"total_bytes"`
	UploadedBlobs        int    `json:"uploaded_blobs"`
	UploadedBytes        int64  `json:"uploaded_bytes"`
	DeduplicatedBlobs    int    `json:"deduplicated_blobs"`
	ChunkedFiles         int    `json:"chunked_files,omitempty"`
	Skipped              bool   `json:"skipped,omitempty"`
	SkippedReason        string `json:"skipped_reason,omitempty"`
	PrunedExpiredCount   int32  `json:"pruned_expired_count,omitempty"`
	EvictedOverflowCount int32  `json:"evicted_overflow_count,omitempty"`
}

// PushMount captures the local mount_path directory safely, splits large files
// (>= 256 KiB) with FastCDC so sub-file edits deduplicate cleanly and arbitrary
// binaries bypass single-blob upload ceilings, uploads only missing
// content-addressed blobs/chunks plus a deterministic SnapshotManifest blob,
// and commits the resulting warm build-cache snapshot via CacheService.
func PushMount(
	ctx context.Context,
	clients Clients,
	workspaceRoot string,
	loc ConfigLocation,
	mount cachecfg.Mount,
	sliceRef *corev1.SliceRef,
	scope string,
	opts PushOptions,
) (PushResult, error) {
	if clients.Cache == nil || clients.Blob == nil {
		return PushResult{}, fmt.Errorf("cache and blob clients are required")
	}
	if sliceRef == nil || strings.TrimSpace(sliceRef.GetAccount()) == "" || strings.TrimSpace(sliceRef.GetSlice()) == "" {
		return PushResult{}, fmt.Errorf("slice reference is required")
	}
	normScope, err := ResolveScope(scope, opts.ChangesetID)
	if err != nil {
		return PushResult{}, err
	}
	key, _, err := ExpandMountKeys(workspaceRoot, loc.BaseDir, mount, opts.OS, opts.Arch)
	if err != nil {
		return PushResult{}, err
	}

	res := PushResult{
		MountName:    mount.Name,
		MountPath:    mount.MountPath,
		RelMountPath: RelMountPath(loc, mount),
		ConfigPath:   loc.ConfigPath,
		Scope:        normScope,
		Key:          key,
	}

	if opts.Trigger != "" && !opts.Force && !mount.AllowsWriteOn(opts.Trigger) {
		res.Skipped = true
		res.SkippedReason = fmt.Sprintf("write_on does not include %q", opts.Trigger)
		return res, nil
	}

	mountDir, err := ConfinedMountDir(workspaceRoot, loc, mount)
	if err != nil {
		return res, err
	}
	info, err := os.Lstat(mountDir)
	if err != nil {
		if os.IsNotExist(err) && opts.AllowMissing {
			res.Skipped = true
			res.SkippedReason = "mount directory does not exist"
			return res, nil
		}
		return res, fmt.Errorf("stat mount directory %q: %w", mount.MountPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return res, fmt.Errorf("mount_path %q must be a real directory inside the workspace", mount.MountPath)
	}

	captured, err := scanMountDirectory(ctx, mountDir, clients.ObjectCache, opts.Workers)
	if err != nil {
		return res, err
	}
	if len(captured.entries) == 0 && opts.AllowMissing {
		res.Skipped = true
		res.SkippedReason = "mount directory is empty"
		return res, nil
	}

	manifestBytes, err := cachecfg.EncodeSnapshotManifest(cachecfg.SnapshotManifest{
		Entries: captured.entries,
	})
	if err != nil {
		return res, err
	}
	manifestHash := objectid.RawContentHash(manifestBytes)
	res.RootTreeID = manifestHash
	res.FileCount = captured.fileCount
	res.TotalBytes = captured.totalBytes
	res.ChunkedFiles = captured.chunkedFiles

	if opts.BaseRootTreeID != "" && manifestHash == opts.BaseRootTreeID {
		res.Skipped = true
		res.SkippedReason = "unchanged"
		return res, nil
	}

	if clients.ObjectCache != nil {
		_, _ = clients.ObjectCache.PutBytes(manifestBytes)
	}

	// Build upload table (unique file blobs / FastCDC chunks + manifest blob).
	uploadCandidates := make(map[string]localBlobSource, len(captured.blobsByHash)+1)
	allHashes := make([]string, 0, len(captured.blobsByHash)+1)
	for hash, src := range captured.blobsByHash {
		uploadCandidates[hash] = src
		allHashes = append(allHashes, hash)
	}
	if _, exists := uploadCandidates[manifestHash]; !exists {
		uploadCandidates[manifestHash] = localBlobSource{
			size: int64(len(manifestBytes)),
			data: manifestBytes,
		}
		allHashes = append(allHashes, manifestHash)
	}

	missingHashes, err := findMissingBlobs(ctx, clients.Blob, sliceRef, allHashes)
	if err != nil {
		return res, fmt.Errorf("check blob status: %w", err)
	}
	res.DeduplicatedBlobs = len(allHashes) - len(missingHashes)

	uploadedBlobs, uploadedBytes, err := uploadMissingBlobs(ctx, clients.Blob, sliceRef, clients.ObjectCache, missingHashes, uploadCandidates, opts.Workers)
	if err != nil {
		return res, fmt.Errorf("upload cache blobs: %w", err)
	}
	res.UploadedBlobs = uploadedBlobs
	res.UploadedBytes = uploadedBytes

	changesetID := strings.TrimSpace(opts.ChangesetID)
	var commitResp *corev1.CommitCacheSnapshotResponse
	err = retryTransient(ctx, defaultRPCMaxAttempts, func() error {
		var rpcErr error
		commitResp, rpcErr = clients.Cache.CommitCacheSnapshot(ctx, &corev1.CommitCacheSnapshotRequest{
			Slice:            sliceRef,
			MountName:        mount.Name,
			Key:              key,
			Scope:            normScope,
			RootTreeId:       manifestHash,
			TotalBytes:       captured.totalBytes,
			FileCount:        captured.fileCount,
			RetentionSeconds: int64(mount.Retention.Seconds()),
			MaxSnapshots:     int32(mount.MaxSnapshots),
			ChangesetId:      changesetID,
		})
		return rpcErr
	})
	if err != nil {
		return res, err
	}
	if snap := commitResp.GetSnapshot(); snap != nil {
		res.SnapshotID = snap.GetId()
	}
	res.PrunedExpiredCount = commitResp.GetPrunedExpiredCount()
	res.EvictedOverflowCount = commitResp.GetEvictedOverflowCount()
	return res, nil
}

type localBlobSource struct {
	absPath string
	offset  int64
	isSlice bool
	size    int64
	data    []byte
}

type capturedMount struct {
	entries      []cachecfg.SnapshotManifestEntry
	blobsByHash  map[string]localBlobSource
	fileCount    int64
	totalBytes   int64
	chunkedFiles int
}

type pendingRegularFile struct {
	absPath       string
	slashRel      string
	perm          uint32
	size          int64
	mtimeUnixNano int64
	ino           uint64
	ctimeUnixNano int64
}

func scanMountDirectory(ctx context.Context, mountDir string, objCache *clientcache.ObjectCache, workers int) (capturedMount, error) {
	out := capturedMount{
		blobsByHash: map[string]localBlobSource{},
	}
	dirHasChild := map[string]bool{}
	var allDirs []struct {
		rel  string
		mode uint32
	}
	var regularFiles []pendingRegularFile

	err := filepath.WalkDir(mountDir, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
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
		if slashRel == ".gs" || slashRel == ".git" || strings.HasPrefix(slashRel, ".gs/") || strings.HasPrefix(slashRel, ".git/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		parent := filepath.ToSlash(filepath.Dir(rel))
		if parent != "." && parent != "" {
			dirHasChild[parent] = true
		}

		info, lerr := os.Lstat(p)
		if lerr != nil {
			return lerr
		}
		mode := info.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			target, rerr := os.Readlink(p)
			if rerr != nil {
				return fmt.Errorf("readlink %q: %w", slashRel, rerr)
			}
			normTarget := filepath.ToSlash(target)
			if !workspace.IsSafeRelativeSymlink(mountDir, p, normTarget) {
				// Skip symlinks pointing outside the cache mount so untrusted or host-bound
				// links can never poison a shared build-cache snapshot.
				return nil
			}
			if err := cachecfg.ValidateManifestSymlinkTarget(slashRel, normTarget); err != nil {
				return nil
			}
			out.entries = append(out.entries, cachecfg.SnapshotManifestEntry{
				Path:       slashRel,
				Kind:       cachecfg.SnapshotEntrySymlink,
				LinkTarget: normTarget,
			})
			out.fileCount++
		case mode.IsDir():
			allDirs = append(allDirs, struct {
				rel  string
				mode uint32
			}{rel: slashRel, mode: uint32(mode.Perm() & 0o777)})
		case mode.IsRegular():
			perm := uint32(mode.Perm() & 0o777)
			if perm == 0 {
				perm = 0o644
			}
			mtimeNs := info.ModTime().UTC().UnixNano()
			if mtimeNs < 0 {
				mtimeNs = 0
			}
			ino, ctimeNs := fileStatIdentity(info)
			regularFiles = append(regularFiles, pendingRegularFile{
				absPath:       p,
				slashRel:      slashRel,
				perm:          perm,
				size:          info.Size(),
				mtimeUnixNano: mtimeNs,
				ino:           ino,
				ctimeUnixNano: ctimeNs,
			})
		default:
			// Skip special files (sockets, FIFOs, device nodes).
			return nil
		}
		return nil
	})
	if err != nil {
		return capturedMount{}, err
	}

	scanWorkers := workers
	if scanWorkers <= 0 {
		scanWorkers = max(runtime.NumCPU()*2, 4)
		if scanWorkers > 16 {
			scanWorkers = 16
		}
	}

	statCachePath := warmCacheStatIndexPath(objCache, mountDir)
	prevStat := loadWarmCacheStatIndex(statCachePath)

	type scannedFile struct {
		entry         cachecfg.SnapshotManifestEntry
		blobs         map[string]localBlobSource
		size          int64
		chunked       bool
		ino           uint64
		ctimeUnixNano int64
	}
	scanned := make([]scannedFile, len(regularFiles))
	chunker := cdc.NewChunker(cdc.Options{})

	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(scanWorkers)
	for i, rf := range regularFiles {
		i, rf := i, rf
		group.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			// Fast path: reuse cached (contentHash, chunks) when (relPath, size, mtimeNS, mode, ino, ctimeNS) match.
			if rf.mtimeUnixNano > 0 {
				if cached, ok := prevStat.Entries[rf.slashRel]; ok &&
					cached.Size == rf.size &&
					cached.MtimeUnixNano == rf.mtimeUnixNano &&
					cached.Mode == rf.perm &&
					cached.Ino == rf.ino &&
					cached.CtimeUnixNano == rf.ctimeUnixNano &&
					cached.ContentHash != "" {
					if rf.size >= chunkThresholdBytes && len(cached.Chunks) > 0 {
						if chunkSources, valid := buildChunkSourcesFromStat(rf.absPath, rf.size, cached.Chunks); valid {
							scanned[i] = scannedFile{
								entry: cachecfg.SnapshotManifestEntry{
									Path:          rf.slashRel,
									Kind:          cachecfg.SnapshotEntryFile,
									ContentHash:   cached.ContentHash,
									Chunks:        append([]cachecfg.SnapshotManifestChunk(nil), cached.Chunks...),
									Mode:          rf.perm,
									Size:          rf.size,
									MtimeUnixNano: rf.mtimeUnixNano,
								},
								blobs:         chunkSources,
								size:          rf.size,
								chunked:       true,
								ino:           rf.ino,
								ctimeUnixNano: rf.ctimeUnixNano,
							}
							return nil
						}
					} else if rf.size < chunkThresholdBytes && len(cached.Chunks) == 0 {
						scanned[i] = scannedFile{
							entry: cachecfg.SnapshotManifestEntry{
								Path:          rf.slashRel,
								Kind:          cachecfg.SnapshotEntryFile,
								ContentHash:   cached.ContentHash,
								Mode:          rf.perm,
								Size:          rf.size,
								MtimeUnixNano: rf.mtimeUnixNano,
							},
							blobs: map[string]localBlobSource{
								cached.ContentHash: {
									absPath: rf.absPath,
									size:    rf.size,
								},
							},
							size:          rf.size,
							ino:           rf.ino,
							ctimeUnixNano: rf.ctimeUnixNano,
						}
						return nil
					}
				}
			}

			if rf.size >= chunkThresholdBytes {
				contentHash, actualSize, chunks, chunkSources, err := chunkLocalFile(rf.absPath, chunker)
				if err != nil {
					return fmt.Errorf("chunk %q: %w", rf.slashRel, err)
				}
				// Skip objCache.PutFile for chunked files (>= 256 KiB): chunks are
				// streamed directly from disk on upload and directly into mountDir
				// on hydration, avoiding 3x read/hash + whole-file cache duplication.
				scanned[i] = scannedFile{
					entry: cachecfg.SnapshotManifestEntry{
						Path:          rf.slashRel,
						Kind:          cachecfg.SnapshotEntryFile,
						ContentHash:   contentHash,
						Chunks:        chunks,
						Mode:          rf.perm,
						Size:          actualSize,
						MtimeUnixNano: rf.mtimeUnixNano,
					},
					blobs:         chunkSources,
					size:          actualSize,
					chunked:       true,
					ino:           rf.ino,
					ctimeUnixNano: rf.ctimeUnixNano,
				}
				return nil
			}

			var contentHash string
			var size int64
			if objCache != nil {
				obj, putErr := objCache.PutFile(rf.absPath)
				if putErr != nil {
					return fmt.Errorf("hash/cache %q: %w", rf.slashRel, putErr)
				}
				contentHash = obj.ContentHash
				size = obj.Size
			} else {
				var hashErr error
				contentHash, size, hashErr = hashLocalFile(rf.absPath)
				if hashErr != nil {
					return fmt.Errorf("hash %q: %w", rf.slashRel, hashErr)
				}
			}
			scanned[i] = scannedFile{
				entry: cachecfg.SnapshotManifestEntry{
					Path:          rf.slashRel,
					Kind:          cachecfg.SnapshotEntryFile,
					ContentHash:   contentHash,
					Mode:          rf.perm,
					Size:          size,
					MtimeUnixNano: rf.mtimeUnixNano,
				},
				blobs: map[string]localBlobSource{
					contentHash: {
						absPath: rf.absPath,
						size:    size,
					},
				},
				size:          size,
				ino:           rf.ino,
				ctimeUnixNano: rf.ctimeUnixNano,
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return capturedMount{}, err
	}

	nextStat := warmCacheStatIndex{
		Version: 1,
		Entries: make(map[string]warmCacheStatEntry, len(scanned)),
	}
	for _, sf := range scanned {
		out.entries = append(out.entries, sf.entry)
		out.fileCount++
		out.totalBytes += sf.size
		if sf.chunked {
			out.chunkedFiles++
		}
		for h, src := range sf.blobs {
			if _, exists := out.blobsByHash[h]; !exists {
				out.blobsByHash[h] = src
			}
		}
		if sf.entry.MtimeUnixNano > 0 && sf.entry.ContentHash != "" {
			nextStat.Entries[sf.entry.Path] = warmCacheStatEntry{
				Size:          sf.entry.Size,
				MtimeUnixNano: sf.entry.MtimeUnixNano,
				Mode:          sf.entry.Mode,
				Ino:           sf.ino,
				CtimeUnixNano: sf.ctimeUnixNano,
				ContentHash:   sf.entry.ContentHash,
				Chunks:        sf.entry.Chunks,
			}
		}
	}
	if statCachePath != "" {
		saveWarmCacheStatIndex(statCachePath, nextStat)
	}

	// Preserve empty directories explicitly.
	for _, d := range allDirs {
		if !dirHasChild[d.rel] {
			perm := d.mode
			if perm == 0 {
				perm = 0o755
			}
			out.entries = append(out.entries, cachecfg.SnapshotManifestEntry{
				Path: d.rel,
				Kind: cachecfg.SnapshotEntryDir,
				Mode: perm,
			})
		}
	}
	return out, nil
}

type warmCacheStatIndex struct {
	Version int                           `json:"version"`
	Entries map[string]warmCacheStatEntry `json:"entries"`
}

type warmCacheStatEntry struct {
	Size          int64                            `json:"size"`
	MtimeUnixNano int64                            `json:"mtime_unix_nano"`
	Mode          uint32                           `json:"mode"`
	Ino           uint64                           `json:"ino,omitempty"`
	CtimeUnixNano int64                            `json:"ctime_unix_nano,omitempty"`
	ContentHash   string                           `json:"content_hash"`
	Chunks        []cachecfg.SnapshotManifestChunk `json:"chunks,omitempty"`
}

func warmCacheStatIndexPath(objCache *clientcache.ObjectCache, mountDir string) string {
	if objCache == nil || objCache.Root() == "" || mountDir == "" {
		return ""
	}
	abs, err := filepath.Abs(mountDir)
	if err != nil {
		abs = filepath.Clean(mountDir)
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(objCache.Root(), "warmcache-stat", hex.EncodeToString(sum[:16])+".json")
}

func loadWarmCacheStatIndex(p string) warmCacheStatIndex {
	empty := warmCacheStatIndex{Version: 1, Entries: map[string]warmCacheStatEntry{}}
	if p == "" {
		return empty
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return empty
	}
	var idx warmCacheStatIndex
	if err := json.Unmarshal(raw, &idx); err != nil || idx.Version != 1 || idx.Entries == nil {
		return empty
	}
	return idx
}

func saveWarmCacheStatIndex(p string, idx warmCacheStatIndex) {
	if p == "" {
		return
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	raw, err := json.Marshal(idx)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".stat-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, p); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func buildChunkSourcesFromStat(absPath string, expectedSize int64, chunks []cachecfg.SnapshotManifestChunk) (map[string]localBlobSource, bool) {
	sources := make(map[string]localBlobSource, len(chunks))
	var offset int64
	for _, ch := range chunks {
		if ch.ContentHash == "" || ch.Size <= 0 {
			return nil, false
		}
		if _, exists := sources[ch.ContentHash]; !exists {
			sources[ch.ContentHash] = localBlobSource{
				absPath: absPath,
				offset:  offset,
				isSlice: true,
				size:    ch.Size,
			}
		}
		offset += ch.Size
	}
	if offset != expectedSize {
		return nil, false
	}
	return sources, true
}

func chunkLocalFile(p string, chunker *cdc.Chunker) (string, int64, []cachecfg.SnapshotManifestChunk, map[string]localBlobSource, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, nil, nil, err
	}
	defer f.Close()

	hasher := objectid.NewBlobHasher()
	tr := io.TeeReader(f, hasher)

	var chunks []cachecfg.SnapshotManifestChunk
	sources := make(map[string]localBlobSource)
	var total int64

	err = chunker.ChunkReader(tr, func(ch cdc.Chunk) error {
		chunks = append(chunks, cachecfg.SnapshotManifestChunk{
			ContentHash: ch.Hash,
			Size:        ch.Size,
		})
		if _, exists := sources[ch.Hash]; !exists {
			sources[ch.Hash] = localBlobSource{
				absPath: p,
				offset:  ch.Offset,
				isSlice: true,
				size:    ch.Size,
			}
		}
		total += ch.Size
		return nil
	})
	if err != nil {
		return "", 0, nil, nil, err
	}
	return hasher.RawContentHash(), total, chunks, sources, nil
}

func hashLocalFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := objectid.NewBlobHasher()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return h.RawContentHash(), n, nil
}

func findMissingBlobs(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, hashes []string) ([]string, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	var batches [][]string
	for start := 0; start < len(hashes); start += blobStatusBatchSize {
		end := start + blobStatusBatchSize
		if end > len(hashes) {
			end = len(hashes)
		}
		batches = append(batches, hashes[start:end])
	}

	var mu sync.Mutex
	var missing []string
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(defaultPushWorkers)
	for _, batch := range batches {
		batch := batch
		group.Go(func() error {
			var resp *corev1.GetBlobStatusResponse
			err := retryTransient(gctx, defaultRPCMaxAttempts, func() error {
				var rpcErr error
				resp, rpcErr = blobClient.GetBlobStatus(gctx, &corev1.GetBlobStatusRequest{
					Slice:         sliceRef,
					ContentHashes: batch,
				})
				return rpcErr
			})
			if err != nil {
				return err
			}
			available := make(map[string]bool, len(resp.GetBlobs()))
			for _, rec := range resp.GetBlobs() {
				if rec.GetState() == "available" {
					available[rec.GetContentHash()] = true
				}
			}
			var batchMissing []string
			for _, h := range batch {
				if !available[h] {
					batchMissing = append(batchMissing, h)
				}
			}
			if len(batchMissing) > 0 {
				mu.Lock()
				missing = append(missing, batchMissing...)
				mu.Unlock()
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return missing, nil
}

func uploadMissingBlobs(
	ctx context.Context,
	blobClient corev1.BlobServiceClient,
	sliceRef *corev1.SliceRef,
	objCache *clientcache.ObjectCache,
	missingHashes []string,
	sources map[string]localBlobSource,
	workers int,
) (int, int64, error) {
	if len(missingHashes) == 0 {
		return 0, 0, nil
	}
	if workers <= 0 {
		workers = defaultPushWorkers
	}

	type uploadItem struct {
		hash string
		src  localBlobSource
	}

	var large []uploadItem
	var batches [][]uploadItem
	var curBatch []uploadItem
	var curBytes int64

	for _, h := range missingHashes {
		src := sources[h]
		item := uploadItem{hash: h, src: src}
		if src.size > transfer.StreamThresholdBytes {
			large = append(large, item)
			continue
		}
		if len(curBatch) > 0 && (len(curBatch) >= uploadBatchMaxBlobs || curBytes+src.size > uploadBatchMaxBytes) {
			batches = append(batches, curBatch)
			curBatch, curBytes = nil, 0
		}
		curBatch = append(curBatch, item)
		curBytes += src.size
	}
	if len(curBatch) > 0 {
		batches = append(batches, curBatch)
	}

	var uploadedCount atomic.Int64
	var uploadedBytes atomic.Int64

	readBytes := func(item uploadItem) ([]byte, error) {
		if item.src.data != nil {
			return item.src.data, nil
		}
		if item.src.isSlice {
			f, err := os.Open(item.src.absPath)
			if err != nil {
				return nil, err
			}
			defer f.Close()
			buf := make([]byte, item.src.size)
			if _, err := io.ReadFull(io.NewSectionReader(f, item.src.offset, item.src.size), buf); err != nil {
				return nil, err
			}
			return buf, nil
		}
		if objCache != nil && objCache.Exists(item.hash) {
			if b, err := objCache.Read(item.hash); err == nil {
				return b, nil
			}
		}
		return os.ReadFile(item.src.absPath)
	}

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(workers)

	for _, batch := range batches {
		batch := batch
		group.Go(func() error {
			entries := make([]*corev1.UploadBlobsEntry, len(batch))
			var batchSize int64
			for i, item := range batch {
				data, err := readBytes(item)
				if err != nil {
					return err
				}
				entries[i] = &corev1.UploadBlobsEntry{
					ContentHash: item.hash,
					Data:        data,
				}
				batchSize += int64(len(data))
			}
			err := retryTransient(groupCtx, defaultRPCMaxAttempts, func() error {
				_, rpcErr := blobClient.UploadBlobs(groupCtx, &corev1.UploadBlobsRequest{
					Slice: sliceRef,
					Blobs: entries,
				}, grpc.UseCompressor(grpccomp.ZstdName))
				if rpcErr != nil && grpcstatus.Code(rpcErr) == codes.Unimplemented {
					for _, e := range entries {
						if oneErr := retryTransient(groupCtx, defaultRPCMaxAttempts, func() error {
							_, uErr := blobClient.UploadBlob(groupCtx, &corev1.UploadBlobRequest{
								Slice:       sliceRef,
								ContentHash: e.ContentHash,
								Data:        e.Data,
							})
							return uErr
						}); oneErr != nil {
							return oneErr
						}
					}
					return nil
				}
				return rpcErr
			})
			if err != nil {
				return err
			}
			uploadedCount.Add(int64(len(batch)))
			uploadedBytes.Add(batchSize)
			return nil
		})
	}

	for _, item := range large {
		item := item
		group.Go(func() error {
			err := retryTransient(groupCtx, defaultRPCMaxAttempts, func() error {
				if item.src.data != nil {
					_, uErr := transfer.UploadBlobBytes(groupCtx, blobClient, sliceRef, item.hash, item.src.data)
					return uErr
				}
				var r io.ReadCloser
				var openErr error
				if objCache != nil && objCache.Exists(item.hash) {
					r, openErr = objCache.Open(item.hash)
				} else {
					r, openErr = os.Open(item.src.absPath)
				}
				if openErr != nil {
					return openErr
				}
				defer r.Close()
				_, uErr := transfer.UploadBlobReader(groupCtx, blobClient, sliceRef, item.hash, item.src.size, r)
				return uErr
			})
			if err != nil {
				return err
			}
			uploadedCount.Add(1)
			uploadedBytes.Add(item.src.size)
			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return int(uploadedCount.Load()), uploadedBytes.Load(), err
	}
	return int(uploadedCount.Load()), uploadedBytes.Load(), nil
}
