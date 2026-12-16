package mountd

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	DefaultTreeLoaderPageSize      int32 = 1000
	DefaultTreeLoaderPrefetchDepth int32 = 2
	DefaultTreeLoaderMaxNodes      int32 = 256
	DefaultTreeLoaderCacheCapacity       = 4096

	maxTreeLoaderExcludeIDs = 256
)

// DirectoryLister is the minimal read-only RepositoryService RPC subset needed
// to lazily populate directories in a lazyfs.Manifest. Narrowing to this
// read-only subset structurally enforces the read-only client contract.
type DirectoryLister interface {
	ListDirectory(ctx context.Context, in *corev1.ListDirectoryRequest, opts ...grpc.CallOption) (*corev1.ListDirectoryResponse, error)
}

// SubtreeReader is the optional read-only RepositoryService.ReadTrees RPC
// supported by newer servers (and satisfied by corev1.RepositoryServiceClient)
// to prefetch bounded directory subtrees in a single WAN round-trip.
type SubtreeReader interface {
	ReadTrees(ctx context.Context, in *corev1.ReadTreesRequest, opts ...grpc.CallOption) (*corev1.ReadTreesResponse, error)
}

// TreeLoaderOption configures an RPCTreeLoader.
type TreeLoaderOption func(*RPCTreeLoader)

// WithTreeLoaderAuth installs an optional callback that attaches per-call
// authentication metadata to each directory RPC context.
func WithTreeLoaderAuth(fn func(context.Context) (context.Context, error)) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		l.authCtx = fn
	}
}

// WithTreeLoaderPageSize overrides the page size requested per ListDirectory RPC.
func WithTreeLoaderPageSize(pageSize int32) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		if pageSize > 0 {
			l.pageSize = pageSize
		}
	}
}

// WithTreeLoaderPrefetchDepth overrides the max_depth requested in ReadTrees.
// Defaults to DefaultTreeLoaderPrefetchDepth (2). Values < 0 are clamped to 0.
func WithTreeLoaderPrefetchDepth(depth int32) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		if depth < 0 {
			depth = 0
		}
		l.prefetchDepth = depth
		l.customPrefetch = true
	}
}

// WithTreeLoaderMaxNodes overrides the max_nodes budget requested in ReadTrees.
func WithTreeLoaderMaxNodes(maxNodes int32) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		if maxNodes > 0 {
			l.maxNodes = maxNodes
		}
	}
}

// WithTreeLoaderCacheCapacity overrides the maximum number of prefetched
// directory snapshots kept in RPCTreeLoader's bounded LRU cache.
// Setting maxDirs <= 0 disables caching of prefetched descendant directories.
func WithTreeLoaderCacheCapacity(maxDirs int) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		if maxDirs < 0 {
			maxDirs = 0
		}
		l.cacheCapacity = maxDirs
		l.customCacheCap = true
	}
}

// WithTreeLoaderRetryBackoff overrides the retry pauses used when RPCs return
// gRPC Unavailable.
func WithTreeLoaderRetryBackoff(pauses []time.Duration) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		l.retryBackoff = append([]time.Duration(nil), pauses...)
		l.customBackoff = true
	}
}

// WithTreeLoaderRootPrefix configures RPCTreeLoader for a flat lazy mount:
// VFS paths passed to ListDir (e.g. "/", "/src") are translated under prefix
// (e.g. "/acme/app", "/acme/app/src") for RPCs, and returned entries are
// translated back to VFS paths.
func WithTreeLoaderRootPrefix(prefix string) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		l.rootPrefix = normalizeRootPrefix(prefix)
	}
}

// WithTreeLoaderDiskCache enables persistent content-addressed caching of
// immutable (commitID, dirPath) listings under dir so visited and prefetched
// directories remain browsable across offline remounts.
func WithTreeLoaderDiskCache(dir string) TreeLoaderOption {
	return func(l *RPCTreeLoader) {
		l.diskCacheDir = strings.TrimSpace(dir)
	}
}

type prefixTreeLoader struct {
	inner  lazyfs.TreeLoader
	prefix string
}

