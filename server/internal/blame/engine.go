// Package blame adapts gitslice.io/gitslice/vfs/blame to server storage types
// (storage.RepositoryStore, storage.BlameStore, *corev1.Commit) and provides
// the background blame snapshot warmer (design/27_blame.md).
package blame

import (
	"context"
	"errors"
	"strings"
	"sync"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	vfsblame "gitslice.io/gitslice/vfs/blame"
)

var (
	// ErrTooLarge reports that a file version exceeds MaxBytes and cannot be blamed.
	ErrTooLarge = vfsblame.ErrTooLarge
	// ErrBinary reports that a file version contains binary NUL bytes.
	ErrBinary = vfsblame.ErrBinary
)

const (
	MaxCommits        = vfsblame.DefaultMaxCommits
	MaxBytes          = vfsblame.DefaultMaxBytes
	PageSize          = vfsblame.DefaultPageSize
	MoveConcurrency   = vfsblame.MoveConcurrency
	MaxMoveCandidates = vfsblame.MaxMoveCandidates
)

// SetFromIndex turns planning blame steps from the history index on or off (on
// by default); for tests.
func SetFromIndex(on bool) { vfsblame.SetFromIndex(on) }

// FromIndex reports whether history-index step planning is enabled.
func FromIndex() bool { return vfsblame.FromIndex() }

// ObjectGetter reads stored blob objects by key.
type ObjectGetter = vfsblame.ObjectGetter

// Version holds one file version's content hash and split lines.
type Version = vfsblame.Version

// SplitLines splits file data into newline-terminated line strings.
func SplitLines(data []byte) []string { return vfsblame.SplitLines(data) }

// Trace wraps vfs/blame.Trace so server callers can log *Result directly.
type Trace struct {
	*vfsblame.Trace
}

// NewTrace creates a new blame trace starting now.
func NewTrace() *Trace {
	return &Trace{Trace: vfsblame.NewTrace()}
}

// WithTrace attaches trace to ctx for vfs/blame instrumentation.
func WithTrace(ctx context.Context, trace *Trace) context.Context {
	if trace == nil {
		return ctx
	}
	return vfsblame.WithTrace(ctx, trace.Trace)
}

// TraceFrom returns the Trace stored in ctx, or nil.
func TraceFrom(ctx context.Context) *Trace {
	t := vfsblame.TraceFrom(ctx)
	if t == nil {
		return nil
	}
	return &Trace{Trace: t}
}

// LogAttrs returns structured slog attributes summarizing the trace and result.
func (t *Trace) LogAttrs(p string, walked *Result) []any {
	var wr *vfsblame.WalkResult
	if walked != nil {
		wr = &vfsblame.WalkResult{
			Owners:      walked.Owners,
			Truncated:   walked.Truncated,
			Walked:      walked.Walked,
			Steps:       walked.Steps,
			SnapshotHit: walked.SnapshotHit,
			Guessed:     walked.Guessed,
		}
	}
	return t.Trace.LogAttrs(p, wr)
}

// Engine executes blame walks using server storage backed by gitslice.io/gitslice/vfs/blame.
type Engine struct {
	Repository storage.RepositoryStore
	Blames     storage.BlameStore
	Objects    ObjectGetter
}

// CommitFilters scopes commit listing during a blame walk.
type CommitFilters struct {
	Prefixes                    []string
	EntityRefs                  []storage.HistoryEntityRef
	IncludePrefixesWithEntities bool
	Filtered                    bool
}

// Result holds the computed per-line owners and walk statistics.
type Result struct {
	Owners      []string
	Truncated   bool
	Walked      int
	Steps       int
	SnapshotHit bool
	// Guessed is true when the walk ran out of listed history before creation
	// or a snapshot (and without hitting MaxCommits), so no snapshot was stored.
	Guessed bool
	// Commits holds the commits the walk read, by id.
	Commits map[string]*corev1.Commit
}

// Step is one commit of the walk: the file's version right after the commit,
// and right before it (nil when the commit created it).
type Step struct {
	Commit  *corev1.Commit
	Path    string
	Version Version
	Parent  *Version
}

// WalkState holds mutable state across commit pages of a blame walk.
type WalkState struct {
	RefName      string
	Filters      CommitFilters
	HeadCommitID string
	HeadPath     string
	HeadEntry    *storage.FileEntry
	CanReadPath  func(string) bool
	PageSize     int

	// OnPageContexts is an optional test hook observing each page's read-ahead
	// contexts so tests can assert per-page cancellation on return.
	OnPageContexts func(blobsCtx, prefetchCtx context.Context)
}

