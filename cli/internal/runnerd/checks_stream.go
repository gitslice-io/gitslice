package runnerd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"gitslice.io/gitslice/cli/internal/transfer"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/edgeclient"
	"gitslice.io/gitslice/contracts/grpccomp"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	streamReadFilesBatchMaxFiles = 256
	streamReadFilesBatchMaxBytes = 8 << 20
	streamReadFilesWorkers       = 4
)

type CheckoutStreamer interface {
	Checkout(ctx context.Context, in *corev1.CheckoutRequest, opts ...grpc.CallOption) (corev1.RepositoryService_CheckoutClient, error)
}

var _ CheckoutStreamer = corev1.NewRepositoryServiceClient(nil)

var (
	ErrNoTreeCheckout         = errors.New("the server cannot check out a tree in one call")
	errBatchReadUnimplemented = errors.New("batch ReadFiles is unimplemented")
)

type edgeCheckRepoProvider interface {
	EdgeClient() *edgeclient.Client
	EdgeDisabled() *atomic.Bool
}

type edgeRepoBase struct {
	RepoClient
	edge     *edgeclient.Client
	disabled *atomic.Bool
}

func (e edgeRepoBase) EdgeClient() *edgeclient.Client { return e.edge }
func (e edgeRepoBase) EdgeDisabled() *atomic.Bool     { return e.disabled }

type edgeStreamRepo struct {
	edgeRepoBase
	CheckoutStreamer
}

type edgeBatchRepo struct {
	edgeRepoBase
	BatchReadClient
}

type edgeStreamBatchRepo struct {
	edgeRepoBase
	CheckoutStreamer
	BatchReadClient
}

// WrapCheckRepoWithEdge attaches an *edgeclient.Client to inner while preserving
// the exact optional interfaces (CheckoutStreamer, BatchReadClient) inner implements.
func WrapCheckRepoWithEdge(inner RepoClient, edge *edgeclient.Client) RepoClient {
	if inner == nil || edge == nil {
		return inner
	}
	base := edgeRepoBase{
		RepoClient: inner,
		edge:       edge,
		disabled:   &atomic.Bool{},
	}
	streamer, hasStream := inner.(CheckoutStreamer)
	batch, hasBatch := inner.(BatchReadClient)
	switch {
	case hasStream && hasBatch:
		return edgeStreamBatchRepo{edgeRepoBase: base, CheckoutStreamer: streamer, BatchReadClient: batch}
	case hasStream:
		return edgeStreamRepo{edgeRepoBase: base, CheckoutStreamer: streamer}
	case hasBatch:
		return edgeBatchRepo{edgeRepoBase: base, BatchReadClient: batch}
	default:
		return base
	}
}

type checkEdgeContextKey struct{}

type checkEdgeContextValue struct {
	client   *edgeclient.Client
	disabled *atomic.Bool
}

// WithCheckEdgeClient attaches an optional edgeclient to ctx for StreamTree
// blob fetches when callers construct CheckTreeRepoClient directly.
func WithCheckEdgeClient(ctx context.Context, edge *edgeclient.Client) context.Context {
	if edge == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, checkEdgeContextKey{}, checkEdgeContextValue{
		client:   edge,
		disabled: &atomic.Bool{},
	})
}

func (c CheckTreeRepoClient) resolveEdge(ctx context.Context) (*edgeclient.Client, *atomic.Bool) {
	if provider, ok := c.Inner.(edgeCheckRepoProvider); ok && provider.EdgeClient() != nil {
		return provider.EdgeClient(), provider.EdgeDisabled()
	}
	if ctx != nil {
		if val, ok := ctx.Value(checkEdgeContextKey{}).(checkEdgeContextValue); ok && val.client != nil {
			return val.client, val.disabled
		}
	}
	return nil, nil
}

type missingTreeBlob struct {
	logicalPath string
	contentHash string
	size        int64
}