func (p prefixTreeLoader) ListDir(ctx context.Context, commitID, dirPath string) ([]lazyfs.BaseEntry, error) {
	cleanDir, err := validateTreeLoaderDirPath(dirPath)
	if err != nil {
		return nil, err
	}
	entries, err := p.inner.ListDir(ctx, commitID, vfsToGlobalPath(p.prefix, cleanDir))
	if err != nil {
		return nil, err
	}
	return FilterEntriesForRootPrefix(p.prefix, entries), nil
}

// WrapTreeLoaderRootPrefix wraps loader to translate VFS paths beneath prefix
// when prefix is non-empty.
func WrapTreeLoaderRootPrefix(loader lazyfs.TreeLoader, prefix string) lazyfs.TreeLoader {
	prefix = normalizeRootPrefix(prefix)
	if loader == nil || prefix == "" {
		return loader
	}
	return prefixTreeLoader{inner: loader, prefix: prefix}
}

type dirCacheKey struct {
	commitID string
	dirPath  string
}

type cachedDirEntry struct {
	key     dirCacheKey
	treeID  string
	entries []lazyfs.BaseEntry
}

// boundedDirCache is a thread-safe LRU cache of prefetched directory snapshots
// keyed by (commitID, dirPath).
type boundedDirCache struct {
	mu       sync.Mutex
	capacity int
	order    *list.List
	items    map[dirCacheKey]*list.Element
}

func newBoundedDirCache(capacity int) *boundedDirCache {
	if capacity <= 0 {
		return nil
	}
	return &boundedDirCache{
		capacity: capacity,
		order:    list.New(),
		items:    make(map[dirCacheKey]*list.Element, min(capacity, 256)),
	}
}

func (c *boundedDirCache) get(commitID, dirPath string) ([]lazyfs.BaseEntry, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[dirCacheKey{commitID: commitID, dirPath: dirPath}]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(el)
	snap := el.Value.(*cachedDirEntry)
	return append([]lazyfs.BaseEntry(nil), snap.entries...), true
}

func (c *boundedDirCache) put(commitID, dirPath, treeID string, entries []lazyfs.BaseEntry) {
	if c == nil {
		return
	}
	copied := append([]lazyfs.BaseEntry(nil), entries...)
	key := dirCacheKey{commitID: commitID, dirPath: dirPath}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.MoveToFront(el)
		snap := el.Value.(*cachedDirEntry)
		snap.treeID = treeID
		snap.entries = copied
		return
	}
	el := c.order.PushFront(&cachedDirEntry{
		key:     key,
		treeID:  treeID,
		entries: copied,
	})
	c.items[key] = el
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		evicted := oldest.Value.(*cachedDirEntry)
		c.order.Remove(oldest)
		delete(c.items, evicted.key)
	}
}

