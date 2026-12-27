package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/keylock"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/pubsub"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/service/notification"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type checkDispatcher struct {
	Auth        storage.RoleLookupStore
	Checks      storage.CheckStore
	Changesets  storage.ChangesetStore
	Repository  storage.RepositoryStore
	Slices      storage.SliceStore
	Agents      storage.AgentStore
	Automations storage.AutomationStore
	Engine      *automations.Engine
	ObjectStore ObjectStore

	hub        *runnerhub.Hub
	checkLogs  *pubsub.Hub[*corev1.CheckRunLog]
	bus        clusterbus.Bus
	watch      *notification.WatchHub
	serverAddr string

	// wake tells a daemon waiting on standby that queued check runs are
	// waiting for it (the doorbell, design/32 layer 1); nil without one.
	wake func(ctx context.Context, daemonID string, queued int)
	// onDemand are daemons whose processes are started when work is queued
	// (Cloudflare runners, design/32 layer 2): they count as reachable
	// with no process running.
	onDemand map[string]bool
	// onCheckRerun notifies the automation engine when a check owned by an
	// automation run is rerun so the parent run reopens to waiting.
	onCheckRerun func(ctx context.Context, automationRunID string)
	// reuseChecks carries over identical-tree or path-disjoint passing checks
	// onto a new patchset before daemon dispatch runs.
	reuseChecks func(ctx context.Context, cs *corev1.Changeset, patchset *corev1.Patchset, alreadyRecorded []*corev1.BundledCheckRun) map[string]struct{}

	claimLocks  keylock.Locker
	assignLocks keylock.Locker
}

// sendChecks creates a run for each spec on CI daemon(s) of the slice's pool
// (capacity-aware via pickDaemon) and hands the runs to them. Without a
// daemon, or with none exposed to the slice, the runs error. triggerRunID links
// the runs to the trigger run that asked for them. It returns how many runs it
// created.
func (d *checkDispatcher) sendChecks(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, specs []checks.CheckSpec, triggerRunID string) (int, error) {
	return d.sendChecksForTargets(ctx, cs, slice, patchset, specs, triggerRunID, nil)
}

func (d *checkDispatcher) sendChecksForTargets(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, specs []checks.CheckSpec, triggerRunID string, targets []string) (int, error) {
	return d.sendChecksForTargetsWithPreview(ctx, cs, slice, patchset, specs, triggerRunID, targets, false)
}

func (d *checkDispatcher) sendChecksForTargetsWithPreview(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, specs []checks.CheckSpec, triggerRunID string, targets []string, isPreview bool) (int, error) {
	var handOutOrder []string
	seenHandOut := map[string]struct{}{}
	created := 0

	// Serialize pickDaemon + CreateCheckRun per account/slice pool so concurrent
	// LaunchAutomationBash goroutines observe each other's queued runs and
	// spread across runners with free capacity instead of racing onto one.
	assignKey := strings.TrimSpace(slice.GetRef().GetAccount())
	if assignKey == "" {
		assignKey = strings.TrimSpace(slice.GetId())
	}
	unlockAssign := d.assignLocks.Lock(assignKey)
	for _, spec := range specs {
		// Re-evaluate capacity per check: each CreateCheckRun increments the
		// daemon's queued count in storage so multi-check batches spread across
		// runners with free slots automatically.
		daemonID, refusal := d.pickDaemonForTargets(ctx, slice, targets)
		runDaemon := daemonID
		if refusal != "" {
			runDaemon = "" // no daemon ran it
		}
		run, err := d.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
			ChangesetID:     cs.Id,
			PatchsetID:      patchset.Id,
			CheckName:       spec.Name,
			DaemonID:        runDaemon,
			Provenance:      "ci",
			Status:          "queued",
			AutomationRunID: triggerRunID,
			IsPreview:       isPreview,
		})
		if err != nil {
			slog.Warn("failed to create ci check run", "changeset_id", cs.Id, "patchset_id", patchset.Id, "check", spec.Name, "error", err)
			continue
		}
		created++
		if daemonID == "" {
			if _, err := d.Checks.UpdateCheckRunStatus(ctx, run.Id, "errored", -1, "no CI runner configured for this account or slice; set an account CI runner or slice CI daemon"); err != nil {
				slog.Warn("failed to mark ci check run errored without runner", "run_id", run.Id, "changeset_id", cs.Id, "patchset_id", patchset.Id, "check", spec.Name, "error", err)
			}
			continue
		}
		if refusal != "" {
			if _, err := d.Checks.UpdateCheckRunStatus(ctx, run.Id, "errored", -1, refusal); err != nil {
				slog.Warn("failed to mark ci check run errored for an unexposed daemon", "run_id", run.Id, "changeset_id", cs.Id, "patchset_id", patchset.Id, "check", spec.Name, "error", err)
			}
			continue
		}
		if _, ok := seenHandOut[daemonID]; !ok {
			seenHandOut[daemonID] = struct{}{}
			handOutOrder = append(handOutOrder, daemonID)
			d.notifyRunnerJobActivity(ctx, slice.GetRef().GetAccount(), daemonID)
		}
	}
	unlockAssign()
	for _, daemonID := range handOutOrder {
		d.handOut(ctx, daemonID)
	}
	return created, nil
}

// handOut sends the daemon's queued runs to its processes connected here,
// notifies peer replicas holding connections for the daemon via the cluster
// bus, and rings the doorbell for one waiting on standby.
func (d *checkDispatcher) handOut(ctx context.Context, daemonID string) {
	d.dispatchQueued(ctx, daemonID)
	publishClusterSignal(ctx, d.bus, clusterbus.Signal{
		Kind:   clusterbus.KindDaemonCheckQueued,
		Target: daemonID,
	})
	if d.wake == nil || d.Checks == nil {
		return
	}
	// Runs no process here had room for: wake the daemon's processes on
	// standby, or start more runners.
	queued, err := d.Checks.CountUnclaimedCheckRuns(ctx, daemonID)
	if err != nil {
		slog.Warn("failed to count queued check runs", "daemon_id", daemonID, "error", err)
		return
	}
	if queued > 0 {
		d.wake(ctx, daemonID, queued)
	}
}

