package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/contracts/edgeclient"
	"gitslice.io/gitslice/contracts/grpccomp"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// RepoClient is the batched-read subset of RepositoryServiceClient that Manager needs.
type RepoClient interface {
	ReadFiles(ctx context.Context, in *corev1.ReadFilesRequest, opts ...grpc.CallOption) (*corev1.ReadFilesResponse, error)
}

type fileReader interface {
	ReadFile(ctx context.Context, in *corev1.ReadFileRequest, opts ...grpc.CallOption) (*corev1.ReadFileResponse, error)
}

type pathResolver interface {
	ResolvePath(ctx context.Context, in *corev1.ResolvePathRequest, opts ...grpc.CallOption) (*corev1.ResolvePathResponse, error)
}

// Manager unifies batched ReadFiles / ReadBlobStream downloads into the
// client object cache (preferring the immutable /v1/objects/* edge HTTP data
// plane when configured) and GetBlobStatus + UploadBlobs uploads across CLI commands.
type Manager struct {
	Repo     RepoClient
	Blob     corev1.BlobServiceClient
	SliceRef *corev1.SliceRef
	Cache    *clientcache.ObjectCache
	Edge     *edgeclient.Client

	edgeDisabled atomic.Bool
}

// NewManager constructs a transfer Manager.
func NewManager(
	repo RepoClient,
	blob corev1.BlobServiceClient,
	sliceRef *corev1.SliceRef,
	cache *clientcache.ObjectCache,
) *Manager {
	return &Manager{
		Repo:     repo,
		Blob:     blob,
		SliceRef: sliceRef,
		Cache:    cache,
	}
}

// EdgeDisabled reports whether the Manager tripped its edge read circuit breaker
// after encountering an unsupported or unavailable /v1/objects/* endpoint.
func (tm *Manager) EdgeDisabled() bool {
	return tm != nil && tm.edgeDisabled.Load()
}

func (tm *Manager) edgeAvailable() bool {
	return tm != nil && tm.Edge != nil && !tm.edgeDisabled.Load()
}

func (tm *Manager) noteEdgeError(err error) {
	if ShouldDisableEdge(err) {
		tm.edgeDisabled.Store(true)
		MarkEdgeUnavailable(tm.Edge)
	}
}

// FetchRequest specifies targets to fetch into the object cache.
type FetchRequest struct {
	CommitID             string
	RootTreeID           string
	Targets              []RemoteReadTarget
	SkipExistingCheck    bool
	VerifyExistingHashes bool
	Workers              int
}

