package blame

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	"golang.org/x/sync/errgroup"
)

const (
	// DefaultPageSize is the default commit page size for paged blame walks.
	DefaultPageSize = 100
	// MoveConcurrency bounds concurrent candidate lookups during move detection.
	MoveConcurrency = 16
	// MaxMoveCandidates bounds how many changed paths are inspected per commit
	// during move detection.
	MaxMoveCandidates = 64

	prefetchWindow = 16
	unlistedMax    = 100
)

var fromIndex atomic.Bool

func init() { fromIndex.Store(true) }

// SetFromIndex turns planning blame steps from the history index on or off
// (on by default); primarily for tests.
func SetFromIndex(on bool) { fromIndex.Store(on) }

// FromIndex reports whether history-index step planning is enabled.
func FromIndex() bool { return fromIndex.Load() }

// ObjectGetter reads stored blob objects by key.
type ObjectGetter interface {
	Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
}

// Commit holds the commit fields needed during a paged blame walk.
type Commit struct {
	ID           string
	ParentIDs    []string
	ChangedPaths []string
}

// CommitPage is one page of commits returned by a PagedHistoryReader.
type CommitPage struct {
	Commits       []Commit
	NextPageToken string
}

// OwnersSnapshot stores per-line commit owners for one (commit, path) version.
type OwnersSnapshot struct {
	CommitID    string
	Path        string
	ContentHash string
	Truncated   bool
	Owners      []string
}

// Version holds one file version's content hash and split lines.
type Version struct {
	Hash  string
	Lines []string
}

// Step is one commit of a walk: the file's version right after the commit,
// and right before it (nil when the commit created it).
type Step struct {
	Commit  Commit
	Path    string
	Version Version
	Parent  *Version
}

// PagedHistoryReader supplies paged commit history, file lookups, and optional
// indexed file-change rows to Walker.
type PagedHistoryReader interface {
	GetFile(ctx context.Context, commitID, p string) (FileVersion, bool, error)
	GetCommit(ctx context.Context, commitID string) (Commit, error)
	GetCommits(ctx context.Context, commitIDs []string) (map[string]Commit, error)
	ListCommitPage(ctx context.Context, limit int, pageToken string) (CommitPage, error)
	FileChanges(ctx context.Context, commitIDs []string) ([]FileChange, error)
}

// BatchSnapshotStore reads and writes per-line OwnersSnapshots in batches.
type BatchSnapshotStore interface {
	BlameSnapshots(ctx context.Context, commitIDs []string) (map[string]map[string]*OwnersSnapshot, error)
	PutBlameSnapshot(ctx context.Context, snapshot OwnersSnapshot) error
}

// Trace counts what one blame walk did and times its stages for structured logging.
type Trace struct {
	Start      time.Time
	last       time.Time
	stages     []any
	Entries    atomic.Int64 // file lookups in a commit
	Blobs      atomic.Int64 // file contents read
	Candidates atomic.Int64 // paths a move search considered
	IndexSteps atomic.Int64 // steps planned from the history index
	TreeSteps  atomic.Int64 // steps that read the commit's tree
}

type traceKey struct{}

// NewTrace creates a new blame trace starting now.
func NewTrace() *Trace {
	now := time.Now()
	return &Trace{Start: now, last: now}
}

// WithTrace attaches trace to ctx.
func WithTrace(ctx context.Context, trace *Trace) context.Context {
	return context.WithValue(ctx, traceKey{}, trace)
}

// TraceFrom returns the Trace stored in ctx, or nil.
func TraceFrom(ctx context.Context) *Trace {
	t, _ := ctx.Value(traceKey{}).(*Trace)
	return t
}

// Mark ends a stage; its duration is recorded as name_ms.
func (t *Trace) Mark(name string) {
	now := time.Now()
	t.stages = append(t.stages, name+"_ms", now.Sub(t.last).Milliseconds())
	t.last = now
}