// effectiveCIDaemonPool returns the slice's explicit CI daemon pool if set,
// else the account-level CI daemon pool, else all non-events-only runners
// belonging to the slice's account (preferring unlabeled or "ci"-labeled
// runners first for default jobs) without requiring per-slice ExposeRunner.
func (d *checkDispatcher) effectiveCIDaemonPool(ctx context.Context, slice *corev1.Slice) ([]string, bool) {
	if pool := storage.CIDaemonPool(slice); len(pool) > 0 {
		return pool, false
	}
	if d == nil || slice == nil {
		return nil, false
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if account == "" {
		return nil, false
	}
	if d.Slices != nil {
		if pool, _, err := d.Slices.AccountCIDaemons(ctx, account); err == nil && len(pool) > 0 {
			return pool, true
		}
	}
	if pool := d.sameAccountDaemonPool(ctx, account); len(pool) > 0 {
		return pool, true
	}
	return nil, false
}

// sameAccountDaemonPool lists all non-events-only runners belonging to account,
// ordering general/unlabeled and "ci"-labeled runners before specialized ones.
func (d *checkDispatcher) sameAccountDaemonPool(ctx context.Context, account string) []string {
	if d == nil || d.Agents == nil || strings.TrimSpace(account) == "" {
		return nil
	}
	daemons, err := d.Agents.ListDaemonsForAccounts(ctx, []string{account})
	if err != nil || len(daemons) == 0 {
		return nil
	}
	var primary, specialized []string
	for _, daemon := range daemons {
		if daemon == nil || strings.TrimSpace(daemon.GetId()) == "" {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(daemon.GetAccount()), account) {
			continue
		}
		if isEventsOnlyDaemonRuntime(daemon.GetRuntime()) {
			continue
		}
		if isGeneralCIRunner(daemon) {
			primary = append(primary, daemon.GetId())
		} else {
			specialized = append(specialized, daemon.GetId())
		}
	}
	return append(primary, specialized...)
}

func isGeneralCIRunner(daemon *corev1.AgentDaemon) bool {
	if daemon == nil {
		return false
	}
	labels := daemon.GetLabels()
	if len(labels) == 0 {
		return true
	}
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), "ci") {
			return true
		}
	}
	return false
}

// MatchesPoolRunsOn reports whether any daemon in the changeset slice's
// effective runner pool matches targets (server-managed labels, CLI labels,
// OS/arch, daemon ID/name, or group membership), allowing containerized checks
// with runs_on to route across the check pool over gRPC.
func (d *checkDispatcher) MatchesPoolRunsOn(ctx context.Context, run storage.AutomationRun, targets []string) bool {
	if d == nil || d.Changesets == nil || d.Slices == nil || d.Agents == nil || len(targets) == 0 || run.ChangesetID == "" {
		return false
	}
	cs, err := d.Changesets.Get(ctx, run.ChangesetID)
	if err != nil || cs == nil {
		return false
	}
	slice, err := d.Slices.Resolve(ctx, cs.AuthoringSlice)
	if err != nil || slice == nil {
		return false
	}
	daemonID, refusal := d.pickDaemonForTargets(ctx, slice, targets)
	return daemonID != "" && refusal == ""
}

// pickDaemon chooses the best eligible CI daemon from the effective pool
// (slice override or account pool), preferring online daemons with free check
// capacity. With none reachable it falls back to the first eligible daemon;
// with none eligible it returns the first daemon and why it may not run them;
// with no pool, "".
func (d *checkDispatcher) pickDaemon(ctx context.Context, slice *corev1.Slice) (string, string) {
	return d.pickDaemonForLoadAndTargets(ctx, slice, nil, nil)
}

func (d *checkDispatcher) pickDaemonForTargets(ctx context.Context, slice *corev1.Slice, targets []string) (string, string) {
	return d.pickDaemonForLoadAndTargets(ctx, slice, nil, targets)
}

type daemonCandidate struct {
	id        string
	order     int
	totalCap  int
	busy      int
	free      int
	unlimited bool
}

func (c daemonCandidate) hasCapacity() bool {
	return c.unlimited || c.free > 0
}

// candidateBetter reports whether a should be preferred over b when assigning a
// check run across online daemons in a slice's runner pool:
//  1. Any daemon with free capacity beats a daemon that is at or over capacity.
//  2. Among daemons with free capacity:
//     - Bounded daemons with more free slots beat bounded daemons with fewer
//     free slots (balancing load naturally across multiple runners).
//     - Between a bounded daemon with free capacity and an unlimited/on-demand
//     failover daemon, pool order wins so primary bounded runners stay in use
//     until full and then spill over to failover/on-demand runners.
//  3. When all online daemons are at or over capacity, prefer the one with the
//     lowest utilization ratio (busy / totalCap), breaking ties by pool order.
func candidateBetter(a, b daemonCandidate) bool {
	aCap, bCap := a.hasCapacity(), b.hasCapacity()
	if aCap != bCap {
		return aCap
	}
	if aCap && bCap {
		if !a.unlimited && !b.unlimited {
			if a.free != b.free {
				return a.free > b.free
			}
			return a.order < b.order
		}
		// At least one is unlimited/on-demand and both have capacity: keep pool order.
		return a.order < b.order
	}
	// Both are full (bounded, free <= 0): lowest utilization ratio wins (busy/cap).
	lhs := a.busy * b.totalCap
	rhs := b.busy * a.totalCap
	if lhs != rhs {
		return lhs < rhs
	}
	return a.order < b.order
}

func (d *checkDispatcher) daemonCapacity(ctx context.Context, daemonID string, extraAssigned int) daemonCandidate {
	cand := daemonCandidate{id: daemonID}
	if d.onDemand[daemonID] {
		cand.unlimited = true
		cand.busy = extraAssigned
		return cand
	}

	unclaimed := 0
	if d.Checks != nil {
		if n, err := d.Checks.CountUnclaimedCheckRuns(ctx, daemonID); err == nil && n > 0 {
			unclaimed = n
		}
	}

	if d.hub != nil {
		totalCap, tracked, connected, unlimited := d.hub.CapacitySummary(daemonID)
		if connected > 0 {
			claimed := 0
			if d.Checks != nil {
				for _, conn := range d.hub.Conns(daemonID) {
					if list, err := d.Checks.ListClaimedCheckRuns(ctx, conn.Instance); err == nil {
						claimed += len(list)
					}
				}
			}
			inFlight := max(tracked, claimed)
			cand.totalCap = totalCap
			cand.busy = inFlight + unclaimed + extraAssigned
			cand.unlimited = unlimited
			if !unlimited {
				cand.free = totalCap - cand.busy
			}
			return cand
		}
	}

	// Standby daemon or connected to another server replica: use reported
	// CheckConcurrency metadata from storage when present.
	if d.Agents != nil {
		if daemon, err := d.Agents.GetDaemon(ctx, daemonID); err == nil && daemon != nil {
			if capMeta := int(daemon.GetMetadata().GetCheckConcurrency()); capMeta > 0 {
				cand.totalCap = capMeta
				cand.busy = unclaimed + extraAssigned
				cand.free = capMeta - cand.busy
				return cand
			}
		}
	}
	cand.unlimited = true
	cand.busy = unclaimed + extraAssigned
	return cand
}

