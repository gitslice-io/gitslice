// Package engine implements the completely decoupled, language-agnostic,
// VCS-agnostic build/test/verify orchestrator. It composes four pluggable
// interfaces:
//
//   - lang.Registry       (native toolchain discovery, diagnostics, batching)
//   - workspace.Provider  (VCS/stat-cache metadata + base blobs)
//   - cache.Store         (Action CAS, artifact bundles, report history)
//   - exec.Executor       (local subprocess, OS-traced execution, or remote runner)
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/diag"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/workspace"
)

// Engine wires pluggable language, workspace, cache, and execution backends.
type Engine struct {
	Registry  *lang.Registry
	Workspace workspace.Provider
	Store     cache.Store
	Executor  buildexec.Executor
}

// New constructs an Engine with safe defaults for any omitted backend.
func New(reg *lang.Registry, ws workspace.Provider, store cache.Store, executor buildexec.Executor) *Engine {
	if reg == nil {
		reg = lang.NewRegistry()
	}
	if ws == nil {
		ws = workspace.LocalFSProvider{}
	}
	if executor == nil {
		executor = &buildexec.LocalExecutor{}
	}
	return &Engine{
		Registry:  reg,
		Workspace: ws,
		Store:     store,
		Executor:  executor,
	}
}

// RunOptions configures one build, verify, or test execution.
type RunOptions struct {
	WorkspaceRoot        string
	Account              string
	Scope                string // "main" or "draft:<changeset_id>"
	Tier                 int    // 0=vet/compile/lint, 1=vet+tests, 2=full DAG+binaries
	AffectedOnly         bool
	Strict               bool // Disable heuristic skipping/narrowing; enforce conservative transitive verification.
	TraceDeps            bool // Enable live OS dependency tracing (file reads, readdirs, ENOENT probes) for supported targets.
	FilesystemIsolated   bool // True when actions execute inside an isolated sandbox with fresh scratch and blocked undeclared host access.
	EnforceSliceBoundary bool // Fail closed if declared target inputs escape WorkspaceRoot via symlinks (auto-enabled on native slices).
	Patterns             []string
	Kinds                []graph.TargetKind
	ChangedPaths         []string
	Concurrency          int
	EarlyCutoff          bool
	NoCache              bool
	Languages            []string
	DiscoverOptions      map[string]string
	RetryFlakes          int
	KeepGoing            bool
	AuditSpec            bool
	ReachingOnly         bool
	AllReaching          bool
	FailedOnly           bool
	ListOnly             bool
	// SaveBaseOnMainClean controls whether clean main runs persist base source
	// snapshots into Store for plain directories without a VCS provider.
	SaveBaseOnMainClean bool
	// HostEnv optionally supplies the caller's host process environment. When
	// nil, Engine captures os.Environ() once per run so planning ActionKeys and
	// isolated command execution observe the exact same tracked host variables.
	HostEnv  map[string]string
	ExtraEnv map[string]string
}

// PhaseTimings captures per-phase wall-clock breakdown in milliseconds.
type PhaseTimings struct {
	DiscoverMs int64 `json:"discover_ms"`
	SnapshotMs int64 `json:"snapshot_ms"`
	PlanMs     int64 `json:"plan_ms"`
	ExecMs     int64 `json:"exec_ms"`
	TotalMs    int64 `json:"total_ms"`
}

// SelfProfile exposes internal build-system telemetry.
type SelfProfile struct {
	StatCacheHits   int `json:"stat_cache_hits"`
	HashedFiles     int `json:"hashed_files"`
	ExportCacheHits int `json:"export_cache_hits"`
	ExportParsed    int `json:"export_parsed"`
}

// ReachingStats records optional per-test telemetry fields for schema compatibility.
type ReachingStats struct {
	PackagesAnalyzed      int `json:"packages_analyzed,omitempty"`
	TestsTotal            int `json:"tests_total,omitempty"`
	TestsExecuted         int `json:"tests_executed,omitempty"`
	TestsCached           int `json:"tests_cached,omitempty"`
	TestsProvenEquivalent int `json:"tests_proven_equivalent,omitempty"`
	TestsSkipped          int `json:"tests_skipped,omitempty"`
	TestsUnverified       int `json:"tests_unverified,omitempty"`
	CommentCutoffs        int `json:"comment_cutoffs,omitempty"`
}

// RunSettings captures the effective invocation parameters of a run so `--last`
// replays report the saved run's actual settings rather than the replay flags.
type RunSettings struct {
	Workspace          string `json:"workspace,omitempty"`
	Account            string `json:"account,omitempty"`
	Scope              string `json:"scope,omitempty"`
	Tier               int    `json:"tier"`
	AffectedOnly       bool   `json:"affected_only"`
	Strict             bool   `json:"strict"`
	TraceDeps          bool   `json:"trace_deps,omitempty"`
	FilesystemIsolated bool   `json:"filesystem_isolated,omitempty"`
	IsolationPolicy    string `json:"isolation_policy,omitempty"`
	EarlyCutoff        bool   `json:"early_cutoff"`
	ReachingOnly       bool   `json:"reaching_only"`
}

// RunResult bundles the structured BuildReport, plan, and telemetry.
type RunResult struct {
	Settings     *RunSettings      `json:"settings,omitempty"`
	Report       diag.BuildReport  `json:"report"`
	Timings      PhaseTimings      `json:"timings"`
	Profile      SelfProfile       `json:"profile,omitempty"`
	Reaching     ReachingStats     `json:"reaching,omitempty"`
	ChangedPaths []string          `json:"changed_paths,omitempty"`
	Plan         *graph.PlanResult `json:"-"`
	Graph        *graph.Graph      `json:"-"`
}

func canonicalWorkspaceID(workspaceRoot string) string {
	ws := strings.TrimSpace(workspaceRoot)
	if ws == "" {
		return ""
	}
	if abs, err := filepath.Abs(ws); err == nil {
		ws = abs
	}
	if realPath, err := filepath.EvalSymlinks(ws); err == nil {
		ws = realPath
	}
	return filepath.Clean(ws)
}

// LoadLastReport decodes the most recent cached RunResult for workspaceRoot and scope.
func (e *Engine) LoadLastReport(workspaceRoot, scope string) (*RunResult, bool) {
	if e == nil || e.Store == nil {
		return nil, false
	}
	raw, ok := e.Store.LoadLastReport(canonicalWorkspaceID(workspaceRoot), scope)
	if !ok {
		return nil, false
	}
	var res RunResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, false
	}
	return &res, true
}

