// Package memory provides a thread-safe in-memory object store, metadata store,
// and blame snapshot store for embedding or testing gitslice.io/gitslice/vfs
// with zero external dependencies.
package memory

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/vfs"
	"gitslice.io/gitslice/vfs/blame"
)

// ObjectStore is a concurrency-safe in-memory implementation of objectstore.Store.
type ObjectStore struct {
	mu      sync.RWMutex
	objects map[string][]byte
}

// NewObjectStore returns an empty in-memory objectstore.Store.
func NewObjectStore() *ObjectStore {
	return &ObjectStore{objects: map[string][]byte{}}
}

func (s *ObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.objects[key] = data
	s.mu.Unlock()
	return nil
}

func (s *ObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.RLock()
	data, ok := s.objects[key]
	s.mu.RUnlock()
	if !ok {
		return nil, os.ErrNotExist
	}
	if offset < 0 {
		return nil, fmt.Errorf("negative offset %d", offset)
	}
	if offset > int64(len(data)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	end := int64(len(data))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	cp := make([]byte, end-offset)
	copy(cp, data[offset:end])
	return io.NopCloser(bytes.NewReader(cp)), nil
}

func (s *ObjectStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	return nil
}

var _ objectstore.Store = (*ObjectStore)(nil)

// MetaStore is a concurrency-safe in-memory implementation of vfs.MetaStore
// and blame.SnapshotStore.
type MetaStore struct {
	mu        sync.RWMutex
	refs      map[string]vfs.Ref
	commits   map[string]vfs.Commit
	changes   map[string][]vfs.FileChange
	snapshots map[string]blame.Snapshot
}

// NewMetaStore returns an empty in-memory MetaStore and BlameSnapshotStore.
func NewMetaStore() *MetaStore {
	return &MetaStore{
		refs:      map[string]vfs.Ref{},
		commits:   map[string]vfs.Commit{},
		changes:   map[string][]vfs.FileChange{},
		snapshots: map[string]blame.Snapshot{},
	}
}

func (s *MetaStore) GetRef(_ context.Context, name string) (vfs.Ref, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, ok := s.refs[name]
	if !ok {
		return vfs.Ref{}, vfs.ErrNotFound
	}
	return ref, nil
}

func (s *MetaStore) CompareAndSwapRef(_ context.Context, name, expectedCommitID string, next vfs.Ref) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, exists := s.refs[name]
	if !exists {
		if expectedCommitID != "" {
			return vfs.ErrConflict
		}
		s.refs[name] = next
		return nil
	}
	if cur.CommitID != expectedCommitID {
		return vfs.ErrConflict
	}
	s.refs[name] = next
	return nil
}

func cloneCommit(commit vfs.Commit) vfs.Commit {
	c := commit
	if len(commit.ParentIDs) > 0 {
		c.ParentIDs = append([]string(nil), commit.ParentIDs...)
	}
	if len(commit.ChangedPaths) > 0 {
		c.ChangedPaths = append([]string(nil), commit.ChangedPaths...)
	}
	return c
}

func (s *MetaStore) PutCommit(_ context.Context, commit vfs.Commit, changes []vfs.FileChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commits[commit.ID] = cloneCommit(commit)
	cp := make([]vfs.FileChange, len(changes))
	copy(cp, changes)
	s.changes[commit.ID] = cp
	return nil
}

func (s *MetaStore) GetCommit(_ context.Context, id string) (vfs.Commit, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.commits[id]
	if !ok {
		return vfs.Commit{}, vfs.ErrNotFound
	}
	return cloneCommit(c), nil
}

func (s *MetaStore) GetCommits(_ context.Context, ids []string) (map[string]vfs.Commit, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]vfs.Commit, len(ids))
	for _, id := range ids {
		if c, ok := s.commits[id]; ok {
			out[id] = cloneCommit(c)
		}
	}
	return out, nil
}

func (s *MetaStore) FileChanges(_ context.Context, commitID string) ([]vfs.FileChange, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ch := s.changes[commitID]
	out := make([]vfs.FileChange, len(ch))
	copy(out, ch)
	return out, nil
}

func snapshotKey(commitID, p string) string {
	return commitID + "\x00" + p
}

func (s *MetaStore) GetBlameSnapshot(_ context.Context, commitID, p string) (*blame.Snapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snap, ok := s.snapshots[snapshotKey(commitID, p)]
	if !ok {
		return nil, vfs.ErrNotFound
	}
	cp := snap
	cp.Ranges = append([]blame.Range(nil), snap.Ranges...)
	return &cp, nil
}

func (s *MetaStore) PutBlameSnapshot(_ context.Context, snap blame.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := snap
	cp.Ranges = append([]blame.Range(nil), snap.Ranges...)
	s.snapshots[snapshotKey(snap.CommitID, snap.Path)] = cp
	return nil
}

// WithTx executes fn inside an exclusive mutex transaction with atomic rollback
// if fn returns a non-nil error.
func (s *MetaStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx vfs.MetaTx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := &memoryMetaTx{
		store:   s,
		refs:    map[string]vfs.Ref{},
		commits: map[string]vfs.Commit{},
		changes: map[string][]vfs.FileChange{},
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	for id, c := range tx.commits {
		s.commits[id] = c
	}
	for id, ch := range tx.changes {
		s.changes[id] = ch
	}
	for name, r := range tx.refs {
		s.refs[name] = r
	}
	return nil
}

type memoryMetaTx struct {
	store   *MetaStore
	refs    map[string]vfs.Ref
	commits map[string]vfs.Commit
	changes map[string][]vfs.FileChange
}

func (t *memoryMetaTx) GetRef(_ context.Context, name string) (vfs.Ref, error) {
	if r, ok := t.refs[name]; ok {
		return r, nil
	}
	r, ok := t.store.refs[name]
	if !ok {
		return vfs.Ref{}, vfs.ErrNotFound
	}
	return r, nil
}

func (t *memoryMetaTx) PutCommit(_ context.Context, commit vfs.Commit, changes []vfs.FileChange) error {
	t.commits[commit.ID] = cloneCommit(commit)
	cp := make([]vfs.FileChange, len(changes))
	copy(cp, changes)
	t.changes[commit.ID] = cp
	return nil
}

func (t *memoryMetaTx) CompareAndSwapRef(_ context.Context, name, expectedCommitID string, next vfs.Ref) error {
	cur, exists := t.refs[name]
	if !exists {
		cur, exists = t.store.refs[name]
	}
	if !exists {
		if expectedCommitID != "" {
			return vfs.ErrConflict
		}
		t.refs[name] = next
		return nil
	}
	if cur.CommitID != expectedCommitID {
		return vfs.ErrConflict
	}
	t.refs[name] = next
	return nil
}

// Open creates a ready-to-use in-memory *vfs.FS with blame snapshot caching.
func Open(opts ...vfs.Option) (*vfs.FS, error) {
	return vfs.Open(NewObjectStore(), NewMetaStore(), opts...)
}

var (
	_ vfs.MetaStore       = (*MetaStore)(nil)
	_ vfs.TxStore         = (*MetaStore)(nil)
	_ blame.SnapshotStore = (*MetaStore)(nil)
)
