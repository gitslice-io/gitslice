package transfer

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"time"

	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/grpccomp"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// AttachStats reports blob deduplication and upload telemetry.
type AttachStats struct {
	RequiredBlobs  int
	AvailableBlobs int
	UploadedBlobs  int
	UploadedBytes  int64
	UploadWorkers  int
	StatusDuration time.Duration
	UploadDuration time.Duration
}

// WorkingFileRef points to a local workspace file to cache on demand before upload.
type WorkingFileRef struct {
	AbsPath string
	Mode    uint32
}

// LocalFileRef points to a local file for direct blob upload without an object cache.
type LocalFileRef struct {
	ContentHash string
	LocalPath   string
	Size        int64
}

// DefaultUploadConcurrency returns the default worker count for blob uploads.
func DefaultUploadConcurrency() int {
	n := runtime.NumCPU() * 2
	if n < 4 {
		return 4
	}
	if n > 16 {
		return 16
	}
	return n
}

// DefaultCaptureHashConcurrency returns the default worker count for local file hashing.
func DefaultCaptureHashConcurrency() int {
	n := runtime.NumCPU() / 2
	if n < 2 {
		return 2
	}
	if n > 8 {
		return 8
	}
	return n
}

// BoundedCaptureHashConcurrency clamps hashing concurrency to [1, itemCount].
func BoundedCaptureHashConcurrency(value, itemCount int) int {
	if itemCount <= 0 {
		return 0
	}
	if value <= 0 {
		value = DefaultCaptureHashConcurrency()
	}
	if value > itemCount {
		return itemCount
	}
	return value
}

// BoundedUploadConcurrency clamps upload concurrency to [1, itemCount].
func BoundedUploadConcurrency(value, itemCount int) int {
	if itemCount <= 0 {
		return 1
	}
	if value <= 0 {
		value = DefaultUploadConcurrency()
	}
	if value > itemCount {
		return itemCount
	}
	return value
}

// AttachBlobIDs checks blob status and uploads missing blobs from cache.
func AttachBlobIDs(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, edits []*corev1.FileEdit) error {
	_, err := AttachBlobIDsWithStats(ctx, blobClient, sliceRef, cache, edits, DefaultUploadConcurrency())
	return err
}

// AttachBlobIDsWithStats checks blob status and uploads missing blobs from cache with stats.
func AttachBlobIDsWithStats(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, edits []*corev1.FileEdit, concurrency int) (AttachStats, error) {
	return AttachBlobIDsFromFilesWithStats(ctx, blobClient, sliceRef, cache, edits, nil, concurrency)
}

// AttachBlobIDsFromFilesWithStats checks blob status and uploads missing blobs,
// caching uncached files from workingFiles on demand.
func AttachBlobIDsFromFilesWithStats(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, edits []*corev1.FileEdit, workingFiles map[string]WorkingFileRef, concurrency int) (AttachStats, error) {
	return NewManager(nil, blobClient, sliceRef, cache).AttachAndUploadBlobs(ctx, edits, nil, workingFiles, concurrency)
}

func ensureCachedBlobFromWorkingFile(cache *clientcache.ObjectCache, hash string, filesByHash map[string]WorkingFileRef) error {
	if cache.Exists(hash) {
		return nil
	}
	wf, ok := filesByHash[hash]
	if !ok || wf.AbsPath == "" {
		return nil
	}
	var cached clientcache.Object
	var err error
	if workspace.IsSymlinkMode(wf.Mode) {
		link, lerr := os.Readlink(wf.AbsPath)
		if lerr != nil {
			return fmt.Errorf("read symlink %s: %w", wf.AbsPath, lerr)
		}
		cached, err = cache.PutBytes([]byte(link))
	} else {
		cached, err = cache.PutFile(wf.AbsPath)
	}
	if err != nil {
		return fmt.Errorf("cache workspace file %s: %w", wf.AbsPath, err)
	}
	if cached.ContentHash != hash {
		return fmt.Errorf("workspace file %s changed before upload: got hash %s, want %s", wf.AbsPath, cached.ContentHash, hash)
	}
	return nil
}

type largeWorkingFile struct {
	absPath string
	size    int64
}

func directLargeWorkingFile(cache *clientcache.ObjectCache, hash string, filesByHash map[string]WorkingFileRef) (largeWorkingFile, bool) {
	if cache != nil && cache.Exists(hash) {
		return largeWorkingFile{}, false
	}
	wf, ok := filesByHash[hash]
	if !ok || wf.AbsPath == "" || workspace.IsSymlinkMode(wf.Mode) {
		return largeWorkingFile{}, false
	}
	info, err := os.Stat(wf.AbsPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= StreamThresholdBytes {
		return largeWorkingFile{}, false
	}
	return largeWorkingFile{absPath: wf.AbsPath, size: info.Size()}, true
}

func uploadLargeWorkingFile(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, hash, absPath string) (*corev1.UploadBlobResponse, error) {
	var resp *corev1.UploadBlobResponse
	err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
		f, err := os.Open(absPath)
		if err != nil {
			return fmt.Errorf("open workspace file %s: %w", absPath, err)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return fmt.Errorf("stat workspace file %s: %w", absPath, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("workspace file %s is no longer a regular file", absPath)
		}
		hasher := objectid.NewBlobHasher()
		r := io.TeeReader(io.LimitReader(f, info.Size()), hasher)
		var callErr error
		resp, callErr = UploadBlobReader(ctx, blobClient, sliceRef, hash, info.Size(), r)
		if callErr != nil {
			return callErr
		}
		if got := hasher.RawContentHash(); got != hash {
			return fmt.Errorf("workspace file %s changed before upload: got hash %s, want %s", absPath, got, hash)
		}
		return nil
	})
	return resp, err
}

