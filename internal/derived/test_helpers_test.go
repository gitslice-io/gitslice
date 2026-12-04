package derived

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type memObjectStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	gets    map[string]int
	puts    map[string]int
}

func newMemObjectStore() *memObjectStore {
	return &memObjectStore{
		objects: make(map[string][]byte),
		gets:    make(map[string]int),
		puts:    make(map[string]int),
	}
}

func (s *memObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = append([]byte(nil), data...)
	s.puts[key]++
	return nil
}

func (s *memObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets[key]++
	data, ok := s.objects[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	end := int64(len(data))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data[offset:end]...))), nil
}

func (s *memObjectStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

func (s *memObjectStore) hasKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[key]
	return ok
}

func (s *memObjectStore) resetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.gets)
	clear(s.puts)
}

func (s *memObjectStore) getCountPrefix(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for k, n := range s.gets {
		if strings.HasPrefix(k, prefix) {
			total += n
		}
	}
	return total
}

func (s *memObjectStore) getCountKey(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets[key]
}

func (s *memObjectStore) keysWithPrefix(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

// cloneTreesOnly returns a new memObjectStore containing only "trees/" objects
// (and no "derived/" artifacts), for full from-scratch equivalence checks.
func (s *memObjectStore) cloneTreesOnly() *memObjectStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	dst := newMemObjectStore()
	for k, v := range s.objects {
		if strings.HasPrefix(k, "trees/") {
			dst.objects[k] = append([]byte(nil), v...)
		}
	}
	return dst
}

type memCommitStore struct {
	mu      sync.RWMutex
	commits map[string]*corev1.Commit
}

func newMemCommitStore() *memCommitStore {
	return &memCommitStore{commits: make(map[string]*corev1.Commit)}
}

func (s *memCommitStore) add(c *corev1.Commit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commits[c.Id] = c
}

func (s *memCommitStore) GetCommit(_ context.Context, commitID string) (*corev1.Commit, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.commits[commitID]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return c, nil
}

type testRepo struct {
	objects *memObjectStore
	commits *memCommitStore
	trees   *treestore.Store
	seq     int
}

func newTestRepo() *testRepo {
	objs := newMemObjectStore()
	return &testRepo{
		objects: objs,
		commits: newMemCommitStore(),
		trees:   treestore.NewUncached(objs),
	}
}

func (r *testRepo) commit(ctx context.Context, parentID string, edits ...treestore.FileEdit) *corev1.Commit {
	r.seq++
	baseTree := treestore.EmptyRootID()
	var parents []string
	if parentID != "" {
		parent, err := r.commits.GetCommit(ctx, parentID)
		if err != nil {
			panic(err)
		}
		baseTree = parent.RootTreeId
		parents = []string{parentID}
	}
	rootTreeID, err := r.trees.ApplyEdits(ctx, baseTree, edits)
	if err != nil {
		panic(fmt.Sprintf("ApplyEdits: %v", err))
	}
	return r.recordCommit(parents, rootTreeID, fmt.Sprintf("commit %d", r.seq))
}

func (r *testRepo) recordCommit(parents []string, rootTreeID, msg string) *corev1.Commit {
	r.seq++
	ts := time.Unix(int64(1700000000+r.seq), 0).UTC()
	commitID := objectid.CommitID(objectid.CommitObject{
		ParentIDs:  parents,
		RootTreeID: rootTreeID,
		Author:     "test-author",
		Message:    msg,
		CreatedAt:  ts,
	})
	c := &corev1.Commit{
		Id:         commitID,
		ParentIds:  parents,
		RootTreeId: rootTreeID,
		Author:     "test-author",
		Message:    msg,
		CreatedAt:  ts.Format(time.RFC3339Nano),
	}
	r.commits.add(c)
	return c
}

func upsertFile(p, content string, mode uint32) treestore.FileEdit {
	if mode == 0 {
		mode = 0o100644
	}
	data := []byte(content)
	return treestore.FileEdit{
		Op:   "upsert",
		Path: p,
		File: &treestore.FileEntry{
			Path:        p,
			BlobID:      objectid.BlobID(data),
			ContentHash: objectid.RawContentHash(data),
			Mode:        mode,
			Size:        int64(len(data)),
		},
	}
}

func mkdirEdit(p string) treestore.FileEdit {
	return treestore.FileEdit{Op: "mkdir", Path: p}
}

func deleteEdit(p string) treestore.FileEdit {
	return treestore.FileEdit{Op: "delete", Path: p}
}
