package mountd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/cli/internal/transfer"
	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	qos "gitslice.io/gitslice/contracts/qoswire"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	PrefetchMaxFile           = 64 << 10
	BatchMaxFiles             = 256
	BatchMaxBytes             = 4 << 20
	ForegroundSiblingMaxFiles = 16
	ForegroundSiblingMaxBytes = 256 << 10
	LargeFileBytes            = 4 << 20
	FetchTimeout              = 60 * time.Second
	FetchConcurrency          = 4
	OutageWindow              = 500 * time.Millisecond
)

var (
	FetchRetryBackoff    = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}
	ErrServerUnreachable = errors.New("server unreachable")
)

// FetchFunc fetches entries at commitID into the local cache.
type FetchFunc func(ctx context.Context, commitID string, entries []lazyfs.BaseEntry) (files int, bytes int64, err error)

// ContextPIDFunc extracts the caller's process ID from a request context.
// Returning 0 indicates an unknown or unattributed caller.
type ContextPIDFunc func(context.Context) uint32

type callerPIDContextKey struct{}

// WithCallerPID attaches a caller PID to ctx for per-PID read-ahead and
// process access attribution.
func WithCallerPID(ctx context.Context, pid uint32) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if pid == 0 {
		return ctx
	}
	return context.WithValue(ctx, callerPIDContextKey{}, pid)
}

// CallerPID returns the caller PID stored in ctx by WithCallerPID, or 0.
func CallerPID(ctx context.Context) uint32 {
	if ctx == nil {
		return 0
	}
	pid, _ := ctx.Value(callerPIDContextKey{}).(uint32)
	return pid
}

// Fetcher fetches content into the client cache for a mount: base files by path
// at the base commit, and content the base does not have at that path by hash.
type Fetcher struct {
	conn         *grpc.ClientConn
	slice        *corev1.SliceRef
	cache        *clientcache.ObjectCache
	fetchFn      FetchFunc
	readAheadOff bool
	pidFunc      atomic.Pointer[ContextPIDFunc]
	access       atomic.Pointer[ProcessAccessTracker]

	mu         sync.Mutex
	rootPrefix string
	commitID   string
	downUntil  time.Time
	manifest   *lazyfs.Manifest
	byHash     map[string]string
	inflight   map[string]*fetchCall
	completed  map[string]bool
	fgSem      chan struct{}
	bgSem      chan struct{}
	files      int64
	bytes      int64
	ahead      readAhead
}

type fetchCall struct {
	done chan struct{}
	err  error
}

// NewFetcher constructs a mount content Fetcher.
func NewFetcher(conn *grpc.ClientConn, slice *corev1.SliceRef, cache *clientcache.ObjectCache, manifest *lazyfs.Manifest, fetchFn FetchFunc) *Fetcher {
	commitID := ""
	if manifest != nil {
		commitID = manifest.CommitID()
	}
	f := &Fetcher{
		conn:         conn,
		slice:        slice,
		cache:        cache,
		fetchFn:      fetchFn,
		readAheadOff: os.Getenv("GS_READAHEAD") == "off",
		commitID:     commitID,
		manifest:     manifest,
		inflight:     map[string]*fetchCall{},
		completed:    map[string]bool{},
		fgSem:        make(chan struct{}, FetchConcurrency*2),
		bgSem:        make(chan struct{}, FetchConcurrency),
	}
	f.access.Store(NewProcessAccessTracker())
	return f
}

// SetRootPrefix configures the canonical root prefix stripped by flat mounts so
// remote file fetches translate VFS entry paths back to repository-global paths.
func (f *Fetcher) SetRootPrefix(prefix string) {
	f.mu.Lock()
	f.rootPrefix = normalizeRootPrefix(prefix)
	f.mu.Unlock()
}

// SetBase points the fetcher at a new base manifest.
func (f *Fetcher) SetBase(manifest *lazyfs.Manifest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.manifest, f.commitID, f.byHash, f.completed = manifest, manifest.CommitID(), nil, map[string]bool{}
	f.ahead.reset()
}

