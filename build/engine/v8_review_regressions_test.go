package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

// TestV8_BrokenGoModFailsStrictAndMatchesNative verifies that malformed or
// missing-module go.mod files never disappear into a 0/0 passed/full result,
// both solo and alongside a healthy Go module.
func TestV8_BrokenGoModFailsStrictAndMatchesNative(t *testing.T) {
	ctx := context.Background()

	t.Run("solo_broken_gomod", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "go 1.24\n")
		writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() int { return 1 }\n")

		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		nativeCmd := exec.Command("go", "vet", "./...")
		nativeCmd.Dir = ws
		nativeOut, nativeErr := nativeCmd.CombinedOutput()
		if nativeErr == nil {
			t.Fatalf("expected native `go vet ./...` to fail on broken go.mod, output=%s", string(nativeOut))
		}

		for _, noCache := range []bool{false, true} {
			res, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "main",
				Tier:          0,
				Strict:        true,
				NoCache:       noCache,
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil {
				t.Fatalf("RunBuild(noCache=%v): %v", noCache, err)
			}
			if res.Report.Summary.Status != "failed" {
				t.Fatalf("broken go.mod MUST fail (noCache=%v), got summary=%+v", noCache, res.Report.Summary)
			}
			if res.Report.Summary.RequiredChecks == 0 || res.Report.Summary.TargetsTotal == 0 {
				t.Fatalf("broken go.mod MUST report nonzero required checks (noCache=%v), got %+v", noCache, res.Report.Summary)
			}
			joined := collectReportText(res)
			if !strings.Contains(joined, "go.mod") {
				t.Fatalf("expected diagnostics/output to surface go.mod (noCache=%v), got: %s", noCache, joined)
			}
		}
	})

	t.Run("broken_module_alongside_healthy_module", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "good/go.mod", "module example.com/good\n\ngo 1.24\n")
		writeFile(t, ws, "good/p/p.go", "package p\n\nfunc OK() int { return 1 }\n")
		writeFile(t, ws, "bad/go.mod", "go 1.24\n")
		writeFile(t, ws, "bad/q/q.go", "package q\n\nfunc Q() int { return 2 }\n")

		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		for _, noCache := range []bool{false, true} {
			res, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "main",
				Tier:          0,
				Strict:        true,
				NoCache:       noCache,
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil {
				t.Fatalf("RunBuild(noCache=%v): %v", noCache, err)
			}
			if res.Report.Summary.Status != "failed" {
				t.Fatalf("broken module alongside healthy module MUST fail (noCache=%v), got %+v", noCache, res.Report.Summary)
			}
			if res.Report.Summary.RequiredChecks < 2 {
				t.Fatalf("expected checks for both good and bad modules (noCache=%v), got %+v", noCache, res.Report.Summary)
			}
			joined := collectReportText(res)
			if !strings.Contains(joined, "go.mod") {
				t.Fatalf("expected diagnostics/output to surface go.mod (noCache=%v), got: %s", noCache, joined)
			}
		}
	})
}