func (d *checkDispatcher) pickDaemonForLoad(ctx context.Context, slice *corev1.Slice, extraLoad map[string]int) (string, string) {
	return d.pickDaemonForLoadAndTargets(ctx, slice, extraLoad, nil)
}

func (d *checkDispatcher) pickDaemonForLoadAndTargets(ctx context.Context, slice *corev1.Slice, extraLoad map[string]int, targets []string) (string, string) {
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	pool, fromAccount := d.effectiveCIDaemonPool(ctx, slice)
	if len(targets) > 0 && account != "" {
		if extra := d.sameAccountDaemonPool(ctx, account); len(extra) > 0 {
			seen := make(map[string]struct{}, len(pool)+len(extra))
			for _, id := range pool {
				seen[id] = struct{}{}
			}
			for _, id := range extra {
				if _, dup := seen[id]; !dup {
					seen[id] = struct{}{}
					pool = append(pool, id)
				}
			}
		}
	}
	if len(pool) == 0 {
		return "", ""
	}
	var daemonsByID map[string]*corev1.AgentDaemon
	var subjectsByID map[string]string
	if d.Agents != nil {
		daemonsByID, _ = d.Agents.GetDaemonsByIDs(ctx, pool)
		if len(targets) > 0 {
			subjectsByID, _ = d.Agents.DaemonSubjects(ctx, pool)
		}
	}
	firstRefusal, fallback := "", ""
	var best daemonCandidate
	haveBest := false
	for idx, daemonID := range pool {
		daemon := daemonsByID[daemonID]
		if daemon != nil && isEventsOnlyDaemonRuntime(daemon.GetRuntime()) {
			continue
		}
		if len(targets) > 0 {
			if daemon == nil || !d.daemonMatchesRunsOn(ctx, account, daemon, subjectsByID[daemonID], targets) {
				continue
			}
		}
		sameAccount := daemon != nil && account != "" && strings.EqualFold(strings.TrimSpace(daemon.GetAccount()), account)
		if !fromAccount && !sameAccount {
			if refusal := d.ciDaemonRefusal(ctx, slice.GetId(), daemonID); refusal != "" {
				if firstRefusal == "" {
					firstRefusal = refusal
				}
				continue
			}
		}
		if d.daemonReachable(ctx, daemonID) {
			cand := d.daemonCapacity(ctx, daemonID, extraLoad[daemonID])
			cand.order = idx
			if !haveBest || candidateBetter(cand, best) {
				best = cand
				haveBest = true
			}
			continue
		}
		if fallback == "" {
			fallback = daemonID
		}
	}
	if haveBest {
		return best.id, ""
	}
	if fallback != "" {
		return fallback, ""
	}
	if len(targets) > 0 {
		if firstRefusal != "" {
			return pool[0], firstRefusal
		}
		return "", ""
	}
	return pool[0], firstRefusal
}

func (d *checkDispatcher) daemonMatchesRunsOn(ctx context.Context, account string, daemon *corev1.AgentDaemon, subjectID string, targets []string) bool {
	if daemon == nil {
		return false
	}
	labels := map[string]bool{}
	addLabel := func(raw string) {
		if v := strings.ToLower(strings.TrimSpace(raw)); v != "" {
			labels[v] = true
		}
	}
	// Only honor server-managed daemon labels/names from a daemon belonging to
	// this account (or owned by an account admin) so a non-admin cannot
	// transplant labels from a personal or foreign daemon. Only trust
	// client-reported metadata (labels, os, arch) for account admins (matching
	// service/automation_runner.go).
	sameAccount := account != "" && strings.EqualFold(strings.TrimSpace(daemon.GetAccount()), account)
	trustSelfLabels := false
	if subjectID != "" && account != "" && d.Auth != nil {
		if ok, err := canAuthorizeAccount(ctx, d.Auth, subjectID, account, authz.ActionAdmin); err == nil && ok {
			trustSelfLabels = true
		}
	}
	if sameAccount || trustSelfLabels {
		for _, l := range daemon.GetLabels() {
			addLabel(l)
		}
		addLabel(daemon.GetName())
		addLabel(daemon.GetDisplayName())
	}
	if trustSelfLabels {
		if meta := daemon.GetMetadata(); meta != nil {
			for _, l := range meta.GetLabels() {
				addLabel(l)
			}
			addLabel(meta.GetOs())
			addLabel(meta.GetArch())
		}
	}

	for _, raw := range targets {
		kind, canonical, err := automations.ParseRunsOnTarget(raw)
		if err != nil {
			continue
		}
		switch kind {
		case automations.RunsOnKindAgent:
			if strings.EqualFold(daemon.GetId(), canonical) || (subjectID != "" && strings.EqualFold(subjectID, canonical)) {
				return true
			}
		case automations.RunsOnKindLabel:
			if labels[canonical] {
				return true
			}
		}
	}
	return false
}

// daemonReachable reports whether a daemon is connected here or counts as
// online (connected elsewhere, or waiting on standby).
func (d *checkDispatcher) daemonReachable(ctx context.Context, daemonID string) bool {
	if d.onDemand[daemonID] {
		return true
	}
	if d.hub != nil && len(d.hub.Conns(daemonID)) > 0 {
		return true
	}
	return d.daemonOnline(ctx, daemonID)
}

// dispatchQueued claims the daemon's queued runs for its processes
// connected to this server, each up to its free check slots, and sends them
// (design/32 layer 3). Claims make it safe for several server instances to
// do this at once: a run goes to one process.
func (d *checkDispatcher) dispatchQueued(ctx context.Context, daemonID string) {
	daemonID = strings.TrimSpace(daemonID)
	if d == nil || d.hub == nil || d.Checks == nil || daemonID == "" {
		return
	}
	unlock := d.claimLocks.Lock(daemonID)
	defer unlock()
	for _, conn := range d.hub.Conns(daemonID) {
		limit := 0
		if conn.Capacity > 0 {
			claimed, err := d.Checks.ListClaimedCheckRuns(ctx, conn.Instance)
			if err != nil {
				slog.Warn("failed to count a daemon process's check runs", "daemon_id", daemonID, "error", err)
				continue
			}
			if limit = conn.Capacity - len(claimed); limit <= 0 {
				continue
			}
		}
		runs, err := d.Checks.ClaimCheckRuns(ctx, daemonID, conn.Instance, limit, storage.CheckRunLease)
		if err != nil {
			slog.Warn("failed to claim queued check runs", "daemon_id", daemonID, "error", err)
			continue
		}
		d.sendRuns(ctx, conn, runs, true)
	}
}