// FetchResult summarizes fetched files and returns bytes for unhashed targets.
type FetchResult struct {
	UnhashedData map[string][]byte
	FetchedFiles int
	FetchedBytes int64
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// FetchFilesToCache fetches targets into tm.Cache using bounded batched fetches
// (preferring Edge /v1/objects/blobs:batch with transparent ReadFiles fallback)
// for small files and Edge /v1/objects/blobs/{id} (with 307 presigned redirects)
// or ReadBlobStream for large files.
func (tm *Manager) FetchFilesToCache(ctx context.Context, req FetchRequest) (FetchResult, error) {
	res := FetchResult{
		UnhashedData: map[string][]byte{},
	}
	if (req.CommitID == "" && req.RootTreeID == "") || len(req.Targets) == 0 || (tm.Repo == nil && tm.Blob == nil && tm.Edge == nil) {
		return res, nil
	}

	var large []RemoteReadTarget
	var small []RemoteReadTarget
	seenHashes := map[string]struct{}{}
	seenPaths := map[string]struct{}{}

	for _, t := range req.Targets {
		if t.Path == "" && t.ContentHash == "" {
			continue
		}
		if t.ContentHash != "" {
			if _, ok := seenHashes[t.ContentHash]; ok {
				continue
			}
			if !req.SkipExistingCheck && tm.Cache != nil && tm.Cache.Exists(t.ContentHash) {
				if req.VerifyExistingHashes {
					if _, ok, err := ReadVerifiedCachedBytes(tm.Cache, t.ContentHash); err == nil && ok {
						seenHashes[t.ContentHash] = struct{}{}
						continue
					}
				} else {
					seenHashes[t.ContentHash] = struct{}{}
					continue
				}
			}
			seenHashes[t.ContentHash] = struct{}{}
		} else {
			if _, ok := seenPaths[t.Path]; ok {
				continue
			}
			seenPaths[t.Path] = struct{}{}
		}

		if (t.Path == "" && t.ContentHash != "") || (t.Size > StreamThresholdBytes && (tm.Blob != nil || tm.edgeAvailable()) && t.ContentHash != "") {
			large = append(large, t)
			continue
		}
		small = append(small, t)
	}

	var mu sync.Mutex
	if len(large) > 0 {
		largeGroup, largeCtx := errgroup.WithContext(ctx)
		largeLimit := LargeDownloadWorkers
		if len(large) < largeLimit {
			largeLimit = len(large)
		}
		largeGroup.SetLimit(largeLimit)
		for _, t := range large {
			target := t
			largeGroup.Go(func() error {
				nBytes, fetched, err := tm.streamTargetToCache(largeCtx, req.CommitID, req.RootTreeID, target)
				if err != nil {
					return err
				}
				if fetched {
					mu.Lock()
					res.FetchedFiles++
					res.FetchedBytes += nBytes
					mu.Unlock()
				}
				return nil
			})
		}
		if err := largeGroup.Wait(); err != nil {
			return res, err
		}
	}

	if len(small) == 0 {
		return res, nil
	}

	var batches [][]RemoteReadTarget
	var batch []RemoteReadTarget
	var batchBytes int64
	for _, t := range small {
		estSize := t.Size
		if estSize <= 0 {
			estSize = 16 << 10
		}
		if len(batch) > 0 && (len(batch) >= BatchFiles || batchBytes+estSize > BatchBytes) {
			batches = append(batches, batch)
			batch, batchBytes = nil, 0
		}
		batch = append(batch, t)
		batchBytes += estSize
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}

	workers := req.Workers
	if workers <= 0 {
		workers = BatchWorkers
	}

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(workers)
	for _, b := range batches {
		batchTargets := b
		group.Go(func() error {
			return tm.fetchBatch(groupCtx, req.CommitID, req.RootTreeID, batchTargets, &mu, &res)
		})
	}
	if err := group.Wait(); err != nil {
		return res, err
	}
	return res, nil
}

func (tm *Manager) fetchBatchViaEdge(
	ctx context.Context,
	targets []RemoteReadTarget,
	mu *sync.Mutex,
	out *FetchResult,
) ([]RemoteReadTarget, error) {
	hashes := make([]string, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for _, t := range targets {
		if !IsValidEdgeObjectID(t.ContentHash) {
			continue
		}
		if _, dup := seen[t.ContentHash]; dup {
			continue
		}
		seen[t.ContentHash] = struct{}{}
		hashes = append(hashes, t.ContentHash)
	}
	if len(hashes) == 0 {
		return targets, nil
	}

	found, _, err := tm.Edge.GetBlobsBatch(ctx, hashes)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		tm.noteEdgeError(err)
		return targets, nil
	}

	remaining := make([]RemoteReadTarget, 0)
	for _, t := range targets {
		if !IsValidEdgeObjectID(t.ContentHash) {
			remaining = append(remaining, t)
			continue
		}
		data, ok := found[t.ContentHash]
		if !ok {
			remaining = append(remaining, t)
			continue
		}
		if _, putErr := PutVerifiedCachedBytes(tm.Cache, t.Path, t.ContentHash, data); putErr != nil {
			return nil, putErr
		}
		mu.Lock()
		out.FetchedFiles++
		out.FetchedBytes += int64(len(data))
		mu.Unlock()
	}
	return remaining, nil
}

func (tm *Manager) fetchBatch(
	ctx context.Context,
	commitID, rootTreeID string,
	targets []RemoteReadTarget,
	mu *sync.Mutex,
	out *FetchResult,
) error {
	if tm.edgeAvailable() && len(targets) > 0 {
		remaining, edgeErr := tm.fetchBatchViaEdge(ctx, targets, mu, out)
		if edgeErr != nil {
			return edgeErr
		}
		targets = remaining
		if len(targets) == 0 {
			return nil
		}
	}
	if tm.Repo == nil {
		if tm.Blob == nil {
			return fmt.Errorf("cannot fetch %d remaining file(s) without repository or blob client", len(targets))
		}
		for _, t := range targets {
			if t.ContentHash != "" && tm.Cache != nil {
				nBytes, err := tm.streamBlobToCache(ctx, t.ContentHash, t.ContentHash, t.Path)
				if err != nil {
					return err
				}
				mu.Lock()
				out.FetchedFiles++
				out.FetchedBytes += nBytes
				mu.Unlock()
				continue
			}
			return fmt.Errorf("cannot fetch %s without repository client", firstNonEmpty(t.Path, t.ContentHash))
		}
		return nil
	}

	paths := make([]string, len(targets))
	for i, t := range targets {
		paths[i] = t.Path
	}
	var res *corev1.ReadFilesResponse
	err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
		var callErr error
		res, callErr = tm.Repo.ReadFiles(ctx, &corev1.ReadFilesRequest{
			CommitId:   commitID,
			RootTreeId: rootTreeID,
			Paths:      paths,
			Slice:      tm.SliceRef,
		}, grpc.UseCompressor(grpccomp.ZstdName))
		return callErr
	})
	if err != nil {
		code := grpcstatus.Code(err)
		if code == codes.Unimplemented || code == codes.ResourceExhausted || code == codes.NotFound {
			for _, t := range targets {
				if t.ContentHash != "" && tm.Cache != nil {
					nBytes, ok, singleErr := tm.fetchSingleTargetToCache(ctx, commitID, rootTreeID, t)
					if singleErr != nil {
						return singleErr
					}
					if ok {
						mu.Lock()
						out.FetchedFiles++
						out.FetchedBytes += nBytes
						mu.Unlock()
					}
					continue
				}
				data, ok, singleErr := tm.FetchSingleTarget(ctx, commitID, rootTreeID, t)
				if singleErr != nil {
					return singleErr
				}
				if ok {
					mu.Lock()
					out.FetchedFiles++
					out.FetchedBytes += int64(len(data))
					if t.ContentHash == "" {
						out.UnhashedData[t.Path] = data
					}
					mu.Unlock()
				}
			}
			return nil
		}
		return err
	}

	files := res.GetFiles()
	if len(files) != len(targets) {
		byPath := make(map[string][]byte, len(files))
		for _, f := range files {
			byPath[f.GetPath()] = f.GetData()
		}
		for _, t := range targets {
			data, ok := byPath[t.Path]
			if !ok {
				return fmt.Errorf("server omitted requested file %s from ReadFiles response", t.Path)
			}
			if _, err := PutVerifiedCachedBytes(tm.Cache, t.Path, t.ContentHash, data); err != nil {
				return err
			}
			mu.Lock()
			out.FetchedFiles++
			out.FetchedBytes += int64(len(data))
			if t.ContentHash == "" {
				out.UnhashedData[t.Path] = data
			}
			mu.Unlock()
		}
		return nil
	}

	for i, t := range targets {
		data := files[i].GetData()
		if _, err := PutVerifiedCachedBytes(tm.Cache, t.Path, t.ContentHash, data); err != nil {
			return err
		}
		mu.Lock()
		out.FetchedFiles++
		out.FetchedBytes += int64(len(data))
		if t.ContentHash == "" {
			out.UnhashedData[t.Path] = data
		}
		mu.Unlock()
	}
	return nil
}