func collectReportText(res *engine.RunResult) string {
	var b strings.Builder
	for _, d := range res.Report.RootDiagnostics {
		b.WriteString(d.Path)
		b.WriteString(" ")
		b.WriteString(d.Message)
		b.WriteString("\n")
	}
	for _, h := range res.Report.ActionHandles {
		b.WriteString(h.Target)
		b.WriteString(" ")
		b.WriteString(h.ReuseReason)
		b.WriteString("\n")
		if h.ArtifactDir != "" {
			if raw, err := os.ReadFile(filepath.Join(h.ArtifactDir, "output.log")); err == nil {
				b.Write(raw)
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}

// TestV8_PerModuleReplaceIsolationUnderGOWORKOff verifies that independent Go
// modules under GOWORK=off with conflicting local replace directives resolve
// dependencies strictly from their own `go list` invocation.
func TestV8_PerModuleReplaceIsolationUnderGOWORKOff(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, ws, "liba/go.mod", "module example.com/shared\n\ngo 1.24\n")
	writeFile(t, ws, "liba/shared.go", "package shared\n\nfunc Get() int { return 1 }\n")
	writeFile(t, ws, "libb/go.mod", "module example.com/shared\n\ngo 1.24\n")
	writeFile(t, ws, "libb/shared.go", "package shared\n\nfunc Get() int { return 2 }\n")

	writeFile(t, ws, "moda/go.mod", "module example.com/moda\n\ngo 1.24\n\nrequire example.com/shared v0.0.0\n\nreplace example.com/shared => ../liba\n")
	writeFile(t, ws, "moda/a.go", "package moda\n\nimport \"example.com/shared\"\n\nfunc A() int { return shared.Get() }\n")

	writeFile(t, ws, "modb/go.mod", "module example.com/modb\n\ngo 1.24\n\nrequire example.com/shared v0.0.0\n\nreplace example.com/shared => ../libb\n")
	writeFile(t, ws, "modb/b.go", "package modb\n\nimport \"example.com/shared\"\n\nfunc B() int { return shared.Get() }\n")

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()
	opts := engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          0,
		Strict:        true,
		ExtraEnv:      map[string]string{"GOWORK": "off", "GOFLAGS": "-buildvcs=false"},
	}

	res1, err := eng.RunBuild(ctx, opts)
	if err != nil || res1.Report.Summary.Status != "passed" {
		t.Fatalf("seed build failed: err=%v summary=%+v", err, res1.Report.Summary)
	}

	// Break libb/shared.go return type from int to string: breaks modb, NOT moda.
	writeFile(t, ws, "libb/shared.go", "package shared\n\nfunc Get() string { return \"two\" }\n")

	res2, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("second build error: %v", err)
	}
	if res2.Report.Summary.Status != "failed" {
		t.Fatalf("breaking libb MUST fail modb:vet in strict Tier 0, got %+v", res2.Report.Summary)
	}
	if res2.Plan.ByAddr["//demo/modb:vet"].Status != graph.StatusMiss {
		t.Fatalf("expected //demo/modb:vet to invalidate (StatusMiss), got %s", res2.Plan.ByAddr["//demo/modb:vet"].Status)
	}
	if res2.Plan.ByAddr["//demo/moda:vet"].Status != graph.StatusCached {
		t.Fatalf("expected unaffected //demo/moda:vet to stay cached, got %s (%+v)",
			res2.Plan.ByAddr["//demo/moda:vet"].Status, res2.Plan.ByAddr["//demo/moda:vet"].ReuseDecision)
	}
}

type completenessTestAdapter struct {
	lang.BasePlugin
}

func (completenessTestAdapter) Name() string { return "custom-completeness-test" }

func (completenessTestAdapter) Discover(ctx lang.DiscoverContext, g *graph.Graph) error {
	if _, err := os.Stat(filepath.Join(ctx.WorkspaceRoot, "custom.marker")); err != nil {
		return nil
	}
	// Target 1: OMITS InputCompleteness (must default to InputsUncertain and be denied reuse).
	g.AddTarget(&graph.Target{
		Address:   "//" + ctx.Account + "/omitted:check",
		Language:  "custom-completeness-test",
		Kind:      graph.KindVet,
		Command:   []string{"/bin/sh", "-c", "echo omitted-ran"},
		Inputs:    []string{"custom.marker"},
		CacheMode: graph.CacheStrict,
		// InputCompleteness intentionally omitted ("")!
	})
	// Target 2: Control target explicitly declaring InputsToolchainStatic.
	g.AddTarget(&graph.Target{
		Address:           "//" + ctx.Account + "/explicit:check",
		Language:          "custom-completeness-test",
		Kind:              graph.KindVet,
		Command:           []string{"/bin/sh", "-c", "echo explicit-ran"},
		Inputs:            []string{"custom.marker"},
		CacheMode:         graph.CacheStrict,
		InputCompleteness: graph.InputsToolchainStatic,
	})
	return nil
}

