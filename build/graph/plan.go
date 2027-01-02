package graph

import (
	"fmt"
	"sort"
	"strings"
)

// ActionStatus classifies how a planned target will be satisfied.
type ActionStatus string

const (
	StatusCached      ActionStatus = "cached"
	StatusEarlyCutoff ActionStatus = "early_cutoff"
	StatusMiss        ActionStatus = "miss"
	StatusSkipped     ActionStatus = "skipped"
)

// PlannedAction captures the computed ActionKey, cache status, effective
// execution environment, transitive runtime digest, and decision chain for one
// target in a build plan.
type PlannedAction struct {
	Target                *Target           `json:"target"`
	Status                ActionStatus      `json:"status"`
	ActionKey             string            `json:"action_key"`
	RuntimeDigest         string            `json:"runtime_digest,omitempty"`
	EffectiveEnv          map[string]string `json:"-"`
	KeyInputs             ActionKeyInputs   `json:"key_inputs"`
	Reason                string            `json:"reason,omitempty"`
	DecisionChain         []string          `json:"decision_chain,omitempty"`
	ImpactedBy            []string          `json:"impacted_by,omitempty"`
	CachedResult          *ActionResult     `json:"-"`
	ExportSurfaceHash     string            `json:"export_surface_hash,omitempty"`
	BaseExportSurfaceHash string            `json:"-"`
	ExportSurfaceChanged  bool              `json:"export_surface_changed,omitempty"`
	UnaccountedChange     bool              `json:"unaccounted_change,omitempty"`
	UnaccountedPaths      []string          `json:"unaccounted_paths,omitempty"`
	ReuseDecision         ReuseDecision     `json:"reuse_decision,omitempty"`
}

// PlanSummary reports aggregate target planning statistics.
type PlanSummary struct {
	Total           int `json:"total"`
	Selected        int `json:"selected"`
	Cached          int `json:"cached"`
	EarlyCutoffHits int `json:"early_cutoff_hits"`
	ToExecute       int `json:"to_execute"`
	Skipped         int `json:"skipped"`
}

// PlanResult holds the ordered build plan, requested checks before narrowing,
// and parallel execution waves.
type PlanResult struct {
	Actions          []*PlannedAction          `json:"actions"`
	ByAddr           map[string]*PlannedAction `json:"-"`
	Waves            [][]*PlannedAction        `json:"-"`
	Summary          PlanSummary               `json:"summary"`
	RequiredChecks   []string                  `json:"required_checks,omitempty"`
	AccountedByCache []string                  `json:"accounted_by_cache,omitempty"`
	Widened          bool                      `json:"widened,omitempty"`
	WidenReason      string                    `json:"widen_reason,omitempty"`
}

// CheckID formats a canonical required-check identifier ("<target>@<platform>").
func CheckID(t *Target, defaultPlatform string) string {
	if t == nil {
		return ""
	}
	p := t.Platform
	if p == "" {
		p = defaultPlatform
	}
	if p == "" {
		return t.Address
	}
	return t.Address + "@" + p
}

