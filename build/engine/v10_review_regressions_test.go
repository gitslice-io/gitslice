package engine_test

import (
	"context"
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
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

// TestV10_IsolationPrerequisiteForStrictRuntimeReuse is the architectural
// acceptance test verifying the centralized isolation prerequisite on the exact
// same runtime test fixture:
//  1. With FilesystemIsolated=false and Strict=true (even with --trace-deps
//     capturing a complete trace), the second strict run MUST still execute
//     (`unisolated_runtime_inputs`) while preserving the trace & artifact bundle.
//  2. With FilesystemIsolated=false and Strict=false (fast mode), the speculative
//     hit MUST report coverage="partial", exclude the test from VerifiedChecks,
//     and list it in OmittedChecks.
//  3. Switching to FilesystemIsolated=true MUST reject the prior unisolated cache
//     entry (`isolation_policy_mismatch`), execute once under isolation, and then
//     hit exact_hit (`coverage="full"`, VerifiedChecks==RequiredChecks) ONLY when
//     inputs and ExecutionPolicyVersion match.
func TestV10_IsolationPrerequisiteForStrictRuntimeReuse(t *testing.T) {
	requireLiveStrace(t)

	ws := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "actions")
	store, err := cache.OpenDiskStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/isogate\n\ngo 1.24\n")
	writeFile(t, ws, "runtime/data.txt", "ok\n")
	writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFixture(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "runtime", "data.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "ok" {
		t.Fatalf("unexpected %q", string(b))
	}
}
`)

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	unisolatedStrict := engine.RunOptions{
		WorkspaceRoot:      ws,
		Account:            "demo",
		Scope:              "main",
		Tier:               1,
		Strict:             true,
		TraceDeps:          true,
		FilesystemIsolated: false,
		ExtraEnv:           map[string]string{"GOFLAGS": "-buildvcs=false"},
	}

	// 1a. Unisolated strict run 1: executes, passes, captures complete trace for discovery/diagnostics.
	res1, err := eng.RunBuild(ctx, unisolatedStrict)
	if err != nil || res1.Report.Summary.Status != "passed" || res1.Report.Summary.Coverage != "full" {
		t.Fatalf("unisolated strict run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
	}
	exp1, err := eng.ExplainAction("main", "//demo/app:test", false)
	if err != nil || exp1.TraceIncomplete || exp1.TracePolicyVersion != graph.CurrentTracePolicyVersion {
		t.Fatalf("expected complete traced diagnostics on run 1, got err=%v exp=%+v", err, exp1)
	}

	// 1b. Unisolated strict run 2: MUST STILL EXECUTE //demo/app:test even though the trace is complete!
	res2, err := eng.RunBuild(ctx, unisolatedStrict)
	if err != nil || res2.Report.Summary.Status != "passed" {
		t.Fatalf("unisolated strict run 2 failed: err=%v summary=%+v", err, res2.Report.Summary)
	}
	if res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss || res2.Plan.ByAddr["//demo/app:test"].ReuseDecision.Code != "unisolated_runtime_inputs" {
		t.Fatalf("unisolated strict run 2 MUST execute //demo/app:test with unisolated_runtime_inputs, got status=%s decision=%+v",
			res2.Plan.ByAddr["//demo/app:test"].Status, res2.Plan.ByAddr["//demo/app:test"].ReuseDecision)
	}
	// Static :vet still hits cache cleanly!
	if res2.Plan.ByAddr["//demo/app:vet"].Status != graph.StatusCached {
		t.Fatalf("expected toolchain-static //demo/app:vet to stay cached, got %s", res2.Plan.ByAddr["//demo/app:vet"].Status)
	}

	// 2. Unisolated fast mode (Strict=false): seed fast traced key (without strict
	//    WorkspaceSnapshotDigest), then verify speculative hit MUST be partial and excluded from VerifiedChecks.
	unisolatedFast := unisolatedStrict
	unisolatedFast.Strict = false
	if resFastSeed, serr := eng.RunBuild(ctx, unisolatedFast); serr != nil || resFastSeed.Report.Summary.Status != "passed" {
		t.Fatalf("unisolated fast seed run failed: err=%v summary=%+v", serr, resFastSeed.Report.Summary)
	}
	resFast, err := eng.RunBuild(ctx, unisolatedFast)
	if err != nil || resFast.Report.Summary.Status != "passed" {
		t.Fatalf("unisolated fast run failed: err=%v summary=%+v", err, resFast.Report.Summary)
	}
	if resFast.Report.Summary.Coverage != "partial" || resFast.Report.Summary.VerifiedChecks >= resFast.Report.Summary.RequiredChecks {
		t.Fatalf("unisolated fast traced hit MUST report partial coverage and exclude test from VerifiedChecks, got %+v", resFast.Report.Summary)
	}
	if !resFast.Plan.ByAddr["//demo/app:test"].ReuseDecision.Speculative || resFast.Plan.ByAddr["//demo/app:test"].ReuseDecision.Code != "speculative_unisolated_hit" {
		t.Fatalf("expected speculative_unisolated_hit in fast mode, got %+v", resFast.Plan.ByAddr["//demo/app:test"].ReuseDecision)
	}

	// 3a. Isolated strict run 1: MUST NOT reuse the prior unisolated cache entry and MUST execute!
	isolatedStrict := unisolatedStrict
	isolatedStrict.FilesystemIsolated = true
	resIso1, err := eng.RunBuild(ctx, isolatedStrict)
	if err != nil || resIso1.Report.Summary.Status != "passed" {
		t.Fatalf("isolated strict run 1 failed: err=%v summary=%+v", err, resIso1.Report.Summary)
	}
	if resIso1.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("isolated strict run MUST NOT reuse prior unisolated entry, got status=%s decision=%+v",
			resIso1.Plan.ByAddr["//demo/app:test"].Status, resIso1.Plan.ByAddr["//demo/app:test"].ReuseDecision)
	}
	// Direct EvaluateReuseRead check confirms an unisolated entry is rejected with isolation_policy_mismatch.
	unisoRes, ok := store.Lookup("main", res1.Plan.ByAddr["//demo/app:test"].ActionKey)
	if !ok || unisoRes == nil {
		t.Fatalf("expected unisolated ActionResult in store")
	}
	isoPA := resIso1.Plan.ByAddr["//demo/app:test"]
	fakeMatch := *unisoRes
	fakeMatch.ActionKey = isoPA.ActionKey
	decMismatch := graph.EvaluateReuseRead(graph.ReuseReadRequest{
		RequestedScope:          "main",
		Strict:                  true,
		FilesystemIsolated:      true,
		IsolationPolicy:         buildexec.IsolationPolicyExternalCaller,
		Target:                  isoPA.Target,
		ActionKey:               isoPA.ActionKey,
		KeyInputs:               isoPA.KeyInputs,
		TraceVerified:           true,
		WorkspaceSnapshotDigest: isoPA.KeyInputs.WorkspaceSnapshotDigest,
		Cached:                  &fakeMatch,
	})
	if decMismatch.Allowed || decMismatch.Code != "isolation_policy_mismatch" {
		t.Fatalf("expected isolation_policy_mismatch for unisolated cached entry, got %+v", decMismatch)
	}

	// 3b. Isolated strict run 2: inputs AND isolation policy match -> exact_hit with full verified coverage!
	resIso2, err := eng.RunBuild(ctx, isolatedStrict)
	if err != nil || resIso2.Report.Summary.Status != "passed" {
		t.Fatalf("isolated strict run 2 failed: err=%v summary=%+v", err, resIso2.Report.Summary)
	}
	if resIso2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusCached || resIso2.Plan.ByAddr["//demo/app:test"].ReuseDecision.Code != "exact_hit" {
		t.Fatalf("isolated strict run 2 MUST get exact_hit, got status=%s decision=%+v",
			resIso2.Plan.ByAddr["//demo/app:test"].Status, resIso2.Plan.ByAddr["//demo/app:test"].ReuseDecision)
	}
	if resIso2.Report.Summary.Coverage != "full" || resIso2.Report.Summary.VerifiedChecks != resIso2.Report.Summary.RequiredChecks {
		t.Fatalf("isolated strict exact_hit MUST achieve full coverage, got %+v", resIso2.Report.Summary)
	}

	// 3c. Editing traced input under isolation invalidates and fails!
	writeFile(t, ws, "runtime/data.txt", "broken\n")
	resIsoFail, err := eng.RunBuild(ctx, isolatedStrict)
	if err != nil {
		t.Fatalf("isolated strict post-edit error: %v", err)
	}
	if resIsoFail.Report.Summary.Status != "failed" || resIsoFail.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("editing traced input under isolation MUST invalidate and fail, got status=%s plan=%s",
			resIsoFail.Report.Summary.Status, resIsoFail.Plan.ByAddr["//demo/app:test"].Status)
	}
}

// TestV10_GoOverlayFlagDisablesStaticReuse verifies Thread 1:
// GOFLAGS=-overlay=... (both directly and via GOENV, including cross-OS builds)
// disables static reuse (CacheNone, InputsUncertain) so mutating an external
// overlay-mapped source file fails both :vet and :build.
func TestV10_GoOverlayFlagDisablesStaticReuse(t *testing.T) {
	ctx := context.Background()

	runOverlayCase := func(t *testing.T, viaGoEnv bool) {
		t.Setenv("GOFLAGS", "")
		ws := t.TempDir()
		extDir := t.TempDir()
		extMain := filepath.Join(extDir, "main_overlay.go")
		if err := os.WriteFile(extMain, []byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"ok\") }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/overlayapp\n\ngo 1.24\n")
		writeFile(t, ws, "main.go", "package main\n\nfunc main() {}\n")

		overlayPath := filepath.Join(extDir, "overlay.json")
		overlayJSON, err := json.Marshal(map[string]any{
			"Replace": map[string]string{
				filepath.Join(ws, "main.go"): extMain,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(overlayPath, overlayJSON, 0o644); err != nil {
			t.Fatal(err)
		}

		extraEnv := map[string]string{"GOWORK": "off"}
		if viaGoEnv {
			goenvPath := filepath.Join(extDir, "go.env")
			if err := os.WriteFile(goenvPath, []byte("GOFLAGS=-buildvcs=false -overlay="+overlayPath+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			extraEnv["GOENV"] = goenvPath
		} else {
			extraEnv["GOFLAGS"] = "-buildvcs=false -overlay=" + overlayPath
		}

		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		opts := engine.RunOptions{
			WorkspaceRoot:   ws,
			Account:         "demo",
			Scope:           "main",
			Tier:            2,
			Strict:          true,
			ExtraEnv:        extraEnv,
			DiscoverOptions: map[string]string{"go.cross_os_targets": "*"},
		}

		res1, err := eng.RunBuild(ctx, opts)
		if err != nil || res1.Report.Summary.Status != "passed" {
			t.Fatalf("seed overlay build failed (viaGoEnv=%v): err=%v summary=%+v", viaGoEnv, err, res1.Report.Summary)
		}
		// All targets (vet, build, and cross-OS builds) MUST fail closed (CacheNone / InputsUncertain).
		for _, addr := range []string{"//demo:vet", "//demo:build", "//demo:build-darwin-arm64", "//demo:build-windows-arm64"} {
			pa := res1.Plan.ByAddr[addr]
			if pa == nil {
				t.Fatalf("missing expected target %s", addr)
			}
			if pa.Target.CacheMode != graph.CacheNone || pa.Target.EffectiveInputCompleteness() != graph.InputsUncertain {
				t.Fatalf("overlay target %s MUST fail closed, got mode=%s completeness=%s",
					addr, pa.Target.CacheMode, pa.Target.InputCompleteness)
			}
		}

		// Break ONLY the external overlay-mapped file with undefined identifier `missing`.
		if err := os.WriteFile(extMain, []byte("package main\n\nfunc main() { _ = missing }\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Native `go vet` must fail.
		nativeCmd := exec.Command("go", "vet", "./...")
		nativeCmd.Dir = ws
		nativeCmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-overlay="+overlayPath)
		if nativeErr := nativeCmd.Run(); nativeErr == nil {
			t.Fatal("expected native `go vet ./...` with -overlay to fail")
		}

		res2, err := eng.RunBuild(ctx, opts)
		if err != nil {
			t.Fatalf("second overlay build error: %v", err)
		}
		if res2.Report.Summary.Status != "failed" {
			t.Fatalf("mutating overlay-mapped external file MUST fail strict tier-2 build (viaGoEnv=%v), got %+v", viaGoEnv, res2.Report.Summary)
		}
		for _, addr := range []string{"//demo:vet", "//demo:build"} {
			if res2.Plan.ByAddr[addr].Status != graph.StatusMiss {
				t.Fatalf("overlay target %s MUST execute (not exact_hit), got %+v", addr, res2.Plan.ByAddr[addr])
			}
		}
	}

	t.Run("direct_GOFLAGS_overlay", func(t *testing.T) { runOverlayCase(t, false) })
	t.Run("goenv_GOFLAGS_overlay_and_cross_os", func(t *testing.T) { runOverlayCase(t, true) })
}

// TestV10_HelperBinaryExecveAndLookPathProbes verifies Thread 2:
//  1. Executing an external helper binary via exec.Command(absPath) marks the
//     trace incomplete so replacing that binary fails the next run.
//  2. Using exec.LookPath to assert an optional tool is absent marks the trace
//     incomplete so adding that tool to PATH fails the next run.
func TestV10_HelperBinaryExecveAndLookPathProbes(t *testing.T) {
	requireLiveStrace(t)
	ctx := context.Background()

	t.Run("external_helper_binary_execve", func(t *testing.T) {
		helperDir := t.TempDir()
		helperBin := filepath.Join(helperDir, "helper")
		if err := os.WriteFile(helperBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/helperexec\n\ngo 1.24\n")
		writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "app/app_test.go", `package app