// LogAttrs returns structured slog attributes summarizing the trace and result.
func (t *Trace) LogAttrs(p string, walked *WalkResult) []any {
	attrs := []any{"path", p, "total_ms", time.Since(t.Start).Milliseconds()}
	attrs = append(attrs, t.stages...)
	attrs = append(attrs,
		"entry_lookups", t.Entries.Load(),
		"blob_reads", t.Blobs.Load(),
		"move_candidates", t.Candidates.Load(),
		"index_steps", t.IndexSteps.Load(),
		"tree_steps", t.TreeSteps.Load(),
	)
	if walked != nil {
		attrs = append(attrs,
			"lines", len(walked.Owners),
			"walked_commits", walked.Walked,
			"steps", walked.Steps,
			"snapshot_hit", walked.SnapshotHit,
			"truncated", walked.Truncated,
		)
	}
	return attrs
}

// WalkResult holds computed per-line owners and walk statistics.
type WalkResult struct {
	Owners      []string
	Truncated   bool
	Walked      int
	Steps       int
	SnapshotHit bool
	// Guessed is true when the walk ran out of listed history before creation
	// or a snapshot (and without hitting MaxCommits), so no snapshot was stored.
	Guessed bool
	// Commits holds the commits the walk read, by id.
	Commits map[string]Commit
}

// WalkState holds mutable state across commit pages of a blame walk.
type WalkState struct {
	HeadCommitID string
	HeadPath     string
	HeadFile     FileVersion
	CanReadPath  func(string) bool
	PageSize     int

	result       WalkResult
	trackedPath  string
	trackedHash  string
	trackedLines []string
	loaded       bool
	steps        []Step
	base         *OwnersSnapshot
	created      bool
	redactedMove bool
	seen         int
	first        bool
	capped       bool

	// OnPageContexts is an optional test hook observing each page's read-ahead
	// contexts so tests can assert per-page cancellation on return.
	OnPageContexts func(blobsCtx, prefetchCtx context.Context)
}

// Walker executes high-throughput paged blame walks with optional history-index
// step planning, concurrent blob/version prefetching, move detection,
// batch snapshot caching, and caller-supplied path authorization filtering.
type Walker struct {
	History    PagedHistoryReader
	Snapshots  BatchSnapshotStore
	Objects    ObjectGetter
	MaxCommits int
	MaxBytes   int64
}

func (w *Walker) maxCommits() int {
	if w != nil && w.MaxCommits > 0 {
		return w.MaxCommits
	}
	return DefaultMaxCommits
}

func (w *Walker) maxBytes() int64 {
	if w != nil && w.MaxBytes > 0 {
		return w.MaxBytes
	}
	return DefaultMaxBytes
}

// Entry finds the file at p in commitID; found is false when there is none.
func (w *Walker) Entry(ctx context.Context, commitID, p string) (FileVersion, bool, error) {
	if t := TraceFrom(ctx); t != nil {
		t.Entries.Add(1)
	}
	entry, found, err := w.History.GetFile(ctx, commitID, p)
	if err != nil || !found {
		return FileVersion{}, false, err
	}
	if entry.Size > w.maxBytes() {
		return FileVersion{}, false, fmt.Errorf("%w: %s is larger than %d bytes, too large to blame", ErrTooLarge, p, w.maxBytes())
	}
	return entry, true, nil
}

