package cli

import (
	"context"
	"errors"
	"fmt"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/internal/workspace"
	"io"
	"os"
	"runtime"

	clientcache "gitslice.io/gitslice/client/cache"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/encoding/gzip"
)

// receivedCheckout is what a Checkout stream gave: the slice, the commit and
// the listing; any file content it sent is in the client cache.
type receivedCheckout struct {
	slice    *corev1.Slice
	commitID string
	entries  []*corev1.TreeEntry
	// fetched are the contents the stream brought, now in the cache.
	fetched map[string]bool
	// fromListingCache: the entries came from this machine's listing cache.
	fromListingCache bool
	// deltaEntries and deltaRemoved count what the server sent when it sent
	// only the changes since a cached listing; both 0 for a whole listing.
	deltaEntries, deltaRemoved int
}

// receiveCheckout reads a Checkout stream (design/28_benchmarks.md). It asks
// for the files too only when the client cache is empty (a fresh machine or
// sandbox): a warm cache fetches just what it lacks, afterwards. Content goes
// into the cache, checked against its hash.
func receiveCheckout(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, cache *clientcache.ObjectCache) (*receivedCheckout, error) {
	return receiveCheckoutStream(ctx, conn, ref, "", cache, cache.Empty())
}

// receiveCheckoutListing reads the listing only, never the content: what a
// lazy workspace needs (design/30_lazy_workspaces.md).
func receiveCheckoutListing(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, cache *clientcache.ObjectCache) (*receivedCheckout, error) {
	return receiveCheckoutStream(ctx, conn, ref, "", cache, false)
}

// receiveCheckoutListingAt is receiveCheckoutListing at a given commit.
func receiveCheckoutListingAt(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache) (*receivedCheckout, error) {
	return receiveCheckoutStream(ctx, conn, ref, commitID, cache, false)
}

func receiveCheckoutStream(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache, includeContent bool) (*receivedCheckout, error) {
	return receiveCheckoutStreamWithOptions(ctx, conn, ref, commitID, cache, includeContent, true)
}

func receiveCheckoutStreamWithOptions(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache, includeContent, allowDelta bool) (*receivedCheckout, error) {
	// A listing this machine already has (same slice definition, same commit)
	// is read from the local listing cache once the header arrives, and the
	// rest of the stream is not waited for.
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req := &corev1.CheckoutRequest{Slice: ref, CommitId: commitID, IncludeContent: includeContent}
	// A listing the cache has for this slice, at any commit, lets the server
	// send only what changed since (CheckoutHeader.delta). Read only metadata
	// here so a listing-cache hit reads and unmarshals the file at most once.
	var since *workspace.ListingBase
	if !includeContent && allowDelta {
		if base, ok := workspace.NewestCachedListingMeta(cache, ref); ok {
			since = base
			req.SinceCommitId, req.SinceDefinitionHash = base.CommitID, base.DefinitionHash
		}
	}
	stream, err := corev1.NewRepositoryServiceClient(conn).Checkout(streamCtx, req, grpc.UseCompressor(gzip.Name))
	if err != nil {
		return nil, err
	}
	out := &receivedCheckout{fetched: map[string]bool{}}
	delta := false
	var removed []string
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch part := msg.GetPart().(type) {
		case *corev1.CheckoutResponse_Header:
			out.slice, out.commitID = part.Header.GetSlice(), part.Header.GetCommitId()
			delta = part.Header.GetDelta() && since != nil
			if part.Header.GetDelta() && since == nil {
				return nil, fmt.Errorf("checkout sent changes since a listing this client did not name")
			}
			workspace.RememberListingRef(cache, ref, out.slice)
			if !includeContent {
				if since != nil && since.Matches(out.slice, out.commitID) {
					if entries, ok := since.LoadEntries(); ok {
						since.Touch()
						out.entries, out.fromListingCache = entries, true
						cancel()
						if out.slice.GetDefinition() == nil || out.commitID == "" {
							return nil, fmt.Errorf("checkout stream ended without its header")
						}
						return out, nil
					}
					since.Remove()
				}
				if entries, ok := workspace.ReadCachedListing(cache, out.slice, out.commitID); ok {
					out.entries, out.fromListingCache = entries, true
					cancel()
					if out.slice.GetDefinition() == nil || out.commitID == "" {
						return nil, fmt.Errorf("checkout stream ended without its header")
					}
					return out, nil
				}
				if delta {
					if _, ok := since.LoadEntries(); !ok {
						since.Remove()
						cancel()
						return receiveCheckoutStreamWithOptions(ctx, conn, ref, commitID, cache, includeContent, false)
					}
				}
			}
		case *corev1.CheckoutResponse_Entries:
			out.entries = append(out.entries, part.Entries.GetEntries()...)
		case *corev1.CheckoutResponse_Removed:
			if !delta {
				return nil, fmt.Errorf("checkout sent removed paths outside a delta")
			}
			removed = append(removed, part.Removed.GetPaths()...)
		case *corev1.CheckoutResponse_Contents:
			for _, content := range part.Contents.GetContents() {
				cached, err := cache.PutBytes(content.GetData())
				if err != nil {
					return nil, err
				}
				if cached.ContentHash != content.GetContentHash() {
					return nil, fmt.Errorf("checkout content hash mismatch: got %s, want %s", cached.ContentHash, content.GetContentHash())
				}
				out.fetched[cached.ContentHash] = true
			}
		}
	}
	if out.slice == nil || out.slice.GetDefinition() == nil || out.commitID == "" {
		return nil, fmt.Errorf("checkout stream ended without its header")
	}
	if delta {
		out.deltaEntries, out.deltaRemoved = len(out.entries), len(removed)
		out.entries = workspace.ApplyListingDelta(since.Entries, removed, out.entries)
	}
	if !includeContent {
		workspace.WriteCachedListing(cache, out.slice, out.commitID, out.entries)
	}
	return out, nil
}

