package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

// hookSandboxExecutor delegates to a real SandboxExecutor and runs an optional
// beforeRun hook right when Run is invoked (after planning has finished) to
// simulate a concurrent host editor save (TOCTOU).
type hookSandboxExecutor struct {
	inner     *buildexec.SandboxExecutor
	beforeRun func()
}

var (
	_ buildexec.Executor          = (*hookSandboxExecutor)(nil)
	_ buildexec.IsolationReporter = (*hookSandboxExecutor)(nil)
)

func (h *hookSandboxExecutor) FilesystemIsolated() bool { return h.inner.FilesystemIsolated() }
func (h *hookSandboxExecutor) IsolationPolicy() string  { return h.inner.IsolationPolicy() }
func (h *hookSandboxExecutor) RequiresMaterializedTree() bool {
	return h.inner.RequiresMaterializedTree()
}
func (h *hookSandboxExecutor) Run(ctx context.Context, req buildexec.CommandRequest) buildexec.CommandResult {
	if h.beforeRun != nil {
		h.beforeRun()
	}
	return h.inner.Run(ctx, req)
}

// TestV12_TOCTOUWorkspaceEditBetweenPlanAndSandbox reproduces Thread 1:
// mutating host `runtime/config` from `bad` to `ok` between planning and
// launching the real SandboxExecutor MUST NOT poison the `bad` ActionKey
// because the sandbox executes against the materialized immutable tree (`bad`).
func TestV12_TOCTOUWorkspaceEditBetweenPlanAndSandbox(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}

	ws := filepath.Join(t.TempDir(), "ws")
	writeFile(t, ws, "go.mod", "module example.com/toctou\n\ngo 1.24\n")
	writeFile(t, ws, "runtime/config", "bad\n")
	writeFile(t, ws, "app/app_test.go", `package app
import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)
func TestConfig(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "runtime", "config"))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "ok" {
		t.Fatalf("expected ok, got %q", string(raw))
	}
}
`)

	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}

	mutated := false
	hook := &hookSandboxExecutor{
		inner: buildexec.NewSandboxExecutor(),
		beforeRun: func() {
			if !mutated {
				mutated = true
				_ = os.WriteFile(filepath.Join(ws, "runtime", "config"), []byte("ok\n"), 0o644)
			}
		},
	}
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, hook)
	ctx := context.Background()

	// Run 1: host file is `bad` at plan time; hook mutates host file to `ok` right
	// before SandboxExecutor launches. Sandbox MUST read materialized `bad` and FAIL!
	res1, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("Run 1 error: %v", err)
	}
	if res1.Report.Summary.Status != "failed" {
		t.Fatalf("TOCTOU host edit between plan and sandbox launch MUST NOT produce a pass against materialized `bad` tree; got %+v", res1.Report.Summary)
	}

	// Restore host `bad` and run strict again with plain SandboxExecutor: MUST still fail (no poisoned exact_hit!).
	writeFile(t, ws, "runtime/config", "bad\n")
	plainEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
	res2, err := plainEng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("Run 2 error: %v", err)
	}
	if res2.Report.Summary.Status != "failed" || res2.Report.Summary.TargetsCached != 0 {
		t.Fatalf("restored `bad` MUST fail with 0 cache hits, got %+v", res2.Report.Summary)
	}
}

// TestV12_DotGsAndDotGitHiddenFromSandboxWithoutTraceDeps reproduces Thread 2:
// `.gs` and `.git` are excluded from the materialized input tree mounted into
// the sandbox, so changing `.gs/custom.json` or `.git/HEAD` cannot diverge
// between cached and NoCache sandbox runs (without `--trace-deps`).
func TestV12_DotGsAndDotGitHiddenFromSandboxWithoutTraceDeps(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}

	ws := filepath.Join(t.TempDir(), "ws")
	writeFile(t, ws, "go.mod", "module example.com/novcs\n\ngo 1.24\n")
	writeFile(t, ws, ".gs/custom.json", `{"v":1}`)
	writeFile(t, ws, ".git/HEAD", "ref: refs/heads/main\n")
	writeFile(t, ws, "app/app_test.go", `package app
import (
	"os"
	"path/filepath"
	"testing"
)
func TestVCSDirsExcludedFromSandbox(t *testing.T) {
	if _, err := os.Stat(filepath.Join("..", ".gs", "custom.json")); !os.IsNotExist(err) {
		t.Fatalf("expected ../.gs/custom.json to be hidden from sandbox, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join("..", ".git", "HEAD")); !os.IsNotExist(err) {
		t.Fatalf("expected ../.git/HEAD to be hidden from sandbox, got err=%v", err)
	}
}
`)

	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
	ctx := context.Background()
	opts := engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	}

	res1, err := eng.RunBuild(ctx, opts)
	if err != nil || res1.Report.Summary.Status != "passed" || res1.Report.Summary.Coverage != "full" {
		t.Fatalf("Run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
	}

	// Mutate both .gs/custom.json and .git/HEAD on host -> cached strict run AND NoCache fresh run MUST agree (both pass!).
	writeFile(t, ws, ".gs/custom.json", `{"v":2}`)
	writeFile(t, ws, ".git/HEAD", "ref: refs/heads/other\n")

	resCached, err := eng.RunBuild(ctx, opts)
	if err != nil || resCached.Report.Summary.Status != "passed" || resCached.Report.Summary.TargetsCached != 1 {
		t.Fatalf("cached run after .gs/.git edit expected passed/cached=1, got err=%v summary=%+v", err, resCached.Report.Summary)
	}
	noCacheOpts := opts
	noCacheOpts.NoCache = true
	resFresh, err := eng.RunBuild(ctx, noCacheOpts)
	if err != nil || resFresh.Report.Summary.Status != "passed" {
		t.Fatalf("fresh NoCache run after .gs/.git edit MUST agree (pass), got err=%v summary=%+v", err, resFresh.Report.Summary)
	}
}