// TestV8_MissingCompletenessUpgradeAndNonGoNpmFixture verifies:
//  1. A seeded legacy cache entry with empty InputCompleteness and an adapter
//     omitting InputCompleteness are denied trusted reuse on both runs, still
//     execute and explain why reuse was denied, and do not pollute LatestPassing,
//     while an explicit InputsToolchainStatic control target gets exact_hit.
//  2. A non-Go npm target running `node check.js` that reads `cases.txt` cannot
//     silently opt into trusted reuse and catches committed edits to `cases.txt`.
func TestV8_MissingCompletenessUpgradeAndNonGoNpmFixture(t *testing.T) {
	ctx := context.Background()

	t.Run("legacy_empty_completeness_and_omitted_adapter_denied_while_control_caches", func(t *testing.T) {
		ws := t.TempDir()
		writeFile(t, ws, "custom.marker", "v1\n")
		storeDir := filepath.Join(t.TempDir(), "actions")
		store, err := cache.OpenDiskStore(storeDir)
		if err != nil {
			t.Fatal(err)
		}
		reg := lang.NewRegistry()
		reg.Register(completenessTestAdapter{})
		eng := engine.New(reg, workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		opts := engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
		}

		// Plan first to obtain exact ActionKey for //demo/omitted:check.
		planRes, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			ListOnly:      true,
		})
		if err != nil {
			t.Fatalf("ListOnly plan: %v", err)
		}
		omittedPA := planRes.Plan.ByAddr["//demo/omitted:check"]
		if omittedPA == nil {
			t.Fatalf("missing //demo/omitted:check")
		}
		legacyKeyCopy := omittedPA.KeyInputs
		legacyPass := &graph.ActionResult{
			SchemaVersion: graph.ActionResultSchemaVersion,
			ActionKey:     omittedPA.ActionKey,
			Target:        "//demo/omitted:check",
			Kind:          graph.KindVet,
			Scope:         "main",
			ExitCode:      0,
			Coverage:      graph.CoverageFull,
			Evidence:      graph.EvidenceExecuted,
			// InputCompleteness intentionally empty to simulate a pre-v8 legacy cache entry.
			KeyInputs: &legacyKeyCopy,
		}
		// 1. Write-side enforcement: store.Put MUST refuse to persist a passing result with empty completeness.
		if err := store.Put("main", legacyPass); err == nil {
			t.Fatalf("expected store.Put to refuse passing result with empty InputCompleteness")
		}
		// 2. Simulate an upgraded disk cache that already contains a pre-v8 legacy entry on disk.
		if err := store.SaveLastReport("legacy-init", "main", []byte("{}")); err != nil {
			t.Fatal(err)
		}
		legacyBytes, err := graph.MarshalActionResult(legacyPass)
		if err != nil {
			t.Fatal(err)
		}
		hexKey := strings.TrimPrefix(omittedPA.ActionKey, "sha256:")
		dataDir := filepath.Join(storeDir, ".gs-action-cache-v1")
		legacyScopePath := filepath.Join(dataDir, "scopes", "main", hexKey[:2], hexKey+".json")
		if err := os.MkdirAll(filepath.Dir(legacyScopePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(legacyScopePath, legacyBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		tgtSum := sha256.Sum256([]byte("//demo/omitted:check"))
		legacyLatestPath := filepath.Join(dataDir, "latest", "main", hex.EncodeToString(tgtSum[:])+".json")
		if err := os.MkdirAll(filepath.Dir(legacyLatestPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(legacyLatestPath, legacyBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		// Even before running, LatestPassing MUST ignore the legacy empty-completeness entry on disk.
		if _, ok := store.LatestPassing("main", "//demo/omitted:check"); ok {
			t.Fatalf("LatestPassing MUST reject pre-upgrade legacy cache entry with empty InputCompleteness")
		}

		// Run 1: legacy cache entry MUST be rejected; both targets execute.
		res1, err := eng.RunBuild(ctx, opts)
		if err != nil || res1.Report.Summary.Status != "passed" {
			t.Fatalf("run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
		}
		if res1.Plan.ByAddr["//demo/omitted:check"].Status != graph.StatusMiss {
			t.Fatalf("run 1 MUST execute omitted-completeness target despite legacy cache entry, got %+v", res1.Plan.ByAddr["//demo/omitted:check"])
		}
		if res1.Plan.ByAddr["//demo/omitted:check"].ReuseDecision.Code != "uncertain_inputs" {
			t.Fatalf("expected uncertain_inputs denial on run 1, got %+v", res1.Plan.ByAddr["//demo/omitted:check"].ReuseDecision)
		}
		// Must not be promoted to LatestPassing.
		if _, ok := store.LatestPassing("main", "//demo/omitted:check"); ok {
			t.Fatalf("omitted-completeness target must NOT be trusted by LatestPassing")
		}
		// ExplainAction must still work from the artifact bundle and explain why reuse was denied.
		exp1, err := eng.ExplainAction("main", "//demo/omitted:check", false)
		if err != nil {
			t.Fatalf("ExplainAction omitted target: %v", err)
		}
		if exp1.ReuseCode != "uncertain_inputs" || exp1.ReuseReason == "" {
			t.Fatalf("expected ExplainAction to surface uncertain_inputs denial, got code=%q reason=%q", exp1.ReuseCode, exp1.ReuseReason)
		}

		// Run 2: omitted target STILL executes (not cached), while explicit control gets exact_hit!
		res2, err := eng.RunBuild(ctx, opts)
		if err != nil || res2.Report.Summary.Status != "passed" {
			t.Fatalf("run 2 failed: err=%v summary=%+v", err, res2.Report.Summary)
		}
		if res2.Plan.ByAddr["//demo/omitted:check"].Status != graph.StatusMiss || res2.Plan.ByAddr["//demo/omitted:check"].ReuseDecision.Code != "uncertain_inputs" {
			t.Fatalf("run 2 MUST re-execute omitted-completeness target with uncertain_inputs, got status=%s decision=%+v",
				res2.Plan.ByAddr["//demo/omitted:check"].Status, res2.Plan.ByAddr["//demo/omitted:check"].ReuseDecision)
		}
		if res2.Plan.ByAddr["//demo/explicit:check"].Status != graph.StatusCached || res2.Plan.ByAddr["//demo/explicit:check"].ReuseDecision.Code != "exact_hit" {
			t.Fatalf("control target with explicit InputsToolchainStatic MUST get exact_hit on run 2, got status=%s decision=%+v",
				res2.Plan.ByAddr["//demo/explicit:check"].Status, res2.Plan.ByAddr["//demo/explicit:check"].ReuseDecision)
		}
	})

	t.Run("non_go_npm_fixture_committed_edit_fails_strict", func(t *testing.T) {
		if _, err := exec.LookPath("node"); err != nil {
			t.Skip("node not installed in PATH")
		}
		if _, err := exec.LookPath("npm"); err != nil {
			t.Skip("npm not installed in PATH")
		}
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "package.json", `{
  "name": "npm-runtime-fixture",
  "version": "1.0.0",
  "scripts": {
    "test": "node check.js"
  }
}
`)
		writeFile(t, ws, "cases.txt", "expected-ok\n")
		writeFile(t, ws, "check.js", `const fs = require('fs');
const val = fs.readFileSync('cases.txt', 'utf8').trim();
if (val !== 'expected-ok') {
  console.error('unexpected cases.txt:', val);
  process.exit(1);
}
console.log('cases ok');
`)
		runGit(t, ws, "init")
		runGit(t, ws, "add", ".")
		runGit(t, ws, "commit", "-m", "initial npm fixture")

		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		res1, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
		})
		if err != nil || res1.Report.Summary.Status != "passed" {
			t.Fatalf("seed npm run failed: err=%v summary=%+v", err, res1.Report.Summary)
		}

		// Edit cases.txt and commit so working-tree git diff is empty.
		writeFile(t, ws, "cases.txt", "broken-after-commit\n")
		runGit(t, ws, "add", "cases.txt")
		runGit(t, ws, "commit", "-m", "break cases.txt")

		nativeCmd := exec.Command("node", "check.js")
		nativeCmd.Dir = ws
		if nativeErr := nativeCmd.Run(); nativeErr == nil {
			t.Fatal("expected native `node check.js` to fail after cases.txt edit")
		}

		for _, noCache := range []bool{false, true} {
			res2, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "main",
				Tier:          1,
				AffectedOnly:  true,
				Strict:        true,
				NoCache:       noCache,
			})
			if err != nil {
				t.Fatalf("npm strict run (noCache=%v) error: %v", noCache, err)
			}
			if res2.Report.Summary.Status != "failed" {
				t.Fatalf("committed cases.txt edit MUST fail strict npm verification (noCache=%v), got %+v", noCache, res2.Report.Summary)
			}
		}
	})
}