// streamBlobToCache streams a single blob directly from ReadBlobStream into
// tm.Cache via PutReader without buffering the entire payload in memory.
func (tm *Manager) streamBlobToCache(ctx context.Context, contentHash, expectedHash, pathLabel string) (int64, error) {
	if expectedHash == "" {
		expectedHash = contentHash
	}
	var cachedSize int64
	err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
		stream, callErr := tm.Blob.ReadBlobStream(ctx, &corev1.ReadBlobStreamRequest{
			Slice:       tm.SliceRef,
			ContentHash: contentHash,
		})
		if callErr != nil {
			return callErr
		}
		cached, putErr := tm.Cache.PutReader(NewBlobStreamReader(stream))
		if putErr != nil {
			return putErr
		}
		if expectedHash != "" && cached.ContentHash != expectedHash {
			return fmt.Errorf("content hash mismatch for %s: got %s, want %s", firstNonEmpty(pathLabel, expectedHash), cached.ContentHash, expectedHash)
		}
		cachedSize = cached.Size
		return nil
	})
	if err != nil {
		return 0, err
	}
	return cachedSize, nil
}

func (tm *Manager) streamTargetToCache(
	ctx context.Context,
	commitID, rootTreeID string,
	target RemoteReadTarget,
) (int64, bool, error) {
	if tm.edgeAvailable() && IsValidEdgeObjectID(target.ContentHash) && target.Size <= MaxEdgeBlobBytes {
		data, err := tm.Edge.GetBlob(ctx, target.ContentHash)
		if err == nil {
			if _, putErr := PutVerifiedCachedBytes(tm.Cache, target.Path, target.ContentHash, data); putErr != nil {
				return 0, false, putErr
			}
			return int64(len(data)), true, nil
		}
		if errors.Is(err, context.Canceled) {
			return 0, false, err
		}
		tm.noteEdgeError(err)
		if tm.Blob == nil && target.Path == "" {
			return 0, false, err
		}
	}
	if tm.Blob != nil && target.ContentHash != "" && tm.Cache != nil {
		cachedSize, err := tm.streamBlobToCache(ctx, target.ContentHash, target.ContentHash, target.Path)
		if err == nil {
			return cachedSize, true, nil
		}
		if grpcstatus.Code(err) != codes.NotFound && grpcstatus.Code(err) != codes.Unimplemented || target.Path == "" {
			return 0, false, err
		}
	}
	if target.Path == "" {
		return 0, false, fmt.Errorf("cannot fetch hash-only target %s without BlobServiceClient", target.ContentHash)
	}
	if tm.Cache != nil && target.ContentHash != "" {
		return tm.fetchSingleTargetToCache(ctx, commitID, rootTreeID, target)
	}
	data, ok, err := tm.FetchSingleTarget(ctx, commitID, rootTreeID, target)
	return int64(len(data)), ok, err
}

