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

	"golang.org/x/sync/errgroup"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/bgloop"
	"gitslice.io/gitslice/server/storage"
)

const (
	defaultBaseInterval = 5 * time.Second
	defaultMaxInterval  = 30 * time.Second
	defaultRefLeaseTTL  = 30 * time.Second
	fullWalkConcurrency = 16
	leaseReleaseTimeout = 3 * time.Second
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
	FullDeferred     int `json:"full_deferred"`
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

	refLocksMu sync.Mutex
	refLocks   map[string]*sync.Mutex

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
		refLocks:    map[string]*sync.Mutex{},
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

func (r *Runner) refLock(ref string) *sync.Mutex {
	r.refLocksMu.Lock()
	defer r.refLocksMu.Unlock()
	if r.refLocks == nil {
		r.refLocks = map[string]*sync.Mutex{}
	}
	mu, ok := r.refLocks[ref]
	if !ok {
		mu = &sync.Mutex{}
		r.refLocks[ref] = mu
	}
	return mu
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
		stats, rerr := r.runRefWithLease(ctx, ref, projectors, false, false)
		total.add(stats)
		if rerr != nil && firstErr == nil {
			firstErr = rerr
		}
	}
	return total, firstErr
}

// RunRef projects all registered projectors for one ref immediately (used for
// explicit syncs and tests).
func (r *Runner) RunRef(ctx context.Context, ref string) (RunStats, error) {
	return r.runRef(ctx, ref, false)
}

// RunRefIncremental projects only projectors that already have a valid
// checkpoint at their current SchemaVersion (fast O(changed paths) diff).
// Any projector requiring a full tree reconciliation (cold backfill or schema
// version bump) is deferred to the background Runner via Nudge so inline
// event fan-out never blocks on a full repository scan.
func (r *Runner) RunRefIncremental(ctx context.Context, ref string) (RunStats, error) {
	return r.runRef(ctx, ref, true)
}

func (r *Runner) runRef(ctx context.Context, ref string, skipFull bool) (RunStats, error) {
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
	return r.runRefWithLease(ctx, ref, projectors, false, skipFull)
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
		stats, err := r.runRefWithLease(ctx, ref, selected, true, false)
		total.add(stats)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return total, firstErr
}