// TestV8_WholeWorkspaceTargetDirIncludedInSnapshot verifies that readable
// directories named `target/` in a non-Rust workspace are NOT skipped by
// ComputeWorkspaceSnapshotDigest.
func TestV8_WholeWorkspaceTargetDirIncludedInSnapshot(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/targetdir\n\ngo 1.24\n")
	writeFile(t, ws, "target/flag.txt", "good\n")
	writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadsTargetFlag(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "target", "flag.txt"))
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

	// Seed fast cache (which relies on whole-workspace snapshot for untraced Go tests).
	res1, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        false,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || res1.Report.Summary.Status != "passed" {
		t.Fatalf("seed run failed: err=%v summary=%+v", err, res1.Report.Summary)
	}

	// Mutate target/flag.txt and commit so working-tree diff is empty.
	writeFile(t, ws, "target/flag.txt", "broken\n")
	runGit(t, ws, "add", "target/flag.txt")
	runGit(t, ws, "commit", "-m", "break target/flag.txt")

	for _, strict := range []bool{false, true} {
		res2, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			AffectedOnly:  true,
			Strict:        strict,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("run (strict=%v) error: %v", strict, err)
		}
		if res2.Report.Summary.Status != "failed" {
			t.Fatalf("editing target/flag.txt MUST invalidate and fail (strict=%v), got %+v", strict, res2.Report.Summary)
		}
	}
}

