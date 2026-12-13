package projector

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/bgloop"
	"gitslice.io/gitslice/server/storage"
)

const (
	defaultBaseInterval = 5 * time.Second
	defaultMaxInterval  = 30 * time.Second
	defaultRefLeaseTTL  = 30 * time.Second
)

// RefLister is optionally implemented by RepositoryStore to enumerate active refs.
type RefLister interface {
	ListRefs(ctx context.Context) ([]*corev1.Ref, error)
}

// Config configures a commit-watermark FileProjector Runner.
type Config struct {
	Repo         storage.RepositoryStore
	Checkpoints  storage.ProjectorStore
	Coordinator  storage.LeaseCoordinator
	Owner        string
	Gate         *activity.Gate
	BaseInterval time.Duration
	MaxInterval  time.Duration
}

// RunStats summarizes one projection sweep or reconcile pass.
type RunStats struct {
	RefsScanned      int `json:"refs_scanned"`
	ProjectorsRun    int `json:"projectors_run"`
	FullReconciles   int `json:"full_reconciles"`
	IncrementalRuns  int `json:"incremental_runs"`
	CheckpointsMoved int `json:"checkpoints_moved"`
	UnchangedSkipped int `json:"unchanged_skipped"`
	Errors           int `json:"errors"`
}

// Runner drives registered FileProjector instances using durable per-(projector, ref)
// commit watermarks in projector_checkpoints.
type Runner struct {
	repo        storage.RepositoryStore
	checkpoints storage.ProjectorStore
	coordinator storage.LeaseCoordinator
	owner       string
	gatePtr     atomic.Pointer[activity.Gate]

	mu         sync.RWMutex
	projectors []FileProjector

	loop *bgloop.Runner
}

// NewRunner constructs a new FileProjector Runner.
func NewRunner(cfg Config) *Runner {
	base := cfg.BaseInterval
	if base <= 0 {
		base = defaultBaseInterval
	}
	maxInt := cfg.MaxInterval
	if maxInt <= 0 {
		maxInt = defaultMaxInterval
	}
	r := &Runner{
		repo:        cfg.Repo,
		checkpoints: cfg.Checkpoints,
		coordinator: cfg.Coordinator,
		owner:       strings.TrimSpace(cfg.Owner),
	}
	if cfg.Gate != nil {
		r.gatePtr.Store(cfg.Gate)
	}
	r.loop = bgloop.New(bgloop.Config{
		Name:               "projector",
		BaseInterval:       base,
		MaxInterval:        maxInt,
		ErrorRetryInterval: bgloop.DefaultErrorRetryInterval,
		Step:               r.step,
	})
	if cfg.Gate != nil {
		r.loop.SetGate(cfg.Gate)
	}
	return r
}

// SetGate overrides the activity gate used to pause background sweeps while idle.
func (r *Runner) SetGate(gate *activity.Gate) {
	if r == nil {
		return
	}
	r.gatePtr.Store(gate)
	if r.loop != nil {
		r.loop.SetGate(gate)
	}
}

// Register adds a FileProjector to the runner (ignoring nil or duplicate names).
func (r *Runner) Register(p FileProjector) {
	if r == nil || p == nil || strings.TrimSpace(p.Name()) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.projectors {
		if existing.Name() == p.Name() {
			return
		}
	}
	r.projectors = append(r.projectors, p)
}

// Projectors returns a snapshot of registered projectors in registration order.
func (r *Runner) Projectors() []FileProjector {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]FileProjector(nil), r.projectors...)
}

// Nudge wakes the background projector loop immediately after a commit lands.
func (r *Runner) Nudge() {
	if r == nil || r.loop == nil {
		return
	}
	r.loop.Nudge()
}

// Run executes the background projection loop until ctx is canceled.
func (r *Runner) Run(ctx context.Context) {
	if r == nil || r.loop == nil {
		return
	}
	r.loop.Run(ctx)
}