func (c CheckTreeRepoClient) StreamTree(ctx context.Context, rootTreeID string, prefixes []string, plan *CheckMaterializePlan, cache *clientcache.ObjectCache) error {
	streamer, ok := c.Inner.(CheckoutStreamer)
	if !ok || cache == nil {
		return ErrNoTreeCheckout
	}
	if err := c.streamCheckout(ctx, streamer, rootTreeID, prefixes, false, plan, cache); err != nil {
		return err
	}

	missing, err := collectMissingTreeBlobs(plan, cache)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	edge, _ := c.resolveEdge(ctx)
	if _, hasBatch := c.Inner.(BatchReadClient); !hasBatch && edge == nil {
		return nil
	}

	err = c.fetchMissingTreeBlobs(ctx, cache, rootTreeID, missing)
	if errors.Is(err, errBatchReadUnimplemented) {
		return c.streamCheckout(ctx, streamer, rootTreeID, prefixes, true, plan, cache)
	}
	return err
}

func (c CheckTreeRepoClient) streamCheckout(
	ctx context.Context,
	streamer CheckoutStreamer,
	rootTreeID string,
	prefixes []string,
	includeContent bool,
	plan *CheckMaterializePlan,
	cache *clientcache.ObjectCache,
) error {
	req := &corev1.CheckoutRequest{RootTreeId: rootTreeID, IncludeContent: includeContent}
	for _, prefix := range prefixes {
		req.Paths = append(req.Paths, c.StoragePath(prefix))
	}
	stream, err := streamer.Checkout(ctx, req, grpc.UseCompressor(grpccomp.ZstdName))
	if err != nil {
		return treeCheckoutError(err)
	}
	files := map[string]bool{}
	for first := true; ; first = false {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if first {
				return treeCheckoutError(err)
			}
			return err
		}
		switch part := msg.GetPart().(type) {
		case *corev1.CheckoutResponse_Entries:
			for _, entry := range part.Entries.GetEntries() {
				logical := c.LogicalPath(entry.GetPath())
				switch entry.GetKind() {
				case corev1.EntryKind_ENTRY_KIND_DIRECTORY:
					if err := plan.AddDir(logical); err != nil {
						return err
					}
				case corev1.EntryKind_ENTRY_KIND_FILE:
					mapped := &corev1.TreeEntry{
						Path: logical, Name: entry.GetName(), Kind: entry.GetKind(), Mode: entry.GetMode(),
						BlobId: entry.GetBlobId(), Size: entry.GetSize(), ContentHash: entry.GetContentHash(),
					}
					if err := plan.AddFile(mapped); err != nil {
						return err
					}
					files[logical] = true
				default:
					return fmt.Errorf("unsupported check tree entry kind for %s: %s", logical, entryKindName(entry.GetKind()))
				}
			}
		case *corev1.CheckoutResponse_Contents:
			for _, content := range part.Contents.GetContents() {
				cached, err := cache.PutBytes(content.GetData())
				if err != nil {
					return err
				}
				if cached.ContentHash != content.GetContentHash() {
					return fmt.Errorf("check tree content hash mismatch: got %s, want %s", cached.ContentHash, content.GetContentHash())
				}
			}
		}
	}
	for _, prefix := range prefixes {
		if !files[prefix] {
			if err := plan.AddDir(prefix); err != nil {
				return err
			}
		}
	}
	return nil
}

func collectMissingTreeBlobs(plan *CheckMaterializePlan, cache *clientcache.ObjectCache) ([]missingTreeBlob, error) {
	if plan == nil || cache == nil {
		return nil, nil
	}
	files := plan.SortedFiles()
	seen := make(map[string]struct{}, len(files))
	var missing []missingTreeBlob
	for _, entry := range files {
		hash := entry.GetContentHash()
		if hash == "" {
			continue
		}
		if _, dup := seen[hash]; dup {
			continue
		}
		seen[hash] = struct{}{}
		if cache.Exists(hash) {
			continue
		}
		logical, err := entryLogicalPath(entry)
		if err != nil {
			return nil, err
		}
		missing = append(missing, missingTreeBlob{
			logicalPath: logicalAbsPath(logical),
			contentHash: hash,
			size:        entry.GetSize(),
		})
	}
	return missing, nil
}