// Lines reads a file version's lines, refusing binary or oversized files.
func (w *Walker) Lines(ctx context.Context, p, contentHash string, size int64) ([]string, error) {
	maxB := w.maxBytes()
	if size > maxB {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes, too large to blame", ErrTooLarge, p, maxB)
	}
	if t := TraceFrom(ctx); t != nil {
		t.Blobs.Add(1)
	}
	rc, err := w.Objects.Get(ctx, objectstore.BlobKey(contentHash), 0, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(rc); err != nil {
		return nil, err
	}
	data := buf.Bytes()
	if isBinarySample(data, 8000) {
		return nil, fmt.Errorf("%w: %s is a binary file", ErrBinary, p)
	}
	return SplitLines(data), nil
}

// LinesByHash reads a file version's lines by content hash alone, capping read
// size at MaxBytes.
func (w *Walker) LinesByHash(ctx context.Context, contentHash string) ([]string, error) {
	maxB := w.maxBytes()
	if t := TraceFrom(ctx); t != nil {
		t.Blobs.Add(1)
	}
	rc, err := w.Objects.Get(ctx, objectstore.BlobKey(contentHash), 0, 0)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(io.LimitReader(rc, maxB+1)); err != nil {
		return nil, err
	}
	data := buf.Bytes()
	if int64(len(data)) > maxB {
		return nil, fmt.Errorf("%w: a version of the file is larger than %d bytes, too large to blame", ErrTooLarge, maxB)
	}
	if isBinarySample(data, 8000) {
		return nil, fmt.Errorf("%w: a version of the file is binary", ErrBinary)
	}
	return SplitLines(data), nil
}

// VersionAt reads the file at p in commitID; found is false when absent.
func (w *Walker) VersionAt(ctx context.Context, commitID, p string) (Version, bool, error) {
	entry, found, err := w.Entry(ctx, commitID, p)
	if err != nil || !found {
		return Version{}, found, err
	}
	lines, err := w.Lines(ctx, p, entry.ContentHash, entry.Size)
	if err != nil {
		return Version{}, false, err
	}
	return Version{Hash: entry.ContentHash, Lines: lines}, true, nil
}

// MovedFrom finds where a file was before a commit that moved it: among the
// paths the commit changed, one that had a file in the parent and none after,
// choosing the one sharing the most lines with the file. At most
// MaxMoveCandidates paths are inspected per commit, prioritized by matching
// basename, parent directory, extension, exact content hash, and file size.
func (w *Walker) MovedFrom(ctx context.Context, commit Commit, movedTo string, moved Version, canReadPath func(string) bool) (string, bool, error) {
	if len(commit.ParentIDs) == 0 {
		return "", false, nil
	}
	var candidates []string
	seen := make(map[string]struct{}, min(len(commit.ChangedPaths), MaxMoveCandidates))
	redacted := false
	for _, changed := range commit.ChangedPaths {
		if candidate, err := paths.Canonical(changed); err == nil && candidate != movedTo {
			if _, dup := seen[candidate]; dup {
				continue
			}
			seen[candidate] = struct{}{}
			if canReadPath != nil && !canReadPath(candidate) {
				redacted = true
				continue
			}
			candidates = append(candidates, candidate)
		}
	}
	if len(candidates) > MaxMoveCandidates {
		PrioritizeMoveCandidates(movedTo, candidates)
		candidates = candidates[:MaxMoveCandidates]
	}
	if t := TraceFrom(ctx); t != nil {
		t.Candidates.Add(int64(len(candidates)))
	}
	if len(candidates) == 0 {
		return "", redacted, nil
	}

	type deletedCandidate struct {
		idx   int
		path  string
		entry FileVersion
	}
	foundEntries := make([]*FileVersion, len(candidates))
	var entryGroup errgroup.Group
	entryGroup.SetLimit(MoveConcurrency)
	for i, candidate := range candidates {
		i, candidate := i, candidate
		entryGroup.Go(func() error {
			parentEntry, found, err := w.Entry(ctx, commit.ParentIDs[0], candidate)
			if err != nil || !found {
				return nil
			}
			if _, stillThere, err := w.Entry(ctx, commit.ID, candidate); err != nil || stillThere {
				return nil
			}
			copied := parentEntry
			foundEntries[i] = &copied
			return nil
		})
	}
	_ = entryGroup.Wait()

	var deleted []deletedCandidate
	for i, entry := range foundEntries {
		if entry == nil {
			continue
		}
		if moved.Hash != "" && entry.ContentHash == moved.Hash {
			// Exact content-hash match shares 100% of lines without blob reads.
			return candidates[i], false, nil
		}
		deleted = append(deleted, deletedCandidate{idx: i, path: candidates[i], entry: *entry})
	}
	if len(deleted) == 0 {
		return "", redacted, nil
	}

	var movedBytes int64
	have := make(map[string]int, len(moved.Lines))
	for _, line := range moved.Lines {
		have[line]++
		movedBytes += int64(len(line))
	}

	sort.SliceStable(deleted, func(i, j int) bool {
		di := absInt64(deleted[i].entry.Size - movedBytes)
		dj := absInt64(deleted[j].entry.Size - movedBytes)
		if di != dj {
			return di < dj
		}
		return deleted[i].idx < deleted[j].idx
	})

	shared := make([]int, len(deleted))
	for i := range shared {
		shared[i] = -1
	}
	var blobGroup errgroup.Group
	blobGroup.SetLimit(MoveConcurrency)
	for i, cand := range deleted {
		i, cand := i, cand
		blobGroup.Go(func() error {
			lines, err := w.Lines(ctx, cand.path, cand.entry.ContentHash, cand.entry.Size)
			if err != nil {
				return nil
			}
			n, counts := 0, make(map[string]int, len(have))
			for _, line := range lines {
				if counts[line] < have[line] {
					counts[line]++
					n++
				}
			}
			shared[i] = n
			return nil
		})
	}
	_ = blobGroup.Wait()

	best, bestShared := "", -1
	for i, cand := range deleted {
		if shared[i] > bestShared {
			best, bestShared = cand.path, shared[i]
		}
	}
	return best, redacted && best == "", nil
}

// PrioritizeMoveCandidates sorts candidates in-place by likelihood of being the
// rename source for movedTo (matching basename, directory+extension, extension,
// and longest shared directory prefix).
func PrioritizeMoveCandidates(movedTo string, candidates []string) {
	targetBase := path.Base(movedTo)
	targetDir := path.Dir(movedTo)
	targetExt := strings.ToLower(path.Ext(targetBase))

	rankOf := func(p string) (tier int, commonPrefix int) {
		base := path.Base(p)
		dir := path.Dir(p)
		ext := strings.ToLower(path.Ext(base))
		switch {
		case base == targetBase:
			tier = 0
		case dir == targetDir && ext == targetExt:
			tier = 1
		case targetExt != "" && ext == targetExt:
			tier = 2
		default:
			tier = 3
		}
		return tier, commonDirPrefixLen(targetDir, dir)
	}

	type scored struct {
		path   string
		tier   int
		common int
	}
	items := make([]scored, len(candidates))
	for i, c := range candidates {
		tier, common := rankOf(c)
		items[i] = scored{path: c, tier: tier, common: common}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].tier != items[j].tier {
			return items[i].tier < items[j].tier
		}
		if items[i].common != items[j].common {
			return items[i].common > items[j].common
		}
		return items[i].path < items[j].path
	})
	for i, item := range items {
		candidates[i] = item.path
	}
}