// Stats returns cumulative fetched file and byte counts.
func (f *Fetcher) Stats() (files, bytes int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.files, f.bytes
}

// AddStats adds background prefetch counts to the fetcher totals.
func (f *Fetcher) AddStats(files int, bytes int64) {
	f.mu.Lock()
	f.files += int64(files)
	f.bytes += bytes
	f.mu.Unlock()
}

// SetContextPIDFunc installs a custom extractor for caller PIDs (for example
// fusefs.CallerPID). When unset or returning 0, Fetcher falls back to
// mountd.CallerPID(ctx).
func (f *Fetcher) SetContextPIDFunc(fn ContextPIDFunc) {
	if fn == nil {
		f.pidFunc.Store(nil)
		return
	}
	f.pidFunc.Store(&fn)
}

func (f *Fetcher) callerPID(ctx context.Context) uint32 {
	if fnPtr := f.pidFunc.Load(); fnPtr != nil && *fnPtr != nil {
		if pid := (*fnPtr)(ctx); pid != 0 {
			return pid
		}
	}
	return CallerPID(ctx)
}

// AccessTracker returns the Fetcher's per-PID process access tracker, if any.
func (f *Fetcher) AccessTracker() *ProcessAccessTracker {
	if f == nil {
		return nil
	}
	return f.access.Load()
}

// SetAccessTracker replaces the Fetcher's process access tracker.
func (f *Fetcher) SetAccessTracker(tracker *ProcessAccessTracker) {
	if f == nil {
		return
	}
	f.access.Store(tracker)
}

// IsLazyManifest reports whether m is backed by an on-demand TreeLoader.
func IsLazyManifest(m *lazyfs.Manifest) bool {
	if m == nil {
		return false
	}
	if lm, ok := any(m).(interface{ IsLazy() bool }); ok {
		return lm.IsLazy()
	}
	// lazyfs.Manifest.LoadDir returns nil immediately for eager manifests
	// (loader == nil) before validating dirPath, whereas lazy manifests
	// validate dirPath first and return fs.ErrInvalid for "" without I/O.
	return errors.Is(m.LoadDir(context.Background(), ""), fs.ErrInvalid)
}

func (f *Fetcher) isLazyBase() bool {
	f.mu.Lock()
	m := f.manifest
	f.mu.Unlock()
	return IsLazyManifest(m)
}

// Fetch implements fusefs.Fetcher.
func (f *Fetcher) Fetch(ctx context.Context, p string, attr lazyfs.Attr) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	pid := f.callerPID(ctx)
	tracker := f.access.Load()
	if f.cache.Exists(attr.ContentHash) {
		if !f.readAheadOff && f.ahead.active.Load() && !f.isLazyBase() {
			f.observeRead(pid, p)
		}
		path, err := f.cache.Path(attr.ContentHash)
		if tracker != nil {
			if err != nil {
				tracker.RecordError(pid, p)
			} else {
				tracker.RecordCacheHit(pid, p)
			}
		}
		return path, false, err
	}
	if !f.readAheadOff && !f.isLazyBase() {
		f.ahead.missEpoch.Add(1)
		f.ahead.active.Store(true)
		f.observeRead(pid, p)
	}
	opID := tracker.BeginInFlight(pid, "fetch", p)
	fetched, err := f.FetchContent(ctx, p, attr.ContentHash, attr.Size)
	tracker.EndInFlight(opID)
	if err != nil {
		tracker.RecordError(pid, p)
		return "", false, err
	}
	path, err := f.cache.Path(attr.ContentHash)
	if err != nil {
		tracker.RecordError(pid, p)
		return "", false, err
	}
	if fetched {
		tracker.RecordFetch(pid, p, attr.Size)
	} else {
		tracker.RecordCacheHit(pid, p)
	}
	return path, fetched, nil
}

