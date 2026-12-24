package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strings"

	"gitslice.io/gitslice/cli/internal/transfer"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/grpccomp"
	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
)

// ReceivedCheckout is what a Checkout stream gave: the slice, the commit and
// the listing; any file content it sent is in the client cache.
type ReceivedCheckout struct {
	Slice    *corev1.Slice
	CommitID string
	Entries  []*corev1.TreeEntry
	// Fetched are the contents the stream brought, now in the cache.
	Fetched map[string]bool
	// FromListingCache: the entries came from this machine's listing cache.
	FromListingCache bool
	// DeltaEntries and DeltaRemoved count what the server sent when it sent
	// only the changes since a cached listing; both 0 for a whole listing.
	DeltaEntries, DeltaRemoved int
}

// ReceiveCheckoutAt reads a Checkout stream (design/28_benchmarks.md) pinned
// to a specific commit id (or head when empty). It asks for the files too only
// when the client cache is empty (a fresh machine or sandbox): a warm cache
// fetches just what it lacks, afterwards. Content goes into the cache, checked
// against its hash.
func ReceiveCheckoutAt(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache) (*ReceivedCheckout, error) {
	return ReceiveCheckoutStream(ctx, conn, ref, commitID, cache, cache.Empty())
}

// ReceiveCheckoutListing reads the listing only, never the content: what a
// lazy workspace needs (design/30_lazy_workspaces.md).
func ReceiveCheckoutListing(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, cache *clientcache.ObjectCache) (*ReceivedCheckout, error) {
	return ReceiveCheckoutStream(ctx, conn, ref, "", cache, false)
}

// ReceiveCheckoutListingAt is ReceiveCheckoutListing at a given commit.
func ReceiveCheckoutListingAt(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache) (*ReceivedCheckout, error) {
	return ReceiveCheckoutStream(ctx, conn, ref, commitID, cache, false)
}

// ReceiveCheckoutHeader resolves slice metadata and head commit ID via unary
// ResolveSlice + GetRef RPCs without opening a Checkout stream (which would
// start a full slice tree walk on the server). Used by --lazy-tree mounts.
func ReceiveCheckoutHeader(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef) (*ReceivedCheckout, error) {
	return ReceiveCheckoutHeaderAt(ctx, conn, ref, "")
}

// ReceiveCheckoutHeaderAt resolves slice metadata and commit ID (defaulting to
// the target ref head when commitID is empty) without invoking Checkout.
func ReceiveCheckoutHeaderAt(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string) (*ReceivedCheckout, error) {
	slice, err := corev1.NewSliceServiceClient(conn).ResolveSlice(ctx, &corev1.ResolveSliceRequest{
		Ref: ref,
	})
	if err != nil {
		return nil, err
	}
	resolvedCommit := strings.TrimSpace(commitID)
	if resolvedCommit == "" {
		resolvedCommit = strings.TrimSpace(slice.GetHeadCommitId())
	}
	if resolvedCommit == "" {
		head, err := corev1.NewRepositoryServiceClient(conn).GetRef(ctx, &corev1.GetRefRequest{
			RefName: model.DefaultTargetRef,
			Slice:   ref,
		})
		if err != nil {
			return nil, err
		}
		resolvedCommit = strings.TrimSpace(head.GetCommitId())
	}
	if slice.GetDefinition() == nil || resolvedCommit == "" {
		return nil, fmt.Errorf("resolved slice header is incomplete")
	}
	return &ReceivedCheckout{
		Slice:    slice,
		CommitID: resolvedCommit,
		Fetched:  map[string]bool{},
	}, nil
}

// ReceiveCheckoutStream opens a Checkout stream with listing-cache and delta support.
func ReceiveCheckoutStream(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache, includeContent bool) (*ReceivedCheckout, error) {
	return receiveCheckoutStreamWithOptions(ctx, conn, ref, commitID, cache, includeContent, true)
}