func (r *Runner) step(ctx context.Context) (int, error) {
	stats, err := r.RunOnce(ctx)
	return stats.CheckpointsMoved, err
}

// RunOnce projects all registered projectors across all active refs.
func (r *Runner) RunOnce(ctx context.Context) (RunStats, error) {
	var total RunStats
	if r == nil || r.repo == nil || r.checkpoints == nil {
		return total, nil
	}
	projectors := r.Projectors()
	if len(projectors) == 0 {
		return total, nil
	}
	refs, err := r.listActiveRefs(ctx)
	if err != nil {
		return total, err
	}
	var firstErr error
	for _, ref := range refs {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		stats, rerr := r.runRefWithLease(ctx, ref, projectors, false)
		total.add(stats)
		if rerr != nil && firstErr == nil {
			firstErr = rerr
		}
	}
	return total, firstErr
}

// RunRef projects all registered projectors for one ref immediately (used for
// low-latency post-land projection and tests).
func (r *Runner) RunRef(ctx context.Context, ref string) (RunStats, error) {
	if r == nil || r.repo == nil || r.checkpoints == nil {
		return RunStats{}, nil
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = storage.DefaultTargetRef
	}
	if !isProjectableRef(ref) {
		return RunStats{}, nil
	}
	projectors := r.Projectors()
	if len(projectors) == 0 {
		return RunStats{}, nil
	}
	return r.runRefWithLease(ctx, ref, projectors, false)
}