func waitForFetchCall(ctx context.Context, call *fetchCall) error {
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// FetchContent ensures content with hash is in the cache, returning whether it
// had to fetch from the server.
func (f *Fetcher) FetchContent(ctx context.Context, p, hash string, size int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f.cache.Exists(hash) {
		return false, nil
	}
	f.mu.Lock()
	if call := f.inflight[hash]; call != nil {
		f.mu.Unlock()
		return false, waitForFetchCall(ctx, call)
	}
	if wait := time.Until(f.downUntil); wait > 0 {
		f.mu.Unlock()
		return false, fmt.Errorf("the server is not reachable (trying again in %s): %w", wait.Round(time.Second), ErrServerUnreachable)
	}
	commitID := f.commitID
	manifest := f.manifest
	byHash := f.byHash
	if f.fgSem == nil {
		f.fgSem = make(chan struct{}, FetchConcurrency*2)
	}
	if f.bgSem == nil {
		f.bgSem = make(chan struct{}, FetchConcurrency)
	}
	fgSem := f.fgSem
	bgSem := f.bgSem
	f.mu.Unlock()

	primary, fgFiltered, bgFiltered := f.gatherCandidates(manifest, byHash, p, hash, size)

	if f.cache.Exists(hash) {
		return false, nil
	}

	bgToken := false
	if len(bgFiltered) > 0 {
		select {
		case bgSem <- struct{}{}:
			bgToken = true
		default:
		}
	}
	defer func() {
		if bgToken {
			<-bgSem
		}
	}()

	var fgCall, bgCall *fetchCall
	var fgBatch, bgBatch []lazyfs.BaseEntry
	for {
		f.mu.Lock()
		if call := f.inflight[hash]; call != nil {
			f.mu.Unlock()
			return false, waitForFetchCall(ctx, call)
		}
		if f.completed[hash] {
			f.mu.Unlock()
			if f.cache.Exists(hash) {
				return false, nil
			}
			f.mu.Lock()
			delete(f.completed, hash)
			f.mu.Unlock()
			continue
		}
		if wait := time.Until(f.downUntil); wait > 0 {
			f.mu.Unlock()
			return false, fmt.Errorf("the server is not reachable (trying again in %s): %w", wait.Round(time.Second), ErrServerUnreachable)
		}
		if f.inflight == nil {
			f.inflight = map[string]*fetchCall{}
		}
		if f.manifest != manifest {
			commitID = f.commitID
			fgFiltered = nil
			bgFiltered = nil
		}
		fgCall = &fetchCall{done: make(chan struct{})}
		fgBatch = make([]lazyfs.BaseEntry, 0, 1+len(fgFiltered))
		f.inflight[primary.ContentHash] = fgCall
		fgBatch = append(fgBatch, primary)
		for _, entry := range fgFiltered {
			if f.inflight[entry.ContentHash] != nil || f.completed[entry.ContentHash] {
				continue
			}
			f.inflight[entry.ContentHash] = fgCall
			fgBatch = append(fgBatch, entry)
		}
		if bgToken && len(bgFiltered) > 0 {
			bgBatch = make([]lazyfs.BaseEntry, 0, len(bgFiltered))
			for _, entry := range bgFiltered {
				if f.inflight[entry.ContentHash] != nil || f.completed[entry.ContentHash] {
					continue
				}
				bgBatch = append(bgBatch, entry)
			}
			if len(bgBatch) > 0 {
				bgCall = &fetchCall{done: make(chan struct{})}
				for _, entry := range bgBatch {
					f.inflight[entry.ContentHash] = bgCall
				}
			}
		}
		f.mu.Unlock()
		break
	}

	go func() {
		fgCtx := qos.WithPriority(context.Background(), qos.PriorityInteractive)
		_, _, _ = f.runBatch(fgCtx, commitID, fgBatch, fgCall, fgSem)
	}()
	if bgCall != nil {
		bgToken = false
		go func() {
			defer func() { <-bgSem }()
			bgCtx := qos.WithPriority(context.Background(), qos.PriorityBackground)
			_, _, _ = f.runBatch(bgCtx, commitID, bgBatch, bgCall, nil)
		}()
	}
	if err := waitForFetchCall(ctx, fgCall); err != nil {
		return false, err
	}
	return true, nil
}

// Prefetch fetches entries for commitID into the local cache in background
// batches while sharing inflight deduplication, completed tracking, outage
// backoff, and background concurrency bounds with on-demand reads.
func (f *Fetcher) Prefetch(ctx context.Context, commitID string, entries []lazyfs.BaseEntry) (int, int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if len(entries) == 0 {
		return 0, 0, nil
	}
	seen := make(map[string]bool, len(entries))
	uncached := make([]lazyfs.BaseEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Kind != lazyfs.KindFile || entry.ContentHash == "" || seen[entry.ContentHash] {
			continue
		}
		seen[entry.ContentHash] = true
		if f.cache.Exists(entry.ContentHash) {
			continue
		}
		uncached = append(uncached, entry)
	}
	if len(uncached) == 0 {
		return 0, 0, nil
	}

	type job struct {
		batch []lazyfs.BaseEntry
		call  *fetchCall
	}
	f.mu.Lock()
	if wait := time.Until(f.downUntil); wait > 0 {
		f.mu.Unlock()
		return 0, 0, fmt.Errorf("the server is not reachable (trying again in %s): %w", wait.Round(time.Second), ErrServerUnreachable)
	}
	if commitID == "" {
		commitID = f.commitID
	} else if f.commitID != "" && f.commitID != commitID {
		f.mu.Unlock()
		return 0, 0, nil
	}
	if f.inflight == nil {
		f.inflight = map[string]*fetchCall{}
	}
	if f.bgSem == nil {
		f.bgSem = make(chan struct{}, FetchConcurrency)
	}
	bgSem := f.bgSem

	var jobs []job
	var cur []lazyfs.BaseEntry
	var curBytes int64
	flush := func() {
		if len(cur) == 0 {
			return
		}
		call := &fetchCall{done: make(chan struct{})}
		for _, entry := range cur {
			f.inflight[entry.ContentHash] = call
		}
		jobs = append(jobs, job{cur, call})
		cur, curBytes = nil, 0
	}
	for _, entry := range uncached {
		if f.inflight[entry.ContentHash] != nil || f.completed[entry.ContentHash] {
			continue
		}
		if len(cur) >= BatchMaxFiles || (len(cur) > 0 && curBytes+entry.Size > BatchMaxBytes) {
			flush()
		}
		cur = append(cur, entry)
		curBytes += entry.Size
	}
	flush()
	f.mu.Unlock()

	if len(jobs) == 0 {
		return 0, 0, nil
	}

	var wg sync.WaitGroup
	var resMu sync.Mutex
	files, totalBytes := 0, int64(0)
	var firstErr error
	for i, j := range jobs {
		select {
		case <-ctx.Done():
			for _, rem := range jobs[i:] {
				f.finishBatch(rem.batch, rem.call, 0, 0, ctx.Err())
			}
			resMu.Lock()
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			resMu.Unlock()
			wg.Wait()
			return files, totalBytes, firstErr
		case bgSem <- struct{}{}:
		}
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			defer func() { <-bgSem }()
			n, b, err := f.runBatch(qos.WithPriority(ctx, qos.PriorityBackground), commitID, j.batch, j.call, nil)
			resMu.Lock()
			files += n
			totalBytes += b
			if err != nil && firstErr == nil {
				firstErr = err
			}
			resMu.Unlock()
		}(j)
	}
	wg.Wait()
	return files, totalBytes, firstErr
}

