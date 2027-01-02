//go:build linux

package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

// TestV15_StdlibSeedHelperProcess is invoked as an independent child OS process
// by TestV15_GoFlagsOverlayAndStdlibSeedLifecycle to verify cross-process seed
// reuse and diagnostics without leaving per-process seed leaks.
func TestV15_StdlibSeedHelperProcess(t *testing.T) {
	if os.Getenv("GS_V15_SEED_HELPER") != "1" {
		return
	}
	cacheRoot := os.Getenv("GS_SANDBOX_STDLIB_CACHE_DIR")
	ws := os.Getenv("GS_V15_HELPER_WS")
	sb := buildexec.NewSandboxExecutor()
	sb.StdlibCacheRoot = cacheRoot
	sb.MaxStdlibSeeds = 2
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, cache.NewMemoryStore(), sb)
	res, err := eng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          0,
		Strict:        true,
		NoCache:       true,
		Patterns:      []string{"//demo/p:vet"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || res.Report.Summary.Status != "passed" {
		t.Fatalf("helper sandbox vet failed: err=%v summary=%+v diags=%+v", err, res.Report.Summary, res.Report.RootDiagnostics)
	}
	st := sb.LastSeedStatus()
	raw, _ := json.Marshal(st)
	fmt.Printf("HELPER_SEED_STATUS=%s\n", string(raw))
}