// sendRuns sends runs to a daemon process, one RunChecks per patchset.
func (d *checkDispatcher) sendRuns(ctx context.Context, conn *runnerhub.DaemonConn, runs []*corev1.CheckRun, logErrors bool) bool {
	grouped := map[string][]*corev1.CheckRun{}
	for _, run := range runs {
		if run == nil || run.Provenance != "ci" {
			continue
		}
		key := run.ChangesetId + "\x00" + run.PatchsetId
		grouped[key] = append(grouped[key], run)
	}
	keys := make([]string, 0, len(grouped))
	for key := range grouped {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if ctx.Err() != nil {
			return false
		}
		group := grouped[key]
		msg, err := d.rebuildRunChecksMessage(ctx, group)
		if err != nil || msg == nil {
			if err != nil && logErrors {
				slog.Warn("failed to build a check dispatch", "daemon_id", conn.DaemonID, "changeset_id", group[0].GetChangesetId(), "patchset_id", group[0].GetPatchsetId(), "error", err)
			}
			continue
		}
		if !conn.TrySend(msg) {
			if d.Checks != nil && !conn.HasRuns() {
				_ = d.Checks.ReleaseCheckRunClaims(context.WithoutCancel(ctx), conn.Instance)
			}
			return false
		}
		for _, spec := range msg.GetRunChecks().GetChecks() {
			conn.TrackRun(spec.GetRunId())
		}
	}
	return true
}

// ciDaemonRefusal is why a daemon may not run a slice's checks, or "" when it
// may: its owner has exposed it to the slice. When that cannot be checked it
// says so, and the checks do not run.
func (d *checkDispatcher) ciDaemonRefusal(ctx context.Context, sliceID, daemonID string) string {
	daemonID = strings.TrimSpace(daemonID)
	if d == nil || d.Agents == nil || daemonID == "" {
		return ""
	}
	exposed, err := d.Agents.DaemonExposedTo(ctx, daemonID, sliceID)
	if err != nil {
		slog.Warn("failed to check that a CI daemon is exposed to a slice", "daemon_id", daemonID, "slice_id", sliceID, "error", err)
		return "could not check that the slice's CI daemon is exposed to it, so its checks did not run: " + err.Error()
	}
	if exposed {
		return ""
	}
	return "the slice's CI daemon is not exposed to this slice (its owner may have withdrawn it); choose another CI daemon in the slice's settings, or ask the daemon's owner to expose it again"
}

