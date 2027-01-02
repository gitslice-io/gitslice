//go:build linux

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
	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

func v18ActionRawLog(t *testing.T, eng *engine.Engine, scope string, r *engine.RunResult, addr string) string {
	t.Helper()
	var parts []string
	for _, d := range r.Report.RootDiagnostics {
		parts = append(parts, d.Message)
	}
	for _, h := range r.Report.ActionHandles {
		if addr == "" || h.Target == addr {
			if exp, err := eng.ExplainAction(scope, h.ActionID, false); err == nil && exp != nil && exp.RawLog != "" {
				parts = append(parts, exp.RawLog)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// TestV18_OverlayAndGoEnvParityMatrix verifies native Go, LocalExecutor, and
// SandboxExecutor parity across direct GOFLAGS, GOENV-supplied quoted GOFLAGS,
// trailing-space GOENV filenames, ExtraEnv test-filter stripping + apostrophe
// overlays, and duplicate overlay Replace keys.
func TestV18_OverlayAndGoEnvParityMatrix(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	type parityCase struct {
		name      string
		setup     func(t *testing.T, ws string) (extraEnv map[string]string, nativeEnv []string)
		wantError string
	}

	cases := []parityCase{
		{
			name: "goenv_file_quoted_goflags_trailing_space_overlay",
			setup: func(t *testing.T, ws string) (map[string]string, []string) {
				demoAbs := filepath.Join(ws, "p", "demo.go")
				brokenAbs := filepath.Join(ws, "overlays", "broken.go")
				validAbs := filepath.Join(ws, "overlays", "valid.go")
				writeOv := func(rel, target string) string {
					raw, err := json.Marshal(struct {
						Replace map[string]string `json:"Replace"`
					}{Replace: map[string]string{demoAbs: target}})
					if err != nil {
						t.Fatal(err)
					}
					writeFile(t, ws, rel, string(raw))
					return filepath.Join(ws, filepath.FromSlash(rel))
				}
				brokenOvAbs := writeOv("overlay.json ", brokenAbs)
				_ = writeOv("overlay.json", validAbs)

				envFile := filepath.Join(ws, "custom.env")
				writeFile(t, ws, "custom.env", "GOFLAGS=\"-overlay="+brokenOvAbs+"\"\n")
				return map[string]string{"GOENV": envFile}, []string{"GOWORK=off", "GOENV=" + envFile}
			},
			wantError: "missingName",
		},
		{
			name: "goenv_filename_trailing_space_parity",
			setup: func(t *testing.T, ws string) (map[string]string, []string) {
				demoAbs := filepath.Join(ws, "p", "demo.go")
				brokenAbs := filepath.Join(ws, "overlays", "broken.go")
				validAbs := filepath.Join(ws, "overlays", "valid.go")
				writeOv := func(rel, target string) string {
					raw, err := json.Marshal(struct {
						Replace map[string]string `json:"Replace"`
					}{Replace: map[string]string{demoAbs: target}})
					if err != nil {
						t.Fatal(err)
					}
					writeFile(t, ws, rel, string(raw))
					return filepath.Join(ws, filepath.FromSlash(rel))
				}
				brokenOvAbs := writeOv("broken.json", brokenAbs)
				validOvAbs := writeOv("valid.json", validAbs)

				writeFile(t, ws, "customenv ", "GOFLAGS=-overlay="+brokenOvAbs+"\n")
				writeFile(t, ws, "customenv", "GOFLAGS=-overlay="+validOvAbs+"\n")
				spacedEnv := filepath.Join(ws, "customenv ")
				return map[string]string{"GOENV": spacedEnv}, []string{"GOWORK=off", "GOENV=" + spacedEnv}
			},
			wantError: "missingName",
		},
		{
			name: "extraenv_run_filter_strip_preserves_apostrophe_overlay",
			setup: func(t *testing.T, ws string) (map[string]string, []string) {
				demoAbs := filepath.Join(ws, "p", "demo.go")
				brokenAbs := filepath.Join(ws, "overlays", "broken.go")
				validAbs := filepath.Join(ws, "overlays", "valid.go")
				writeOv := func(rel, target string) string {
					raw, err := json.Marshal(struct {
						Replace map[string]string `json:"Replace"`
					}{Replace: map[string]string{demoAbs: target}})
					if err != nil {
						t.Fatal(err)
					}
					writeFile(t, ws, rel, string(raw))
					return filepath.Join(ws, filepath.FromSlash(rel))
				}
				brokenOvAbs := writeOv("owner's.json", brokenAbs)
				_ = writeOv("owners.json", validAbs)

				// Native `go vet` rejects `-run=...` in GOFLAGS, so native runs with just the overlay
				// while engine runs with `-run=TestX -overlay=...` to exercise sanitizeExtraEnvForFullVerification.
				extraGF := "-run=TestX -overlay=" + brokenOvAbs
				return map[string]string{"GOFLAGS": extraGF}, []string{"GOWORK=off", "GOENV=off", "GOFLAGS=-overlay=" + brokenOvAbs}
			},
			wantError: "missingName",
		},
		{
			name: "duplicate_overlay_keys_collision_rejected",
			setup: func(t *testing.T, ws string) (map[string]string, []string) {
				validAbs := filepath.Join(ws, "overlays", "valid.go")
				k1 := filepath.Join(ws, "p", "demo.go")
				k2 := filepath.Join(ws, "p") + "/./demo.go"
				raw, err := json.Marshal(struct {
					Replace map[string]string `json:"Replace"`
				}{Replace: map[string]string{k1: validAbs, k2: validAbs}})
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, ws, "dup_overlay.json", string(raw))
				ovAbs := filepath.Join(ws, "dup_overlay.json")
				gf := "-buildvcs=false -overlay=" + ovAbs
				return map[string]string{"GOFLAGS": gf}, []string{"GOWORK=off", "GOENV=off", "GOFLAGS=" + gf}
			},
			wantError: "duplicate paths",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := filepath.Join(t.TempDir(), "ws")
			writeFile(t, ws, "go.mod", "module example.com/v18parity\n\ngo 1.24\n")
			writeFile(t, ws, "p/demo.go", "package p\n\nvar X = 1\n")
			writeFile(t, ws, "overlays/broken.go", "package p\n\nvar X = missingName\n")
			writeFile(t, ws, "overlays/valid.go", "package p\n\nvar X = 42\n")

			extraEnv, nativeEnv := tc.setup(t, ws)

			// 1. Native `go vet ./p`
			t.Setenv("GOFLAGS", "")
			cmd := exec.CommandContext(ctx, "go", "vet", "./p")
			cmd.Dir = ws
			baseEnv := make([]string, 0, len(os.Environ())+len(nativeEnv))
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "GOFLAGS=") || strings.HasPrefix(kv, "GOENV=") || strings.HasPrefix(kv, "GOWORK=") {
					continue
				}
				baseEnv = append(baseEnv, kv)
			}
			cmd.Env = append(baseEnv, nativeEnv...)
			nativeOutBytes, nativeErr := cmd.CombinedOutput()
			nativeOut := string(nativeOutBytes)
			if nativeErr == nil || !strings.Contains(nativeOut, tc.wantError) {
				t.Fatalf("expected native go vet to fail with %q, got err=%v out=%q", tc.wantError, nativeErr, nativeOut)
			}

			// 2. LocalExecutor (Strict + NoCache)
			localStore, err := cache.OpenDiskStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			localEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, localStore, &buildexec.LocalExecutor{})
			rLocal, err := localEng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "main",
				Tier:          0,
				Strict:        true,
				NoCache:       true,
				Patterns:      []string{"//demo/p:vet"},
				ExtraEnv:      extraEnv,
			})
			if err != nil {
				t.Fatalf("local run error: %v", err)
			}
			localLog := v18ActionRawLog(t, localEng, "main", rLocal, "//demo/p:vet")
			if rLocal.Report.Summary.Status != "failed" || !strings.Contains(localLog, tc.wantError) {
				t.Fatalf("local vet MUST fail with %q, got summary=%+v log=%q", tc.wantError, rLocal.Report.Summary, localLog)
			}

			// 3. SandboxExecutor (Strict + NoCache)
			sbStore, err := cache.OpenDiskStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, sbStore, buildexec.NewSandboxExecutor())
			rSB, err := sbEng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "main",
				Tier:          0,
				Strict:        true,
				NoCache:       true,
				Patterns:      []string{"//demo/p:vet"},
				ExtraEnv:      extraEnv,
			})
			if err != nil {
				t.Fatalf("sandbox run error: %v", err)
			}
			sbLog := v18ActionRawLog(t, sbEng, "main", rSB, "//demo/p:vet")
			if rSB.Report.Summary.Status != "failed" || !strings.Contains(sbLog, tc.wantError) {
				t.Fatalf("sandbox vet MUST fail with %q matching native Go, got summary=%+v log=%q", tc.wantError, rSB.Report.Summary, sbLog)
			}
		})
	}
}