// RunBuild discovers the workspace polyglot DAG, snapshots files with early-cutoff
// surface hashes, resolves Action CAS hits, executes cache misses in parallel
// topological waves (with optional definition-level reaching tests), parses
// structured diagnostics, and produces a BuildAttestation.
func (e *Engine) RunBuild(ctx context.Context, opts RunOptions) (*RunResult, error) {
	tTotal := time.Now()
	if strings.TrimSpace(opts.WorkspaceRoot) == "" {
		return nil, fmt.Errorf("workspace root is required")
	}
	account := strings.TrimSpace(opts.Account)
	if account == "" {
		account = "local"
	}
	scope := strings.TrimSpace(opts.Scope)
	if scope == "" {
		scope = "main"
	}
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = runtime.GOMAXPROCS(0)
		if concurrency < 2 {
			concurrency = 2
		}
	}
	hostEnv := opts.HostEnv
	if hostEnv == nil {
		hostEnv = graph.ParseEnviron(os.Environ())
	}
	extraEnv := sanitizeExtraEnvForFullVerification(opts.ExtraEnv)
	opts.ExtraEnv = extraEnv

	if opts.FailedOnly && e.Store != nil {
		if prev, ok := e.LoadLastReport(opts.WorkspaceRoot, scope); ok {
			var failed []string
			for _, h := range prev.Report.ActionHandles {
				if h.ExitCode != 0 || h.Status == "failed" {
					failed = append(failed, h.Target)
				}
			}
			if len(failed) > 0 {
				opts.Patterns = failed
				opts.AffectedOnly = false
			}
		}
	}

	// 1. Discover polyglot target graph through registered LanguagePlugins.
	t0 := time.Now()
	discoverOpts := make(map[string]string, len(opts.DiscoverOptions)+2)
	for k, v := range opts.DiscoverOptions {
		discoverOpts[k] = v
	}
	if opts.TraceDeps {
		discoverOpts["trace_deps"] = "true"
	}
	if discoverOpts["cache_dir"] == "" && e.Store != nil {
		if root := strings.TrimSpace(e.Store.Stats().Root); root != "" && root != ":memory:" {
			discoverOpts["cache_dir"] = root
		}
	}
	discoverEnv := graph.ResolveEffectiveEnv(hostEnv, nil, extraEnv)
	g, err := e.Registry.DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: opts.WorkspaceRoot,
		Account:       account,
		Languages:     opts.Languages,
		Options:       discoverOpts,
		Env:           discoverEnv,
	})
	if err != nil {
		return nil, fmt.Errorf("discover build graph: %w", err)
	}
	discoverMs := time.Since(t0).Milliseconds()

	// 2. Capture fast stat-cached file digests and (when sandboxed) materialize
	// an immutable, timestamp-normalized input tree (excluding .gs/.git) BEFORE
	// planning so planning and sandbox execution consume the exact same bytes.
	t1 := time.Now()
	effectiveIsolated := false
	effectiveIsolationPolicy := ""
	isIsolationReporter := false
	requiresMaterialized := false
	if rep, ok := e.Executor.(buildexec.IsolationReporter); ok {
		isIsolationReporter = true
		effectiveIsolated = rep.FilesystemIsolated()
		effectiveIsolationPolicy = rep.IsolationPolicy()
		requiresMaterialized = rep.RequiresMaterializedTree()
	} else if opts.FilesystemIsolated {
		effectiveIsolated = true
		effectiveIsolationPolicy = buildexec.IsolationPolicyExternalCaller
	}

	snap, err := workspace.CaptureSnapshot(opts.WorkspaceRoot, g, e.Store, e.Workspace)
	if err != nil {
		return nil, fmt.Errorf("capture workspace snapshot: %w", err)
	}

	materializedDir := ""
	materializedModCacheDir := ""
	pinnedDepsDigest := ""
	workspaceMount := ""
	var stagingErr error
	if requiresMaterialized && !opts.ListOnly {
		workspaceMount = buildexec.SandboxWorkspaceMount
		if g.PinnedDepsError != "" {
			stagingErr = &workspace.StagingError{
				Stage: "pinned_deps",
				Path:  g.PinnedDepRoot,
				Err:   errors.New(g.PinnedDepsError),
			}
			effectiveIsolated = false
			effectiveIsolationPolicy = ""
		} else if effectiveIsolated {
			staged, sErr := workspace.StageSandboxInputs(
				opts.WorkspaceRoot,
				buildexec.SandboxWorkspaceMount,
				buildexec.SandboxModCacheMount,
				g.PinnedDepRoot,
				g.PinnedDepDirs,
				g.PinnedDepFiles,
			)
			if sErr != nil {
				stagingErr = sErr
				effectiveIsolated = false
				effectiveIsolationPolicy = ""
			} else {
				defer staged.Cleanup()
				materializedDir = staged.WorkspaceTree.Dir
				materializedModCacheDir = staged.ModCacheTree.Dir
				pinnedDepsDigest = staged.PinnedDepsDigest
				snap.WorkspaceSnapshotDigest = staged.WorkspaceSnapshotDigest
				for rel, fd := range staged.FileDigests {
					snap.FileDigests[rel] = fd
				}
			}
		} else {
			// SandboxExecutor with strict isolation withheld (e.g. GoCacheDir or
			// ExtraReadOnlyPaths): still stage resolved pinned deps so offline Go
			// builds see /gomodcache instead of failing with GOPROXY=off.
			modTree, modErr := workspace.MaterializePinnedDepsTree(g.PinnedDepRoot, g.PinnedDepDirs, g.PinnedDepFiles)
			if modErr != nil {
				stagingErr = modErr
			} else {
				defer modTree.Cleanup()
				materializedModCacheDir = modTree.Dir
				pinnedDepsDigest = modTree.WorkspaceSnapshotDigest
			}
		}
	} else if len(g.PinnedDepDirs) > 0 || len(g.PinnedDepFiles) > 0 {
		// Non-sandboxed / list-only runs still bind PinnedDepsDigest for external
		// modules so static actions (vet/build) invalidate when module contents change.
		if digest, derr := workspace.ComputePinnedDepsDigest(g.PinnedDepRoot, g.PinnedDepDirs, g.PinnedDepFiles); derr == nil {
			pinnedDepsDigest = digest
		}
	}
	snapshotRoot := opts.WorkspaceRoot
	if materializedDir != "" {
		snapshotRoot = materializedDir
	}

	changedPaths := snap.ChangedPaths
	deletedSet := make(map[string]bool, len(snap.DeletedPaths))
	for _, p := range snap.DeletedPaths {
		deletedSet[p] = true
	}
	if len(opts.ChangedPaths) > 0 {
		changedPaths = make([]string, 0, len(opts.ChangedPaths))
		for _, raw := range opts.ChangedPaths {
			rel := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(raw), "./"))
			if rel == "" {
				continue
			}
			changedPaths = append(changedPaths, rel)
			abs := filepath.Join(opts.WorkspaceRoot, filepath.FromSlash(rel))
			if _, ok := snap.ChangedCurrBytes[rel]; !ok {
				if data, rerr := os.ReadFile(abs); rerr == nil {
					snap.ChangedCurrBytes[rel] = data
				} else if os.IsNotExist(rerr) {
					deletedSet[rel] = true
				}
			}
			if _, ok := snap.ChangedBaseBytes[rel]; !ok {
				if baseBytes, ok := e.Workspace.ReadBaseBlob(opts.WorkspaceRoot, rel, ""); ok {
					snap.ChangedBaseBytes[rel] = baseBytes
				} else if e.Store != nil {
					if baseBytes, ok := e.Store.LoadBaseFile(rel); ok {
						snap.ChangedBaseBytes[rel] = baseBytes
					}
				}
			}
		}
		sort.Strings(changedPaths)
	}
	deletedPaths := make([]string, 0, len(deletedSet))
	for p := range deletedSet {
		deletedPaths = append(deletedPaths, p)
	}
	sort.Strings(deletedPaths)
	snapshotMs := time.Since(t1).Milliseconds()

	// 3. Revalidate prior live OS dependency traces against the current workspace
	// snapshot, then plan the DAG through the centralized cache-reuse policy.
	t2 := time.Now()
	kindsMap := make(map[graph.TargetKind]bool)
	for _, k := range opts.Kinds {
		kindsMap[k] = true
	}
	if len(kindsMap) == 0 {
		switch opts.Tier {
		case 0:
			kindsMap[graph.KindCompile] = true
			kindsMap[graph.KindVet] = true
			kindsMap[graph.KindLint] = true
		case 1:
			kindsMap[graph.KindCompile] = true
			kindsMap[graph.KindVet] = true
			kindsMap[graph.KindTest] = true
		}
	}

	var lookup graph.ActionCacheLookup
	var baseOwners map[string][]string
	observedDeps := make(map[string]graph.ObservedDepSnapshot)
	traceIncomplete := make(map[string]bool)
	if e.Store != nil {
		baseOwners = e.Store.LoadBaseOwnership(scope)
		lookup = e.Store
		for addr, t := range g.Targets {
			if !t.TraceVFS {
				continue
			}
			prev, ok := e.Store.LatestPassing(scope, addr)
			if !ok || prev == nil {
				continue
			}
			if prev.TraceIncomplete {
				traceIncomplete[addr] = true
				continue
			}
			if prev.TracePolicyVersion != graph.CurrentTracePolicyVersion {
				continue
			}
			prevObs := observedDepsToVFSTrace(prev)
			if len(prevObs.ReadPaths) == 0 && len(prevObs.ReadDirs) == 0 && len(prevObs.NegativeLookups) == 0 {
				traceIncomplete[addr] = true
				continue
			}
			curObs, snapOK := workspace.SnapshotObservedDeps(snapshotRoot, prevObs)
			if !snapOK {
				traceIncomplete[addr] = true
				continue
			}
			observedDeps[addr] = curObs
		}
	}
	// Enforce slice-boundary symlink confinement on native slices (or when explicitly enabled):
	// any target whose declared inputs escape WorkspaceRoot via symlinks fails closed.
	if snap.NativeSlice || opts.EnforceSliceBoundary {
		for _, t := range g.Targets {
			if escaped := workspace.FindEscapingSymlinks(opts.WorkspaceRoot, t.Inputs); len(escaped) > 0 {
				t.InputCompleteness = graph.InputsUncertain
				t.CacheMode = graph.CacheNone
			}
		}
	}

	defaultPlatform := runtime.GOOS + "/" + runtime.GOARCH
	toolchainDigests := ResolveToolchainDigests(opts.WorkspaceRoot, g, hostEnv, opts.ExtraEnv)
	directOnly := opts.AffectedOnly && opts.Tier == 1 && !opts.Strict
	plan, err := graph.PlanBuild(g, graph.PlanOptions{
		Scope:                   scope,
		Platform:                defaultPlatform,
		ToolchainDigests:        toolchainDigests,
		FileDigests:             snap.FileDigests,
		WorkspaceSnapshotDigest: snap.WorkspaceSnapshotDigest,
		ChangedPaths:            changedPaths,
		DeletedPaths:            deletedPaths,
		DiffVerified:            snap.DiffVerified,
		BaseFileOwners:          baseOwners,
		HostEnv:                 hostEnv,
		ExtraEnv:                opts.ExtraEnv,
		Patterns:                opts.Patterns,
		Kinds:                   kindsMap,
		AffectedOnly:            opts.AffectedOnly,
		DirectOnly:              directOnly,
		Strict:                  opts.Strict,
		FilesystemIsolated:      effectiveIsolated,
		WorkspaceRoot:           opts.WorkspaceRoot,
		WorkspaceMount:          workspaceMount,
		IsolationPolicy:         effectiveIsolationPolicy,
		PinnedDepsDigest:        pinnedDepsDigest,
		PinnedDepsRequired:      g.PinnedDepsRequired,
		EarlyCutoff:             false,
		NoCache:                 opts.NoCache || stagingErr != nil,
		ObservedDeps:            observedDeps,
		TraceIncomplete:         traceIncomplete,
		Cache:                   lookup,
	})
	if err != nil {
		return nil, fmt.Errorf("plan build: %w", err)
	}
	planMs := time.Since(t2).Milliseconds()

	// 4. Execute cache-miss waves concurrently (unless --list dry-run or staging failed).
	t3 := time.Now()
	execResults := make(map[string]*graph.ActionResult, len(plan.Actions))
	diagResults := make([]diag.TargetDiagnostics, 0, len(plan.Actions))
	var allCurrTests []diag.TestCaseResult
	var allBaseTests []diag.TestCaseResult
	var fullTestsExecuted int
	var fullTestsCached int
	var resultsMu sync.Mutex

	for _, pa := range plan.Actions {
		if pa.Status == graph.StatusCached || pa.Status == graph.StatusEarlyCutoff {
			execResults[pa.Target.Address] = pa.CachedResult
			if len(pa.CachedResult.TestResultsJSON) > 0 {
				var tests []diag.TestCaseResult
				if json.Unmarshal(pa.CachedResult.TestResultsJSON, &tests) == nil {
					allCurrTests = append(allCurrTests, tests...)
					if pa.Target.Kind == graph.KindTest {
						fullTestsCached += len(tests)
					}
				}
			} else if pa.Target.Kind == graph.KindTest && pa.CachedResult.TestCount > 0 {
				fullTestsCached += pa.CachedResult.TestCount
			}
		}
	}

	failedTargets := make(map[string]bool)
	blockedTargets := make(map[string]bool)
	failedCount := 0
	executedCount := 0

	strategies := e.Registry.BatchStrategies()
	diagReg := e.Registry.Diagnostics()

	if !opts.ListOnly && stagingErr != nil {
		// Fail fast BEFORE launching any compiler/test subprocess so the caller
		// sees the exact staging problem and offending path rather than a
		// misleading downstream failure (e.g. GOPROXY=off).
		var sErr *workspace.StagingError
		stagingPath := ""
		if errors.As(stagingErr, &sErr) {
			stagingPath = sErr.Path
		}
		msg := stagingErr.Error()
		for _, pa := range plan.Actions {
			keyCopy := pa.KeyInputs
			res := &graph.ActionResult{
				SchemaVersion:          graph.ActionResultSchemaVersion,
				ActionKey:              pa.ActionKey,
				Target:                 pa.Target.Address,
				Kind:                   pa.Target.Kind,
				Scope:                  scope,
				ExitCode:               1,
				Coverage:               graph.CoveragePartial,
				Evidence:               graph.EvidenceUnverified,
				InputCompleteness:      pa.Target.EffectiveInputCompleteness(),
				FilesystemIsolated:     false,
				IsolationPolicy:        "",
				ExecutionPolicyVersion: graph.CurrentExecutionPolicyVersion,
				ReuseCode:              "sandbox_staging_failed",
				ReuseReason:            msg,
				DecisionChain:          append(append([]string(nil), pa.DecisionChain...), "staging-failed: "+msg),
				RawLog:                 msg + "\n",
				KeyInputs:              &keyCopy,
			}
			execResults[pa.Target.Address] = res
			failedTargets[pa.Target.Address] = true
			failedCount++
			diagResults = append(diagResults, diag.TargetDiagnostics{
				ActionID: cache.ActionHandle(res.ActionKey),
				Target:   pa.Target.Address,
				Failed:   true,
				Diagnostics: []diag.Diagnostic{{
					ActionID: cache.ActionHandle(res.ActionKey),
					Target:   pa.Target.Address,
					Severity: diag.SeverityError,
					Category: "sandbox_staging",
					Code:     "sandbox_staging_failed",
					Path:     stagingPath,
					Message:  msg,
				}},
			})
		}
		if len(plan.Actions) == 0 {
			failedCount = 1
			diagResults = append(diagResults, diag.TargetDiagnostics{
				Target: "//" + account,
				Failed: true,
				Diagnostics: []diag.Diagnostic{{
					Target:   "//" + account,
					Severity: diag.SeverityError,
					Category: "sandbox_staging",
					Code:     "sandbox_staging_failed",
					Path:     stagingPath,
					Message:  msg,
				}},
			})
		}
	} else if !opts.ListOnly {
		for _, wave := range planExecutionPhases(plan) {
			eligible := make([]*graph.PlannedAction, 0, len(wave))
			resultsMu.Lock()
			for _, pa := range wave {
				upstreamFailed := false
				for _, dep := range pa.Target.AllDeps() {
					if failedTargets[dep] || blockedTargets[dep] {
						upstreamFailed = true
						break
					}
				}
				if upstreamFailed && !opts.KeepGoing {
					blockedTargets[pa.Target.Address] = true
					continue
				}
				if pa.Target.Language == "go" {
					// Check the flags selected for this action. When GOFLAGS is
					// unset, Go falls back to the GOENV values resolved by discovery.
					flags := pa.EffectiveEnv["GOFLAGS"]
					if flags == "" {
						flags = pa.Target.Env["GOFLAGS"]
					}
					if badFlags := graph.FindExecutionSuppressingGoFlags(flags); len(badFlags) > 0 {
						msg := fmt.Sprintf("verification rejects execution-suppressing GOFLAGS %v", badFlags)
						keyCopy := pa.KeyInputs
						res := &graph.ActionResult{
							SchemaVersion:          graph.ActionResultSchemaVersion,
							ActionKey:              pa.ActionKey,
							Target:                 pa.Target.Address,
							Kind:                   pa.Target.Kind,
							ExitCode:               1,
							Coverage:               graph.CoveragePartial,
							Evidence:               graph.EvidenceUnverified,
							InputCompleteness:      graph.InputsUncertain,
							ExecutionPolicyVersion: graph.CurrentExecutionPolicyVersion,
							ReuseCode:              "execution_suppressed_goflags",
							ReuseReason:            msg,
							DecisionChain:          append(append([]string(nil), pa.DecisionChain...), "execution-suppressed-goflags: "+msg),
							RawLog:                 msg + "\n",
							KeyInputs:              &keyCopy,
						}
						if e.Store != nil {
							_, _ = e.Store.WriteArtifactBundle(scope, res)
						}
						execResults[pa.Target.Address] = res
						failedTargets[pa.Target.Address] = true
						failedCount++
						diagResults = append(diagResults, diag.TargetDiagnostics{
							ActionID: cache.ActionHandle(res.ActionKey),
							Target:   pa.Target.Address,
							Failed:   true,
							Diagnostics: []diag.Diagnostic{{
								ActionID: cache.ActionHandle(res.ActionKey),
								Target:   pa.Target.Address,
								Severity: diag.SeverityError,
								Category: "execution_policy",
								Code:     "execution_suppressed_goflags",
								Message:  msg,
							}},
						})
						continue
					}
				}
				eligible = append(eligible, pa)
			}
			resultsMu.Unlock()

			if len(eligible) == 0 {
				continue
			}

			units := groupWaveUnits(eligible, strategies)
			hostCPUs := runtime.GOMAXPROCS(0)
			if hostCPUs < 1 {
				hostCPUs = 1
			}
			waveConc := concurrency
			if maxBatches := hostCPUs / 2; maxBatches >= 2 && waveConc > maxBatches {
				waveConc = maxBatches
			}
			if len(units) < waveConc {
				waveConc = len(units)
			}
			if waveConc < 1 {
				waveConc = 1
			}
			batchCPUs := 0
			if waveConc > 1 {
				batchCPUs = hostCPUs / waveConc
				if batchCPUs < 1 {
					batchCPUs = 1
				}
			}

			sem := make(chan struct{}, waveConc)
			var wg sync.WaitGroup
			for _, u := range units {
				wg.Add(1)
				sem <- struct{}{}
				go func(unit waveUnit) {
					defer wg.Done()
					defer func() { <-sem }()

					var outcomes []buildexec.BatchOutcome
					if unit.strategy != nil {
						unit.batch.MaterializedWorkspaceRoot = materializedDir
						unit.batch.MaterializedModCacheRoot = materializedModCacheDir
						outcomes = unit.strategy.Execute(ctx, e.Executor, opts.WorkspaceRoot, nil, unit.batch, batchCPUs)
						if opts.RetryFlakes > 0 {
							retriesAllowed := opts.RetryFlakes
							if retriesAllowed > 2 {
								retriesAllowed = 2
							}
							for i, oc := range outcomes {
								if oc.Action.Target.Kind == graph.KindTest && oc.Result != nil && oc.Result.ExitCode != 0 {
									res, diags, tests := e.retryFailedTestAction(ctx, opts, oc.Action, materializedDir, materializedModCacheDir, retriesAllowed)
									outcomes[i] = buildexec.BatchOutcome{
										Action: oc.Action,
										Result: res,
										Diags:  diags,
										Tests:  tests,
									}
								}
							}
						}
					} else {
						for _, pa := range unit.batch.Actions {
							res, diags, tests := e.executeSingleAction(ctx, opts, pa, materializedDir, materializedModCacheDir)
							outcomes = append(outcomes, buildexec.BatchOutcome{Action: pa, Result: res, Diags: diags, Tests: tests})
						}
					}
					for _, oc := range outcomes {
						action := oc.Action
						res := oc.Result
						if res.Coverage == "" {
							res.Coverage = graph.CoverageFull
						}
						if res.Evidence == "" {
							res.Evidence = graph.EvidenceExecuted
						}
						if res.InputCompleteness == "" {
							res.InputCompleteness = action.Target.EffectiveInputCompleteness()
						}
						if !isIsolationReporter {
							res.FilesystemIsolated = effectiveIsolated
							res.IsolationPolicy = effectiveIsolationPolicy
						}
						if res.ExecutionPolicyVersion == 0 {
							res.ExecutionPolicyVersion = graph.CurrentExecutionPolicyVersion
						}
						if res.ReuseCode == "" && action.ReuseDecision.Code != "" {
							res.ReuseCode = action.ReuseDecision.Code
							res.ReuseReason = action.ReuseDecision.Reason
						}
						if len(res.DecisionChain) == 0 && len(action.DecisionChain) > 0 {
							res.DecisionChain = append([]string(nil), action.DecisionChain...)
						}
						// Capture previous passing baseline BEFORE Put so TestDelta on "main"
						// compares against the prior baseline instead of the result just stored.
						var prevBaseTests []diag.TestCaseResult
						if e.Store != nil {
							if prev, ok := e.Store.LatestPassing("main", action.Target.Address); ok && len(prev.TestResultsJSON) > 0 {
								_ = json.Unmarshal(prev.TestResultsJSON, &prevBaseTests)
							}
						}
						// Centralized cache-write reuse policy shared with planner & store.
						writeDec := graph.EvaluateReuseWrite(graph.ReuseWriteRequest{
							TargetCacheMode:    action.Target.EffectiveCacheMode(),
							InputCompleteness:  res.InputCompleteness,
							UnaccountedChange:  action.UnaccountedChange,
							TraceIncomplete:    res.TraceIncomplete,
							PinnedDepsRequired: g.PinnedDepsRequired,
							Result:             res,
						})
						if !writeDec.Allowed {
							res.DecisionChain = append(res.DecisionChain, "cache-write-denied["+writeDec.Code+"]: "+writeDec.Reason)
						}
						if e.Store != nil {
							if writeDec.Allowed {
								_ = e.Store.Put(scope, res)
								if scope == "main" && res.ExitCode == 0 && opts.SaveBaseOnMainClean {
									for _, inp := range action.Target.Inputs {
										if raw, rerr := os.ReadFile(filepath.Join(opts.WorkspaceRoot, filepath.FromSlash(inp))); rerr == nil {
											e.Store.SaveBaseFile(inp, raw)
										}
									}
								}
							} else {
								// Even when denied trusted cache reuse (e.g. failing action,
								// incomplete trace, or CacheNone), materialize the human-readable
								// intermediate artifact bundle so humans and agents can inspect it.
								_, _ = e.Store.WriteArtifactBundle(scope, res)
							}
						}

						resultsMu.Lock()
						executedCount++
						if action.Target.Kind == graph.KindTest {
							fullTestsExecuted += len(oc.Tests)
						}
						execResults[action.Target.Address] = res
						if res.ExitCode != 0 {
							failedTargets[action.Target.Address] = true
							failedCount++
						}
						diagResults = append(diagResults, diag.TargetDiagnostics{
							ActionID:    cache.ActionHandle(res.ActionKey),
							Target:      action.Target.Address,
							Failed:      res.ExitCode != 0,
							Diagnostics: oc.Diags,
							Tests:       oc.Tests,
						})
						allCurrTests = append(allCurrTests, oc.Tests...)
						if len(prevBaseTests) > 0 {
							allBaseTests = append(allBaseTests, prevBaseTests...)
						}
						resultsMu.Unlock()
					}
				}(u)
			}
			wg.Wait()
		}

		// Persist base file->target ownership on clean main runs so future file
		// deletions still map cleanly to former owners and dependents.
		if e.Store != nil && scope == "main" && failedCount == 0 &&
			(opts.SaveBaseOnMainClean || (!opts.AffectedOnly && len(opts.Patterns) == 0)) {
			_ = e.Store.SaveBaseOwnership("main", buildFileOwnershipMap(g))
		}
	}
	execMs := time.Since(t3).Milliseconds()
	totalMs := time.Since(tTotal).Milliseconds()

	// 5. Rank causal diagnostics, compute test delta, and run spec-integrity audit.
	roots, truncated := diag.RankAndDeduplicate(g, diagResults, diag.DefaultMaxRootDiagnostics)
	testDelta := diag.ComputeTestDelta(allBaseTests, allCurrTests)

	var warnings []diag.AttestationWarning
	if opts.AuditSpec {
		for _, p := range changedPaths {
			baseBytes := snap.ChangedBaseBytes[p]
			currBytes := snap.ChangedCurrBytes[p]
			if len(baseBytes) > 0 || len(currBytes) > 0 {
				warnings = append(warnings, diagReg.AuditSpecIntegrity(p, baseBytes, currBytes)...)
			}
		}
	}

	status := "passed"
	if opts.ListOnly {
		status = "planned"
	} else if failedCount > 0 {
		status = "failed"
	}
	cachedTotal := plan.Summary.Cached + plan.Summary.EarlyCutoffHits
	hitRate := 0
	if plan.Summary.Selected > 0 {
		hitRate = (cachedTotal * 100) / plan.Summary.Selected
		if hitRate > 100 {
			hitRate = 100
		}
	}

	// 6. Compute requested-check coverage accounting: every required check recorded
	// before optimization must be verified via execution or valid full cache hit;
	// otherwise it is explicitly listed in OmittedChecks and coverage is partial.
	verifiedChecks := make(map[string]bool, len(plan.RequiredChecks))
	for _, cid := range plan.AccountedByCache {
		verifiedChecks[cid] = true
	}

	handles := make([]diag.ActionHandleDigest, 0, len(plan.Actions))
	graphHasher := sha256.New()
	anyPartial := false
	anySkipped := false
	for _, pa := range plan.Actions {
		actKey := pa.ActionKey
		if res := execResults[pa.Target.Address]; res != nil && res.ActionKey != "" {
			actKey = res.ActionKey
		}
		_, _ = graphHasher.Write([]byte(pa.Target.Address))
		_, _ = graphHasher.Write([]byte{':'})
		_, _ = graphHasher.Write([]byte(actKey))
		_, _ = graphHasher.Write([]byte{0})

		st := string(pa.Status)
		var dur int64
		var ec int
		cov := string(graph.CoverageFull)
		ev := string(graph.EvidenceUnverified)
		baselineID := ""
		chain := pa.DecisionChain
		reuseCode := pa.ReuseDecision.Code
		reuseReason := pa.ReuseDecision.Reason

		if res := execResults[pa.Target.Address]; res != nil {
			dur = res.DurationMs
			ec = res.ExitCode
			if res.Coverage != "" {
				cov = string(res.Coverage)
			}
			if res.BaselineActionKey != "" {
				baselineID = cache.ActionHandle(res.BaselineActionKey)
			}
			if len(res.DecisionChain) > 0 {
				chain = res.DecisionChain
			}
			if res.ReuseCode != "" && reuseCode == "" {
				reuseCode = res.ReuseCode
				reuseReason = res.ReuseReason
			}
			switch pa.Status {
			case graph.StatusCached:
				if pa.ReuseDecision.Speculative {
					cov = string(graph.CoveragePartial)
					ev = string(graph.EvidenceUnverified)
				} else if res.Evidence == graph.EvidenceVerifiedEquivalence {
					ev = string(graph.EvidenceVerifiedEquivalence)
				} else {
					ev = string(graph.EvidenceExactCache)
				}
			case graph.StatusEarlyCutoff:
				ev = string(graph.EvidenceVerifiedEquivalence)
			case graph.StatusMiss:
				if res.Evidence != "" {
					ev = string(res.Evidence)
				} else {
					ev = string(graph.EvidenceExecuted)
				}
				if ec == 0 {
					st = "passed"
				} else {
					st = "failed"
				}
			}
			if cov == string(graph.CoverageFull) && ev != string(graph.EvidenceUnverified) {
				verifiedChecks[graph.CheckID(pa.Target, defaultPlatform)] = true
			}
		} else {
			cov = string(graph.CoverageSkipped)
			ev = string(graph.EvidenceUnverified)
			if !opts.ListOnly {
				anySkipped = true
			}
		}
		if cov == string(graph.CoveragePartial) {
			anyPartial = true
		}

		handle := cache.ActionHandle(actKey)
		artifactDir := ""
		if e.Store != nil {
			if d, ok := e.Store.ArtifactDir(scope, handle); ok {
				artifactDir = d
			}
		}

		handles = append(handles, diag.ActionHandleDigest{
			ActionID:         handle,
			Target:           pa.Target.Address,
			Status:           st,
			Coverage:         cov,
			Evidence:         ev,
			ReuseCode:        reuseCode,
			ReuseReason:      reuseReason,
			ArtifactDir:      artifactDir,
			BaselineActionID: baselineID,
			DecisionChain:    chain,
			DurationMs:       dur,
			ExitCode:         ec,
		})
	}

	var omittedChecks []string
	verifiedCheckCount := 0
	for _, cid := range plan.RequiredChecks {
		if verifiedChecks[cid] {
			verifiedCheckCount++
		} else {
			omittedChecks = append(omittedChecks, cid)
		}
	}

	overallCoverage := string(graph.CoverageFull)
	if opts.ListOnly {
		overallCoverage = string(graph.CoverageSkipped)
	} else if anyPartial || anySkipped || len(omittedChecks) > 0 {
		overallCoverage = string(graph.CoveragePartial)
	}

	report := diag.BuildReport{
		Summary: diag.BuildSummary{
			Status:          status,
			Coverage:        overallCoverage,
			RequiredChecks:  len(plan.RequiredChecks),
			VerifiedChecks:  verifiedCheckCount,
			OmittedChecks:   omittedChecks,
			TargetsTotal:    plan.Summary.Total,
			TargetsSelected: plan.Summary.Selected,
			TargetsCached:   plan.Summary.Cached,
			EarlyCutoffHits: plan.Summary.EarlyCutoffHits,
			TargetsExecuted: executedCount,
			TargetsFailed:   failedCount,
			TestsExecuted:   fullTestsExecuted,
			TestsCached:     fullTestsCached,
			WidenedReason:   plan.WidenReason,
			DurationMs:      totalMs,
			CacheHitRatePct: hitRate,
		},
		RootDiagnostics:     roots,
		TruncatedErrorCount: truncated,
		TestDelta:           testDelta,
		Attestation: &diag.BuildAttestation{
			Scope:             scope,
			ActionGraphDigest: "sha256:" + hex.EncodeToString(graphHasher.Sum(nil)),
			VerifiedActions:   verifiedCheckCount,
			CachedActions:     plan.Summary.Cached,
			EarlyCutoffHits:   plan.Summary.EarlyCutoffHits,
			Warnings:          warnings,
			Status:            status,
		},
		ActionHandles: handles,
	}

	result := &RunResult{
		Settings: &RunSettings{
			Workspace:          opts.WorkspaceRoot,
			Account:            account,
			Scope:              scope,
			Tier:               opts.Tier,
			AffectedOnly:       opts.AffectedOnly,
			Strict:             opts.Strict,
			TraceDeps:          opts.TraceDeps,
			FilesystemIsolated: effectiveIsolated,
			IsolationPolicy:    effectiveIsolationPolicy,
			EarlyCutoff:        false,
			ReachingOnly:       false,
		},
		Report: report,
		Timings: PhaseTimings{
			DiscoverMs: discoverMs,
			SnapshotMs: snapshotMs,
			PlanMs:     planMs,
			ExecMs:     execMs,
			TotalMs:    totalMs,
		},
		Profile: SelfProfile{
			StatCacheHits: snap.StatCacheHits,
			HashedFiles:   snap.HashedFiles,
		},
		ChangedPaths: changedPaths,
		Plan:         plan,
		Graph:        g,
	}
	if e.Store != nil && !opts.ListOnly {
		if raw, err := json.Marshal(result); err == nil {
			_ = e.Store.SaveLastReport(canonicalWorkspaceID(opts.WorkspaceRoot), scope, raw)
		}
	}
	return result, nil
}