func commonDirPrefixLen(a, b string) int {
	n := min(len(a), len(b))
	lastSlash := 0
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return lastSlash
		}
		if a[i] == '/' {
			lastSlash = i + 1
		}
	}
	if len(a) == len(b) {
		return len(a)
	}
	if len(a) > n && a[n] == '/' {
		return n + 1
	}
	if len(b) > n && b[n] == '/' {
		return n + 1
	}
	return lastSlash
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// SnapshotReadable reports whether every commit credited by snapshot touches
// at least one path readable to the caller.
func (w *Walker) SnapshotReadable(ctx context.Context, snapshot *OwnersSnapshot, known map[string]Commit, canReadPath func(string) bool) bool {
	if canReadPath == nil || snapshot == nil {
		return true
	}
	seen := map[string]bool{}
	var missing []string
	for _, owner := range snapshot.Owners {
		if seen[owner] {
			continue
		}
		seen[owner] = true
		if _, ok := known[owner]; !ok {
			missing = append(missing, owner)
		}
	}
	if len(missing) > 0 {
		read, err := w.History.GetCommits(ctx, missing)
		if err != nil {
			return false
		}
		for _, id := range missing {
			c, ok := read[id]
			if !ok {
				return false
			}
			known[id] = c
		}
	}
	for owner := range seen {
		commit, ok := known[owner]
		if !ok {
			return false
		}
		hasReadable := false
		for _, changed := range commit.ChangedPaths {
			if canReadPath(changed) {
				hasReadable = true
				break
			}
		}
		if !hasReadable {
			return false
		}
	}
	return true
}