// TestV18_GoVetTransitiveTestImportsCacheInvalidation verifies P1 #1:
// a/a_test.go -> b (type Alias = c.Thing) -> c (Thing.Field).
// Renaming only c.Thing.Field MUST invalidate a:vet on BOTH LocalExecutor and
// SandboxExecutor (both with and without --affected).
func TestV18_GoVetTransitiveTestImportsCacheInvalidation(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	for _, mode := range []string{"local", "sandbox"} {
		t.Run(mode, func(t *testing.T) {
			ws := filepath.Join(t.TempDir(), "ws")
			writeFile(t, ws, "go.mod", "module example.com/transvet\n\ngo 1.24\n")
			writeFile(t, ws, "c/c.go", "package c\n\ntype Thing struct { Field int }\n")
			writeFile(t, ws, "b/b.go", "package b\n\nimport \"example.com/transvet/c\"\n\ntype Alias = c.Thing\n")
			writeFile(t, ws, "a/a.go", "package a\n\nfunc OK() int { return 1 }\n")
			writeFile(t, ws, "a/a_test.go", "package a\n\nimport (\n\t\"testing\"\n\t\"example.com/transvet/b\"\n)\n\nfunc TestAlias(t *testing.T) {\n\t_ = b.Alias{Field: 1}\n}\n")

			store, err := cache.OpenDiskStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var execImpl buildexec.Executor = &buildexec.LocalExecutor{}
			if mode == "sandbox" {
				execImpl = buildexec.NewSandboxExecutor()
			}
			eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, execImpl)

			// 1. Warm strict Tier 0 cache -> all 3 vet targets pass.
			rWarm, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "main",
				Tier:          0,
				Strict:        true,
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil || rWarm.Report.Summary.Status != "passed" || rWarm.Report.Summary.VerifiedChecks != 3 {
				t.Fatalf("warm strict Tier 0 failed: err=%v summary=%+v", err, rWarm.Report.Summary)
			}
			warmKeyA := rWarm.Plan.ByAddr["//demo/a:vet"].ActionKey

			// 2. Rename ONLY c.Thing.Field -> c.Thing.RenamedField.
			writeFile(t, ws, "c/c.go", "package c\n\ntype Thing struct { RenamedField int }\n")

			for _, affected := range []bool{false, true} {
				rMut, err := eng.RunBuild(ctx, engine.RunOptions{
					WorkspaceRoot: ws,
					Account:       "demo",
					Scope:         "main",
					Tier:          0,
					Strict:        true,
					AffectedOnly:  affected,
					ChangedPaths:  []string{"c/c.go"},
					ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
				})
				if err != nil {
					t.Fatalf("mutated run (affected=%v) error: %v", affected, err)
				}
				if rMut.Plan.ByAddr["//demo/a:vet"].ActionKey == warmKeyA {
					t.Fatalf("affected=%v: a:vet ActionKey stayed identical after renaming transitive test dep c.Thing.Field!", affected)
				}
				if rMut.Report.Summary.Status != "failed" {
					t.Fatalf("affected=%v: expected a:vet to invalidate and FAIL after renaming c.Thing.Field, got %+v", affected, rMut.Report.Summary)
				}
			}
		})
	}
}