// fetchSingleTargetToCache stores one target into tm.Cache without keeping a
// multi-GB []byte buffer in RAM for streamed blobs.
func (tm *Manager) fetchSingleTargetToCache(
	ctx context.Context,
	commitID, rootTreeID string,
	target RemoteReadTarget,
) (int64, bool, error) {
	if tm.Blob != nil && target.ContentHash != "" && tm.Cache != nil {
		cachedSize, err := tm.streamBlobToCache(ctx, target.ContentHash, target.ContentHash, target.Path)
		if err == nil {
			return cachedSize, true, nil
		}
		if grpcstatus.Code(err) != codes.NotFound && grpcstatus.Code(err) != codes.Unimplemented {
			return 0, false, err
		}
	}
	reader, ok := tm.Repo.(fileReader)
	if !ok || tm.Repo == nil {
		return 0, false, fmt.Errorf("repository client cannot read %s", target.Path)
	}
	var read *corev1.ReadFileResponse
	err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
		var callErr error
		read, callErr = reader.ReadFile(ctx, &corev1.ReadFileRequest{
			CommitId:   commitID,
			RootTreeId: rootTreeID,
			Path:       target.Path,
			Slice:      tm.SliceRef,
		}, grpc.UseCompressor(grpccomp.ZstdName))
		return callErr
	})
	resolver, canResolve := tm.Repo.(pathResolver)
	if grpcstatus.Code(err) == codes.ResourceExhausted && tm.Blob != nil && canResolve {
		resolved, resErr := resolver.ResolvePath(ctx, &corev1.ResolvePathRequest{
			CommitId: commitID,
			Path:     target.Path,
			Slice:    tm.SliceRef,
		})
		if grpcstatus.Code(resErr) == codes.NotFound {
			return 0, false, nil
		}
		if resErr != nil {
			return 0, false, resErr
		}
		hash := resolved.GetEntry().GetContentHash()
		if hash == "" {
			return 0, false, err
		}
		expected := target.ContentHash
		if expected == "" {
			expected = hash
		}
		cachedSize, streamErr := tm.streamBlobToCache(ctx, hash, expected, target.Path)
		if streamErr != nil {
			return 0, false, streamErr
		}
		return cachedSize, true, nil
	}
	if grpcstatus.Code(err) == codes.NotFound {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	data := read.GetData()
	if _, verifyErr := PutVerifiedCachedBytes(tm.Cache, target.Path, target.ContentHash, data); verifyErr != nil {
		return 0, false, verifyErr
	}
	return int64(len(data)), true, nil
}