func (f *Fetcher) runBatch(parentCtx context.Context, commitID string, batch []lazyfs.BaseEntry, call *fetchCall, sem chan struct{}) (int, int64, error) {
	priority := qos.PriorityBackground
	if sem != nil {
		priority = qos.PriorityInteractive
	}
	if explicit, ok := qos.PriorityFromContext(parentCtx); ok {
		priority = explicit
	}
	fetchCtx, cancel := context.WithTimeout(parentCtx, FetchTimeout)
	defer cancel()
	fetchCtx = qos.WithOutgoingPriority(fetchCtx, priority)
	if sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-fetchCtx.Done():
			f.finishBatch(batch, call, 0, 0, fetchCtx.Err())
			return 0, 0, fetchCtx.Err()
		}
	}
	var files int
	var bytes int64
	err := RetryUnavailable(fetchCtx, FetchRetryBackoff, func() error {
		n, size, err := f.fetch(fetchCtx, commitID, batch)
		files += n
		bytes += size
		return err
	})
	f.finishBatch(batch, call, files, bytes, err)
	return files, bytes, err
}

func (f *Fetcher) finishBatch(batch []lazyfs.BaseEntry, call *fetchCall, files int, bytes int64, err error) {
	f.mu.Lock()
	if err == nil {
		if f.completed == nil || len(f.completed) > 65536 {
			f.completed = map[string]bool{}
		}
		for _, entry := range batch {
			f.completed[entry.ContentHash] = true
		}
		f.downUntil = time.Time{}
	}
	for _, entry := range batch {
		delete(f.inflight, entry.ContentHash)
	}
	f.files += int64(files)
	f.bytes += bytes
	if grpcstatus.Code(err) == codes.Unavailable {
		f.downUntil = time.Now().Add(OutageWindow)
	}
	f.mu.Unlock()
	call.err = err
	close(call.done)
}