func (c CheckTreeRepoClient) fetchMissingTreeBlobsViaEdge(
	ctx context.Context,
	edge *edgeclient.Client,
	edgeDisabled *atomic.Bool,
	cache *clientcache.ObjectCache,
	missing []missingTreeBlob,
) ([]missingTreeBlob, error) {
	if edge == nil || len(missing) == 0 || (edgeDisabled != nil && edgeDisabled.Load()) {
		return missing, nil
	}
	var large []missingTreeBlob
	var small []missingTreeBlob
	var remaining []missingTreeBlob
	for _, item := range missing {
		if !transfer.IsValidEdgeObjectID(item.contentHash) || item.size > transfer.MaxEdgeBlobBytes {
			remaining = append(remaining, item)
			continue
		}
		if item.size > transfer.StreamThresholdBytes {
			large = append(large, item)
		} else {
			small = append(small, item)
		}
	}

	var remMu sync.Mutex
	addRemaining := func(items ...missingTreeBlob) {
		remMu.Lock()
		remaining = append(remaining, items...)
		remMu.Unlock()
	}

	if len(large) > 0 {
		lg, lgCtx := errgroup.WithContext(ctx)
		lg.SetLimit(min(transfer.LargeDownloadWorkers, len(large)))
		for _, item := range large {
			item := item
			lg.Go(func() error {
				if edgeDisabled != nil && edgeDisabled.Load() {
					addRemaining(item)
					return nil
				}
				data, err := edge.GetBlob(lgCtx, item.contentHash)
				if err != nil {
					if errors.Is(err, context.Canceled) {
						return err
					}
					if transfer.ShouldDisableEdge(err) {
						if edgeDisabled != nil {
							edgeDisabled.Store(true)
						}
						transfer.MarkEdgeUnavailable(edge)
					}
					addRemaining(item)
					return nil
				}
				cached, putErr := cache.PutBytes(data)
				if putErr != nil {
					return putErr
				}
				if cached.ContentHash != item.contentHash {
					return fmt.Errorf("check tree content hash mismatch for %s: got %s, want %s", item.logicalPath, cached.ContentHash, item.contentHash)
				}
				return nil
			})
		}
		if err := lg.Wait(); err != nil {
			return nil, err
		}
	}

	if len(small) > 0 {
		var edgeBatches [][]missingTreeBlob
		var batch []missingTreeBlob
		var batchBytes int64
		for _, item := range small {
			est := item.size
			if est <= 0 {
				est = 16 << 10
			}
			if len(batch) > 0 && (len(batch) >= streamReadFilesBatchMaxFiles || batchBytes+est > streamReadFilesBatchMaxBytes) {
				edgeBatches = append(edgeBatches, batch)
				batch, batchBytes = nil, 0
			}
			batch = append(batch, item)
			batchBytes += est
		}
		if len(batch) > 0 {
			edgeBatches = append(edgeBatches, batch)
		}

		sg, sgCtx := errgroup.WithContext(ctx)
		sg.SetLimit(streamReadFilesWorkers)
		for _, b := range edgeBatches {
			batchItems := b
			sg.Go(func() error {
				if edgeDisabled != nil && edgeDisabled.Load() {
					addRemaining(batchItems...)
					return nil
				}
				hashes := make([]string, len(batchItems))
				for i, item := range batchItems {
					hashes[i] = item.contentHash
				}
				found, _, err := edge.GetBlobsBatch(sgCtx, hashes)
				if err != nil {
					if errors.Is(err, context.Canceled) {
						return err
					}
					if transfer.ShouldDisableEdge(err) {
						if edgeDisabled != nil {
							edgeDisabled.Store(true)
						}
						transfer.MarkEdgeUnavailable(edge)
					}
					addRemaining(batchItems...)
					return nil
				}
				for _, item := range batchItems {
					data, ok := found[item.contentHash]
					if !ok {
						addRemaining(item)
						continue
					}
					cached, putErr := cache.PutBytes(data)
					if putErr != nil {
						return putErr
					}
					if cached.ContentHash != item.contentHash {
						return fmt.Errorf("check tree content hash mismatch for %s: got %s, want %s", item.logicalPath, cached.ContentHash, item.contentHash)
					}
				}
				return nil
			})
		}
		if err := sg.Wait(); err != nil {
			return nil, err
		}
	}

	return remaining, nil
}

