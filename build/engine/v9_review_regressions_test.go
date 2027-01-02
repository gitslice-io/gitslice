package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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

// TestV9_PreUpgradeTracePolicyVersionRejected verifies that a pre-upgrade disk
// cache entry carrying InputCompleteness=="toolchain_and_traced" with valid-looking
// workspace observations (but missing/older TracePolicyVersion) is rejected by
// both LatestPassing and EvaluateReuseRead so mutated external files are caught.
func TestV9_PreUpgradeTracePolicyVersionRejected(t *testing.T) {
	requireLiveStrace(t)

	extDir := t.TempDir()
	extFile := filepath.Join(extDir, "external.txt")
	if err := os.WriteFile(extFile, []byte("good\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "actions")
	store, err := cache.OpenDiskStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/preupgrade\n\ngo 1.24\n")
	writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"strings"
	"testing"
)

func TestExternalPreUpgrade(t *testing.T) {
	b, err := os.ReadFile(`+"`"+extFile+"`"+`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "good" {
		t.Fatalf("expected good, got %q", string(b))
	}
}
`)

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()
	opts := engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		TraceDeps:     true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	}

	// Obtain the exact planned KeyInputs for //demo/app:test and build a
	// pre-upgrade v7-style passing traced entry (InputCompleteness=="toolchain_and_traced",
	// valid workspace ObservedReads, TracePolicyVersion==0) directly on disk.
	planOnly, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		TraceDeps:     true,
		ListOnly:      true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("ListOnly: %v", err)
	}
	pa := planOnly.Plan.ByAddr["//demo/app:test"]
	if pa == nil {
		t.Fatalf("missing //demo/app:test")
	}
	obsSnap, ok := workspace.SnapshotObservedDeps(ws, workspace.VFSTraceObservation{
		ReadPaths: []string{"go.mod", "app/app.go", "app/app_test.go"},
	})
	if !ok {
		t.Fatalf("SnapshotObservedDeps failed")
	}
	oldKeyInputs := pa.KeyInputs
	oldKeyInputs.ObservedReads = obsSnap.Reads
	oldKeyInputs.ObservedReaddirs = obsSnap.Readdirs
	oldKeyInputs.ObservedNegativeLookups = obsSnap.NegativeLookups
	oldKey := graph.ComputeActionKey(oldKeyInputs)

	oldEntry := &graph.ActionResult{
		SchemaVersion:     graph.ActionResultSchemaVersion,
		ActionKey:         oldKey,
		Target:            "//demo/app:test",
		Kind:              graph.KindTest,
		Scope:             "main",
		ExitCode:          0,
		Coverage:          graph.CoverageFull,
		Evidence:          graph.EvidenceExecuted,
		InputCompleteness: graph.InputsToolchainAndTraced,
		// TracePolicyVersion intentionally 0 (pre-v9 cache entry).
		ObservedReads: obsSnap.Reads,
		KeyInputs:     &oldKeyInputs,
	}
	// Direct EvaluateReuseRead MUST reject the incompatible trace policy version even under isolation.
	dec := graph.EvaluateReuseRead(graph.ReuseReadRequest{
		RequestedScope:          "main",
		Strict:                  true,
		FilesystemIsolated:      true,
		IsolationPolicy:         buildexec.IsolationPolicyExternalCaller,
		Target:                  pa.Target,
		ActionKey:               oldKey,
		KeyInputs:               oldKeyInputs,
		TraceVerified:           true,
		WorkspaceSnapshotDigest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Cached:                  oldEntry,
	})
	if dec.Allowed || dec.Code != "trace_policy_mismatch" {
		t.Fatalf("expected trace_policy_mismatch from EvaluateReuseRead, got %+v", dec)
	}

	// Write the pre-upgrade traced entry directly to disk in both scopes/ and latest/.
	oldBytes, err := graph.MarshalActionResult(oldEntry)
	if err != nil {
		t.Fatal(err)
	}
	hexKey := strings.TrimPrefix(oldKey, "sha256:")
	scopePath := filepath.Join(storeDir, "scopes", "main", hexKey[:2], hexKey+".json")
	if err := os.MkdirAll(filepath.Dir(scopePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scopePath, oldBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	tgtSum := sha256.Sum256([]byte("//demo/app:test"))
	latestPath := filepath.Join(storeDir, "latest", "main", hex.EncodeToString(tgtSum[:])+".json")
	if err := os.MkdirAll(filepath.Dir(latestPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(latestPath, oldBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// LatestPassing MUST reject the unversioned pre-upgrade trace entry.
	if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
		t.Fatalf("LatestPassing MUST reject pre-upgrade trace entry with TracePolicyVersion=0")
	}

	// Mutate ONLY the external file -> strict traced run MUST NOT reuse the old trace and MUST FAIL!
	if err := os.WriteFile(extFile, []byte("broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("RunBuild error: %v", err)
	}
	if res.Report.Summary.Status != "failed" || res.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("pre-upgrade trace entry MUST NOT satisfy strict traced run after external edit, got status=%s plan=%s decision=%+v",
			res.Report.Summary.Status, res.Plan.ByAddr["//demo/app:test"].Status, res.Plan.ByAddr["//demo/app:test"].ReuseDecision)
	}
}

// TestV9_ExternalMutableGoReplaceInvalidatesVetAndBuild verifies that a local
// `replace example.com/shared => ../shared` outside workspaceRoot fails closed
// (`InputsUncertain`, `CacheNone`) so mutating `../shared` fails both :vet and :build.
func TestV9_ExternalMutableGoReplaceInvalidatesVetAndBuild(t *testing.T) {
	parent := t.TempDir()
	sharedDir := filepath.Join(parent, "shared")
	ws := filepath.Join(parent, "app")
	writeFile(t, sharedDir, "go.mod", "module example.com/shared\n\ngo 1.24\n")
	writeFile(t, sharedDir, "shared.go", "package shared\n\nfunc Get() int { return 42 }\n")

	writeFile(t, ws, "go.mod", "module example.com/app\n\ngo 1.24\n\nrequire example.com/shared v0.0.0\n\nreplace example.com/shared => ../shared\n")
	writeFile(t, ws, "main.go", "package main\n\nimport (\n\t\"fmt\"\n\t\"example.com/shared\"\n)\n\nfunc main() {\n\tvar n int = shared.Get()\n\tfmt.Println(n)\n}\n")

	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()
	opts := engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          2,
		Strict:        true,
		ExtraEnv:      map[string]string{"GOWORK": "off", "GOFLAGS": "-buildvcs=false"},
	}

	res1, err := eng.RunBuild(ctx, opts)
	if err != nil || res1.Report.Summary.Status != "passed" {
		t.Fatalf("seed tier-2 build failed: err=%v summary=%+v", err, res1.Report.Summary)
	}

	// Mutate ../shared/shared.go return type from int to string.
	writeFile(t, sharedDir, "shared.go", "package shared\n\nfunc Get() string { return \"oops\" }\n")

	nativeCmd := exec.Command("go", "vet", "./...")
	nativeCmd.Dir = ws
	if nativeErr := nativeCmd.Run(); nativeErr == nil {
		t.Fatal("expected native `go vet ./...` to fail after external replace edit")
	}

	res2, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("second tier-2 build error: %v", err)
	}
	if res2.Report.Summary.Status != "failed" {
		t.Fatalf("mutating external local replace MUST fail strict tier-2 vet+build, got %+v", res2.Report.Summary)
	}
	for _, addr := range []string{"//demo:vet", "//demo:build"} {
		pa := res2.Plan.ByAddr[addr]
		if pa == nil || pa.Status != graph.StatusMiss {
			t.Fatalf("expected %s to execute (StatusMiss) under external local replace, got %+v", addr, pa)
		}
	}
}

// TestV9_ExternalENOENTAndGitHeadReadInTracedMode verifies:
//  1. Probing a missing external file outside workspace fails closed so creating
//     that file later causes the traced test to re-execute and fail.
//  2. Reading `.git/HEAD` inside workspace is captured in ObservedReads so
//     switching git branches invalidates the traced test and fails.
func TestV9_ExternalENOENTAndGitHeadReadInTracedMode(t *testing.T) {
	requireLiveStrace(t)
	ctx := context.Background()

	t.Run("external_enoent_override_fails_closed", func(t *testing.T) {
		extDir := t.TempDir()
		extAbsent := filepath.Join(extDir, "override.txt")

		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/extenoent\n\ngo 1.24\n")
		writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"testing"
)

func TestExternalAbsent(t *testing.T) {
	if _, err := os.Stat(`+"`"+extAbsent+"`"+`); err == nil {
		t.Fatalf("external override file must not exist")
	}
}
`)
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		opts := engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			TraceDeps:     true,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		}
		res1, err := eng.RunBuild(ctx, opts)
		if err != nil || res1.Report.Summary.Status != "passed" {
			t.Fatalf("run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
		}
		if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
			t.Fatalf("external ENOENT probe MUST NOT enter trusted LatestPassing")
		}

		// Create the previously absent external file -> MUST re-execute and FAIL!
		if err := os.WriteFile(extAbsent, []byte("now-present\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res2, err := eng.RunBuild(ctx, opts)
		if err != nil {
			t.Fatalf("run 2 error: %v", err)
		}
		if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
			t.Fatalf("creating external override file MUST fail traced run, got status=%s plan=%s",
				res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
		}
	})

	t.Run("git_head_read_inside_workspace_invalidates_on_branch_switch", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/githead\n\ngo 1.24\n")
		writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadsGitHead(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "refs/heads/main") {
		t.Fatalf("expected main branch in .git/HEAD, got %q", string(b))
	}
}
`)
		runGit(t, ws, "init", "-b", "main")
		runGit(t, ws, "add", ".")
		runGit(t, ws, "commit", "-m", "initial")

		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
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
		res1, err := eng.RunBuild(ctx, opts)
		if err != nil || res1.Report.Summary.Status != "passed" {
			t.Fatalf("run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
		}
		// Clean repeat should hit cache while .git/HEAD is unchanged.
		resHit, err := eng.RunBuild(ctx, opts)
		if err != nil || resHit.Plan.ByAddr["//demo/app:test"].Status != graph.StatusCached {
			t.Fatalf("expected cache hit while .git/HEAD unchanged, got err=%v status=%s decision=%+v",
				err, resHit.Plan.ByAddr["//demo/app:test"].Status, resHit.Plan.ByAddr["//demo/app:test"].ReuseDecision)
		}

		// Switch branch -> .git/HEAD changes -> MUST invalidate and FAIL!
		runGit(t, ws, "checkout", "-b", "feature-other")
		res2, err := eng.RunBuild(ctx, opts)
		if err != nil {
			t.Fatalf("run 2 error: %v", err)
		}
		if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
			t.Fatalf("switching git branch MUST invalidate traced .git/HEAD read and fail, got status=%s plan=%s",
				res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
		}
	})
}

// TestV9_MutableGOPATHFileReadInvalidatesTracedMode verifies that reading an
// arbitrary user file inside $GOPATH (outside pkg/mod) marks the trace incomplete
// so mutating $GOPATH/state.txt fails the next strict traced run.
func TestV9_MutableGOPATHFileReadInvalidatesTracedMode(t *testing.T) {
	requireLiveStrace(t)

	gopathDir := t.TempDir()
	stateFile := filepath.Join(gopathDir, "state.txt")
	if err := os.WriteFile(stateFile, []byte("good\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/gopathread\n\ngo 1.24\n")
	writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadsGOPATHState(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(os.Getenv("GOPATH"), "state.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "good" {
		t.Fatalf("expected good, got %q", string(b))
	}
}
`)

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()
	opts := engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		TraceDeps:     true,
		ExtraEnv:      map[string]string{"GOPATH": gopathDir, "GOFLAGS": "-buildvcs=false"},
	}

	res1, err := eng.RunBuild(ctx, opts)
	if err != nil || res1.Report.Summary.Status != "passed" {
		t.Fatalf("run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
	}
	if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
		t.Fatalf("reading mutable $GOPATH/state.txt MUST NOT enter trusted LatestPassing")
	}

	// Mutate $GOPATH/state.txt -> run 2 MUST re-execute and FAIL!
	if err := os.WriteFile(stateFile, []byte("broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("run 2 error: %v", err)
	}
	if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("mutating $GOPATH/state.txt MUST fail strict traced run, got status=%s plan=%s",
			res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
	}
}