func (e *Engine) newWalker(refName string, filters CommitFilters) (*vfsblame.Walker, *repoHistoryAdapter) {
	adapter := &repoHistoryAdapter{
		engine:  e,
		refName: refName,
		filters: filters,
		commits: map[string]*corev1.Commit{},
	}
	var snaps vfsblame.BatchSnapshotStore
	if e.Blames != nil {
		snaps = blameStoreAdapter{store: e.Blames}
	}
	return &vfsblame.Walker{
		History:    adapter,
		Snapshots:  snaps,
		Objects:    e.Objects,
		MaxCommits: MaxCommits,
		MaxBytes:   MaxBytes,
	}, adapter
}

// Entry finds the file at p in commitID; found is false when there is none.
func (e *Engine) Entry(ctx context.Context, commitID, p string) (*storage.FileEntry, bool, error) {
	if t := vfsblame.TraceFrom(ctx); t != nil {
		t.Entries.Add(1)
	}
	entry, err := e.Repository.GetFile(ctx, commitID, p)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if entry.Size > MaxBytes {
		w, _ := e.newWalker("", CommitFilters{})
		_, _, err = w.Entry(ctx, commitID, p)
		return nil, false, err
	}
	return entry, true, nil
}

// Lines reads a file version's lines, refusing binary or oversized files.
func (e *Engine) Lines(ctx context.Context, p, contentHash string, size int64) ([]string, error) {
	w, _ := e.newWalker("", CommitFilters{})
	return w.Lines(ctx, p, contentHash, size)
}

// LinesByHash reads a file version's lines by content hash alone, capping read
// size at MaxBytes.
func (e *Engine) LinesByHash(ctx context.Context, contentHash string) ([]string, error) {
	w, _ := e.newWalker("", CommitFilters{})
	return w.LinesByHash(ctx, contentHash)
}

// VersionAt reads the file at p in commitID; found is false when absent.
func (e *Engine) VersionAt(ctx context.Context, commitID, p string) (Version, bool, error) {
	w, _ := e.newWalker("", CommitFilters{})
	return w.VersionAt(ctx, commitID, p)
}

// MovedFrom finds where a file was before a commit that moved it.
func (e *Engine) MovedFrom(ctx context.Context, commit *corev1.Commit, movedTo string, moved Version, canReadPath func(string) bool) (string, bool, error) {
	w, _ := e.newWalker("", CommitFilters{})
	return w.MovedFrom(ctx, toVFSCommit(commit), movedTo, moved, canReadPath)
}

// SnapshotReadable reports whether every commit credited by snapshot touches
// at least one path readable to the caller.
func (e *Engine) SnapshotReadable(ctx context.Context, snapshot *storage.BlameSnapshot, known map[string]*corev1.Commit, canReadPath func(string) bool) bool {
	if canReadPath == nil || snapshot == nil {
		return true
	}
	w, adapter := e.newWalker("", CommitFilters{})
	vfsKnown := make(map[string]vfsblame.Commit, len(known))
	for id, c := range known {
		if c != nil {
			vfsKnown[id] = toVFSCommit(c)
			adapter.recordCommit(c)
		}
	}
	ok := w.SnapshotReadable(ctx, toVFSSnapshot(snapshot), vfsKnown, canReadPath)
	adapter.copyCommitsInto(known)
	return ok
}

// Walk computes per-line commit attribution for headPath at headCommitID.
func (e *Engine) Walk(ctx context.Context, refName string, filters CommitFilters, headCommitID, p string, headEntry *storage.FileEntry, canReadPath func(string) bool) (Result, error) {
	return e.WalkWithState(ctx, &WalkState{
		RefName:      refName,
		Filters:      filters,
		HeadCommitID: headCommitID,
		HeadPath:     p,
		HeadEntry:    headEntry,
		CanReadPath:  canReadPath,
		PageSize:     PageSize,
	})
}