// TestV15_GoFlagsOverlayAndStdlibSeedLifecycle verifies all patchset 14 review
// findings under the real Linux SandboxExecutor:
//  1. Local vs sandbox parity for workspace-local GOFLAGS -modfile=<checkout>/alt.mod.
//  2. Local vs sandbox parity for workspace-local GOFLAGS -overlay=<checkout>/overlay.json
//     including host-path entries in the overlay JSON Replace mapping.
//  3. Bounded, toolchain-keyed stdlib seed reuse across two independent OS
//     processes, explicit eviction beyond MaxStdlibSeeds, clean removal via
//     CleanupStdlibCache, and explicit seed/mount diagnostics in LastSeedStatus
//     and ActionHandle.DecisionChain.
func TestV15_GoFlagsOverlayAndStdlibSeedLifecycle(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	// 1. Local vs sandbox regression for GOFLAGS=-modfile=<checkout>/alt.mod.
	t.Run("local_vs_sandbox_modfile_flag", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		// Base go.mod is intentionally valid, while alt.mod declares the module
		// path imported by p/p.go (so vet only passes if -modfile is honored!).
		writeFile(t, ws, "go.mod", "module example.com/base\n\ngo 1.24\n")
		writeFile(t, ws, "alt.mod", "module example.com/altmod\n\ngo 1.24\n")
		writeFile(t, ws, "sub/sub.go", "package sub\n\nconst Greeting = \"hi\"\n")
		writeFile(t, ws, "p/p.go", "package p\n\nimport \"example.com/altmod/sub\"\n\nvar V = sub.Greeting\n")

		altModAbs := filepath.Join(ws, "alt.mod")
		goFlags := "-buildvcs=false -modfile=" + altModAbs

		localEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, cache.NewMemoryStore(), &buildexec.LocalExecutor{})
		rLocal, err := localEng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			NoCache:       true,
			Patterns:      []string{"//demo/p:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": goFlags},
		})
		if err != nil || rLocal.Report.Summary.Status != "passed" {
			t.Fatalf("local -modfile vet failed: err=%v summary=%+v diags=%+v", err, rLocal.Report.Summary, rLocal.Report.RootDiagnostics)
		}

		sb := buildexec.NewSandboxExecutor()
		sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, cache.NewMemoryStore(), sb)
		rSandbox, err := sbEng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			NoCache:       true,
			Patterns:      []string{"//demo/p:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": goFlags},
		})
		if err != nil || rSandbox.Report.Summary.Status != "passed" {
			t.Fatalf("sandbox -modfile vet failed (local passed): err=%v summary=%+v diags=%+v", err, rSandbox.Report.Summary, rSandbox.Report.RootDiagnostics)
		}
		pa := rSandbox.Plan.ByAddr["//demo/p:vet"]
		if pa == nil || !strings.Contains(pa.KeyInputs.Env["GOFLAGS"], "-modfile=/workspace/alt.mod") {
			t.Fatalf("expected canonical -modfile=/workspace/alt.mod in planned ActionKeyInputs.Env, got %+v", pa)
		}
		foundAltModInput := false
		for _, inp := range pa.Target.Inputs {
			if inp == "alt.mod" {
				foundAltModInput = true
				break
			}
		}
		if !foundAltModInput {
			t.Fatalf("expected alt.mod in planned target inputs, got %v", pa.Target.Inputs)
		}
	})

	// 2. Local vs sandbox regression for GOFLAGS=-overlay=<checkout>/overlay.json
	//    with absolute host checkout paths in Replace mapping.
	t.Run("local_vs_sandbox_overlay_flag_with_replace_mapping", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/ovtest\n\ngo 1.24\n")
		// Broken on-disk p/p.go, valid replacement overlays/fixed.go referenced via host checkout paths in overlay.json.
		writeFile(t, ws, "p/p.go", "package p\n\nvar Broken string = 123\n")
		writeFile(t, ws, "overlays/fixed.go", "package p\n\nvar OK string = \"fixed\"\n")

		origAbs := filepath.Join(ws, "p", "p.go")
		fixedAbs := filepath.Join(ws, "overlays", "fixed.go")
		ovJSON, err := json.Marshal(struct {
			Replace map[string]string `json:"Replace"`
		}{
			Replace: map[string]string{origAbs: fixedAbs},
		})
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "overlay.json", string(ovJSON))

		ovAbs := filepath.Join(ws, "overlay.json")
		goFlags := "-buildvcs=false -overlay=" + ovAbs

		localEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, cache.NewMemoryStore(), &buildexec.LocalExecutor{})
		rLocal, err := localEng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			NoCache:       true,
			Patterns:      []string{"//demo/p:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": goFlags},
		})
		if err != nil || rLocal.Report.Summary.Status != "passed" {
			t.Fatalf("local -overlay vet failed: err=%v summary=%+v diags=%+v", err, rLocal.Report.Summary, rLocal.Report.RootDiagnostics)
		}

		sb := buildexec.NewSandboxExecutor()
		sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, cache.NewMemoryStore(), sb)
		rSandbox, err := sbEng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			NoCache:       true,
			Patterns:      []string{"//demo/p:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": goFlags},
		})
		if err != nil || rSandbox.Report.Summary.Status != "passed" {
			t.Fatalf("sandbox -overlay vet failed (local passed): err=%v summary=%+v diags=%+v", err, rSandbox.Report.Summary, rSandbox.Report.RootDiagnostics)
		}
		pa := rSandbox.Plan.ByAddr["//demo/p:vet"]
		if pa == nil || !strings.Contains(pa.KeyInputs.Env["GOFLAGS"], "-overlay=/workspace/overlay.json") {
			t.Fatalf("expected canonical -overlay=/workspace/overlay.json in planned ActionKeyInputs.Env, got %+v", pa)
		}
		hasOv, hasFixed := false, false
		for _, inp := range pa.Target.Inputs {
			if inp == "overlay.json" {
				hasOv = true
			}
			if inp == "overlays/fixed.go" {
				hasFixed = true
			}
		}
		if !hasOv || !hasFixed {
			t.Fatalf("expected overlay.json and overlays/fixed.go in planned target inputs, got %v", pa.Target.Inputs)
		}
	})

	// 3. Cross-process bounded toolchain-keyed stdlib seed reuse, eviction,
	//    cleanup, and explicit seed/mount diagnostics.
	t.Run("stdlib_seed_cross_process_reuse_eviction_and_diagnostics", func(t *testing.T) {
		seedRoot := filepath.Join(t.TempDir(), "stdlib-seeds")
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/seedtest\n\ngo 1.24\n")
		writeFile(t, ws, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")

		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		runHelper := func() buildexec.SandboxSeedStatus {
			t.Helper()
			cmd := exec.Command(exe, "-test.run=^TestV15_StdlibSeedHelperProcess$", "-test.v")
			cmd.Env = append(os.Environ(),
				"GS_V15_SEED_HELPER=1",
				"GS_SANDBOX_STDLIB_CACHE_DIR="+seedRoot,
				"GS_V15_HELPER_WS="+ws,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("helper subprocess failed: %v\n%s", err, string(out))
			}
			for _, line := range strings.Split(string(out), "\n") {
				if raw, ok := strings.CutPrefix(strings.TrimSpace(line), "HELPER_SEED_STATUS="); ok {
					var st buildexec.SandboxSeedStatus
					if jerr := json.Unmarshal([]byte(raw), &st); jerr != nil {
						t.Fatalf("unmarshal helper seed status %q: %v", raw, jerr)
					}
					return st
				}
			}
			t.Fatalf("missing HELPER_SEED_STATUS in output:\n%s", string(out))
			return buildexec.SandboxSeedStatus{}
		}

		// Process 1 builds the toolchain-keyed seed.
		st1 := runHelper()
		if st1.SeedState != "built" {
			t.Fatalf("expected process 1 SeedState=built, got %+v", st1)
		}
		if st1.MountMode != "overlay_userxattr" && st1.MountMode != "overlay" && st1.MountMode != "tmpfs_copy" {
			t.Fatalf("expected process 1 active seed MountMode, got %+v", st1)
		}

		// Process 2 (completely separate OS process) MUST reuse the exact same seed directory!
		st2 := runHelper()
		if st2.SeedState != "reused" || st2.SeedDir != st1.SeedDir {
			t.Fatalf("expected process 2 to reuse %q (SeedState=reused), got %+v", st1.SeedDir, st2)
		}

		ownedRoot := filepath.Join(seedRoot, ".gs-stdlib-cache-v1")
		seedsDir := filepath.Join(ownedRoot, "seeds")
		countSeeds := func() []string {
			entries, rerr := os.ReadDir(seedsDir)
			if rerr != nil {
				t.Fatalf("readdir %s: %v", seedsDir, rerr)
			}
			var names []string
			for _, e := range entries {
				if e.IsDir() && strings.HasPrefix(e.Name(), "tc-") {
					names = append(names, e.Name())
				}
			}
			return names
		}
		if seeds := countSeeds(); len(seeds) != 1 {
			t.Fatalf("expected exactly 1 shared toolchain seed after 2 separate processes, got %v", seeds)
		}

		// Plant two older ownership-marked synthetic toolchain seed entries; MaxStdlibSeeds=2 must evict the oldest.
		for idx, stale := range []string{"tc-0000000000000001", "tc-0000000000000002"} {
			d := filepath.Join(seedsDir, stale)
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, ".gs-stdlib-seed"), []byte("gitslice-stdlib-seed-v1:"+stale+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, ".ready"), []byte(stale+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			stamp := filepath.Join(d, ".stamp")
			if err := os.WriteFile(stamp, []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			oldTime := time.Now().Add(-time.Duration(24-idx) * time.Hour)
			_ = os.Chtimes(stamp, oldTime, oldTime)
		}

		sb := buildexec.NewSandboxExecutor()
		sb.StdlibCacheRoot = seedRoot
		sb.MaxStdlibSeeds = 2
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, cache.NewMemoryStore(), sb)
		res, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			NoCache:       true,
			Patterns:      []string{"//demo/p:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil || res.Report.Summary.Status != "passed" {
			t.Fatalf("eviction run failed: err=%v summary=%+v", err, res.Report.Summary)
		}
		if seeds := countSeeds(); len(seeds) != 2 {
			t.Fatalf("expected bounded eviction to retain 2 seeds (MaxStdlibSeeds=2), got %v", seeds)
		}
		if _, err := os.Stat(filepath.Join(seedsDir, "tc-0000000000000001")); !os.IsNotExist(err) {
			t.Fatalf("expected oldest stale seed tc-0000000000000001 to be evicted")
		}

		// Verify DecisionChain exposes sandbox-gocache diagnostics explicitly.
		foundDiag := false
		for _, h := range res.Report.ActionHandles {
			for _, dc := range h.DecisionChain {
				if strings.HasPrefix(dc, "sandbox-gocache[seed=reused,mount=") {
					foundDiag = true
					break
				}
			}
		}
		if !foundDiag {
			t.Fatalf("expected sandbox-gocache diagnostic in ActionHandles DecisionChain, got %+v", res.Report.ActionHandles)
		}

		// Explicit cleanup removes the owned cache subdir cleanly while preserving seedRoot itself.
		if err := sb.CleanupStdlibCache(); err != nil {
			t.Fatalf("CleanupStdlibCache failed: %v", err)
		}
		if _, err := os.Stat(ownedRoot); !os.IsNotExist(err) {
			t.Fatalf("expected ownedRoot %q removed after CleanupStdlibCache", ownedRoot)
		}
	})
}