// RetryUnavailable retries fn on transient gRPC/transport errors and
// ResourceExhausted (QoS shed) errors with pauses.
func RetryUnavailable(ctx context.Context, pauses []time.Duration, fn func() error) error {
	err := fn()
	for _, pause := range pauses {
		code := grpcstatus.Code(err)
		retryable := code == codes.Unavailable || code == codes.ResourceExhausted || transfer.IsTransientRPCError(err)
		if err == nil || !retryable || ctx.Err() != nil {
			return err
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
		err = fn()
	}
	return err
}

func (f *Fetcher) gatherCandidates(manifest *lazyfs.Manifest, byHash map[string]string, p, hash string, size int64) (lazyfs.BaseEntry, []lazyfs.BaseEntry, []lazyfs.BaseEntry) {
	if manifest == nil {
		return lazyfs.BaseEntry{Kind: lazyfs.KindFile, Size: size, ContentHash: hash}, nil, nil
	}
	lazy := IsLazyManifest(manifest)
	if lazy && p == "" {
		return lazyfs.BaseEntry{Kind: lazyfs.KindFile, Size: size, ContentHash: hash}, nil, nil
	}
	entry, ok := manifest.Lookup(p)
	if !ok || entry.Kind != lazyfs.KindFile || entry.ContentHash != hash {
		if lazy {
			// On lazy-tree manifests, never scan the entire manifest to build a
			// global byHash index; fall back to a hash-only fetch.
			return lazyfs.BaseEntry{Kind: lazyfs.KindFile, Size: size, ContentHash: hash}, nil, nil
		}
		if byHash == nil {
			built := map[string]string{}
			manifest.Files(func(e lazyfs.BaseEntry) {
				if e.Kind == lazyfs.KindFile {
					built[e.ContentHash] = e.Path
				}
			})
			f.mu.Lock()
			if f.manifest == manifest && f.byHash == nil {
				f.byHash = built
			}
			if f.manifest == manifest && f.byHash != nil {
				byHash = f.byHash
			} else {
				byHash = built
			}
			f.mu.Unlock()
		}
		if otherPath, ok := byHash[hash]; ok {
			if other, ok := manifest.Lookup(otherPath); ok && other.ContentHash == hash {
				return other, nil, nil
			}
		}
		return lazyfs.BaseEntry{Kind: lazyfs.KindFile, Size: size, ContentHash: hash}, nil, nil
	}
	if entry.Size > LargeFileBytes {
		return entry, nil, nil
	}
	lastSlash := strings.LastIndex(p, "/")
	dir := "/"
	if lastSlash > 0 {
		dir = p[:lastSlash]
	}
	seen := map[string]bool{hash: true}
	var fgSiblings []lazyfs.BaseEntry
	var bgSiblings []lazyfs.BaseEntry
	fgBytes := entry.Size
	totalBytes := entry.Size
	for _, name := range manifest.Children(dir) {
		if 1+len(fgSiblings)+len(bgSiblings) >= BatchMaxFiles {
			break
		}
		sibling, ok := manifest.Lookup(joinGlobalPath(dir, name))
		if !ok || sibling.Kind != lazyfs.KindFile || sibling.Size > PrefetchMaxFile || seen[sibling.ContentHash] {
			continue
		}
		seen[sibling.ContentHash] = true
		if f.cache.Exists(sibling.ContentHash) {
			continue
		}
		if totalBytes+sibling.Size > BatchMaxBytes {
			break
		}
		if 1+len(fgSiblings) < ForegroundSiblingMaxFiles && fgBytes+sibling.Size <= ForegroundSiblingMaxBytes {
			fgSiblings = append(fgSiblings, sibling)
			fgBytes += sibling.Size
			totalBytes += sibling.Size
			continue
		}
		bgSiblings = append(bgSiblings, sibling)
		totalBytes += sibling.Size
	}
	return entry, fgSiblings, bgSiblings
}

func joinGlobalPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

func (f *Fetcher) fetch(ctx context.Context, commitID string, entries []lazyfs.BaseEntry) (int, int64, error) {
	if f.fetchFn != nil {
		f.mu.Lock()
		prefix := f.rootPrefix
		f.mu.Unlock()
		if prefix != "" {
			remapped := make([]lazyfs.BaseEntry, len(entries))
			for i, entry := range entries {
				if entry.Path != "" {
					entry.Path = vfsToGlobalPath(prefix, entry.Path)
				}
				remapped[i] = entry
			}
			return f.fetchFn(ctx, commitID, remapped)
		}
		return f.fetchFn(ctx, commitID, entries)
	}
	return 0, 0, errors.New("no mount fetch function configured")
}

// CacheContent implements lazyfs.Content backed by an ObjectCache.
type CacheContent struct {
	Cache *clientcache.ObjectCache
}

func (c CacheContent) Open(ctx context.Context, hash string) (io.ReadCloser, error) {
	file, err := c.Cache.Open(hash)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("content %s is not in the client cache: %w", hash, err)
	}
	return file, err
}

