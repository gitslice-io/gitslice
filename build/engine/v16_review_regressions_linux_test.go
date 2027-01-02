//go:build linux

package engine_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

// TestV16_GoFlagsQuotedOverlayAndSafeStdlibCacheMaintenance verifies both
// patchset 15 inline review findings:
//  1. Go-exact GOFLAGS tokenization/serialization preserves mid-token
//     apostrophes and quoted backslashes across discovery, planning, and
//     sandbox execution (`owner's.json` mapping to broken code vs `owners.json`
//     mapping to valid code MUST fail identically in local and sandbox runs;
//     quoted filenames with spaces, apostrophes, and backslashes match native Go).
//  2. Stdlib cache eviction and CleanupStdlibCache operate strictly inside an
//     ownership-marked `.gs-stdlib-cache-v1` subdirectory, validate exact seed
//     and build markers before deleting entries, and preserve all unrelated
//     sentinel files/directories (`note.txt`, `tc-notes`, `.tmp-documents`,
//     unmarked dirs under `seeds/` and `staging/`).
func TestV16_GoFlagsQuotedOverlayAndSafeStdlibCacheMaintenance(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	// 1. Apostrophe in overlay filename alongside sibling without apostrophe + quoted backslash.
	t.Run("apostrophe_overlay_filename_and_quoted_backslash_parity", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/quotetest\n\ngo 1.24\n")
		writeFile(t, ws, "p/demo.go", "package p\n\nvar X = 1\n")
		writeFile(t, ws, "overlays/broken.go", "package p\n\nvar X = undefinedIdentifier\n")
		writeFile(t, ws, "overlays/valid.go", "package p\n\nvar X = 42\n")

		demoAbs := filepath.Join(ws, "p", "demo.go")
		brokenAbs := filepath.Join(ws, "overlays", "broken.go")
		validAbs := filepath.Join(ws, "overlays", "valid.go")

		writeOverlay := func(rel, target string) string {
			raw, err := json.Marshal(struct {
				Replace map[string]string `json:"Replace"`
			}{Replace: map[string]string{demoAbs: target}})
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, ws, rel, string(raw))
			return filepath.Join(ws, filepath.FromSlash(rel))
		}

		// Both files coexist so dropping the apostrophe would silently select owners.json and pass!
		brokenOvAbs := writeOverlay("owner's.json", brokenAbs)
		_ = writeOverlay("owners.json", validAbs)

		goFlags := "-buildvcs=false -overlay=" + brokenOvAbs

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
		if err != nil {
			t.Fatalf("local run error: %v", err)
		}
		if rLocal.Report.Summary.Status != "failed" {
			t.Fatalf("expected local vet with owner's.json (broken) to FAIL, got %+v", rLocal.Report.Summary)
		}

		sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, cache.NewMemoryStore(), buildexec.NewSandboxExecutor())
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
		if err != nil {
			t.Fatalf("sandbox run error: %v", err)
		}
		if rSandbox.Report.Summary.Status != "failed" {
			t.Fatalf("sandbox vet with owner's.json MUST FAIL (not drop apostrophe and pass via owners.json!), got %+v", rSandbox.Report.Summary)
		}
		pa := rSandbox.Plan.ByAddr["//demo/p:vet"]
		if pa == nil || !strings.Contains(pa.KeyInputs.Env["GOFLAGS"], "-overlay=/workspace/owner's.json") {
			t.Fatalf("expected canonical -overlay=/workspace/owner's.json preserved verbatim in planned GOFLAGS, got %+v", pa)
		}

		// Also verify Go-exact quoted field with space, apostrophe, and literal backslash!
		spacedOvAbs := writeOverlay(`sub dir/a\b's.json`, brokenAbs)
		quotedFlags := `-buildvcs=false "-overlay=` + spacedOvAbs + `"`
		toks, perr := graph.SplitGoFlags(quotedFlags)
		if perr != nil || len(toks) != 2 || toks[1] != "-overlay="+spacedOvAbs {
			t.Fatalf("SplitGoFlags must preserve backslash and apostrophe verbatim inside double-quoted field, got toks=%q err=%v", toks, perr)
		}
		translated := graph.TranslateGoFlagsForMount(quotedFlags, ws, buildexec.SandboxWorkspaceMount)
		wantQuoted := `-buildvcs=false "-overlay=/workspace/sub dir/a\b's.json"`
		if translated != wantQuoted {
			t.Fatalf("TranslateGoFlagsForMount mismatch:\n got: %s\nwant: %s", translated, wantQuoted)
		}
		rSpacedLocal, err := localEng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			NoCache:       true,
			Patterns:      []string{"//demo/p:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": quotedFlags},
		})
		if err != nil || rSpacedLocal.Report.Summary.Status != "failed" {
			t.Fatalf("expected local vet with quoted space+backslash+apostrophe overlay to FAIL, got err=%v summary=%+v", err, rSpacedLocal.Report.Summary)
		}
		rSpacedSB, err := sbEng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			NoCache:       true,
			Patterns:      []string{"//demo/p:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": quotedFlags},
		})
		if err != nil || rSpacedSB.Report.Summary.Status != "failed" {
			t.Fatalf("expected sandbox vet with quoted space+backslash+apostrophe overlay to FAIL, got err=%v summary=%+v", err, rSpacedSB.Report.Summary)
		}
	})

	// 2. Eviction and CleanupStdlibCache preserve unrelated sentinel files and unmarked directories.
	t.Run("stdlib_cache_eviction_and_cleanup_preserve_unrelated_sentinels", func(t *testing.T) {
		cacheRoot := t.TempDir()
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/safecache\n\ngo 1.24\n")
		writeFile(t, ws, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")

		ownedRoot := filepath.Join(cacheRoot, ".gs-stdlib-cache-v1")
		seedsDir := filepath.Join(ownedRoot, "seeds")
		stagingDir := filepath.Join(ownedRoot, "staging")

		// Plant unrelated sentinels directly in cacheRoot AND unmarked impostors inside ownedRoot!
		sentinels := []string{
			filepath.Join(cacheRoot, "note.txt"),
			filepath.Join(cacheRoot, "tc-notes", "keep.txt"),
			filepath.Join(cacheRoot, ".tmp-documents", "keep.txt"),
			filepath.Join(seedsDir, "tc-notes", "keep.txt"),
			filepath.Join(seedsDir, "tc-0000000000000099", "keep.txt"), // hex name but NO .gs-stdlib-seed marker!
			filepath.Join(stagingDir, ".tmp-documents", "keep.txt"),
			filepath.Join(stagingDir, "build-unmarked", "keep.txt"), // build-* name but NO .gs-stdlib-build marker!
		}
		oldTime := time.Now().Add(-2 * time.Hour)
		for _, p := range sentinels {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("sentinel-preserve\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(p, oldTime, oldTime)
			_ = os.Chtimes(filepath.Dir(p), oldTime, oldTime)
		}
		// Mark ownedRoot as an already-initialized GitSlice cache so eviction & cleanup operate on its owned entries.
		if err := os.WriteFile(filepath.Join(ownedRoot, ".gs-stdlib-cache-owner"), []byte("gitslice-sandbox-stdlib-cache-v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Plant properly ownership-marked old synthetic seeds and one old owned staging dir.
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
			ts := time.Now().Add(-time.Duration(24-idx) * time.Hour)
			_ = os.Chtimes(stamp, ts, ts)
		}
		staleBuildDir := filepath.Join(stagingDir, "build-stale-owned")
		if err := os.MkdirAll(staleBuildDir, 0o700); err != nil {
			t.Fatal(err)
		}
		staleBuildMarker := filepath.Join(staleBuildDir, ".gs-stdlib-build")
		if err := os.WriteFile(staleBuildMarker, []byte("gitslice-stdlib-build-v1:99999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(staleBuildMarker, oldTime, oldTime)

		sb := buildexec.NewSandboxExecutor()
		sb.StdlibCacheRoot = cacheRoot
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
			t.Fatalf("sandbox vet failed: err=%v summary=%+v", err, res.Report.Summary)
		}

		// Owned oldest seed and owned stale staging build MUST be evicted.
		if _, err := os.Stat(filepath.Join(seedsDir, "tc-0000000000000001")); !os.IsNotExist(err) {
			t.Fatalf("expected owned oldest seed tc-0000000000000001 to be evicted")
		}
		if _, err := os.Stat(staleBuildDir); !os.IsNotExist(err) {
			t.Fatalf("expected owned stale staging dir %q to be evicted", staleBuildDir)
		}

		// ALL unrelated/unmarked sentinels MUST survive eviction!
		checkSentinels := func(phase string) {
			t.Helper()
			for _, p := range sentinels {
				raw, rerr := os.ReadFile(p)
				if rerr != nil || string(raw) != "sentinel-preserve\n" {
					t.Fatalf("sentinel %q was damaged or deleted during %s: err=%v raw=%q", p, phase, rerr, string(raw))
				}
			}
		}
		checkSentinels("eviction")

		// CleanupStdlibCache MUST remove owned seeds (real seed + tc-0000000000000002) while preserving ALL sentinels!
		realSeedDir := sb.LastSeedStatus().SeedDir
		if realSeedDir == "" {
			t.Fatalf("expected non-empty SeedDir in LastSeedStatus: %+v", sb.LastSeedStatus())
		}
		if err := sb.CleanupStdlibCache(); err != nil {
			t.Fatalf("CleanupStdlibCache failed: %v", err)
		}
		if _, err := os.Stat(realSeedDir); !os.IsNotExist(err) {
			t.Fatalf("expected owned real seed %q removed by CleanupStdlibCache", realSeedDir)
		}
		if _, err := os.Stat(filepath.Join(seedsDir, "tc-0000000000000002")); !os.IsNotExist(err) {
			t.Fatalf("expected owned synthetic seed tc-0000000000000002 removed by CleanupStdlibCache")
		}
		checkSentinels("CleanupStdlibCache")

		// Also verify a clean cacheRoot with only an unrelated top-level note.txt removes .gs-stdlib-cache-v1 completely while keeping note.txt.
		cleanRoot := t.TempDir()
		topNote := filepath.Join(cleanRoot, "note.txt")
		if err := os.WriteFile(topNote, []byte("keep-me\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sbClean := buildexec.NewSandboxExecutor()
		sbClean.StdlibCacheRoot = cleanRoot
		engClean := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, cache.NewMemoryStore(), sbClean)
		if r2, err := engClean.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			NoCache:       true,
			Patterns:      []string{"//demo/p:vet"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		}); err != nil || r2.Report.Summary.Status != "passed" {
			t.Fatalf("cleanRoot run failed: err=%v summary=%+v", err, r2.Report.Summary)
		}
		if err := sbClean.CleanupStdlibCache(); err != nil {
			t.Fatalf("cleanRoot CleanupStdlibCache failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(cleanRoot, ".gs-stdlib-cache-v1")); !os.IsNotExist(err) {
			t.Fatalf("expected .gs-stdlib-cache-v1 removed when empty after CleanupStdlibCache")
		}
		if raw, err := os.ReadFile(topNote); err != nil || string(raw) != "keep-me\n" {
			t.Fatalf("expected top-level note.txt preserved after CleanupStdlibCache, got err=%v raw=%q", err, string(raw))
		}
	})
}
