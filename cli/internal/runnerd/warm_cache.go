package runnerd

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/warmcache"
	"gitslice.io/gitslice/contracts/cachecfg"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
)

const (
	defaultWarmCacheHydrateTimeout   = 2 * time.Minute
	defaultWarmCacheWritebackTimeout = 2 * time.Minute
	defaultWarmCacheWritebackWorkers = 4
)

type hydratedRunnerMount struct {
	selection      warmcache.MountSelection
	baseRootTreeID string
}

type runnerWarmCacheState struct {
	sliceRef      *corev1.SliceRef
	scope         string
	changesetID   string
	workspaceRoot string
	clients       warmcache.Clients
	mounts        []hydratedRunnerMount
	relMountPaths []string
}

// runnerWarmCacheScope computes the isolation scope for a runner check job.
// Draft changesets are strictly isolated to "draft:<changeset-id>" (reading own
// draft + main fallback, writing only to own draft) while landed/main runs use
// "main" (never reading or writing draft namespaces).
func runnerWarmCacheScope(changesetID string) (scope string, cleanChangesetID string) {
	csID := strings.TrimSpace(changesetID)
	if csID != "" {
		return warmcache.ScopeDraftPrefix + csID, csID
	}
	return warmcache.ScopeMain, ""
}

func (d *Daemon) prepareRunnerWarmCaches(
	ctx context.Context,
	conn *grpc.ClientConn,
	serverAddr string,
	run *corev1.WorkflowRunAssignment,
	tempDir string,
	emitLog func(string),
) *runnerWarmCacheState {
	if conn == nil || run == nil {
		return nil
	}
	sliceRef := run.GetSlice()
	if sliceRef == nil || strings.TrimSpace(sliceRef.GetAccount()) == "" || strings.TrimSpace(sliceRef.GetSlice()) == "" {
		return nil
	}

	searchRoots := make([]string, 0, len(run.GetMaterializePaths())+1)
	if wd := strings.TrimSpace(run.GetWorkingDir()); wd != "" {
		searchRoots = append(searchRoots, wd)
	}
	for _, p := range run.GetMaterializePaths() {
		rel := strings.TrimPrefix(strings.TrimSpace(p), "/")
		if rel != "" {
			searchRoots = append(searchRoots, rel)
		}
	}

	locs, err := warmcache.DiscoverConfigs(tempDir, searchRoots)
	if err != nil {
		if emitLog != nil {
			emitLog(fmt.Sprintf("[gitslice] warm cache config ignored: %v\n", err))
		}
		return nil
	}
	if len(locs) == 0 {
		return nil
	}
	selected, err := warmcache.SelectMounts(locs, "")
	if err != nil || len(selected) == 0 {
		return nil
	}

	scope, changesetID := runnerWarmCacheScope(run.GetChangesetId())
	if run.GetConfidentialCache() && !run.GetAllowUntrustedCacheRead() {
		scope += ":confidential"
	}
	objCache, _ := d.Host.objectCache()
	if strings.TrimSpace(serverAddr) == "" {
		serverAddr = d.Host.ServerAddr
	}
	clients := warmcache.Clients{
		Cache:       corev1.NewCacheServiceClient(conn),
		Blob:        corev1.NewBlobServiceClient(conn),
		ObjectCache: objCache,
		Edge:        d.newEdgeClient(ctx, serverAddr, sliceRef, ""),
	}

	hydrateCtx, cancel := context.WithTimeout(d.Host.authContext(ctx), defaultWarmCacheHydrateTimeout)
	defer cancel()

	state := &runnerWarmCacheState{
		sliceRef:      sliceRef,
		scope:         scope,
		changesetID:   changesetID,
		workspaceRoot: tempDir,
		clients:       clients,
		mounts:        make([]hydratedRunnerMount, 0, len(selected)),
		relMountPaths: make([]string, 0, len(selected)),
	}

	for _, item := range selected {
		relMountPath := warmcache.RelMountPath(item.Location, item.Mount)
		state.relMountPaths = append(state.relMountPaths, relMountPath)

		res, herr := warmcache.HydrateMount(hydrateCtx, clients, tempDir, item.Location, item.Mount, sliceRef, scope, warmcache.MountOptions{})
		if herr != nil {
			if emitLog != nil {
				emitLog(fmt.Sprintf("[gitslice] warm cache %s (%s): hydration skipped: %v\n", item.Mount.Name, relMountPath, herr))
			}
			state.mounts = append(state.mounts, hydratedRunnerMount{selection: item})
			continue
		}
		state.mounts = append(state.mounts, hydratedRunnerMount{
			selection:      item,
			baseRootTreeID: res.RootTreeID,
		})
		if emitLog != nil {
			if res.Hit {
				matchKind := "exact"
				if !res.ExactMatch {
					matchKind = fmt.Sprintf("fallback %q", res.MatchedFallbackPrefix)
				}
				emitLog(fmt.Sprintf("[gitslice] warm cache %s (%s): hit (%s, scope=%s) — hydrated %d file(s)\n",
					res.MountName, relMountPath, matchKind, scope, res.FilesHydrated))
			} else {
				emitLog(fmt.Sprintf("[gitslice] warm cache %s (%s): miss (scope=%s, cold build)\n",
					res.MountName, relMountPath, scope))
			}
		}
	}
	return state
}