// WalkWithState runs a blame walk using caller-provided state (e.g. custom page
// size or test hooks).
func (e *Engine) WalkWithState(ctx context.Context, st *WalkState) (Result, error) {
	w, adapter := e.newWalker(st.RefName, st.Filters)
	var headFile vfsblame.FileVersion
	if st.HeadEntry != nil {
		headFile = vfsblame.FileVersion{
			Path:        st.HeadPath,
			ContentHash: st.HeadEntry.ContentHash,
			Size:        st.HeadEntry.Size,
		}
	}
	res, err := w.WalkWithState(ctx, &vfsblame.WalkState{
		HeadCommitID:   st.HeadCommitID,
		HeadPath:       st.HeadPath,
		HeadFile:       headFile,
		CanReadPath:    st.CanReadPath,
		PageSize:       st.PageSize,
		OnPageContexts: st.OnPageContexts,
	})
	commits := map[string]*corev1.Commit{}
	adapter.copyCommitsInto(commits)
	return Result{
		Owners:      res.Owners,
		Truncated:   res.Truncated,
		Walked:      res.Walked,
		Steps:       res.Steps,
		SnapshotHit: res.SnapshotHit,
		Guessed:     res.Guessed,
		Commits:     commits,
	}, err
}

// Carry takes the blame of a step's parent version (owners, one per line) to
// the step's own version via gitslice.io/gitslice/vfs/blame.Carry.
func Carry(owners []string, step Step) []string {
	return vfsblame.Carry(owners, vfsblame.Step{
		Commit:  toVFSCommit(step.Commit),
		Path:    step.Path,
		Version: step.Version,
		Parent:  step.Parent,
	})
}

// ListCommitPage reads one page of commits matching filters.
func (e *Engine) ListCommitPage(ctx context.Context, refName string, filters CommitFilters, limit int, token string) (*storage.CommitListPage, error) {
	switch {
	case filters.Filtered && len(filters.Prefixes) == 0 && len(filters.EntityRefs) == 0:
		return &storage.CommitListPage{}, nil
	case len(filters.EntityRefs) > 0 && filters.IncludePrefixesWithEntities:
		return e.Repository.ListCommitPageByEntityRefsOrPathPrefixes(ctx, refName, filters.EntityRefs, filters.Prefixes, limit, token)
	case len(filters.EntityRefs) > 0:
		return e.Repository.ListCommitPageByEntityRefs(ctx, refName, filters.EntityRefs, limit, token)
	case len(filters.Prefixes) == 0:
		return e.Repository.ListCommitPage(ctx, refName, limit, token)
	default:
		return e.Repository.ListCommitPageByPathPrefixes(ctx, refName, filters.Prefixes, limit, token)
	}
}

// HistoryEntityRefsForPathPrefixes resolves history entity refs for move-following.
func (e *Engine) HistoryEntityRefsForPathPrefixes(ctx context.Context, refName, pathFilter string, prefixes []string) ([]storage.HistoryEntityRef, bool, error) {
	entities, err := e.Repository.CurrentPathEntitiesByPrefixes(ctx, refName, prefixes)
	if err != nil {
		return nil, false, err
	}
	exactEntities, err := e.Repository.CurrentPathEntitiesByPaths(ctx, refName, []string{pathFilter})
	if err != nil {
		return nil, false, err
	}
	ancestorEntities, err := e.Repository.CurrentPathEntitiesByPaths(ctx, refName, ancestorPaths(pathFilter))
	if err != nil {
		return nil, false, err
	}
	entities = append(entities, ancestorEntities...)
	seen := map[string]struct{}{}
	out := make([]storage.HistoryEntityRef, 0, len(entities))
	for _, entity := range entities {
		if entity.AccountID == "" || entity.EntityID == "" {
			continue
		}
		key := entity.AccountID + "\x00" + entity.EntityID
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, storage.HistoryEntityRef{AccountID: entity.AccountID, EntityID: entity.EntityID})
	}
	includePrefixes := true
	for _, entity := range exactEntities {
		if entity.Path == pathFilter && entity.Kind == "file" {
			includePrefixes = false
			break
		}
	}
	return out, includePrefixes, nil
}

func ancestorPaths(p string) []string {
	p = strings.TrimRight(p, "/")
	if p == "" || p == "/" {
		return nil
	}
	segments := strings.Split(strings.Trim(p, "/"), "/")
	if len(segments) <= 1 {
		return nil
	}
	out := make([]string, 0, len(segments)-1)
	for i := 1; i < len(segments); i++ {
		out = append(out, "/"+strings.Join(segments[:i], "/"))
	}
	return out
}

type repoHistoryAdapter struct {
	engine  *Engine
	refName string
	filters CommitFilters

	mu      sync.Mutex
	commits map[string]*corev1.Commit
}

func (a *repoHistoryAdapter) recordCommit(c *corev1.Commit) {
	if c == nil || c.Id == "" {
		return
	}
	a.mu.Lock()
	a.commits[c.Id] = c
	a.mu.Unlock()
}