func (c CheckTreeRepoClient) fetchMissingTreeBlobs(
	ctx context.Context,
	cache *clientcache.ObjectCache,
	rootTreeID string,
	missing []missingTreeBlob,
) error {
	if len(missing) == 0 {
		return nil
	}
	if edge, edgeDisabled := c.resolveEdge(ctx); edge != nil {
		rem, err := c.fetchMissingTreeBlobsViaEdge(ctx, edge, edgeDisabled, cache, missing)
		if err != nil {
			return err
		}
		missing = rem
		if len(missing) == 0 {
			return nil
		}
	}
	var batches [][]missingTreeBlob
	var batch []missingTreeBlob
	var batchBytes int64
	for _, item := range missing {
		est := item.size
		if est <= 0 {
			est = 16 << 10
		}
		if len(batch) > 0 && (len(batch) >= streamReadFilesBatchMaxFiles || batchBytes+est > streamReadFilesBatchMaxBytes) {
			batches = append(batches, batch)
			batch, batchBytes = nil, 0
		}
		batch = append(batch, item)
		batchBytes += est
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}

	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(streamReadFilesWorkers)
	for _, b := range batches {
		batchItems := b
		g.Go(func() error {
			return c.fetchMissingBlobBatch(groupCtx, cache, rootTreeID, batchItems)
		})
	}
	return g.Wait()
}

func (c CheckTreeRepoClient) fetchMissingBlobBatch(
	ctx context.Context,
	cache *clientcache.ObjectCache,
	rootTreeID string,
	batch []missingTreeBlob,
) error {
	if len(batch) == 0 {
		return nil
	}
	paths := make([]string, len(batch))
	for i, item := range batch {
		paths[i] = item.logicalPath
	}
	res, err := c.ReadFiles(ctx, &corev1.ReadFilesRequest{
		RootTreeId: rootTreeID,
		Paths:      paths,
	}, grpc.UseCompressor(grpccomp.ZstdName))
	if err != nil {
		code := grpcstatus.Code(err)
		if code == codes.Unimplemented {
			return errBatchReadUnimplemented
		}
		if code == codes.ResourceExhausted {
			if len(batch) > 1 {
				mid := len(batch) / 2
				if err := c.fetchMissingBlobBatch(ctx, cache, rootTreeID, batch[:mid]); err != nil {
					return err
				}
				return c.fetchMissingBlobBatch(ctx, cache, rootTreeID, batch[mid:])
			}
			// Single large file exceeded ReadFiles batch byte cap: fall back to ReadFile.
			item := batch[0]
			readRes, singleErr := c.ReadFile(ctx, &corev1.ReadFileRequest{
				RootTreeId: rootTreeID,
				Path:       item.logicalPath,
			}, grpc.UseCompressor(grpccomp.ZstdName))
			if singleErr != nil {
				return singleErr
			}
			cached, putErr := cache.PutBytes(readRes.GetData())
			if putErr != nil {
				return putErr
			}
			if cached.ContentHash != item.contentHash {
				return fmt.Errorf("check tree content hash mismatch for %s: got %s, want %s", item.logicalPath, cached.ContentHash, item.contentHash)
			}
			return nil
		}
		return err
	}

	files := res.GetFiles()
	if len(files) == len(batch) {
		for i, item := range batch {
			cached, putErr := cache.PutBytes(files[i].GetData())
			if putErr != nil {
				return putErr
			}
			if cached.ContentHash != item.contentHash {
				return fmt.Errorf("check tree content hash mismatch for %s: got %s, want %s", item.logicalPath, cached.ContentHash, item.contentHash)
			}
		}
		return nil
	}
	byPath := make(map[string][]byte, len(files))
	for _, f := range files {
		byPath[c.LogicalPath(f.GetPath())] = f.GetData()
		byPath[f.GetPath()] = f.GetData()
	}
	for _, item := range batch {
		data, ok := byPath[item.logicalPath]
		if !ok {
			data, ok = byPath[c.StoragePath(item.logicalPath)]
		}
		if !ok {
			return fmt.Errorf("server omitted requested file %s from ReadFiles response", item.logicalPath)
		}
		cached, putErr := cache.PutBytes(data)
		if putErr != nil {
			return putErr
		}
		if cached.ContentHash != item.contentHash {
			return fmt.Errorf("check tree content hash mismatch for %s: got %s, want %s", item.logicalPath, cached.ContentHash, item.contentHash)
		}
	}
	return nil
}

func treeCheckoutError(err error) error {
	switch grpcstatus.Code(err) {
	case codes.Unimplemented, codes.InvalidArgument:
		return ErrNoTreeCheckout
	}
	return err
}
