package runnerd

import (
	"context"
	"errors"
	"fmt"
	"io"

	clientcache "gitslice.io/gitslice/client/cache"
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
	if _, hasBatch := c.Inner.(BatchReadClient); !hasBatch {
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

func (c CheckTreeRepoClient) fetchMissingTreeBlobs(
	ctx context.Context,
	cache *clientcache.ObjectCache,
	rootTreeID string,
	missing []missingTreeBlob,
) error {
	if len(missing) == 0 {
		return nil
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
