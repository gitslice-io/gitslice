package commitgraph

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/storage"
)

const (
	hydrateAncestryChunk = 4096
	hydrateBatchSize     = 1000
	hydratorStepTimeout  = 30 * time.Second

	// DefaultMaxHydratedCommits caps the number of commits Hydrator loads into
	// the in-memory IdDag so RAM remains bounded on multi-tenant deployments.
	// Queries on commits beyond the cap fall back transparently to storage.
	DefaultMaxHydratedCommits = 2_000_000
)

// CommitParentReader is an optional lightweight interface that storage backends
// may implement to serve commit parent lists without loading messages or
// changed_paths payloads during commit-graph hydration.
type CommitParentReader interface {
	GetCommitParents(ctx context.Context, commitIDs []string) (map[string][]string, error)
}

type gitImportByGitIDsStore interface {
	ListGitImportCommitsByGitIDs(ctx context.Context, importID string, gitCommitIDs []string) ([]storage.GitImportedCommitRecord, error)
}

// HydrateFromBackend hydrates g from backend.Repository() for refName
// (defaulting to storage.DefaultTargetRef). It is safe to call repeatedly:
// commits already present in g are not re-walked.
func HydrateFromBackend(ctx context.Context, g *IdDag, backend storage.Backend, refName string) (int, error) {
	if backend == nil {
		return 0, nil
	}
	return Hydrate(ctx, g, backend.Repository(), refName)
}

// Hydrate incrementally loads all commits reachable from refName that are not
// yet present in g, inserting them in master-first topological order in
// bounded bulk batches. Returns the number of newly added commits.
func Hydrate(ctx context.Context, g *IdDag, repo storage.RepositoryStore, refName string) (int, error) {
	return hydrateWithLimit(ctx, g, repo, refName, 0)
}

