package service

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"sync"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// listCallCache is a lightweight, request-scoped singleflight memoization table.
// Concurrent goroutines requesting the same key share a single underlying call;
// canceled-context errors are not cached so a sibling caller is never poisoned.
type listCallCache[K comparable, V any] struct {
	mu    sync.Mutex
	items map[K]*listCacheEntry[V]
}

type listCacheEntry[V any] struct {
	done chan struct{}
	val  V
	err  error
}

func (c *listCallCache[K, V]) do(ctx context.Context, key K, fn func() (V, error)) (V, error) {
	c.mu.Lock()
	if c.items == nil {
		c.items = make(map[K]*listCacheEntry[V])
	}
	if entry, ok := c.items[key]; ok {
		c.mu.Unlock()
		<-entry.done
		return entry.val, entry.err
	}
	entry := &listCacheEntry[V]{done: make(chan struct{})}
	c.items[key] = entry
	c.mu.Unlock()

	val, err := fn()
	entry.val = val
	entry.err = err
	if err != nil && ctx.Err() != nil {
		c.mu.Lock()
		if c.items[key] == entry {
			delete(c.items, key)
		}
		c.mu.Unlock()
	}
	close(entry.done)
	return val, err
}

type twoStringKey struct {
	a string
	b string
}

// cachedListRepoStore deduplicates immutable tree, ref, and directory lookups
// across all changesets evaluated in a single ListChangesets RPC.
type cachedListRepoStore struct {
	storage.RepositoryStore
	refs        listCallCache[string, *corev1.Ref]
	rootTrees   listCallCache[string, string]
	filesAtTree listCallCache[twoStringKey, *storage.FileEntry]
	dirsAtTree  listCallCache[twoStringKey, []storage.TreeEntry]
	entries     listCallCache[twoStringKey, *storage.TreeEntry]
	listFiles   listCallCache[twoStringKey, []storage.FileEntry]
}

func (r *cachedListRepoStore) GetRef(ctx context.Context, name string) (*corev1.Ref, error) {
	return r.refs.do(ctx, name, func() (*corev1.Ref, error) {
		return r.RepositoryStore.GetRef(ctx, name)
	})
}

func (r *cachedListRepoStore) RootTreeForCommit(ctx context.Context, commitID string) (string, error) {
	return r.rootTrees.do(ctx, commitID, func() (string, error) {
		return r.RepositoryStore.RootTreeForCommit(ctx, commitID)
	})
}

func (r *cachedListRepoStore) GetFileAtTree(ctx context.Context, rootTreeID, p string) (*storage.FileEntry, error) {
	return r.filesAtTree.do(ctx, twoStringKey{a: rootTreeID, b: p}, func() (*storage.FileEntry, error) {
		return r.RepositoryStore.GetFileAtTree(ctx, rootTreeID, p)
	})
}