// PlanOptions configures target selection, centralized reuse policy checks, and
// Action CAS lookup.
type PlanOptions struct {
	// Scope is "main" or "draft:<changeset_id>".
	Scope string
	// Platform is the default execution platform (e.g. "linux/amd64").
	Platform string
	// ToolchainDigests maps canonical target address or toolchain name -> content digest.
	ToolchainDigests map[string]string
	// FileDigests maps workspace-relative file path -> FileDigest.
	FileDigests map[string]FileDigest
	// WorkspaceSnapshotDigest is an optional whole-workspace content digest bound
	// into targets with InputCompleteness == InputsWholeWorkspace.
	WorkspaceSnapshotDigest string
	// ExportHashes maps canonical target address -> computed package export hash.
	ExportHashes map[string]string
	// BaseExportHashes optionally maps canonical target address -> base commit export hash.
	BaseExportHashes map[string]string
	// ChangedPaths lists files modified relative to base (when non-empty and
	// AffectedOnly is true, selects only directly + transitively impacted targets).
	ChangedPaths []string
	// DeletedPaths lists files removed relative to base so former owners and
	// dependents are still invalidated even though the files no longer exist.
	DeletedPaths []string
	// DiffVerified reports whether a VCS/workspace provider affirmatively
	// verified workspace diffs against the base revision. When false and no
	// ChangedPaths/DeletedPaths are present, AffectedOnly widens conservatively.
	DiffVerified bool
	// BaseFileOwners maps former workspace-relative file paths from the base
	// graph to the target addresses that owned them before deletions/renames.
	BaseFileOwners map[string][]string
	// HostEnv optionally supplies the caller's host process environment so
	// allowlisted TrackedBuildEnvVars (e.g. NODE_ENV, CGO_ENABLED, RUSTFLAGS)
	// are resolved once into EffectiveEnv for both ActionKey hashing and execution.
	HostEnv map[string]string
	// ExtraEnv holds caller-supplied execution env overrides merged once into
	// each target's EffectiveEnv for both ActionKey calculation and execution.
	ExtraEnv map[string]string
	// Patterns filters selected targets (empty selects all or affected).
	Patterns []string
	// Kinds optionally restricts selected targets to specific TargetKinds.
	Kinds map[TargetKind]bool
	// AffectedOnly narrows selection to targets affected by ChangedPaths.
	AffectedOnly bool
	// DirectOnly (with AffectedOnly) restricts selection to directly touched
	// packages (plus direct compile/vet checks) for fast inner-loop feedback.
	DirectOnly bool
	// Strict enforces conservative cache eligibility and full required-check accounting.
	Strict bool
	// FilesystemIsolated reports whether actions execute inside an isolated
	// filesystem sandbox with a fresh scratch directory and blocked undeclared
	// host access, enabling strict cache reuse of runtime tests.
	FilesystemIsolated bool
	// WorkspaceRoot is the host workspace directory used alongside WorkspaceMount
	// to canonicalize workspace-local environment paths (such as GOWORK) before
	// computing ActionKeys and passing EffectiveEnv to sandboxed execution.
	WorkspaceRoot string
	// WorkspaceMount is the canonical sandbox mount path for WorkspaceRoot
	// (e.g. "/workspace") when executing inside a mount-isolated sandbox.
	WorkspaceMount string
	// IsolationPolicy names the executing backend's isolation policy identity
	// (e.g. "linux-mount-sandbox-v4" vs "external-caller-declared").
	IsolationPolicy string
	// PinnedDepsDigest binds the content digest of resolved external dependency
	// trees across every action consuming those modules (including vet, build,
	// cross-build, and test actions).
	PinnedDepsDigest string
	// PinnedDepsRequired reports whether targets in the graph consume external
	// modules requiring a content-verified PinnedDepsDigest for cache reuse.
	PinnedDepsRequired bool
	// EarlyCutoff enables public-API early cutoff when ExportHashes are provided.
	EarlyCutoff bool
	// NoCache bypasses Action CAS hits (forcing re-execution of selected targets)
	// while still allowing Cache to supply LatestPassing baselines for AffectedOnly
	// drift detection so --no-cache is never less sound than cached runs.
	NoCache bool
	// ObservedDeps optionally provides previously recorded VFS/syscall observations
	// revalidated against the current workspace snapshot, keyed by target address.
	ObservedDeps map[string]ObservedDepSnapshot
	// TraceIncomplete marks targets whose prior trace was incomplete/truncated so
	// the centralized reuse policy denies trusted reuse with an explicit reason.
	TraceIncomplete map[string]bool
	// Cache is queried to classify each target via EvaluateReuseRead and to
	// inspect LatestPassing baselines for AffectedOnly drift detection.
	Cache ActionCacheLookup
}

// ObservedDepSnapshot carries VFS-traced dependency snapshots verified against
// the current workspace tree.
type ObservedDepSnapshot struct {
	Reads           []FileDigest
	Readdirs        []DirDigest
	NegativeLookups []string
}

type latestPassingLookup interface {
	LatestPassing(scope, target string) (*ActionResult, bool)
}

