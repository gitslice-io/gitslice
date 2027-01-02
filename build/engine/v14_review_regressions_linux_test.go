//go:build linux

package engine_test

import (
	"context"
	"net"
	"os"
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

// TestV14_PinnedDepsVetBuildGoWorkAndStagingDiagnostics verifies all patchset 13
// review findings under the real Linux SandboxExecutor:
//  1. PinnedDepsDigest is bound to static vet and build actions (mutating a
//     dependency's exported type from string to int invalidates BOTH vet and
//     build independently and matches --no-cache; missing digest withholds reuse).
//  2. Root go.work with `use ./app` works inside `/workspace` under both default
//     discovery and explicit absolute GOWORK, and reuses caches across relocated
//     checkouts (`alpha` -> `beta`).
//  3. Staging failures (such as an unrelated Unix domain socket) fail fast
//     before launching Go, surfacing a structured `sandbox_staging` diagnostic
//     naming the offending path with no misleading `GOPROXY=off` error.
//  4. ExecutionPolicyVersion bump to 4 rejects stale v3 entries.
func TestV14_PinnedDepsVetBuildGoWorkAndStagingDiagnostics(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	// Helper: build an offline host GOMODCACHE containing example.com/fixture v1.0.0.
	createFixtureModCache := func(t *testing.T, parent string) (hostMC, fixtureGoPath, goSum string) {
		t.Helper()
		hostMC = filepath.Join(parent, "host-modcache")
		fixtureDir := filepath.Join(hostMC, "example.com", "fixture@v1.0.0")
		if err := os.MkdirAll(fixtureDir, 0o755); err != nil {
			t.Fatal(err)
		}
		modContent := "module example.com/fixture\n\ngo 1.24\n"
		fixtureGo := "package fixture\n\nvar Data string = \"v1\"\n"
		fixtureGoPath = filepath.Join(fixtureDir, "fixture.go")
		if err := os.WriteFile(filepath.Join(fixtureDir, "go.mod"), []byte(modContent), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fixtureGoPath, []byte(fixtureGo), 0o644); err != nil {
			t.Fatal(err)
		}
		dlDir := filepath.Join(hostMC, "cache", "download", "example.com", "fixture", "@v")
		if err := os.MkdirAll(dlDir, 0o755); err != nil {
			t.Fatal(err)
		}
		modSum := goDirHash(map[string]string{"go.mod": modContent})
		zipSum := goDirHash(map[string]string{
			"example.com/fixture@v1.0.0/fixture.go": fixtureGo,
			"example.com/fixture@v1.0.0/go.mod":     modContent,
		})
		if err := os.WriteFile(filepath.Join(dlDir, "v1.0.0.mod"), []byte(modContent), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dlDir, "v1.0.0.ziphash"), []byte(zipSum+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dlDir, "v1.0.0.info"), []byte(`{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		goSum = "example.com/fixture v1.0.0 " + zipSum + "\n" +
			"example.com/fixture v1.0.0/go.mod " + modSum + "\n"
		return hostMC, fixtureGoPath, goSum
	}

	// 1. Static vet & build bind PinnedDepsDigest; mutating dependency exported type
	//    invalidates BOTH vet and build independently and agrees with --no-cache.
	t.Run("vet_and_build_pinned_deps_type_change", func(t *testing.T) {
		parent := t.TempDir()
		hostMC, fixtureGoPath, goSum := createFixtureModCache(t, parent)
		ws := filepath.Join(parent, "ws")
		writeFile(t, ws, "go.mod", "module example.com/consumer\n\ngo 1.24\n\nrequire example.com/fixture v1.0.0\n")
		writeFile(t, ws, "go.sum", goSum)
		writeFile(t, ws, "app/main.go", `package main

import (
	"fmt"
	"example.com/fixture"
)

func main() {
	var s string = fixture.Data
	fmt.Println(s)
}
`)
		store, err := cache.OpenDiskStore(filepath.Join(parent, "actions"))
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
		baseOpts := engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          2,
			Strict:        true,
			Patterns:      []string{"//demo/app:vet", "//demo/app:build"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false", "GOMODCACHE": hostMC, "GOPROXY": "off", "GOSUMDB": "off"},
		}

		// Seed vet and build.
		rSeed, err := eng.RunBuild(ctx, baseOpts)
		if err != nil || rSeed.Report.Summary.Status != "passed" || rSeed.Report.Summary.TargetsExecuted != 2 {
			t.Fatalf("seed vet+build failed: err=%v summary=%+v diags=%+v", err, rSeed.Report.Summary, rSeed.Report.RootDiagnostics)
		}

		// Repeat unchanged -> exact_hit for both vet and build (2/2 cached, 0 executed).
		rHit, err := eng.RunBuild(ctx, baseOpts)
		if err != nil || rHit.Report.Summary.Status != "passed" || rHit.Report.Summary.Coverage != "full" ||
			rHit.Report.Summary.TargetsCached != 2 || rHit.Report.Summary.TargetsExecuted != 0 {
			t.Fatalf("unchanged vet+build expected 2/2 exact_hit, got err=%v summary=%+v", err, rHit.Report.Summary)
		}

		// Mutate ONLY the dependency's exported type from string to int!
		if err := os.WriteFile(fixtureGoPath, []byte("package fixture\n\nvar Data int = 42\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Run vet and build INDEPENDENTLY so a vet failure cannot mask a stale build hit!
		for _, target := range []string{"//demo/app:vet", "//demo/app:build"} {
			warmOpts := baseOpts
			warmOpts.Patterns = []string{target}
			rWarm, err := eng.RunBuild(ctx, warmOpts)
			if err != nil {
				t.Fatalf("%s warm error: %v", target, err)
			}
			freshOpts := warmOpts
			freshOpts.NoCache = true
			rFresh, err := eng.RunBuild(ctx, freshOpts)
			if err != nil {
				t.Fatalf("%s fresh error: %v", target, err)
			}
			if rWarm.Report.Summary.Status != "failed" || rWarm.Report.Summary.TargetsExecuted != 1 || rWarm.Report.Summary.TargetsCached != 0 {
				t.Fatalf("%s warm MUST miss cache and fail after dependency type change, got summary=%+v", target, rWarm.Report.Summary)
			}
			if rFresh.Report.Summary.Status != "failed" || rWarm.Report.Summary.Status != rFresh.Report.Summary.Status {
				t.Fatalf("%s warm vs NoCache mismatch: warm=%+v fresh=%+v", target, rWarm.Report.Summary, rFresh.Report.Summary)
			}
		}

		// Withhold reuse when PinnedDepsRequired is true and PinnedDepsDigest is unavailable.
		tgt := &graph.Target{
			Address:           "//demo/app:build",
			Kind:              graph.KindBuild,
			CacheMode:         graph.CacheStrict,
			InputCompleteness: graph.InputsToolchainStatic,
		}
		keyIn := graph.ActionKeyInputs{
			Target:   tgt.Address,
			Kind:     tgt.Kind,
			Platform: "linux/amd64",
		}
		ak := graph.ComputeActionKey(keyIn)
		cached := &graph.ActionResult{
			SchemaVersion:     graph.ActionResultSchemaVersion,
			ActionKey:         ak,
			Target:            tgt.Address,
			Kind:              tgt.Kind,
			Scope:             "main",
			ExitCode:          0,
			Coverage:          graph.CoverageFull,
			Evidence:          graph.EvidenceExecuted,
			InputCompleteness: graph.InputsToolchainStatic,
			KeyInputs:         &keyIn,
		}
		rDec := graph.EvaluateReuseRead(graph.ReuseReadRequest{
			RequestedScope:     "main",
			Strict:             true,
			Target:             tgt,
			ActionKey:          ak,
			KeyInputs:          keyIn,
			PinnedDepsRequired: true,
			Cached:             cached,
		})
		if rDec.Allowed || rDec.Code != "pinned_deps_digest_missing" {
			t.Fatalf("expected pinned_deps_digest_missing on read without PinnedDepsDigest, got %+v", rDec)
		}
		wDec := graph.EvaluateReuseWrite(graph.ReuseWriteRequest{
			TargetCacheMode:    graph.CacheStrict,
			InputCompleteness:  graph.InputsToolchainStatic,
			PinnedDepsRequired: true,
			Result:             cached,
		})
		if wDec.Allowed || wDec.Code != "pinned_deps_digest_missing" {
			t.Fatalf("expected pinned_deps_digest_missing on write without PinnedDepsDigest, got %+v", wDec)
		}
	})

	// 2. Root go.work (`use ./app`) under default discovery AND explicit absolute GOWORK,
	//    plus checkout relocation (`alpha` -> `beta`).
	t.Run("gowork_default_explicit_and_relocated", func(t *testing.T) {
		// Ensure ambient GOWORK=off from outer go test invocations does not suppress default discovery.
		t.Setenv("GOWORK", "")
		parent := t.TempDir()
		alpha := filepath.Join(parent, "alpha")
		beta := filepath.Join(parent, "beta")
		for _, root := range []string{alpha, beta} {
			writeFile(t, root, "go.work", "go 1.24\n\nuse ./app\n")
			writeFile(t, root, "app/go.mod", "module example.com/wkapp\n\ngo 1.24\n")
			writeFile(t, root, "app/main.go", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"ok\") }\n")
		}
		store, err := cache.OpenDiskStore(filepath.Join(parent, "actions"))
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())

		// Default discovery in alpha (no explicit GOWORK).
		alphaDefault := engine.RunOptions{
			WorkspaceRoot: alpha,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			Patterns:      []string{"//demo/app:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		}
		r1, err := eng.RunBuild(ctx, alphaDefault)
		if err != nil || r1.Report.Summary.Status != "passed" || r1.Report.Summary.TargetsExecuted != 1 {
			t.Fatalf("alpha default go.work vet failed: err=%v summary=%+v diags=%+v", err, r1.Report.Summary, r1.Report.RootDiagnostics)
		}
		if pa := r1.Plan.ByAddr["//demo/app:vet"]; pa == nil || pa.KeyInputs.Env["GOWORK"] != "/workspace/go.work" {
			t.Fatalf("expected canonical GOWORK=/workspace/go.work in ActionKeyInputs, got %+v", pa)
		}

		// Explicit absolute GOWORK in alpha -> passes AND hits same canonical ActionKey!
		alphaExplicit := alphaDefault
		alphaExplicit.ExtraEnv = map[string]string{"GOFLAGS": "-buildvcs=false", "GOWORK": filepath.Join(alpha, "go.work")}
		r2, err := eng.RunBuild(ctx, alphaExplicit)
		if err != nil || r2.Report.Summary.Status != "passed" || r2.Report.Summary.TargetsCached != 1 || r2.Report.Summary.TargetsExecuted != 0 {
			t.Fatalf("alpha explicit GOWORK expected cached pass, got err=%v summary=%+v", err, r2.Report.Summary)
		}

		// Relocated checkout beta: both default discovery and explicit absolute GOWORK pass
		// (both warm cache hit AND fresh --no-cache execution!).
		for _, tc := range []struct {
			name   string
			goWork string
		}{
			{name: "default_discovery", goWork: ""},
			{name: "explicit_abs_gowork", goWork: filepath.Join(beta, "go.work")},
		} {
			betaOpts := alphaDefault
			betaOpts.WorkspaceRoot = beta
			betaOpts.ExtraEnv = map[string]string{"GOFLAGS": "-buildvcs=false"}
			if tc.goWork != "" {
				betaOpts.ExtraEnv["GOWORK"] = tc.goWork
			}
			rBetaWarm, err := eng.RunBuild(ctx, betaOpts)
			if err != nil || rBetaWarm.Report.Summary.Status != "passed" || rBetaWarm.Report.Summary.TargetsCached != 1 {
				t.Fatalf("beta %s warm expected cached pass, got err=%v summary=%+v", tc.name, err, rBetaWarm.Report.Summary)
			}
			betaFresh := betaOpts
			betaFresh.NoCache = true
			rBetaFresh, err := eng.RunBuild(ctx, betaFresh)
			if err != nil || rBetaFresh.Report.Summary.Status != "passed" || rBetaFresh.Report.Summary.TargetsExecuted != 1 {
				t.Fatalf("beta %s --no-cache expected executed pass, got err=%v summary=%+v diags=%+v",
					tc.name, err, rBetaFresh.Report.Summary, rBetaFresh.Report.RootDiagnostics)
			}
		}
	})

	// 3. Unrelated Unix domain socket fails fast BEFORE launching Go, reporting the
	//    staging error and offending path with no misleading GOPROXY=off error.
	t.Run("unix_socket_surfaces_staging_diagnostic_not_goproxy", func(t *testing.T) {
		// Use a short temp dir so Unix domain socket sun_path stays well under Linux's 108-byte limit.
		parent, err := os.MkdirTemp("", "gs-sock-*")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(parent)
		hostMC, _, goSum := createFixtureModCache(t, parent)
		ws := filepath.Join(parent, "ws")
		writeFile(t, ws, "go.mod", "module example.com/socktest\n\ngo 1.24\n\nrequire example.com/fixture v1.0.0\n")
		writeFile(t, ws, "go.sum", goSum)
		writeFile(t, ws, "app/main.go", `package main

import (
	"fmt"
	"example.com/fixture"
)

func main() { fmt.Println(fixture.Data) }
`)
		// Create an unrelated Unix domain socket inside the workspace.
		sockPath := filepath.Join(ws, "unrelated.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("create unix socket: %v", err)
		}
		defer ln.Close()

		store, err := cache.OpenDiskStore(filepath.Join(parent, "actions"))
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
		res, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			Patterns:      []string{"//demo/app:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false", "GOMODCACHE": hostMC, "GOPROXY": "off", "GOSUMDB": "off"},
		})
		if err != nil {
			t.Fatalf("expected structured staging diagnostic in RunResult, got hard error: %v", err)
		}
		if res.Report.Summary.Status != "failed" || res.Report.Summary.TargetsExecuted != 0 {
			t.Fatalf("expected staging failure before launching Go (status=failed, executed=0), got %+v", res.Report.Summary)
		}
		if len(res.Report.RootDiagnostics) == 0 {
			t.Fatalf("expected root staging diagnostic, got none")
		}
		d := res.Report.RootDiagnostics[0]
		if d.Category != "sandbox_staging" || d.Path != "unrelated.sock" || !strings.Contains(d.Message, "unrelated.sock") {
			t.Fatalf("expected sandbox_staging diagnostic naming unrelated.sock, got %+v", d)
		}
		if strings.Contains(d.Message, "GOPROXY=off") || strings.Contains(d.Message, "module lookup disabled") {
			t.Fatalf("diagnostic must not contain misleading module-download failure: %+v", d)
		}
	})

	// 4. Stale v3 ExecutionPolicyVersion entry is rejected under policy v4.
	t.Run("stale_v3_policy_version_rejected", func(t *testing.T) {
		tgt := &graph.Target{
			Address:           "//demo/p:test",
			Kind:              graph.KindTest,
			CacheMode:         graph.CacheStrict,
			InputCompleteness: graph.InputsWholeWorkspace,
		}
		keyIn := graph.ActionKeyInputs{
			Target:                  tgt.Address,
			Kind:                    tgt.Kind,
			Platform:                "linux/amd64",
			WorkspaceSnapshotDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			IsolationPolicy:         buildexec.IsolationPolicyLinuxSandboxV4,
			PinnedDepsDigest:        workspace.EmptyModCacheDigest,
		}
		ak := graph.ComputeActionKey(keyIn)
		staleV3 := &graph.ActionResult{
			SchemaVersion:          graph.ActionResultSchemaVersion,
			ActionKey:              ak,
			Target:                 tgt.Address,
			Kind:                   tgt.Kind,
			Scope:                  "main",
			ExitCode:               0,
			Coverage:               graph.CoverageFull,
			Evidence:               graph.EvidenceExecuted,
			InputCompleteness:      graph.InputsWholeWorkspace,
			FilesystemIsolated:     true,
			IsolationPolicy:        buildexec.IsolationPolicyLinuxSandboxV4,
			ExecutionPolicyVersion: 3,
			KeyInputs:              &keyIn,
		}
		dec := graph.EvaluateReuseRead(graph.ReuseReadRequest{
			RequestedScope:          "main",
			Strict:                  true,
			FilesystemIsolated:      true,
			IsolationPolicy:         buildexec.IsolationPolicyLinuxSandboxV4,
			Target:                  tgt,
			ActionKey:               ak,
			KeyInputs:               keyIn,
			WorkspaceSnapshotDigest: keyIn.WorkspaceSnapshotDigest,
			Cached:                  staleV3,
		})
		if dec.Allowed || dec.Code != "isolation_policy_mismatch" {
			t.Fatalf("expected v3 ExecutionPolicyVersion entry rejected with isolation_policy_mismatch, got %+v", dec)
		}
	})
}