func observedDepsToVFSTrace(res *graph.ActionResult) workspace.VFSTraceObservation {
	var obs workspace.VFSTraceObservation
	if res == nil {
		return obs
	}
	for _, r := range res.ObservedReads {
		if r.Path != "" {
			obs.ReadPaths = append(obs.ReadPaths, r.Path)
		}
	}
	for _, d := range res.ObservedReaddirs {
		if d.Dir != "" {
			obs.ReadDirs = append(obs.ReadDirs, d.Dir)
		}
	}
	for _, neg := range res.ObservedNegativeLookups {
		p := strings.TrimPrefix(strings.TrimPrefix(neg, "absent:"), "present:")
		if p != "" {
			obs.NegativeLookups = append(obs.NegativeLookups, p)
		}
	}
	obs.Truncated = res.TraceIncomplete
	return obs
}

func buildFileOwnershipMap(g *graph.Graph) map[string][]string {
	owners := make(map[string]map[string]bool)
	for addr, t := range g.Targets {
		for _, inp := range t.Inputs {
			if owners[inp] == nil {
				owners[inp] = make(map[string]bool)
			}
			owners[inp][addr] = true
		}
	}
	out := make(map[string][]string, len(owners))
	for p, set := range owners {
		list := make([]string, 0, len(set))
		for addr := range set {
			list = append(list, addr)
		}
		sort.Strings(list)
		out[p] = list
	}
	return out
}