func hydrateWithLimit(ctx context.Context, g *IdDag, repo storage.RepositoryStore, refName string, maxCommits int) (int, error) {
	if g == nil || repo == nil {
		return 0, nil
	}
	if maxCommits > 0 && g.Len() >= maxCommits {
		return 0, nil
	}
	refName = strings.TrimSpace(refName)
	if refName == "" {
		refName = storage.DefaultTargetRef
	}
	ref, err := repo.GetRef(ctx, refName)
	if errors.Is(err, storage.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if ref == nil || strings.TrimSpace(ref.CommitId) == "" {
		return 0, nil
	}
	return syncCommitWithLimit(ctx, g, repo, ref.CommitId, maxCommits)
}

// SyncCommit ensures headCommitID and any of its ancestors missing from g are
// loaded from repo and inserted into g in oldest-first chunks.
//
// For linear histories, SyncCommit discovers the first-parent spine in bulk via
// CommitAncestry and fetches parents in batches of up to 1,000 IDs (using
// CommitParentReader when available to avoid loading commit messages or
// changed_paths). Progress is committed per chunk so partial hydration survives
// context cancellation. Any commit with a missing/unreadable parent (and its
// descendants) is withheld rather than inserted with a truncated parent list.
func SyncCommit(ctx context.Context, g *IdDag, repo storage.RepositoryStore, headCommitID string) (int, error) {
	return syncCommitWithLimit(ctx, g, repo, headCommitID, 0)
}

func syncCommitWithLimit(ctx context.Context, g *IdDag, repo storage.RepositoryStore, headCommitID string, maxCommits int) (int, error) {
	if g == nil || repo == nil {
		return 0, nil
	}
	if maxCommits > 0 && g.Len() >= maxCommits {
		return 0, nil
	}
	headCommitID = strings.TrimSpace(headCommitID)
	if headCommitID == "" || g.HasCommit(headCommitID) {
		return 0, nil
	}

	// Step 1: Discover the unknown first-parent spine from headCommitID back to
	// either an already-hydrated commit or the root, using bulk CommitAncestry.
	spine, err := discoverUnknownFirstParentSpine(ctx, g, repo, headCommitID)
	if err != nil {
		return 0, err
	}
	if len(spine) == 0 {
		return 0, nil
	}
	// Process oldest-first so each chunk builds directly on commits already in g.
	slices.Reverse(spine)

	totalAdded := 0
	for start := 0; start < len(spine); start += hydrateBatchSize {
		if err := ctx.Err(); err != nil {
			return totalAdded, err
		}
		end := start + hydrateBatchSize
		if end > len(spine) {
			end = len(spine)
		}
		if maxCommits > 0 {
			remaining := maxCommits - g.Len()
			if remaining <= 0 {
				return totalAdded, nil
			}
			if end-start > remaining {
				end = start + remaining
			}
		}
		chunkIDs := spine[start:end]

		parentsByID, err := fetchParentsBulk(ctx, repo, chunkIDs)
		if err != nil {
			return totalAdded, err
		}

		// Collect any side-branch parents referenced by merge commits in this chunk.
		sideTips := make([]string, 0)
		inChunk := make(map[string]struct{}, len(chunkIDs))
		for _, id := range chunkIDs {
			inChunk[id] = struct{}{}
		}
		for _, id := range chunkIDs {
			ps, ok := parentsByID[id]
			if !ok {
				continue
			}
			for _, p := range ps {
				if g.HasCommit(p) {
					continue
				}
				if _, ok := inChunk[p]; ok {
					continue
				}
				sideTips = append(sideTips, p)
			}
		}

		// Resolve any side branches first (recursively via iterative stack) so
		// all parents exist in g or in this chunk before inserting.
		extraNodes := make(map[string][]string)
		if len(sideTips) > 0 {
			if err := resolveSideBranches(ctx, g, repo, sideTips, inChunk, extraNodes); err != nil {
				return totalAdded, err
			}
		}

		// Merge chunk nodes and side-branch nodes, then filter out any commit
		// with a missing/dangling parent (and its transitive children) so the
		// graph never records corrupted parent edges.
		combined := make(map[string][]string, len(chunkIDs)+len(extraNodes))
		for id, ps := range extraNodes {
			combined[id] = ps
		}
		for _, id := range chunkIDs {
			if ps, ok := parentsByID[id]; ok {
				combined[id] = ps
			}
		}

		validNodes := filterCompleteSubgraph(g, combined)
		if len(validNodes) == 0 {
			// Cannot advance past a dangling commit in this chunk; stop cleanly
			// so already-committed earlier chunks remain hydrated and queries on
			// later commits fall back to storage.
			return totalAdded, nil
		}
		if maxCommits > 0 && g.Len()+len(validNodes) > maxCommits {
			// Adding side branches in this chunk would exceed the configured
			// safety cap; stop cleanly so IdDag RAM remains bounded.
			return totalAdded, nil
		}

		before := g.Len()
		if err := g.AddBatch(validNodes); err != nil {
			return totalAdded, err
		}
		totalAdded += g.Len() - before

		if maxCommits > 0 && g.Len() >= maxCommits {
			return totalAdded, nil
		}

		// If the tip of this chunk was withheld due to a missing parent, stop
		// rather than attempting later chunks that depend on it.
		if !g.HasCommit(chunkIDs[len(chunkIDs)-1]) {
			return totalAdded, nil
		}
	}
	return totalAdded, nil
}

// discoverUnknownFirstParentSpine walks CommitAncestry in bounded chunks from
// headCommitID until hitting a commit already present in g or the chain root.
func discoverUnknownFirstParentSpine(ctx context.Context, g *IdDag, repo storage.RepositoryStore, headCommitID string) ([]string, error) {
	var spine []string
	seen := make(map[string]struct{})
	cursor := headCommitID

	for cursor != "" && !g.HasCommit(cursor) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunk, err := repo.CommitAncestry(ctx, cursor, hydrateAncestryChunk)
		if errors.Is(err, storage.ErrNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(chunk) == 0 {
			break
		}

		hitKnown := false
		progressed := false
		for _, rawID := range chunk {
			id := strings.TrimSpace(rawID)
			if id == "" {
				continue
			}
			if g.HasCommit(id) {
				hitKnown = true
				break
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			spine = append(spine, id)
			progressed = true
		}
		if hitKnown || !progressed || len(chunk) < hydrateAncestryChunk {
			break
		}

		// Advance past the last commit in this chunk by looking up its first parent.
		tail := strings.TrimSpace(chunk[len(chunk)-1])
		parentsByID, err := fetchParentsBulk(ctx, repo, []string{tail})
		if err != nil {
			return nil, err
		}
		ps := parentsByID[tail]
		if len(ps) == 0 {
			break
		}
		cursor = ps[0]
	}
	return spine, nil
}

func resolveSideBranches(
	ctx context.Context,
	g *IdDag,
	repo storage.RepositoryStore,
	initialTips []string,
	alreadyInChunk map[string]struct{},
	out map[string][]string,
) error {
	pending := make([]string, 0, len(initialTips))
	queued := make(map[string]struct{}, len(initialTips))
	enqueue := func(id string) {
		if id == "" || g.HasCommit(id) {
			return
		}
		if _, ok := alreadyInChunk[id]; ok {
			return
		}
		if _, ok := out[id]; ok {
			return
		}
		if _, ok := queued[id]; ok {
			return
		}
		queued[id] = struct{}{}
		pending = append(pending, id)
	}
	for _, tip := range initialTips {
		enqueue(tip)
	}

	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Expand first tip's first-parent spine in bulk to avoid 1-per-commit RPCs on long branches.
		tip := pending[0]
		pending = pending[1:]
		if _, ok := out[tip]; ok {
			continue
		}
		branchSpine, err := discoverUnknownFirstParentSpine(ctx, g, repo, tip)
		if err != nil {
			return err
		}
		toFetch := make([]string, 0, len(branchSpine)+1)
		if len(branchSpine) == 0 {
			toFetch = append(toFetch, tip)
		} else {
			for _, id := range branchSpine {
				if _, ok := alreadyInChunk[id]; ok {
					continue
				}
				if _, ok := out[id]; ok {
					continue
				}
				toFetch = append(toFetch, id)
			}
		}
		for s := 0; s < len(toFetch); s += hydrateBatchSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			e := s + hydrateBatchSize
			if e > len(toFetch) {
				e = len(toFetch)
			}
			batchParents, err := fetchParentsBulk(ctx, repo, toFetch[s:e])
			if err != nil {
				return err
			}
			for id, ps := range batchParents {
				out[id] = ps
				for _, p := range ps {
					enqueue(p)
				}
			}
		}
	}
	return nil
}