// TestV18_StrictRejectsExecutionSuppressingGoFlags verifies P1 #2:
// ambient GOFLAGS=-n, -exec=echo, -c, or -toolexec=true MUST NOT pass strict
// verification on either LocalExecutor or SandboxExecutor.
func TestV18_StrictRejectsExecutionSuppressingGoFlags(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	ws := filepath.Join(t.TempDir(), "ws")
	writeFile(t, ws, "go.mod", "module example.com/suppress\n\ngo 1.24\n")
	writeFile(t, ws, "p/p.go", "package p\n\nfunc V() int { return 0 }\n")
	writeFile(t, ws, "p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestFail(t *testing.T) { t.Fatal(\"control failure\") }\n")

	// Verify evidence validator directly rejects -exec=echo style output with zero tests.
	if ok, _ := diag.ValidateGoTestExecutionEvidence("example.com/suppress/p",
		`{"Action":"output","Package":"example.com/suppress/p","Output":"/tmp/p.test -test.paniconexit0\n"}`+"\n"+
			`{"Action":"pass","Package":"example.com/suppress/p","Elapsed":0.001}`+"\n", nil); ok {
		t.Fatalf("ValidateGoTestExecutionEvidence must reject pass with zero test events and no PASS/no-tests marker")
	}
	if ok, _ := diag.ValidateGoTestExecutionEvidence("example.com/suppress/p", "mkdir -p $WORK\n", nil); ok {
		t.Fatalf("ValidateGoTestExecutionEvidence must reject non-JSON -n dry-run output")
	}

	for _, mode := range []string{"local", "sandbox"} {
		for _, badGF := range []string{"-n", "-exec=echo", "-c", "-toolexec=true"} {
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
					Tier:          1,
					Strict:        true,
					NoCache:       true,
					ExtraEnv:      map[string]string{"GOFLAGS": badGF},
				})
				if err != nil {
					t.Fatalf("RunBuild error: %v", err)
				}
				if r.Report.Summary.Status != "failed" || r.Report.Summary.Coverage == string(graph.CoverageFull) {
					t.Fatalf("strict mode MUST reject %q and never report passed/full, got %+v", badGF, r.Report.Summary)
				}
			})
		}
	}
}