import (
	"os/exec"
	"testing"
)

func TestRunsExternalHelper(t *testing.T) {
	if err := exec.Command(`+"`"+helperBin+"`"+`).Run(); err != nil {
		t.Fatalf("helper failed: %v", err)
	}
}
`)
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		opts := engine.RunOptions{
			WorkspaceRoot:      ws,
			Account:            "demo",
			Scope:              "main",
			Tier:               1,
			Strict:             true,
			TraceDeps:          true,
			FilesystemIsolated: true, // Even under isolation, trace MUST catch external execve!
			ExtraEnv:           map[string]string{"GOFLAGS": "-buildvcs=false"},
		}
		res1, err := eng.RunBuild(ctx, opts)
		if err != nil || res1.Report.Summary.Status != "passed" {
			t.Fatalf("run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
		}
		if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
			t.Fatalf("external helper execve MUST mark trace incomplete and withhold LatestPassing")
		}

		// Replace helper binary with exit 1 -> run 2 MUST execute and FAIL!
		if err := os.WriteFile(helperBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		res2, err := eng.RunBuild(ctx, opts)
		if err != nil {
			t.Fatalf("run 2 error: %v", err)
		}
		if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
			t.Fatalf("replacing external helper binary MUST fail run 2, got status=%s plan=%s",
				res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
		}
	})

	t.Run("arbitrary_PATH_lookpath_probe", func(t *testing.T) {
		customBinDir := t.TempDir()
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/lookpathprobe\n\ngo 1.24\n")
		writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "app/app_test.go", `package app

