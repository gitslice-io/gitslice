package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/storage"
)

var (
	_ storage.ObjectGCBackend         = (*Stores)(nil)
	_ storage.ObjectLister            = (*ObjectStore)(nil)
	_ storage.ObjectBatchDeleter      = (*ObjectStore)(nil)
	_ storage.PagedObjectGCSource     = (*memoryObjectGCSource)(nil)
	_ storage.PagedPackedTreeGCSource = (*memoryObjectGCSource)(nil)
	_ storage.PackedPackGCSource      = (*memoryObjectGCSource)(nil)
)

type memGCTimestamps struct {
	mu             sync.Mutex
	blobCreatedAt  map[string]time.Time
	objectModTimes map[string]time.Time
}

var (
	memGCTimestampsMu    sync.Mutex
	memGCTimestampsByRef = map[*backend]*memGCTimestamps{}
	memPackedSourceMu    sync.Mutex
	memPackedSourceByRef = map[*backend]storage.PagedPackedTreeGCSource{}
)

// SetPackedTreeGCSource attaches an optional packed-tree GC source (for
// example an in-memory packed index in tests) to s without introducing a
// concrete objectstore/packed driver dependency in package memory.
func (s *Stores) SetPackedTreeGCSource(src storage.PagedPackedTreeGCSource) {
	if s == nil || s.backend == nil {
		return
	}
	memPackedSourceMu.Lock()
	defer memPackedSourceMu.Unlock()
	if src == nil {
		delete(memPackedSourceByRef, s.backend)
		return
	}
	memPackedSourceByRef[s.backend] = src
}

func existingPackedTreeSourceFor(b *backend) storage.PagedPackedTreeGCSource {
	if b == nil {
		return nil
	}
	memPackedSourceMu.Lock()
	defer memPackedSourceMu.Unlock()
	return memPackedSourceByRef[b]
}

func gcTimestampsFor(b *backend) *memGCTimestamps {
	memGCTimestampsMu.Lock()
	defer memGCTimestampsMu.Unlock()
	ts := memGCTimestampsByRef[b]
	if ts == nil {
		ts = &memGCTimestamps{
			blobCreatedAt:  map[string]time.Time{},
			objectModTimes: map[string]time.Time{},
		}
		memGCTimestampsByRef[b] = ts
	}
	return ts
}

func (t *memGCTimestamps) blobTime(blobID string, fallback time.Time) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ts, ok := t.blobCreatedAt[blobID]; ok {
		return ts
	}
	t.blobCreatedAt[blobID] = fallback
	return fallback
}

func (t *memGCTimestamps) setBlobTime(blobID string, ts time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.blobCreatedAt[blobID] = ts.UTC()
}

func (t *memGCTimestamps) deleteBlobTime(blobID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.blobCreatedAt, blobID)
}

func (t *memGCTimestamps) objectTime(key string, fallback time.Time) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ts, ok := t.objectModTimes[key]; ok {
		return ts
	}
	t.objectModTimes[key] = fallback
	return fallback
}

func (t *memGCTimestamps) setObjectTime(key string, ts time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.objectModTimes[key] = ts.UTC()
}

// SetBlobCreatedAt overrides the recorded creation timestamp of blobID for
// grace-window evaluation during RunObjectGC.
func (s *Stores) SetBlobCreatedAt(blobID string, createdAt time.Time) {
	if s == nil || s.backend == nil {
		return
	}
	gcTimestampsFor(s.backend).setBlobTime(blobID, createdAt)
}

// SetObjectModTime overrides the recorded modification timestamp of an object
// key in the in-memory ObjectStore for grace-window evaluation during GC.
func (s *Stores) SetObjectModTime(key string, modTime time.Time) {
	if s == nil || s.backend == nil {
		return
	}
	gcTimestampsFor(s.backend).setObjectTime(key, modTime)
}

// SetChangesetUpdatedAt overrides the updated_at timestamp of changesetID
// (primarily for deterministic testing of abandoned changeset retention).
func (s *Stores) SetChangesetUpdatedAt(changesetID string, updatedAt time.Time) {
	if s == nil || s.backend == nil {
		return
	}
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	if cs := s.backend.changesets[changesetID]; cs != nil {
		cs.UpdatedAt = updatedAt.UTC().Format(time.RFC3339Nano)
	}
}