// TestV18_InvalidGoWorkFailsClosedParity verifies P1 #3:
// pointing GOWORK at a missing file or a file with an unknown directive MUST
// fail identically to native `go vet` in both LocalExecutor and SandboxExecutor.
func TestV18_InvalidGoWorkFailsClosedParity(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	for _, kind := range []string{"missing_gowork", "unknown_directive_gowork"} {
		t.Run(kind, func(t *testing.T) {
			ws := filepath.Join(t.TempDir(), "ws")
			writeFile(t, ws, "go.mod", "module example.com/badwork\n\ngo 1.24\n")
			writeFile(t, ws, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")

			goWorkPath := filepath.Join(ws, "missing.work")
			if kind == "unknown_directive_gowork" {
				writeFile(t, ws, "bad.work", "go 1.24\nbogusdirective 123\nuse .\n")
				goWorkPath = filepath.Join(ws, "bad.work")
			}

			// Native go vet MUST fail.
			cmd := exec.CommandContext(ctx, "go", "vet", "./...")
			cmd.Dir = ws
			cmd.Env = append(os.Environ(), "GOENV=off", "GOWORK="+goWorkPath)
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("expected native go vet to fail with %s, got success: %s", kind, string(out))
			}

			for _, mode := range []string{"local", "sandbox"} {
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
					Strict:        true,
					NoCache:       true,
					ExtraEnv:      map[string]string{"GOWORK": goWorkPath, "GOFLAGS": "-buildvcs=false"},
				})
				if err != nil {
					t.Fatalf("%s/%s RunBuild error: %v", kind, mode, err)
				}
				if r.Report.Summary.Status != "failed" {
					t.Fatalf("%s/%s MUST fail (not silently switch to GOWORK=off and pass!), got %+v", kind, mode, r.Report.Summary)
				}
			}
		})
	}
}