import (
	"os/exec"
	"testing"
)

func TestOptionalToolAbsent(t *testing.T) {
	if p, err := exec.LookPath("gs-v10-optional-tool"); err == nil {
		t.Fatalf("expected optional tool absent, found %s", p)
	}
}
`)
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		customPath := customBinDir + string(os.PathListSeparator) + os.Getenv("PATH")
		opts := engine.RunOptions{
			WorkspaceRoot:      ws,
			Account:            "demo",
			Scope:              "main",
			Tier:               1,
			Strict:             true,
			TraceDeps:          true,
			FilesystemIsolated: true,
			ExtraEnv:           map[string]string{"PATH": customPath, "GOFLAGS": "-buildvcs=false"},
		}
		res1, err := eng.RunBuild(ctx, opts)
		if err != nil || res1.Report.Summary.Status != "passed" {
			t.Fatalf("run 1 failed: err=%v summary=%+v", err, res1.Report.Summary)
		}
		if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
			t.Fatalf("arbitrary PATH LookPath ENOENT probe MUST withhold LatestPassing")
		}

		// Add the tool to customBinDir (same PATH string!) -> run 2 MUST execute and FAIL!
		if err := os.WriteFile(filepath.Join(customBinDir, "gs-v10-optional-tool"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		res2, err := eng.RunBuild(ctx, opts)
		if err != nil {
			t.Fatalf("run 2 error: %v", err)
		}
		if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
			t.Fatalf("adding probed tool to PATH MUST fail run 2, got status=%s plan=%s",
				res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
		}
	})
}

// TestV10_StateDependentWritesOExclMkdirAndExternalAppend verifies Thread 3:
// O_CREATE|O_EXCL, workspace os.Mkdir, and external O_CREATE|O_WRONLY|O_APPEND
// all mark the trace incomplete and fail on rerun/mutation.
func TestV10_StateDependentWritesOExclMkdirAndExternalAppend(t *testing.T) {
	requireLiveStrace(t)
	ctx := context.Background()

	t.Run("workspace_O_CREATE_O_EXCL_and_mkdir", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{
				name: "o_excl",
				body: `f, err := os.OpenFile(filepath.Join("..", "runtime", "state.lock"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil { t.Fatal(err) }
	_ = f.Close()`,
			},
			{
				name: "mkdir",
				body: `if err := os.Mkdir(filepath.Join("..", "runtime", "state"), 0o700); err != nil { t.Fatal(err) }`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ws := t.TempDir()
				store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, ws, "go.mod", "module example.com/statewrite\n\ngo 1.24\n")
				if err := os.MkdirAll(filepath.Join(ws, "runtime"), 0o755); err != nil {
					t.Fatal(err)
				}
				writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
				writeFile(t, ws, "app/app_test.go", "package app\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n\t\"testing\"\n)\n\nfunc TestStateWrite(t *testing.T) {\n\t"+tc.body+"\n}\n")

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
				if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
					t.Fatalf("state-dependent write %s MUST withhold LatestPassing", tc.name)
				}
				// Immediate rerun MUST execute and FAIL with EEXIST!
				res2, err := eng.RunBuild(ctx, opts)
				if err != nil {
					t.Fatalf("run 2 error: %v", err)
				}
				if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
					t.Fatalf("immediate rerun of %s MUST fail with EEXIST, got status=%s plan=%s",
						tc.name, res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
				}
			})
		}
	})

	t.Run("external_O_CREATE_O_WRONLY_O_APPEND_then_read", func(t *testing.T) {
		extDir := t.TempDir()
		extFile := filepath.Join(extDir, "append.txt")
		if err := os.WriteFile(extFile, []byte("good\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		ws := t.TempDir()
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/extappend\n\ngo 1.24\n")
		writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"strings"
	"testing"
)

func TestAppendThenReadExternal(t *testing.T) {
	f, err := os.OpenFile(`+"`"+extFile+"`"+`, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	b, err := os.ReadFile(`+"`"+extFile+"`"+`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), "good") {
		t.Fatalf("expected good prefix, got %q", string(b))
	}
}
`)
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
		if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
			t.Fatalf("external O_APPEND then read MUST NOT enter trusted LatestPassing")
		}
		if err := os.WriteFile(extFile, []byte("broken\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res2, err := eng.RunBuild(ctx, opts)
		if err != nil {
			t.Fatalf("run 2 error: %v", err)
		}
		if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
			t.Fatalf("mutating external append file MUST fail run 2, got status=%s plan=%s",
				res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
		}
	})
}

