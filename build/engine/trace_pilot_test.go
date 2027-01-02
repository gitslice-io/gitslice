package engine_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

type stubIncompleteTraceExecutor struct {
	inner buildexec.Executor
}

func (s stubIncompleteTraceExecutor) Run(ctx context.Context, req buildexec.CommandRequest) buildexec.CommandResult {
	res := s.inner.Run(ctx, req)
	if req.TraceDeps {
		res.Trace = &buildexec.TraceResult{
			Incomplete: true,
			Truncated:  true,
			Reason:     "simulated truncated trace",
		}
	}
	return res
}

// TestLiveDependencyTracingPilot_GoRuntimeFixture pilots live OS dependency
// tracing (`strace` on Linux) on a Go test that reads a runtime fixture outside
// testdata, lists a runtime directory (readdir), and probes an optional absent
// override file (ENOENT):
//  1. Initial traced pass captures observed reads, readdirs, and negative lookups,
//     and writes human-readable artifact bundles (SUMMARY.md, trace.json, inputs.json).
//  2. Repeat run hits cache (`reuse_code=exact_hit`, 0 executed).
//  3. Editing an unrelated workspace file STILL hits cache (proving live trace
//     narrows runtime deps without whole-workspace invalidation).
//  4. Editing the read runtime fixture (even after `git commit`!) invalidates and fails.
//  5. Adding a file to the listed runtime directory invalidates via readdir digest and fails.
//  6. Creating the previously absent ENOENT override file invalidates and fails.
//  7. An incomplete/truncated trace denies trusted reuse via the centralized policy
//     while still writing readable artifact bundles for inspection.
func requireLiveStrace(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("live strace dependency tracing requires Linux")
	}
	straceBin, err := exec.LookPath("strace")
	if err != nil {
		t.Skip("strace not installed in PATH")
	}
	probe := exec.Command(straceBin, "-qq", "-e", "trace=none", "--", "/bin/true")
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("strace cannot attach in this sandbox (ptrace unavailable): %v (%s)", err, strings.TrimSpace(string(out)))
	}
}