func receiveCheckoutStreamWithOptions(ctx context.Context, conn *grpc.ClientConn, ref *corev1.SliceRef, commitID string, cache *clientcache.ObjectCache, includeContent, allowDelta bool) (*ReceivedCheckout, error) {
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
	stream, err := corev1.NewRepositoryServiceClient(conn).Checkout(streamCtx, req, grpc.UseCompressor(grpccomp.ZstdName))
	if err != nil {
		return nil, err
	}
	out := &ReceivedCheckout{Fetched: map[string]bool{}}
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
			out.Slice, out.CommitID = part.Header.GetSlice(), part.Header.GetCommitId()
			delta = part.Header.GetDelta() && since != nil
			if part.Header.GetDelta() && since == nil {
				return nil, fmt.Errorf("checkout sent changes since a listing this client did not name")
			}
			workspace.RememberListingRef(cache, ref, out.Slice)
			if !includeContent {
				if since != nil && since.Matches(out.Slice, out.CommitID) {
					if entries, ok := since.LoadEntries(); ok {
						since.Touch()
						out.Entries, out.FromListingCache = entries, true
						cancel()
						if out.Slice.GetDefinition() == nil || out.CommitID == "" {
							return nil, fmt.Errorf("checkout stream ended without its header")
						}
						return out, nil
					}
					since.Remove()
				}
				if entries, ok := workspace.ReadCachedListing(cache, out.Slice, out.CommitID); ok {
					out.Entries, out.FromListingCache = entries, true
					cancel()
					if out.Slice.GetDefinition() == nil || out.CommitID == "" {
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
			out.Entries = append(out.Entries, part.Entries.GetEntries()...)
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
				out.Fetched[cached.ContentHash] = true
			}
		}
	}
	if out.Slice == nil || out.Slice.GetDefinition() == nil || out.CommitID == "" {
		return nil, fmt.Errorf("checkout stream ended without its header")
	}
	if delta {
		out.DeltaEntries, out.DeltaRemoved = len(out.Entries), len(removed)
		out.Entries = workspace.ApplyListingDelta(since.Entries, removed, out.Entries)
	}
	if !includeContent {
		workspace.WriteCachedListing(cache, out.Slice, out.CommitID, out.Entries)
	}
	return out, nil
}

var emptyBlobContentHash = objectid.RawContentHash(nil)

type cachedHydrateJob struct {
	entry   *corev1.TreeEntry
	srcPath string
	srcInfo os.FileInfo
	size    int64
}

func hydrateCloneWorkers() int {
	if runtime.GOOS == "darwin" {
		// APFS uses a coarser per-volume catalog lock than XFS allocation
		// groups; 4-8 workers saturates Apple Silicon NVMe without catalog
		// lock thrashing.
		n := runtime.GOMAXPROCS(0)
		if n < 4 {
			return 4
		}
		if n > 8 {
			return 8
		}
		return n
	}
	n := runtime.GOMAXPROCS(0) * 2
	if n < 4 {
		return 4
	}
	if n > 16 {
		return 16
	}
	return n
}

func lookupCachedEntry(cache *clientcache.ObjectCache, entry *corev1.TreeEntry) (string, os.FileInfo, int64, bool) {
	if cache == nil || entry == nil || entry.ContentHash == "" {
		return "", nil, 0, false
	}
	srcPath, info, ok := cache.Lookup(entry.ContentHash)
	if !ok {
		return "", nil, 0, false
	}
	size := info.Size()
	if entry.Size > 0 && size != entry.Size {
		return "", nil, 0, false
	}
	if entry.Size == 0 && entry.ContentHash == emptyBlobContentHash && size != 0 {
		return "", nil, 0, false
	}
	return srcPath, info, size, true
}