// TestV12_HostGoPathAndPersistentGoCacheNotVisibleToStrictSandbox reproduces Thread 3:
//  1. Default SandboxExecutor hides host $GOPATH/config.txt (uses fresh /tmp/gopath)
//     and uses fresh ephemeral /tmp/gocache so host mutations never cause cache/fresh divergence.
//  2. Configuring a persistent SandboxExecutor.GoCacheDir withholds strict isolation
//     so strict mode always executes fresh (`unisolated_runtime_inputs`).
func TestV12_HostGoPathAndPersistentGoCacheNotVisibleToStrictSandbox(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}

	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	hostGoPath := filepath.Join(parent, "host-gopath")
	if err := os.MkdirAll(hostGoPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostGoPath, "config.txt"), []byte("host-v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	writeFile(t, ws, "go.mod", "module example.com/hermetic\n\ngo 1.24\n")
	writeFile(t, ws, "app/app_test.go", `package app
import (
	"os"
	"path/filepath"
	"testing"
)
func TestHostGoPathAndGoCacheHidden(t *testing.T) {
	if gp := os.Getenv("GOPATH"); gp != "/tmp/gopath" {
		t.Fatalf("expected isolated GOPATH=/tmp/gopath, got %q", gp)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("GOPATH"), "config.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected $GOPATH/config.txt not to exist, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("GOCACHE"), "fixture.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected $GOCACHE/fixture.txt not to exist, got err=%v", err)
	}
}
`)

	store, err := cache.OpenDiskStore(filepath.Join(parent, "actions"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Part A: Default SandboxExecutor with custom host GOPATH -> hidden inside sandbox.
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
	opts := engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false", "GOPATH": hostGoPath},
	}
	res1, err := eng.RunBuild(ctx, opts)
	if err != nil || res1.Report.Summary.Status != "passed" || res1.Report.Summary.Coverage != "full" {
		t.Fatalf("Part A run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
	}
	// Mutate host $GOPATH/config.txt -> both cached and fresh NoCache runs MUST pass identically!
	if err := os.WriteFile(filepath.Join(hostGoPath, "config.txt"), []byte("host-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := eng.RunBuild(ctx, opts)
	if err != nil || res2.Report.Summary.Status != "passed" || res2.Report.Summary.TargetsCached != 1 {
		t.Fatalf("Part A run 2 expected passed/cached=1, got err=%v summary=%+v", err, res2.Report.Summary)
	}
	noCacheOpts := opts
	noCacheOpts.NoCache = true
	resFresh, err := eng.RunBuild(ctx, noCacheOpts)
	if err != nil || resFresh.Report.Summary.Status != "passed" {
		t.Fatalf("Part A fresh run MUST agree (pass), got err=%v summary=%+v", err, resFresh.Report.Summary)
	}

	// Part B: SandboxExecutor configured with persistent GoCacheDir containing fixture.txt
	// MUST withhold strict reuse (`unisolated_runtime_inputs`), never returning a stale exact_hit.
	persistGoCache := filepath.Join(parent, "persist-gocache")
	if err := os.MkdirAll(persistGoCache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(persistGoCache, "fixture.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	sbPersist := buildexec.NewSandboxExecutor()
	sbPersist.GoCacheDir = persistGoCache
	if sbPersist.FilesystemIsolated() || sbPersist.IsolationPolicy() != "" {
		t.Fatalf("persistent GoCacheDir MUST withhold strict isolation")
	}
	writeFile(t, ws, "app/app_test.go", `package app
import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)
func TestReadsGoCacheFixture(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(os.Getenv("GOCACHE"), "fixture.txt"))
	if err != nil || strings.TrimSpace(string(b)) != "ok" {
		t.Fatalf("expected ok, got %q err=%v", string(b), err)
	}
}
`)
	persistStore, err := cache.OpenDiskStore(filepath.Join(parent, "persist-actions"))
	if err != nil {
		t.Fatal(err)
	}
	persistEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, persistStore, sbPersist)
	p1, err := persistEng.RunBuild(ctx, opts)
	if err != nil || p1.Report.Summary.Status != "passed" {
		t.Fatalf("Part B run 1 expected pass, got err=%v summary=%+v", err, p1.Report.Summary)
	}
	// Mutate $GOCACHE/fixture.txt -> strict run MUST re-execute (not cache hit) and fail!
	if err := os.WriteFile(filepath.Join(persistGoCache, "fixture.txt"), []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	p2, err := persistEng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("Part B run 2 error: %v", err)
	}
	if p2.Report.Summary.Status != "failed" || p2.Plan.ByAddr["//demo/app:test"].ReuseDecision.Code != "unisolated_runtime_inputs" {
		t.Fatalf("Part B run 2 MUST withhold strict reuse (unisolated_runtime_inputs) and fail, got status=%s decision=%+v",
			p2.Report.Summary.Status, p2.Plan.ByAddr["//demo/app:test"].ReuseDecision)
	}
}

// TestV12_TraceDepsMtimeNormalizationAndEnforcedTreeDigestInStrict reproduces Thread 4:
// Materializing the sandbox tree normalizes file/dir mtimes to ImmutableTreeEpoch
// and strict keys retain WorkspaceSnapshotDigest even when `--trace-deps` is enabled,
// so mutating host mtime never causes strict cached and NoCache sandbox runs to diverge.
func TestV12_TraceDepsMtimeNormalizationAndEnforcedTreeDigestInStrict(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	requireLiveStrace(t)

	ws := filepath.Join(t.TempDir(), "ws")
	writeFile(t, ws, "go.mod", "module example.com/mtimenorm\n\ngo 1.24\n")
	writeFile(t, ws, "runtime/marker.txt", "marker\n")
	writeFile(t, ws, "app/app_test.go", `package app
import (
	"os"
	"path/filepath"
	"testing"
	"time"
)
func TestMarkerNormalizedMtime(t *testing.T) {
	info, err := os.Stat(filepath.Join("..", "runtime", "marker.txt"))
	if err != nil {
		t.Fatalf("stat marker: %v", err)
	}
	want := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if !info.ModTime().UTC().Equal(want) {
		t.Fatalf("expected normalized mtime %s, got %s", want, info.ModTime().UTC())
	}
}
`)

	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
	ctx := context.Background()
	opts := engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		TraceDeps:     true,
		Patterns:      []string{"//demo/app:test"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	}

	res1, err := eng.RunBuild(ctx, opts)
	if err != nil || res1.Report.Summary.Status != "passed" || res1.Report.Summary.Coverage != "full" {
		t.Fatalf("Run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
	}
	if res1.Plan.ByAddr["//demo/app:test"].KeyInputs.WorkspaceSnapshotDigest == "" {
		t.Fatalf("strict traced key MUST retain enforced WorkspaceSnapshotDigest")
	}

	// Mutate ONLY host mtime of runtime/marker.txt.
	newTime := time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(ws, "runtime", "marker.txt"), newTime, newTime); err != nil {
		t.Fatal(err)
	}

	// Both strict cached run AND NoCache fresh run MUST agree (both pass with normalized mtime!).
	resCached, err := eng.RunBuild(ctx, opts)
	if err != nil || resCached.Report.Summary.Status != "passed" || resCached.Report.Summary.TargetsCached != 1 {
		t.Fatalf("cached run after mtime change expected passed/cached=1, got err=%v summary=%+v", err, resCached.Report.Summary)
	}
	noCacheOpts := opts
	noCacheOpts.NoCache = true
	resFresh, err := eng.RunBuild(ctx, noCacheOpts)
	if err != nil || resFresh.Report.Summary.Status != "passed" {
		t.Fatalf("fresh NoCache run after mtime change MUST agree (pass), got err=%v summary=%+v", err, resFresh.Report.Summary)
	}
}

// TestV12_ExternalCallerIsolationCannotSatisfyRealLinuxSandbox reproduces Thread 5:
// LocalExecutor + RunOptions.FilesystemIsolated=true stamps IsolationPolicyExternalCaller,
// which MUST NOT satisfy a subsequent real SandboxExecutor (IsolationPolicyLinuxSandboxV4)
// sharing the same Action CAS store.
func TestV12_ExternalCallerIsolationCannotSatisfyRealLinuxSandbox(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}

	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	if err := os.WriteFile(filepath.Join(parent, "sibling.txt"), []byte("host-sibling\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/isosep\n\ngo 1.24\n")
	writeFile(t, ws, "app/app_test.go", `package app
import (
	"os"
	"path/filepath"
	"testing"
)
func TestReadsSiblingOutsideSlice(t *testing.T) {
	if _, err := os.ReadFile(filepath.Join("..", "..", "sibling.txt")); err != nil {
		t.Fatalf("cannot read sibling.txt: %v", err)
	}
}
`)

	store, err := cache.OpenDiskStore(filepath.Join(parent, "actions"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. LocalExecutor with caller-declared FilesystemIsolated=true passes because sibling.txt is visible on host.
	localEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	resLocal, err := localEng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot:      ws,
		Account:            "demo",
		Scope:              "main",
		Tier:               1,
		Strict:             true,
		FilesystemIsolated: true,
		Patterns:           []string{"//demo/app:test"},
		ExtraEnv:           map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || resLocal.Report.Summary.Status != "passed" {
		t.Fatalf("LocalExecutor run expected pass, got err=%v summary=%+v", err, resLocal.Report.Summary)
	}
	if resLocal.Settings.IsolationPolicy != buildexec.IsolationPolicyExternalCaller {
		t.Fatalf("expected external caller isolation policy %q, got %q", buildexec.IsolationPolicyExternalCaller, resLocal.Settings.IsolationPolicy)
	}

	// 2. Real SandboxExecutor sharing the SAME store MUST NOT hit the LocalExecutor cache entry;
	//    it MUST execute inside the real sandbox and FAIL because sibling.txt is hidden!
	sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
	resSB, err := sbEng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/app:test"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("SandboxExecutor run error: %v", err)
	}
	if resSB.Report.Summary.Status != "failed" || resSB.Report.Summary.TargetsCached != 0 {
		t.Fatalf("SandboxExecutor MUST NOT reuse external-caller-declared entry and MUST fail on hidden sibling; got %+v", resSB.Report.Summary)
	}

	// 3. Direct EvaluateReuseRead check confirms both cross-policy and stale v1 entries are rejected with isolation_policy_mismatch.
	sbPA := resSB.Plan.ByAddr["//demo/app:test"]
	fakeCross := &graph.ActionResult{
		SchemaVersion:          graph.ActionResultSchemaVersion,
		ActionKey:              sbPA.ActionKey,
		Target:                 "//demo/app:test",
		Kind:                   graph.KindTest,
		Scope:                  "main",
		ExitCode:               0,
		Coverage:               graph.CoverageFull,
		Evidence:               graph.EvidenceExecuted,
		InputCompleteness:      graph.InputsWholeWorkspace,
		FilesystemIsolated:     true,
		IsolationPolicy:        buildexec.IsolationPolicyExternalCaller,
		ExecutionPolicyVersion: graph.CurrentExecutionPolicyVersion,
	}
	decCross := graph.EvaluateReuseRead(graph.ReuseReadRequest{
		RequestedScope:          "main",
		Strict:                  true,
		FilesystemIsolated:      true,
		IsolationPolicy:         buildexec.IsolationPolicyLinuxSandboxV4,
		Target:                  sbPA.Target,
		ActionKey:               sbPA.ActionKey,
		KeyInputs:               sbPA.KeyInputs,
		WorkspaceSnapshotDigest: sbPA.KeyInputs.WorkspaceSnapshotDigest,
		Cached:                  fakeCross,
	})
	if decCross.Allowed || decCross.Code != "isolation_policy_mismatch" {
		t.Fatalf("expected isolation_policy_mismatch for cross-policy entry, got %+v", decCross)
	}

	fakeV1 := *fakeCross
	fakeV1.IsolationPolicy = buildexec.IsolationPolicyLinuxSandboxV4
	fakeV1.ExecutionPolicyVersion = 1
	decV1 := graph.EvaluateReuseRead(graph.ReuseReadRequest{
		RequestedScope:          "main",
		Strict:                  true,
		FilesystemIsolated:      true,
		IsolationPolicy:         buildexec.IsolationPolicyLinuxSandboxV4,
		Target:                  sbPA.Target,
		ActionKey:               sbPA.ActionKey,
		KeyInputs:               sbPA.KeyInputs,
		WorkspaceSnapshotDigest: sbPA.KeyInputs.WorkspaceSnapshotDigest,
		Cached:                  &fakeV1,
	})
	if decV1.Allowed || decV1.Code != "isolation_policy_mismatch" {
		t.Fatalf("expected isolation_policy_mismatch for pre-v2 ExecutionPolicyVersion=1 entry, got %+v", decV1)
	}
}