// descendantTreeIDs returns up to limit non-empty tree IDs for cached
// directories strictly beneath dirPath at commitID so ReadTrees can skip
// re-sending already-cached subtrees.
func (c *boundedDirCache) descendantTreeIDs(commitID, dirPath string, limit int) []string {
	if c == nil || limit <= 0 {
		return nil
	}
	prefix := dirPath + "/"
	if dirPath == "/" {
		prefix = "/"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	seen := make(map[string]struct{})
	for el := c.order.Front(); el != nil && len(out) < limit; el = el.Next() {
		snap := el.Value.(*cachedDirEntry)
		if snap.key.commitID != commitID || snap.treeID == "" || snap.key.dirPath == dirPath {
			continue
		}
		if !strings.HasPrefix(snap.key.dirPath, prefix) {
			continue
		}
		if _, dup := seen[snap.treeID]; dup {
			continue
		}
		seen[snap.treeID] = struct{}{}
		out = append(out, snap.treeID)
	}
	return out
}

func (c *boundedDirCache) invalidateSubtree(commitID, dirPath string) {
	if c == nil {
		return
	}
	prefix := dirPath + "/"
	if dirPath == "/" {
		prefix = "/"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, el := range c.items {
		if commitID != "" && key.commitID != commitID {
			continue
		}
		if key.dirPath == dirPath || strings.HasPrefix(key.dirPath, prefix) {
			c.order.Remove(el)
			delete(c.items, key)
		}
	}
}

func (c *boundedDirCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	clear(c.items)
}

func (c *boundedDirCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// RPCTreeLoader loads directory listings on demand for lazyfs.Manifest.
// When backed by a client that supports RepositoryService.ReadTrees, it
// prefetches bounded descendant subtrees (default depth 2) in a single RPC and
// serves subsequent descendant lookups from a bounded LRU cache, transparently
// falling back to paginated ListDirectory when ReadTrees returns Unimplemented.
type RPCTreeLoader struct {
	client               DirectoryLister
	subtreeClient        SubtreeReader
	slice                *corev1.SliceRef
	rootPrefix           string
	diskCacheDir         string
	authCtx              func(context.Context) (context.Context, error)
	pageSize             int32
	prefetchDepth        int32
	customPrefetch       bool
	maxNodes             int32
	cacheCapacity        int
	customCacheCap       bool
	retryBackoff         []time.Duration
	customBackoff        bool
	cache                *boundedDirCache
	readTreesUnsupported atomic.Bool
}

// NewRPCTreeLoader constructs a read-only RPCTreeLoader backed by client.
func NewRPCTreeLoader(client DirectoryLister, slice *corev1.SliceRef, opts ...TreeLoaderOption) *RPCTreeLoader {
	var sliceCopy *corev1.SliceRef
	if slice != nil {
		sliceCopy = &corev1.SliceRef{Account: slice.GetAccount(), Slice: slice.GetSlice()}
	}
	l := &RPCTreeLoader{
		client:        client,
		slice:         sliceCopy,
		pageSize:      DefaultTreeLoaderPageSize,
		prefetchDepth: DefaultTreeLoaderPrefetchDepth,
		maxNodes:      DefaultTreeLoaderMaxNodes,
		cacheCapacity: DefaultTreeLoaderCacheCapacity,
	}
	if sr, ok := client.(SubtreeReader); ok {
		l.subtreeClient = sr
	}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	if !l.customPrefetch {
		l.prefetchDepth = DefaultTreeLoaderPrefetchDepth
	}
	if !l.customCacheCap {
		l.cacheCapacity = DefaultTreeLoaderCacheCapacity
	}
	l.cache = newBoundedDirCache(l.cacheCapacity)
	return l
}

// NewConnTreeLoader constructs an RPCTreeLoader backed by a gRPC ClientConn.
func NewConnTreeLoader(conn *grpc.ClientConn, slice *corev1.SliceRef, opts ...TreeLoaderOption) *RPCTreeLoader {
	var client DirectoryLister
	if conn != nil {
		client = corev1.NewRepositoryServiceClient(conn)
	}
	return NewRPCTreeLoader(client, slice, opts...)
}

// InvalidateSubtree drops cached prefetched directory snapshots at and below
// dirPath for commitID (or all commits when commitID is empty).
func (l *RPCTreeLoader) InvalidateSubtree(commitID, dirPath string) {
	if l == nil || l.cache == nil {
		return
	}
	clean, err := validateTreeLoaderDirPath(dirPath)
	if err != nil {
		return
	}
	l.cache.invalidateSubtree(commitID, clean)
}

// ClearCache drops all cached prefetched directory snapshots.
func (l *RPCTreeLoader) ClearCache() {
	if l == nil || l.cache == nil {
		return
	}
	l.cache.clear()
}

// CachedDirCount returns the number of prefetched directories currently cached.
func (l *RPCTreeLoader) CachedDirCount() int {
	if l == nil || l.cache == nil {
		return 0
	}
	return l.cache.len()
}

// PersistCacheToDisk writes all currently cached immutable directory snapshots
// to dir so subsequent mounts can serve them offline.
func (l *RPCTreeLoader) PersistCacheToDisk(dir string) {
	if l == nil || l.cache == nil || strings.TrimSpace(dir) == "" {
		return
	}
	l.cache.mu.Lock()
	snaps := make([]cachedDirEntry, 0, len(l.cache.items))
	for _, el := range l.cache.items {
		snap := el.Value.(*cachedDirEntry)
		snaps = append(snaps, cachedDirEntry{
			key:     snap.key,
			treeID:  snap.treeID,
			entries: append([]lazyfs.BaseEntry(nil), snap.entries...),
		})
	}
	l.cache.mu.Unlock()
	for _, snap := range snaps {
		writeDiskDirCache(dir, snap.key.commitID, snap.key.dirPath, snap.entries)
	}
}

func diskDirCachePath(dir, commitID, vfsDir string) string {
	sum := sha256.Sum256([]byte(commitID + "\x00" + vfsDir))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
}

func readDiskDirCache(dir, commitID, vfsDir string) ([]lazyfs.BaseEntry, bool) {
	if dir == "" || commitID == "" {
		return nil, false
	}
	raw, err := os.ReadFile(diskDirCachePath(dir, commitID, vfsDir))
	if err != nil {
		return nil, false
	}
	var entries []lazyfs.BaseEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, false
	}
	return entries, true
}

func writeDiskDirCache(dir, commitID, vfsDir string, entries []lazyfs.BaseEntry) {
	if dir == "" || commitID == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return
	}
	dst := diskDirCachePath(dir, commitID, vfsDir)
	tmp, err := os.CreateTemp(dir, ".dircache-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
	}
}

// ListDir fetches the direct children of dirPath at commitID. It first checks
// the local prefetch cache, then tries ReadTrees (prefetching descendant
// directories up to prefetchDepth), and transparently falls back to paginated
// ListDirectory when ReadTrees is unimplemented or returns a truncated root.
func (l *RPCTreeLoader) ListDir(ctx context.Context, commitID, dirPath string) ([]lazyfs.BaseEntry, error) {
	if l == nil || l.client == nil {
		return nil, errors.New("tree loader client is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanDir, err := validateTreeLoaderDirPath(dirPath)
	if err != nil {
		return nil, err
	}
	if entries, ok := l.cache.get(commitID, cleanDir); ok {
		return entries, nil
	}
	if entries, ok := readDiskDirCache(l.diskCacheDir, commitID, cleanDir); ok {
		l.cache.put(commitID, cleanDir, "", entries)
		return entries, nil
	}

	callCtx := ctx
	if l.authCtx != nil {
		callCtx, err = l.authCtx(ctx)
		if err != nil {
			return nil, err
		}
	}
	pauses := FetchRetryBackoff
	if l.customBackoff {
		pauses = l.retryBackoff
	}

	if l.subtreeClient != nil && !l.readTreesUnsupported.Load() {
		entries, fallback, err := l.listDirViaReadTrees(callCtx, commitID, cleanDir, pauses)
		if err != nil {
			return nil, err
		}
		if !fallback {
			return entries, nil
		}
	}

	return l.listDirViaListDirectory(callCtx, commitID, cleanDir, pauses)
}

func (l *RPCTreeLoader) listDirViaReadTrees(ctx context.Context, commitID, cleanDir string, pauses []time.Duration) ([]lazyfs.BaseEntry, bool, error) {
	maxNodes := l.maxNodes
	if maxNodes <= 0 {
		maxNodes = DefaultTreeLoaderMaxNodes
	}
	remoteDir := vfsToGlobalPath(l.rootPrefix, cleanDir)
	req := &corev1.ReadTreesRequest{
		Slice:          l.slice,
		CommitId:       commitID,
		Path:           remoteDir,
		MaxDepth:       l.prefetchDepth,
		MaxNodes:       maxNodes,
		ExcludeTreeIds: l.cache.descendantTreeIDs(commitID, cleanDir, maxTreeLoaderExcludeIDs),
	}
	var resp *corev1.ReadTreesResponse
	err := RetryUnavailable(ctx, pauses, func() error {
		var rpcErr error
		resp, rpcErr = l.subtreeClient.ReadTrees(ctx, req)
		return rpcErr
	})
	if err != nil {
		switch grpcstatus.Code(err) {
		case codes.Unimplemented:
			l.readTreesUnsupported.Store(true)
			return nil, true, nil
		case codes.NotFound:
			return nil, false, fmt.Errorf("directory %s not found at commit %s: %w", cleanDir, commitID, fs.ErrNotExist)
		default:
			return nil, false, err
		}
	}

	var targetEntries []lazyfs.BaseEntry
	targetComplete := false
	for _, snap := range resp.GetTrees() {
		if snap == nil || snap.GetTruncated() {
			continue
		}
		snapGlobalDir, pathErr := validateTreeLoaderDirPath(snap.GetPath())
		if pathErr != nil {
			continue
		}
		snapVFSDir, ok := globalToVFSPath(l.rootPrefix, snapGlobalDir)
		if !ok {
			continue
		}
		converted := FilterEntriesForRootPrefix(l.rootPrefix, convertDirEntries(snapGlobalDir, snap.GetEntries()))
		l.cache.put(commitID, snapVFSDir, snap.GetTreeId(), converted)
		if l.diskCacheDir != "" {
			writeDiskDirCache(l.diskCacheDir, commitID, snapVFSDir, converted)
		}
		if snapVFSDir == cleanDir {
			targetEntries = converted
			targetComplete = true
		}
	}
	if !targetComplete {
		// The requested directory was truncated or omitted; fall back to
		// paginated ListDirectory for cleanDir so we never return partial entries.
		return nil, true, nil
	}
	return targetEntries, false, nil
}

func (l *RPCTreeLoader) listDirViaListDirectory(callCtx context.Context, commitID, cleanDir string, pauses []time.Duration) ([]lazyfs.BaseEntry, error) {
	pageSize := l.pageSize
	if pageSize <= 0 {
		pageSize = DefaultTreeLoaderPageSize
	}
	remoteDir := vfsToGlobalPath(l.rootPrefix, cleanDir)

	var all []*corev1.TreeEntry
	cursor := ""
	for {
		if err := callCtx.Err(); err != nil {
			return nil, err
		}
		req := &corev1.ListDirectoryRequest{
			CommitId:  commitID,
			Path:      remoteDir,
			Cursor:    cursor,
			PageSize:  pageSize,
			Slice:     l.slice,
			Recursive: false,
		}
		var resp *corev1.ListDirectoryResponse
		err := RetryUnavailable(callCtx, pauses, func() error {
			var rpcErr error
			resp, rpcErr = l.client.ListDirectory(callCtx, req)
			return rpcErr
		})
		if err != nil {
			if grpcstatus.Code(err) == codes.NotFound {
				return nil, fmt.Errorf("directory %s not found at commit %s: %w", cleanDir, commitID, fs.ErrNotExist)
			}
			return nil, err
		}
		if resp != nil && len(resp.GetEntries()) > 0 {
			all = append(all, resp.GetEntries()...)
		}
		nextCursor := strings.TrimSpace(resp.GetNextCursor())
		if nextCursor == "" {
			break
		}
		if nextCursor == cursor {
			return nil, fmt.Errorf("directory pagination did not advance for %s (cursor %q)", cleanDir, cursor)
		}
		cursor = nextCursor
	}

	entries := FilterEntriesForRootPrefix(l.rootPrefix, convertDirEntries(remoteDir, all))
	if l.diskCacheDir != "" {
		writeDiskDirCache(l.diskCacheDir, commitID, cleanDir, entries)
	}
	return entries, nil
}

func convertDirEntries(cleanDir string, raw []*corev1.TreeEntry) []lazyfs.BaseEntry {
	converted := ManifestEntries(raw)
	out := make([]lazyfs.BaseEntry, 0, len(converted))
	for _, entry := range converted {
		if !strings.HasPrefix(entry.Path, "/") {
			entry.Path = joinGlobalPath(cleanDir, strings.TrimLeft(entry.Path, "/"))
		}
		entry.Path = path.Clean(entry.Path)
		if hasReservedGsSegment(entry.Path) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func validateTreeLoaderDirPath(dirPath string) (string, error) {
	if dirPath == "" || !strings.HasPrefix(dirPath, "/") {
		return "", fmt.Errorf("tree loader path %q must be absolute: %w", dirPath, fs.ErrInvalid)
	}
	if strings.ContainsRune(dirPath, '\x00') {
		return "", fmt.Errorf("tree loader path %q contains NUL byte: %w", dirPath, fs.ErrInvalid)
	}
	for _, seg := range strings.Split(dirPath, "/") {
		if seg == ".." {
			return "", fmt.Errorf("tree loader path %q contains parent traversal: %w", dirPath, fs.ErrInvalid)
		}
	}
	clean := path.Clean(dirPath)
	if hasReservedGsSegment(clean) {
		return "", fmt.Errorf("tree loader path %q uses reserved .gs segment: %w", dirPath, fs.ErrInvalid)
	}
	return clean, nil
}

func hasReservedGsSegment(clean string) bool {
	return clean == "/.gs" || strings.HasPrefix(clean, "/.gs/") || strings.HasSuffix(clean, "/.gs") || strings.Contains(clean, "/.gs/")
}