// ListObjects enumerates in-memory objects whose key begins with prefix,
// returning sizes and modification timestamps for storage.ObjectLister.
func (s *ObjectStore) ListObjects(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	ts := gcTimestampsFor(s.b)

	s.b.mu.Lock()
	out := make([]storage.ObjectInfo, 0, len(s.b.objects))
	for key, data := range s.b.objects {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		out = append(out, storage.ObjectInfo{
			Key:          key,
			Size:         int64(len(data)),
			LastModified: ts.objectTime(key, now),
		})
	}
	s.b.mu.Unlock()

	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// DeleteBatch removes multiple in-memory objects in a single lock acquisition
// for storage.ObjectBatchDeleter.
func (s *ObjectStore) DeleteBatch(ctx context.Context, keys []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(keys) == 0 {
		return nil
	}
	ts := gcTimestampsFor(s.b)
	s.b.mu.Lock()
	for _, key := range keys {
		delete(s.b.objects, key)
	}
	s.b.mu.Unlock()
	ts.mu.Lock()
	for _, key := range keys {
		delete(ts.objectModTimes, key)
	}
	ts.mu.Unlock()
	return nil
}

// RunObjectGC executes online reachable-graph mark-and-sweep GC against the
// in-memory metadata stores and the supplied objectstore.Store (defaulting to
// s.Objects when objects is nil).
func (s *Stores) RunObjectGC(ctx context.Context, objects objectstore.Store, opts storage.ObjectGCOptions) (storage.ObjectGCStats, error) {
	if s == nil || s.backend == nil {
		return storage.ObjectGCStats{}, storage.ErrInvalid
	}
	if objects == nil {
		objects = s.Objects
	}
	return storage.RunObjectGC(ctx, &memoryObjectGCSource{b: s.backend, objects: objects}, objects, opts)
}

type memoryObjectGCSource struct {
	b       *backend
	objects objectstore.Store
}

func (m *memoryObjectGCSource) CollectGCRoots(ctx context.Context, _ objectstore.Store, cutoff time.Time) (storage.ObjectGCRoots, error) {
	if err := ctx.Err(); err != nil {
		return storage.ObjectGCRoots{}, err
	}
	m.b.mu.Lock()
	defer m.b.mu.Unlock()

	var roots storage.ObjectGCRoots

	// 1. All refs.
	for _, ref := range m.b.refs {
		if ref == nil {
			continue
		}
		roots.RootCount++
		if id := strings.TrimSpace(ref.CommitId); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
	}

	// 2. All slice tags.
	for _, tags := range m.b.sliceTags {
		for _, tag := range tags {
			if id := strings.TrimSpace(tag.CommitID); id != "" {
				roots.RootCount++
				roots.CommitIDs = append(roots.CommitIDs, id)
			}
		}
	}

	// 3. All slice releases and release assets.
	for _, rec := range m.b.releases {
		if rec == nil || rec.release == nil {
			continue
		}
		if id := strings.TrimSpace(rec.release.CommitId); id != "" {
			roots.RootCount++
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
	}
	for _, assets := range m.b.releaseAssets {
		for _, asset := range assets {
			if asset == nil {
				continue
			}
			if key := strings.TrimSpace(asset.ObjectKey); key != "" {
				roots.ObjectKeys = append(roots.ObjectKeys, key)
			}
		}
	}

	// 4. Open, draft, submitted, pending_publish, and recent abandoned changesets.
	for _, cs := range m.b.changesets {
		if cs == nil {
			continue
		}
		_, isPending := m.b.pendingAcceptedAt[cs.Id]
		if !isPending && isAbandonedMemoryStatus(cs.Status) {
			updatedAt, ok := parseMemoryTimestamp(cs.UpdatedAt)
			if !ok {
				updatedAt, ok = parseMemoryTimestamp(cs.CreatedAt)
			}
			// Keep recently abandoned changesets within the grace/retention
			// window; expire only those strictly older than cutoff.
			if ok && updatedAt.Before(cutoff) {
				continue
			}
		}
		roots.RootCount++
		if id := strings.TrimSpace(cs.BaseCommitId); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
		if id := strings.TrimSpace(cs.CommitId); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
		for _, ps := range cs.Patchsets {
			if ps == nil {
				continue
			}
			if id := strings.TrimSpace(ps.BaseCommitId); id != "" {
				roots.CommitIDs = append(roots.CommitIDs, id)
			}
			if id := strings.TrimSpace(ps.BaseTreeId); id != "" {
				roots.TreeIDs = append(roots.TreeIDs, id)
			}
			if id := strings.TrimSpace(ps.ResultTreeId); id != "" {
				roots.TreeIDs = append(roots.TreeIDs, id)
			}
			for _, edit := range ps.FileEdits {
				if edit == nil {
					continue
				}
				if id := strings.TrimSpace(edit.BlobId); id != "" {
					roots.BlobIDs = append(roots.BlobIDs, id)
				}
				if h := strings.TrimSpace(edit.ContentHash); h != "" {
					roots.ContentHashes = append(roots.ContentHashes, h)
				}
			}
			for _, base := range ps.PathBases {
				if base == nil {
					continue
				}
				if id := strings.TrimSpace(base.BlobId); id != "" {
					roots.BlobIDs = append(roots.BlobIDs, id)
				}
				if h := strings.TrimSpace(base.ContentHash); h != "" {
					roots.ContentHashes = append(roots.ContentHashes, h)
				}
				if id := strings.TrimSpace(base.TreeId); id != "" {
					roots.TreeIDs = append(roots.TreeIDs, id)
				}
			}
			for _, conflict := range ps.Conflicts {
				if conflict == nil {
					continue
				}
				for _, h := range []string{conflict.BaseContentHash, conflict.LocalContentHash, conflict.RemoteContentHash} {
					if h = strings.TrimSpace(h); h != "" {
						roots.ContentHashes = append(roots.ContentHashes, h)
					}
				}
			}
		}
	}

	return roots, nil
}

func (m *memoryObjectGCSource) GetGCCommit(ctx context.Context, commitID string) (storage.ObjectGCCommitInfo, error) {
	if err := ctx.Err(); err != nil {
		return storage.ObjectGCCommitInfo{}, err
	}
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	c := m.b.commits[commitID]
	if c == nil {
		return storage.ObjectGCCommitInfo{}, storage.ErrNotFound
	}
	return storage.ObjectGCCommitInfo{
		CommitID:   c.Id,
		ParentIDs:  append([]string(nil), c.ParentIds...),
		RootTreeID: c.RootTreeId,
	}, nil
}

func (m *memoryObjectGCSource) ListGCTreeNode(ctx context.Context, rootTreeID, dirPath, dirTreeID string) ([]storage.ObjectGCTreeEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.b.mu.Lock()
	files, dirs, ok := m.b.filesAndDirsForRootTreeLocked(rootTreeID)
	m.b.mu.Unlock()
	if ok && (len(files) > 0 || len(dirs) > 0) {
		entries := directoryEntries(dirPath, files, dirs)
		out := make([]storage.ObjectGCTreeEntry, 0, len(entries))
		for _, entry := range entries {
			gcEntry := storage.ObjectGCTreeEntry{
				Path:        entry.Path,
				Kind:        entry.Kind,
				BlobID:      entry.BlobID,
				ContentHash: entry.ContentHash,
			}
			if entry.Kind == "directory" {
				// Compute a deterministic content-addressed subtree hash so
				// identical subtrees across commits share a TreeID (memoized once)
				// while differing subtrees get distinct TreeIDs.
				gcEntry.TreeID = memorySubtreeHash(entry.Path, files, dirs)
			}
			out = append(out, gcEntry)
		}
		return out, nil
	}
	if m.objects != nil {
		targetTreeID := strings.TrimSpace(dirTreeID)
		targetPath := "/"
		if targetTreeID == "" {
			targetTreeID = strings.TrimSpace(rootTreeID)
			if strings.TrimSpace(dirPath) != "" {
				targetPath = dirPath
			}
		}
		entries, err := treestore.NewUncached(m.objects).ListDirectory(ctx, targetTreeID, targetPath)
		if err == nil {
			out := make([]storage.ObjectGCTreeEntry, 0, len(entries))
			for _, entry := range entries {
				out = append(out, storage.ObjectGCTreeEntry{
					Path:        entry.Path,
					Kind:        entry.Kind,
					TreeID:      entry.TreeID,
					BlobID:      entry.BlobID,
					ContentHash: entry.ContentHash,
				})
			}
			return out, nil
		}
		if !(errors.Is(err, treestore.ErrNotFound) || errors.Is(err, os.ErrNotExist) || errors.Is(err, storage.ErrNotFound)) {
			return nil, err
		}
	}
	if ok {
		return nil, nil
	}
	return nil, storage.ErrNotFound
}

func (m *memoryObjectGCSource) ListGCBlobCandidates(ctx context.Context) ([]storage.ObjectGCCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	ts := gcTimestampsFor(m.b)

	m.b.mu.Lock()
	out := make([]storage.ObjectGCCandidate, 0, len(m.b.blobs))
	for _, blob := range m.b.blobs {
		if blob == nil {
			continue
		}
		out = append(out, storage.ObjectGCCandidate{
			BlobID:          blob.Id,
			ContentHash:     blob.ContentHash,
			StorageLocation: blob.StorageLocation,
			Size:            blob.Size,
			CreatedAt:       ts.blobTime(blob.Id, now),
		})
	}
	m.b.mu.Unlock()

	sort.Slice(out, func(i, j int) bool { return out[i].BlobID < out[j].BlobID })
	return out, nil
}

func (m *memoryObjectGCSource) ListGCBlobCandidatesPage(ctx context.Context, afterBlobID string, limit int) ([]storage.ObjectGCCandidate, error) {
	all, err := m.ListGCBlobCandidates(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = storage.DefaultObjectGCCandidatePageSize
	}
	start := sort.Search(len(all), func(i int) bool {
		return all[i].BlobID > afterBlobID
	})
	if start >= len(all) {
		return nil, nil
	}
	end := start + limit
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], nil
}

func (m *memoryObjectGCSource) DeleteGCBlobs(ctx context.Context, blobIDs []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ts := gcTimestampsFor(m.b)

	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	for _, id := range blobIDs {
		blob := m.b.blobs[id]
		if blob != nil {
			delete(m.b.gitBlobIDs, blob.ContentHash)
			for _, hashes := range m.b.blobSlices {
				delete(hashes, blob.ContentHash)
			}
			delete(m.b.blobs, id)
		}
		ts.deleteBlobTime(id)
	}
	return nil
}

func (m *memoryObjectGCSource) ListGCPackedTreeCandidatesPage(ctx context.Context, afterObjectKey string, limit int) ([]storage.PackedTreeGCCandidate, error) {
	ps := existingPackedTreeSourceFor(m.b)
	if ps == nil {
		return nil, nil
	}
	return ps.ListGCPackedTreeCandidatesPage(ctx, afterObjectKey, limit)
}

func (m *memoryObjectGCSource) DeleteGCPackedTreeKeys(ctx context.Context, objectKeys []string) error {
	ps := existingPackedTreeSourceFor(m.b)
	if ps == nil {
		return nil
	}
	return ps.DeleteGCPackedTreeKeys(ctx, objectKeys)
}

func (m *memoryObjectGCSource) FilterUnreferencedPackKeys(ctx context.Context, packKeys []string) ([]string, error) {
	ps, ok := existingPackedTreeSourceFor(m.b).(storage.PackedPackGCSource)
	if !ok || ps == nil {
		return nil, nil
	}
	return ps.FilterUnreferencedPackKeys(ctx, packKeys)
}

func memorySubtreeHash(dirPath string, files map[string]storage.FileEntry, dirs map[string]struct{}) string {
	prefix := strings.TrimRight(dirPath, "/") + "/"
	type subtreeSnapshot struct {
		Files []storage.FileEntry `json:"files"`
		Dirs  []string            `json:"dirs"`
	}
	var snap subtreeSnapshot
	for _, f := range files {
		if strings.HasPrefix(f.Path, prefix) {
			rel := strings.TrimPrefix(f.Path, prefix)
			cp := f
			cp.Path = rel
			snap.Files = append(snap.Files, cp)
		}
	}
	sort.Slice(snap.Files, func(i, j int) bool { return snap.Files[i].Path < snap.Files[j].Path })
	for d := range dirs {
		if strings.HasPrefix(d, prefix) {
			snap.Dirs = append(snap.Dirs, strings.TrimPrefix(d, prefix))
		}
	}
	sort.Strings(snap.Dirs)
	payload, _ := json.Marshal(snap)
	sum := sha256.Sum256(payload)
	return "mem_subtree:" + hex.EncodeToString(sum[:])
}

func isAbandonedMemoryStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "abandoned", "discarded", "terminal_discarded", "terminal-discarded":
		return true
	default:
		return false
	}
}

func parseMemoryTimestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}
