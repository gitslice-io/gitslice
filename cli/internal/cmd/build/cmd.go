package build

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/all"
	buildws "gitslice.io/gitslice/build/workspace"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/buildadapter"
	"gitslice.io/gitslice/cli/internal/workspace"
	clientcache "gitslice.io/gitslice/client/cache"
)

// Deps supplies shared CLI cache-root resolution without importing sibling cmd packages.
type Deps struct {
	ObjectCacheRoot func() string
}

// RunOutput is the machine-readable schema output for `gs build`, `gs verify`, and `gs test`.
type RunOutput struct {
	Workspace          string               `json:"workspace"`
	Scope              string               `json:"scope"`
	Tier               int                  `json:"tier"`
	AffectedOnly       bool                 `json:"affected_only"`
	Strict             bool                 `json:"strict,omitempty"`
	TraceDeps          bool                 `json:"trace_deps,omitempty"`
	FilesystemIsolated bool                 `json:"filesystem_isolated,omitempty"`
	EarlyCutoff        bool                 `json:"early_cutoff"`
	ReachingOnly       bool                 `json:"reaching_only,omitempty"`
	ChangedPaths       []string             `json:"changed_paths,omitempty"`
	Timings            engine.PhaseTimings  `json:"timings"`
	Profile            engine.SelfProfile   `json:"profile,omitempty"`
	Reaching           engine.ReachingStats `json:"reaching,omitempty"`
	Report             diag.BuildReport     `json:"report"`
}

// GraphNodeOutput summarizes one planned node in `gs build graph`.
type GraphNodeOutput struct {
	Address           string                  `json:"address"`
	Language          string                  `json:"language"`
	Kind              graph.TargetKind        `json:"kind"`
	Status            graph.ActionStatus      `json:"status"`
	ActionKey         string                  `json:"action_key"`
	InputCompleteness graph.InputCompleteness `json:"input_completeness,omitempty"`
	ReuseCode         string                  `json:"reuse_code,omitempty"`
	ReuseReason       string                  `json:"reuse_reason,omitempty"`
	EarlyCutoff       bool                    `json:"early_cutoff,omitempty"`
	Deps              []string                `json:"deps,omitempty"`
	Reason            string                  `json:"reason,omitempty"`
	DecisionChain     []string                `json:"decision_chain,omitempty"`
}

// GraphOutput is the machine-readable output for `gs build graph`.
type GraphOutput struct {
	Workspace      string            `json:"workspace"`
	Account        string            `json:"account"`
	Scope          string            `json:"scope"`
	ChangedPaths   []string          `json:"changed_paths,omitempty"`
	WidenedReason  string            `json:"widened_reason,omitempty"`
	RequiredChecks []string          `json:"required_checks,omitempty"`
	Summary        graph.PlanSummary `json:"summary"`
	Targets        []GraphNodeOutput `json:"targets"`
}

// ArtifactsOutput is the machine-readable output for `gs build artifacts`.
type ArtifactsOutput struct {
	Ref          string   `json:"ref"`
	Scope        string   `json:"scope"`
	ArtifactDir  string   `json:"artifact_dir"`
	Files        []string `json:"files"`
	SelectedFile string   `json:"selected_file"`
	Content      string   `json:"content"`
}

// gitsliceStripEnv lists ambient CLI/test-DB env vars scrubbed before spawning child build/test actions.
var gitsliceStripEnv = []string{
	"GITSLICE_TEST_DATABASE_URL",
	"GITSLICE_TEST_MYSQL_URL",
	"GS_DISABLE_SELF_UPDATE",
	"GS_NO_UPDATE_CHECK",
	"GS_BUILD_CACHE_DIR",
}

// NewCommands builds the top-level `gs build` (with `graph`, `explain`, `artifacts`, `stats`, `prune`),
// `gs verify`, and `gs test` commands.
func NewCommands(app clibase.App, opts *clibase.Options, deps Deps) []*cobra.Command {
	return []*cobra.Command{
		newBuildCommand(app, opts, deps),
		newVerifyCommand(app, opts, deps),
		newTestCommand(app, opts, deps),
	}
}

type commonFlags struct {
	tier        int
	affected    bool
	strict      bool
	traceDeps   bool
	sandbox     bool
	earlyCutoff bool
	reaching    bool
	allReaching bool
	noCache     bool
	crossOS     bool
	auditSpec   bool
	keepGoing   bool
	failedOnly  bool
	lastReport  bool
	listOnly    bool
	selfProfile bool
	slowest     int
	jobs        int
	retryFlakes int
	scope       string
	cacheDir    string
	langs       []string
	changed     []string
}