func (e *Engine) executeSingleAction(
	ctx context.Context,
	opts RunOptions,
	pa *graph.PlannedAction,
	materializedDir string,
	materializedModCacheDir string,
) (*graph.ActionResult, []diag.Diagnostic, []diag.TestCaseResult) {
	maxAttempts := 1
	if pa.Target.Kind == graph.KindTest && opts.RetryFlakes > 0 {
		maxAttempts += opts.RetryFlakes
		if maxAttempts > 3 {
			maxAttempts = 3
		}
	}
	return e.executeActionAttempts(ctx, opts, pa, materializedDir, materializedModCacheDir, maxAttempts, 0)
}

func (e *Engine) retryFailedTestAction(
	ctx context.Context,
	opts RunOptions,
	pa *graph.PlannedAction,
	materializedDir string,
	materializedModCacheDir string,
	retriesAllowed int,
) (*graph.ActionResult, []diag.Diagnostic, []diag.TestCaseResult) {
	if retriesAllowed < 1 {
		retriesAllowed = 1
	}
	return e.executeActionAttempts(ctx, opts, pa, materializedDir, materializedModCacheDir, retriesAllowed, 1)
}

func (e *Engine) executeActionAttempts(
	ctx context.Context,
	opts RunOptions,
	pa *graph.PlannedAction,
	materializedDir string,
	materializedModCacheDir string,
	maxAttempts int,
	initialRetryOffset int,
) (*graph.ActionResult, []diag.Diagnostic, []diag.TestCaseResult) {
	t := pa.Target
	var (
		exitCode    int
		rawOut      string
		durationMs  int64
		diags       []diag.Diagnostic
		tests       []diag.TestCaseResult
		retries     int
		traceRes    *buildexec.TraceResult
		cmdIsolated bool
		cmdPolicy   string
	)

	workDir := opts.WorkspaceRoot
	if t.ModuleDir != "" {
		workDir = filepath.Join(opts.WorkspaceRoot, filepath.FromSlash(t.ModuleDir))
	}
	effEnv := pa.EffectiveEnv
	if effEnv == nil {
		effEnv = graph.MergeEffectiveEnv(t.Env, opts.ExtraEnv)
	}

	diagReg := e.Registry.Diagnostics()
	var lastSandboxDiag *buildexec.SandboxSeedStatus
	for attempt := 0; attempt < maxAttempts; attempt++ {
		retries = initialRetryOffset + attempt
		start := time.Now()
		cmdRes := e.Executor.Run(ctx, buildexec.CommandRequest{
			WorkDir:                   workDir,
			WorkspaceRoot:             opts.WorkspaceRoot,
			MaterializedWorkspaceRoot: materializedDir,
			MaterializedModCacheRoot:  materializedModCacheDir,
			Argv:                      t.Command,
			TargetEnv:                 effEnv,
			ExtraEnv:                  explicitUnsetEnv(t.Env, opts.ExtraEnv),
			IsolateEnv:                t.EffectiveCacheMode() == graph.CacheStrict,
			TraceDeps:                 t.TraceVFS,
		})
		exitCode = cmdRes.ExitCode
		rawOut = cmdRes.Output
		traceRes = cmdRes.Trace
		cmdIsolated = cmdRes.FilesystemIsolated
		cmdPolicy = cmdRes.IsolationPolicy
		lastSandboxDiag = cmdRes.SandboxDiag
		durationMs = time.Since(start).Milliseconds()
		diags, tests = diagReg.ParseOutput(t.Address, t.Dir, t.DiagnosticsFormat, rawOut)
		if exitCode == 0 {
			if retries > 0 {
				for i := range tests {
					if tests[i].Outcome == "pass" {
						tests[i].Outcome = "flaky"
					}
				}
			}
			break
		}
	}

	coverage := graph.CoverageFull
	evidence := graph.EvidenceExecuted
	if exitCode == 0 && t.Language == "go" && t.Kind == graph.KindTest && t.DiagnosticsFormat == "go-test-json" {
		if ok, reason := diag.ValidateGoTestExecutionEvidence(t.PackagePath, rawOut, tests); !ok {
			exitCode = 1
			coverage = graph.CoveragePartial
			evidence = graph.EvidenceUnverified
			diags = append(diags, diag.Diagnostic{
				Severity: diag.SeverityError,
				Target:   t.Address,
				Category: "test",
				Code:     "go_test_evidence_missing",
				Message:  reason,
			})
		}
	}

	diagBytes, _ := json.Marshal(diags)
	testBytes, _ := json.Marshal(tests)
	failedTests := 0
	for _, tc := range tests {
		if tc.Outcome == "fail" {
			failedTests++
		}
	}

	keyCopy := pa.KeyInputs
	actKey := pa.ActionKey
	chain := append([]string(nil), pa.DecisionChain...)
	if lastSandboxDiag != nil {
		chain = append(chain, lastSandboxDiag.Summary())
	}
	completeness := t.EffectiveInputCompleteness()
	var obsReads []graph.FileDigest
	var obsReaddirs []graph.DirDigest
	var obsNegs []string
	traceInc := false
	traceReason := ""
	tracePolicyVersion := 0

	snapshotRoot := opts.WorkspaceRoot
	if materializedDir != "" {
		snapshotRoot = materializedDir
	}

	if t.TraceVFS {
		if traceRes == nil || traceRes.Incomplete || traceRes.Truncated {
			traceInc = true
			completeness = graph.InputsUncertain
			reason := "no live OS trace returned"
			if traceRes != nil && traceRes.Reason != "" {
				reason = traceRes.Reason
			}
			traceReason = reason
			chain = append(chain, "trace-incomplete: "+reason)
		} else {
			obs := workspace.VFSTraceObservation{
				ReadPaths:       traceRes.ReadPaths,
				ReadDirs:        traceRes.ReadDirs,
				NegativeLookups: traceRes.NegativeLookups,
				Truncated:       traceRes.Truncated,
			}
			obsSnap, ok := workspace.SnapshotObservedDeps(snapshotRoot, obs)
			if !ok || (len(obsSnap.Reads) == 0 && len(obsSnap.Readdirs) == 0 && len(obsSnap.NegativeLookups) == 0) {
				traceInc = true
				completeness = graph.InputsUncertain
				traceReason = "failed to snapshot observed workspace deps"
				chain = append(chain, "trace-incomplete: "+traceReason)
			} else {
				obsReads = obsSnap.Reads
				obsReaddirs = obsSnap.Readdirs
				obsNegs = obsSnap.NegativeLookups
				keyCopy.ObservedReads = obsReads
				keyCopy.ObservedReaddirs = obsReaddirs
				keyCopy.ObservedNegativeLookups = obsNegs
				actKey = graph.ComputeActionKey(keyCopy)
				pa.ActionKey = actKey
				pa.KeyInputs = keyCopy
				completeness = graph.InputsToolchainAndTraced
				tracePolicyVersion = graph.CurrentTracePolicyVersion
				chain = append(chain, fmt.Sprintf("trace-captured[v%d]: %d reads, %d readdirs, %d negative lookups", tracePolicyVersion, len(obsReads), len(obsReaddirs), len(obsNegs)))
			}
		}
	}

	res := &graph.ActionResult{
		SchemaVersion:           graph.ActionResultSchemaVersion,
		ActionKey:               actKey,
		Target:                  t.Address,
		Kind:                    t.Kind,
		ExitCode:                exitCode,
		DurationMs:              durationMs,
		Coverage:                coverage,
		Evidence:                evidence,
		InputCompleteness:       completeness,
		FilesystemIsolated:      cmdIsolated,
		IsolationPolicy:         cmdPolicy,
		TracePolicyVersion:      tracePolicyVersion,
		TraceIncomplete:         traceInc,
		TraceReason:             traceReason,
		ReuseCode:               pa.ReuseDecision.Code,
		ReuseReason:             pa.ReuseDecision.Reason,
		DecisionChain:           chain,
		ExportSurfaceHash:       pa.ExportSurfaceHash,
		DiagnosticsJSON:         diagBytes,
		TestResultsJSON:         testBytes,
		TestCount:               len(tests),
		FailedTestCount:         failedTests,
		RawLog:                  truncateLog(rawOut, 64*1024),
		ObservedReads:           obsReads,
		ObservedReaddirs:        obsReaddirs,
		ObservedNegativeLookups: obsNegs,
		FlakyRetries:            retries,
		Provenance:              "local",
		KeyInputs:               &keyCopy,
	}
	return res, diags, tests
}