// TestV8_EmptyDirectoryExistenceInvalidatesBothTracedAndUntraced verifies that
// removing an empty directory inspected only via os.Stat (no os.ReadDir)
// invalidates BOTH untraced (InputsWholeWorkspace) and traced (--trace-deps)
// cache keys and catches the failure.
func TestV8_EmptyDirectoryExistenceInvalidatesBothTracedAndUntraced(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, strict, traceDeps bool) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/emptydir\n\ngo 1.24\n")
		reqDir := filepath.Join(ws, "runtime", "required")
		if err := os.MkdirAll(reqDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRequiresEmptyDir(t *testing.T) {
	info, err := os.Stat(filepath.Join("..", "runtime", "required"))
	if err != nil || !info.IsDir() {
		t.Fatalf("required empty directory missing: info=%v err=%v", info, err)
	}
}
`)
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		opts := engine.RunOptions{
			WorkspaceRoot:      ws,
			Account:            "demo",
			Scope:              "main",
			Tier:               1,
			Strict:             strict,
			TraceDeps:          traceDeps,
			FilesystemIsolated: strict && traceDeps,
			ExtraEnv:           map[string]string{"GOFLAGS": "-buildvcs=false"},
		}
		res1, err := eng.RunBuild(ctx, opts)
		if err != nil || res1.Report.Summary.Status != "passed" {
			t.Fatalf("seed run failed: err=%v summary=%+v", err, res1.Report.Summary)
		}
		// Repeat run should hit cache while empty directory is still present.
		resHit, err := eng.RunBuild(ctx, opts)
		if err != nil || resHit.Plan.ByAddr["//demo/app:test"].Status != graph.StatusCached {
			t.Fatalf("expected cache hit while empty dir exists (strict=%v trace=%v), got err=%v status=%s decision=%+v",
				strict, traceDeps, err, resHit.Plan.ByAddr["//demo/app:test"].Status, resHit.Plan.ByAddr["//demo/app:test"].ReuseDecision)
		}

		// Remove the empty directory -> MUST invalidate and FAIL!
		if err := os.Remove(reqDir); err != nil {
			t.Fatal(err)
		}
		res2, err := eng.RunBuild(ctx, opts)
		if err != nil {
			t.Fatalf("post-remove run error: %v", err)
		}
		if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
			t.Fatalf("removing empty directory MUST invalidate and fail (strict=%v trace=%v), got status=%s plan=%s",
				strict, traceDeps, res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
		}
	}

	t.Run("untraced_whole_workspace", func(t *testing.T) {
		runCase(t, false, false)
	})
	t.Run("traced_strict", func(t *testing.T) {
		requireLiveStrace(t)
		runCase(t, true, true)
	})
}

// TestV8_ExternalHostFileReadDeniedInStrictTracedAndUntraced verifies that
// reading an external file outside workspaceRoot cannot produce a stale cached
// pass in strict mode — neither WITH --trace-deps (uncontrolled external read
// marks trace incomplete) nor WITHOUT --trace-deps (unisolated_runtime_inputs).
func TestV8_ExternalHostFileReadDeniedInStrictTracedAndUntraced(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, traceDeps bool) {
		extDir := t.TempDir()
		extFile := filepath.Join(extDir, "external-flag.txt")
		if err := os.WriteFile(extFile, []byte("good\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/extread\n\ngo 1.24\n")
		writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"strings"
	"testing"
)

func TestReadsExternalHostFile(t *testing.T) {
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
		opts := engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			TraceDeps:     traceDeps,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		}
		res1, err := eng.RunBuild(ctx, opts)
		if err != nil || res1.Report.Summary.Status != "passed" {
			t.Fatalf("run 1 failed (trace=%v): err=%v summary=%+v", traceDeps, err, res1.Report.Summary)
		}
		if traceDeps {
			// Traced run MUST mark trace incomplete and withhold LatestPassing.
			if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
				t.Fatalf("traced external read must NOT enter trusted LatestPassing")
			}
			artDir, ok := store.ArtifactDir("main", "//demo/app:test")
			if !ok {
				t.Fatalf("expected artifact dir for traced external read")
			}
			raw, err := os.ReadFile(filepath.Join(artDir, "trace.json"))
			if err != nil {
				t.Fatalf("read trace.json: %v", err)
			}
			var tr cache.ArtifactTraceRecord
			if err := json.Unmarshal(raw, &tr); err != nil || !tr.TraceIncomplete || !strings.Contains(tr.TraceReason, "uncontrolled external") {
				t.Fatalf("expected uncontrolled external access in trace.json, got %s", string(raw))
			}
		}

		// Mutate the external file outside workspace -> strict run 2 MUST re-execute and FAIL!
		if err := os.WriteFile(extFile, []byte("broken\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res2, err := eng.RunBuild(ctx, opts)
		if err != nil {
			t.Fatalf("run 2 error (trace=%v): %v", traceDeps, err)
		}
		if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
			t.Fatalf("mutating external host file MUST fail strict verification (trace=%v), got status=%s plan=%s decision=%+v",
				traceDeps, res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status, res2.Plan.ByAddr["//demo/app:test"].ReuseDecision)
		}
	}

	t.Run("untraced_strict_unisolated", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("traced_strict_strace", func(t *testing.T) {
		requireLiveStrace(t)
		runCase(t, true)
	})
}

// TestV8_ReadBeforeWriteOverlapMarksTraceIncomplete verifies that when a traced
// test reads a workspace file and writes the same bytes back to it, the trace is
// marked Incomplete (read/write overlap) so trusted reuse is denied and later
// edits to that file are never missed, while a read-only sibling test still caches.
func TestV8_ReadBeforeWriteOverlapMarksTraceIncomplete(t *testing.T) {
	requireLiveStrace(t)

	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/rwoverlap\n\ngo 1.24\n")
	writeFile(t, ws, "runtime/flag.txt", "good\n")
	writeFile(t, ws, "runtime/control.txt", "ctrl-ok\n")

	writeFile(t, ws, "overlap/overlap.go", "package overlap\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "overlap/overlap_test.go", `package overlap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadThenWriteSameBytesBack(t *testing.T) {
	p := filepath.Join("..", "runtime", "flag.txt")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "good" {
		t.Fatalf("expected good, got %q", string(b))
	}
	// Write identical bytes back: previously wiped runtime/flag.txt from readSet!
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
`)

	writeFile(t, ws, "ctrl/ctrl.go", "package ctrl\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "ctrl/ctrl_test.go", `package ctrl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadOnlyControl(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "runtime", "control.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "ctrl-ok" {
		t.Fatalf("expected ctrl-ok, got %q", string(b))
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
	if _, ok := store.LatestPassing("main", "//demo/overlap:test"); ok {
		t.Fatalf("read/write overlap test must NOT enter trusted LatestPassing")
	}
	expOverlap, err := eng.ExplainAction("main", "//demo/overlap:test", false)
	if err != nil {
		t.Fatalf("ExplainAction overlap: %v", err)
	}
	if !expOverlap.TraceIncomplete || !strings.Contains(expOverlap.TraceReason, "read/write overlap") {
		t.Fatalf("expected trace_incomplete with read/write overlap reason, got %+v", expOverlap)
	}

	// Unchanged repeat run: read-only control //demo/ctrl:test hits cache while //demo/overlap:test still misses!
	resRepeat, err := eng.RunBuild(ctx, opts)
	if err != nil || resRepeat.Report.Summary.Status != "passed" {
		t.Fatalf("repeat run failed: err=%v summary=%+v", err, resRepeat.Report.Summary)
	}
	if resRepeat.Plan.ByAddr["//demo/ctrl:test"].Status != graph.StatusCached {
		t.Fatalf("read-only control //demo/ctrl:test MUST stay cached on unchanged workspace, got %s (%+v)",
			resRepeat.Plan.ByAddr["//demo/ctrl:test"].Status, resRepeat.Plan.ByAddr["//demo/ctrl:test"].ReuseDecision)
	}
	if resRepeat.Plan.ByAddr["//demo/overlap:test"].Status != graph.StatusMiss {
		t.Fatalf("read/write overlap //demo/overlap:test MUST NOT be cached, got %s", resRepeat.Plan.ByAddr["//demo/overlap:test"].Status)
	}

	// Mutate runtime/flag.txt -> overlap:test MUST re-execute and FAIL!
	writeFile(t, ws, "runtime/flag.txt", "broken\n")
	res2, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("run 2 error: %v", err)
	}
	if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/overlap:test"].Status != graph.StatusMiss {
		t.Fatalf("editing runtime/flag.txt MUST re-execute and fail //demo/overlap:test, got status=%s plan=%s",
			res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/overlap:test"].Status)
	}
}