// TestV10_NonENOENTLookupErrorENOTDIR verifies Thread 4:
// a test that passes when os.Stat("../runtime/state/file") returns ENOTDIR
// (because runtime/state is a regular file) marks the trace incomplete so
// replacing runtime/state with a directory containing file fails the next run.
func TestV10_NonENOENTLookupErrorENOTDIR(t *testing.T) {
	requireLiveStrace(t)

	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/enotdir\n\ngo 1.24\n")
	writeFile(t, ws, "runtime/state", "regular-file\n")
	writeFile(t, ws, "app/app.go", "package app\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "app/app_test.go", `package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExpectsENOTDIR(t *testing.T) {
	if _, err := os.Stat(filepath.Join("..", "runtime", "state", "file")); err == nil {
		t.Fatalf("expected error stating runtime/state/file")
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
	if _, ok := store.LatestPassing("main", "//demo/app:test"); ok {
		t.Fatalf("ENOTDIR lookup error MUST mark trace incomplete and withhold LatestPassing")
	}
	exp1, err := eng.ExplainAction("main", "//demo/app:test", false)
	if err != nil || !exp1.TraceIncomplete || !strings.Contains(exp1.TraceReason, "ENOTDIR") {
		t.Fatalf("expected ENOTDIR trace_incomplete in ExplainAction, got err=%v exp=%+v", err, exp1)
	}

	// Replace regular file runtime/state with a directory containing file -> MUST execute and FAIL!
	if err := os.Remove(filepath.Join(ws, "runtime", "state")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "runtime/state/file", "present\n")
	res2, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("run 2 error: %v", err)
	}
	if res2.Report.Summary.Status != "failed" || res2.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("replacing blocking file with directory containing file MUST fail run 2, got status=%s plan=%s",
			res2.Report.Summary.Status, res2.Plan.ByAddr["//demo/app:test"].Status)
	}
}