func fetchParentsBulk(ctx context.Context, repo storage.RepositoryStore, commitIDs []string) (map[string][]string, error) {
	if len(commitIDs) == 0 {
		return nil, nil
	}
	if lean, ok := repo.(CommitParentReader); ok {
		raw, err := lean.GetCommitParents(ctx, commitIDs)
		if err != nil {
			return nil, err
		}
		out := make(map[string][]string, len(raw))
		for id, ps := range raw {
			out[id] = cleanParentIDs(ps)
		}
		return out, nil
	}
	commits, err := repo.GetCommits(ctx, commitIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(commits))
	for id, c := range commits {
		if c == nil {
			continue
		}
		out[id] = cleanParentIDs(c.ParentIds)
	}
	return out, nil
}

func cleanParentIDs(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// filterCompleteSubgraph returns only those commits in combined whose entire
// ancestor chain is satisfied by g and combined (zero dangling parents).
func filterCompleteSubgraph(g *IdDag, combined map[string][]string) []CommitNode {
	// Iteratively prune any node referencing a parent absent from both g and combined.
	valid := make(map[string][]string, len(combined))
	for id, ps := range combined {
		valid[id] = ps
	}
	for {
		removed := false
		for id, ps := range valid {
			for _, p := range ps {
				if g.HasCommit(p) {
					continue
				}
				if _, ok := valid[p]; ok {
					continue
				}
				delete(valid, id)
				removed = true
				break
			}
		}
		if !removed {
			break
		}
	}
	nodes := make([]CommitNode, 0, len(valid))
	for id, ps := range valid {
		nodes = append(nodes, CommitNode{Hash: id, Parents: ps})
	}
	return nodes
}

// Hydrator runs asynchronous, event-driven commit-graph synchronization off
// the startup and publisher hot paths. It triggers once on Run(ctx) and again
// whenever Nudge() is called, without polling while idle.
type Hydrator struct {
	repo           *Repository
	refName        string
	gate           *activity.Gate
	nudgeCh        chan struct{}
	hydrateAllRefs atomic.Bool

	// MaxHydratedCommits bounds the total commits Hydrator loads into IdDag
	// (default DefaultMaxHydratedCommits = 2,000,000). Commits beyond the cap
	// fall back transparently to storage.
	MaxHydratedCommits int
}

// NewHydrator constructs an asynchronous Hydrator for repo and refName.
// When gate is non-nil, hydration waits for the activity gate before querying
// storage so scale-to-zero databases stay idle when unused.
func NewHydrator(repo *Repository, refName string, gate *activity.Gate) *Hydrator {
	refName = strings.TrimSpace(refName)
	if refName == "" {
		refName = storage.DefaultTargetRef
	}
	return &Hydrator{
		repo:               repo,
		refName:            refName,
		gate:               gate,
		nudgeCh:            make(chan struct{}, 1),
		MaxHydratedCommits: DefaultMaxHydratedCommits,
	}
}

// SetHydrateAllRefs configures whether the Hydrator enumerates and syncs
// refs/global/main and all per-account refs/accounts/*/main refs when the
// backing RepositoryStore implements storage.RefLister.
func (h *Hydrator) SetHydrateAllRefs(enabled bool) {
	if h == nil {
		return
	}
	h.hydrateAllRefs.Store(enabled)
}

func (h *Hydrator) maxCommits() int {
	if h == nil || h.MaxHydratedCommits <= 0 {
		return DefaultMaxHydratedCommits
	}
	return h.MaxHydratedCommits
}

// Nudge schedules an asynchronous incremental sync without blocking the caller.
func (h *Hydrator) Nudge() {
	if h == nil {
		return
	}
	select {
	case h.nudgeCh <- struct{}{}:
	default:
	}
}

// Run performs an initial non-blocking hydration pass (gated by activity.Gate
// when configured) and then waits for Nudge() signals until ctx is canceled.
// It never polls on a timer while idle.
func (h *Hydrator) Run(ctx context.Context) {
	if h == nil || h.repo == nil {
		return
	}
	if h.gate != nil && h.gate.Wait(ctx) != nil {
		return
	}
	h.syncOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.nudgeCh:
			if h.gate != nil && h.gate.Wait(ctx) != nil {
				return
			}
			h.syncOnce(ctx)
		}
	}
}

