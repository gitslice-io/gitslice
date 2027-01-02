//go:build linux

package engine_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

// TestV19_GoRootPackageDependenciesInvalidation verifies P1 #1:
// workspace root Go packages ("") MUST be preserved in CompileDepDir,
// TestDepDir, TestClosureDepDir, and enqueueTestClosure so edits to a root
// package type invalidate direct and transitive test-only consumers on warm runs.
func TestV19_GoRootPackageDependenciesInvalidation(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	t.Run("direct_tier2_import", func(t *testing.T) {
		for _, mode := range []string{"local", "sandbox"} {
			t.Run(mode, func(t *testing.T) {
				ws := filepath.Join(t.TempDir(), "ws")
				writeFile(t, ws, "go.mod", "module example.com/rootdep\n\ngo 1.24\n")
				writeFile(t, ws, "root.go", "package rootdep\n\ntype Thing struct { Field int }\n")
				writeFile(t, ws, "a/main.go", "package main\n\nimport \"example.com/rootdep\"\n\nfunc main() { _ = rootdep.Thing{Field: 1} }\n")

				store, err := cache.OpenDiskStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var execImpl buildexec.Executor = &buildexec.LocalExecutor{}
				if mode == "sandbox" {
					execImpl = buildexec.NewSandboxExecutor()
				}
				eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, execImpl)

				rWarm, err := eng.RunBuild(ctx, engine.RunOptions{
					WorkspaceRoot: ws,
					Account:       "demo",
					Scope:         "main",
					Tier:          2,
					Strict:        true,
					ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
				})
				if err != nil || rWarm.Report.Summary.Status != "passed" {
					t.Fatalf("warm Tier 2 failed: err=%v summary=%+v", err, rWarm.Report.Summary)
				}
				warmVetKey := rWarm.Plan.ByAddr["//demo/a:vet"].ActionKey
				warmBuildKey := rWarm.Plan.ByAddr["//demo/a:build"].ActionKey

				// Rename Field -> RenamedField in root package.
				writeFile(t, ws, "root.go", "package rootdep\n\ntype Thing struct { RenamedField int }\n")

				for _, affected := range []bool{false, true} {
					rMut, err := eng.RunBuild(ctx, engine.RunOptions{
						WorkspaceRoot: ws,
						Account:       "demo",
						Scope:         "main",
						Tier:          2,
						Strict:        true,
						AffectedOnly:  affected,
						ChangedPaths:  []string{"root.go"},
						ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
					})
					if err != nil {
						t.Fatalf("mutated Tier 2 (affected=%v) error: %v", affected, err)
					}
					if rMut.Plan.ByAddr["//demo/a:vet"].ActionKey == warmVetKey {
						t.Fatalf("affected=%v: //demo/a:vet ActionKey did not change after root package edit", affected)
					}
					if rMut.Plan.ByAddr["//demo/a:build"].ActionKey == warmBuildKey {
						t.Fatalf("affected=%v: //demo/a:build ActionKey did not change after root package edit", affected)
					}
					if rMut.Report.Summary.Status != "failed" {
						t.Fatalf("affected=%v: expected warm Tier 2 to fail after root package field rename, got %+v", affected, rMut.Report.Summary)
					}
				}
			})
		}
	})

	t.Run("test_only_alias_tier0", func(t *testing.T) {
		for _, mode := range []string{"local", "sandbox"} {
			t.Run(mode, func(t *testing.T) {
				ws := filepath.Join(t.TempDir(), "ws")
				writeFile(t, ws, "go.mod", "module example.com/rootalias\n\ngo 1.24\n")
				writeFile(t, ws, "root.go", "package rootalias\n\ntype Thing struct { Field int }\n")
				writeFile(t, ws, "b/b.go", "package b\n\nimport \"example.com/rootalias\"\n\ntype Alias = rootalias.Thing\n")
				writeFile(t, ws, "a/a.go", "package a\n\nfunc V() int { return 1 }\n")
				writeFile(t, ws, "a/a_test.go", "package a\n\nimport (\n\t\"testing\"\n\t\"example.com/rootalias/b\"\n)\n\nfunc TestAlias(t *testing.T) {\n\t_ = b.Alias{Field: 1}\n}\n")

				store, err := cache.OpenDiskStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var execImpl buildexec.Executor = &buildexec.LocalExecutor{}
				if mode == "sandbox" {
					execImpl = buildexec.NewSandboxExecutor()
				}
				eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, execImpl)

				rWarm, err := eng.RunBuild(ctx, engine.RunOptions{
					WorkspaceRoot: ws,
					Account:       "demo",
					Scope:         "main",
					Tier:          0,
					Strict:        true,
					ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
				})
				if err != nil || rWarm.Report.Summary.Status != "passed" || rWarm.Report.Summary.VerifiedChecks != 3 {
					t.Fatalf("warm Tier 0 failed: err=%v summary=%+v", err, rWarm.Report.Summary)
				}
				warmKeyA := rWarm.Plan.ByAddr["//demo/a:vet"].ActionKey

				// Rename Field -> RenamedField in root package only.
				writeFile(t, ws, "root.go", "package rootalias\n\ntype Thing struct { RenamedField int }\n")

				for _, affected := range []bool{false, true} {
					rMut, err := eng.RunBuild(ctx, engine.RunOptions{
						WorkspaceRoot: ws,
						Account:       "demo",
						Scope:         "main",
						Tier:          0,
						Strict:        true,
						AffectedOnly:  affected,
						ChangedPaths:  []string{"root.go"},
						ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
					})
					if err != nil {
						t.Fatalf("mutated Tier 0 (affected=%v) error: %v", affected, err)
					}
					if rMut.Plan.ByAddr["//demo/a:vet"].ActionKey == warmKeyA {
						t.Fatalf("affected=%v: //demo/a:vet ActionKey did not change after transitive root-package edit", affected)
					}
					if rMut.Report.Summary.Status != "failed" {
						t.Fatalf("affected=%v: expected warm Tier 0 to fail after root-package alias edit, got %+v", affected, rMut.Report.Summary)
					}
				}
			})
		}
	})
}