const (
	hydrateBatchFiles   = 256
	hydrateBatchBytes   = 4 << 20
	hydrateBatchWorkers = 4
)

var emptyBlobContentHash = objectid.RawContentHash(nil)

type cachedHydrateJob struct {
	entry   *corev1.TreeEntry
	srcPath string
	size    int64
}

func hydrateCloneWorkers() int {
	n := runtime.GOMAXPROCS(0) * 2
	if n < 4 {
		return 4
	}
	if n > 16 {
		return 16
	}
	return n
}

func lookupCachedEntry(cache *clientcache.ObjectCache, entry *corev1.TreeEntry) (string, int64, bool) {
	if cache == nil || entry == nil || entry.ContentHash == "" {
		return "", 0, false
	}
	srcPath, info, ok := cache.Lookup(entry.ContentHash)
	if !ok {
		return "", 0, false
	}
	size := info.Size()
	if entry.Size > 0 && size != entry.Size {
		return "", 0, false
	}
	if entry.Size == 0 && entry.ContentHash == emptyBlobContentHash && size != 0 {
		return "", 0, false
	}
	return srcPath, size, true
}

// materialize writes the files hydratePath found. Files the client cache has
// are cloned copy-on-write (APFS clonefile / Linux FICLONE) when the
// filesystem supports it, falling back to kernel/streamed copies; large misses
// are streamed one by one into the cache and cloned; remaining misses are
// fetched in batches (ReadFiles) and cloned from the cache.
func (h *workspaceHydrator) materialize(ctx context.Context) error {
	var hits []cachedHydrateJob
	var largeMisses []*corev1.TreeEntry
	misses := map[string][]*corev1.TreeEntry{}
	var order []string
	for _, entry := range h.pending {
		if entry.ContentHash == "" {
			return fmt.Errorf("file %s has no content hash", entry.Path)
		}
		if srcPath, size, ok := lookupCachedEntry(h.cache, entry); ok {
			// Content Checkout just brought is a miss, once per content, as
			// a batch counts it.
			if first, fetched := h.fetched[entry.ContentHash]; !fetched {
				h.result.CacheHits++
			} else if first {
				h.result.CacheMisses++
				h.fetched[entry.ContentHash] = false
			}
			hits = append(hits, cachedHydrateJob{entry: entry, srcPath: srcPath, size: size})
			continue
		}
		if entry.Size > blobStreamThresholdBytes {
			largeMisses = append(largeMisses, entry)
			continue
		}
		if _, seen := misses[entry.ContentHash]; !seen {
			order = append(order, entry.ContentHash)
		}
		misses[entry.ContentHash] = append(misses[entry.ContentHash], entry)
	}
	h.pending = nil

	if len(hits) > 0 {
		// Materialize the first hit synchronously so the filesystem's CoW
		// capability is detected once before fanning out across workers.
		if err := h.cloneCachedFile(hits[0].entry, hits[0].srcPath, hits[0].size); err != nil {
			return err
		}
		if len(hits) > 1 {
			hitGroup, hitCtx := errgroup.WithContext(ctx)
			workers := hydrateCloneWorkers()
			if len(hits)-1 < workers {
				workers = len(hits) - 1
			}
			jobs := make(chan cachedHydrateJob, workers*2)
			for i := 0; i < workers; i++ {
				hitGroup.Go(func() error {
					for job := range jobs {
						if err := h.cloneCachedFile(job.entry, job.srcPath, job.size); err != nil {
							return err
						}
					}
					return nil
				})
			}
		sendLoop:
			for _, job := range hits[1:] {
				select {
				case <-hitCtx.Done():
					break sendLoop
				case jobs <- job:
				}
			}
			close(jobs)
			if err := hitGroup.Wait(); err != nil {
				return err
			}
		}
	}

	for _, entry := range largeMisses {
		if err := h.writeLargeFile(ctx, entry); err != nil {
			return err
		}
	}

	var batches [][]string
	var batch []string
	var batchBytes int64
	for _, hash := range order {
		size := misses[hash][0].Size
		if len(batch) > 0 && (len(batch) >= hydrateBatchFiles || batchBytes+size > hydrateBatchBytes) {
			batches = append(batches, batch)
			batch, batchBytes = nil, 0
		}
		batch = append(batch, hash)
		batchBytes += size
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(hydrateBatchWorkers)
	for _, hashes := range batches {
		group.Go(func() error { return h.fetchBatch(groupCtx, hashes, misses) })
	}
	return group.Wait()
}

// fetchBatch reads one file per content hash through a TransferManager (which
// caches and verifies it), and materializes it to every path that has it via
// copy-on-write cloning from the cache.
func (h *workspaceHydrator) fetchBatch(ctx context.Context, hashes []string, misses map[string][]*corev1.TreeEntry) error {
	targets := make([]remoteReadTarget, len(hashes))
	for i, hash := range hashes {
		first := misses[hash][0]
		targets[i] = remoteReadTarget{Path: first.Path, ContentHash: hash, Size: first.Size}
	}
	tm := NewTransferManager(h.repo, nil, nil, h.cache)
	if _, err := tm.FetchFilesToCache(ctx, TransferFetchRequest{CommitID: h.commitID, Targets: targets, SkipExistingCheck: true, Workers: 1}); err != nil {
		return err
	}
	for _, hash := range hashes {
		h.mu.Lock()
		h.result.CacheMisses++
		h.mu.Unlock()
		if srcPath, info, ok := h.cache.Lookup(hash); ok {
			for _, entry := range misses[hash] {
				if err := h.cloneCachedFile(entry, srcPath, info.Size()); err != nil {
					return err
				}
			}
			continue
		}
		data, err := h.cache.Read(hash)
		if err != nil {
			return err
		}
		for _, entry := range misses[hash] {
			if err := h.writeFile(entry, data); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *workspaceHydrator) hydrateLargeFile(ctx context.Context, entry *corev1.TreeEntry, rel string, mode uint32) (string, os.FileInfo, int64, bool, error) {
	if srcPath, info, ok := h.cache.Lookup(entry.ContentHash); ok {
		h.mu.Lock()
		h.result.CacheHits++
		h.mu.Unlock()
		target, dstInfo, cloned, err := h.writer.CloneFromFile(rel, mode, srcPath)
		if err != nil {
			return "", nil, 0, false, translateWorkspaceError(err)
		}
		return target, dstInfo, info.Size(), cloned, nil
	}
	stream, err := h.blob.ReadBlobStream(ctx, &corev1.ReadBlobStreamRequest{
		Slice:       &corev1.SliceRef{Account: h.ws.Account, Slice: h.ws.Slice},
		ContentHash: entry.ContentHash,
	})
	if err != nil {
		return "", nil, 0, false, err
	}
	cached, err := h.cache.PutReader(newBlobStreamReader(stream))
	if err != nil {
		return "", nil, 0, false, err
	}
	if cached.ContentHash != entry.ContentHash {
		return "", nil, 0, false, fmt.Errorf("hydrated content hash mismatch for %s: got %s, want %s", entry.Path, cached.ContentHash, entry.ContentHash)
	}
	h.mu.Lock()
	h.result.CacheMisses++
	h.mu.Unlock()
	if srcPath, _, ok := h.cache.Lookup(entry.ContentHash); ok {
		target, dstInfo, cloned, err := h.writer.CloneFromFile(rel, mode, srcPath)
		if err != nil {
			return "", nil, 0, false, translateWorkspaceError(err)
		}
		return target, dstInfo, cached.Size, cloned, nil
	}
	f, err := h.cache.Open(entry.ContentHash)
	if err != nil {
		return "", nil, 0, false, err
	}
	defer f.Close()
	target, dstInfo, n, err := h.writer.WriteFromReader(rel, mode, f)
	if err != nil {
		return "", nil, 0, false, translateWorkspaceError(err)
	}
	return target, dstInfo, n, false, nil
}