// Walk computes per-line commit attribution for headPath at headCommitID.
func (w *Walker) Walk(ctx context.Context, headCommitID, p string, headFile FileVersion, canReadPath func(string) bool) (WalkResult, error) {
	return w.WalkWithState(ctx, &WalkState{
		HeadCommitID: headCommitID,
		HeadPath:     p,
		HeadFile:     headFile,
		CanReadPath:  canReadPath,
		PageSize:     DefaultPageSize,
	})
}

// WalkWithState runs a blame walk using caller-provided state (e.g. custom page
// size or test hooks).
func (w *Walker) WalkWithState(ctx context.Context, st *WalkState) (WalkResult, error) {
	if w == nil || w.History == nil || w.Objects == nil {
		return WalkResult{}, errors.New("blame walker requires history reader and object getter")
	}
	if st.PageSize <= 0 {
		st.PageSize = DefaultPageSize
	}
	if st.result.Commits == nil {
		st.result.Commits = map[string]Commit{}
	}
	if st.trackedPath == "" {
		st.trackedPath = st.HeadPath
	}
	if st.trackedHash == "" {
		st.trackedHash = st.HeadFile.ContentHash
	}
	st.first = true

	token := ""
	for {
		nextToken, done, err := w.walkPage(ctx, st, token)
		if err != nil {
			return st.result, err
		}
		if done {
			break
		}
		token = nextToken
	}

	st.result.Walked, st.result.Steps, st.result.SnapshotHit = st.seen, len(st.steps), st.base != nil

	var owners []string
	switch {
	case st.base != nil:
		owners = st.base.Owners
		st.result.Truncated = st.base.Truncated
	case st.created:
		// The oldest step created the file; it starts the carry below.
	case len(st.steps) > 0:
		oldest := st.steps[len(st.steps)-1]
		owners = make([]string, len(oldest.Parent.Lines))
		for i := range owners {
			owners[i] = oldest.Commit.ID
		}
		st.result.Truncated = true
	default:
		lines, err := w.Lines(ctx, st.HeadPath, st.HeadFile.ContentHash, st.HeadFile.Size)
		if err != nil {
			return st.result, err
		}
		owners = make([]string, len(lines))
		for i := range owners {
			owners[i] = st.HeadCommitID
		}
		st.result.Owners = owners
		return st.result, nil
	}
	for i := len(st.steps) - 1; i >= 0; i-- {
		owners = Carry(owners, st.steps[i])
	}
	st.result.Owners = owners

	guessed := st.base == nil && !st.created && !st.capped
	st.result.Guessed = guessed && len(st.steps) > 0
	if w.Snapshots != nil && len(st.steps) > 0 && !guessed && !st.redactedMove {
		newest := st.steps[0]
		if entry, found, err := w.Entry(ctx, newest.Commit.ID, newest.Path); err == nil && found && entry.ContentHash == newest.Version.Hash {
			if err := w.Snapshots.PutBlameSnapshot(ctx, OwnersSnapshot{
				CommitID:    newest.Commit.ID,
				Path:        newest.Path,
				ContentHash: newest.Version.Hash,
				Truncated:   st.result.Truncated,
				Owners:      owners,
			}); err != nil {
				slog.Warn("storing blame snapshot failed", "commit_id", newest.Commit.ID, "path", newest.Path, "error", err)
			}
		}
	}
	return st.result, nil
}