func (h *Hydrator) syncOnce(ctx context.Context) {
	if h == nil || h.repo == nil {
		return
	}
	maxCommits := h.maxCommits()
	if h.repo.dag != nil && maxCommits > 0 && h.repo.dag.Len() >= maxCommits {
		return
	}
	stepCtx, cancel := context.WithTimeout(ctx, hydratorStepTimeout)
	defer cancel()
	if h.hydrateAllRefs.Load() {
		if lister, ok := h.repo.RepositoryStore.(storage.RefLister); ok {
			refs, err := lister.ListRefs(stepCtx)
			if err == nil {
				sawConfigured := false
				for _, ref := range refs {
					if ref == nil {
						continue
					}
					if h.repo.dag != nil && maxCommits > 0 && h.repo.dag.Len() >= maxCommits {
						slog.Warn("commit graph hydration reached safety cap; remaining commits will fall back to storage",
							"max_commits", maxCommits, "commits", h.repo.dag.Len())
						return
					}
					refName := strings.TrimSpace(ref.GetName())
					commitID := strings.TrimSpace(ref.GetCommitId())
					if refName == "" || (!storage.IsValidTargetRef(refName) && refName != h.refName) {
						continue
					}
					if refName == h.refName {
						sawConfigured = true
					}
					if commitID == "" || (h.repo.dag != nil && h.repo.dag.HasCommit(commitID)) {
						continue
					}
					added, err := h.repo.hydrateCommitWithLimit(stepCtx, commitID, maxCommits)
					if err != nil {
						if ctx.Err() == nil {
							slog.Warn("commit graph async sync failed; queries will fall back to storage", "ref", refName, "error", err)
						}
						continue
					}
					if added > 0 {
						slog.Info("commit graph synced", "ref", refName, "added", added, "commits", h.repo.dag.Len(), "segments", h.repo.dag.SegmentCount())
					}
				}
				if sawConfigured || (h.repo.dag != nil && maxCommits > 0 && h.repo.dag.Len() >= maxCommits) {
					return
				}
			} else if ctx.Err() == nil {
				slog.Warn("commit graph ref listing failed; falling back to primary ref", "ref", h.refName, "error", err)
			}
		}
	}
	added, err := h.repo.hydrateRefWithLimit(stepCtx, h.refName, maxCommits)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("commit graph async sync failed; queries will fall back to storage", "ref", h.refName, "error", err)
		}
		return
	}
	if added > 0 {
		slog.Info("commit graph synced", "ref", h.refName, "added", added, "commits", h.repo.dag.Len(), "segments", h.repo.dag.SegmentCount())
	}
}