func (r *cachedListRepoStore) ListDirectoryAtTree(ctx context.Context, rootTreeID, p string) ([]storage.TreeEntry, error) {
	entries, err := r.dirsAtTree.do(ctx, twoStringKey{a: rootTreeID, b: p}, func() ([]storage.TreeEntry, error) {
		return r.RepositoryStore.ListDirectoryAtTree(ctx, rootTreeID, p)
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(entries), nil
}

func (r *cachedListRepoStore) GetEntry(ctx context.Context, commitID, p string) (*storage.TreeEntry, error) {
	return r.entries.do(ctx, twoStringKey{a: commitID, b: p}, func() (*storage.TreeEntry, error) {
		return r.RepositoryStore.GetEntry(ctx, commitID, p)
	})
}

func (r *cachedListRepoStore) ListFiles(ctx context.Context, commitID, prefix string) ([]storage.FileEntry, error) {
	files, err := r.listFiles.do(ctx, twoStringKey{a: commitID, b: prefix}, func() ([]storage.FileEntry, error) {
		return r.RepositoryStore.ListFiles(ctx, commitID, prefix)
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(files), nil
}

// cachedListObjectStore deduplicates full reads of small config blobs (such as
// .gitslice/config.yaml, owners.yaml, and automations/*.yaml) within one
// ListChangesets RPC. Blobs larger than maxCachedBytes stream through uncached.
type cachedListObjectStore struct {
	ObjectStore
	maxCachedBytes int64
	blobs          listCallCache[string, cachedBlobValue]
}

type cachedBlobValue struct {
	data     []byte
	tooLarge bool
}

func (o *cachedListObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if offset != 0 || length != 0 || o.maxCachedBytes <= 0 {
		return o.ObjectStore.Get(ctx, key, offset, length)
	}
	val, err := o.blobs.do(ctx, key, func() (cachedBlobValue, error) {
		rc, err := o.ObjectStore.Get(ctx, key, 0, 0)
		if err != nil {
			return cachedBlobValue{}, err
		}
		defer rc.Close()
		data, err := io.ReadAll(io.LimitReader(rc, o.maxCachedBytes+1))
		if err != nil {
			return cachedBlobValue{}, err
		}
		if int64(len(data)) > o.maxCachedBytes {
			return cachedBlobValue{tooLarge: true}, nil
		}
		return cachedBlobValue{data: data}, nil
	})
	if err != nil {
		return nil, err
	}
	if val.tooLarge {
		return o.ObjectStore.Get(ctx, key, offset, length)
	}
	return io.NopCloser(bytes.NewReader(val.data)), nil
}

// cachedListAuthStore deduplicates repeated account, role, group, and subject
// lookups across open changesets in one ListChangesets RPC.
type cachedListAuthStore struct {
	storage.AuthStore
	accountKind      listCallCache[string, string]
	accountRole      listCallCache[twoStringKey, string]
	sliceRole        listCallCache[twoStringKey, string]
	sliceGroupRole   listCallCache[twoStringKey, string]
	accountMembers   listCallCache[string, []storage.AccountMember]
	groups           listCallCache[twoStringKey, *storage.AccountGroup]
	subjectForUser   listCallCache[string, string]
	subjectsMu       sync.RWMutex
	subjectsByID     map[string]storage.Subject
	missingSubjects  map[string]bool
	usernamesMu      sync.RWMutex
	usernamesByID    map[string]string
	missingUsernames map[string]bool
}

func (a *cachedListAuthStore) AccountKind(ctx context.Context, accountSlug string) (string, error) {
	return a.accountKind.do(ctx, strings.ToLower(strings.TrimSpace(accountSlug)), func() (string, error) {
		return a.AuthStore.AccountKind(ctx, accountSlug)
	})
}

func (a *cachedListAuthStore) AccountRole(ctx context.Context, subjectID, accountSlug string) (string, error) {
	key := twoStringKey{a: strings.TrimSpace(subjectID), b: strings.ToLower(strings.TrimSpace(accountSlug))}
	return a.accountRole.do(ctx, key, func() (string, error) {
		return a.AuthStore.AccountRole(ctx, subjectID, accountSlug)
	})
}

func (a *cachedListAuthStore) SliceRole(ctx context.Context, subjectID, sliceID string) (string, error) {
	key := twoStringKey{a: strings.TrimSpace(subjectID), b: strings.TrimSpace(sliceID)}
	return a.sliceRole.do(ctx, key, func() (string, error) {
		return a.AuthStore.SliceRole(ctx, subjectID, sliceID)
	})
}

func (a *cachedListAuthStore) SliceGroupRole(ctx context.Context, subjectID, sliceID string) (string, error) {
	key := twoStringKey{a: strings.TrimSpace(subjectID), b: strings.TrimSpace(sliceID)}
	return a.sliceGroupRole.do(ctx, key, func() (string, error) {
		return a.AuthStore.SliceGroupRole(ctx, subjectID, sliceID)
	})
}

func (a *cachedListAuthStore) ListAccountMembers(ctx context.Context, accountSlug string) ([]storage.AccountMember, error) {
	members, err := a.accountMembers.do(ctx, strings.ToLower(strings.TrimSpace(accountSlug)), func() ([]storage.AccountMember, error) {
		return a.AuthStore.ListAccountMembers(ctx, accountSlug)
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(members), nil
}

func (a *cachedListAuthStore) GetGroup(ctx context.Context, accountSlug, name string) (*storage.AccountGroup, error) {
	key := twoStringKey{a: strings.ToLower(strings.TrimSpace(accountSlug)), b: strings.ToLower(strings.TrimSpace(name))}
	return a.groups.do(ctx, key, func() (*storage.AccountGroup, error) {
		return a.AuthStore.GetGroup(ctx, accountSlug, name)
	})
}

func (a *cachedListAuthStore) SubjectIDForUsername(ctx context.Context, username string) (string, error) {
	return a.subjectForUser.do(ctx, strings.ToLower(strings.TrimSpace(username)), func() (string, error) {
		return a.AuthStore.SubjectIDForUsername(ctx, username)
	})
}

func (a *cachedListAuthStore) SubjectsByIDs(ctx context.Context, subjectIDs []string) (map[string]storage.Subject, error) {
	ids := uniqueNonEmptyStrings(subjectIDs...)
	out := make(map[string]storage.Subject, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var missing []string
	a.subjectsMu.RLock()
	for _, id := range ids {
		if subj, ok := a.subjectsByID[id]; ok {
			out[id] = subj
		} else if !a.missingSubjects[id] {
			missing = append(missing, id)
		}
	}
	a.subjectsMu.RUnlock()
	if len(missing) == 0 {
		return out, nil
	}
	fetched, err := a.AuthStore.SubjectsByIDs(ctx, missing)
	if err != nil {
		return nil, err
	}
	a.subjectsMu.Lock()
	if a.subjectsByID == nil {
		a.subjectsByID = make(map[string]storage.Subject, len(missing))
	}
	if a.missingSubjects == nil {
		a.missingSubjects = make(map[string]bool)
	}
	for _, id := range missing {
		if subj, ok := fetched[id]; ok {
			a.subjectsByID[id] = subj
			out[id] = subj
		} else {
			a.missingSubjects[id] = true
		}
	}
	a.subjectsMu.Unlock()
	return out, nil
}

func (a *cachedListAuthStore) UsernamesForSubjects(ctx context.Context, subjectIDs []string) (map[string]string, error) {
	ids := uniqueNonEmptyStrings(subjectIDs...)
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var missing []string
	a.usernamesMu.RLock()
	for _, id := range ids {
		if name, ok := a.usernamesByID[id]; ok {
			out[id] = name
		} else if !a.missingUsernames[id] {
			missing = append(missing, id)
		}
	}
	a.usernamesMu.RUnlock()
	if len(missing) == 0 {
		return out, nil
	}
	fetched, err := a.AuthStore.UsernamesForSubjects(ctx, missing)
	if err != nil {
		return nil, err
	}
	a.usernamesMu.Lock()
	if a.usernamesByID == nil {
		a.usernamesByID = make(map[string]string, len(missing))
	}
	if a.missingUsernames == nil {
		a.missingUsernames = make(map[string]bool)
	}
	for _, id := range missing {
		if name, ok := fetched[id]; ok {
			a.usernamesByID[id] = name
			out[id] = name
		} else {
			a.missingUsernames[id] = true
		}
	}
	a.usernamesMu.Unlock()
	return out, nil
}

// cachedListSliceStore deduplicates per-slice Resolve and ListSliceSecrets
// lookups across open changesets in one ListChangesets RPC.
type cachedListSliceStore struct {
	storage.SliceStore
	resolved listCallCache[string, *corev1.Slice]
	secrets  listCallCache[string, []storage.SliceSecret]
}

func (s *cachedListSliceStore) Resolve(ctx context.Context, ref *corev1.SliceRef) (*corev1.Slice, error) {
	key := sliceRefMapKey(ref)
	if key == "" {
		return s.SliceStore.Resolve(ctx, ref)
	}
	return s.resolved.do(ctx, key, func() (*corev1.Slice, error) {
		return s.SliceStore.Resolve(ctx, ref)
	})
}

func (s *cachedListSliceStore) ListSliceSecrets(ctx context.Context, sliceID string) ([]storage.SliceSecret, error) {
	items, err := s.secrets.do(ctx, strings.TrimSpace(sliceID), func() ([]storage.SliceSecret, error) {
		return s.SliceStore.ListSliceSecrets(ctx, sliceID)
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(items), nil
}

func (s *ChangesetService) withListEvalCache() *ChangesetService {
	if s == nil || s.changesetCore == nil {
		return s
	}
	src := s.changesetCore
	coreCopy := &changesetCore{
		Auth:            src.Auth,
		Blobs:           src.Blobs,
		Changesets:      src.Changesets,
		Repository:      src.Repository,
		Slices:          src.Slices,
		Agents:          src.Agents,
		Checks:          src.Checks,
		Issues:          src.Issues,
		Notifications:   src.Notifications,
		Automations:     src.Automations,
		ObjectStore:     src.ObjectStore,
		Analytics:       src.Analytics,
		validator:       src.validator,
		dispatcher:      src.dispatcher,
		blobService:     src.blobService,
		gitMirrorRunner: src.gitMirrorRunner,
		landQueue:       src.landQueue,
		Leases:          src.Leases,
		NodeID:          src.NodeID,
	}
	if coreCopy.Repository != nil {
		coreCopy.Repository = &cachedListRepoStore{RepositoryStore: coreCopy.Repository}
	}
	if coreCopy.ObjectStore != nil {
		coreCopy.ObjectStore = &cachedListObjectStore{
			ObjectStore:    coreCopy.ObjectStore,
			maxCachedBytes: maxAutomationFileBytes,
		}
	}
	if coreCopy.Auth != nil {
		coreCopy.Auth = &cachedListAuthStore{AuthStore: coreCopy.Auth}
	}
	if coreCopy.Slices != nil {
		coreCopy.Slices = &cachedListSliceStore{SliceStore: coreCopy.Slices}
	}
	return &ChangesetService{changesetCore: coreCopy}
}