// ExplainResult describes an action's diagnostics, verification provenance,
// centralized reuse policy reason, live trace observations, artifact bundle path,
// decision chain, raw log, and input diffs.
type ExplainResult struct {
	Handle                  string                     `json:"action_id"`
	ActionKey               string                     `json:"action_key"`
	Target                  string                     `json:"target"`
	Scope                   string                     `json:"scope"`
	ExitCode                int                        `json:"exit_code"`
	DurationMs              int64                      `json:"duration_ms"`
	Coverage                graph.VerificationCoverage `json:"coverage,omitempty"`
	Evidence                graph.VerificationEvidence `json:"evidence,omitempty"`
	InputCompleteness       graph.InputCompleteness    `json:"input_completeness,omitempty"`
	TracePolicyVersion      int                        `json:"trace_policy_version,omitempty"`
	TraceIncomplete         bool                       `json:"trace_incomplete,omitempty"`
	TraceReason             string                     `json:"trace_reason,omitempty"`
	ReuseCode               string                     `json:"reuse_code,omitempty"`
	ReuseReason             string                     `json:"reuse_reason,omitempty"`
	ArtifactDir             string                     `json:"artifact_dir,omitempty"`
	Provenance              string                     `json:"provenance,omitempty"`
	BaselineActionID        string                     `json:"baseline_action_id,omitempty"`
	BaselineActionKey       string                     `json:"baseline_action_key,omitempty"`
	DecisionChain           []string                   `json:"decision_chain,omitempty"`
	RawLog                  string                     `json:"raw_log,omitempty"`
	Diagnostics             []diag.Diagnostic          `json:"diagnostics,omitempty"`
	InputDiffs              []graph.InputDiff          `json:"input_diffs,omitempty"`
	ObservedReads           []graph.FileDigest         `json:"observed_reads,omitempty"`
	ObservedReaddirs        []graph.DirDigest          `json:"observed_readdirs,omitempty"`
	ObservedNegativeLookups []string                   `json:"observed_negative_lookups,omitempty"`
}