// Repository wraps a storage.RepositoryStore with an in-memory IdDag to
// accelerate ancestry, commit-log pagination, merge-base, and range queries,
// transparently falling back to the underlying store whenever a commit is not
// yet present in the graph.
type Repository struct {
	storage.RepositoryStore
	dag *IdDag

	syncMu sync.Mutex
}

var (
	_ storage.RepositoryStore        = (*Repository)(nil)
	_ storage.RefLister              = (*Repository)(nil)
	_ storage.RefDirectoryEnsurer    = (*Repository)(nil)
	_ storage.RefEditCommitter       = (*Repository)(nil)
	_ storage.EntityFileChangeReader = (*Repository)(nil)
)

// WrapRepository returns a RepositoryStore backed by repo and accelerated by dag.
// If dag is nil, a fresh empty IdDag is created.
func WrapRepository(repo storage.RepositoryStore, dag *IdDag) *Repository {
	if dag == nil {
		dag = New()
	}
	return &Repository{
		RepositoryStore: repo,
		dag:             dag,
	}
}

// CommitGraph exposes the underlying IdDag so service-layer callers can inspect
// or query it directly.
func (r *Repository) CommitGraph() *IdDag {
	if r == nil {
		return nil
	}
	return r.dag
}

// ListRefs forwards storage.RefLister so background workers holding a
// commitgraph-wrapped repository (projector.Runner, blame.Warmer) discover all
// per-account refs instead of falling back to refs/global/main alone.
func (r *Repository) ListRefs(ctx context.Context) ([]*corev1.Ref, error) {
	if r == nil || r.RepositoryStore == nil {
		return nil, nil
	}
	if lister, ok := r.RepositoryStore.(storage.RefLister); ok {
		return lister.ListRefs(ctx)
	}
	ref, err := r.RepositoryStore.GetRef(ctx, storage.DefaultTargetRef)
	if errors.Is(err, storage.ErrNotFound) || ref == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []*corev1.Ref{ref}, nil
}

// EnsureDirectoriesOnRef forwards storage.RefDirectoryEnsurer so slice creation
// and manifest projection holding a commitgraph-wrapped repository materialize
// directories on the account's authoritative target ref.
func (r *Repository) EnsureDirectoriesOnRef(ctx context.Context, targetRef, subjectID string, dirPaths []string, message string) ([]string, error) {
	if r == nil || r.RepositoryStore == nil {
		return nil, storage.ErrNotFound
	}
	if ensurer, ok := r.RepositoryStore.(storage.RefDirectoryEnsurer); ok {
		return ensurer.EnsureDirectoriesOnRef(ctx, targetRef, subjectID, dirPaths, message)
	}
	return r.RepositoryStore.EnsureDirectories(ctx, subjectID, dirPaths, message)
}