// TestV19_DiskStoreSaveLastReportNeverClaimsForeignDirOrDeletesOwnership verifies P1 #2:
// saving a report in a cache dir that already contains unrelated user files
// (such as ownership/teams.json) MUST isolate cache state under .gs-action-cache-v1
// and MUST NEVER claim or delete unrelated files during Prune(0).
func TestV19_DiskStoreSaveLastReportNeverClaimsForeignDirOrDeletesOwnership(t *testing.T) {
	// Case 1: Pre-existing ownership/teams.json in cache root, followed by SaveLastReport + Prune(0).
	root := t.TempDir()
	teamsPath := filepath.Join(root, "ownership", "teams.json")
	if err := os.MkdirAll(filepath.Dir(teamsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(teamsPath, []byte(`{"team":"core"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := cache.OpenDiskStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveLastReport("ws-1", "main", []byte("{}")); err != nil {
		t.Fatalf("SaveLastReport failed: %v", err)
	}
	// Also drop an unrelated teams.json directly inside .gs-action-cache-v1/ownership/
	// to confirm filename validation protects even nested unrecognized JSON files.
	nestedForeign := filepath.Join(root, ".gs-action-cache-v1", "ownership", "teams.json")
	if err := os.MkdirAll(filepath.Dir(nestedForeign), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedForeign, []byte(`{"nested":"keep"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dry, err := store.Prune(0, true)
	if err != nil {
		t.Fatalf("Prune(0, true) error: %v", err)
	}
	if dry.RemovedFiles != 1 || dry.Reclaimed != 2 {
		t.Fatalf("Prune(0, true) must select ONLY the 2-byte last report (not ownership/teams.json), got %+v", dry)
	}
	realRes, err := store.Prune(0, false)
	if err != nil {
		t.Fatalf("Prune(0, false) error: %v", err)
	}
	if realRes.RemovedFiles != 1 || realRes.Reclaimed != 2 {
		t.Fatalf("Prune(0, false) must delete ONLY the 2-byte last report, got %+v", realRes)
	}
	if raw, err := os.ReadFile(teamsPath); err != nil || string(raw) != `{"team":"core"}`+"\n" {
		t.Fatalf("ownership/teams.json was deleted or altered: err=%v raw=%q", err, string(raw))
	}
	if raw, err := os.ReadFile(nestedForeign); err != nil || string(raw) != `{"nested":"keep"}`+"\n" {
		t.Fatalf("nested unrecognized ownership/teams.json was deleted or altered: err=%v raw=%q", err, string(raw))
	}
	if _, ok := store.LoadLastReport("ws-1", "main"); ok {
		t.Fatalf("expected last report to be removed by Prune(0, false)")
	}

	// Case 2: Pre-existing .gs-action-cache-v1 with a foreign marker MUST NOT be claimed or pruned.
	foreignRoot := t.TempDir()
	foreignDataDir := filepath.Join(foreignRoot, ".gs-action-cache-v1")
	foreignMarker := filepath.Join(foreignDataDir, ".gs-action-cache-owner")
	foreignFile := filepath.Join(foreignDataDir, "ownership", "main.gs-ownership.json")
	if err := os.MkdirAll(filepath.Dir(foreignFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreignMarker, []byte("foreign-owner\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreignFile, []byte(`{"keep":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	foreignStore, err := cache.OpenDiskStore(foreignRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := foreignStore.SaveLastReport("ws-1", "main", []byte("{}")); err == nil {
		t.Fatalf("expected SaveLastReport to refuse writing into foreign-marked .gs-action-cache-v1")
	}
	if pr, err := foreignStore.Prune(0, false); err != nil || pr.RemovedFiles != 0 {
		t.Fatalf("Prune must refuse pruning foreign-marked .gs-action-cache-v1, got err=%v res=%+v", err, pr)
	}
	if raw, err := os.ReadFile(foreignMarker); err != nil || string(raw) != "foreign-owner\n" {
		t.Fatalf("foreign marker was modified: err=%v raw=%q", err, string(raw))
	}
	if raw, err := os.ReadFile(foreignFile); err != nil || string(raw) != `{"keep":true}` {
		t.Fatalf("foreign file inside foreign-marked dir was deleted: err=%v raw=%q", err, string(raw))
	}
}

// TestV19_TypeScriptNonStringDepsAndInvalidManifestUnderTestOnly verifies P1 #3:
// (1) valid JSON package.json with non-string devDependencies MUST still discover
//
//	and run `npm test` (not drop it behind a passing JSON.parse check), and
//
// (2) genuinely invalid JSON package.json MUST fail even under test-only selection
//
//	(Kinds: {KindTest}) instead of passing 0/0.
func TestV19_TypeScriptNonStringDepsAndInvalidManifestUnderTestOnly(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not installed")
	}
	ctx := context.Background()

	t.Run("non_string_devdeps_still_runs_npm_test", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/poly\n\ngo 1.24\n")
		writeFile(t, ws, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")
		writeFile(t, ws, "web/package.json", `{"name":"sample","scripts":{"test":"exit 1"},"devDependencies":{"broken":42}}`)

		// Native `npm test` MUST fail.
		nativeCmd := exec.CommandContext(ctx, "npm", "test")
		nativeCmd.Dir = filepath.Join(ws, "web")
		if out, err := nativeCmd.CombinedOutput(); err == nil {
			t.Fatalf("expected native npm test to fail, got pass: %s", string(out))
		}

		for _, mode := range []string{"local", "sandbox"} {
			for _, testOnly := range []bool{false, true} {
				store, err := cache.OpenDiskStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var execImpl buildexec.Executor = &buildexec.LocalExecutor{}
				if mode == "sandbox" {
					execImpl = buildexec.NewSandboxExecutor()
				}
				eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, execImpl)
				opts := engine.RunOptions{
					WorkspaceRoot: ws,
					Account:       "demo",
					Scope:         "main",
					Tier:          1,
					Strict:        true,
					NoCache:       true,
				}
				if testOnly {
					opts.Kinds = []graph.TargetKind{graph.KindTest}
				}
				r, err := eng.RunBuild(ctx, opts)
				if err != nil {
					t.Fatalf("%s testOnly=%v error: %v", mode, testOnly, err)
				}
				if _, ok := r.Graph.Targets["//demo/web:js-test"]; !ok {
					t.Fatalf("%s testOnly=%v: expected //demo/web:js-test to be discovered despite non-string devDependencies, got targets=%v", mode, testOnly, r.Graph.Targets)
				}
				if r.Graph.Targets["//demo/web:js-test"].CacheMode != graph.CacheNone {
					t.Fatalf("expected CacheNone on package with non-string devDependencies")
				}
				if r.Report.Summary.Status != "failed" {
					t.Fatalf("%s testOnly=%v: expected failing npm test to FAIL build, got %+v", mode, testOnly, r.Report.Summary)
				}
			}
		}

		// When scripts.test is changed to exit 0, local execution runs npm test and PASSES.
		writeFile(t, ws, "web/package.json", `{"name":"sample","scripts":{"test":"exit 0"},"devDependencies":{"broken":42}}`)
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		rPass, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Kinds:         []graph.TargetKind{graph.KindTest},
			Strict:        true,
			NoCache:       true,
		})
		if err != nil {
			t.Fatalf("local passing npm test error: %v", err)
		}
		if rPass.Report.Summary.Status != "passed" || rPass.Report.Summary.RequiredChecks != 1 {
			t.Fatalf("expected local npm test with exit 0 to pass 1/1, got %+v", rPass.Report.Summary)
		}
	})

	t.Run("invalid_json_fails_under_test_only_selection", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "web/package.json", `{broken`)

		for _, mode := range []string{"local", "sandbox"} {
			for _, affected := range []bool{false, true} {
				store, err := cache.OpenDiskStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var execImpl buildexec.Executor = &buildexec.LocalExecutor{}
				if mode == "sandbox" {
					execImpl = buildexec.NewSandboxExecutor()
				}
				eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, execImpl)
				r, err := eng.RunBuild(ctx, engine.RunOptions{
					WorkspaceRoot: ws,
					Account:       "demo",
					Scope:         "main",
					Kinds:         []graph.TargetKind{graph.KindTest},
					Strict:        true,
					NoCache:       true,
					AffectedOnly:  affected,
				})
				if err != nil {
					t.Fatalf("%s affected=%v error: %v", mode, affected, err)
				}
				if r.Report.Summary.Status != "failed" || r.Report.Summary.RequiredChecks < 1 {
					t.Fatalf("%s affected=%v: invalid package.json under test-only selection MUST fail (not pass 0/0!), got %+v", mode, affected, r.Report.Summary)
				}
			}
		}
	})
}