// ExplainAction retrieves one cached ActionResult by handle, ActionKey, or
// target address and optionally diffs its inputs against the latest passing
// baseline in "main".
func (e *Engine) ExplainAction(scope, ref string, diffInputs bool) (*ExplainResult, error) {
	if e == nil || e.Store == nil {
		return nil, fmt.Errorf("action store unavailable")
	}
	res, ok := e.Store.LookupByHandleOrKey(scope, ref)
	if !ok {
		if artDir, hasArt := e.Store.ArtifactDir(scope, ref); hasArt {
			if artExplain, aerr := loadExplainFromArtifactDir(artDir); aerr == nil {
				return artExplain, nil
			}
		}
		return nil, fmt.Errorf("action %q not found in scope %q", ref, scope)
	}
	baselineID := ""
	if res.BaselineActionKey != "" {
		baselineID = cache.ActionHandle(res.BaselineActionKey)
	}
	handle := cache.ActionHandle(res.ActionKey)
	artifactDir, _ := e.Store.ArtifactDir(scope, handle)
	if artifactDir == "" {
		artifactDir, _ = e.Store.ArtifactDir(scope, res.Target)
	}
	out := &ExplainResult{
		Handle:                  handle,
		ActionKey:               res.ActionKey,
		Target:                  res.Target,
		Scope:                   res.Scope,
		ExitCode:                res.ExitCode,
		DurationMs:              res.DurationMs,
		Coverage:                res.Coverage,
		Evidence:                res.Evidence,
		InputCompleteness:       res.InputCompleteness,
		TracePolicyVersion:      res.TracePolicyVersion,
		TraceIncomplete:         res.TraceIncomplete,
		TraceReason:             res.TraceReason,
		ReuseCode:               res.ReuseCode,
		ReuseReason:             res.ReuseReason,
		ArtifactDir:             artifactDir,
		Provenance:              res.Provenance,
		BaselineActionID:        baselineID,
		BaselineActionKey:       res.BaselineActionKey,
		DecisionChain:           append([]string(nil), res.DecisionChain...),
		RawLog:                  res.RawLog,
		ObservedReads:           res.ObservedReads,
		ObservedReaddirs:        res.ObservedReaddirs,
		ObservedNegativeLookups: res.ObservedNegativeLookups,
	}
	if len(res.DiagnosticsJSON) > 0 {
		_ = json.Unmarshal(res.DiagnosticsJSON, &out.Diagnostics)
	}
	if diffInputs && res.KeyInputs != nil {
		if prev, ok := e.Store.LatestPassing("main", res.Target); ok && prev.KeyInputs != nil {
			out.InputDiffs = graph.DiffActionKeyInputs(*prev.KeyInputs, *res.KeyInputs)
		}
	}
	return out, nil
}