// FileChangesForEntities forwards storage.EntityFileChangeReader so blame walks
// holding a commitgraph-wrapped repository use entity-scoped history queries.
func (r *Repository) FileChangesForEntities(ctx context.Context, refName string, commitIDs []string, entities []storage.HistoryEntityRef) ([]storage.FileChange, error) {
	if r == nil || r.RepositoryStore == nil {
		return nil, storage.ErrNotFound
	}
	if reader, ok := r.RepositoryStore.(storage.EntityFileChangeReader); ok {
		return reader.FileChangesForEntities(ctx, refName, commitIDs, entities)
	}
	return r.RepositoryStore.FileChanges(ctx, refName, commitIDs)
}

// EntityPathsForEntities forwards storage.EntityFileChangeReader for rename-aware
// blame snapshot lookups.
func (r *Repository) EntityPathsForEntities(ctx context.Context, refName string, entities []storage.HistoryEntityRef) ([]string, error) {
	if r == nil || r.RepositoryStore == nil {
		return nil, nil
	}
	if reader, ok := r.RepositoryStore.(storage.EntityFileChangeReader); ok {
		return reader.EntityPathsForEntities(ctx, refName, entities)
	}
	return nil, nil
}

// CommitEditsOnRef forwards the optional direct-commit interface implemented
// by backing RepositoryStores so callers holding a commitgraph-wrapped
// repository can materialize direct edits (such as slice manifests) and keep
// the in-memory commit graph up to date.
func (r *Repository) CommitEditsOnRef(ctx context.Context, targetRef, subjectID string, edits []storage.DirectFileEdit, message string) (string, error) {
	if r == nil || r.RepositoryStore == nil {
		return "", storage.ErrNotFound
	}
	committer, ok := r.RepositoryStore.(storage.RefEditCommitter)
	if !ok {
		return "", fmt.Errorf("backing repository store does not implement RefEditCommitter")
	}
	commitID, err := committer.CommitEditsOnRef(ctx, targetRef, subjectID, edits, message)
	if err != nil {
		return "", err
	}
	if r.dag != nil && commitID != "" {
		_, _ = r.HydrateCommit(ctx, commitID)
	}
	return commitID, nil
}