// Reconcile forces a full head-tree reconciliation for projectorName (or all
// registered projectors when empty) across targetRef (or all active refs when
// empty).
func (r *Runner) Reconcile(ctx context.Context, projectorName, targetRef string) (RunStats, error) {
	var total RunStats
	if r == nil || r.repo == nil || r.checkpoints == nil {
		return total, nil
	}
	projectorName = strings.TrimSpace(projectorName)
	all := r.Projectors()
	var selected []FileProjector
	for _, p := range all {
		if projectorName == "" || p.Name() == projectorName {
			selected = append(selected, p)
		}
	}
	if len(selected) == 0 {
		if projectorName != "" {
			return total, fmt.Errorf("unknown projector %q", projectorName)
		}
		return total, nil
	}
	var refs []string
	if strings.TrimSpace(targetRef) != "" {
		refs = []string{strings.TrimSpace(targetRef)}
	} else {
		var err error
		refs, err = r.listActiveRefs(ctx)
		if err != nil {
			return total, err
		}
	}
	var firstErr error
	for _, ref := range refs {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		stats, err := r.runRefWithLease(ctx, ref, selected, true)
		total.add(stats)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return total, firstErr
}

func (r *Runner) listActiveRefs(ctx context.Context) ([]string, error) {
	seen := map[string]bool{}
	var refs []string
	if lister, ok := r.repo.(RefLister); ok {
		listed, err := lister.ListRefs(ctx)
		if err != nil {
			return nil, err
		}
		for _, ref := range listed {
			name := strings.TrimSpace(ref.GetName())
			if !isProjectableRef(name) || seen[name] {
				continue
			}
			seen[name] = true
			refs = append(refs, name)
		}
	}
	if !seen[storage.DefaultTargetRef] {
		if _, err := r.repo.GetRef(ctx, storage.DefaultTargetRef); err == nil {
			refs = append(refs, storage.DefaultTargetRef)
		} else if !errors.Is(err, storage.ErrNotFound) {
			return nil, err
		}
	}
	sort.Strings(refs)
	return refs, nil
}

func (r *Runner) runRefWithLease(ctx context.Context, ref string, projectors []FileProjector, forceFull bool) (RunStats, error) {
	if r.coordinator == nil || r.owner == "" {
		return r.runRefUnlocked(ctx, ref, projectors, forceFull)
	}
	var (
		stats  RunStats
		runErr error
	)
	leaseName := "projector:" + ref
	acquired := storage.WithLease(ctx, r.coordinator, leaseName, r.owner, defaultRefLeaseTTL, func(leaseCtx context.Context) {
		stats, runErr = r.runRefUnlocked(leaseCtx, ref, projectors, forceFull)
	})
	if !acquired {
		return RunStats{}, nil
	}
	return stats, runErr
}

func (r *Runner) runRefUnlocked(ctx context.Context, ref string, projectors []FileProjector, forceFull bool) (RunStats, error) {
	stats := RunStats{RefsScanned: 1}
	headRef, err := r.repo.GetRef(ctx, ref)
	if errors.Is(err, storage.ErrNotFound) {
		return stats, nil
	}
	if err != nil {
		stats.Errors++
		return stats, fmt.Errorf("get ref %s: %w", ref, err)
	}
	headCommitID := strings.TrimSpace(headRef.GetCommitId())
	if headCommitID == "" {
		return stats, nil
	}
	headTreeID, err := r.repo.RootTreeForCommit(ctx, headCommitID)
	if errors.Is(err, storage.ErrNotFound) {
		return stats, nil
	}
	if err != nil {
		stats.Errors++
		return stats, fmt.Errorf("root tree for %s (%s): %w", ref, headCommitID, err)
	}
	actor := "system"
	if commit, cerr := r.repo.GetCommit(ctx, headCommitID); cerr == nil && commit != nil {
		if a := strings.TrimSpace(commit.GetAuthor()); a != "" {
			actor = a
		}
	}
	account := AccountFromRef(ref)

	var firstErr error
	for _, p := range projectors {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		pStats, perr := r.runOneProjector(ctx, p, ref, account, headCommitID, headTreeID, actor, forceFull)
		stats.addProjector(pStats)
		if perr != nil {
			slog.WarnContext(ctx, "file projector failed",
				"projector", p.Name(),
				"ref", ref,
				"commit", headCommitID,
				"error", perr,
			)
			if firstErr == nil {
				firstErr = perr
			}
		}
	}
	return stats, firstErr
}

func (r *Runner) runOneProjector(
	ctx context.Context,
	p FileProjector,
	ref, account, headCommitID, headTreeID, actor string,
	forceFull bool,
) (RunStats, error) {
	var stats RunStats
	cp, err := r.checkpoints.GetProjectorCheckpoint(ctx, p.Name(), ref)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		stats.Errors++
		return stats, err
	}
	if !forceFull && cp != nil && cp.SchemaVersion == p.Version() && cp.LastCommitID == headCommitID && cp.LastError == "" {
		stats.UnchangedSkipped++
		return stats, nil
	}

	full := forceFull || cp == nil || cp.SchemaVersion != p.Version() || strings.TrimSpace(cp.LastCommitID) == ""
	var (
		changedPaths []string
		removedPaths []string
	)
	if !full {
		oldTreeID, treeErr := r.repo.RootTreeForCommit(ctx, cp.LastCommitID)
		if errors.Is(treeErr, storage.ErrNotFound) || strings.TrimSpace(oldTreeID) == "" {
			full = true
		} else if treeErr != nil {
			stats.Errors++
			return stats, treeErr
		} else {
			var derr error
			changedPaths, removedPaths, derr = r.incrementalPaths(ctx, p, oldTreeID, headTreeID)
			if derr != nil {
				stats.Errors++
				return stats, derr
			}
		}
	}
	if full {
		var werr error
		changedPaths, werr = r.walkMatchingPaths(ctx, p, headTreeID, "/")
		if werr != nil {
			stats.Errors++
			return stats, werr
		}
	}

	needProject := full || len(changedPaths) > 0 || len(removedPaths) > 0
	if needProject {
		stats.ProjectorsRun++
		if full {
			stats.FullReconciles++
		} else {
			stats.IncrementalRuns++
		}
		req := ProjectRequest{
			Ref:          ref,
			Account:      account,
			CommitID:     headCommitID,
			RootTreeID:   headTreeID,
			Actor:        actor,
			Full:         full,
			ChangedPaths: changedPaths,
			RemovedPaths: removedPaths,
		}
		if err := p.Project(ctx, req); err != nil {
			stats.Errors++
			// Record LastError without advancing LastCommitID so the next sweep retries.
			failedCP := storage.ProjectorCheckpoint{
				ProjectorName: p.Name(),
				Ref:           ref,
				SchemaVersion: 0,
				LastCommitID:  "",
				LastError:     err.Error(),
				UpdatedAt:     time.Now().UTC(),
			}
			if cp != nil {
				failedCP.SchemaVersion = cp.SchemaVersion
				failedCP.LastCommitID = cp.LastCommitID
			}
			_ = r.checkpoints.UpsertProjectorCheckpoint(ctx, failedCP)
			return stats, err
		}
	}

	if err := r.checkpoints.UpsertProjectorCheckpoint(ctx, storage.ProjectorCheckpoint{
		ProjectorName: p.Name(),
		Ref:           ref,
		SchemaVersion: p.Version(),
		LastCommitID:  headCommitID,
		LastError:     "",
		UpdatedAt:     time.Now().UTC(),
	}); err != nil {
		stats.Errors++
		return stats, err
	}
	stats.CheckpointsMoved++
	return stats, nil
}