func (s *runnerWarmCacheState) hasEligibleWriteback() bool {
	if s == nil {
		return false
	}
	for _, m := range s.mounts {
		if m.selection.Mount.AllowsWriteOn(cachecfg.WriteOnPass) {
			return true
		}
	}
	return false
}

func warmWritebackKey(sliceRef *corev1.SliceRef, mountName, scope string) string {
	return fmt.Sprintf("%s/%s\x00%s\x00%s",
		strings.TrimSpace(sliceRef.GetAccount()),
		strings.TrimSpace(sliceRef.GetSlice()),
		strings.TrimSpace(mountName),
		strings.TrimSpace(scope),
	)
}

func (d *Daemon) tryClaimWarmWriteback(key string) (func(), bool) {
	d.warmWritebackMu.Lock()
	defer d.warmWritebackMu.Unlock()
	if d.warmWritebackInFlight == nil {
		d.warmWritebackInFlight = map[string]struct{}{}
	}
	if _, exists := d.warmWritebackInFlight[key]; exists {
		return nil, false
	}
	d.warmWritebackInFlight[key] = struct{}{}
	return func() {
		d.warmWritebackMu.Lock()
		delete(d.warmWritebackInFlight, key)
		d.warmWritebackMu.Unlock()
	}, true
}

func (d *Daemon) warmWritebackSemaphore() chan struct{} {
	d.warmWritebackMu.Lock()
	defer d.warmWritebackMu.Unlock()
	if d.warmWritebackSlots == nil {
		d.warmWritebackSlots = make(chan struct{}, defaultWarmCacheWritebackWorkers)
	}
	return d.warmWritebackSlots
}

type claimedWarmWriteback struct {
	mount   hydratedRunnerMount
	release func()
}

func (d *Daemon) claimRunnerWarmCacheWritebacks(state *runnerWarmCacheState) []claimedWarmWriteback {
	if state == nil || len(state.mounts) == 0 {
		return nil
	}
	var claimed []claimedWarmWriteback
	for _, m := range state.mounts {
		if !m.selection.Mount.AllowsWriteOn(cachecfg.WriteOnPass) {
			continue
		}
		wbKey := warmWritebackKey(state.sliceRef, m.selection.Mount.Name, state.scope)
		releaseKey, ok := d.tryClaimWarmWriteback(wbKey)
		if !ok {
			continue
		}
		claimed = append(claimed, claimedWarmWriteback{mount: m, release: releaseKey})
	}
	return claimed
}

// flushRunnerWarmCacheWriteback asynchronously uploads updated warm build-cache
// mounts (those whose write_on includes "pass") using bounded concurrency,
// deduplicating concurrent writebacks for the same (slice, mount, scope) key,
// and waits for all uploads to flush cleanly before ephemeral workspace cleanup.
// Never includes check env vars or secrets in cache keys or metadata.
func (d *Daemon) flushRunnerWarmCacheWriteback(
	baseCtx context.Context,
	state *runnerWarmCacheState,
	mask func(string) string,
) {
	claimed := d.claimRunnerWarmCacheWritebacks(state)
	d.flushClaimedWarmCacheWritebacks(baseCtx, state, claimed, mask)
}

func (d *Daemon) flushClaimedWarmCacheWritebacks(
	baseCtx context.Context,
	state *runnerWarmCacheState,
	claimed []claimedWarmWriteback,
	mask func(string) string,
) {
	if state == nil || len(claimed) == 0 {
		return
	}
	timeout := defaultWarmCacheWritebackTimeout
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	wbCtx, cancel := context.WithTimeout(d.Host.authContext(baseCtx), timeout)
	defer cancel()

	sem := d.warmWritebackSemaphore()
	g, groupCtx := errgroup.WithContext(wbCtx)
	g.SetLimit(defaultWarmCacheWritebackWorkers)
	for _, item := range claimed {
		item := item
		g.Go(func() error {
			defer item.release()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-groupCtx.Done():
				return nil
			}
			m := item.mount
			_, err := warmcache.PushMount(groupCtx, state.clients, state.workspaceRoot, m.selection.Location, m.selection.Mount, state.sliceRef, state.scope, warmcache.PushOptions{
				ChangesetID:    state.changesetID,
				Trigger:        cachecfg.WriteOnPass,
				Force:          false,
				BaseRootTreeID: m.baseRootTreeID,
				AllowMissing:   true,
			})
			if err != nil && groupCtx.Err() == nil {
				msg := fmt.Sprintf("warm cache writeback failed for %s (%s): %v", m.selection.Mount.Name, state.scope, err)
				if mask != nil {
					msg = mask(msg)
				}
				fmt.Fprintln(d.Host.stderr(), msg)
			}
			// Never cancel sibling mount writebacks if one mount fails.
			return nil
		})
	}
	_ = g.Wait()
}