// ResolveEffectiveEnv resolves tracked host build environment variables,
// target defaults, and explicit caller overrides once so planning ActionKeys
// and command execution always observe the exact same tracked environment.
func ResolveEffectiveEnv(hostEnv, targetEnv, extraEnv map[string]string) map[string]string {
	out := FilterTrackedBuildEnv(hostEnv, targetEnv)
	for k, v := range extraEnv {
		if v == "" {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// MergeEffectiveEnv merges target defaults and explicit overrides without host variables.
func MergeEffectiveEnv(targetEnv, extraEnv map[string]string) map[string]string {
	return ResolveEffectiveEnv(nil, targetEnv, extraEnv)
}

// PlanBuild resolves target selection, computes canonical ActionKeys in
// topological order (applying transitive early-cutoff export surface hashing
// on compile/vet edges while hashing full transitive runtime content digests
// on test/build targets), detects unverified-diff and env/mode/HEAD/gitignore
// drift in AffectedOnly mode, looks up verified ActionResult CAS hits, and
// schedules misses into parallel dependency waves.
func PlanBuild(g *Graph, opts PlanOptions) (*PlanResult, error) {
	if g == nil {
		return nil, fmt.Errorf("nil build graph")
	}
	order, err := g.TopoSort()
	if err != nil {
		return nil, err
	}
	scope := opts.Scope
	if scope == "" {
		scope = "main"
	}

	// Validate every explicit selector individually against eligible target kinds
	// BEFORE affected-file narrowing so mistyped selectors or kind mismatches
	// never hide behind a valid sibling selector or return a silent 0-target pass.
	candidates := make(map[string]bool)
	if len(opts.Patterns) == 0 {
		for _, t := range order {
			if !t.AlwaysInclude && len(opts.Kinds) > 0 && !opts.Kinds[t.Kind] {
				continue
			}
			candidates[t.Address] = true
		}
	} else {
		var eligibleKinds string
		if len(opts.Kinds) > 0 {
			ks := make([]string, 0, len(opts.Kinds))
			for k := range opts.Kinds {
				ks = append(ks, string(k))
			}
			sort.Strings(ks)
			eligibleKinds = strings.Join(ks, ", ")
		}
		for _, pat := range opts.Patterns {
			matched := g.SelectTargets([]string{pat})
			if len(matched) == 0 {
				return nil, fmt.Errorf("no build targets matched selector %q", pat)
			}
			kindMatched := 0
			for _, t := range matched {
				if !t.AlwaysInclude && len(opts.Kinds) > 0 && !opts.Kinds[t.Kind] {
					continue
				}
				candidates[t.Address] = true
				kindMatched++
			}
			if kindMatched == 0 {
				return nil, fmt.Errorf("selector %q matched %d target(s), but none with eligible kind (%s)", pat, len(matched), eligibleKinds)
			}
		}
	}

	plan := &PlanResult{
		ByAddr: make(map[string]*PlannedAction, len(order)),
	}
	plan.Summary.Total = len(order)
	for _, t := range order {
		if candidates[t.Address] {
			plan.RequiredChecks = append(plan.RequiredChecks, CheckID(t, opts.Platform))
		}
	}
	sort.Strings(plan.RequiredChecks)

	// Analyze changed/deleted paths up front for BOTH affected and full runs so
	// files touching targets outside t.Inputs always invalidate Action CAS hits.
	touched, unaccountedByAddr, widenedByFiles, widenReasonByFiles, unaccountedWidened := g.analyzeChangedPaths(
		opts.ChangedPaths, opts.DeletedPaths, opts.BaseFileOwners,
	)

	// Determine requested roots + closure.
	selected := make(map[string]bool, len(candidates))
	touchedScopeSet := make(map[string]bool)
	if opts.AffectedOnly {
		widened := widenedByFiles
		widenReason := widenReasonByFiles
		if !widened && !opts.DiffVerified && len(opts.ChangedPaths) == 0 && len(opts.DeletedPaths) == 0 {
			widened = true
			widenReason = "workspace diff unverified (no VCS metadata)"
		}
		if widened {
			plan.Widened = true
			plan.WidenReason = widenReason
			for addr := range candidates {
				selected[addr] = true
			}
		} else if len(touched) > 0 {
			for _, addr := range touched {
				touchedScopeSet[addr] = true
				if candidates[addr] {
					selected[addr] = true
				}
			}
			for _, rdep := range g.TransitiveRDeps(touched...) {
				touchedScopeSet[rdep] = true
			}
			if opts.DirectOnly {
				// Include direct compile/vet rdeps (cheap early-cutoff check) while
				// keeping unit tests focused on the directly edited package(s).
				for _, addr := range touched {
					for _, rdep := range g.DirectRDeps(addr) {
						if t := g.Targets[rdep]; t != nil && (t.Kind == KindCompile || t.Kind == KindVet) && candidates[rdep] {
							selected[rdep] = true
						}
					}
				}
			} else {
				for rdep := range touchedScopeSet {
					if candidates[rdep] {
						selected[rdep] = true
					}
				}
			}
		}
		for _, t := range order {
			if t.AlwaysInclude && candidates[t.Address] {
				selected[t.Address] = true
			}
		}
	} else {
		for addr := range candidates {
			selected[addr] = true
		}
	}

	// Compute keys for all selected targets + deps. In AffectedOnly mode when
	// not yet widened, also compute keys for all candidate targets + deps so
	// env/mode/symlink/gitignore/HEAD drift outside VCS diffs is caught.
	needed := make(map[string]bool, len(candidates))
	planSeed := selected
	if opts.AffectedOnly && !plan.Widened {
		planSeed = candidates
	}
	for addr := range planSeed {
		needed[addr] = true
		for _, dep := range g.TransitiveDeps(addr) {
			needed[dep] = true
		}
	}

	changedSet := make(map[string]bool, len(opts.ChangedPaths)+len(opts.DeletedPaths))
	for _, p := range opts.ChangedPaths {
		if norm := normalizeRelPath(p); norm != "" {
			changedSet[norm] = true
		}
	}
	for _, p := range opts.DeletedPaths {
		if norm := normalizeRelPath(p); norm != "" {
			changedSet[norm] = true
		}
	}

	// Pass 1: Compute canonical ActionKeys, transitive ExportSurfaceHashes,
	// RuntimeDigests, and touchedUpstream closure in topological order.
	touchedUpstream := make(map[string]bool, len(order))
	directTouchedByAddr := make(map[string][]string, len(order))
	metaByAddr := make(map[string]*PlannedAction, len(needed))

	for _, t := range order {
		if !needed[t.Address] {
			continue
		}

		// Compute transitive ExportSurfaceHash (and matching BaseExportSurfaceHash)
		// by folding direct compile dependencies' effective export hashes into t's
		// own export hash so A -> B -> C invalidates A whenever C's API changes.
		ownExport := opts.ExportHashes[t.Address]
		ownBaseExport := opts.BaseExportHashes[t.Address]
		var depExports map[string]string
		var depBaseExports map[string]string
		canTransitiveExport := ownExport != ""
		canTransitiveBase := ownBaseExport != ""
		anyDepExportChanged := false
		if len(t.Deps) > 0 {
			depExports = make(map[string]string, len(t.Deps))
			depBaseExports = make(map[string]string, len(t.Deps))
			for _, depAddr := range t.Deps {
				depPlan := metaByAddr[depAddr]
				if depPlan == nil {
					continue
				}
				if depPlan.ExportSurfaceHash == "" {
					canTransitiveExport = false
				} else {
					depExports[depAddr] = depPlan.ExportSurfaceHash
				}
				if depPlan.BaseExportSurfaceHash == "" {
					canTransitiveBase = false
				} else {
					depBaseExports[depAddr] = depPlan.BaseExportSurfaceHash
				}
				if depPlan.ExportSurfaceChanged {
					anyDepExportChanged = true
				}
			}
		}
		exportHash := ""
		if canTransitiveExport {
			exportHash = CombineTransitiveExportHash(ownExport, depExports)
		}
		baseExportHash := ""
		if canTransitiveBase {
			baseExportHash = CombineTransitiveExportHash(ownBaseExport, depBaseExports)
		}
		exportChanged := exportHash == "" || (baseExportHash != "" && exportHash != baseExportHash) || (baseExportHash == "" && anyDepExportChanged)

		platform := t.Platform
		if platform == "" {
			platform = opts.Platform
		}
		tcDigest := opts.ToolchainDigests[t.Address]
		if tcDigest == "" {
			tcDigest = opts.ToolchainDigests[t.Toolchain]
		}
		if tcDigest == "" {
			tcDigest = t.Toolchain
		}
		effEnv := ResolveEffectiveEnv(opts.HostEnv, t.Env, opts.ExtraEnv)
		if opts.WorkspaceRoot != "" && opts.WorkspaceMount != "" {
			effEnv = CanonicalizeEnvForMount(effEnv, opts.WorkspaceRoot, opts.WorkspaceMount)
		}

		// Collect input file digests for this target.
		inputFiles := make([]FileDigest, 0, len(t.Inputs))
		var touchedInputs []string
		for _, p := range t.Inputs {
			if changedSet[p] {
				touchedInputs = append(touchedInputs, p)
			}
			if fd, ok := opts.FileDigests[p]; ok {
				inputFiles = append(inputFiles, fd)
			} else {
				inputFiles = append(inputFiles, FileDigest{Path: p, SHA256: "missing"})
			}
		}
		directTouchedByAddr[t.Address] = touchedInputs

		var unaccountedPaths []string
		if len(unaccountedByAddr[t.Address]) > 0 {
			unaccountedPaths = append(unaccountedPaths, unaccountedByAddr[t.Address]...)
		}
		if len(unaccountedWidened) > 0 {
			unaccountedPaths = append(unaccountedPaths, unaccountedWidened...)
		}
		unaccountedChange := len(unaccountedPaths) > 0

		// Compute dependency edge digests.
		depDigests := make(map[string]string, len(t.Deps)+len(t.RuntimeDeps))
		runtimeDepDigests := make(map[string]string, len(t.Deps)+len(t.RuntimeDeps))
		impactedSet := make(map[string]bool)

		useEarlyCutoff := opts.EarlyCutoff && t.EarlyCutoff && (t.Kind == KindCompile || t.Kind == KindVet)

		for _, depAddr := range t.Deps {
			depPlan := metaByAddr[depAddr]
			if depPlan == nil {
				continue
			}
			if touchedUpstream[depAddr] {
				impactedSet[depAddr] = true
			}
			if depPlan.UnaccountedChange {
				unaccountedChange = true
			}
			runtimeDepDigests[depAddr] = "runtime:" + depPlan.RuntimeDigest
			if useEarlyCutoff && depPlan.ExportSurfaceHash != "" && !depPlan.UnaccountedChange {
				depDigests[depAddr] = "export:" + depPlan.ExportSurfaceHash
			} else {
				depDigests[depAddr] = "action:" + depPlan.ActionKey
			}
		}
		for _, depAddr := range t.RuntimeDeps {
			depPlan := metaByAddr[depAddr]
			if depPlan == nil {
				continue
			}
			if touchedUpstream[depAddr] {
				impactedSet[depAddr] = true
			}
			if depPlan.UnaccountedChange {
				unaccountedChange = true
			}
			rd := depPlan.RuntimeDigest
			if rd == "" {
				rd = depPlan.ActionKey
			}
			runtimeDepDigests[depAddr] = "runtime:" + rd
			depDigests[depAddr] = "runtime:" + rd
		}
		// For runtime-executing targets (KindTest, KindBuild), include the full
		// transitive upstream compile closure using content-exact RuntimeDigests so
		// plugins cannot accidentally drop transitive runtime invalidations.
		if t.Kind == KindTest || t.Kind == KindBuild {
			for _, depAddr := range g.TransitiveDeps(t.Address) {
				depPlan := metaByAddr[depAddr]
				if depPlan == nil {
					continue
				}
				if depPlan.UnaccountedChange {
					unaccountedChange = true
				}
				if _, exists := depDigests[depAddr]; !exists {
					rd := depPlan.RuntimeDigest
					if rd == "" {
						rd = depPlan.ActionKey
					}
					depDigests[depAddr] = "runtime:" + rd
					runtimeDepDigests[depAddr] = "runtime:" + rd
					if touchedUpstream[depAddr] {
						impactedSet[depAddr] = true
					}
				}
			}
		}
		impactedBy := make([]string, 0, len(impactedSet))
		for depAddr := range impactedSet {
			impactedBy = append(impactedBy, depAddr)
		}
		sort.Strings(impactedBy)

		if len(touchedInputs) > 0 || len(impactedBy) > 0 || unaccountedChange {
			touchedUpstream[t.Address] = true
		}

		keyIn := ActionKeyInputs{
			Account:         g.Account,
			Target:          t.Address,
			Kind:            t.Kind,
			Platform:        platform,
			ToolchainDigest: tcDigest,
			Command:         append([]string(nil), t.Command...),
			Env:             effEnv,
			InputFiles:      inputFiles,
			DepDigests:      depDigests,
		}
		comp := t.EffectiveInputCompleteness()
		if comp == InputsWholeWorkspace || (comp == InputsToolchainAndTraced && opts.Strict) {
			keyIn.WorkspaceSnapshotDigest = opts.WorkspaceSnapshotDigest
		}
		if (comp == InputsWholeWorkspace || comp == InputsToolchainAndTraced) && opts.FilesystemIsolated && opts.IsolationPolicy != "" {
			keyIn.IsolationPolicy = opts.IsolationPolicy
		}
		if opts.PinnedDepsDigest != "" {
			keyIn.PinnedDepsDigest = opts.PinnedDepsDigest
		}
		if obs, ok := opts.ObservedDeps[t.Address]; ok && t.TraceVFS {
			keyIn.ObservedReads = obs.Reads
			keyIn.ObservedReaddirs = obs.Readdirs
			keyIn.ObservedNegativeLookups = obs.NegativeLookups
		}
		actionKey := ComputeActionKey(keyIn)

		// Content-exact RuntimeDigest ignores early cutoff so downstream runtime
		// targets always observe transitive implementation changes.
		rtKeyIn := keyIn
		rtKeyIn.DepDigests = runtimeDepDigests
		runtimeDigest := ComputeActionKey(rtKeyIn)

		metaByAddr[t.Address] = &PlannedAction{
			Target:                t,
			ActionKey:             actionKey,
			RuntimeDigest:         runtimeDigest,
			EffectiveEnv:          effEnv,
			KeyInputs:             keyIn,
			ImpactedBy:            impactedBy,
			ExportSurfaceHash:     exportHash,
			BaseExportSurfaceHash: baseExportHash,
			ExportSurfaceChanged:  exportChanged,
			UnaccountedChange:     unaccountedChange,
			UnaccountedPaths:      unaccountedPaths,
		}
	}

	pinnedDepsRequired := opts.PinnedDepsRequired || g.PinnedDepsRequired
	evalReuse := func(pa *PlannedAction, honorNoCache bool) (*ActionResult, ReuseDecision) {
		var cached *ActionResult
		if opts.Cache != nil && pa != nil && pa.Target != nil {
			if c, ok := opts.Cache.Lookup(scope, pa.ActionKey); ok {
				cached = c
			}
		}
		_, hasObs := opts.ObservedDeps[pa.Target.Address]
		traceInc := opts.TraceIncomplete[pa.Target.Address]
		dec := EvaluateReuseRead(ReuseReadRequest{
			RequestedScope:          scope,
			Strict:                  opts.Strict,
			NoCache:                 honorNoCache && opts.NoCache,
			FilesystemIsolated:      opts.FilesystemIsolated,
			IsolationPolicy:         opts.IsolationPolicy,
			Target:                  pa.Target,
			ActionKey:               pa.ActionKey,
			KeyInputs:               pa.KeyInputs,
			UnaccountedChange:       pa.UnaccountedChange,
			UnaccountedPaths:        pa.UnaccountedPaths,
			TraceVerified:           hasObs && !traceInc,
			TraceIncomplete:         traceInc,
			WorkspaceSnapshotDigest: pa.KeyInputs.WorkspaceSnapshotDigest,
			PinnedDepsRequired:      pinnedDepsRequired,
			Cached:                  cached,
		})
		if !dec.Allowed {
			return nil, dec
		}
		return cached, dec
	}

	isBaselineHit := func(pa *PlannedAction) (*ActionResult, bool) {
		cached, dec := evalReuse(pa, opts.Strict)
		return cached, dec.Allowed
	}

	// Drift detection & strict required-check accounting for AffectedOnly mode:
	// ensure tracked env changes, non-exec chmod changes, symlink retargets,
	// .gitignored inputs, HEAD commits behind the engine's back, uncertain inputs,
	// or unverified cold caches never silently return 0/0 PASSED [coverage=full].
	if opts.AffectedOnly && !plan.Widened {
		var drifted []string
		noVCSDiff := len(opts.ChangedPaths) == 0 && len(opts.DeletedPaths) == 0
		if noVCSDiff {
			for _, t := range order {
				if !candidates[t.Address] || selected[t.Address] {
					continue
				}
				pa := metaByAddr[t.Address]
				if pa == nil {
					continue
				}
				if opts.Cache != nil {
					if _, hit := isBaselineHit(pa); !hit {
						drifted = append(drifted, t.Address)
					}
				} else if opts.Strict || opts.NoCache {
					drifted = append(drifted, t.Address)
				}
			}
			if len(drifted) > 0 {
				plan.Widened = true
				plan.WidenReason = "unverified or drifted inputs, env, or HEAD detected with no VCS diff"
			}
		} else if latestLookup, ok := opts.Cache.(latestPassingLookup); ok {
			hasDrifted := false
			hasUnverifiedCold := false
			for _, t := range order {
				if selected[t.Address] || touchedScopeSet[t.Address] {
					continue
				}
				pa := metaByAddr[t.Address]
				if pa == nil {
					continue
				}
				if prev, hasPrev := latestLookup.LatestPassing(scope, t.Address); hasPrev && prev != nil {
					if opts.Strict && candidates[t.Address] {
						if _, hit := isBaselineHit(pa); !hit {
							drifted = append(drifted, t.Address)
							hasUnverifiedCold = true
						}
						continue
					}
					driftedDirect := prev.KeyInputs == nil && pa.ActionKey != prev.ActionKey
					if prev.KeyInputs != nil {
						driftedDirect = directKeyInputsChanged(*prev.KeyInputs, pa.KeyInputs)
					}
					if driftedDirect {
						if _, hit := isBaselineHit(pa); !hit {
							drifted = append(drifted, t.Address)
							hasDrifted = true
						}
					}
				} else if opts.Strict && candidates[t.Address] {
					if _, hit := isBaselineHit(pa); !hit {
						drifted = append(drifted, t.Address)
						hasUnverifiedCold = true
					}
				}
			}
			if len(drifted) > 0 {
				plan.Widened = true
				if hasDrifted {
					plan.WidenReason = "drifted inputs, env, or HEAD detected outside VCS diff"
				} else if hasUnverifiedCold {
					plan.WidenReason = "unverified required checks need strict baseline verification"
				}
			}
		} else if opts.Strict {
			for _, t := range order {
				if !candidates[t.Address] || selected[t.Address] || touchedScopeSet[t.Address] {
					continue
				}
				pa := metaByAddr[t.Address]
				if pa == nil {
					continue
				}
				if _, hit := isBaselineHit(pa); !hit {
					drifted = append(drifted, t.Address)
				}
			}
			if len(drifted) > 0 {
				plan.Widened = true
				plan.WidenReason = "unverified required checks need strict baseline verification"
			}
		}
		if len(drifted) > 0 {
			for _, addr := range drifted {
				if candidates[addr] {
					selected[addr] = true
				}
			}
			for _, rdep := range g.TransitiveRDeps(drifted...) {
				if candidates[rdep] {
					selected[rdep] = true
				}
			}
		}
	}

	// Account for unselected required checks that are already satisfied by a
	// verified (non-speculative) full-result cache baseline (or widen in Strict mode).
	for _, t := range order {
		if !candidates[t.Address] || selected[t.Address] {
			continue
		}
		pa := metaByAddr[t.Address]
		if pa == nil {
			continue
		}
		cached, dec := evalReuse(pa, opts.Strict)
		if dec.Allowed && !dec.Speculative && cached != nil {
			plan.AccountedByCache = append(plan.AccountedByCache, CheckID(t, opts.Platform))
		} else if opts.Strict {
			selected[t.Address] = true
			if !plan.Widened {
				plan.Widened = true
				plan.WidenReason = "unverified required checks require execution in strict mode"
			}
		}
	}
	sort.Strings(plan.AccountedByCache)

	// Narrow final needed set to selected targets + their transitive deps so
	// plan.Summary.Skipped reflects only unselected dependency metadata.
	finalNeeded := make(map[string]bool, len(selected))
	for addr := range selected {
		finalNeeded[addr] = true
		for _, dep := range g.TransitiveDeps(addr) {
			finalNeeded[dep] = true
		}
	}

	// Pass 2: Classify cache hits, early-cutoff hits, misses, and skipped deps
	// through the centralized EvaluateReuseRead policy.
	missedUpstream := make(map[string]bool, len(order))
	for _, t := range order {
		if !finalNeeded[t.Address] {
			continue
		}
		pa := metaByAddr[t.Address]
		if pa == nil {
			continue
		}
		touchedInputs := directTouchedByAddr[t.Address]
		directInputTouched := len(touchedInputs) > 0

		var chain []string
		if plan.Widened {
			chain = append(chain, "widened: "+plan.WidenReason)
		}
		if len(touchedInputs) > 0 {
			chain = append(chain, "modified: "+touchedInputs[0])
		}
		if len(pa.UnaccountedPaths) > 0 {
			chain = append(chain, "unaccounted: "+pa.UnaccountedPaths[0])
		}
		for _, imp := range pa.ImpactedBy {
			chain = append(chain, "upstream: "+imp)
		}
		pa.DecisionChain = chain

		if !selected[t.Address] {
			pa.Status = StatusSkipped
			pa.Reason = "not selected (dependency metadata only)"
			if candidates[t.Address] {
				cached, dec := evalReuse(pa, true)
				pa.ReuseDecision = dec
				if dec.Allowed && !dec.Speculative && cached != nil {
					pa.CachedResult = cached
					pa.Reason = "unselected required check accounted by cache (" + dec.Code + ")"
					plan.AccountedByCache = append(plan.AccountedByCache, CheckID(t, opts.Platform))
				}
			}
			if directInputTouched || len(pa.ImpactedBy) > 0 || pa.UnaccountedChange {
				missedUpstream[t.Address] = true
			}
			plan.ByAddr[t.Address] = pa
			plan.Summary.Skipped++
			continue
		}

		plan.Summary.Selected++

		useEarlyCutoff := opts.EarlyCutoff && t.EarlyCutoff && (t.Kind == KindCompile || t.Kind == KindVet)
		upstreamHadInternalMiss := false
		if useEarlyCutoff {
			for _, depAddr := range t.Deps {
				depPlan := plan.ByAddr[depAddr]
				if depPlan == nil {
					continue
				}
				if depPlan.ExportSurfaceHash != "" && missedUpstream[depAddr] && !depPlan.ExportSurfaceChanged {
					upstreamHadInternalMiss = true
					break
				}
			}
		}

		cached, dec := evalReuse(pa, true)
		pa.ReuseDecision = dec
		if dec.Allowed && cached != nil {
			pa.CachedResult = cached
			if upstreamHadInternalMiss && !directInputTouched {
				pa.Status = StatusEarlyCutoff
				pa.Reason = "upstream API surface unchanged (early cutoff)"
				pa.DecisionChain = append(pa.DecisionChain, "early-cutoff: "+dec.Reason)
				plan.Summary.EarlyCutoffHits++
			} else {
				pa.Status = StatusCached
				pa.Reason = dec.Reason
				pa.DecisionChain = append(pa.DecisionChain, "cache-hit: "+dec.Reason)
				plan.Summary.Cached++
			}
			plan.Actions = append(plan.Actions, pa)
			plan.ByAddr[t.Address] = pa
			continue
		}

		pa.Status = StatusMiss
		pa.Reason = dec.Reason
		if dec.Code == "cache_miss" {
			switch {
			case directInputTouched:
				pa.Reason = "direct input changed"
			case len(pa.ImpactedBy) > 0:
				pa.Reason = "upstream dependency invalidated"
			}
		}
		if dec.Code != "" && dec.Code != "cache_miss" {
			pa.DecisionChain = append(pa.DecisionChain, "reuse-denied["+dec.Code+"]: "+dec.Reason)
		}
		missedUpstream[t.Address] = true
		plan.Summary.ToExecute++
		plan.Actions = append(plan.Actions, pa)
		plan.ByAddr[t.Address] = pa
	}

	sort.Strings(plan.AccountedByCache)
	plan.Waves = buildExecutionWaves(plan)
	return plan, nil
}

// buildExecutionWaves partitions all StatusMiss actions into topological waves
// where every action in a wave can execute concurrently.
func buildExecutionWaves(plan *PlanResult) [][]*PlannedAction {
	missSet := make(map[string]*PlannedAction)
	for _, a := range plan.Actions {
		if a.Status == StatusMiss {
			missSet[a.Target.Address] = a
		}
	}
	if len(missSet) == 0 {
		return nil
	}
	inDeg := make(map[string]int, len(missSet))
	rdeps := make(map[string][]string, len(missSet))
	for addr, a := range missSet {
		deg := 0
		for _, dep := range a.Target.AllDeps() {
			if _, ok := missSet[dep]; ok {
				deg++
				rdeps[dep] = append(rdeps[dep], addr)
			}
		}
		inDeg[addr] = deg
	}

	var cur []string
	for addr, deg := range inDeg {
		if deg == 0 {
			cur = append(cur, addr)
		}
	}
	sort.Strings(cur)

	var waves [][]*PlannedAction
	for len(cur) > 0 {
		wave := make([]*PlannedAction, 0, len(cur))
		var next []string
		for _, addr := range cur {
			wave = append(wave, missSet[addr])
			for _, depOf := range rdeps[addr] {
				inDeg[depOf]--
				if inDeg[depOf] == 0 {
					next = append(next, depOf)
				}
			}
		}
		sort.Strings(next)
		waves = append(waves, wave)
		cur = next
	}
	return waves
}

func directKeyInputsChanged(prev, curr ActionKeyInputs) bool {
	for _, d := range DiffActionKeyInputs(prev, curr) {
		if d.Category != "dep" {
			return true
		}
		earlyCutoffToggle := (strings.HasPrefix(d.OldValue, "action:") && strings.HasPrefix(d.NewValue, "export:")) ||
			(strings.HasPrefix(d.OldValue, "export:") && strings.HasPrefix(d.NewValue, "action:"))
		if !earlyCutoffToggle {
			return true
		}
	}
	return false
}