// ListGitImportCommitsByGitIDs forwards the optional targeted lookup interface
// implemented by PostgreSQL's RepositoryStore so git import batches avoid
// falling back to an O(N^2) full ListGitImportCommits scan.
func (r *Repository) ListGitImportCommitsByGitIDs(ctx context.Context, importID string, gitCommitIDs []string) ([]storage.GitImportedCommitRecord, error) {
	if r == nil || r.RepositoryStore == nil {
		return nil, storage.ErrNotFound
	}
	if targeted, ok := r.RepositoryStore.(gitImportByGitIDsStore); ok {
		return targeted.ListGitImportCommitsByGitIDs(ctx, importID, gitCommitIDs)
	}
	rows, err := r.RepositoryStore.ListGitImportCommits(ctx, importID)
	if err != nil {
		return nil, err
	}
	if len(gitCommitIDs) == 0 {
		return nil, nil
	}
	want := make(map[string]struct{}, len(gitCommitIDs))
	for _, id := range gitCommitIDs {
		want[id] = struct{}{}
	}
	out := make([]storage.GitImportedCommitRecord, 0, len(gitCommitIDs))
	for _, row := range rows {
		if _, ok := want[row.GitCommitID]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

// HydrateRef incrementally synchronizes refName from the underlying store into
// the in-memory IdDag.
func (r *Repository) HydrateRef(ctx context.Context, refName string) (int, error) {
	return r.hydrateRefWithLimit(ctx, refName, 0)
}

func (r *Repository) hydrateRefWithLimit(ctx context.Context, refName string, maxCommits int) (int, error) {
	if r == nil || r.dag == nil || r.RepositoryStore == nil {
		return 0, nil
	}
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	return hydrateWithLimit(ctx, r.dag, r.RepositoryStore, refName, maxCommits)
}

// HydrateCommit incrementally synchronizes commitID and its unknown ancestors
// into the in-memory IdDag without an extra GetRef lookup.
func (r *Repository) HydrateCommit(ctx context.Context, commitID string) (int, error) {
	return r.hydrateCommitWithLimit(ctx, commitID, 0)
}

func (r *Repository) hydrateCommitWithLimit(ctx context.Context, commitID string, maxCommits int) (int, error) {
	if r == nil || r.dag == nil || r.RepositoryStore == nil {
		return 0, nil
	}
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	return syncCommitWithLimit(ctx, r.dag, r.RepositoryStore, commitID, maxCommits)
}

// CommitAncestry serves first-parent ancestry directly from RAM when
// startCommitID is present in the IdDag, transparently falling back to the
// underlying RepositoryStore otherwise.
func (r *Repository) CommitAncestry(ctx context.Context, startCommitID string, limit int) ([]string, error) {
	if r != nil && r.dag != nil && startCommitID != "" {
		if ids, ok := r.dag.FirstParentAncestors(startCommitID, limit); ok && len(ids) > 0 {
			return ids, nil
		}
	}
	return r.RepositoryStore.CommitAncestry(ctx, startCommitID, limit)
}

// ListCommitPage accelerates unfiltered ref history pagination using the
// in-memory IdDag: cursor validation and page-window selection happen in RAM
// in O(segments + limit), followed by a single batched GetCommits DB lookup.
// Falls back transparently to the underlying store whenever any commit is
// unknown or a synthetic root (such as "mem_root") is encountered.
func (r *Repository) ListCommitPage(ctx context.Context, refName string, limit int, pageToken string) (*storage.CommitListPage, error) {
	if r == nil || r.dag == nil {
		return r.RepositoryStore.ListCommitPage(ctx, refName, limit, pageToken)
	}
	effectiveRef := strings.TrimSpace(refName)
	if effectiveRef == "" {
		effectiveRef = storage.DefaultTargetRef
	}
	normLimit := storage.NormalizeCommitListLimit(limit)
	cursor, err := storage.DecodeCommitPageToken(pageToken)
	if err != nil {
		return nil, err
	}
	ref, err := r.RepositoryStore.GetRef(ctx, effectiveRef)
	if err != nil {
		return nil, err
	}
	if ref == nil || ref.CommitId == "" || !r.dag.HasCommit(ref.CommitId) {
		return r.RepositoryStore.ListCommitPage(ctx, refName, limit, pageToken)
	}

	var startID string
	if cursor != nil {
		nextID, inChain, known := r.dag.FirstParentAfter(ref.CommitId, cursor.CommitID)
		if !known {
			return r.RepositoryStore.ListCommitPage(ctx, refName, limit, pageToken)
		}
		if !inChain {
			return nil, fmt.Errorf("%w: page token is not in ref history", storage.ErrInvalid)
		}
		if nextID == "" {
			return &storage.CommitListPage{Commits: []*corev1.Commit{}}, nil
		}
		startID = nextID
	} else {
		startID = ref.CommitId
	}

	pageIDs, ok := r.dag.FirstParentAncestors(startID, normLimit+1)
	if !ok || len(pageIDs) == 0 {
		return r.RepositoryStore.ListCommitPage(ctx, refName, limit, pageToken)
	}
	for _, id := range pageIDs {
		if id == "mem_root" {
			return r.RepositoryStore.ListCommitPage(ctx, refName, limit, pageToken)
		}
	}

	commitsByID, err := r.RepositoryStore.GetCommits(ctx, pageIDs)
	if err != nil {
		return nil, err
	}
	commits := make([]*corev1.Commit, 0, len(pageIDs))
	for _, id := range pageIDs {
		c, ok := commitsByID[id]
		if !ok || c == nil {
			return r.RepositoryStore.ListCommitPage(ctx, refName, limit, pageToken)
		}
		commits = append(commits, c)
	}

	nextToken := ""
	if len(commits) > normLimit {
		nextToken, err = storage.CommitPageTokenForCommit(commits[normLimit-1])
		if err != nil {
			return nil, err
		}
		commits = commits[:normLimit]
	}
	return &storage.CommitListPage{
		Commits:       commits,
		NextPageToken: nextToken,
	}, nil
}

// IsAncestor checks whether ancestor is an ancestor of descendant using the
// in-memory IdDag, falling back to storage traversal when either commit is not
// yet present in the graph.
func (r *Repository) IsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	ancestor = strings.TrimSpace(ancestor)
	descendant = strings.TrimSpace(descendant)
	if ancestor == "" || descendant == "" {
		return false, fmt.Errorf("%w: commit id is required", storage.ErrInvalid)
	}
	if r != nil && r.dag != nil {
		if isAnc, known := r.dag.IsAncestor(ancestor, descendant); known {
			return isAnc, nil
		}
	}
	return isAncestorFromStore(ctx, r.RepositoryStore, ancestor, descendant)
}

// MergeBase finds a lowest common ancestor of commits a and b using the
// in-memory IdDag, falling back to storage traversal when either commit is not
// yet present in the graph. Returns ("", nil) when commits share no common ancestor.
func (r *Repository) MergeBase(ctx context.Context, a, b string) (string, error) {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return "", fmt.Errorf("%w: commit id is required", storage.ErrInvalid)
	}
	if a == b {
		return a, nil
	}
	if r != nil && r.dag != nil {
		if bases, known := r.dag.MergeBases(a, b); known {
			if len(bases) == 0 {
				return "", nil
			}
			return bases[0], nil
		}
	}
	return mergeBaseFromStore(ctx, r.RepositoryStore, a, b)
}