func bindCommonFlags(cmd *cobra.Command, f *commonFlags, defaultTier int, defaultAffected, defaultReaching bool) {
	cmd.Flags().IntVar(&f.tier, "tier", defaultTier, "verification tier: 0 (vet/compile/lint), 1 (vet + tests), 2 (full DAG + binaries)")
	cmd.Flags().BoolVar(&f.affected, "affected", defaultAffected, "narrow selection to targets affected by workspace changes")
	cmd.Flags().BoolVar(&f.strict, "strict", false, "enforce conservative full-coverage verification across all required checks")
	cmd.Flags().BoolVar(&f.traceDeps, "trace-deps", false, "enable live OS dependency tracing (file reads, directory listings, ENOENT probes) for supported test targets")
	cmd.Flags().BoolVar(&f.sandbox, "sandbox", false, "execute actions inside a kernel-isolated read-only Linux sandbox (auto-enabled for --strict when supported)")
	cmd.Flags().BoolVar(&f.earlyCutoff, "early-cutoff", false, "legacy compatibility flag (native toolchain orchestration uses exact input/trace caching)")
	cmd.Flags().BoolVar(&f.reaching, "reaching", defaultReaching, "legacy compatibility flag (native toolchain orchestration executes full package test targets)")
	cmd.Flags().BoolVar(&f.allReaching, "all-reaching", false, "legacy compatibility flag")
	cmd.Flags().BoolVar(&f.noCache, "no-cache", false, "bypass Action CAS lookups and re-execute selected targets")
	cmd.Flags().BoolVar(&f.crossOS, "cross-os", false, "include darwin/arm64 and windows/arm64 cross-compile targets")
	cmd.Flags().BoolVar(&f.auditSpec, "audit-spec", true, "run spec-integrity audit for deleted tests, skips, and suppressions")
	cmd.Flags().BoolVar(&f.keepGoing, "keep-going", false, "continue executing independent targets after a failure")
	cmd.Flags().BoolVar(&f.failedOnly, "failed", false, "re-run only targets that failed in the previous run")
	cmd.Flags().BoolVar(&f.lastReport, "last", false, "print the cached report from the previous run without executing")
	cmd.Flags().BoolVar(&f.listOnly, "list", false, "list planned targets and cache status without executing")
	cmd.Flags().BoolVar(&f.selfProfile, "self-profile", false, "print detailed build-system phase and cache telemetry")
	cmd.Flags().IntVar(&f.slowest, "slowest", 0, "print the N slowest targets in the run")
	cmd.Flags().IntVarP(&f.jobs, "jobs", "j", 0, "maximum concurrent build actions (default: CPU count)")
	cmd.Flags().IntVar(&f.retryFlakes, "retry-flakes", 0, "automatic retry count for failing test targets (0-2)")
	cmd.Flags().StringVar(&f.scope, "scope", "", "action cache scope (main or draft:<changeset-id>; defaults from active workspace)")
	cmd.Flags().StringVar(&f.cacheDir, "cache-dir", "", "override local Action CAS directory")
	cmd.Flags().StringSliceVar(&f.langs, "lang", nil, "restrict auto-discovered ecosystems (go, rust, ts, python, jvm, cc, csharp, swift, blood, zig, proto)")
	cmd.Flags().StringSliceVar(&f.changed, "changed", nil, "explicit workspace-relative changed file paths (overrides .gs diff detection)")
}

func newBuildCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var f commonFlags
	cmd := &cobra.Command{
		Use:   "build [targets...]",
		Short: "Orchestrate native language toolchains using Gitslice's Action CAS and readable artifact bundles",
		Long: "Auto-discover polyglot targets through native toolchains (Go via `go list`, plus Rust, TypeScript/JS, Python, Java/Kotlin, C/C++, C#, Swift, Blood, Zig, Protobuf), " +
			"evaluate cache reuse through a centralized soundness policy (whole-workspace snapshot or live OS dependency tracing), materialize human-readable intermediate artifact bundles, " +
			"and emit causally ranked diagnostics with explicit required-check coverage accounting.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBuildExec(cmd, app, *opts, deps, f, args, nil)
		},
	}
	bindCommonFlags(cmd, &f, 2, false, false)
	clibase.WithSchemaOutput[RunOutput](cmd)

	// gs build graph
	var gf commonFlags
	graphCmd := &cobra.Command{
		Use:   "graph [targets...]",
		Short: "Inspect the auto-discovered polyglot build DAG and Action CAS hit plan",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBuildGraph(app, *opts, deps, gf, args)
		},
	}
	bindCommonFlags(graphCmd, &gf, 2, false, false)
	clibase.WithSchemaOutput[GraphOutput](graphCmd)
	cmd.AddCommand(graphCmd)

	// gs build explain
	var (
		explainScope    string
		explainCacheDir string
		explainLogs     bool
		explainDiff     bool
	)
	explainCmd := &cobra.Command{
		Use:   "explain <action-id|target>",
		Short: "Inspect diagnostics, verification decision chain, raw logs, and ActionKey input diffs for a cached action",
		Args:  clibase.ExactArgs(1, "gs build explain <action-id|target>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			wsRoot, _, scope := resolveWorkspaceContext(app, explainScope)
			cacheDir := resolveActionCacheDir(app, deps, wsRoot, explainCacheDir)
			store, err := cache.OpenDiskStore(cacheDir)
			if err != nil {
				return err
			}
			eng := engine.New(all.DefaultRegistry(), nil, store, nil)
			res, err := eng.ExplainAction(scope, args[0], explainDiff)
			if err != nil {
				return clibase.UserError("action_not_found", err.Error(), "Run gs build or gs verify first, or pass an action_id handle from the JSON report.")
			}
			if !explainLogs {
				res.RawLog = ""
			}
			return clibase.WriteSchemaOutput[engine.ExplainResult](app.Stdout(), *opts, *res, func() error {
				fmt.Fprintf(app.Stdout(), "%s  %s  exit=%d  %dms  scope=%s\n", res.Handle, res.Target, res.ExitCode, res.DurationMs, res.Scope)
				fmt.Fprintf(app.Stdout(), "action_key: %s\n", res.ActionKey)
				if res.Coverage != "" || res.Evidence != "" || res.Provenance != "" {
					fmt.Fprintf(app.Stdout(), "coverage: %s  evidence: %s  provenance: %s\n", res.Coverage, res.Evidence, res.Provenance)
				}
				if res.InputCompleteness != "" || res.TraceIncomplete {
					fmt.Fprintf(app.Stdout(), "inputs: %s  trace_incomplete=%v\n", res.InputCompleteness, res.TraceIncomplete)
				}
				if res.ReuseCode != "" || res.ReuseReason != "" {
					fmt.Fprintf(app.Stdout(), "reuse: %s (%s)\n", res.ReuseCode, res.ReuseReason)
				}
				if res.ArtifactDir != "" {
					fmt.Fprintf(app.Stdout(), "artifacts: %s\n", res.ArtifactDir)
				}
				if res.BaselineActionID != "" {
					fmt.Fprintf(app.Stdout(), "baseline: %s (%s)\n", res.BaselineActionID, res.BaselineActionKey)
				}
				if len(res.ObservedReads) > 0 || len(res.ObservedReaddirs) > 0 || len(res.ObservedNegativeLookups) > 0 {
					fmt.Fprintf(app.Stdout(), "observed trace: %d reads, %d readdirs, %d negative lookups\n",
						len(res.ObservedReads), len(res.ObservedReaddirs), len(res.ObservedNegativeLookups))
				}
				if len(res.DecisionChain) > 0 {
					fmt.Fprintln(app.Stdout(), "decision chain:")
					for _, step := range res.DecisionChain {
						fmt.Fprintf(app.Stdout(), "  - %s\n", step)
					}
				}
				if len(res.InputDiffs) > 0 {
					fmt.Fprintln(app.Stdout(), "input diffs vs last passing main:")
					for _, d := range res.InputDiffs {
						fmt.Fprintf(app.Stdout(), "  [%s] %s: %s -> %s\n", d.Category, d.Key, shortVal(d.OldValue), shortVal(d.NewValue))
					}
				}
				for _, d := range res.Diagnostics {
					loc := d.Path
					if d.StartLine > 0 {
						loc = fmt.Sprintf("%s:%d", loc, d.StartLine)
					}
					if loc != "" {
						fmt.Fprintf(app.Stdout(), "  %s: %s\n", loc, d.Message)
					} else {
						fmt.Fprintf(app.Stdout(), "  %s\n", d.Message)
					}
				}
				if explainLogs && res.RawLog != "" {
					fmt.Fprintln(app.Stdout(), "--- raw log ---")
					fmt.Fprintln(app.Stdout(), res.RawLog)
				}
				return nil
			})
		},
	}
	explainCmd.Flags().StringVar(&explainScope, "scope", "", "action cache scope")
	explainCmd.Flags().StringVar(&explainCacheDir, "cache-dir", "", "override local Action CAS directory")
	explainCmd.Flags().BoolVar(&explainLogs, "logs", false, "include raw stdout/stderr log output")
	explainCmd.Flags().BoolVar(&explainDiff, "diff-inputs", true, "diff ActionKey inputs against last passing main build")
	clibase.WithSchemaOutput[engine.ExplainResult](explainCmd)
	cmd.AddCommand(explainCmd)

	// gs build artifacts
	var (
		artScope    string
		artCacheDir string
		artFile     string
	)
	artifactsCmd := &cobra.Command{
		Use:   "artifacts <action-id|target>",
		Short: "Inspect the human-readable intermediate artifact bundle (SUMMARY.md, output.log, inputs.json, trace.json) for an action",
		Args:  clibase.ExactArgs(1, "gs build artifacts <action-id|target>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			wsRoot, _, scope := resolveWorkspaceContext(app, artScope)
			cacheDir := resolveActionCacheDir(app, deps, wsRoot, artCacheDir)
			store, err := cache.OpenDiskStore(cacheDir)
			if err != nil {
				return err
			}
			dir, ok := store.ArtifactDir(scope, args[0])
			if !ok {
				return clibase.UserError("artifacts_not_found", fmt.Sprintf("artifact bundle for %q not found in scope %q", args[0], scope), "Run gs build, gs verify, or gs test first, or pass an action_id handle or target address.")
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			var files []string
			for _, e := range entries {
				if !e.IsDir() {
					files = append(files, e.Name())
				}
			}
			sort.Strings(files)
			selected := strings.TrimSpace(artFile)
			if selected == "" {
				selected = "SUMMARY.md"
			}
			// Guard against path traversal in --file.
			if filepath.Base(selected) != selected || strings.ContainsAny(selected, `/\`) {
				return clibase.UserError("invalid_artifact_file", fmt.Sprintf("invalid artifact filename %q", selected), "Pass a single filename from the bundle such as SUMMARY.md, output.log, inputs.json, trace.json, diagnostics.json, tests.json, or action.json.")
			}
			raw, err := os.ReadFile(filepath.Join(dir, selected))
			if err != nil {
				return clibase.UserError("artifact_file_not_found", fmt.Sprintf("file %q not found in bundle %s", selected, dir), "Available files: "+strings.Join(files, ", "))
			}
			out := ArtifactsOutput{
				Ref:          args[0],
				Scope:        scope,
				ArtifactDir:  dir,
				Files:        files,
				SelectedFile: selected,
				Content:      string(raw),
			}
			return clibase.WriteSchemaOutput[ArtifactsOutput](app.Stdout(), *opts, out, func() error {
				fmt.Fprintf(app.Stdout(), "artifact_dir: %s\nfiles: %s\n\n%s", out.ArtifactDir, strings.Join(out.Files, ", "), out.Content)
				if !strings.HasSuffix(out.Content, "\n") {
					fmt.Fprintln(app.Stdout())
				}
				return nil
			})
		},
	}
	artifactsCmd.Flags().StringVar(&artScope, "scope", "", "action cache scope")
	artifactsCmd.Flags().StringVar(&artCacheDir, "cache-dir", "", "override local Action CAS directory")
	artifactsCmd.Flags().StringVar(&artFile, "file", "SUMMARY.md", "bundle file to display (SUMMARY.md, output.log, action.json, inputs.json, trace.json, diagnostics.json, tests.json)")
	clibase.WithSchemaOutput[ArtifactsOutput](artifactsCmd)
	cmd.AddCommand(artifactsCmd)

	// gs build stats
	var statsCacheDir string
	statsCmd := &cobra.Command{
		Use:   "stats",
		Short: "Show local Action CAS entry count, disk usage, and memoized export hashes",
		Args:  clibase.NoArgs("gs build stats"),
		RunE: func(cmd *cobra.Command, args []string) error {
			wsRoot, _, _ := resolveWorkspaceContext(app, "")
			cacheDir := resolveActionCacheDir(app, deps, wsRoot, statsCacheDir)
			store, err := cache.OpenDiskStore(cacheDir)
			if err != nil {
				return err
			}
			st := store.Stats()
			return clibase.WriteSchemaOutput[cache.StoreStats](app.Stdout(), *opts, st, func() error {
				fmt.Fprintf(app.Stdout(), "action cache: %s\n", st.Root)
				fmt.Fprintf(app.Stdout(), "actions: %d  bytes: %d  export_hashes: %d\n", st.ActionCount, st.TotalBytes, st.ExportHashes)
				return nil
			})
		},
	}
	statsCmd.Flags().StringVar(&statsCacheDir, "cache-dir", "", "override local Action CAS directory")
	clibase.WithSchemaOutput[cache.StoreStats](statsCmd)
	cmd.AddCommand(statsCmd)

	// gs build prune (Blood-inspired 85% high-water LRU cache trimmer)
	var (
		pruneCacheDir string
		pruneMaxGB    int64
		pruneDryRun   bool
	)
	pruneCmd := &cobra.Command{
		Use:   "prune",
		Short: "Prune oldest local Action CAS entries down to 85% of the size budget",
		Args:  clibase.NoArgs("gs build prune"),
		RunE: func(cmd *cobra.Command, args []string) error {
			wsRoot, _, _ := resolveWorkspaceContext(app, "")
			cacheDir := resolveActionCacheDir(app, deps, wsRoot, pruneCacheDir)
			store, err := cache.OpenDiskStore(cacheDir)
			if err != nil {
				return err
			}
			maxBytes := pruneMaxGB * (1 << 30)
			pr, err := store.Prune(maxBytes, pruneDryRun)
			if err != nil {
				return err
			}
			return clibase.WriteSchemaOutput[cache.PruneResult](app.Stdout(), *opts, pr, func() error {
				mode := "pruned"
				if pr.DryRun {
					mode = "dry-run"
				}
				fmt.Fprintf(app.Stdout(), "%s %d file(s), reclaimed %d bytes (%d -> %d bytes) in %s\n",
					mode, pr.RemovedFiles, pr.Reclaimed, pr.BeforeBytes, pr.AfterBytes, pr.Root)
				return nil
			})
		},
	}
	pruneCmd.Flags().StringVar(&pruneCacheDir, "cache-dir", "", "override local Action CAS directory")
	pruneCmd.Flags().Int64Var(&pruneMaxGB, "max-gb", 2, "maximum cache size budget in GiB (0 clears all cached actions)")
	pruneCmd.Flags().BoolVar(&pruneDryRun, "dry-run", false, "report files that would be pruned without deleting")
	clibase.WithSchemaOutput[cache.PruneResult](pruneCmd)
	cmd.AddCommand(pruneCmd)

	return cmd
}

func newVerifyCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var f commonFlags
	cmd := &cobra.Command{
		Use:   "verify [targets...]",
		Short: "Fast tiered agent verification (use --strict for conservative full transitive coverage)",
		Long: "Run Gitslice's tiered verification against local workspace edits. " +
			"Defaults to fast inner-loop Tier 1 (--affected --audit-spec) with exact input/trace caching and full package test execution, reporting explicit coverage (full vs partial). " +
			"Pass --strict for conservative full-coverage transitive verification, or --tier 0 for sub-second semantic/vet checks.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBuildExec(cmd, app, *opts, deps, f, args, nil)
		},
	}
	bindCommonFlags(cmd, &f, 1, true, false)
	clibase.WithSchemaOutput[RunOutput](cmd)
	return cmd
}

func newTestCommand(app clibase.App, opts *clibase.Options, deps Deps) *cobra.Command {
	var f commonFlags
	cmd := &cobra.Command{
		Use:   "test [targets...]",
		Short: "Run full polyglot unit tests backed by Action CAS",
		Long: "Run polyglot unit tests backed by Gitslice's Action CAS with exact input/trace caching. " +
			"Always executes full package test targets without heuristic test skipping; pass --affected to select only changed targets (with explicit partial-coverage reporting) or --strict for conservative full coverage.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBuildExec(cmd, app, *opts, deps, f, args, []graph.TargetKind{graph.KindTest})
		},
	}
	bindCommonFlags(cmd, &f, 1, false, false)
	clibase.WithSchemaOutput[RunOutput](cmd)
	return cmd
}

func discoverOptionsFor(wsRoot, cacheDir string, crossOS bool) map[string]string {
	opts := make(map[string]string)
	if cacheDir != "" {
		opts["cache_dir"] = cacheDir
	}
	if crossOS {
		// If inside Gitslice's source tree, cross-compile cmd/gs and cli/cmd/gs; otherwise cross-compile all binaries.
		if _, err := os.Stat(filepath.Join(wsRoot, "cmd", "gs")); err == nil {
			opts["go.cross_os_targets"] = "cmd/gs,cli/cmd/gs"
		} else {
			opts["go.cross_os_targets"] = "*"
		}
	}
	if len(opts) == 0 {
		return nil
	}
	return opts
}

func runBuildExec(
	cmd *cobra.Command,
	app clibase.App,
	opts clibase.Options,
	deps Deps,
	f commonFlags,
	patterns []string,
	kinds []graph.TargetKind,
) error {
	wsRoot, account, scope := resolveWorkspaceContext(app, f.scope)
	cacheDir := resolveActionCacheDir(app, deps, wsRoot, f.cacheDir)

	store, err := cache.OpenDiskStore(cacheDir)
	if err != nil {
		return err
	}
	var objCache *clientcache.ObjectCache
	if deps.ObjectCacheRoot != nil {
		if root := strings.TrimSpace(deps.ObjectCacheRoot()); root != "" {
			objCache, _ = clientcache.New(root)
		}
	}

	var executor buildexec.Executor = &buildexec.LocalExecutor{StripEnv: gitsliceStripEnv}
	sandboxExplicit := cmd != nil && cmd.Flags().Changed("sandbox")
	wantSandbox := f.sandbox || (f.strict && !sandboxExplicit && buildexec.ProbeSandbox() == nil)
	if wantSandbox {
		if err := buildexec.ProbeSandbox(); err != nil {
			if f.sandbox {
				return clibase.UserError(
					"sandbox_unavailable",
					err.Error(),
					"Re-run without --sandbox or enable unprivileged Linux user+mount namespaces.",
				)
			}
		} else {
			sb := buildexec.NewSandboxExecutor()
			sb.StripEnv = gitsliceStripEnv
			executor = sb
		}
	}

	eng := engine.New(
		all.DefaultRegistry(),
		buildadapter.NewProvider(objCache),
		store,
		executor,
	)

	var res *engine.RunResult
	if f.lastReport {
		var ok bool
		res, ok = eng.LoadLastReport(wsRoot, scope)
		if !ok {
			return clibase.UserError("no_last_report", "no previous build report cached for scope "+scope, "Run gs verify or gs build first.")
		}
	} else {
		res, err = eng.RunBuild(cmd.Context(), engine.RunOptions{
			WorkspaceRoot:       wsRoot,
			Account:             account,
			Scope:               scope,
			Tier:                f.tier,
			AffectedOnly:        f.affected,
			Strict:              f.strict,
			TraceDeps:           f.traceDeps,
			Patterns:            patterns,
			Kinds:               kinds,
			ChangedPaths:        f.changed,
			Concurrency:         f.jobs,
			EarlyCutoff:         f.earlyCutoff,
			ReachingOnly:        f.reaching,
			AllReaching:         f.allReaching,
			FailedOnly:          f.failedOnly,
			ListOnly:            f.listOnly,
			NoCache:             f.noCache,
			Languages:           f.langs,
			DiscoverOptions:     discoverOptionsFor(wsRoot, cacheDir, f.crossOS),
			RetryFlakes:         f.retryFlakes,
			KeepGoing:           f.keepGoing,
			AuditSpec:           f.auditSpec,
			SaveBaseOnMainClean: objCache == nil && !buildws.HasDir(wsRoot, ".gs"),
			HostEnv:             resolveCLIHostEnv(app, wsRoot),
		})
		if err != nil {
			return err
		}
	}

	out := RunOutput{
		Workspace:          wsRoot,
		Scope:              scope,
		Tier:               f.tier,
		AffectedOnly:       f.affected,
		Strict:             f.strict,
		TraceDeps:          f.traceDeps,
		FilesystemIsolated: res.Settings != nil && res.Settings.FilesystemIsolated,
		EarlyCutoff:        false,
		ReachingOnly:       false,
		ChangedPaths:       res.ChangedPaths,
		Timings:            res.Timings,
		Profile:            res.Profile,
		Reaching:           res.Reaching,
		Report:             res.Report,
	}
	if f.lastReport && res.Settings != nil {
		if res.Settings.Workspace != "" {
			out.Workspace = res.Settings.Workspace
		}
		if res.Settings.Scope != "" {
			out.Scope = res.Settings.Scope
		}
		out.Tier = res.Settings.Tier
		out.AffectedOnly = res.Settings.AffectedOnly
		out.Strict = res.Settings.Strict
		out.TraceDeps = res.Settings.TraceDeps
		out.FilesystemIsolated = res.Settings.FilesystemIsolated
		out.EarlyCutoff = res.Settings.EarlyCutoff
		out.ReachingOnly = res.Settings.ReachingOnly
	}

	writeErr := clibase.WriteSchemaOutput[RunOutput](app.Stdout(), opts, out, func() error {
		s := out.Report.Summary
		covLabel := ""
		if s.Coverage != "" {
			covLabel = fmt.Sprintf(" [coverage=%s]", s.Coverage)
		}
		sbLabel := ""
		if out.FilesystemIsolated {
			sbLabel = " [sandbox=isolated]"
		}
		fmt.Fprintf(app.Stdout(), "%s%s%s  %d/%d cached, %d executed, %d failed  (%dms: discover=%dms snap=%dms plan=%dms exec=%dms)\n",
			strings.ToUpper(s.Status),
			covLabel,
			sbLabel,
			s.TargetsCached+s.EarlyCutoffHits, s.TargetsSelected,
			s.TargetsExecuted, s.TargetsFailed,
			out.Timings.TotalMs,
			out.Timings.DiscoverMs, out.Timings.SnapshotMs, out.Timings.PlanMs, out.Timings.ExecMs,
		)
		if s.RequiredChecks > 0 {
			fmt.Fprintf(app.Stdout(), "checks: %d/%d required checks verified\n", s.VerifiedChecks, s.RequiredChecks)
		}
		if len(s.OmittedChecks) > 0 {
			fmt.Fprintf(app.Stdout(), "omitted checks (%d): %s\n", len(s.OmittedChecks), strings.Join(s.OmittedChecks, ", "))
		}
		if s.WidenedReason != "" {
			fmt.Fprintf(app.Stdout(), "widened: %s\n", s.WidenedReason)
		}
		if s.TestsExecuted+s.TestsCached > 0 {
			fmt.Fprintf(app.Stdout(), "tests: %d executed, %d cached\n", s.TestsExecuted, s.TestsCached)
		}
		if f.selfProfile {
			fmt.Fprintf(app.Stdout(), "self-profile: stat_hits=%d hashed=%d\n",
				out.Profile.StatCacheHits, out.Profile.HashedFiles)
		}
		if f.listOnly {
			for _, h := range out.Report.ActionHandles {
				fmt.Fprintf(app.Stdout(), "  %-13s %s\n", h.Status, h.Target)
			}
		}
		if f.slowest > 0 && len(out.Report.ActionHandles) > 0 {
			ranked := append([]diag.ActionHandleDigest(nil), out.Report.ActionHandles...)
			sort.Slice(ranked, func(i, j int) bool { return ranked[i].DurationMs > ranked[j].DurationMs })
			limit := f.slowest
			if limit > len(ranked) {
				limit = len(ranked)
			}
			fmt.Fprintf(app.Stdout(), "slowest %d target(s):\n", limit)
			for i := 0; i < limit; i++ {
				fmt.Fprintf(app.Stdout(), "  %6dms  %-12s %s\n", ranked[i].DurationMs, ranked[i].Status, ranked[i].Target)
			}
		}
		for _, d := range out.Report.RootDiagnostics {
			loc := d.Path
			if d.StartLine > 0 {
				loc = fmt.Sprintf("%s:%d", loc, d.StartLine)
			}
			if loc != "" {
				fmt.Fprintf(app.Stdout(), "  [%s] %s (%s): %s\n", d.ActionID, d.Target, loc, d.Message)
			} else {
				fmt.Fprintf(app.Stdout(), "  [%s] %s: %s\n", d.ActionID, d.Target, d.Message)
			}
			if d.SuppressedDownstreamErrors > 0 {
				fmt.Fprintf(app.Stdout(), "    (suppressed %d cascading downstream error(s) across %d target(s))\n",
					d.SuppressedDownstreamErrors, len(d.SuppressedDownstreamTargets))
			}
		}
		if out.Report.Attestation != nil && len(out.Report.Attestation.Warnings) > 0 {
			fmt.Fprintf(app.Stdout(), "spec-integrity warnings (%d):\n", len(out.Report.Attestation.Warnings))
			for _, w := range out.Report.Attestation.Warnings {
				fmt.Fprintf(app.Stdout(), "  [%s] %s: %s\n", w.Kind, w.Path, w.Message)
			}
		}
		return nil
	})
	if writeErr != nil {
		return writeErr
	}
	if out.Report.Summary.TargetsFailed > 0 {
		return clibase.UserError(
			"build_failed",
			fmt.Sprintf("%d target(s) failed", out.Report.Summary.TargetsFailed),
			"Run gs build explain <action-id> --logs or gs build artifacts <action-id> to inspect a failing action.",
		)
	}
	return nil
}

func resolveCLIHostEnv(app clibase.App, wsRoot string) map[string]string {
	env := graph.ParseEnviron(os.Environ())
	if app != nil {
		for _, k := range graph.TrackedBuildEnvVars {
			if v := app.Getenv(k); v != "" {
				env[k] = v
			}
		}
	}
	// Apply repo-pinned tracked build defaults from .gitslice/config.yaml
	// (defaults.env) when not explicitly overridden in the caller's environment.
	for k, v := range buildadapter.LoadPinnedBuildEnv(wsRoot) {
		if _, exists := env[k]; !exists {
			env[k] = v
		}
	}
	return env
}

func runBuildGraph(app clibase.App, opts clibase.Options, deps Deps, f commonFlags, patterns []string) error {
	wsRoot, account, scope := resolveWorkspaceContext(app, f.scope)
	cacheDir := resolveActionCacheDir(app, deps, wsRoot, f.cacheDir)
	store, err := cache.OpenDiskStore(cacheDir)
	if err != nil {
		return err
	}
	var objCache *clientcache.ObjectCache
	if deps.ObjectCacheRoot != nil {
		if root := strings.TrimSpace(deps.ObjectCacheRoot()); root != "" {
			objCache, _ = clientcache.New(root)
		}
	}
	reg := all.DefaultRegistry()
	hostEnv := resolveCLIHostEnv(app, wsRoot)
	discOpts := discoverOptionsFor(wsRoot, cacheDir, f.crossOS)
	if f.traceDeps {
		if discOpts == nil {
			discOpts = make(map[string]string)
		}
		discOpts["trace_deps"] = "true"
	}
	g, err := reg.DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: wsRoot,
		Account:       account,
		Languages:     f.langs,
		Options:       discOpts,
		Env:           graph.ResolveEffectiveEnv(hostEnv, nil, nil),
	})
	if err != nil {
		return err
	}
	wsProvider := buildadapter.NewProvider(objCache)
	snap, err := buildws.CaptureSnapshot(wsRoot, g, store, wsProvider)
	if err != nil {
		return err
	}
	changedPaths := snap.ChangedPaths
	deletedSet := make(map[string]bool, len(snap.DeletedPaths))
	for _, p := range snap.DeletedPaths {
		deletedSet[p] = true
	}
	if len(f.changed) > 0 {
		changedPaths = make([]string, 0, len(f.changed))
		for _, p := range f.changed {
			norm := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(p), "./"))
			if norm == "" {
				continue
			}
			changedPaths = append(changedPaths, norm)
			if _, serr := os.Lstat(filepath.Join(wsRoot, filepath.FromSlash(norm))); os.IsNotExist(serr) {
				deletedSet[norm] = true
			}
			if _, ok := snap.ChangedBaseBytes[norm]; !ok {
				if baseBytes, ok := wsProvider.ReadBaseBlob(wsRoot, norm, ""); ok {
					snap.ChangedBaseBytes[norm] = baseBytes
				} else if baseBytes, ok := store.LoadBaseFile(norm); ok {
					snap.ChangedBaseBytes[norm] = baseBytes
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

	kinds := map[graph.TargetKind]bool{}
	if f.tier == 0 {
		kinds[graph.KindCompile] = true
		kinds[graph.KindVet] = true
		kinds[graph.KindLint] = true
	} else if f.tier == 1 {
		kinds[graph.KindCompile] = true
		kinds[graph.KindVet] = true
		kinds[graph.KindTest] = true
	}
	toolchainDigests := engine.ResolveToolchainDigests(wsRoot, g, hostEnv, nil)
	fsIsolated := (f.sandbox || f.strict) && buildexec.ProbeSandbox() == nil
	isoPolicy := ""
	wsMount := ""
	if fsIsolated {
		isoPolicy = buildexec.IsolationPolicyLinuxSandboxV4
		wsMount = buildexec.SandboxWorkspaceMount
	}
	pinnedDepsDigest := ""
	if len(g.PinnedDepDirs) > 0 || len(g.PinnedDepFiles) > 0 {
		if d, derr := buildws.ComputePinnedDepsDigest(g.PinnedDepRoot, g.PinnedDepDirs, g.PinnedDepFiles); derr == nil {
			pinnedDepsDigest = d
		}
	} else if fsIsolated {
		pinnedDepsDigest = buildws.EmptyModCacheDigest
	}
	plan, err := graph.PlanBuild(g, graph.PlanOptions{
		Scope:                   scope,
		Platform:                runtime.GOOS + "/" + runtime.GOARCH,
		ToolchainDigests:        toolchainDigests,
		FileDigests:             snap.FileDigests,
		WorkspaceSnapshotDigest: snap.WorkspaceSnapshotDigest,
		ChangedPaths:            changedPaths,
		DeletedPaths:            deletedPaths,
		DiffVerified:            snap.DiffVerified,
		BaseFileOwners:          store.LoadBaseOwnership(scope),
		HostEnv:                 hostEnv,
		Patterns:                patterns,
		Kinds:                   kinds,
		AffectedOnly:            f.affected,
		DirectOnly:              f.affected && f.tier == 1 && !f.strict,
		Strict:                  f.strict,
		FilesystemIsolated:      fsIsolated,
		WorkspaceRoot:           wsRoot,
		WorkspaceMount:          wsMount,
		IsolationPolicy:         isoPolicy,
		PinnedDepsDigest:        pinnedDepsDigest,
		PinnedDepsRequired:      g.PinnedDepsRequired,
		EarlyCutoff:             false,
		NoCache:                 f.noCache,
		Cache:                   store,
	})
	if err != nil {
		return err
	}

	nodes := make([]GraphNodeOutput, 0, len(plan.Actions))
	for _, pa := range plan.Actions {
		nodes = append(nodes, GraphNodeOutput{
			Address:           pa.Target.Address,
			Language:          pa.Target.Language,
			Kind:              pa.Target.Kind,
			Status:            pa.Status,
			ActionKey:         pa.ActionKey,
			InputCompleteness: pa.Target.EffectiveInputCompleteness(),
			ReuseCode:         pa.ReuseDecision.Code,
			ReuseReason:       pa.ReuseDecision.Reason,
			Deps:              pa.Target.AllDeps(),
			Reason:            pa.Reason,
			DecisionChain:     pa.DecisionChain,
		})
	}
	out := GraphOutput{
		Workspace:      wsRoot,
		Account:        account,
		Scope:          scope,
		ChangedPaths:   changedPaths,
		WidenedReason:  plan.WidenReason,
		RequiredChecks: plan.RequiredChecks,
		Summary:        plan.Summary,
		Targets:        nodes,
	}
	return clibase.WriteSchemaOutput[GraphOutput](app.Stdout(), opts, out, func() error {
		fmt.Fprintf(app.Stdout(), "graph: %d total, %d selected (%d cached, %d to execute, %d required checks)\n",
			out.Summary.Total, out.Summary.Selected, out.Summary.Cached, out.Summary.ToExecute, len(out.RequiredChecks))
		if out.WidenedReason != "" {
			fmt.Fprintf(app.Stdout(), "widened: %s\n", out.WidenedReason)
		}
		for _, n := range nodes {
			fmt.Fprintf(app.Stdout(), "  %-13s %-7s %s\n", n.Status, n.Kind, n.Address)
		}
		return nil
	})
}

func resolveWorkspaceContext(app clibase.App, scopeFlag string) (wsRoot, account, scope string) {
	cwd := app.Cwd()
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	wsRoot = cwd
	if found, err := workspace.FindRoot(cwd); err == nil && found != "" {
		wsRoot = found
	}
	account = "local"
	scope = strings.TrimSpace(scopeFlag)
	if ws, err := app.ReadWorkspaceConfig(); err == nil {
		if ws.Account != "" {
			account = ws.Account
		}
	}
	if scope == "" {
		var st workspace.State
		if err := workspace.ReadJSONFile(filepath.Join(wsRoot, ".gs", "state.json"), &st); err == nil && st.CurrentChangesetID != "" {
			scope = "draft:" + st.CurrentChangesetID
		} else {
			scope = "main"
		}
	}
	return wsRoot, account, scope
}

func resolveActionCacheDir(app clibase.App, deps Deps, wsRoot, override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return s
	}
	if env := strings.TrimSpace(app.Getenv("GS_BUILD_CACHE_DIR")); env != "" {
		return env
	}
	var baseDir string
	if deps.ObjectCacheRoot != nil {
		if root := strings.TrimSpace(deps.ObjectCacheRoot()); root != "" {
			baseDir = filepath.Join(root, "build-actions")
		}
	}
	if baseDir == "" {
		home := app.HomeDir()
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		baseDir = filepath.Join(home, ".cache", "gitslice", "build-actions")
	}
	// Namespace non-.gs workspaces by canonical root path hash so separate
	// plain/Git repos never collide on shared local ownership/base_src/latest metadata.
	if wsRoot != "" && !buildws.HasDir(wsRoot, ".gs") {
		canon := wsRoot
		if resolved, err := filepath.EvalSymlinks(wsRoot); err == nil {
			canon = resolved
		} else if abs, err := filepath.Abs(wsRoot); err == nil {
			canon = abs
		}
		sum := sha256.Sum256([]byte(filepath.Clean(canon)))
		return filepath.Join(baseDir, "ws-"+hex.EncodeToString(sum[:8]))
	}
	return baseDir
}

func shortVal(v string) string {
	if len(v) <= 24 {
		return v
	}
	return v[:24] + "..."
}