func (w *Walker) walkPage(ctx context.Context, st *WalkState, token string) (string, bool, error) {
	page, err := w.History.ListCommitPage(ctx, st.PageSize, token)
	if err != nil {
		return "", false, err
	}
	commits := page.Commits
	if st.first {
		st.first = false
		recent, err := w.unlistedCommits(ctx, st.HeadCommitID, st.HeadPath, st.HeadFile.ContentHash, commits)
		if err != nil {
			return "", false, err
		}
		commits = append(recent, commits...)
	}
	snapshots := map[string]map[string]*OwnersSnapshot{}
	pageChanges := changes{}
	if len(commits) > 0 {
		ids := make([]string, 0, len(commits))
		for _, commit := range commits {
			ids = append(ids, commit.ID)
		}
		var group errgroup.Group
		if w.Snapshots != nil {
			group.Go(func() error {
				found, err := w.Snapshots.BlameSnapshots(ctx, ids)
				if err != nil {
					slog.Warn("blame snapshots unavailable", "error", err)
					return nil
				}
				snapshots = found
				return nil
			})
		}
		group.Go(func() error {
			list, err := w.History.FileChanges(ctx, ids)
			if err != nil {
				slog.Warn("blame file changes unavailable", "error", err)
				return nil
			}
			pageChanges = newChanges(list)
			return nil
		})
		_ = group.Wait()
	}

	blobs := newBlobPrefetcher(ctx, w)
	defer blobs.stop()
	var plan []indexStep
	planFrom := -1
	prefetch := newVersionPrefetcher(ctx, w, commits, func(i int, p string) bool {
		return snapshots[commits[i].ID][p] != nil
	})
	defer prefetch.stop()
	if st.OnPageContexts != nil {
		st.OnPageContexts(blobs.ctx, prefetch.ctx)
	}

	maxC := w.maxCommits()
	for index, commit := range commits {
		st.result.Commits[commit.ID] = commit
		if snapshot := snapshots[commit.ID][st.trackedPath]; snapshot != nil && snapshot.ContentHash == st.trackedHash {
			if w.SnapshotReadable(ctx, snapshot, st.result.Commits, st.CanReadPath) {
				st.base = snapshot
				return "", true, nil
			}
		}
		if st.seen++; st.seen > maxC {
			st.result.Truncated = true
			st.capped = true
			return "", true, nil
		}
		if !st.loaded {
			if st.trackedLines, err = w.Lines(ctx, st.trackedPath, st.trackedHash, st.HeadFile.Size); err != nil {
				return "", false, err
			}
			st.loaded = true
		}
		step := Step{Commit: commit, Path: st.trackedPath, Version: Version{Hash: st.trackedHash, Lines: st.trackedLines}}
		parentPath := st.trackedPath

		var planned *indexStep
		if len(commit.ParentIDs) > 0 && len(pageChanges) > 0 && fromIndex.Load() {
			if planFrom < 0 || index < planFrom || index-planFrom >= len(plan) {
				plan = pageChanges.chain(commits, index, st.trackedPath, st.trackedHash, snapshots, blobReadAhead, st.CanReadPath)
				planFrom = index
				blobs.prefetch(plan, st.HeadFile.Size)
			}
			if index-planFrom < len(plan) {
				planned = &plan[index-planFrom]
			}
		}
		if planned != nil && planned.created {
			if planned.redacted {
				st.redactedMove = true
			}
			if t := TraceFrom(ctx); t != nil {
				t.IndexSteps.Add(1)
			}
		} else if planned != nil {
			if lines, err := blobs.lines(planned.parentHash); err == nil {
				step.Parent = &Version{Hash: planned.parentHash, Lines: lines}
				parentPath = planned.parentPath
				if t := TraceFrom(ctx); t != nil {
					t.IndexSteps.Add(1)
				}
			} else {
				planned = nil
			}
		}
		if len(commit.ParentIDs) > 0 && planned == nil {
			if t := TraceFrom(ctx); t != nil {
				t.TreeSteps.Add(1)
			}
			parent, found, err := prefetch.version(index, st.trackedPath)
			if err != nil {
				return "", false, err
			}
			if !found {
				var moveRedacted bool
				if parentPath, moveRedacted, err = w.MovedFrom(ctx, commit, st.trackedPath, step.Version, st.CanReadPath); err != nil {
					return "", false, err
				}
				if moveRedacted {
					st.redactedMove = true
				}
				if parentPath != "" {
					if parent, found, err = w.VersionAt(ctx, commit.ParentIDs[0], parentPath); err != nil {
						return "", false, err
					}
				}
			}
			if found {
				step.Parent = &parent
			}
		}
		st.steps = append(st.steps, step)
		if step.Parent == nil {
			st.created = true
			return "", true, nil
		}
		if parentPath != st.trackedPath && st.CanReadPath != nil && !st.CanReadPath(parentPath) {
			st.redactedMove = true
			st.steps[len(st.steps)-1].Parent = nil
			st.created = true
			return "", true, nil
		}
		st.trackedPath, st.trackedHash, st.trackedLines = parentPath, step.Parent.Hash, step.Parent.Lines
	}
	if page.NextPageToken == "" {
		return "", true, nil
	}
	return page.NextPageToken, false, nil
}