func loadExplainFromArtifactDir(artDir string) (*ExplainResult, error) {
	metaBytes, err := os.ReadFile(filepath.Join(artDir, "action.json"))
	if err != nil {
		return nil, err
	}
	var meta cache.ArtifactActionMetadata
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return nil, err
	}
	baselineID := ""
	if meta.BaselineActionKey != "" {
		baselineID = cache.ActionHandle(meta.BaselineActionKey)
	}
	out := &ExplainResult{
		Handle:            meta.ActionHandle,
		ActionKey:         meta.ActionKey,
		Target:            meta.Target,
		Scope:             meta.Scope,
		ExitCode:          meta.ExitCode,
		DurationMs:        meta.DurationMs,
		Coverage:          meta.Coverage,
		Evidence:          meta.Evidence,
		InputCompleteness: meta.InputCompleteness,
		TraceIncomplete:   meta.TraceIncomplete,
		ReuseCode:         meta.ReuseCode,
		ReuseReason:       meta.ReuseReason,
		ArtifactDir:       artDir,
		Provenance:        meta.Provenance,
		BaselineActionID:  baselineID,
		BaselineActionKey: meta.BaselineActionKey,
	}
	if rawLog, err := os.ReadFile(filepath.Join(artDir, "output.log")); err == nil {
		out.RawLog = string(rawLog)
	}
	if diagBytes, err := os.ReadFile(filepath.Join(artDir, "diagnostics.json")); err == nil {
		_ = json.Unmarshal(diagBytes, &out.Diagnostics)
	}
	if traceBytes, err := os.ReadFile(filepath.Join(artDir, "trace.json")); err == nil {
		var tr cache.ArtifactTraceRecord
		if json.Unmarshal(traceBytes, &tr) == nil {
			out.ObservedReads = tr.ObservedReads
			out.ObservedReaddirs = tr.ObservedReaddirs
			out.ObservedNegativeLookups = tr.ObservedNegativeLookups
			if tr.TracePolicyVersion != 0 {
				out.TracePolicyVersion = tr.TracePolicyVersion
			}
			if tr.TraceIncomplete {
				out.TraceIncomplete = true
			}
			if tr.TraceReason != "" {
				out.TraceReason = tr.TraceReason
			}
		}
	}
	return out, nil
}

