// Package client provides the transport-agnostic client building blocks shared
// by version control CLIs, IDE plugins, and coding-agent workspaces:
//
//   - Remote: a 4-method interface decoupling local workspaces from transport
//     protocols (gRPC, HTTP, or an in-process vfs.FS).
//   - client/cache: a content-addressed disk object cache shared across
//     concurrent workspaces on the same machine.
//   - client/lazyfs: a FUSE-free two-layer copy-on-write lazy workspace
//     (read-only base Manifest under a local edit layer with live Rebase and Switch).
//   - client/fetcher: an on-demand concurrent blob fetcher with single-flight
//     deduplication and sibling-directory prefetching.
//   - client/workspace: a materialized workspace manager supporting Init,
//     Status, Diff, Sync (with 3-way auto-merge), Restore, and Commit.
//
// Optional FUSE mounting lives in the separate submodule
// gitslice.io/gitslice/client/fusefs so pure-Go clients never pull in FUSE
// dependencies unless they opt in.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
)

var (
	// ErrNotFound reports a missing remote ref, commit, or object.
	ErrNotFound = errors.New("not found")
	// ErrConflict reports a landing conflict returned by Remote.Commit.
	ErrConflict = errors.New("conflict")
)

// ViewRef identifies the remote repository view (slice, branch, or prefix set)
// that a workspace tracks.
type ViewRef struct {
	// Name is an optional logical slice or repository identifier (e.g. "acme/payments").
	Name string
	// Ref is the remote ref name (e.g. "refs/main"). Empty uses the remote's default.
	Ref string
	// Prefixes optionally scopes the view to one or more canonical path prefixes.
	Prefixes []string
}

// Edit represents one local file mutation staged for Remote.Commit.
type Edit struct {
	Path        string
	ContentHash string
	Size        int64
	Mode        uint32
	Delete      bool
	MoveFrom    string
}

// CommitRequest sends staged local edits to a Remote.
type CommitRequest struct {
	View         ViewRef
	BaseCommitID string
	Edits        []Edit
	Author       string
	Message      string
	AutoMerge    bool
}

// CommitResult reports the commit created by Remote.Commit.
type CommitResult struct {
	CommitID    string
	Rebased     bool
	AutoMerged  bool
	MergedPaths []string
}

// Remote is the minimal 4-method transport interface between local client
// workspaces and any VCS backend (gRPC server, HTTP API, or in-process vfs.FS).
type Remote interface {
	// Head returns the latest commit ID visible to view.
	Head(ctx context.Context, view ViewRef) (commitID string, err error)
	// ListManifest returns the file manifest for view at commitID.
	ListManifest(ctx context.Context, view ViewRef, commitID string) (*lazyfs.Manifest, error)
	// FetchBlobs downloads any requested base entries not already present into dst,
	// returning the count of fetched files and total bytes transferred.
	FetchBlobs(ctx context.Context, view ViewRef, commitID string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (files int, bytes int64, err error)
	// Commit submits staged edits (whose blobs already live in the shared cache
	// or can be read via ContentHash) to the remote backend.
	Commit(ctx context.Context, req CommitRequest) (CommitResult, error)
}

// ContentProvider adapts a Remote and local cache.ObjectCache into a
// lazyfs.Content implementation with single-flight blob fetching.
type ContentProvider struct {
	remote Remote
	cache  *cache.ObjectCache
	view   ViewRef

	mu       sync.RWMutex
	commitID string
	byHash   map[string]lazyfs.BaseEntry
	inflight map[string]*inflightFetch
}

type inflightFetch struct {
	done chan struct{}
	err  error
}

// NewContentProvider creates a lazyfs.Content backed by remote and local cache.
func NewContentProvider(remote Remote, objectCache *cache.ObjectCache, view ViewRef, manifest *lazyfs.Manifest) *ContentProvider {
	p := &ContentProvider{
		remote:   remote,
		cache:    objectCache,
		view:     view,
		byHash:   map[string]lazyfs.BaseEntry{},
		inflight: map[string]*inflightFetch{},
	}
	p.SetManifest(manifest)
	return p
}

// SetManifest updates the active base manifest used to resolve hashes on demand.
func (p *ContentProvider) SetManifest(manifest *lazyfs.Manifest) {
	if manifest == nil {
		return
	}
	index := make(map[string]lazyfs.BaseEntry)
	manifest.Files(func(entry lazyfs.BaseEntry) {
		if entry.Kind != lazyfs.KindDir && entry.ContentHash != "" {
			index[entry.ContentHash] = entry
		}
	})
	p.mu.Lock()
	p.commitID = manifest.CommitID()
	p.byHash = index
	p.mu.Unlock()
}

// Open returns a reader for hash, fetching it from Remote into the local cache
// on a cache miss and deduplicating concurrent requests for the same hash.
func (p *ContentProvider) Open(ctx context.Context, hash string) (io.ReadCloser, error) {
	if p.cache.Exists(hash) {
		path, err := p.cache.Path(hash)
		if err != nil {
			return nil, err
		}
		return os.Open(path)
	}

	p.mu.Lock()
	if call := p.inflight[hash]; call != nil {
		p.mu.Unlock()
		select {
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			path, err := p.cache.Path(hash)
			if err != nil {
				return nil, err
			}
			return os.Open(path)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if p.cache.Exists(hash) {
		p.mu.Unlock()
		path, err := p.cache.Path(hash)
		if err != nil {
			return nil, err
		}
		return os.Open(path)
	}
	entry, ok := p.byHash[hash]
	commitID := p.commitID
	if !ok {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: blob %s", ErrNotFound, hash)
	}
	call := &inflightFetch{done: make(chan struct{})}
	p.inflight[hash] = call
	p.mu.Unlock()

	_, _, err := p.remote.FetchBlobs(ctx, p.view, commitID, []lazyfs.BaseEntry{entry}, p.cache)

	p.mu.Lock()
	call.err = err
	delete(p.inflight, hash)
	close(call.done)
	p.mu.Unlock()

	if err != nil {
		return nil, err
	}
	path, err := p.cache.Path(hash)
	if err != nil {
		return nil, err
	}
	return os.Open(path)
}

// HashFile stores a local file into the shared object cache and returns its content hash.
func (p *ContentProvider) HashFile(filePath string) (string, error) {
	obj, err := p.cache.PutFile(filePath)
	if err != nil {
		return "", err
	}
	return obj.ContentHash, nil
}

// HashBytes stores in-memory bytes into the shared object cache and returns their content hash.
func (p *ContentProvider) HashBytes(data []byte) (string, error) {
	obj, err := p.cache.PutBytes(data)
	if err != nil {
		return "", err
	}
	return obj.ContentHash, nil
}

var _ lazyfs.Content = (*ContentProvider)(nil)