// FetchSingleTarget reads one file via Edge, blob stream, or unary ReadFile.
// When tm.Cache is configured, ReadBlobStream writes directly into
// tm.Cache.PutReader via streamBlobToCache instead of buffering through
// ReadBlobStreamBytes.
func (tm *Manager) FetchSingleTarget(
	ctx context.Context,
	commitID, rootTreeID string,
	target RemoteReadTarget,
) ([]byte, bool, error) {
	if tm.edgeAvailable() && IsValidEdgeObjectID(target.ContentHash) && target.Size <= MaxEdgeBlobBytes {
		data, err := tm.Edge.GetBlob(ctx, target.ContentHash)
		if err == nil {
			if _, verifyErr := PutVerifiedCachedBytes(tm.Cache, target.Path, target.ContentHash, data); verifyErr != nil {
				return nil, false, verifyErr
			}
			return data, true, nil
		}
		if errors.Is(err, context.Canceled) {
			return nil, false, err
		}
		tm.noteEdgeError(err)
	}
	if tm.Blob != nil && target.ContentHash != "" {
		if tm.Cache != nil {
			_, err := tm.streamBlobToCache(ctx, target.ContentHash, target.ContentHash, target.Path)
			if err == nil {
				data, readErr := tm.Cache.Read(target.ContentHash)
				if readErr != nil {
					return nil, false, readErr
				}
				return data, true, nil
			}
			if grpcstatus.Code(err) != codes.NotFound && grpcstatus.Code(err) != codes.Unimplemented {
				return nil, false, err
			}
		} else {
			data, err := ReadBlobStreamBytes(ctx, tm.Blob, tm.SliceRef, target.ContentHash, 0, 0)
			if err == nil {
				if _, verifyErr := PutVerifiedCachedBytes(tm.Cache, target.Path, target.ContentHash, data); verifyErr != nil {
					return nil, false, verifyErr
				}
				return data, true, nil
			}
			if grpcstatus.Code(err) != codes.NotFound && grpcstatus.Code(err) != codes.Unimplemented {
				return nil, false, err
			}
		}
	}
	reader, ok := tm.Repo.(fileReader)
	if !ok || tm.Repo == nil {
		return nil, false, fmt.Errorf("repository client cannot read %s", target.Path)
	}
	var read *corev1.ReadFileResponse
	err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
		var callErr error
		read, callErr = reader.ReadFile(ctx, &corev1.ReadFileRequest{
			CommitId:   commitID,
			RootTreeId: rootTreeID,
			Path:       target.Path,
			Slice:      tm.SliceRef,
		}, grpc.UseCompressor(grpccomp.ZstdName))
		return callErr
	})
	resolver, canResolve := tm.Repo.(pathResolver)
	if grpcstatus.Code(err) == codes.ResourceExhausted && tm.Blob != nil && canResolve {
		resolved, resErr := resolver.ResolvePath(ctx, &corev1.ResolvePathRequest{
			CommitId: commitID,
			Path:     target.Path,
			Slice:    tm.SliceRef,
		})
		if grpcstatus.Code(resErr) == codes.NotFound {
			return nil, false, nil
		}
		if resErr != nil {
			return nil, false, resErr
		}
		hash := resolved.GetEntry().GetContentHash()
		if hash == "" {
			return nil, false, err
		}
		expected := target.ContentHash
		if expected == "" {
			expected = hash
		}
		if tm.Cache != nil {
			if _, streamErr := tm.streamBlobToCache(ctx, hash, expected, target.Path); streamErr != nil {
				return nil, false, streamErr
			}
			data, readErr := tm.Cache.Read(expected)
			if readErr != nil {
				return nil, false, readErr
			}
			return data, true, nil
		}
		data, streamErr := ReadBlobStreamBytes(ctx, tm.Blob, tm.SliceRef, hash, 0, 0)
		if streamErr != nil {
			return nil, false, streamErr
		}
		if _, verifyErr := PutVerifiedCachedBytes(tm.Cache, target.Path, expected, data); verifyErr != nil {
			return nil, false, verifyErr
		}
		return data, true, nil
	}
	if grpcstatus.Code(err) == codes.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	data := read.GetData()
	if _, verifyErr := PutVerifiedCachedBytes(tm.Cache, target.Path, target.ContentHash, data); verifyErr != nil {
		return nil, false, verifyErr
	}
	return data, true, nil
}