// materialize writes the files HydratePath found. Files the client cache has
// are cloned copy-on-write (APFS clonefile / Linux FICLONE) when the
// filesystem supports it, falling back to kernel/streamed copies; large misses
// are streamed one by one into the cache and cloned; remaining misses are
// fetched in batches (ReadFiles) and cloned from the cache.
func (h *Hydrator) materialize(ctx context.Context) error {
	var hits []cachedHydrateJob
	var largeMisses []*corev1.TreeEntry
	misses := map[string][]*corev1.TreeEntry{}
	var order []string
	for _, entry := range h.pending {
		if entry.ContentHash == "" {
			return fmt.Errorf("file %s has no content hash", entry.Path)
		}
		if srcPath, srcInfo, size, ok := lookupCachedEntry(h.cache, entry); ok {
			// Content Checkout just brought is a miss, once per content, as
			// a batch counts it.
			if first, fetched := h.fetched[entry.ContentHash]; !fetched {
				h.result.CacheHits++
			} else if first {
				h.result.CacheMisses++
				h.fetched[entry.ContentHash] = false
			}
			hits = append(hits, cachedHydrateJob{entry: entry, srcPath: srcPath, srcInfo: srcInfo, size: size})
			continue
		}
		if entry.Size > transfer.StreamThresholdBytes {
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
		// Sort by path so contiguous slices give each worker strong directory
		// locality on APFS/XFS B-tree indexes.
		sort.Slice(hits, func(i, j int) bool {
			return hits[i].entry.Path < hits[j].entry.Path
		})
		// Materialize the first hit synchronously so the filesystem's CoW
		// capability is detected once before fanning out across workers.
		if err := h.cloneCachedFile(hits[0].entry, hits[0].srcPath, hits[0].srcInfo, hits[0].size); err != nil {
			return err
		}
		if len(hits) > 1 {
			rem := hits[1:]
			hitGroup, hitCtx := errgroup.WithContext(ctx)
			workers := hydrateCloneWorkers()
			if len(rem) < workers {
				workers = len(rem)
			}
			// Partition into contiguous path ranges (zero channel overhead and
			// minimal directory-lock contention between workers).
			const recordFlushSize = 256
			for wIdx := 0; wIdx < workers; wIdx++ {
				start := (len(rem) * wIdx) / workers
				end := (len(rem) * (wIdx + 1)) / workers
				if start >= end {
					continue
				}
				sliceJobs := rem[start:end]
				hitGroup.Go(func() error {
					batch := make([]recordedHydrateFile, 0, recordFlushSize)
					for _, job := range sliceJobs {
						if err := hitCtx.Err(); err != nil {
							return err
						}
						rec, err := h.cloneCachedFileRecord(job.entry, job.srcPath, job.srcInfo, job.size)
						if err != nil {
							return err
						}
						batch = append(batch, rec)
						if len(batch) >= recordFlushSize {
							h.recordFileBatch(batch)
							batch = batch[:0]
						}
					}
					if len(batch) > 0 {
						h.recordFileBatch(batch)
					}
					return nil
				})
			}
			if err := hitGroup.Wait(); err != nil {
				return err
			}
		}
	}

	if len(largeMisses) > 0 {
		// Group duplicate large blobs by content hash so each unique >4 MiB
		// blob is streamed once, and run up to 8 large downloads in parallel.
		largeByHash := make(map[string][]*corev1.TreeEntry, len(largeMisses))
		largeOrder := make([]string, 0, len(largeMisses))
		for _, entry := range largeMisses {
			if _, seen := largeByHash[entry.ContentHash]; !seen {
				largeOrder = append(largeOrder, entry.ContentHash)
			}
			largeByHash[entry.ContentHash] = append(largeByHash[entry.ContentHash], entry)
		}
		largeGroup, largeCtx := errgroup.WithContext(ctx)
		limit := transfer.LargeDownloadWorkers
		if len(largeOrder) < limit {
			limit = len(largeOrder)
		}
		largeGroup.SetLimit(limit)
		for _, hash := range largeOrder {
			entries := largeByHash[hash]
			largeGroup.Go(func() error {
				if err := h.writeLargeFile(largeCtx, entries[0]); err != nil {
					return err
				}
				if len(entries) > 1 {
					srcPath, info, ok := h.cache.Lookup(entries[0].ContentHash)
					for _, dup := range entries[1:] {
						if ok {
							if err := h.cloneCachedFile(dup, srcPath, info, info.Size()); err != nil {
								return err
							}
						} else if err := h.writeLargeFile(largeCtx, dup); err != nil {
							return err
						}
					}
				}
				return nil
			})
		}
		if err := largeGroup.Wait(); err != nil {
			return err
		}
	}

	var batches [][]string
	var batch []string
	var batchBytes int64
	for _, hash := range order {
		size := misses[hash][0].Size
		if len(batch) > 0 && (len(batch) >= transfer.BatchFiles || batchBytes+size > transfer.BatchBytes) {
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
	group.SetLimit(transfer.BatchWorkers)
	for _, hashes := range batches {
		group.Go(func() error { return h.fetchBatch(groupCtx, hashes, misses) })
	}
	return group.Wait()
}

// fetchBatch reads one file per content hash through a transfer.Manager (which
// caches and verifies it), and materializes it to every path that has it via
// copy-on-write cloning from the cache.
func (h *Hydrator) fetchBatch(ctx context.Context, hashes []string, misses map[string][]*corev1.TreeEntry) error {
	targets := make([]transfer.RemoteReadTarget, len(hashes))
	for i, hash := range hashes {
		first := misses[hash][0]
		targets[i] = transfer.RemoteReadTarget{Path: first.Path, ContentHash: hash, Size: first.Size}
	}
	sliceRef := &corev1.SliceRef{Account: h.WS.Account, Slice: h.WS.Slice}
	tm := transfer.NewManager(h.repo, h.blob, sliceRef, h.cache)
	tm.Edge = transfer.EdgeClientFromContext(ctx)
	if _, err := tm.FetchFilesToCache(ctx, transfer.FetchRequest{CommitID: h.commitID, Targets: targets, SkipExistingCheck: true, Workers: 1}); err != nil {
		return err
	}
	for _, hash := range hashes {
		h.mu.Lock()
		h.result.CacheMisses++
		h.mu.Unlock()
		if srcPath, info, ok := h.cache.Lookup(hash); ok {
			for _, entry := range misses[hash] {
				if err := h.cloneCachedFile(entry, srcPath, info, info.Size()); err != nil {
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

func (h *Hydrator) hydrateLargeFile(ctx context.Context, entry *corev1.TreeEntry, rel string, mode uint32) (string, os.FileInfo, int64, bool, error) {
	if srcPath, info, ok := h.cache.Lookup(entry.ContentHash); ok {
		h.mu.Lock()
		h.result.CacheHits++
		h.mu.Unlock()
		target, dstInfo, cloned, err := h.writer.CloneFromFile(rel, mode, srcPath)
		if err != nil {
			return "", nil, 0, false, TranslateWorkspaceError(err)
		}
		return target, dstInfo, info.Size(), cloned, nil
	}
	sliceRef := &corev1.SliceRef{Account: h.WS.Account, Slice: h.WS.Slice}
	var cached clientcache.Object
	var err error
	if edge := transfer.EdgeClientFromContext(ctx); edge != nil && entry.ContentHash != "" && (entry.Size <= 0 || entry.Size <= transfer.MaxEdgeBlobBytes) {
		tm := transfer.NewManager(h.repo, h.blob, sliceRef, h.cache)
		tm.Edge = edge
		if _, ferr := tm.FetchFilesToCache(ctx, transfer.FetchRequest{
			CommitID:          h.commitID,
			Targets:           []transfer.RemoteReadTarget{{Path: entry.Path, ContentHash: entry.ContentHash, Size: entry.Size}},
			SkipExistingCheck: true,
			Workers:           1,
		}); ferr == nil {
			if _, info, ok := h.cache.Lookup(entry.ContentHash); ok {
				cached = clientcache.Object{ContentHash: entry.ContentHash, Size: info.Size()}
			}
		}
	}
	if cached.ContentHash == "" {
		stream, serr := h.blob.ReadBlobStream(ctx, &corev1.ReadBlobStreamRequest{
			Slice:       sliceRef,
			ContentHash: entry.ContentHash,
		})
		if serr != nil {
			return "", nil, 0, false, serr
		}
		cached, err = h.cache.PutReader(transfer.NewBlobStreamReader(stream))
		if err != nil {
			return "", nil, 0, false, err
		}
		if cached.ContentHash != entry.ContentHash {
			return "", nil, 0, false, fmt.Errorf("hydrated content hash mismatch for %s: got %s, want %s", entry.Path, cached.ContentHash, entry.ContentHash)
		}
	}
	h.mu.Lock()
	h.result.CacheMisses++
	h.mu.Unlock()
	if srcPath, _, ok := h.cache.Lookup(entry.ContentHash); ok {
		target, dstInfo, cloned, err := h.writer.CloneFromFile(rel, mode, srcPath)
		if err != nil {
			return "", nil, 0, false, TranslateWorkspaceError(err)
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
		return "", nil, 0, false, TranslateWorkspaceError(err)
	}
	return target, dstInfo, n, false, nil
}