// TestV18_TypeScriptNpmManifestScriptsAndLifecycleParity verifies P1 #4:
// malformed package.json, script-only npm packages, and pretest lifecycle hooks
// MUST NOT disappear or silently pass alongside a healthy Go module.
func TestV18_TypeScriptNpmManifestScriptsAndLifecycleParity(t *testing.T) {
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

	newBaseWS := func(t *testing.T) string {
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/poly\n\ngo 1.24\n")
		writeFile(t, ws, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")
		return ws
	}

	t.Run("malformed_package_json_fails", func(t *testing.T) {
		ws := newBaseWS(t)
		writeFile(t, ws, "web/package.json", "{invalid json")

		for _, mode := range []string{"local", "sandbox"} {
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
				Tier:          1,
				Strict:        true,
				NoCache:       true,
			})
			if err != nil {
				t.Fatalf("%s error: %v", mode, err)
			}
			if r.Report.Summary.Status != "failed" || r.Report.Summary.RequiredChecks < 2 {
				t.Fatalf("%s: malformed package.json must fail and be counted in required checks (not full 1/1), got %+v", mode, r.Report.Summary)
			}
		}
	})

	t.Run("script_only_npm_package_fails", func(t *testing.T) {
		ws := newBaseWS(t)
		writeFile(t, ws, "scripts-only/package.json", `{"name":"scripts-only","version":"1.0.0","scripts":{"test":"exit 1"}}`)

		for _, mode := range []string{"local", "sandbox"} {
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
				Tier:          1,
				Strict:        true,
				NoCache:       true,
			})
			if err != nil {
				t.Fatalf("%s error: %v", mode, err)
			}
			if r.Report.Summary.Status != "failed" || r.Report.Summary.RequiredChecks < 2 {
				t.Fatalf("%s: script-only npm package with failing test must be discovered and fail, got %+v", mode, r.Report.Summary)
			}
		}
	})

	t.Run("failing_pretest_lifecycle_hook_runs_with_jest", func(t *testing.T) {
		ws := newBaseWS(t)
		writeFile(t, ws, "app/package.json", `{"name":"hook-app","version":"1.0.0","scripts":{"pretest":"exit 1","test":"jest"}}`)
		writeFile(t, ws, "app/index.js", "module.exports = 1;\n")
		jestStub := filepath.Join(ws, "app", "node_modules", ".bin", "jest")
		if err := os.MkdirAll(filepath.Dir(jestStub), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(jestStub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		// Native `npm test` MUST fail due to pretest.
		nativeCmd := exec.CommandContext(ctx, "npm", "test")
		nativeCmd.Dir = filepath.Join(ws, "app")
		if out, err := nativeCmd.CombinedOutput(); err == nil {
			t.Fatalf("expected native npm test to fail on pretest, got pass: %s", string(out))
		}

		for _, mode := range []string{"local", "sandbox"} {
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
				Tier:          1,
				Strict:        true,
				NoCache:       true,
			})
			if err != nil {
				t.Fatalf("%s error: %v", mode, err)
			}
			if r.Report.Summary.Status != "failed" {
				t.Fatalf("%s: failing pretest lifecycle hook MUST fail (not bypass npm test to invoke jest directly!), got %+v", mode, r.Report.Summary)
			}
		}
	})
}

