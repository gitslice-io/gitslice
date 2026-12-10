// Package blame adapts gitslice.io/gitslice/vfs/blame to server storage types
// (storage.RepositoryStore, storage.BlameStore, *corev1.Commit) and provides
// the background blame snapshot warmer (design/27_blame.md).
package blame

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"

	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	vfsblame "gitslice.io/gitslice/vfs/blame"
	"golang.org/x/sync/errgroup"
)

var (
	asyncSnapshotPutSem = make(chan struct{}, 16)
	globalBlameWalkSem  = make(chan struct{}, globalBlameWalkConcurrency)
	fromIndexDisabled   atomic.Bool
)

const (
	globalBlameWalkConcurrency = 8
	unlistedCommitLimit        = 100
)

func acquireBlameWalkSlot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case globalBlameWalkSem <- struct{}{}:
		return func() { <-globalBlameWalkSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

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
func SetFromIndex(on bool) { fromIndexDisabled.Store(!on) }

// FromIndex reports whether history-index step planning is enabled.
func FromIndex() bool { return !fromIndexDisabled.Load() }

// ObjectGetter reads stored blob objects by key.
type ObjectGetter = vfsblame.ObjectGetter

// Version holds one file version's content hash and split lines.
type Version struct {
	Hash  string
	Lines []string
}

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
	var wr *vfsblame.Result
	if walked != nil {
		wr = &vfsblame.Result{
			LineCount:   len(walked.Owners),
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
	// AsyncSnapshotPut persists newly computed snapshots asynchronously so
	// interactive BlameFile responses do not block on object-store writes.
	AsyncSnapshotPut bool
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

func (e *Engine) newVFSEngine(refName string, filters CommitFilters, snapshotPaths []string, headHash string) (*vfsblame.Engine, *repoHistoryAdapter) {
	adapter := &repoHistoryAdapter{
		engine:   e,
		refName:  refName,
		filters:  filters,
		headHash: headHash,
		commits:  map[string]*corev1.Commit{},
	}
	var snaps vfsblame.SnapshotStore
	if e.Blames != nil {
		snaps = blameStoreAdapter{
			store:    e.Blames,
			paths:    snapshotPaths,
			asyncPut: e.AsyncSnapshotPut,
		}
	}
	return &vfsblame.Engine{
		History:    adapter,
		Objects:    e.Objects,
		Snapshots:  snaps,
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
		return nil, false, ErrTooLarge
	}
	return entry, true, nil
}

// Lines reads a file version's lines, refusing binary or oversized files.
func (e *Engine) Lines(ctx context.Context, _ string, contentHash string, size int64) ([]string, error) {
	if size > MaxBytes {
		return nil, ErrTooLarge
	}
	return e.readLinesByHash(ctx, contentHash, size)
}

// LinesByHash reads a file version's lines by content hash alone, capping read
// size at MaxBytes.
func (e *Engine) LinesByHash(ctx context.Context, contentHash string) ([]string, error) {
	return e.readLinesByHash(ctx, contentHash, 0)
}

func (e *Engine) readLinesByHash(ctx context.Context, contentHash string, sizeHint int64) ([]string, error) {
	if t := vfsblame.TraceFrom(ctx); t != nil {
		t.Blobs.Add(1)
	}
	rc, err := e.Objects.Get(ctx, objectstore.BlobKey(contentHash), 0, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	buf := bytes.NewBuffer(make([]byte, 0, min(max(sizeHint+1, 512), MaxBytes+1)))
	if _, err := buf.ReadFrom(io.LimitReader(rc, MaxBytes+1)); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > MaxBytes {
		return nil, ErrTooLarge
	}
	data := buf.Bytes()
	if vfsblame.IsBinary(data) {
		return nil, ErrBinary
	}
	return vfsblame.SplitLines(data), nil
}

// VersionAt reads the file at p in commitID; found is false when absent.
func (e *Engine) VersionAt(ctx context.Context, commitID, p string) (Version, bool, error) {
	entry, found, err := e.Entry(ctx, commitID, p)
	if err != nil || !found {
		return Version{}, found, err
	}
	lines, err := e.Lines(ctx, p, entry.ContentHash, entry.Size)
	if err != nil {
		return Version{}, false, err
	}
	return Version{Hash: entry.ContentHash, Lines: lines}, true, nil
}

// MovedFrom finds where a file was before a commit that moved it.
func (e *Engine) MovedFrom(ctx context.Context, commit *corev1.Commit, movedTo string, moved Version, canReadPath func(string) bool) (string, bool, error) {
	eng, _ := e.newVFSEngine("", CommitFilters{}, nil, "")
	return eng.MovedFrom(ctx, toVFSCommit(commit), movedTo, moved.Hash, []byte(strings.Join(moved.Lines, "")), canReadPath)
}

// SnapshotReadable reports whether every commit credited by snapshot touches
// at least one path readable to the caller.
func (e *Engine) SnapshotReadable(ctx context.Context, snapshot *storage.BlameSnapshot, known map[string]*corev1.Commit, canReadPath func(string) bool) bool {
	if canReadPath == nil || snapshot == nil {
		return true
	}
	eng, adapter := e.newVFSEngine("", CommitFilters{}, nil, "")
	vfsKnown := make(map[string]vfsblame.CommitInfo, len(known))
	for id, c := range known {
		if c != nil {
			vfsKnown[id] = toVFSCommit(c)
			adapter.recordCommit(c)
		}
	}
	ok := eng.SnapshotReadable(ctx, toVFSSnapshot(snapshot), vfsKnown, canReadPath)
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
	if st.OnPageContexts == nil {
		if fast, ok := e.tryFastPathSnapshot(ctx, st); ok {
			return fast, nil
		}
	}
	release, err := acquireBlameWalkSlot(ctx)
	if err != nil {
		return Result{}, err
	}
	defer release()

	snapshotPaths := e.resolveSnapshotPaths(ctx, st.RefName, st.HeadPath, st.Filters)
	headHash := ""
	if st.HeadEntry != nil {
		headHash = st.HeadEntry.ContentHash
	}
	eng, adapter := e.newVFSEngine(st.RefName, st.Filters, snapshotPaths, headHash)

	opts := make([]vfsblame.Option, 0, 4)
	if st.CanReadPath != nil {
		opts = append(opts, vfsblame.WithCanReadPath(st.CanReadPath))
	}
	if st.PageSize > 0 {
		opts = append(opts, vfsblame.WithPageSize(st.PageSize))
	}
	if st.HeadEntry != nil {
		opts = append(opts, vfsblame.WithHeadFile(vfsblame.FileVersion{
			Path:        st.HeadPath,
			ContentHash: st.HeadEntry.ContentHash,
			Size:        st.HeadEntry.Size,
		}))
	}
	if st.OnPageContexts != nil {
		opts = append(opts, vfsblame.WithOnPageContext(func(pageCtx context.Context) {
			st.OnPageContexts(pageCtx, pageCtx)
		}))
	}

	res, err := eng.Blame(ctx, st.HeadCommitID, st.HeadPath, opts...)
	if err != nil {
		return Result{}, err
	}
	commits := map[string]*corev1.Commit{}
	adapter.copyCommitsInto(commits)
	return Result{
		Owners:      vfsblame.ExpandRanges(res.Ranges, res.LineCount),
		Truncated:   res.Truncated,
		Walked:      res.Walked,
		Steps:       res.Steps,
		SnapshotHit: res.SnapshotHit,
		Guessed:     res.Guessed,
		Commits:     commits,
	}, nil
}

// tryFastPathSnapshot attempts an O(1) warm-snapshot hit at HEAD or at the
// newest indexed commit touching HeadPath, avoiding a full page scan and
// FileChanges fetch when the file's blame snapshot is already up to date.
func (e *Engine) tryFastPathSnapshot(ctx context.Context, st *WalkState) (Result, bool) {
	pathStore, ok := e.Blames.(storage.PathBlameStore)
	if !ok || st == nil || st.HeadEntry == nil || st.HeadCommitID == "" || st.HeadPath == "" || st.HeadEntry.ContentHash == "" {
		return Result{}, false
	}
	headHash := st.HeadEntry.ContentHash
	checkSnapshot := func(snap *storage.BlameSnapshot, known map[string]*corev1.Commit) (Result, bool) {
		if snap == nil || snap.ContentHash != headHash {
			return Result{}, false
		}
		if !e.SnapshotReadable(ctx, snap, known, st.CanReadPath) {
			return Result{}, false
		}
		return Result{
			Owners:      snap.Owners,
			Truncated:   snap.Truncated,
			Walked:      1,
			Steps:       0,
			SnapshotHit: true,
			Commits:     known,
		}, true
	}

	// 1. Direct primary-key lookup at HEAD (0 extra queries when HEAD touched this file).
	if snap, err := pathStore.BlameSnapshot(ctx, st.HeadCommitID, st.HeadPath); err == nil && snap != nil {
		if res, ok := checkSnapshot(snap, map[string]*corev1.Commit{}); ok {
			return res, true
		}
	}

	// 2. Look up only the newest commit (LIMIT 1) touching this file.
	page, err := e.ListCommitPage(ctx, st.RefName, st.Filters, 1, "")
	if err != nil || page == nil || len(page.Commits) == 0 || page.Commits[0] == nil {
		return Result{}, false
	}
	latest := page.Commits[0]
	if latest.Id == "" || latest.Id == st.HeadCommitID {
		return Result{}, false
	}
	// Verify no unindexed commit modified HeadPath after latest.
	var (
		latestEntry *storage.FileEntry
		entryFound  bool
		entryErr    error
		snap        *storage.BlameSnapshot
		snapErr     error
	)
	var group errgroup.Group
	group.Go(func() error {
		latestEntry, entryFound, entryErr = e.Entry(ctx, latest.Id, st.HeadPath)
		return nil
	})
	group.Go(func() error {
		snap, snapErr = pathStore.BlameSnapshot(ctx, latest.Id, st.HeadPath)
		return nil
	})
	_ = group.Wait()
	if entryErr != nil || !entryFound || latestEntry == nil || latestEntry.ContentHash != headHash {
		return Result{}, false
	}
	if snapErr != nil || snap == nil {
		return Result{}, false
	}
	known := map[string]*corev1.Commit{latest.Id: latest}
	return checkSnapshot(snap, known)
}

func (e *Engine) resolveSnapshotPaths(ctx context.Context, refName, headPath string, filters CommitFilters) []string {
	if _, ok := e.Blames.(storage.PathBlameStore); !ok || headPath == "" {
		return nil
	}
	// Always restrict snapshot queries to at least headPath so a cold walk over
	// large commits never hydrates every file's blame snapshot into memory.
	// When history entity refs are present, include all historical paths for
	// those entities so renamed files still hit older snapshots.
	seen := map[string]struct{}{headPath: {}}
	out := []string{headPath}
	if len(filters.EntityRefs) == 0 {
		return out
	}
	reader, ok := e.Repository.(storage.EntityFileChangeReader)
	if !ok {
		return out
	}
	entityPaths, err := reader.EntityPathsForEntities(ctx, refName, filters.EntityRefs)
	if err != nil {
		return out
	}
	for _, p := range entityPaths {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// Carry takes the blame of a step's parent version (owners, one per line) to
// the step's own version via gitslice.io/gitslice/vfs/blame.CarryOwners.
func Carry(owners []string, step Step) []string {
	commitID := step.Commit.GetId()
	if step.Parent == nil {
		out := make([]string, len(step.Version.Lines))
		for i := range out {
			out[i] = commitID
		}
		return out
	}
	return vfsblame.CarryOwners(step.Parent.Lines, owners, step.Version.Lines, commitID, 0)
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
	var (
		entities         []storage.CurrentPathEntity
		exactEntities    []storage.CurrentPathEntity
		ancestorEntities []storage.CurrentPathEntity
	)
	ancestors := ancestorPaths(pathFilter)
	group, gctx := errgroup.WithContext(ctx)
	group.Go(func() error {
		var err error
		entities, err = e.Repository.CurrentPathEntitiesByPrefixes(gctx, refName, prefixes)
		return err
	})
	group.Go(func() error {
		var err error
		exactEntities, err = e.Repository.CurrentPathEntitiesByPaths(gctx, refName, []string{pathFilter})
		return err
	})
	if len(ancestors) > 0 {
		group.Go(func() error {
			var err error
			ancestorEntities, err = e.Repository.CurrentPathEntitiesByPaths(gctx, refName, ancestors)
			return err
		})
	}
	if err := group.Wait(); err != nil {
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
	if len(out) > 0 {
		expanded, err := e.Repository.ExpandEntityLineage(ctx, out, 16)
		if err != nil {
			return nil, false, err
		}
		if len(expanded) > 0 {
			out = expanded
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