const uploadBatchBytes = 16 << 20

// ProgressSink receives incremental upload progress counts.
type ProgressSink interface {
	Add(n int)
	Finish()
}

type noopProgress struct{}

func (noopProgress) Add(int) {}
func (noopProgress) Finish() {}

// StartProgressHook, when set by the CLI host, creates a progress reporter for
// multi-blob uploads without coupling internal/transfer to Cobra.
var StartProgressHook func(ctx context.Context, verb, unit string, total int) ProgressSink

func startUploadProgress(ctx context.Context, total int) ProgressSink {
	if StartProgressHook != nil {
		if p := StartProgressHook(ctx, "uploading", "files", total); p != nil {
			return p
		}
	}
	return noopProgress{}
}

// UploadBatchBlobs is how many blobs one UploadBlobs call takes at most (exported
// as a variable so tests can exercise multi-batch splits).
var UploadBatchBlobs = 1000

type pendingBlobUpload struct {
	hash      string
	size      int64
	read      func() ([]byte, error)
	uploadOne func() (*corev1.UploadBlobResponse, error)
}

func uploadBlobsInBatches(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, blobs []pendingBlobUpload, concurrency int) (map[string]*corev1.UploadBlobResponse, error) {
	uploaded := make(map[string]*corev1.UploadBlobResponse, len(blobs))
	if len(blobs) == 0 {
		return uploaded, nil
	}
	var jobs [][]pendingBlobUpload
	var batch []pendingBlobUpload
	var batchBytes int64
	for _, blob := range blobs {
		if blob.size > StreamThresholdBytes {
			jobs = append(jobs, []pendingBlobUpload{blob})
			continue
		}
		if len(batch) > 0 && (len(batch) >= UploadBatchBlobs || batchBytes+blob.size > uploadBatchBytes) {
			jobs = append(jobs, batch)
			batch, batchBytes = nil, 0
		}
		batch = append(batch, blob)
		batchBytes += blob.size
	}
	if len(batch) > 0 {
		jobs = append(jobs, batch)
	}

	progress := startUploadProgress(ctx, len(blobs))
	defer progress.Finish()
	var mu sync.Mutex
	record := func(hash string, response *corev1.UploadBlobResponse) {
		mu.Lock()
		uploaded[hash] = response
		mu.Unlock()
		progress.Add(1)
	}
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(BoundedUploadConcurrency(concurrency, len(jobs)))
	for _, job := range jobs {
		group.Go(func() error {
			if err := groupCtx.Err(); err != nil {
				return err
			}
			if len(job) == 1 && job[0].size > StreamThresholdBytes {
				response, err := job[0].uploadOne()
				if err != nil {
					return err
				}
				record(job[0].hash, response)
				return nil
			}
			req := &corev1.UploadBlobsRequest{Slice: sliceRef, Blobs: make([]*corev1.UploadBlobsEntry, len(job))}
			for i, blob := range job {
				data, err := blob.read()
				if err != nil {
					return err
				}
				req.Blobs[i] = &corev1.UploadBlobsEntry{ContentHash: blob.hash, Data: data}
			}
			var res *corev1.UploadBlobsResponse
			err := RetryTransient(groupCtx, DefaultRPCMaxAttempts, func() error {
				var callErr error
				res, callErr = blobClient.UploadBlobs(groupCtx, req, grpc.UseCompressor(grpccomp.ZstdName))
				return callErr
			})
			if err != nil {
				if grpcstatus.Code(err) == codes.Unimplemented {
					for _, blob := range job {
						response, oneErr := blob.uploadOne()
						if oneErr != nil {
							return oneErr
						}
						record(blob.hash, response)
					}
					return nil
				}
				return err
			}
			if len(res.GetBlobs()) != len(job) {
				return fmt.Errorf("server recorded %d of %d blobs", len(res.GetBlobs()), len(job))
			}
			for i, blob := range job {
				record(blob.hash, res.GetBlobs()[i])
			}
			return nil
		})
	}
	return uploaded, group.Wait()
}

func uploadCachedBlob(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, hash string) (*corev1.UploadBlobResponse, error) {
	cachePath, err := cache.Path(hash)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(cachePath)
	if err != nil {
		return nil, fmt.Errorf("stat cached object %s: %w", hash, err)
	}
	if info.Size() > StreamThresholdBytes {
		var resp *corev1.UploadBlobResponse
		err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
			f, openErr := cache.Open(hash)
			if openErr != nil {
				return fmt.Errorf("open cached object %s: %w", hash, openErr)
			}
			defer f.Close()
			var callErr error
			resp, callErr = UploadBlobReader(ctx, blobClient, sliceRef, hash, info.Size(), f)
			return callErr
		})
		return resp, err
	}
	data, err := cache.Read(hash)
	if err != nil {
		return nil, fmt.Errorf("read cached object %s: %w", hash, err)
	}
	return UploadBlobBytes(ctx, blobClient, sliceRef, hash, data)
}
