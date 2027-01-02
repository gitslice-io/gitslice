package golang

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/build/diag"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
)

// BatchStrategy batches same-module Go :vet and :test misses into shared
// `go vet` / `go test -json` invocations while preserving individual per-package
// ActionResult CAS entries.
type BatchStrategy struct{}

var _ buildexec.BatchStrategy = BatchStrategy{}

func (BatchStrategy) Language() string { return "go" }

func (BatchStrategy) Group(wave []*graph.PlannedAction) ([]buildexec.Batch, []*graph.PlannedAction) {
	type key struct {
		moduleDir string
		kind      graph.TargetKind
		platform  string
		cacheMode graph.CacheMode
		cmdPrefix string
		hasEffEnv bool
		envKey    string
		secrets   string
	}
	grouped := make(map[key][]*graph.PlannedAction)
	var keys []key
	var remaining []*graph.PlannedAction

	for _, pa := range wave {
		t := pa.Target
		if t.Language == "go" && (t.Kind == graph.KindVet || t.Kind == graph.KindTest) && len(t.Command) >= 3 {
			platform := pa.KeyInputs.Platform
			if platform == "" {
				platform = t.Platform
			}
			envMap := pa.EffectiveEnv
			if envMap == nil {
				envMap = t.Env
			}
			k := key{
				moduleDir: t.ModuleDir,
				kind:      t.Kind,
				platform:  platform,
				cacheMode: t.EffectiveCacheMode(),
				cmdPrefix: encodeBatchSliceKey(t.Command[:len(t.Command)-1]),
				hasEffEnv: pa.EffectiveEnv != nil,
				envKey:    encodeBatchEnvKey(envMap),
				secrets:   encodeBatchSliceKey(t.Secrets),
			}
			if _, exists := grouped[k]; !exists {
				keys = append(keys, k)
			}
			grouped[k] = append(grouped[k], pa)
			continue
		}
		remaining = append(remaining, pa)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		switch {
		case a.moduleDir != b.moduleDir:
			return a.moduleDir < b.moduleDir
		case a.kind != b.kind:
			return a.kind < b.kind
		case a.platform != b.platform:
			return a.platform < b.platform
		case a.cacheMode != b.cacheMode:
			return a.cacheMode < b.cacheMode
		case a.cmdPrefix != b.cmdPrefix:
			return a.cmdPrefix < b.cmdPrefix
		case a.hasEffEnv != b.hasEffEnv:
			return !a.hasEffEnv && b.hasEffEnv
		case a.envKey != b.envKey:
			return a.envKey < b.envKey
		default:
			return a.secrets < b.secrets
		}
	})
	var batches []buildexec.Batch
	for _, k := range keys {
		acts := grouped[k]
		if len(acts) <= 1 {
			remaining = append(remaining, acts...)
			continue
		}
		batches = append(batches, buildexec.Batch{
			Language:  "go",
			ModuleDir: k.moduleDir,
			Kind:      k.kind,
			Actions:   acts,
		})
	}
	return batches, remaining
}

func encodeBatchSliceKey(parts []string) string {
	var b strings.Builder
	for _, s := range parts {
		fmt.Fprintf(&b, "%d:%s;", len(s), s)
	}
	return b.String()
}