// BlobUploadSource describes how to read or stream a local/in-memory blob for upload.
type BlobUploadSource struct {
	Size       int64
	ReadBytes  func() ([]byte, error)
	OpenReader func() (io.ReadCloser, int64, error)
}

// BlobBytesSources builds upload sources from an in-memory hash->bytes map.
func BlobBytesSources(byHash map[string][]byte) map[string]BlobUploadSource {
	out := make(map[string]BlobUploadSource, len(byHash))
	for hash, data := range byHash {
		d := data
		out[hash] = BlobUploadSource{
			Size:      int64(len(d)),
			ReadBytes: func() ([]byte, error) { return d, nil },
			OpenReader: func() (io.ReadCloser, int64, error) {
				return io.NopCloser(bytes.NewReader(d)), int64(len(d)), nil
			},
		}
	}
	return out
}

// BlobLocalFileSources builds upload sources from local file references.
func BlobLocalFileSources(files []LocalFileRef) map[string]BlobUploadSource {
	out := make(map[string]BlobUploadSource, len(files))
	for _, f := range files {
		if f.ContentHash == "" {
			continue
		}
		if _, exists := out[f.ContentHash]; exists {
			continue
		}
		file := f
		out[file.ContentHash] = BlobUploadSource{
			Size:      file.Size,
			ReadBytes: func() ([]byte, error) { return os.ReadFile(file.LocalPath) },
			OpenReader: func() (io.ReadCloser, int64, error) {
				rc, err := os.Open(file.LocalPath)
				if err != nil {
					return nil, 0, err
				}
				info, err := rc.Stat()
				if err != nil {
					rc.Close()
					return nil, 0, err
				}
				return rc, info.Size(), nil
			},
		}
	}
	return out
}