// TestV19_SandboxNeverSilentlySubstitutesUnmountedBinary verifies P1 #4:
// when a custom tool wrapper (e.g. python3 exiting 23) appears first on PATH
// outside sandbox-mounted paths, strict SandboxExecutor MUST fail closed and
// report the unmounted host executable rather than silently substituting
// /usr/bin/python3 and passing.
func TestV19_SandboxNeverSilentlySubstitutesUnmountedBinary(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	if _, err := os.Stat("/usr/bin/python3"); err != nil {
		t.Skip("/usr/bin/python3 not installed")
	}
	ctx := context.Background()

	fakeBinDir := t.TempDir()
	fakePython := filepath.Join(fakeBinDir, "python3")
	wrapper := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then exec /usr/bin/python3 --version; fi\necho 'custom wrapper exit 23' >&2\nexit 23\n"
	if err := os.WriteFile(fakePython, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}

	ws := filepath.Join(t.TempDir(), "ws")
	writeFile(t, ws, "pyproject.toml", "[project]\nname = \"pywrap\"\n")
	writeFile(t, ws, "demo.py", "def add(a, b):\n    return a + b\n")

	customPath := fakeBinDir + ":/usr/bin:/bin"

	// Native execution MUST fail with exit 23 via the wrapper.
	nativeCmd := exec.CommandContext(ctx, fakePython, "-m", "compileall", "-q", ".")
	nativeCmd.Dir = ws
	nativeCmd.Env = []string{"PATH=" + customPath}
	if out, err := nativeCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected native python3 wrapper to fail, got pass: %s", string(out))
	}

	// LocalExecutor MUST fail with the wrapper.
	localStore, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	localEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, localStore, &buildexec.LocalExecutor{})
	rLocal, err := localEng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Languages:     []string{"python"},
		Tier:          0,
		Strict:        true,
		NoCache:       true,
		ExtraEnv:      map[string]string{"PATH": customPath},
	})
	if err != nil {
		t.Fatalf("local RunBuild error: %v", err)
	}
	if rLocal.Report.Summary.Status != "failed" {
		t.Fatalf("expected LocalExecutor to fail via custom python3 wrapper, got %+v", rLocal.Report.Summary)
	}

	// Strict SandboxExecutor MUST fail closed and MUST NOT substitute /usr/bin/python3.
	sbStore, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, sbStore, buildexec.NewSandboxExecutor())
	rSB, err := sbEng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Languages:     []string{"python"},
		Tier:          0,
		Strict:        true,
		NoCache:       true,
		ExtraEnv:      map[string]string{"PATH": customPath},
	})
	if err != nil {
		t.Fatalf("sandbox RunBuild error: %v", err)
	}
	if rSB.Report.Summary.Status != "failed" {
		t.Fatalf("strict sandbox MUST NOT silently substitute /usr/bin/python3 and pass! got %+v", rSB.Report.Summary)
	}
	sbLog := v18ActionRawLog(t, sbEng, "main", rSB, "")
	if !strings.Contains(sbLog, fakePython) || !strings.Contains(sbLog, "outside sandbox-mounted") {
		t.Fatalf("expected explicit error naming unmounted host executable %q, got log=%q", fakePython, sbLog)
	}
}