func encodeBatchEnvKey(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	ks := make([]string, 0, len(env))
	for k := range env {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var b strings.Builder
	for _, k := range ks {
		v := env[k]
		fmt.Fprintf(&b, "%d:%s=%d:%s;", len(k), k, len(v), v)
	}
	return b.String()
}

func actionExecEnv(pa *graph.PlannedAction, extraEnv map[string]string) map[string]string {
	if pa == nil {
		return extraEnv
	}
	if pa.EffectiveEnv == nil {
		return graph.MergeEffectiveEnv(pa.Target.Env, extraEnv)
	}
	if len(extraEnv) == 0 {
		return pa.EffectiveEnv
	}
	merged := make(map[string]string, len(pa.EffectiveEnv)+len(extraEnv))
	for k, v := range pa.EffectiveEnv {
		merged[k] = v
	}
	for k, v := range extraEnv {
		if _, exists := merged[k]; !exists {
			merged[k] = v
		}
	}
	return merged
}

func (BatchStrategy) Execute(
	ctx context.Context,
	runner buildexec.Executor,
	workspaceRoot string,
	extraEnv map[string]string,
	b buildexec.Batch,
	_ int,
) []buildexec.BatchOutcome {
	if len(b.Actions) == 0 {
		return nil
	}
	workDir := workspaceRoot
	if b.ModuleDir != "" {
		workDir = filepath.Join(workspaceRoot, filepath.FromSlash(b.ModuleDir))
	}

	firstCmd := b.Actions[0].Target.Command
	prefix := append([]string(nil), firstCmd[:len(firstCmd)-1]...)
	pkgSpecs := make([]string, 0, len(b.Actions))
	for _, pa := range b.Actions {
		c := pa.Target.Command
		pkgSpecs = append(pkgSpecs, c[len(c)-1])
	}
	argv := append(prefix, pkgSpecs...)

	start := time.Now()
	cmdRes := runner.Run(ctx, buildexec.CommandRequest{
		WorkDir:                   workDir,
		WorkspaceRoot:             workspaceRoot,
		MaterializedWorkspaceRoot: b.MaterializedWorkspaceRoot,
		MaterializedModCacheRoot:  b.MaterializedModCacheRoot,
		Argv:                      argv,
		TargetEnv:                 actionExecEnv(b.Actions[0], extraEnv),
		IsolateEnv:                b.Actions[0].Target.EffectiveCacheMode() == graph.CacheStrict,
	})
	totalMs := time.Since(start).Milliseconds()

	if b.Kind == graph.KindVet {
		if cmdRes.ExitCode == 0 {
			perMs := totalMs / int64(len(b.Actions))
			out := make([]buildexec.BatchOutcome, 0, len(b.Actions))
			for _, pa := range b.Actions {
				keyCopy := pa.KeyInputs
				chain := append([]string(nil), pa.DecisionChain...)
				if cmdRes.SandboxDiag != nil {
					chain = append(chain, cmdRes.SandboxDiag.Summary())
				}
				res := &graph.ActionResult{
					SchemaVersion:      graph.ActionResultSchemaVersion,
					ActionKey:          pa.ActionKey,
					Target:             pa.Target.Address,
					Kind:               pa.Target.Kind,
					ExitCode:           0,
					DurationMs:         perMs,
					Coverage:           graph.CoverageFull,
					Evidence:           graph.EvidenceExecuted,
					FilesystemIsolated: cmdRes.FilesystemIsolated,
					IsolationPolicy:    cmdRes.IsolationPolicy,
					DecisionChain:      chain,
					ExportSurfaceHash:  pa.ExportSurfaceHash,
					Provenance:         "local",
					KeyInputs:          &keyCopy,
				}
				out = append(out, buildexec.BatchOutcome{Action: pa, Result: res})
			}
			return out
		}
		return runIndividually(ctx, runner, workspaceRoot, b.MaterializedWorkspaceRoot, b.MaterializedModCacheRoot, extraEnv, b.Actions)
	}

	outcomes := demuxGoTestBatch(ctx, runner, workspaceRoot, b.MaterializedWorkspaceRoot, b.MaterializedModCacheRoot, extraEnv, b.Actions, cmdRes.ExitCode, cmdRes.Output, cmdRes.FilesystemIsolated, cmdRes.IsolationPolicy, totalMs)
	if cmdRes.SandboxDiag != nil {
		summary := cmdRes.SandboxDiag.Summary()
		for i := range outcomes {
			if outcomes[i].Result != nil {
				outcomes[i].Result.DecisionChain = append(outcomes[i].Result.DecisionChain, summary)
			}
		}
	}
	return outcomes
}

func runIndividually(
	ctx context.Context,
	runner buildexec.Executor,
	workspaceRoot string,
	materializedRoot string,
	materializedModCache string,
	extraEnv map[string]string,
	actions []*graph.PlannedAction,
) []buildexec.BatchOutcome {
	out := make([]buildexec.BatchOutcome, 0, len(actions))
	for _, pa := range actions {
		out = append(out, runSingleGoAction(ctx, runner, workspaceRoot, materializedRoot, materializedModCache, extraEnv, pa))
	}
	return out
}

func runSingleGoAction(
	ctx context.Context,
	runner buildexec.Executor,
	workspaceRoot string,
	materializedRoot string,
	materializedModCache string,
	extraEnv map[string]string,
	pa *graph.PlannedAction,
) buildexec.BatchOutcome {
	t := pa.Target
	workDir := workspaceRoot
	if t.ModuleDir != "" {
		workDir = filepath.Join(workspaceRoot, filepath.FromSlash(t.ModuleDir))
	}
	start := time.Now()
	cmdRes := runner.Run(ctx, buildexec.CommandRequest{
		WorkDir:                   workDir,
		WorkspaceRoot:             workspaceRoot,
		MaterializedWorkspaceRoot: materializedRoot,
		MaterializedModCacheRoot:  materializedModCache,
		Argv:                      t.Command,
		TargetEnv:                 actionExecEnv(pa, extraEnv),
		IsolateEnv:                t.EffectiveCacheMode() == graph.CacheStrict,
	})
	durMs := time.Since(start).Milliseconds()

	var diags []diag.Diagnostic
	var tests []diag.TestCaseResult
	if t.DiagnosticsFormat == "go-test-json" {
		diags, tests = ParseGoTestJSON(t.Address, t.Dir, cmdRes.Output)
	} else {
		diags = ParseGoCompiler(t.Address, t.Dir, t.DiagnosticsFormat, cmdRes.Output)
	}
	exitCode := cmdRes.ExitCode
	coverage := graph.CoverageFull
	evidence := graph.EvidenceExecuted
	if exitCode == 0 && t.Kind == graph.KindTest && t.DiagnosticsFormat == "go-test-json" {
		if ok, reason := diag.ValidateGoTestExecutionEvidence(t.PackagePath, cmdRes.Output, tests); !ok {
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
	if exitCode != 0 && len(diags) == 0 {
		diags = diag.ParseGenericFailure(t.Address, cmdRes.Output)
	}
	failedTests := 0
	for _, tc := range tests {
		if tc.Outcome == "fail" {
			failedTests++
		}
	}
	diagBytes, _ := json.Marshal(diags)
	testBytes, _ := json.Marshal(tests)
	keyCopy := pa.KeyInputs
	res := &graph.ActionResult{
		SchemaVersion:      graph.ActionResultSchemaVersion,
		ActionKey:          pa.ActionKey,
		Target:             t.Address,
		Kind:               t.Kind,
		ExitCode:           exitCode,
		DurationMs:         durMs,
		Coverage:           coverage,
		Evidence:           evidence,
		FilesystemIsolated: cmdRes.FilesystemIsolated,
		IsolationPolicy:    cmdRes.IsolationPolicy,
		DecisionChain:      append([]string(nil), pa.DecisionChain...),
		ExportSurfaceHash:  pa.ExportSurfaceHash,
		DiagnosticsJSON:    diagBytes,
		TestResultsJSON:    testBytes,
		TestCount:          len(tests),
		FailedTestCount:    failedTests,
		RawLog:             truncateTail(cmdRes.Output, 64*1024),
		Provenance:         "local",
		KeyInputs:          &keyCopy,
	}
	return buildexec.BatchOutcome{Action: pa, Result: res, Diags: diags, Tests: tests}
}

type rawGoTestLine struct {
	Action      string  `json:"Action"`
	Package     string  `json:"Package"`
	ImportPath  string  `json:"ImportPath"`
	FailedBuild string  `json:"FailedBuild"`
	Test        string  `json:"Test"`
	Elapsed     float64 `json:"Elapsed"`
}

func demuxGoTestBatch(
	ctx context.Context,
	runner buildexec.Executor,
	workspaceRoot string,
	materializedRoot string,
	materializedModCache string,
	extraEnv map[string]string,
	actions []*graph.PlannedAction,
	batchExit int,
	rawOut string,
	isolated bool,
	isolationPolicy string,
	totalMs int64,
) []buildexec.BatchOutcome {
	pkgLogs := make(map[string]*strings.Builder, len(actions))
	buildLogs := make(map[string]*strings.Builder)
	pkgStatus := make(map[string]string, len(actions))
	pkgFailedBuild := make(map[string]string, len(actions))
	pkgElapsedMs := make(map[string]int64, len(actions))

	for _, pa := range actions {
		pkgLogs[pa.Target.PackagePath] = &strings.Builder{}
	}

	sc := bufio.NewScanner(strings.NewReader(rawOut))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var ev rawGoTestLine
		if json.Unmarshal([]byte(trimmed), &ev) != nil {
			continue
		}
		if ev.Action == "build-output" && ev.ImportPath != "" {
			b := buildLogs[ev.ImportPath]
			if b == nil {
				b = &strings.Builder{}
				buildLogs[ev.ImportPath] = b
			}
			b.WriteString(line)
			b.WriteByte('\n')
			continue
		}
		if ev.Package == "" {
			continue
		}
		if b := pkgLogs[ev.Package]; b != nil {
			b.WriteString(line)
			b.WriteByte('\n')
		}
		if ev.Test == "" && (ev.Action == "pass" || ev.Action == "fail" || ev.Action == "skip") {
			pkgStatus[ev.Package] = ev.Action
			if ev.FailedBuild != "" {
				pkgFailedBuild[ev.Package] = ev.FailedBuild
			}
			if ev.Elapsed > 0 {
				pkgElapsedMs[ev.Package] = int64(ev.Elapsed * 1000)
			}
		}
	}

	out := make([]buildexec.BatchOutcome, 0, len(actions))
	for _, pa := range actions {
		pkg := pa.Target.PackagePath
		st := pkgStatus[pkg]
		if st == "pass" || st == "skip" || st == "fail" {
			var rawBuf strings.Builder
			if fb := pkgFailedBuild[pkg]; fb != "" {
				if bl := buildLogs[fb]; bl != nil {
					rawBuf.WriteString(bl.String())
				}
			}
			if b := pkgLogs[pkg]; b != nil {
				rawBuf.WriteString(b.String())
			}
			pkgRaw := rawBuf.String()
			diags, tests := ParseGoTestJSON(pa.Target.Address, pa.Target.Dir, pkgRaw)
			exitCode := 0
			coverage := graph.CoverageFull
			evidence := graph.EvidenceExecuted
			if st == "fail" {
				exitCode = 1
				if len(diags) == 0 {
					diags = ParseGoCompiler(pa.Target.Address, pa.Target.Dir, "compile", pkgRaw)
				}
				if len(diags) == 0 {
					fallbackRaw := pkgRaw
					if strings.TrimSpace(fallbackRaw) == "" {
						fallbackRaw = rawOut
					}
					diags = diag.ParseGenericFailure(pa.Target.Address, fallbackRaw)
				}
			} else if ok, reason := diag.ValidateGoTestExecutionEvidence(pkg, pkgRaw, tests); !ok {
				exitCode = 1
				coverage = graph.CoveragePartial
				evidence = graph.EvidenceUnverified
				diags = append(diags, diag.Diagnostic{
					Severity: diag.SeverityError,
					Target:   pa.Target.Address,
					Category: "test",
					Code:     "go_test_evidence_missing",
					Message:  reason,
				})
			}
			failedTests := 0
			for _, tc := range tests {
				if tc.Outcome == "fail" {
					failedTests++
				}
			}
			diagBytes, _ := json.Marshal(diags)
			testBytes, _ := json.Marshal(tests)
			dur := pkgElapsedMs[pkg]
			if dur == 0 && len(actions) > 0 {
				dur = totalMs / int64(len(actions))
			}
			keyCopy := pa.KeyInputs
			res := &graph.ActionResult{
				SchemaVersion:      graph.ActionResultSchemaVersion,
				ActionKey:          pa.ActionKey,
				Target:             pa.Target.Address,
				Kind:               pa.Target.Kind,
				ExitCode:           exitCode,
				DurationMs:         dur,
				Coverage:           coverage,
				Evidence:           evidence,
				FilesystemIsolated: isolated,
				IsolationPolicy:    isolationPolicy,
				DecisionChain:      append([]string(nil), pa.DecisionChain...),
				ExportSurfaceHash:  pa.ExportSurfaceHash,
				DiagnosticsJSON:    diagBytes,
				TestResultsJSON:    testBytes,
				TestCount:          len(tests),
				FailedTestCount:    failedTests,
				RawLog:             truncateTail(pkgRaw, 64*1024),
				Provenance:         "local",
				KeyInputs:          &keyCopy,
			}
			out = append(out, buildexec.BatchOutcome{Action: pa, Result: res, Diags: diags, Tests: tests})
			continue
		}
		// Fallback to individual execution only when the batch stream omitted or
		// failed to emit a terminal package status (st == "").
		out = append(out, runSingleGoAction(ctx, runner, workspaceRoot, materializedRoot, materializedModCache, extraEnv, pa))
	}
	return out
}

func truncateTail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[len(s)-maxBytes:]
}
