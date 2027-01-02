//go:build linux

package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

// TestV13_SandboxDifferentialMatrix_ModCacheCheckoutPathUmaskAndControl seeds
// the Action CAS under the real Linux SandboxExecutor, then varies one
// condition at a time (module cache contents, checkout location, process umask,
// unkeyed ExtraReadOnlyPaths, stale v2 policy version) alongside an unchanged
// control, comparing each warm strict run against `--no-cache` under the exact
// same condition.
func TestV13_SandboxDifferentialMatrix_ModCacheCheckoutPathUmaskAndControl(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	// 1. Unchanged control: proves safe strict reuse still works (exact_hit, 0 executed, full coverage).
	t.Run("unchanged_control_reuses_strict_cache", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/ctrl\n\ngo 1.24\n")
		writeFile(t, ws, "p/p_test.go", `package p
import (
	"os"
	"testing"
)
func TestControl(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil || wd != "/workspace/p" {
		t.Fatalf("expected /workspace/p, got %q err=%v", wd, err)
	}
}
`)
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
		opts := engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			Patterns:      []string{"//demo/p:test"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		}
		r1, err := eng.RunBuild(ctx, opts)
		if err != nil || r1.Report.Summary.Status != "passed" || r1.Report.Summary.TargetsExecuted != 1 {
			t.Fatalf("seed failed: err=%v summary=%+v", err, r1.Report.Summary)
		}
		if r1.Settings.IsolationPolicy != buildexec.IsolationPolicyLinuxSandboxV4 {
			t.Fatalf("expected policy %q, got %q", buildexec.IsolationPolicyLinuxSandboxV4, r1.Settings.IsolationPolicy)
		}
		rWarm, err := eng.RunBuild(ctx, opts)
		if err != nil || rWarm.Report.Summary.Status != "passed" || rWarm.Report.Summary.Coverage != "full" || rWarm.Report.Summary.TargetsCached != 1 || rWarm.Report.Summary.TargetsExecuted != 0 {
			t.Fatalf("expected unchanged control exact_hit, got err=%v summary=%+v", err, rWarm.Report.Summary)
		}
		noCache := opts
		noCache.NoCache = true
		rFresh, err := eng.RunBuild(ctx, noCache)
		if err != nil || rFresh.Report.Summary.Status != rWarm.Report.Summary.Status {
			t.Fatalf("warm vs NoCache mismatch on control: warm=%s fresh=%s err=%v", rWarm.Report.Summary.Status, rFresh.Report.Summary.Status, err)
		}
	})

	// 2. Host $GOMODCACHE isolation + resolved pinned dep content keying + ExtraReadOnlyPaths withholding.
	t.Run("modcache_contents_and_extra_ro_paths", func(t *testing.T) {
		parent := t.TempDir()
		hostMC := filepath.Join(parent, "host-modcache")
		fixtureDir := filepath.Join(hostMC, "example.com", "fixture@v1.0.0")
		if err := os.MkdirAll(fixtureDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fixtureFile := filepath.Join(fixtureDir, "data.txt")
		if err := os.WriteFile(fixtureFile, []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Part A: Unreferenced host $GOMODCACHE file is hidden from default Linux sandbox.
		ws := filepath.Join(parent, "ws")
		writeFile(t, ws, "go.mod", "module example.com/mctest\n\ngo 1.24\n")
		writeFile(t, ws, "p/p_test.go", `package p
import (
	"os"
	"path/filepath"
	"testing"
)
func TestHostModCacheHidden(t *testing.T) {
	if mc := os.Getenv("GOMODCACHE"); mc != "/gomodcache" {
		t.Fatalf("expected GOMODCACHE=/gomodcache, got %q", mc)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("GOMODCACHE"), "example.com", "fixture@v1.0.0", "data.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected unreferenced host module cache file to be invisible, got err=%v", err)
	}
}
`)
		store, err := cache.OpenDiskStore(filepath.Join(parent, "actions"))
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
		opts := engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			Patterns:      []string{"//demo/p:test"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false", "GOMODCACHE": hostMC},
		}
		r1, err := eng.RunBuild(ctx, opts)
		if err != nil || r1.Report.Summary.Status != "passed" {
			t.Fatalf("Part A seed failed: err=%v summary=%+v", err, r1.Report.Summary)
		}
		// Mutate host $GOMODCACHE/example.com/fixture@v1.0.0/data.txt -> warm AND NoCache MUST agree!
		if err := os.WriteFile(fixtureFile, []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		rWarm, err := eng.RunBuild(ctx, opts)
		if err != nil || rWarm.Report.Summary.Status != "passed" {
			t.Fatalf("Part A warm failed: err=%v summary=%+v", err, rWarm.Report.Summary)
		}
		noCache := opts
		noCache.NoCache = true
		rFresh, err := eng.RunBuild(ctx, noCache)
		if err != nil || rFresh.Report.Summary.Status != rWarm.Report.Summary.Status {
			t.Fatalf("Part A warm vs NoCache mismatch: warm=%s fresh=%s err=%v", rWarm.Report.Summary.Status, rFresh.Report.Summary.Status, err)
		}

		// Part B: MaterializePinnedDepsTree content-hashes resolved module files so any edit changes digest.
		if err := os.WriteFile(fixtureFile, []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mt1, err := workspace.MaterializePinnedDepsTree(hostMC, []string{fixtureDir}, nil)
		if err != nil {
			t.Fatalf("MaterializePinnedDepsTree v1: %v", err)
		}
		defer mt1.Cleanup()
		if err := os.WriteFile(fixtureFile, []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mt2, err := workspace.MaterializePinnedDepsTree(hostMC, []string{fixtureDir}, nil)
		if err != nil {
			t.Fatalf("MaterializePinnedDepsTree v2: %v", err)
		}
		defer mt2.Cleanup()
		if mt1.WorkspaceSnapshotDigest == mt2.WorkspaceSnapshotDigest {
			t.Fatalf("expected MaterializePinnedDepsTree digest to change when module file changes (%s)", mt1.WorkspaceSnapshotDigest)
		}

		// Part D: Real Go module with `require` resolved from host $GOMODCACHE.
		// Staging copies and content-hashes ONLY resolved modules into `/gomodcache`.
		// Mutating a file inside `$GOMODCACHE/example.com/fixture@v1.0.0/data.txt`
		// changes `PinnedDepsDigest` -> warm strict run misses cache, re-executes,
		// fails, and matches `--no-cache`.
		depWS := filepath.Join(parent, "dep-ws")
		modContent := "module example.com/fixture\n\ngo 1.24\n"
		fixtureGo := "package fixture\n\nimport _ \"embed\"\n\n//go:embed data.txt\nvar Data string\n"
		if err := os.WriteFile(filepath.Join(fixtureDir, "go.mod"), []byte(modContent), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fixtureDir, "fixture.go"), []byte(fixtureGo), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fixtureFile, []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Populate minimal GOMODCACHE download metadata + matching go.sum hashes.
		dlDir := filepath.Join(hostMC, "cache", "download", "example.com", "fixture", "@v")
		if err := os.MkdirAll(dlDir, 0o755); err != nil {
			t.Fatal(err)
		}
		modSum := goDirHash(map[string]string{"go.mod": modContent})
		zipSum := goDirHash(map[string]string{
			"example.com/fixture@v1.0.0/data.txt":   "v1\n",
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
		writeFile(t, depWS, "go.mod", "module example.com/consumer\n\ngo 1.24\n\nrequire example.com/fixture v1.0.0\n")
		writeFile(t, depWS, "go.sum",
			"example.com/fixture v1.0.0 "+zipSum+"\n"+
				"example.com/fixture v1.0.0/go.mod "+modSum+"\n",
		)
		writeFile(t, depWS, "p/p_test.go", `package p
import (
	"strings"
	"testing"
	"example.com/fixture"
)
func TestFixtureData(t *testing.T) {
	if strings.TrimSpace(fixture.Data) != "v1" {
		t.Fatalf("expected fixture.Data=v1, got %q", fixture.Data)
	}
}
`)
		depStore, err := cache.OpenDiskStore(filepath.Join(parent, "dep-actions"))
		if err != nil {
			t.Fatal(err)
		}
		depEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, depStore, buildexec.NewSandboxExecutor())
		depOpts := engine.RunOptions{
			WorkspaceRoot: depWS,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			Patterns:      []string{"//demo/p:test"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false", "GOMODCACHE": hostMC, "GOPROXY": "off", "GOSUMDB": "off"},
		}
		dSeed, err := depEng.RunBuild(ctx, depOpts)
		if err != nil || dSeed.Report.Summary.Status != "passed" || dSeed.Report.Summary.TargetsExecuted != 1 {
			t.Fatalf("Part D seed failed: err=%v summary=%+v", err, dSeed.Report.Summary)
		}
		// Unchanged external dep -> verified strict exact_hit.
		dHit, err := depEng.RunBuild(ctx, depOpts)
		if err != nil || dHit.Report.Summary.Status != "passed" || dHit.Report.Summary.TargetsCached != 1 || dHit.Report.Summary.TargetsExecuted != 0 {
			t.Fatalf("Part D unchanged control expected exact_hit, got err=%v summary=%+v", err, dHit.Report.Summary)
		}
		// Mutate $GOMODCACHE/example.com/fixture@v1.0.0/data.txt in place -> MUST miss cache, fail, and match NoCache!
		if err := os.WriteFile(fixtureFile, []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		dWarm, err := depEng.RunBuild(ctx, depOpts)
		if err != nil {
			t.Fatalf("Part D warm error: %v", err)
		}
		depNoCache := depOpts
		depNoCache.NoCache = true
		dFresh, err := depEng.RunBuild(ctx, depNoCache)
		if err != nil {
			t.Fatalf("Part D fresh error: %v", err)
		}
		if dWarm.Report.Summary.Status != "failed" || dWarm.Report.Summary.TargetsExecuted != 1 || dWarm.Report.Summary.Status != dFresh.Report.Summary.Status {
			t.Fatalf("Part D mutated $GOMODCACHE MUST invalidate cache and match NoCache (failed): warm=%+v fresh=%+v",
				dWarm.Report.Summary, dFresh.Report.Summary)
		}

		// Part C: SandboxExecutor with ExtraReadOnlyPaths withholds strict reuse so edits never produce stale hits.
		extraDir := filepath.Join(parent, "extra-ro")
		if err := os.MkdirAll(extraDir, 0o755); err != nil {
			t.Fatal(err)
		}
		extraFile := filepath.Join(extraDir, "cfg.txt")
		if err := os.WriteFile(extraFile, []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "p/p_test.go", `package p
import (
	"os"
	"strings"
	"testing"
)
func TestReadsExtraRO(t *testing.T) {
	b, err := os.ReadFile("`+extraFile+`")
	if err != nil || strings.TrimSpace(string(b)) != "ok" {
		t.Fatalf("expected ok, got %q err=%v", string(b), err)
	}
}
`)
		sbExtra := buildexec.NewSandboxExecutor()
		sbExtra.ExtraReadOnlyPaths = []string{extraDir}
		extraStore, err := cache.OpenDiskStore(filepath.Join(parent, "extra-actions"))
		if err != nil {
			t.Fatal(err)
		}
		extraEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, extraStore, sbExtra)
		e1, err := extraEng.RunBuild(ctx, opts)
		if err != nil || e1.Report.Summary.Status != "passed" {
			t.Fatalf("Part C seed failed: err=%v summary=%+v", err, e1.Report.Summary)
		}
		if err := os.WriteFile(extraFile, []byte("bad\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		eWarm, err := extraEng.RunBuild(ctx, opts)
		if err != nil {
			t.Fatalf("Part C warm error: %v", err)
		}
		eFresh, err := extraEng.RunBuild(ctx, noCache)
		if err != nil {
			t.Fatalf("Part C fresh error: %v", err)
		}
		if eWarm.Report.Summary.Status != "failed" || eWarm.Report.Summary.Status != eFresh.Report.Summary.Status {
			t.Fatalf("Part C ExtraReadOnlyPaths MUST withhold strict reuse and match NoCache (fail): warm=%+v fresh=%+v",
				eWarm.Report.Summary, eFresh.Report.Summary)
		}
	})

	// 3. Checkout location change (`alpha/p` vs `beta/p`): sandbox mounts at canonical `/workspace`.
	t.Run("checkout_location_alpha_vs_beta_normalized", func(t *testing.T) {
		parent := t.TempDir()
		alpha := filepath.Join(parent, "alpha")
		beta := filepath.Join(parent, "beta")
		testSrc := `package p
import (
	"os"
	"path/filepath"
	"testing"
)
func TestCheckoutIndependent(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if wd != "/workspace/p" {
		t.Fatalf("expected canonical /workspace/p, got %q", wd)
	}
	if filepath.Base(filepath.Dir(wd)) != "workspace" {
		t.Fatalf("expected parent dir 'workspace', got %q", filepath.Base(filepath.Dir(wd)))
	}
}
`
		for _, root := range []string{alpha, beta} {
			writeFile(t, root, "go.mod", "module example.com/loc\n\ngo 1.24\n")
			writeFile(t, root, "p/p_test.go", testSrc)
		}

		store, err := cache.OpenDiskStore(filepath.Join(parent, "actions"))
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())

		alphaOpts := engine.RunOptions{
			WorkspaceRoot: alpha,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			Patterns:      []string{"//demo/p:test"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		}
		rAlpha, err := eng.RunBuild(ctx, alphaOpts)
		if err != nil || rAlpha.Report.Summary.Status != "passed" || rAlpha.Report.Summary.TargetsExecuted != 1 {
			t.Fatalf("alpha seed failed: err=%v summary=%+v", err, rAlpha.Report.Summary)
		}

		// Beta has identical tree at a different checkout path -> warm strict hit AND NoCache MUST agree!
		betaOpts := alphaOpts
		betaOpts.WorkspaceRoot = beta
		rBetaWarm, err := eng.RunBuild(ctx, betaOpts)
		if err != nil || rBetaWarm.Report.Summary.Status != "passed" || rBetaWarm.Report.Summary.TargetsCached != 1 || rBetaWarm.Report.Summary.TargetsExecuted != 0 {
			t.Fatalf("beta warm expected passed/cached=1, got err=%v summary=%+v", err, rBetaWarm.Report.Summary)
		}
		betaNoCache := betaOpts
		betaNoCache.NoCache = true
		rBetaFresh, err := eng.RunBuild(ctx, betaNoCache)
		if err != nil || rBetaFresh.Report.Summary.Status != rBetaWarm.Report.Summary.Status {
			t.Fatalf("beta warm vs NoCache mismatch: warm=%s fresh=%s err=%v", rBetaWarm.Report.Summary.Status, rBetaFresh.Report.Summary.Status, err)
		}
	})

	// 4. Process umask change (`0077` -> `0022`) with `0700` directory mode.
	t.Run("process_umask_0077_to_0022_and_0700_dir_mode", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/umasktest\n\ngo 1.24\n")
		secretDir := filepath.Join(ws, "secretdir")
		if err := os.MkdirAll(secretDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(secretDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "secretdir/item.txt", "private\n")
		writeFile(t, ws, "p/p_test.go", `package p
import (
	"os"
	"path/filepath"
	"testing"
)
func TestDirModeAndDeterministicUmask(t *testing.T) {
	info, err := os.Stat(filepath.Join("..", "secretdir"))
	if err != nil {
		t.Fatalf("stat secretdir: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected secretdir mode 0700, got %04o", perm)
	}
	// Deterministic umask 0022 inside sandbox means newly created 0666 file has mode 0644.
	tmpFile := filepath.Join(t.TempDir(), "probe")
	f, err := os.OpenFile(tmpFile, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	fi, err := os.Stat(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o644 {
		t.Fatalf("expected deterministic sandbox umask 0022 -> file mode 0644, got %04o", perm)
	}
}
`)

		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, buildexec.NewSandboxExecutor())
		opts := engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			Patterns:      []string{"//demo/p:test"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		}

		origUmask := syscall.Umask(0o077)
		defer syscall.Umask(origUmask)

		rSeed, err := eng.RunBuild(ctx, opts)
		if err != nil || rSeed.Report.Summary.Status != "passed" || rSeed.Report.Summary.TargetsExecuted != 1 {
			t.Fatalf("seed under umask 0077 failed: err=%v summary=%+v", err, rSeed.Report.Summary)
		}

		// Switch host process umask to 0022 -> BOTH warm strict AND NoCache MUST pass identically!
		syscall.Umask(0o022)
		rWarm, err := eng.RunBuild(ctx, opts)
		if err != nil || rWarm.Report.Summary.Status != "passed" || rWarm.Report.Summary.TargetsCached != 1 {
			t.Fatalf("warm under umask 0022 expected passed/cached=1, got err=%v summary=%+v", err, rWarm.Report.Summary)
		}
		noCache := opts
		noCache.NoCache = true
		rFresh, err := eng.RunBuild(ctx, noCache)
		if err != nil || rFresh.Report.Summary.Status != rWarm.Report.Summary.Status {
			t.Fatalf("warm vs NoCache mismatch under umask 0022: warm=%s fresh=%s err=%v", rWarm.Report.Summary.Status, rFresh.Report.Summary.Status, err)
		}
	})

	// 5. ExecutionPolicyVersion bump to 3 rejects v2 entries with isolation_policy_mismatch.
	t.Run("stale_v2_policy_version_rejected", func(t *testing.T) {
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
		}
		ak := graph.ComputeActionKey(keyIn)
		staleV2 := &graph.ActionResult{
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
			ExecutionPolicyVersion: 2,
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
			Cached:                  staleV2,
		})
		if dec.Allowed || dec.Code != "isolation_policy_mismatch" {
			t.Fatalf("expected v2 ExecutionPolicyVersion entry rejected with isolation_policy_mismatch, got %+v", dec)
		}
	})
}

func goDirHash(files map[string]string) string {
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		fsum := sha256.Sum256([]byte(files[name]))
		_, _ = fmt.Fprintf(h, "%s  %s\n", hex.EncodeToString(fsum[:]), name)
	}
	return "h1:" + base64.StdEncoding.EncodeToString(h.Sum(nil))
}
