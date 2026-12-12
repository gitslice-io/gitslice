package warmcache

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding/gzip"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	blobStatusBatchSize = 1000
	uploadBatchMaxBlobs = 1000
	uploadBatchMaxBytes = 16 << 20
	defaultPushWorkers  = 8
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
	Skipped              bool   `json:"skipped,omitempty"`
	SkippedReason        string `json:"skipped_reason,omitempty"`
	PrunedExpiredCount   int32  `json:"pruned_expired_count,omitempty"`
	EvictedOverflowCount int32  `json:"evicted_overflow_count,omitempty"`
}

// PushMount captures the local mount_path directory safely, uploads only
// missing content-addressed blobs plus a deterministic SnapshotManifest blob,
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

	captured, err := scanMountDirectory(ctx, mountDir, clients.ObjectCache)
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

	if opts.BaseRootTreeID != "" && manifestHash == opts.BaseRootTreeID {
		res.Skipped = true
		res.SkippedReason = "unchanged"
		return res, nil
	}

	if clients.ObjectCache != nil {
		_, _ = clients.ObjectCache.PutBytes(manifestBytes)
	}

	// Build upload table (unique file blobs + manifest blob).
	uploadCandidates := make(map[string]localBlobSource, len(captured.filesByHash)+1)
	allHashes := make([]string, 0, len(captured.filesByHash)+1)
	for hash, src := range captured.filesByHash {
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
	commitResp, err := clients.Cache.CommitCacheSnapshot(ctx, &corev1.CommitCacheSnapshotRequest{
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
	size    int64
	data    []byte
}

type capturedMount struct {
	entries     []cachecfg.SnapshotManifestEntry
	filesByHash map[string]localBlobSource
	fileCount   int64
	totalBytes  int64
}

func scanMountDirectory(ctx context.Context, mountDir string, objCache *clientcache.ObjectCache) (capturedMount, error) {
	out := capturedMount{
		filesByHash: map[string]localBlobSource{},
	}
	dirHasChild := map[string]bool{}
	var allDirs []struct {
		rel  string
		mode uint32
	}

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
			var contentHash string
			var size int64
			if objCache != nil {
				obj, putErr := objCache.PutFile(p)
				if putErr != nil {
					return fmt.Errorf("hash/cache %q: %w", slashRel, putErr)
				}
				contentHash = obj.ContentHash
				size = obj.Size
			} else {
				var hashErr error
				contentHash, size, hashErr = hashLocalFile(p)
				if hashErr != nil {
					return fmt.Errorf("hash %q: %w", slashRel, hashErr)
				}
			}
			perm := uint32(mode.Perm() & 0o777)
			if perm == 0 {
				perm = 0o644
			}
			out.entries = append(out.entries, cachecfg.SnapshotManifestEntry{
				Path:        slashRel,
				Kind:        cachecfg.SnapshotEntryFile,
				ContentHash: contentHash,
				Mode:        perm,
				Size:        size,
			})
			if _, exists := out.filesByHash[contentHash]; !exists {
				out.filesByHash[contentHash] = localBlobSource{
					absPath: p,
					size:    size,
				}
			}
			out.fileCount++
			out.totalBytes += size
		default:
			// Skip special files (sockets, FIFOs, device nodes).
			return nil
		}
		return nil
	})
	if err != nil {
		return capturedMount{}, err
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
	var missing []string
	for start := 0; start < len(hashes); start += blobStatusBatchSize {
		end := start + blobStatusBatchSize
		if end > len(hashes) {
			end = len(hashes)
		}
		batch := hashes[start:end]
		resp, err := blobClient.GetBlobStatus(ctx, &corev1.GetBlobStatusRequest{
			Slice:         sliceRef,
			ContentHashes: batch,
		})
		if err != nil {
			return nil, err
		}
		available := make(map[string]bool, len(resp.GetBlobs()))
		for _, rec := range resp.GetBlobs() {
			if rec.GetState() == "available" {
				available[rec.GetContentHash()] = true
			}
		}
		for _, h := range batch {
			if !available[h] {
				missing = append(missing, h)
			}
		}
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
			_, err := blobClient.UploadBlobs(groupCtx, &corev1.UploadBlobsRequest{
				Slice: sliceRef,
				Blobs: entries,
			}, grpc.UseCompressor(gzip.Name))
			if err != nil {
				if grpcstatus.Code(err) == codes.Unimplemented {
					for _, e := range entries {
						if _, oneErr := blobClient.UploadBlob(groupCtx, &corev1.UploadBlobRequest{
							Slice:       sliceRef,
							ContentHash: e.ContentHash,
							Data:        e.Data,
						}); oneErr != nil {
							return oneErr
						}
					}
				} else {
					return err
				}
			}
			uploadedCount.Add(int64(len(batch)))
			uploadedBytes.Add(batchSize)
			return nil
		})
	}

	for _, item := range large {
		item := item
		group.Go(func() error {
			var r io.ReadCloser
			var err error
			if objCache != nil && objCache.Exists(item.hash) {
				r, err = objCache.Open(item.hash)
			} else {
				r, err = os.Open(item.src.absPath)
			}
			if err != nil {
				return err
			}
			defer r.Close()
			if _, err := transfer.UploadBlobReader(groupCtx, blobClient, sliceRef, item.hash, item.src.size, r); err != nil {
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