func truncateLog(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[len(s)-maxBytes:]
}

func explicitUnsetEnv(targetEnv, extraEnv map[string]string) map[string]string {
	var unset map[string]string
	for k, v := range targetEnv {
		if v == "" {
			if ev, overridden := extraEnv[k]; !overridden || ev == "" {
				if unset == nil {
					unset = make(map[string]string)
				}
				unset[k] = ""
			}
		}
	}
	for k, v := range extraEnv {
		if v == "" {
			if unset == nil {
				unset = make(map[string]string)
			}
			unset[k] = ""
		}
	}
	return unset
}

// sanitizeExtraEnvForFullVerification strips Go test-subset selection flags
// (-run, -skip, -short, -fuzz, -list and their -test.* variants) from caller
// ExtraEnv["GOFLAGS"] using Go's exact cmd/internal/quoted parser/serializer
// so full/strict verification cannot silently report coverage=full for a
// filtered subset of tests while preserving quotes, apostrophes, backslashes,
// and trailing spaces in remaining flags verbatim.
func sanitizeExtraEnvForFullVerification(extraEnv map[string]string) map[string]string {
	if len(extraEnv) == 0 {
		return extraEnv
	}
	raw, ok := extraEnv["GOFLAGS"]
	if !ok || strings.TrimSpace(raw) == "" {
		return extraEnv
	}
	cleaned, stripped := graph.StripGoTestFilterFlags(raw)
	if len(stripped) == 0 {
		return extraEnv
	}
	cp := make(map[string]string, len(extraEnv))
	for k, v := range extraEnv {
		cp[k] = v
	}
	if cleaned == "" {
		delete(cp, "GOFLAGS")
	} else {
		cp["GOFLAGS"] = cleaned
	}
	return cp
}