// AttachAndUploadBlobs checks GetBlobStatus (State == "available"), uploads any
// missing blobs in compressed UploadBlobs batches (or UploadBlob streams for
// large blobs), and populates BlobId on every non-delete/non-rename FileEdit.
func (tm *Manager) AttachAndUploadBlobs(
	ctx context.Context,
	edits []*corev1.FileEdit,
	sources map[string]BlobUploadSource,
	workingFiles map[string]WorkingFileRef,
	concurrency int,
) (AttachStats, error) {
	var stats AttachStats
	hashSet := map[string]struct{}{}
	for _, edit := range edits {
		if edit == nil || edit.Op == "delete" || edit.Op == "rename" || edit.BlobId != "" || edit.ContentHash == "" {
			continue
		}
		hashSet[edit.ContentHash] = struct{}{}
	}
	if len(hashSet) == 0 {
		return stats, nil
	}

	hashes := make([]string, 0, len(hashSet))
	for hash := range hashSet {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	stats.RequiredBlobs = len(hashes)

	blobIDs := map[string]string{}
	statusStarted := time.Now()
	const statusBatchSize = 512
	for start := 0; start < len(hashes); start += statusBatchSize {
		end := min(start+statusBatchSize, len(hashes))
		var status *corev1.GetBlobStatusResponse
		err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
			var callErr error
			status, callErr = tm.Blob.GetBlobStatus(ctx, &corev1.GetBlobStatusRequest{
				ContentHashes: hashes[start:end],
				Slice:         tm.SliceRef,
			})
			return callErr
		})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unimplemented {
				break
			}
			stats.StatusDuration = time.Since(statusStarted)
			return stats, err
		}
		for _, record := range status.GetBlobs() {
			if record.GetId() != "" && record.GetState() == "available" {
				blobIDs[record.GetContentHash()] = record.GetId()
			}
		}
	}
	stats.StatusDuration = time.Since(statusStarted)
	stats.AvailableBlobs = len(blobIDs)

	missing := make([]string, 0, len(hashes)-len(blobIDs))
	for _, hash := range hashes {
		if blobIDs[hash] != "" {
			continue
		}
		missing = append(missing, hash)
	}
	if len(missing) > 0 {
		stats.UploadWorkers = BoundedUploadConcurrency(concurrency, len(missing))
	}

	filesByHash := map[string]WorkingFileRef{}
	for _, edit := range edits {
		if edit == nil || edit.ContentHash == "" {
			continue
		}
		if wf, ok := workingFiles[edit.Path]; ok && wf.AbsPath != "" {
			if _, exists := filesByHash[edit.ContentHash]; !exists {
				filesByHash[edit.ContentHash] = wf
			}
		}
	}

	pending := make([]pendingBlobUpload, 0, len(missing))
	for _, hash := range missing {
		h := hash
		if src, ok := sources[h]; ok {
			pending = append(pending, pendingBlobUpload{
				hash: h,
				size: src.Size,
				read: src.ReadBytes,
				uploadOne: func() (*corev1.UploadBlobResponse, error) {
					return tm.uploadFromSource(ctx, h, src)
				},
			})
			continue
		}
		if wf, ok := directLargeWorkingFile(tm.Cache, h, filesByHash); ok {
			pending = append(pending, pendingBlobUpload{
				hash: h,
				size: wf.size,
				read: func() ([]byte, error) { return os.ReadFile(wf.absPath) },
				uploadOne: func() (*corev1.UploadBlobResponse, error) {
					return uploadLargeWorkingFile(ctx, tm.Blob, tm.SliceRef, h, wf.absPath)
				},
			})
			continue
		}
		if tm.Cache == nil {
			return stats, fmt.Errorf("missing blob upload source and object cache for hash %s", h)
		}
		if err := ensureCachedBlobFromWorkingFile(tm.Cache, h, filesByHash); err != nil {
			return stats, err
		}
		cachePath, err := tm.Cache.Path(h)
		if err != nil {
			return stats, err
		}
		info, err := os.Stat(cachePath)
		if err != nil {
			return stats, fmt.Errorf("stat cached object %s: %w", h, err)
		}
		pending = append(pending, pendingBlobUpload{
			hash: h,
			size: info.Size(),
			read: func() ([]byte, error) { return tm.Cache.Read(h) },
			uploadOne: func() (*corev1.UploadBlobResponse, error) {
				return uploadCachedBlob(ctx, tm.Blob, tm.SliceRef, tm.Cache, h)
			},
		})
	}

	uploadStarted := time.Now()
	uploaded, err := uploadBlobsInBatches(ctx, tm.Blob, tm.SliceRef, pending, stats.UploadWorkers)
	stats.UploadDuration = time.Since(uploadStarted)
	for hash, response := range uploaded {
		if response == nil || response.GetBlobId() == "" {
			continue
		}
		blobIDs[hash] = response.GetBlobId()
		stats.UploadedBlobs++
		stats.UploadedBytes += response.GetSize()
	}
	if err != nil {
		return stats, err
	}

	for _, edit := range edits {
		if edit == nil || edit.Op == "delete" || edit.Op == "rename" || edit.BlobId != "" {
			continue
		}
		blobID := blobIDs[edit.ContentHash]
		if blobID == "" {
			label := firstNonEmpty(edit.Path, edit.ContentHash)
			return stats, fmt.Errorf("blob upload did not return blob id for %s", label)
		}
		edit.BlobId = blobID
	}
	return stats, nil
}

func (tm *Manager) uploadFromSource(ctx context.Context, hash string, src BlobUploadSource) (*corev1.UploadBlobResponse, error) {
	if src.OpenReader != nil && src.Size > StreamThresholdBytes {
		var resp *corev1.UploadBlobResponse
		var usedStream bool
		err := RetryTransient(ctx, DefaultRPCMaxAttempts, func() error {
			rc, size, openErr := src.OpenReader()
			if openErr != nil {
				return openErr
			}
			defer rc.Close()
			if size <= StreamThresholdBytes {
				return nil
			}
			usedStream = true
			var callErr error
			resp, callErr = UploadBlobReader(ctx, tm.Blob, tm.SliceRef, hash, size, rc)
			return callErr
		})
		if err != nil {
			return nil, err
		}
		if usedStream {
			return resp, nil
		}
	}
	data, err := src.ReadBytes()
	if err != nil {
		return nil, err
	}
	return UploadBlobBytes(ctx, tm.Blob, tm.SliceRef, hash, data)
}
