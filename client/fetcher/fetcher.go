// Package fetcher provides a transport-agnostic, concurrent on-demand blob
// fetcher with single-flight deduplication and sibling-directory batching.
//
// It bridges any BatchFetchFunc (such as client.Remote.FetchBlobs) to both
// client/lazyfs.Content and client/fusefs.Fetcher.
package fetcher

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"sync"
	"sync/atomic"

	"gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
)

const (
	// DefaultSiblingBatchMaxFiles caps how many small uncached files in the same
	// directory are co-fetched with a foreground cache miss.
	DefaultSiblingBatchMaxFiles = 32
	// DefaultSiblingBatchMaxBytes caps total bytes co-fetched per sibling batch.
	DefaultSiblingBatchMaxBytes = 2 << 20
	// DefaultSiblingMaxFileBytes caps the size of any individual sibling file.
	DefaultSiblingMaxFileBytes = 256 << 10
)

// BatchFetchFunc fetches a batch of uncached BaseEntries at commitID into dst.
type BatchFetchFunc func(ctx context.Context, commitID string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (files int, bytes int64, err error)

// Options tunes sibling batching behavior.
type Options struct {
	SiblingBatchMaxFiles int
	SiblingBatchMaxBytes int64
	SiblingMaxFileBytes  int64
}

// Fetcher resolves content hashes from a local cache.ObjectCache and fetches
// missing blobs on demand using single-flight deduplication and sibling batching.
type Fetcher struct {
	cache   *cache.ObjectCache
	fetchFn BatchFetchFunc
	opts    Options

	mu       sync.Mutex
	manifest *lazyfs.Manifest
	commitID string
	byHash   map[string]lazyfs.BaseEntry
	inflight map[string]*call

	fetchedFiles atomic.Int64
	fetchedBytes atomic.Int64
}

type call struct {
	done chan struct{}
	err  error
}

// New constructs a Fetcher for manifest backed by local objectCache and fetchFn.
func New(objectCache *cache.ObjectCache, manifest *lazyfs.Manifest, fetchFn BatchFetchFunc, opts ...Options) *Fetcher {
	var cfg Options
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.SiblingBatchMaxFiles <= 0 {
		cfg.SiblingBatchMaxFiles = DefaultSiblingBatchMaxFiles
	}
	if cfg.SiblingBatchMaxBytes <= 0 {
		cfg.SiblingBatchMaxBytes = DefaultSiblingBatchMaxBytes
	}
	if cfg.SiblingMaxFileBytes <= 0 {
		cfg.SiblingMaxFileBytes = DefaultSiblingMaxFileBytes
	}
	f := &Fetcher{
		cache:    objectCache,
		fetchFn:  fetchFn,
		opts:     cfg,
		byHash:   map[string]lazyfs.BaseEntry{},
		inflight: map[string]*call{},
	}
	f.SetManifest(manifest)
	return f
}

// SetManifest replaces the active base manifest.
func (f *Fetcher) SetManifest(manifest *lazyfs.Manifest) {
	if manifest == nil {
		return
	}
	index := make(map[string]lazyfs.BaseEntry)
	manifest.Files(func(entry lazyfs.BaseEntry) {
		if entry.Kind != lazyfs.KindDir && entry.ContentHash != "" {
			index[entry.ContentHash] = entry
		}
	})
	f.mu.Lock()
	f.manifest = manifest
	f.commitID = manifest.CommitID()
	f.byHash = index
	f.mu.Unlock()
}

// Stats returns cumulative fetched file count and bytes transferred.
func (f *Fetcher) Stats() (files, bytes int64) {
	return f.fetchedFiles.Load(), f.fetchedBytes.Load()
}

// Fetch ensures the blob described by attr at repoPath is in the local cache
// and returns its cached file path and whether a remote fetch occurred.
// Its signature matches client/fusefs.Fetcher directly.
func (f *Fetcher) Fetch(ctx context.Context, repoPath string, attr lazyfs.Attr) (string, bool, error) {
	if attr.ContentHash == "" {
		return "", false, fmt.Errorf("fetcher: missing content hash for %s", repoPath)
	}
	if f.cache.Exists(attr.ContentHash) {
		p, err := f.cache.Path(attr.ContentHash)
		return p, false, err
	}
	fetched, err := f.ensureHash(ctx, repoPath, attr.ContentHash, attr.Size)
	if err != nil {
		return "", false, err
	}
	p, err := f.cache.Path(attr.ContentHash)
	return p, fetched, err
}

// Open implements lazyfs.Content.
func (f *Fetcher) Open(ctx context.Context, hash string) (io.ReadCloser, error) {
	if f.cache.Exists(hash) {
		p, err := f.cache.Path(hash)
		if err != nil {
			return nil, err
		}
		return os.Open(p)
	}
	f.mu.Lock()
	entry, ok := f.byHash[hash]
	f.mu.Unlock()
	if !ok {
		return nil, os.ErrNotExist
	}
	if _, err := f.ensureHash(ctx, entry.Path, hash, entry.Size); err != nil {
		return nil, err
	}
	p, err := f.cache.Path(hash)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

// HashFile implements lazyfs.Content.
func (f *Fetcher) HashFile(filePath string) (string, error) {
	obj, err := f.cache.PutFile(filePath)
	if err != nil {
		return "", err
	}
	return obj.ContentHash, nil
}

// HashBytes implements lazyfs.Content.
func (f *Fetcher) HashBytes(data []byte) (string, error) {
	obj, err := f.cache.PutBytes(data)
	if err != nil {
		return "", err
	}
	return obj.ContentHash, nil
}

func (f *Fetcher) ensureHash(ctx context.Context, repoPath, hash string, size int64) (bool, error) {
	if f.fetchFn == nil {
		return false, fmt.Errorf("fetcher: no remote fetch function configured")
	}
	f.mu.Lock()
	if c := f.inflight[hash]; c != nil {
		f.mu.Unlock()
		select {
		case <-c.done:
			return false, c.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	if f.cache.Exists(hash) {
		f.mu.Unlock()
		return false, nil
	}

	commitID := f.commitID
	primary, ok := f.byHash[hash]
	if !ok {
		primary = lazyfs.BaseEntry{Path: repoPath, Kind: lazyfs.KindFile, Size: size, ContentHash: hash}
	}
	batch := f.buildSiblingBatchLocked(primary)
	c := &call{done: make(chan struct{})}
	for _, entry := range batch {
		f.inflight[entry.ContentHash] = c
	}
	f.mu.Unlock()

	files, nbytes, err := f.fetchFn(ctx, commitID, batch, f.cache)
	if err == nil {
		f.fetchedFiles.Add(int64(files))
		f.fetchedBytes.Add(nbytes)
	}

	f.mu.Lock()
	c.err = err
	for _, entry := range batch {
		delete(f.inflight, entry.ContentHash)
	}
	close(c.done)
	f.mu.Unlock()

	if err != nil {
		return false, err
	}
	return true, nil
}

func (f *Fetcher) buildSiblingBatchLocked(primary lazyfs.BaseEntry) []lazyfs.BaseEntry {
	batch := []lazyfs.BaseEntry{primary}
	if f.manifest == nil || primary.Path == "" {
		return batch
	}
	seen := map[string]bool{primary.ContentHash: true}
	totalBytes := primary.Size
	dir := path.Dir(primary.Path)
	for _, name := range f.manifest.Children(dir) {
		if len(batch) >= f.opts.SiblingBatchMaxFiles {
			break
		}
		childPath := path.Join(dir, name)
		entry, ok := f.manifest.Lookup(childPath)
		if !ok || entry.Kind != lazyfs.KindFile || entry.ContentHash == "" {
			continue
		}
		if seen[entry.ContentHash] || f.inflight[entry.ContentHash] != nil || f.cache.Exists(entry.ContentHash) {
			continue
		}
		if entry.Size > f.opts.SiblingMaxFileBytes || totalBytes+entry.Size > f.opts.SiblingBatchMaxBytes {
			continue
		}
		seen[entry.ContentHash] = true
		totalBytes += entry.Size
		batch = append(batch, entry)
	}
	return batch
}

var _ lazyfs.Content = (*Fetcher)(nil)