// Range returns commits reachable from to excluding from using the in-memory
// IdDag, falling back to storage traversal when either commit is not yet present.
func (r *Repository) Range(ctx context.Context, from, to string) ([]string, error) {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if to == "" {
		return nil, fmt.Errorf("%w: target commit id is required", storage.ErrInvalid)
	}
	if r != nil && r.dag != nil {
		if commits, known := r.dag.Range(from, to); known {
			return commits, nil
		}
	}
	return rangeFromStore(ctx, r.RepositoryStore, from, to)
}

func isAncestorFromStore(ctx context.Context, repo storage.RepositoryStore, ancestor, descendant string) (bool, error) {
	if repo == nil {
		return false, storage.ErrNotFound
	}
	visited := map[string]struct{}{descendant: {}}
	frontier := []string{descendant}
	for len(frontier) > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n := len(frontier)
		if n > hydrateBatchSize {
			n = hydrateBatchSize
		}
		batch := frontier[:n]
		frontier = frontier[n:]
		parentsByID, err := fetchParentsBulk(ctx, repo, batch)
		if err != nil {
			return false, err
		}
		for _, id := range batch {
			ps, ok := parentsByID[id]
			if !ok {
				continue
			}
			if id == ancestor {
				return true, nil
			}
			for _, p := range ps {
				if p == ancestor {
					return true, nil
				}
				if _, seen := visited[p]; !seen {
					visited[p] = struct{}{}
					frontier = append(frontier, p)
				}
			}
		}
	}
	return false, nil
}

func mergeBaseFromStore(ctx context.Context, repo storage.RepositoryStore, a, b string) (string, error) {
	if repo == nil {
		return "", storage.ErrNotFound
	}
	tmp := New()
	if _, err := SyncCommit(ctx, tmp, repo, a); err != nil {
		return "", err
	}
	if _, err := SyncCommit(ctx, tmp, repo, b); err != nil {
		return "", err
	}
	base, ok := tmp.MergeBase(a, b)
	if !ok {
		return "", nil
	}
	return base, nil
}

func rangeFromStore(ctx context.Context, repo storage.RepositoryStore, from, to string) ([]string, error) {
	if repo == nil {
		return nil, storage.ErrNotFound
	}
	tmp := New()
	if _, err := SyncCommit(ctx, tmp, repo, to); err != nil {
		return nil, err
	}
	if from != "" {
		if _, err := SyncCommit(ctx, tmp, repo, from); err != nil {
			return nil, err
		}
	}
	out, ok := tmp.Range(from, to)
	if !ok {
		return []string{}, nil
	}
	return out, nil
}