func (c CacheContent) HashFile(p string) (string, error) {
	object, err := c.Cache.PutFile(p)
	return object.ContentHash, err
}

func (c CacheContent) HashBytes(data []byte) (string, error) {
	object, err := c.Cache.PutBytes(data)
	return object.ContentHash, err
}

// Content wraps CacheContent to fetch missing blobs via Fetcher on first read.
type Content struct {
	CacheContent
	Fetcher *Fetcher
}

func (c Content) Open(ctx context.Context, hash string) (io.ReadCloser, error) {
	if _, err := c.Fetcher.FetchContent(ctx, "", hash, 0); err != nil {
		return nil, err
	}
	return c.CacheContent.Open(ctx, hash)
}

// FetchConcurrently splits entries into contiguous chunks across up to
// FetchConcurrency workers calling fetchGroup, preserving path locality.
func FetchConcurrently(ctx context.Context, entries []lazyfs.BaseEntry, fetchGroup func(ctx context.Context, group []lazyfs.BaseEntry) (int, int64, error)) (int, int64, error) {
	if len(entries) == 0 {
		return 0, 0, nil
	}
	workers := FetchConcurrency
	if workers > len(entries) {
		workers = len(entries)
	}
	chunkSize := (len(entries) + workers - 1) / workers
	var wg sync.WaitGroup
	var mu sync.Mutex
	files, total := 0, int64(0)
	var firstErr error
	for start := 0; start < len(entries); start += chunkSize {
		end := start + chunkSize
		if end > len(entries) {
			end = len(entries)
		}
		group := entries[start:end]
		wg.Add(1)
		go func(group []lazyfs.BaseEntry) {
			defer wg.Done()
			n, size, err := fetchGroup(ctx, group)
			mu.Lock()
			defer mu.Unlock()
			files += n
			total += size
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}(group)
	}
	wg.Wait()
	return files, total, firstErr
}
