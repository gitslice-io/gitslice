package cli

import (
	"context"
	"io"

	"gitslice.io/gitslice/cli/internal/transfer"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/edgeclient"
	"gitslice.io/gitslice/core/diffutil"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func init() {
	transfer.StartProgressHook = func(ctx context.Context, verb, unit string, total int) transfer.ProgressSink {
		return startProgress(ctx, verb, unit, total)
	}
}

type (
	TransferRepoClient   = transfer.RepoClient
	TransferManager      = transfer.Manager
	TransferFetchRequest = transfer.FetchRequest
	TransferFetchResult  = transfer.FetchResult
	TransferEdgeConfig   = transfer.EdgeConfig
	BlobUploadSource     = transfer.BlobUploadSource
	remoteReadTarget     = transfer.RemoteReadTarget
	blobAttachStats      = transfer.AttachStats
	blobStreamReader     = transfer.BlobStreamReader
)

const (
	blobStreamThresholdBytes = transfer.StreamThresholdBytes
	blobStreamChunkBytes     = transfer.StreamChunkBytes
	hydrateBatchFiles        = transfer.BatchFiles
	hydrateBatchBytes        = transfer.BatchBytes
	hydrateBatchWorkers      = transfer.BatchWorkers
)

func NewTransferManager(repo TransferRepoClient, blob corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache) *TransferManager {
	return transfer.NewManager(repo, blob, sliceRef, cache)
}

// NewEdgeClientForConfig constructs an *edgeclient.Client when cfg.ServerAddr,
// cfg.Token, and sliceRef are configured and GS_DISABLE_EDGE_READ is not set.
func NewEdgeClientForConfig(ctx context.Context, cfg UserConfig, sliceRef *corev1.SliceRef, commitID string) *edgeclient.Client {
	if cfg.ServerAddr == "" || cfg.Token == "" || sliceRef == nil {
		return nil
	}
	edge, err := transfer.NewEdgeClient(transfer.EdgeConfig{
		ServerAddr: cfg.ServerAddr,
		Token:      cfg.Token,
		Insecure:   insecureTransportRequested(insecureFromContext(ctx)),
		SliceRef:   sliceRef,
		CommitID:   commitID,
	})
	if err != nil {
		return nil
	}
	return edge
}

// NewTransferManagerWithConfig constructs a TransferManager and attaches an
// edgeclient when cfg.ServerAddr, cfg.Token, and sliceRef are present.
func NewTransferManagerWithConfig(
	ctx context.Context,
	cfg UserConfig,
	repo TransferRepoClient,
	blob corev1.BlobServiceClient,
	sliceRef *corev1.SliceRef,
	cache *clientcache.ObjectCache,
) *TransferManager {
	tm := transfer.NewManager(repo, blob, sliceRef, cache)
	tm.Edge = NewEdgeClientForConfig(ctx, cfg, sliceRef, "")
	return tm
}

func (s *Session) newTransferManager(sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache) *TransferManager {
	if s == nil {
		return transfer.NewManager(nil, nil, sliceRef, cache)
	}
	tm := transfer.NewManager(s.Repository(), s.Blob(), sliceRef, cache)
	if s.cfg.ServerAddr != "" && s.cfg.Token != "" && sliceRef != nil {
		if edge, err := transfer.NewEdgeClient(transfer.EdgeConfig{
			ServerAddr: s.cfg.ServerAddr,
			Token:      s.cfg.Token,
			Insecure:   insecureTransportRequested(s.r.Insecure || insecureFromContext(s.callCtx)),
			SliceRef:   sliceRef,
		}); err == nil && edge != nil {
			tm.Edge = edge
		}
	}
	return tm
}

func BlobBytesSources(byHash map[string][]byte) map[string]BlobUploadSource {
	return transfer.BlobBytesSources(byHash)
}

func defaultUploadConcurrency() int      { return transfer.DefaultUploadConcurrency() }
func defaultCaptureHashConcurrency() int { return transfer.DefaultCaptureHashConcurrency() }
func boundedCaptureHashConcurrency(value, itemCount int) int {
	return transfer.BoundedCaptureHashConcurrency(value, itemCount)
}
func boundedUploadConcurrency(value, itemCount int) int {
	return transfer.BoundedUploadConcurrency(value, itemCount)
}

func workingFileRefs(files map[string]workingFile) map[string]transfer.WorkingFileRef {
	if len(files) == 0 {
		return nil
	}
	out := make(map[string]transfer.WorkingFileRef, len(files))
	for k, v := range files {
		out[k] = transfer.WorkingFileRef{AbsPath: v.AbsPath, Mode: v.Mode}
	}
	return out
}

func attachBlobIDs(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, edits []*corev1.FileEdit) error {
	return transfer.AttachBlobIDs(ctx, blobClient, sliceRef, cache, edits)
}

func attachBlobIDsWithStats(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, edits []*corev1.FileEdit, concurrency int) (blobAttachStats, error) {
	return transfer.AttachBlobIDsWithStats(ctx, blobClient, sliceRef, cache, edits, concurrency)
}

func attachBlobIDsFromFilesWithStats(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, edits []*corev1.FileEdit, workingFiles map[string]workingFile, concurrency int) (blobAttachStats, error) {
	return transfer.AttachBlobIDsFromFilesWithStats(ctx, blobClient, sliceRef, cache, edits, workingFileRefs(workingFiles), concurrency)
}

func uploadBlobBytes(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, contentHash string, data []byte) (*corev1.UploadBlobResponse, error) {
	return transfer.UploadBlobBytes(ctx, blobClient, sliceRef, contentHash, data)
}

func uploadBlobReader(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, contentHash string, size int64, r io.Reader) (*corev1.UploadBlobResponse, error) {
	return transfer.UploadBlobReader(ctx, blobClient, sliceRef, contentHash, size, r)
}

func readBlobStreamBytes(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, contentHash string, offset, length int64) ([]byte, error) {
	return transfer.ReadBlobStreamBytes(ctx, blobClient, sliceRef, contentHash, offset, length)
}

func writeBlobStream(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, contentHash string, offset, length int64, dst io.Writer) error {
	return transfer.WriteBlobStream(ctx, blobClient, sliceRef, contentHash, offset, length, dst)
}

func newBlobStreamReader(stream corev1.BlobService_ReadBlobStreamClient) *blobStreamReader {
	return transfer.NewBlobStreamReader(stream)
}

func readVerifiedCachedBytes(cache *clientcache.ObjectCache, expectedHash string) ([]byte, bool, error) {
	return transfer.ReadVerifiedCachedBytes(cache, expectedHash)
}

func putVerifiedCachedBytes(cache *clientcache.ObjectCache, path, expectedHash string, data []byte) ([]byte, error) {
	return transfer.PutVerifiedCachedBytes(cache, path, expectedHash, data)
}

func prefetchRemoteFilesToCache(ctx context.Context, repo corev1.RepositoryServiceClient, blob corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, commitID string, targets []remoteReadTarget) (map[string][]byte, error) {
	return transfer.PrefetchRemoteFilesToCache(ctx, repo, blob, sliceRef, cache, commitID, targets)
}

func fetchSingleRemoteTarget(ctx context.Context, repo corev1.RepositoryServiceClient, blob corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, commitID string, target remoteReadTarget) ([]byte, bool, error) {
	return transfer.FetchSingleRemoteTarget(ctx, repo, blob, sliceRef, cache, commitID, target)
}

func batchReadCommitDiffFiles(ctx context.Context, repo corev1.RepositoryServiceClient, blob corev1.BlobServiceClient, cache *clientcache.ObjectCache, commit *corev1.Commit, paths []string) (map[string]diffutil.File, error) {
	return transfer.BatchReadCommitDiffFiles(ctx, repo, blob, cache, commit, paths)
}