// ciDaemonRefusalForSlice checks whether daemonID is still authorized to run
// checks for slice: either explicitly exposed to slice, listed in the account's
// CI runner pool, or registered directly under the slice's own account.
func (d *checkDispatcher) ciDaemonRefusalForSlice(ctx context.Context, slice *corev1.Slice, daemonID string) string {
	daemonID = strings.TrimSpace(daemonID)
	if d == nil || daemonID == "" || slice == nil {
		return ""
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if d.Agents != nil && account != "" {
		if daemon, err := d.Agents.GetDaemon(ctx, daemonID); err == nil && daemon != nil {
			if strings.EqualFold(strings.TrimSpace(daemon.GetAccount()), account) && !isEventsOnlyDaemonRuntime(daemon.GetRuntime()) {
				return ""
			}
		}
	}
	if len(storage.CIDaemonPool(slice)) > 0 {
		refusal := d.ciDaemonRefusal(ctx, slice.GetId(), daemonID)
		if refusal == "" {
			return ""
		}
		if homeID := accountHomeSliceID(ctx, d.Slices, account); homeID != "" && homeID != slice.GetId() && d.ciDaemonRefusal(ctx, homeID, daemonID) == "" {
			return ""
		}
		return refusal
	}
	if d.Slices != nil && account != "" {
		if pool, _, err := d.Slices.AccountCIDaemons(ctx, account); err == nil {
			for _, id := range pool {
				if id == daemonID {
					return ""
				}
			}
		}
	}
	if d.Agents != nil {
		if exposed, err := d.Agents.DaemonExposedTo(ctx, daemonID, slice.GetId()); err == nil && exposed {
			return ""
		}
		if homeID := accountHomeSliceID(ctx, d.Slices, account); homeID != "" && homeID != slice.GetId() {
			if exposed, err := d.Agents.DaemonExposedTo(ctx, daemonID, homeID); err == nil && exposed {
				return ""
			}
		}
	}
	return "the CI runner is no longer configured for this account or slice; choose a CI runner in account settings or slice settings"
}

func (d *checkDispatcher) cancelOpenCheckRunsBeforePatchset(ctx context.Context, changesetID, currentPatchsetID string) {
	if d == nil || d.Checks == nil {
		return
	}
	runs, err := d.Checks.CancelOpenCheckRunsBeforePatchset(ctx, changesetID, currentPatchsetID)
	if err != nil {
		slog.Warn("failed to cancel superseded check runs", "changeset_id", changesetID, "current_patchset_id", currentPatchsetID, "error", err)
		return
	}
	for _, run := range runs {
		d.cancelCheckRun(run)
	}
}

func (d *checkDispatcher) notifyRunnerJobActivity(ctx context.Context, account, daemonID string) {
	if d == nil || d.watch == nil {
		return
	}
	daemonID = strings.TrimSpace(daemonID)
	if daemonID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	seen := make(map[string]struct{}, 2)
	emit := func(acct string) {
		acct = strings.ToLower(strings.TrimSpace(acct))
		if acct == "" {
			return
		}
		if _, dup := seen[acct]; dup {
			return
		}
		seen[acct] = struct{}{}
		d.watch.NotifyRunner(nctx, acct, daemonID, "runner.updated")
	}
	if strings.TrimSpace(account) != "" {
		emit(account)
	}
	if d.Agents != nil {
		if dm, err := d.Agents.GetDaemon(nctx, daemonID); err == nil && dm != nil {
			emit(dm.GetAccount())
		}
	}
	if d.Slices != nil {
		if acctsByDaemon, err := d.Slices.ListAccountsByCIDaemon(nctx, []string{daemonID}); err == nil {
			for _, acct := range acctsByDaemon[daemonID] {
				emit(acct)
			}
		}
	}
}

func (d *checkDispatcher) cancelCheckRun(run *corev1.CheckRun) {
	if d == nil || d.hub == nil || run == nil || strings.TrimSpace(run.GetDaemonId()) == "" || strings.TrimSpace(run.GetId()) == "" {
		return
	}
	daemonID := strings.TrimSpace(run.GetDaemonId())
	runID := strings.TrimSpace(run.GetId())
	// Whichever process has it stops it; the others do not know the run.
	for _, conn := range d.hub.Conns(daemonID) {
		conn.TrySend(&corev1.ServerMessage{Payload: &corev1.ServerMessage_CancelCheck{CancelCheck: &corev1.CancelCheckRun{
			RunId: runID,
		}}})
	}
	if d.checkLogs != nil {
		d.checkLogs.Publish(runID, nil)
	}
	publishClusterSignal(context.Background(), d.bus, clusterbus.Signal{
		Kind:   clusterbus.KindDaemonCheckCancel,
		Target: daemonID,
		Ref:    runID,
	})
	publishClusterSignal(context.Background(), d.bus, clusterbus.Signal{
		Kind:   clusterbus.KindCheckLog,
		Target: runID,
	})
	d.notifyRunnerJobActivity(context.Background(), "", daemonID)
}

func (d *checkDispatcher) rerunCheck(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, prior *corev1.CheckRun) (*corev1.CheckRun, error) {
	if d == nil || d.Checks == nil || d.hub == nil {
		return nil, status.Error(codes.FailedPrecondition, "check dispatcher is not configured")
	}
	if cs == nil || slice == nil || patchset == nil {
		return nil, status.Error(codes.FailedPrecondition, "check run context is incomplete")
	}
	if prior == nil {
		return nil, status.Error(codes.FailedPrecondition, "check run context is incomplete")
	}
	if prior.GetIsPreview() {
		return nil, status.Error(codes.FailedPrecondition, "preview check runs cannot be rerun as checks; rerun the automation instead")
	}
	checkName := strings.TrimSpace(prior.GetCheckName())
	if checkName == "" {
		return nil, status.Error(codes.FailedPrecondition, "check run has no check name")
	}
	daemonID, refusal := d.pickDaemon(ctx, slice)
	if daemonID == "" {
		return nil, status.Error(codes.FailedPrecondition, "slice has no CI daemon configured")
	}
	if refusal != "" {
		return nil, status.Error(codes.FailedPrecondition, refusal)
	}
	// A daemon that detached to wait on standby has no stream, but it is
	// online and picks queued runs up when it is woken or next polls.
	if !d.daemonReachable(ctx, daemonID) {
		return nil, status.Error(codes.FailedPrecondition, "slice CI daemon is not online")
	}

	if prior.GetAutomationRunId() != "" {
		// Check was launched or projected from an automation (e.g. automations.yaml
		// daemon-container action.bash or action.worker).
		mergeEval, _ := evaluateMergedPatchsetRules(ctx, d.Repository, d.ObjectStore, cs, patchset)
		if spec, _, resolved := d.resolveAutomationBashCheckSpec(ctx, slice, patchset, prior.GetAutomationRunId(), checkName, mergeEval); resolved {
			run, err := d.enqueueCheckRun(ctx, cs, slice, patchset, spec, daemonID, prior, "superseded by rerun")
			if err != nil {
				return nil, err
			}
			d.notifyRunnerJobActivity(ctx, slice.GetRef().GetAccount(), daemonID)
			d.handOut(ctx, daemonID)
			return run, nil
		}
		if d.Automations != nil && d.Engine != nil {
			if autoRun, aerr := d.Automations.GetAutomationRun(ctx, prior.GetAutomationRunId()); aerr == nil && autoRun != nil {
				newAutoRun, rerr := d.Engine.Rerun(ctx, *autoRun)
				if rerr != nil {
					return nil, grpcError(rerr)
				}
				if runs, lerr := d.Checks.ListCheckRuns(ctx, cs.Id, patchset.Id); lerr == nil {
					for _, cr := range runs {
						if cr.GetAutomationRunId() == newAutoRun.ID && cr.GetCheckName() == checkName {
							return cr, nil
						}
					}
				}
				return prior, nil
			}
		}
	}
	mergeEval, _ := evaluateMergedPatchsetRules(ctx, d.Repository, d.ObjectStore, cs, patchset)
	if specs, _ := d.resolvePatchsetAutomationBashSpecs(ctx, cs, slice, patchset, mergeEval); len(specs) > 0 {
		for _, spec := range specs {
			if spec.Name != checkName {
				continue
			}
			run, err := d.enqueueCheckRun(ctx, cs, slice, patchset, spec, daemonID, prior, "superseded by rerun")
			if err != nil {
				return nil, err
			}
			d.notifyRunnerJobActivity(ctx, slice.GetRef().GetAccount(), daemonID)
			d.handOut(ctx, daemonID)
			return run, nil
		}
	}
	return nil, status.Errorf(codes.FailedPrecondition, "check %q has no runnable automation definition in this revision", checkName)
}

// LaunchAutomationBash dispatches a containerized action.bash automation
// (without explicit runs_on) to the slice/account automation daemon pool
// (agentd) as a linked CheckRun. It returns the number of CheckRuns created
// (0 when an identical passing/active check already exists for this patchset).
func (d *checkDispatcher) LaunchAutomationBash(ctx context.Context, run storage.AutomationRun, spec automations.RunSpec) (int, error) {
	if d == nil || d.Checks == nil || d.Changesets == nil || d.Slices == nil {
		return 0, fmt.Errorf("check dispatcher is not configured")
	}
	cs, err := d.Changesets.Get(ctx, run.ChangesetID)
	if err != nil {
		return 0, err
	}
	patchset := patchsetByID(cs, run.PatchsetID)
	if patchset == nil {
		return 0, fmt.Errorf("%w: patchset %s", storage.ErrNotFound, run.PatchsetID)
	}
	slice, err := d.Slices.Resolve(ctx, cs.AuthoringSlice)
	if err != nil {
		return 0, err
	}
	if d.Auth != nil {
		authorID := strings.TrimSpace(patchset.GetAuthor())
		allowed, aerr := authz.New(d.Auth).AllowsPublicSliceAutoCompute(ctx, authorID, cs.GetAuthor(), slice)
		if (aerr != nil || !allowed) && strings.TrimSpace(run.TriggeredBy) != "" {
			allowed, aerr = true, nil
		}
		if (aerr != nil || !allowed) && d.Checks != nil {
			if _, ciErr := d.Checks.GetPatchsetCIAllowance(ctx, cs.GetId(), patchset.GetId()); ciErr == nil {
				allowed, aerr = true, nil
			}
		}
		if aerr != nil || !allowed {
			return 0, fmt.Errorf("automatic CI dispatch skipped for external proposer on public slice")
		}
	}

	checkName := run.AutomationID
	if len(spec.Automation.Checks) > 0 {
		checkName = automations.CheckID(run.AutomationID, spec.Automation.Checks[0])
	}

	isPreview := automations.IsPreviewRun(run, spec)
	if !isPreview {
		if d.reuseChecks != nil && patchset.GetNumber() > 1 {
			d.reuseChecks(ctx, cs, patchset, nil)
		}

		existing, err := d.Checks.ListCheckRuns(ctx, cs.Id, patchset.Id)
		if err != nil {
			return 0, err
		}
		for _, cr := range existing {
			if cr.GetIsPreview() || cr.GetCheckName() != checkName {
				continue
			}
			switch cr.GetStatus() {
			case "passed", "queued", "running":
				// Reuse already-passing or already-active check run on this patchset.
				return 0, nil
			}
		}
	}

	mergeEval, _ := evaluateMergedPatchsetRules(ctx, d.Repository, d.ObjectStore, cs, patchset)
	checkSpec, ok := d.buildAutomationBashCheckSpec(ctx, slice, patchset, run, spec, checkName, mergeEval)
	if !ok {
		return 0, fmt.Errorf("automation %s has no runnable container bash spec", run.AutomationID)
	}
	var targets []string
	if spec.Automation.Action.Bash != nil {
		targets = spec.Automation.Action.Bash.RunsOn
	}
	if daemonID, _ := d.pickDaemonForTargets(ctx, slice, targets); daemonID == "" && checkSpec.Image == "" && checkSpec.Build == nil && checkSpecInSlice(slice, checkSpec) {
		return 0, nil
	}
	return d.sendChecksForTargetsWithPreview(ctx, cs, slice, patchset, []checks.CheckSpec{checkSpec}, run.ID, targets, isPreview)
}

func checkSpecInSlice(slice *corev1.Slice, spec checks.CheckSpec) bool {
	if slice == nil || slice.GetRef() == nil {
		return false
	}
	account := strings.Trim(strings.TrimSpace(slice.GetRef().GetAccount()), "/")
	included := slice.GetDefinition().GetIncludedPaths()
	if account == "" || len(included) == 0 {
		return false
	}
	if len(spec.MaterializePaths) == 0 {
		return false
	}
	for _, mp := range spec.MaterializePaths {
		trimmed := strings.Trim(strings.TrimSpace(mp), "/")
		canon := "/" + account
		if trimmed != "" {
			if trimmed == account || strings.HasPrefix(trimmed, account+"/") {
				canon = "/" + trimmed
			} else {
				canon = "/" + account + "/" + trimmed
			}
		}
		covered := false
		for _, inc := range included {
			inc = strings.TrimRight(strings.TrimSpace(inc), "/")
			if canon == inc || strings.HasPrefix(canon, inc+"/") {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// dispatchMergeRuleChecks dispatches named regenerate or recheck automations
// required by .gitslice/merge.yaml after a submit_merge or submit_regenerate
// patchset is created.
func (d *checkDispatcher) dispatchMergeRuleChecks(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset) {
	if d == nil || d.Checks == nil || d.Repository == nil || d.ObjectStore == nil || cs == nil || slice == nil || patchset == nil {
		return
	}
	mergeEval, err := evaluateMergedPatchsetRules(ctx, d.Repository, d.ObjectStore, cs, patchset)
	if err != nil {
		return
	}
	names := mergeEval.RegenerateCheckNames()
	if len(names) == 0 {
		names = mergeEval.RecheckChecks
	}
	if len(names) == 0 {
		return
	}
	existing, _ := d.Checks.ListCheckRuns(ctx, cs.Id, patchset.Id)
	activeOrPassed := map[string]bool{}
	for _, cr := range existing {
		if cr == nil || cr.GetIsPreview() {
			continue
		}
		switch cr.GetStatus() {
		case "passed", "queued", "running":
			activeOrPassed[cr.GetCheckName()] = true
		}
	}
	specs, _ := d.resolveNamedAutomationBashSpecs(ctx, cs, slice, patchset, names, mergeEval)
	var toSend []checks.CheckSpec
	for _, spec := range specs {
		if activeOrPassed[spec.Name] {
			continue
		}
		toSend = append(toSend, spec)
	}
	if len(toSend) > 0 {
		_, _ = d.sendChecks(ctx, cs, slice, patchset, toSend, "")
	}
}

func (d *checkDispatcher) resolveAutomationBashCheckSpec(ctx context.Context, slice *corev1.Slice, patchset *corev1.Patchset, automationRunID, checkName string, mergeEval mergeRuleEval) (checks.CheckSpec, map[string]bool, bool) {
	if d == nil || d.Automations == nil || strings.TrimSpace(automationRunID) == "" {
		return checks.CheckSpec{}, nil, false
	}
	autoRun, err := d.Automations.GetAutomationRun(ctx, automationRunID)
	if err != nil || autoRun == nil || autoRun.Action != automations.ActionBash {
		return checks.CheckSpec{}, nil, false
	}
	var autoSpec automations.RunSpec
	if json.Unmarshal(autoRun.Spec, &autoSpec) != nil || autoSpec.Automation.Action.Bash == nil {
		return checks.CheckSpec{}, nil, false
	}
	spec, ok := d.buildAutomationBashCheckSpec(ctx, slice, patchset, *autoRun, autoSpec, checkName, mergeEval)
	if !ok {
		return checks.CheckSpec{}, nil, false
	}
	allowed := make(map[string]bool, len(autoSpec.Automation.Secrets))
	for _, sec := range autoSpec.Automation.Secrets {
		allowed[sec] = true
	}
	return spec, allowed, true
}

func (d *checkDispatcher) resolveNamedAutomationBashSpecs(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, names []string, mergeEval mergeRuleEval) ([]checks.CheckSpec, map[string]map[string]bool) {
	if d == nil || d.Repository == nil || d.ObjectStore == nil || cs == nil || slice == nil || patchset == nil || len(names) == 0 {
		return nil, nil
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if account == "" {
		return nil, nil
	}
	treeID := ""
	if headCommit, err := targetRefHeadCommitID(ctx, d.Repository, cs); err == nil && headCommit != "" {
		treeID, _ = d.Repository.RootTreeForCommit(ctx, headCommit)
	}
	if treeID == "" {
		treeID = patchset.GetResultTreeId()
	}
	if treeID == "" {
		return nil, nil
	}
	treeFiles := TreeFiles{Repository: d.Repository, Objects: d.ObjectStore}
	seen := map[string]bool{}
	var specs []checks.CheckSpec
	secretAllow := map[string]map[string]bool{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		matches, _, err := automations.Resolve(ctx, treeFiles, treeID, automations.Event{
			Account: account,
			Ref:     cs.GetTargetRef(),
			Only:    name,
		})
		if err != nil {
			continue
		}
		for _, m := range matches {
			if m.Automation.Action.Kind != automations.ActionBash || m.Automation.Action.Bash == nil || m.Automation.Action.Bash.HasRunsOn() {
				continue
			}
			checkName := m.ID
			if len(m.Automation.Checks) > 0 {
				checkName = automations.CheckID(m.ID, m.Automation.Checks[0])
			}
			if seen[checkName] {
				continue
			}
			seen[checkName] = true
			spec, ok := d.buildAutomationBashCheckSpec(ctx, slice, patchset, storage.AutomationRun{
				Account:      account,
				Folder:       m.Folder,
				AutomationID: m.ID,
			}, automations.RunSpec{
				Automation:     m.Automation,
				DefinitionTree: treeID,
			}, checkName, mergeEval)
			if !ok {
				continue
			}
			specs = append(specs, spec)
			allow := make(map[string]bool, len(m.Automation.Secrets))
			for _, sec := range m.Automation.Secrets {
				allow[sec] = true
			}
			secretAllow[spec.Name] = allow
		}
	}
	return specs, secretAllow
}

func (d *checkDispatcher) resolvePatchsetAutomationBashSpecs(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, mergeEval mergeRuleEval) ([]checks.CheckSpec, map[string]map[string]bool) {
	if d == nil || d.Repository == nil || d.ObjectStore == nil || cs == nil || slice == nil || patchset == nil {
		return nil, nil
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if account == "" {
		return nil, nil
	}
	treeID := ""
	if headCommit, err := targetRefHeadCommitID(ctx, d.Repository, cs); err == nil && headCommit != "" {
		treeID, _ = d.Repository.RootTreeForCommit(ctx, headCommit)
	}
	if treeID == "" {
		treeID = patchset.GetResultTreeId()
	}
	if treeID == "" {
		return nil, nil
	}
	changes := make([]automations.Change, 0, len(patchset.GetChangedPaths()))
	for _, p := range patchset.GetChangedPaths() {
		changes = append(changes, automations.Change{Kind: "modify", Path: p})
	}
	treeFiles := TreeFiles{Repository: d.Repository, Objects: d.ObjectStore}
	seen := map[string]bool{}
	var specs []checks.CheckSpec
	secretAllow := map[string]map[string]bool{}
	allowHostDaemon := !d.Engine.HasCloudDispatcher()
	for _, kind := range []string{automations.EventChangesetCreated, automations.EventChangesetUpdated} {
		matches, _, err := automations.Resolve(ctx, treeFiles, treeID, automations.Event{
			Kind:    kind,
			Account: account,
			Ref:     cs.GetTargetRef(),
			Changes: changes,
		})
		if err != nil {
			continue
		}
		for _, m := range matches {
			if m.Automation.Action.Kind != automations.ActionBash || m.Automation.Action.Bash == nil || m.Automation.Action.Bash.HasRunsOn() {
				continue
			}
			if !m.Automation.Action.Bash.UsesDaemonContainer() && !allowHostDaemon {
				continue
			}
			checkName := m.ID
			if len(m.Automation.Checks) > 0 {
				checkName = automations.CheckID(m.ID, m.Automation.Checks[0])
			}
			if seen[checkName] {
				continue
			}
			seen[checkName] = true
			spec, ok := d.buildAutomationBashCheckSpec(ctx, slice, patchset, storage.AutomationRun{
				Account:      account,
				Folder:       m.Folder,
				AutomationID: m.ID,
			}, automations.RunSpec{
				Automation:     m.Automation,
				DefinitionTree: treeID,
			}, checkName, mergeEval)
			if !ok {
				continue
			}
			specs = append(specs, spec)
			allow := make(map[string]bool, len(m.Automation.Secrets))
			for _, sec := range m.Automation.Secrets {
				allow[sec] = true
			}
			secretAllow[spec.Name] = allow
		}
	}
	var mergeNames []string
	mergeNames = append(mergeNames, mergeEval.RegenerateCheckNames()...)
	mergeNames = append(mergeNames, mergeEval.RecheckChecks...)
	if len(mergeNames) > 0 {
		namedSpecs, namedAllow := d.resolveNamedAutomationBashSpecs(ctx, cs, slice, patchset, mergeNames, mergeEval)
		for _, spec := range namedSpecs {
			if seen[spec.Name] {
				continue
			}
			seen[spec.Name] = true
			specs = append(specs, spec)
			secretAllow[spec.Name] = namedAllow[spec.Name]
		}
	}
	return specs, secretAllow
}

func (d *checkDispatcher) buildAutomationBashCheckSpec(ctx context.Context, slice *corev1.Slice, patchset *corev1.Patchset, run storage.AutomationRun, autoSpec automations.RunSpec, checkName string, mergeEval mergeRuleEval) (checks.CheckSpec, bool) {
	bash := autoSpec.Automation.Action.Bash
	if bash == nil {
		return checks.CheckSpec{}, false
	}
	runCmd := bash.Run
	if bash.Script != "" {
		treeID := autoSpec.DefinitionTree
		if treeID == "" && run.DefinitionCommitID != "" && d.Repository != nil {
			if tid, err := d.Repository.RootTreeForCommit(ctx, run.DefinitionCommitID); err == nil {
				treeID = tid
			}
		}
		if treeID == "" && patchset != nil {
			treeID = patchset.GetResultTreeId()
		}
		if treeID == "" || d.Repository == nil || d.ObjectStore == nil {
			return checks.CheckSpec{}, false
		}
		rawScript, err := TreeFiles{Repository: d.Repository, Objects: d.ObjectStore}.ReadFile(ctx, treeID, path.Join(run.Folder, ".gitslice", bash.Script))
		if err != nil {
			return checks.CheckSpec{}, false
		}
		runCmd = string(rawScript)
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if account == "" {
		account = run.Account
	}
	spec := automationspec.BashToCheckSpec(account, run.Folder, checkName, runCmd, autoSpec.Automation.Timeout, bash, nil, false)
	if canonPaths := mergeEval.RegenerateByCheck[spec.Name]; len(canonPaths) > 0 {
		logical := logicalPathsForAccount(account, canonPaths)
		spec.CapturePaths = logical
		spec.MaterializePaths = ensureMaterializePaths(spec.MaterializePaths, logical)
	}
	return spec, true
}

// overlayApprovedPatchsetBuild overlays only spec.Build (and its Build
// ContextDir materialize path) from patchset.ResultTreeId when the patchset
// modifies .gitslice/ config and is authorized by an account admin.
//
// Security invariant: execution fields (Command, Secrets, Network, Services,
// CapturePaths, Env, Setup, and the required check list) are NEVER overlaid
// from the patchset and always remain anchored to HEAD.
func (d *checkDispatcher) overlayApprovedPatchsetBuild(
	ctx context.Context,
	cs *corev1.Changeset,
	slice *corev1.Slice,
	patchset *corev1.Patchset,
	checkRun *corev1.CheckRun,
	spec checks.CheckSpec,
) checks.CheckSpec {
	if d == nil || d.Repository == nil || d.ObjectStore == nil || cs == nil || slice == nil || slice.GetRef() == nil || patchset == nil {
		return spec
	}
	resultTreeID := strings.TrimSpace(patchset.GetResultTreeId())
	if resultTreeID == "" {
		return spec
	}
	if !d.patchsetApprovedForSensitiveCIConfig(ctx, cs, slice, patchset) {
		return spec
	}
	headCommitID, err := targetRefHeadCommitID(ctx, d.Repository, cs)
	if err != nil {
		return spec
	}
	touched, err := patchsetTouchedGitslicePathAt(ctx, d.Repository, headCommitID, patchset)
	if err != nil || touched == "" {
		return spec
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if account == "" {
		return spec
	}
	checkName := strings.TrimSpace(spec.Name)
	if checkName == "" && checkRun != nil {
		checkName = strings.TrimSpace(checkRun.GetCheckName())
	}
	if checkName == "" {
		return spec
	}

	automationID := ""
	folder := ""
	if d.Automations != nil && checkRun != nil && strings.TrimSpace(checkRun.GetAutomationRunId()) != "" {
		if autoRun, err := d.Automations.GetAutomationRun(ctx, checkRun.GetAutomationRunId()); err == nil && autoRun != nil {
			automationID = strings.TrimSpace(autoRun.AutomationID)
			folder = strings.TrimSpace(autoRun.Folder)
		}
	}
	if folder == "" {
		folder = automations.FolderOf(account, checkName)
	}

	files := TreeFiles{Repository: d.Repository, Objects: d.ObjectStore}
	matches, _, err := automations.List(ctx, files, resultTreeID, account, folder)
	if err != nil {
		return spec
	}
	var matched *automations.Match
	for i := range matches {
		m := matches[i]
		if m.Automation.Action.Kind != automations.ActionBash || m.Automation.Action.Bash == nil {
			continue
		}
		if (automationID != "" && m.ID == automationID) || m.ID == checkName {
			matched = &matches[i]
			break
		}
		for _, c := range m.Automation.Checks {
			if automations.CheckID(m.ID, c) == checkName {
				matched = &matches[i]
				break
			}
		}
		if matched != nil {
			break
		}
	}
	if matched == nil || matched.Automation.Action.Bash.Build == nil {
		return spec
	}

	psSpec := automationspec.BashToCheckSpec(
		account,
		matched.Folder,
		spec.Name,
		"",
		0,
		matched.Automation.Action.Bash,
		nil,
		false,
	)
	if psSpec.Build == nil {
		return spec
	}
	spec.Build = psSpec.Build
	spec.Image = ""
	if ctxDir := strings.TrimSpace(psSpec.Build.ContextDir); ctxDir != "" {
		spec.MaterializePaths = ensureBuildContextMaterializePath(spec.MaterializePaths, ctxDir)
	}
	return spec
}

func ensureBuildContextMaterializePath(existing []string, contextDir string) []string {
	ctxDir := path.Clean("/" + strings.TrimSpace(contextDir))
	if ctxDir == "" {
		return existing
	}
	for _, p := range existing {
		cleaned := path.Clean("/" + strings.TrimSpace(p))
		if cleaned == "/" || cleaned == ctxDir {
			return existing
		}
	}
	out := make([]string, 0, len(existing)+1)
	out = append(out, existing...)
	out = append(out, ctxDir)
	return out
}

func (d *checkDispatcher) enqueueCheckRun(ctx context.Context, cs *corev1.Changeset, slice *corev1.Slice, patchset *corev1.Patchset, spec checks.CheckSpec, daemonID string, prior *corev1.CheckRun, cancelReason string) (*corev1.CheckRun, error) {
	if d.patchsetApprovedForGitsliceSecrets(ctx, cs, slice, patchset) {
		if _, err := d.secretsForChecks(ctx, slice.GetRef().GetAccount(), []checks.CheckSpec{spec}); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "CI secrets could not be loaded: %v", err)
		}
	}

	var openToCancel []*corev1.CheckRun
	seenCancel := map[string]struct{}{}
	if existing, err := d.Checks.ListCheckRuns(ctx, cs.Id, patchset.Id); err == nil {
		for _, r := range existing {
			if r == nil || r.GetIsPreview() {
				continue
			}
			if r.GetCheckName() == spec.Name && (r.GetStatus() == "queued" || r.GetStatus() == "running") {
				seenCancel[r.GetId()] = struct{}{}
				openToCancel = append(openToCancel, r)
			}
		}
	}
	if prior != nil && (prior.GetStatus() == "queued" || prior.GetStatus() == "running") {
		if _, ok := seenCancel[prior.GetId()]; !ok {
			openToCancel = append(openToCancel, prior)
		}
	}

	run, err := d.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.Id,
		PatchsetID:      patchset.Id,
		CheckName:       spec.Name,
		DaemonID:        daemonID,
		Provenance:      "ci",
		Status:          "queued",
		AutomationRunID: prior.GetAutomationRunId(),
	})
	if err != nil {
		return nil, grpcError(err)
	}
	if d.onCheckRerun != nil && prior.GetAutomationRunId() != "" {
		d.onCheckRerun(ctx, prior.GetAutomationRunId())
	}
	for _, oldRun := range openToCancel {
		if oldRun.GetId() == run.GetId() {
			continue
		}
		if _, err := d.Checks.UpdateCheckRunStatus(ctx, oldRun.GetId(), "canceled", -1, cancelReason); err != nil {
			if !errors.Is(err, storage.ErrConflict) {
				slog.Warn("failed to cancel prior check run after rerun", "run_id", oldRun.GetId(), "replacement_run_id", run.GetId(), "error", err)
			}
		} else {
			d.cancelCheckRun(oldRun)
		}
	}
	return run, nil
}

// CancelCheckRun sends a cancellation notice to the daemon running check.
func (d *checkDispatcher) CancelCheckRun(run *corev1.CheckRun) {
	if d == nil || run == nil {
		return
	}
	d.cancelCheckRun(run)
}

// daemonOnline reports whether the store counts the daemon as online: seen
// within storage.DaemonStaleAfter, connected or on standby.
func (d *checkDispatcher) daemonOnline(ctx context.Context, daemonID string) bool {
	if d == nil || d.Agents == nil {
		return false
	}
	daemon, err := d.Agents.GetDaemon(ctx, daemonID)
	return err == nil && daemon.GetStatus() == "online"
}