func (r *Runner) incrementalPaths(ctx context.Context, p FileProjector, oldTreeID, newTreeID string) (changedPaths, removedPaths []string, err error) {
	changedEntries, removedRaw, err := r.repo.DiffTreeAtTree(ctx, oldTreeID, newTreeID, "/")
	if err != nil {
		return nil, nil, err
	}
	changedSet := map[string]struct{}{}
	for _, entry := range changedEntries {
		if entry.Kind == "directory" {
			continue
		}
		if p.MatchPath(entry.Path) {
			changedSet[entry.Path] = struct{}{}
		}
	}
	removedSet := map[string]struct{}{}
	for _, rem := range removedRaw {
		if p.MatchPath(rem) {
			removedSet[rem] = struct{}{}
			continue
		}
		// DiffTreeAtTree collapses a deleted directory to its topmost path.
		// Walk that removed subtree in oldTreeID to catch any deleted matching files inside it.
		subMatched, werr := r.walkMatchingPaths(ctx, p, oldTreeID, rem)
		if werr != nil && !errors.Is(werr, storage.ErrNotFound) {
			return nil, nil, werr
		}
		for _, m := range subMatched {
			if _, stillPresent := changedSet[m]; !stillPresent {
				removedSet[m] = struct{}{}
			}
		}
	}
	return sortedSetKeys(changedSet), sortedSetKeys(removedSet), nil
}

func (r *Runner) walkMatchingPaths(ctx context.Context, p FileProjector, rootTreeID, prefix string) ([]string, error) {
	if strings.TrimSpace(prefix) == "" {
		prefix = "/"
	}
	matched := map[string]struct{}{}
	err := r.repo.WalkTreeAtTree(ctx, rootTreeID, prefix, "", func(entry storage.TreeEntry) (bool, error) {
		if entry.Kind != "directory" && p.MatchPath(entry.Path) {
			matched[entry.Path] = struct{}{}
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return sortedSetKeys(matched), nil
}

func sortedSetKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *RunStats) add(other RunStats) {
	s.RefsScanned += other.RefsScanned
	s.addProjector(other)
}

func (s *RunStats) addProjector(other RunStats) {
	s.ProjectorsRun += other.ProjectorsRun
	s.FullReconciles += other.FullReconciles
	s.IncrementalRuns += other.IncrementalRuns
	s.CheckpointsMoved += other.CheckpointsMoved
	s.UnchangedSkipped += other.UnchangedSkipped
	s.Errors += other.Errors
}