type versionPrefetcher struct {
	ctx     context.Context
	cancel  context.CancelFunc
	walker  *Walker
	commits []Commit
	reads   map[int]*versionRead
	mayStop func(i int, p string) bool
}

type versionRead struct {
	path    string
	done    chan struct{}
	version Version
	found   bool
	err     error
}

func newVersionPrefetcher(ctx context.Context, walker *Walker, commits []Commit, mayStop func(i int, p string) bool) *versionPrefetcher {
	ctx, cancel := context.WithCancel(ctx)
	return &versionPrefetcher{ctx: ctx, cancel: cancel, walker: walker, commits: commits, reads: map[int]*versionRead{}, mayStop: mayStop}
}

func (p *versionPrefetcher) version(index int, pathStr string) (Version, bool, error) {
	for i := index; i < min(index+prefetchWindow, len(p.commits)); i++ {
		if i > index && p.mayStop(i, pathStr) {
			break
		}
		if read := p.reads[i]; read == nil || read.path != pathStr {
			p.start(i, pathStr)
		}
	}
	read := p.reads[index]
	delete(p.reads, index)
	select {
	case <-read.done:
	case <-p.ctx.Done():
		return Version{}, false, p.ctx.Err()
	}
	return read.version, read.found, read.err
}

func (p *versionPrefetcher) start(i int, pathStr string) {
	read := &versionRead{path: pathStr, done: make(chan struct{})}
	p.reads[i] = read
	commit := p.commits[i]
	go func() {
		defer close(read.done)
		if len(commit.ParentIDs) == 0 {
			return
		}
		read.version, read.found, read.err = p.walker.VersionAt(p.ctx, commit.ParentIDs[0], pathStr)
	}()
}

func (p *versionPrefetcher) stop() { p.cancel() }

func (w *Walker) unlistedCommits(ctx context.Context, headCommitID, p, headHash string, listed []Commit) ([]Commit, error) {
	listedHash := ""
	if len(listed) > 0 {
		entry, found, err := w.Entry(ctx, listed[0].ID, p)
		if err != nil {
			return nil, err
		}
		if found {
			listedHash = entry.ContentHash
		}
		if listedHash == headHash {
			return nil, nil
		}
	}
	var recent []Commit
	commitID, hash := headCommitID, headHash
	for i := 0; i < unlistedMax; i++ {
		if len(listed) > 0 && commitID == listed[0].ID {
			break
		}
		commit, err := w.History.GetCommit(ctx, commitID)
		if err != nil {
			return nil, err
		}
		if len(commit.ParentIDs) == 0 {
			break
		}
		parentHash := ""
		entry, found, err := w.Entry(ctx, commit.ParentIDs[0], p)
		if err != nil {
			return nil, err
		}
		if found {
			parentHash = entry.ContentHash
		}
		if parentHash != hash {
			recent = append(recent, commit)
		}
		if parentHash == listedHash {
			break
		}
		commitID, hash = commit.ParentIDs[0], parentHash
	}
	return recent, nil
}

// Carry takes the blame of a step's parent version (owners, one per line) to
// the step's own version: matched lines keep their owner, the rest belong to
// the step's commit. A step that created the file owns every line.
func Carry(owners []string, step Step) []string {
	out := make([]string, len(step.Version.Lines))
	if step.Parent == nil {
		for i := range out {
			out[i] = step.Commit.ID
		}
		return out
	}
	if step.Parent.Hash == step.Version.Hash {
		copy(out, owners)
		return out
	}
	return CarryOwners(step.Parent.Lines, owners, step.Version.Lines, step.Commit.ID, 0)
}

func isBinarySample(data []byte, sampleLen int) bool {
	sample := data
	if len(sample) > sampleLen {
		sample = sample[:sampleLen]
	}
	return bytes.IndexByte(sample, 0) >= 0
}
