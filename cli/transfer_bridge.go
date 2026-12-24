package cli

import (
	"context"

	"gitslice.io/gitslice/cli/internal/transfer"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/edgeclient"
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
)

const (
	blobStreamThresholdBytes = transfer.StreamThresholdBytes
	hydrateBatchFiles        = transfer.BatchFiles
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

func BlobBytesSources(byHash map[string][]byte) map[string]BlobUploadSource {
	return transfer.BlobBytesSources(byHash)
}

func attachBlobIDs(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, edits []*corev1.FileEdit) error {
	return transfer.AttachBlobIDs(ctx, blobClient, sliceRef, cache, edits)
}

func attachBlobIDsWithStats(ctx context.Context, blobClient corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, edits []*corev1.FileEdit, concurrency int) (blobAttachStats, error) {
	return transfer.AttachBlobIDsWithStats(ctx, blobClient, sliceRef, cache, edits, concurrency)
}

func prefetchRemoteFilesToCache(ctx context.Context, repo corev1.RepositoryServiceClient, blob corev1.BlobServiceClient, sliceRef *corev1.SliceRef, cache *clientcache.ObjectCache, commitID string, targets []remoteReadTarget) (map[string][]byte, error) {
	return transfer.PrefetchRemoteFilesToCache(ctx, repo, blob, sliceRef, cache, commitID, targets)
}