func (a *repoHistoryAdapter) copyCommitsInto(dst map[string]*corev1.Commit) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, c := range a.commits {
		dst[id] = c
	}
}

func (a *repoHistoryAdapter) GetFile(ctx context.Context, commitID, p string) (vfsblame.FileVersion, bool, error) {
	entry, err := a.engine.Repository.GetFile(ctx, commitID, p)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return vfsblame.FileVersion{}, false, nil
		}
		return vfsblame.FileVersion{}, false, err
	}
	return vfsblame.FileVersion{
		Path:        entry.Path,
		ContentHash: entry.ContentHash,
		Size:        entry.Size,
	}, true, nil
}

func (a *repoHistoryAdapter) GetCommit(ctx context.Context, commitID string) (vfsblame.Commit, error) {
	c, err := a.engine.Repository.GetCommit(ctx, commitID)
	if err != nil {
		return vfsblame.Commit{}, err
	}
	a.recordCommit(c)
	return toVFSCommit(c), nil
}

func (a *repoHistoryAdapter) GetCommits(ctx context.Context, commitIDs []string) (map[string]vfsblame.Commit, error) {
	loaded, err := a.engine.Repository.GetCommits(ctx, commitIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]vfsblame.Commit, len(loaded))
	for id, c := range loaded {
		if c != nil {
			a.recordCommit(c)
			out[id] = toVFSCommit(c)
		}
	}
	return out, nil
}

func (a *repoHistoryAdapter) ListCommitPage(ctx context.Context, limit int, pageToken string) (vfsblame.CommitPage, error) {
	page, err := a.engine.ListCommitPage(ctx, a.refName, a.filters, limit, pageToken)
	if err != nil {
		return vfsblame.CommitPage{}, err
	}
	out := make([]vfsblame.Commit, 0, len(page.Commits))
	for _, c := range page.Commits {
		if c != nil {
			a.recordCommit(c)
			out = append(out, toVFSCommit(c))
		}
	}
	return vfsblame.CommitPage{
		Commits:       out,
		NextPageToken: page.NextPageToken,
	}, nil
}

func (a *repoHistoryAdapter) FileChanges(ctx context.Context, commitIDs []string) ([]vfsblame.FileChange, error) {
	list, err := a.engine.Repository.FileChanges(ctx, a.refName, commitIDs)
	if err != nil {
		return nil, err
	}
	out := make([]vfsblame.FileChange, len(list))
	for i, ch := range list {
		out[i] = vfsblame.FileChange{
			CommitID:    ch.CommitID,
			Path:        ch.Path,
			OldPath:     ch.OldPath,
			ChangeKind:  ch.ChangeKind,
			ContentHash: ch.ContentHash,
		}
	}
	return out, nil
}

type blameStoreAdapter struct {
	store storage.BlameStore
}

func (b blameStoreAdapter) BlameSnapshots(ctx context.Context, commitIDs []string) (map[string]map[string]*vfsblame.OwnersSnapshot, error) {
	raw, err := b.store.BlameSnapshots(ctx, commitIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[string]*vfsblame.OwnersSnapshot, len(raw))
	for cid, byPath := range raw {
		inner := make(map[string]*vfsblame.OwnersSnapshot, len(byPath))
		for p, snap := range byPath {
			if snap != nil {
				inner[p] = toVFSSnapshot(snap)
			}
		}
		out[cid] = inner
	}
	return out, nil
}

func (b blameStoreAdapter) PutBlameSnapshot(ctx context.Context, snapshot vfsblame.OwnersSnapshot) error {
	return b.store.PutBlameSnapshot(ctx, storage.BlameSnapshot{
		CommitID:    snapshot.CommitID,
		Path:        snapshot.Path,
		ContentHash: snapshot.ContentHash,
		Truncated:   snapshot.Truncated,
		Owners:      snapshot.Owners,
	})
}

func toVFSCommit(c *corev1.Commit) vfsblame.Commit {
	if c == nil {
		return vfsblame.Commit{}
	}
	return vfsblame.Commit{
		ID:           c.Id,
		ParentIDs:    c.ParentIds,
		ChangedPaths: c.ChangedPaths,
	}
}

func toVFSSnapshot(s *storage.BlameSnapshot) *vfsblame.OwnersSnapshot {
	if s == nil {
		return nil
	}
	return &vfsblame.OwnersSnapshot{
		CommitID:    s.CommitID,
		Path:        s.Path,
		ContentHash: s.ContentHash,
		Truncated:   s.Truncated,
		Owners:      s.Owners,
	}
}