// TestV9_NegativeLookupBeforeCreateOverlap verifies that a test requiring a
// workspace flag file to be absent and then creating it marks the trace
// incomplete (read/write overlap) so the next traced run fails once the flag exists.
func TestV9_NegativeLookupBeforeCreateOverlap(t *testing.T) {
	requireLiveStrace(t)

	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/negcreate\n\ngo 1.24\n")
	if err := os.MkdirAll(filepath.Join(ws, "runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRequiresAbsentThenCreates(t *testing.T) {
	flag := filepath.Join("..", "runtime", "once.flag")
	if _, err := os.Stat(flag); err == nil {
		t.Fatalf("once.flag must not already exist")
	}
	if err := os.WriteFile(flag, []byte("created\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}
`)

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()
	opts := engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		TraceDeps:     true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	}

	res1, err := eng.RunBuild(ctx, opts)
	if err != nil || res1.Report.Summary.Status != "passed" {
		t.Fatalf("run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
	}
	if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
		t.Fatalf("ENOENT-before-create overlap MUST NOT enter trusted LatestPassing")
	}
	artDir, ok := store.ArtifactDir("main", "//demo/app:test")
	if !ok {
		t.Fatalf("expected artifact dir for overlapped test")
	}
	rawTrace, err := os.ReadFile(filepath.Join(artDir, "trace.json"))
	if err != nil {
		t.Fatalf("read trace.json: %v", err)
	}
	var tr cache.ArtifactTraceRecord
	if err := json.Unmarshal(rawTrace, &tr); err != nil || !tr.TraceIncomplete || !strings.Contains(tr.TraceReason, "read/write overlap") {
		t.Fatalf("expected read/write overlap in trace.json, got %s", string(rawTrace))
	}

	// Run 2 (now runtime/once.flag exists!) MUST re-execute and FAIL!
	res2, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("run 2 error: %v", err)
	}
	if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("run 2 MUST re-execute and fail now that runtime/once.flag exists, got status=%s plan=%s",
			res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
	}
}

// TestV9_ChdirTargetDirectoryDependency verifies that os.Chdir("../runtime/gone")
// records the target directory as a traced dependency so removing that empty
// directory invalidates the traced cache hit and fails.
func TestV9_ChdirTargetDirectoryDependency(t *testing.T) {
	requireLiveStrace(t)

	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/chdirdep\n\ngo 1.24\n")
	goneDir := filepath.Join(ws, "runtime", "gone")
	if err := os.MkdirAll(goneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestChdirEmptyDir(t *testing.T) {
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(orig) }()
	if err := os.Chdir(filepath.Join("..", "runtime", "gone")); err != nil {
		t.Fatalf("chdir runtime/gone failed: %v", err)
	}
}
`)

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

	res1, err := eng.RunBuild(ctx, opts)
	if err != nil || res1.Report.Summary.Status != "passed" {
		t.Fatalf("run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
	}
	if exp1, eerr := eng.ExplainAction("main", "//demo/app:test", false); eerr == nil && exp1.TraceIncomplete {
		t.Fatalf("run 1 unexpectedly marked trace incomplete: reason=%q reads=%v negs=%v", exp1.TraceReason, exp1.ObservedReads, exp1.ObservedNegativeLookups)
	}
	// Repeat run should hit cache while runtime/gone exists.
	resHit, err := eng.RunBuild(ctx, opts)
	if err != nil || resHit.Plan.ByAddr["//demo/app:test"].Status != graph.StatusCached {
		t.Fatalf("expected cache hit while runtime/gone exists, got err=%v status=%s decision=%+v",
			err, resHit.Plan.ByAddr["//demo/app:test"].Status, resHit.Plan.ByAddr["//demo/app:test"].ReuseDecision)
	}

	// Remove empty directory runtime/gone -> MUST invalidate and FAIL!
	if err := os.Remove(goneDir); err != nil {
		t.Fatal(err)
	}
	res2, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("run 2 error: %v", err)
	}
	if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("removing chdir target directory MUST invalidate and fail, got status=%s plan=%s",
			res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
	}
}

// TestV9_FastModeUnisolatedHitReportedPartialNotVerified verifies that in default
// fast mode (Strict=false, TraceDeps=false) on an unisolated local host, reusing
// a cached untraced test hit MUST be reported as coverage="partial" and excluded
// from VerifiedChecks (never passed/full with 2/2 verified).
func TestV9_FastModeUnisolatedHitReportedPartialNotVerified(t *testing.T) {
	extDir := t.TempDir()
	extFile := filepath.Join(extDir, "ext.txt")
	if err := os.WriteFile(extFile, []byte("good\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/fastcov\n\ngo 1.24\n")
	writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"strings"
	"testing"
)

func TestReadsExternalInFastMode(t *testing.T) {
	b, err := os.ReadFile(`+"`"+extFile+"`"+`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "good" {
		t.Fatalf("expected good, got %q", string(b))
	}
}
`)

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()
	fastOpts := engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        false,
		TraceDeps:     false,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	}

	// Run 1 (cold): executes both :vet and :test -> full coverage.
	res1, err := eng.RunBuild(ctx, fastOpts)
	if err != nil || res1.Report.Summary.Status != "passed" || res1.Report.Summary.Coverage != "full" {
		t.Fatalf("cold run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
	}

	// Mutate external file, then re-run fast mode (Strict=false, TraceDeps=false).
	if err := os.WriteFile(extFile, []byte("broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := eng.RunBuild(ctx, fastOpts)
	if err != nil {
		t.Fatalf("fast run 2 error: %v", err)
	}
	if res2.Report.Summary.Coverage != "partial" {
		t.Fatalf("fast-mode unisolated cache hit MUST report coverage=partial (never full), got %+v", res2.Report.Summary)
	}
	if res2.Report.Summary.VerifiedChecks >= res2.Report.Summary.RequiredChecks {
		t.Fatalf("fast-mode unisolated cache hit MUST exclude speculative test hit from VerifiedChecks, got %+v", res2.Report.Summary)
	}
	paTest := res2.Plan.ByAddr["//demo/app:test"]
	if paTest == nil || !paTest.ReuseDecision.Speculative || paTest.ReuseDecision.Code != "speculative_unisolated_hit" {
		t.Fatalf("expected speculative_unisolated_hit decision on //demo/app:test, got %+v", paTest)
	}
	hasOmittedTest := slices.ContainsFunc(res2.Report.Summary.OmittedChecks, func(c string) bool {
		return strings.HasPrefix(c, "//demo/app:test@")
	})
	if !hasOmittedTest {
		t.Fatalf("expected //demo/app:test in OmittedChecks, got %v", res2.Report.Summary.OmittedChecks)
	}

	// Strict run immediately catches the broken external file!
	strictOpts := fastOpts
	strictOpts.Strict = true
	resStrict, err := eng.RunBuild(ctx, strictOpts)
	if err != nil {
		t.Fatalf("strict run error: %v", err)
	}
	if resStrict.Report.Summary.Status != "failed" {
		t.Fatalf("strict run MUST catch mutated external file, got %+v", resStrict.Report.Summary)
	}
}