func TestLiveDependencyTracingPilot_GoRuntimeFixture(t *testing.T) {
	requireLiveStrace(t)

	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, ws, "go.mod", "module example.com/tracepilot\n\ngo 1.24\n")
	writeFile(t, ws, "runtime/data.txt", "expected-ok\n")
	writeFile(t, ws, "runtime/dir/a.txt", "one\n")
	writeFile(t, ws, "unrelated/note.txt", "v1\n")
	writeFile(t, ws, "app/app.go", "package app\n\nfunc Name() string { return \"pilot\" }\n")
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeFixtureAndDirAndNegativeProbe(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "runtime", "data.txt"))
	if err != nil {
		t.Fatalf("read runtime/data.txt: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "expected-ok" {
		t.Fatalf("unexpected runtime/data.txt: %q", string(raw))
	}
	entries, err := os.ReadDir(filepath.Join("..", "runtime", "dir"))
	if err != nil {
		t.Fatalf("readdir runtime/dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "a.txt" {
		t.Fatalf("unexpected runtime/dir entries: %d", len(entries))
	}
	if _, err := os.Stat(filepath.Join("..", "runtime", "override.txt")); err == nil {
		t.Fatalf("runtime/override.txt must not exist")
	}
}
`)
	runGit(t, ws, "init")
	runGit(t, ws, "add", ".")
	runGit(t, ws, "commit", "-m", "initial fixture")

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()
	opts := engine.RunOptions{
		WorkspaceRoot:      ws,
		Account:            "demo",
		Scope:              "main",
		Tier:               1,
		Strict:             true,
		TraceDeps:          true,
		FilesystemIsolated: true,
		ExtraEnv:           map[string]string{"GOFLAGS": "-buildvcs=false"},
	}

	// 1. Cold traced run: executes under strace and persists observed deps + artifact bundle.
	res1, err := eng.RunBuild(ctx, opts)
	if err != nil || res1.Report.Summary.Status != "passed" {
		t.Fatalf("run 1 failed: err=%v summary=%+v diags=%+v", err, res1.Report.Summary, res1.Report.RootDiagnostics)
	}
	if res1.Report.Summary.Coverage != "full" || len(res1.Report.Summary.OmittedChecks) != 0 {
		t.Fatalf("expected full coverage on run 1, got %+v", res1.Report.Summary)
	}
	exp1, err := eng.ExplainAction("main", "//demo/app:test", false)
	if err != nil {
		t.Fatalf("ExplainAction run 1: %v", err)
	}
	if exp1.InputCompleteness != graph.InputsToolchainAndTraced || exp1.TraceIncomplete {
		t.Fatalf("expected toolchain_and_traced complete trace, got completeness=%s incomplete=%v", exp1.InputCompleteness, exp1.TraceIncomplete)
	}
	var readPaths []string
	for _, r := range exp1.ObservedReads {
		readPaths = append(readPaths, r.Path)
	}
	var readDirs []string
	for _, d := range exp1.ObservedReaddirs {
		readDirs = append(readDirs, d.Dir)
	}
	if !slices.Contains(readPaths, "runtime/data.txt") {
		t.Fatalf("live trace missed runtime/data.txt read: %v", readPaths)
	}
	if !slices.Contains(readDirs, "runtime/dir") {
		t.Fatalf("live trace missed runtime/dir readdir: %v", readDirs)
	}
	if !slices.Contains(exp1.ObservedNegativeLookups, "absent:runtime/override.txt") {
		t.Fatalf("live trace missed ENOENT probe for runtime/override.txt: %v", exp1.ObservedNegativeLookups)
	}
	if exp1.ArtifactDir == "" {
		t.Fatalf("expected non-empty ArtifactDir on traced action")
	}
	for _, fname := range []string{"SUMMARY.md", "trace.json", "inputs.json", "output.log", "action.json"} {
		if _, statErr := os.Stat(filepath.Join(exp1.ArtifactDir, fname)); statErr != nil {
			t.Fatalf("expected %s in traced artifact bundle %s: %v", fname, exp1.ArtifactDir, statErr)
		}
	}

	// 2. Clean repeat run: exact cache hit with explicit reuse policy reason.
	res2, err := eng.RunBuild(ctx, opts)
	if err != nil || res2.Report.Summary.TargetsExecuted != 0 || res2.Report.Summary.TargetsCached != 2 {
		t.Fatalf("expected 2/2 cache hits on clean repeat, got err=%v summary=%+v", err, res2.Report.Summary)
	}
	if res2.Plan.ByAddr["//demo/app:test"].ReuseDecision.Code != "exact_hit" {
		t.Fatalf("expected exact_hit reuse decision, got %+v", res2.Plan.ByAddr["//demo/app:test"].ReuseDecision)
	}

	// 3. Verify strict mode keeps the enforced WorkspaceSnapshotDigest in traced keys
	//    (so an unrelated edit invalidates strict mode), while fast mode (Strict=false)
	//    uses the live trace to narrow runtime deps without whole-workspace invalidation.
	if res2.Plan.ByAddr["//demo/app:test"].KeyInputs.WorkspaceSnapshotDigest == "" {
		t.Fatalf("expected strict traced ActionKeyInputs to keep WorkspaceSnapshotDigest")
	}
	fastOpts := opts
	fastOpts.Strict = false
	resFastSeed, err := eng.RunBuild(ctx, fastOpts)
	if err != nil || resFastSeed.Report.Summary.Status != "passed" {
		t.Fatalf("fast seed run failed: err=%v summary=%+v", err, resFastSeed.Report.Summary)
	}
	writeFile(t, ws, "unrelated/note.txt", "v2-unrelated\n")
	resFastHit, err := eng.RunBuild(ctx, fastOpts)
	if err != nil || resFastHit.Plan.ByAddr["//demo/app:test"].Status != graph.StatusCached {
		t.Fatalf("expected fast traced //demo/app:test to stay cached on unrelated edit, got err=%v status=%s reason=%+v",
			err, resFastHit.Plan.ByAddr["//demo/app:test"].Status, resFastHit.Plan.ByAddr["//demo/app:test"].ReuseDecision)
	}
	resStrictUnrel, err := eng.RunBuild(ctx, opts)
	if err != nil || resStrictUnrel.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("expected strict traced //demo/app:test to keep enforced workspace digest and re-execute on workspace edit, got err=%v status=%s",
			err, resStrictUnrel.Plan.ByAddr["//demo/app:test"].Status)
	}

	// 4. Edit runtime/data.txt AND commit it (empty working-tree diff!) -> MUST invalidate and fail!
	writeFile(t, ws, "runtime/data.txt", "broken-value\n")
	runGit(t, ws, "add", "runtime/data.txt")
	runGit(t, ws, "commit", "-m", "break runtime fixture")
	affStrictOpts := opts
	affStrictOpts.AffectedOnly = true
	res4, err := eng.RunBuild(ctx, affStrictOpts)
	if err != nil {
		t.Fatalf("run 4 error: %v", err)
	}
	if res4.Report.Summary.Status != "failed" || res4.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("editing + committing runtime/data.txt MUST invalidate and fail traced test, got status=%s plan=%s",
			res4.Report.Summary.Status, res4.Plan.ByAddr["//demo/app:test"].Status)
	}

	// Restore runtime/data.txt -> back to cached pass!
	writeFile(t, ws, "runtime/data.txt", "expected-ok\n")
	runGit(t, ws, "add", "runtime/data.txt")
	runGit(t, ws, "commit", "-m", "restore runtime fixture")

	// 5. Add a new file inside runtime/dir/ -> readdir digest changes -> MUST invalidate and fail!
	writeFile(t, ws, "runtime/dir/b.txt", "two\n")
	res5, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("run 5 error: %v", err)
	}
	if res5.Report.Summary.Status != "failed" || res5.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("adding file to runtime/dir MUST invalidate via readdir digest and fail, got status=%s plan=%s",
			res5.Report.Summary.Status, res5.Plan.ByAddr["//demo/app:test"].Status)
	}
	_ = os.Remove(filepath.Join(ws, "runtime", "dir", "b.txt"))

	// 6. Create previously absent ENOENT file runtime/override.txt -> MUST invalidate and fail!
	writeFile(t, ws, "runtime/override.txt", "override-present\n")
	res6, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("run 6 error: %v", err)
	}
	if res6.Report.Summary.Status != "failed" || res6.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("creating previously absent runtime/override.txt MUST invalidate via negative lookup and fail, got status=%s plan=%s",
			res6.Report.Summary.Status, res6.Plan.ByAddr["//demo/app:test"].Status)
	}
	_ = os.Remove(filepath.Join(ws, "runtime", "override.txt"))

	// 7. Incomplete/truncated trace MUST bypass trusted cache reuse (neither cached nor trusted).
	incStore, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "inc-actions"))
	if err != nil {
		t.Fatal(err)
	}
	incEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, incStore, stubIncompleteTraceExecutor{inner: &buildexec.LocalExecutor{}})
	resInc1, err := incEng.RunBuild(ctx, opts)
	if err != nil || resInc1.Report.Summary.Status != "passed" {
		t.Fatalf("incomplete trace run 1 failed: err=%v summary=%+v", err, resInc1.Report.Summary)
	}
	// Passing result with incomplete trace must NOT be persisted in LatestPassing.
	if _, ok := incStore.LatestPassing("main", "//demo/app:test"); ok {
		t.Fatalf("passing result with incomplete trace must not enter trusted LatestPassing cache")
	}
	// Artifact bundle MUST still be written so humans can inspect trace.json (trace_incomplete=true).
	incArtDir, ok := incStore.ArtifactDir("main", "//demo/app:test")
	if !ok {
		t.Fatalf("expected human-readable artifact bundle even when trace is incomplete")
	}
	traceBytes, err := os.ReadFile(filepath.Join(incArtDir, "trace.json"))
	if err != nil {
		t.Fatalf("read trace.json: %v", err)
	}
	var tr cache.ArtifactTraceRecord
	if err := json.Unmarshal(traceBytes, &tr); err != nil || !tr.TraceIncomplete {
		t.Fatalf("expected trace_incomplete=true in trace.json, got %s (err=%v)", string(traceBytes), err)
	}
	// Second run must STILL execute (never reuse incomplete trace).
	resInc2, err := incEng.RunBuild(ctx, opts)
	if err != nil || resInc2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("expected incomplete-trace test to re-execute on run 2, got err=%v status=%s", err, resInc2.Plan.ByAddr["//demo/app:test"].Status)
	}
}

// TestCommittedRuntimeInputInvalidatesStrictRun verifies Thread 2:
// when a runtime fixture outside testdata/ changes and is committed to git
// (disappearing from working-tree diff), the next strict affected run STILL
// invalidates via the whole-workspace snapshot digest and catches the failure.
func TestCommittedRuntimeInputInvalidatesStrictRun(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/committedrt\n\ngo 1.24\n")
	writeFile(t, ws, "runtime_cfg/value.txt", "good\n")
	writeFile(t, ws, "svc/svc.go", "package svc\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "svc/svc_test.go", `package svc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadsCommittedRuntimeConfig(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "runtime_cfg", "value.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "good" {
		t.Fatalf("expected good, got %q", string(b))
	}
}
`)
	runGit(t, ws, "init")
	runGit(t, ws, "add", ".")
	runGit(t, ws, "commit", "-m", "initial")

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	// Seed passing main build.
	res1, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || res1.Report.Summary.Status != "passed" {
		t.Fatalf("seed run failed: err=%v summary=%+v", err, res1.Report.Summary)
	}

	// Mutate runtime_cfg/value.txt AND git commit it (zero working-tree diff!).
	writeFile(t, ws, "runtime_cfg/value.txt", "broken-after-commit\n")
	runGit(t, ws, "add", "runtime_cfg/value.txt")
	runGit(t, ws, "commit", "-m", "change runtime config")

	// Next strict affected run has EMPTY git diff, yet MUST invalidate via whole-workspace snapshot and FAIL!
	res2, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		AffectedOnly:  true,
		Strict:        true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("strict run after commit error: %v", err)
	}
	if res2.Report.Summary.Status != "failed" {
		t.Fatalf("expected committed runtime_cfg edit to invalidate and fail strict run, got %+v", res2.Report.Summary)
	}
	pa := res2.Plan.ByAddr["//demo/svc:test"]
	if pa == nil || pa.ReuseDecision.Allowed || pa.ReuseDecision.Code == "" || pa.ReuseDecision.Reason == "" {
		t.Fatalf("expected explicit denied ReuseDecision on //demo/svc:test, got %+v", pa)
	}
}

// TestRequestedCheckCoverageAccountingAndStrictCompletion verifies Thread 3:
// fast affected mode on a cold cache explicitly lists omitted required checks
// and reports coverage=partial; an immediately following strict affected run
// executes the remaining unverified checks and reaches coverage=full with zero
// omitted checks.
func TestRequestedCheckCoverageAccountingAndStrictCompletion(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/covacct\n\ngo 1.24\n")
	writeFile(t, ws, "a/a.go", "package a\n\nfunc A() int { return 1 }\n")
	writeFile(t, ws, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { if A() != 1 { t.Fatal() } }\n")
	writeFile(t, ws, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")
	writeFile(t, ws, "b/b_test.go", "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { if B() != 2 { t.Fatal() } }\n")

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	// Cold cache + fast affected run touching only a/a.go -> b:vet and b:test are omitted!
	resFast, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:cov",
		Tier:          1,
		AffectedOnly:  true,
		Strict:        false,
		ChangedPaths:  []string{"a/a.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || resFast.Report.Summary.Status != "passed" {
		t.Fatalf("fast run failed: err=%v summary=%+v", err, resFast.Report.Summary)
	}
	if resFast.Report.Summary.Coverage != "partial" {
		t.Fatalf("expected coverage=partial when unverified checks are omitted, got %+v", resFast.Report.Summary)
	}
	if resFast.Report.Summary.RequiredChecks != 4 || resFast.Report.Summary.VerifiedChecks != 2 || len(resFast.Report.Summary.OmittedChecks) != 2 {
		t.Fatalf("expected 4 required, 2 verified, 2 omitted checks, got %+v", resFast.Report.Summary)
	}
	joinedOmitted := strings.Join(resFast.Report.Summary.OmittedChecks, ",")
	if !strings.Contains(joinedOmitted, "//demo/b:vet@") || !strings.Contains(joinedOmitted, "//demo/b:test@") {
		t.Fatalf("expected //demo/b:vet and //demo/b:test in OmittedChecks, got %v", resFast.Report.Summary.OmittedChecks)
	}

	// Follow immediately with strict affected run -> executes remaining unverified checks -> full coverage!
	resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:cov",
		Tier:          1,
		AffectedOnly:  true,
		Strict:        true,
		ChangedPaths:  []string{"a/a.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || resStrict.Report.Summary.Status != "passed" {
		t.Fatalf("strict run failed: err=%v summary=%+v", err, resStrict.Report.Summary)
	}
	if resStrict.Report.Summary.Coverage != "full" || resStrict.Report.Summary.RequiredChecks != 4 || resStrict.Report.Summary.VerifiedChecks != 4 || len(resStrict.Report.Summary.OmittedChecks) != 0 {
		t.Fatalf("expected strict completion to achieve 4/4 full coverage with 0 omitted checks, got %+v", resStrict.Report.Summary)
	}
}