// ReconcileAccount reconciles all registered projectors for a single account on
// targetRef. When targetRef is that account's own per-account ref, it delegates
// to Reconcile. When targetRef is refs/global/main (e.g., after rolling back a
// single account), it scans only /<accountSlug> under the distributed ref lease
// without walking unrelated accounts or mutating the global ref checkpoint.
func (r *Runner) ReconcileAccount(ctx context.Context, targetRef, accountSlug string) (RunStats, error) {
	targetRef = strings.TrimSpace(targetRef)
	accountSlug = strings.Trim(strings.TrimSpace(accountSlug), "/")
	if accountSlug == "" || targetRef == storage.AccountMainRef(accountSlug) {
		return r.Reconcile(ctx, "", targetRef)
	}
	if r == nil || r.repo == nil || r.checkpoints == nil {
		return RunStats{}, nil
	}
	projectors := r.Projectors()
	if len(projectors) == 0 {
		return RunStats{}, nil
	}
	mu := r.refLock(targetRef)
	mu.Lock()
	defer mu.Unlock()

	if r.coordinator != nil && r.owner != "" {
		leaseName := storage.FormatLeaseName("projector", targetRef)
		acquired, err := r.coordinator.TryAcquireLease(ctx, leaseName, r.owner, defaultRefLeaseTTL)
		if err != nil {
			return RunStats{}, fmt.Errorf("acquire projector lease %s: %w", leaseName, err)
		}
		if !acquired {
			return RunStats{}, nil
		}
		stopRenew := storage.KeepLeaseAlive(ctx, r.coordinator, leaseName, r.owner, defaultRefLeaseTTL)
		defer func() {
			stopRenew()
			relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseReleaseTimeout)
			defer cancel()
			if relErr := r.coordinator.ReleaseLease(relCtx, leaseName, r.owner); relErr != nil {
				slog.Warn("projector lease release failed", "lease", leaseName, "owner", r.owner, "error", relErr)
			}
		}()
	}

	stats := RunStats{RefsScanned: 1}
	headRef, err := r.repo.GetRef(ctx, targetRef)
	if errors.Is(err, storage.ErrNotFound) {
		return stats, nil
	}
	if err != nil {
		stats.Errors++
		return stats, fmt.Errorf("get ref %s: %w", targetRef, err)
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
		return stats, fmt.Errorf("root tree for %s (%s): %w", targetRef, headCommitID, err)
	}

	type scopedItem struct {
		projector    FileProjector
		changedPaths []string
	}
	var (
		ready          []*scopedItem
		needSharedWalk []*scopedItem
		firstErr       error
	)
	for _, p := range projectors {
		item := &scopedItem{projector: p}
		if scanner, ok := p.(FullScanProjector); ok {
			scanned, serr := scanner.ScanTree(ctx, r.repo, headTreeID, accountSlug)
			if serr != nil {
				stats.Errors++
				if firstErr == nil {
					firstErr = serr
				}
				continue
			}
			item.changedPaths = scanned
		} else {
			needSharedWalk = append(needSharedWalk, item)
		}
		ready = append(ready, item)
	}
	if len(needSharedWalk) > 0 {
		walkProjs := make([]FileProjector, len(needSharedWalk))
		for i, item := range needSharedWalk {
			walkProjs[i] = item.projector
		}
		matchedByIdx, werr := r.walkMatchingPathsMulti(ctx, walkProjs, headTreeID, "/"+accountSlug)
		if werr != nil && !errors.Is(werr, storage.ErrNotFound) {
			stats.Errors += len(needSharedWalk)
			if firstErr == nil {
				firstErr = werr
			}
			return stats, firstErr
		}
		if werr == nil {
			for i, item := range needSharedWalk {
				item.changedPaths = matchedByIdx[i]
			}
		}
	}
	for _, item := range ready {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		stats.ProjectorsRun++
		stats.FullReconciles++
		req := ProjectRequest{
			Ref:          targetRef,
			Account:      accountSlug,
			CommitID:     headCommitID,
			RootTreeID:   headTreeID,
			Actor:        "system",
			Full:         true,
			ChangedPaths: item.changedPaths,
		}
		if err := item.projector.Project(ctx, req); err != nil {
			stats.Errors++
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return stats, firstErr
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

func (r *Runner) runRefWithLease(ctx context.Context, ref string, projectors []FileProjector, forceFull, skipFull bool) (RunStats, error) {
	// Serialize per-ref projection within this replica first. Distributed leases
	// are re-entrant for the same owner (nodeID), so without an in-process guard
	// concurrent background sweeps and inline RunRef calls would overlap and
	// release the lease out from under each other.
	mu := r.refLock(ref)
	if forceFull {
		mu.Lock()
	} else if !mu.TryLock() {
		return RunStats{}, nil
	}
	defer mu.Unlock()

	if r.coordinator == nil || r.owner == "" {
		return r.runRefUnlocked(ctx, ref, projectors, forceFull, skipFull)
	}

	leaseName := storage.FormatLeaseName("projector", ref)
	acquired, err := r.coordinator.TryAcquireLease(ctx, leaseName, r.owner, defaultRefLeaseTTL)
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "projector lease acquire failed", "lease", leaseName, "owner", r.owner, "error", err)
		}
		return RunStats{}, nil
	}
	if !acquired {
		return RunStats{}, nil
	}

	// Keep the distributed lease alive for long full reconciliations, stopping
	// renewal before releasing so a late renewal never re-acquires after release.
	stopRenew := storage.KeepLeaseAlive(ctx, r.coordinator, leaseName, r.owner, defaultRefLeaseTTL)
	defer func() {
		stopRenew()
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseReleaseTimeout)
		defer cancel()
		if relErr := r.coordinator.ReleaseLease(relCtx, leaseName, r.owner); relErr != nil {
			slog.Warn("projector lease release failed", "lease", leaseName, "owner", r.owner, "error", relErr)
		}
	}()

	return r.runRefUnlocked(ctx, ref, projectors, forceFull, skipFull)
}