// TestV18_DiskStorePrunePreservesUnrelatedFiles verifies P1 #5:
// Prune(0, true) and Prune(0, false) MUST NOT select or delete unrelated user
// files like artifacts/user-report.txt in either an uninitialized or active cache root.
func TestV18_DiskStorePrunePreservesUnrelatedFiles(t *testing.T) {
	// Case 1: Temporary cache root with ONLY artifacts/user-report.txt (unowned dir).
	unownedRoot := t.TempDir()
	userReport := filepath.Join(unownedRoot, "artifacts", "user-report.txt")
	if err := os.MkdirAll(filepath.Dir(userReport), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userReport, []byte("keep-user-report\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sUnowned, err := cache.OpenDiskStore(unownedRoot)
	if err != nil {
		t.Fatal(err)
	}
	if st := sUnowned.Stats(); st.ActionCount != 0 {
		t.Fatalf("expected 0 actions in unowned dir, got %+v", st)
	}
	if dry, err := sUnowned.Prune(0, true); err != nil || dry.RemovedFiles != 0 || dry.Reclaimed != 0 {
		t.Fatalf("Prune(0, true) on unowned dir selected unrelated file for deletion: err=%v res=%+v", err, dry)
	}
	if realRes, err := sUnowned.Prune(0, false); err != nil || realRes.RemovedFiles != 0 {
		t.Fatalf("Prune(0, false) on unowned dir deleted unrelated file: err=%v res=%+v", err, realRes)
	}
	if raw, err := os.ReadFile(userReport); err != nil || string(raw) != "keep-user-report\n" {
		t.Fatalf("artifacts/user-report.txt was damaged or removed: err=%v raw=%q", err, string(raw))
	}

	// Case 2: Active owned DiskStore with real cached action + artifact bundle AND unrelated user files.
	ownedRoot := t.TempDir()
	sOwned, err := cache.OpenDiskStore(ownedRoot)
	if err != nil {
		t.Fatal(err)
	}
	act := &graph.ActionResult{
		ActionKey:         "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
		Target:            "//demo/p:vet",
		Kind:              graph.KindVet,
		ExitCode:          0,
		InputCompleteness: graph.InputsToolchainStatic,
		RawLog:            "ok\n",
	}
	if err := sOwned.Put("main", act); err != nil {
		t.Fatal(err)
	}
	if _, err := sOwned.WriteArtifactBundle("main", act); err != nil {
		t.Fatal(err)
	}
	ownedUserReport := filepath.Join(ownedRoot, "artifacts", "user-report.txt")
	if err := os.MkdirAll(filepath.Dir(ownedUserReport), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownedUserReport, []byte("precious\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ownedScopeNote := filepath.Join(ownedRoot, ".gs-action-cache-v1", "scopes", "my-notes.txt")
	if err := os.MkdirAll(filepath.Dir(ownedScopeNote), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownedScopeNote, []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if dry, err := sOwned.Prune(0, true); err != nil || dry.RemovedFiles == 0 {
		t.Fatalf("expected dry-run Prune(0) on owned store to select owned cache files, got err=%v res=%+v", err, dry)
	}
	if realRes, err := sOwned.Prune(0, false); err != nil || realRes.RemovedFiles == 0 {
		t.Fatalf("expected real Prune(0) on owned store to remove owned cache files, got err=%v res=%+v", err, realRes)
	}
	if _, ok := sOwned.Lookup("main", act.ActionKey); ok {
		t.Fatalf("expected owned cached action removed by Prune(0)")
	}
	if raw, err := os.ReadFile(ownedUserReport); err != nil || string(raw) != "precious\n" {
		t.Fatalf("artifacts/user-report.txt inside active cache root was deleted/damaged: err=%v raw=%q", err, string(raw))
	}
	if raw, err := os.ReadFile(ownedScopeNote); err != nil || string(raw) != "notes\n" {
		t.Fatalf(".gs-action-cache-v1/scopes/my-notes.txt inside active cache root was deleted/damaged: err=%v raw=%q", err, string(raw))
	}
}

// TestV18_PythonValidProjectInStrictLinuxSandbox verifies P2 #7:
// valid Python projects pass compileall inside the read-only strict Linux
// sandbox by redirecting bytecode to writable scratch (using mounted /usr/bin/python3).
func TestV18_PythonValidProjectInStrictLinuxSandbox(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	if _, err := os.Stat("/usr/bin/python3"); err != nil {
		t.Skip("/usr/bin/python3 not installed")
	}
	ctx := context.Background()

	ws := filepath.Join(t.TempDir(), "ws")
	writeFile(t, ws, "pyproject.toml", "[project]\nname = \"pydemo\"\n")
	writeFile(t, ws, "demo.py", "def add(a, b):\n    return a + b\n")

	for _, mode := range []string{"local", "sandbox"} {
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
			Languages:     []string{"python"},
			Tier:          0,
			Strict:        true,
			NoCache:       true,
			ExtraEnv:      map[string]string{"PATH": "/usr/bin:/bin"},
		})
		if err != nil {
			t.Fatalf("%s error: %v", mode, err)
		}
		if r.Report.Summary.Status != "passed" || r.Report.Summary.VerifiedChecks == 0 {
			log := v18ActionRawLog(t, eng, "main", r, "")
			t.Fatalf("%s: valid Python project failed in strict mode: summary=%+v log=%q", mode, r.Report.Summary, log)
		}
	}

	// Break syntax in demo.py -> strict sandbox MUST fail too.
	writeFile(t, ws, "demo.py", "def add(a, b)\n    return a + b\n")
	sbStore, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, sbStore, buildexec.NewSandboxExecutor())
	rBroken, err := sbEng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Languages:     []string{"python"},
		Tier:          0,
		Strict:        true,
		NoCache:       true,
		ExtraEnv:      map[string]string{"PATH": "/usr/bin:/bin"},
	})
	if err != nil {
		t.Fatalf("broken python sandbox error: %v", err)
	}
	if rBroken.Report.Summary.Status != "failed" {
		t.Fatalf("expected syntax-broken Python project to fail in strict sandbox, got %+v", rBroken.Report.Summary)
	}
}