// TestV19_NonStrictFastModeRejectsExecutionSuppressingGoFlags verifies P2 #5:
// even in fast (non-strict) mode, execution-suppressing GOFLAGS (-n, -c,
// -exec=echo, -toolexec=true) MUST fail and MUST NOT claim passed / full coverage.
func TestV19_NonStrictFastModeRejectsExecutionSuppressingGoFlags(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	ws := filepath.Join(t.TempDir(), "ws")
	writeFile(t, ws, "go.mod", "module example.com/fastdry\n\ngo 1.24\n")
	writeFile(t, ws, "p/p.go", "package p\n\nfunc Broken() int { return undefinedIdent }\n")

	for _, mode := range []string{"local", "sandbox"} {
		for _, badGF := range []string{"-n", "-c", "-exec=echo", "-toolexec=true"} {
			t.Run(mode+"/"+badGF, func(t *testing.T) {
				store, err := cache.OpenDiskStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var execImpl buildexec.Executor = &buildexec.LocalExecutor{}
				if mode == "sandbox" {
					execImpl = buildexec.NewSandboxExecutor()
				}
				eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, execImpl)
				r, err := eng.RunBuild(ctx, engine.RunOptions{
					WorkspaceRoot: ws,
					Account:       "demo",
					Scope:         "main",
					Tier:          0,
					Strict:        false, // Fast / non-strict mode!
					NoCache:       true,
					ExtraEnv:      map[string]string{"GOFLAGS": badGF},
				})
				if err != nil {
					t.Fatalf("RunBuild error: %v", err)
				}
				if r.Report.Summary.Status != "failed" || r.Report.Summary.Coverage == string(graph.CoverageFull) {
					t.Fatalf("fast (non-strict) mode MUST reject %q and never claim passed/full, got %+v", badGF, r.Report.Summary)
				}
			})
		}
	}
}