type preparedProjector struct {
	projector    FileProjector
	checkpoint   *storage.ProjectorCheckpoint
	full         bool
	changedPaths []string
	removedPaths []string
}

func (r *Runner) runRefUnlocked(ctx context.Context, ref string, projectors []FileProjector, forceFull, skipFull bool) (RunStats, error) {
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

	var (
		firstErr       error
		ready          []*preparedProjector
		needSharedWalk []*preparedProjector
		needNudge      bool
	)

	for _, p := range projectors {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		cp, cpErr := r.checkpoints.GetProjectorCheckpoint(ctx, p.Name(), ref)
		if cpErr != nil && !errors.Is(cpErr, storage.ErrNotFound) {
			stats.Errors++
			if firstErr == nil {
				firstErr = cpErr
			}
			continue
		}
		if !forceFull && cp != nil && cp.SchemaVersion == p.Version() && cp.LastCommitID == headCommitID && cp.LastError == "" {
			stats.UnchangedSkipped++
			continue
		}

		full := forceFull || cp == nil || cp.SchemaVersion != p.Version() || strings.TrimSpace(cp.LastCommitID) == ""
		item := &preparedProjector{
			projector:  p,
			checkpoint: cp,
			full:       full,
		}
		if !full {
			oldTreeID, treeErr := r.repo.RootTreeForCommit(ctx, cp.LastCommitID)
			if errors.Is(treeErr, storage.ErrNotFound) || strings.TrimSpace(oldTreeID) == "" {
				item.full = true
			} else if treeErr != nil {
				stats.Errors++
				if firstErr == nil {
					firstErr = treeErr
				}
				continue
			} else {
				changedPaths, removedPaths, derr := r.incrementalPaths(ctx, p, oldTreeID, headTreeID)
				if derr != nil {
					stats.Errors++
					if firstErr == nil {
						firstErr = derr
					}
					continue
				}
				item.changedPaths = changedPaths
				item.removedPaths = removedPaths
			}
		}

		if item.full {
			if skipFull {
				stats.FullDeferred++
				needNudge = true
				continue
			}
			if scanner, ok := p.(FullScanProjector); ok {
				scanned, serr := scanner.ScanTree(ctx, r.repo, headTreeID, account)
				if serr != nil {
					stats.Errors++
					slog.WarnContext(ctx, "file projector fast full scan failed",
						"projector", p.Name(),
						"ref", ref,
						"commit", headCommitID,
						"error", serr,
					)
					if firstErr == nil {
						firstErr = serr
					}
					continue
				}
				item.changedPaths = scanned
			} else {
				needSharedWalk = append(needSharedWalk, item)
			}
		}
		ready = append(ready, item)
	}

	if needNudge {
		r.Nudge()
	}

	if len(needSharedWalk) > 0 {
		startPrefix := "/"
		if account != "" {
			startPrefix = "/" + strings.Trim(account, "/")
		}
		walkProjs := make([]FileProjector, len(needSharedWalk))
		for i, item := range needSharedWalk {
			walkProjs[i] = item.projector
		}
		matchedByIdx, werr := r.walkMatchingPathsMulti(ctx, walkProjs, headTreeID, startPrefix)
		if werr != nil {
			stats.Errors += len(needSharedWalk)
			if firstErr == nil {
				firstErr = werr
			}
			// Drop items whose full scan failed so we do not advance their checkpoints.
			failed := make(map[*preparedProjector]struct{}, len(needSharedWalk))
			for _, item := range needSharedWalk {
				failed[item] = struct{}{}
			}
			filtered := ready[:0]
			for _, item := range ready {
				if _, drop := failed[item]; !drop {
					filtered = append(filtered, item)
				}
			}
			ready = filtered
		} else {
			for i, item := range needSharedWalk {
				item.changedPaths = matchedByIdx[i]
			}
		}
	}

	for _, item := range ready {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		pStats, perr := r.executePreparedProjector(ctx, item, ref, account, headCommitID, headTreeID, actor)
		stats.addProjector(pStats)
		if perr != nil {
			slog.WarnContext(ctx, "file projector failed",
				"projector", item.projector.Name(),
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

func (r *Runner) executePreparedProjector(
	ctx context.Context,
	item *preparedProjector,
	ref, account, headCommitID, headTreeID, actor string,
) (RunStats, error) {
	var stats RunStats
	p := item.projector
	cp := item.checkpoint

	needProject := item.full || len(item.changedPaths) > 0 || len(item.removedPaths) > 0
	if needProject {
		stats.ProjectorsRun++
		if item.full {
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
			Full:         item.full,
			ChangedPaths: item.changedPaths,
			RemovedPaths: item.removedPaths,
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

// walkMatchingPathsMulti performs one shared, bounded-concurrency scan under
// prefix for all projectors in projs. Expanding the top two directory levels
// partitions large monorepo trees across parallel WalkTreeAtTree workers while
// visiting every file at most once.
func (r *Runner) walkMatchingPathsMulti(ctx context.Context, projs []FileProjector, rootTreeID, prefix string) ([][]string, error) {
	out := make([][]string, len(projs))
	if len(projs) == 0 {
		return out, nil
	}
	if strings.TrimSpace(prefix) == "" {
		prefix = "/"
	}

	sets := make([]map[string]struct{}, len(projs))
	for i := range sets {
		sets[i] = map[string]struct{}{}
	}
	recordEntry := func(entry storage.TreeEntry) {
		if entry.Kind == "directory" {
			return
		}
		for i, p := range projs {
			if p.MatchPath(entry.Path) {
				sets[i][entry.Path] = struct{}{}
			}
		}
	}

	level1, err := r.repo.ListDirectoryAtTree(ctx, rootTreeID, prefix)
	if errors.Is(err, storage.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		// Fall back to a single-stream walk if prefix isn't a directory.
		err = r.repo.WalkTreeAtTree(ctx, rootTreeID, prefix, "", func(entry storage.TreeEntry) (bool, error) {
			recordEntry(entry)
			return true, nil
		})
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return nil, err
		}
		for i := range projs {
			out[i] = sortedSetKeys(sets[i])
		}
		return out, nil
	}

	var level1Dirs []string
	for _, e := range level1 {
		if e.Kind == "directory" {
			level1Dirs = append(level1Dirs, e.Path)
		} else {
			recordEntry(e)
		}
	}

	var subtrees []string
	for _, dir := range level1Dirs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		children, cerr := r.repo.ListDirectoryAtTree(ctx, rootTreeID, dir)
		if errors.Is(cerr, storage.ErrNotFound) {
			continue
		}
		if cerr != nil {
			return nil, cerr
		}
		for _, c := range children {
			if c.Kind == "directory" {
				subtrees = append(subtrees, c.Path)
			} else {
				recordEntry(c)
			}
		}
	}

	if len(subtrees) > 0 {
		var mu sync.Mutex
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(fullWalkConcurrency)
		for _, st := range subtrees {
			subtreePath := st
			g.Go(func() error {
				local := make([][]string, len(projs))
				werr := r.repo.WalkTreeAtTree(gctx, rootTreeID, subtreePath, "", func(entry storage.TreeEntry) (bool, error) {
					if entry.Kind == "directory" {
						return true, nil
					}
					for i, p := range projs {
						if p.MatchPath(entry.Path) {
							local[i] = append(local[i], entry.Path)
						}
					}
					return true, nil
				})
				if errors.Is(werr, storage.ErrNotFound) {
					return nil
				}
				if werr != nil {
					return werr
				}
				hasAny := false
				for _, list := range local {
					if len(list) > 0 {
						hasAny = true
						break
					}
				}
				if hasAny {
					mu.Lock()
					for i, list := range local {
						for _, p := range list {
							sets[i][p] = struct{}{}
						}
					}
					mu.Unlock()
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
	}

	for i := range projs {
		out[i] = sortedSetKeys(sets[i])
	}
	return out, nil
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
	s.FullDeferred += other.FullDeferred
	s.IncrementalRuns += other.IncrementalRuns
	s.CheckpointsMoved += other.CheckpointsMoved
	s.UnchangedSkipped += other.UnchangedSkipped
	s.Errors += other.Errors
}
