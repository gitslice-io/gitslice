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
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

// TestV17_TrailingSpaceOverlayParityAndForeignCacheOwnership verifies both
// patchset 16 inline review findings:
//  1. Trailing spaces in distinct overlay filenames (`"overlay.json "` vs
//     `"overlay.json"`) and in overlay `Replace` target values (`"backup.txt "`
//     vs `"backup.txt"`) are preserved verbatim across discovery, planning,
//     and sandbox staging so strict sandbox verification reports the exact same
//     error as native `go vet` and `LocalExecutor`.
//  2. Pre-existing `.gs-stdlib-cache-v1` directories with an unrecognized
//     `.gs-stdlib-cache-owner` marker are never overwritten during sandbox
//     execution; seeding is skipped with an ownership-mismatch diagnostic while
//     foreign contents survive unchanged and the build still completes safely.
func TestV17_TrailingSpaceOverlayParityAndForeignCacheOwnership(t *testing.T) {
	if err := buildexec.ProbeSandbox(); err != nil {
		t.Skipf("Linux sandbox unavailable on this host: %v", err)
	}
	ctx := context.Background()

	runNativeGoVet := func(t *testing.T, ws, goFlags string) (int, string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "go", "vet", "./p")
		cmd.Dir = ws
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOENV=off", "GOFLAGS="+goFlags)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out)
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode(), string(out)
		}
		t.Fatalf("native go vet invocation failed: %v (%s)", err, string(out))
		return 1, string(out)
	}

	actionRawLog := func(t *testing.T, eng *engine.Engine, r *engine.RunResult, addr string) string {
		t.Helper()
		var parts []string
		for _, d := range r.Report.RootDiagnostics {
			parts = append(parts, d.Message)
		}
		for _, h := range r.Report.ActionHandles {
			if h.Target == addr {
				if exp, err := eng.ExplainAction("main", h.ActionID, false); err == nil && exp != nil && exp.RawLog != "" {
					parts = append(parts, exp.RawLog)
				}
			}
		}
		return strings.Join(parts, "\n")
	}

	// 1a. Coexisting `"overlay.json "` (broken) and `"overlay.json"` (valid) with quoted GOFLAGS.
	t.Run("trailing_space_overlay_filename_parity", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/trailspace\n\ngo 1.24\n")
		writeFile(t, ws, "p/demo.go", "package p\n\nvar X = 1\n")
		writeFile(t, ws, "overlays/broken.go", "package p\n\nvar X = missingName\n")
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

		// Trailing space selects broken code; sibling without trailing space selects valid code.
		brokenOvAbs := writeOverlay("overlay.json ", brokenAbs)
		_ = writeOverlay("overlay.json", validAbs)

		goFlags := `-buildvcs=false "-overlay=` + brokenOvAbs + `"`

		nativeCode, nativeOut := runNativeGoVet(t, ws, goFlags)
		if nativeCode == 0 || !strings.Contains(nativeOut, "missingName") {
			t.Fatalf("expected native go vet to fail with missingName, got code=%d out=%q", nativeCode, nativeOut)
		}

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
			ExtraEnv:      map[string]string{"GOFLAGS": goFlags},
		})
		if err != nil {
			t.Fatalf("local run error: %v", err)
		}
		localOut := actionRawLog(t, localEng, rLocal, "//demo/p:vet")
		if rLocal.Report.Summary.Status != "failed" || !strings.Contains(localOut, "missingName") {
			t.Fatalf("expected local vet to fail with missingName, got summary=%+v out=%q", rLocal.Report.Summary, localOut)
		}

		sbStore, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, sbStore, buildexec.NewSandboxExecutor())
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
		sbOut := actionRawLog(t, sbEng, rSandbox, "//demo/p:vet")
		if rSandbox.Report.Summary.Status != "failed" || !strings.Contains(sbOut, "missingName") {
			t.Fatalf("sandbox vet MUST fail with missingName matching native go vet (not trim trailing space to overlay.json!), got summary=%+v out=%q",
				rSandbox.Report.Summary, sbOut)
		}
		pa := rSandbox.Plan.ByAddr["//demo/p:vet"]
		if pa == nil || !strings.Contains(pa.KeyInputs.Env["GOFLAGS"], "/workspace/overlay.json ") {
			t.Fatalf("expected planned GOFLAGS to preserve trailing space in /workspace/overlay.json , got %+v", pa)
		}
	})

	// 1b. Normal overlay file whose absolute Replace value ends in `"backup.txt "` alongside `"backup.txt"`.
	t.Run("trailing_space_overlay_replace_target_parity", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/trailreplace\n\ngo 1.24\n")
		writeFile(t, ws, "p/demo.go", "package p\n\nvar X = 1\n")
		writeFile(t, ws, "overlays/backup.txt ", "package p\n\nvar X = missingName\n")
		writeFile(t, ws, "overlays/backup.txt", "package p\n\nvar X = 42\n")

		demoAbs := filepath.Join(ws, "p", "demo.go")
		brokenTargetAbs := filepath.Join(ws, "overlays", "backup.txt ")
		raw, err := json.Marshal(struct {
			Replace map[string]string `json:"Replace"`
		}{Replace: map[string]string{demoAbs: brokenTargetAbs}})
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "overlay.json", string(raw))
		ovAbs := filepath.Join(ws, "overlay.json")
		goFlags := "-buildvcs=false -overlay=" + ovAbs

		nativeCode, nativeOut := runNativeGoVet(t, ws, goFlags)
		if nativeCode == 0 || !strings.Contains(nativeOut, "missingName") {
			t.Fatalf("expected native go vet to fail with missingName, got code=%d out=%q", nativeCode, nativeOut)
		}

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
			ExtraEnv:      map[string]string{"GOFLAGS": goFlags},
		})
		if err != nil {
			t.Fatalf("local run error: %v", err)
		}
		localOut := actionRawLog(t, localEng, rLocal, "//demo/p:vet")
		if rLocal.Report.Summary.Status != "failed" || !strings.Contains(localOut, "missingName") {
			t.Fatalf("expected local vet to fail with missingName, got summary=%+v out=%q", rLocal.Report.Summary, localOut)
		}

		sbStore, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		sbEng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, sbStore, buildexec.NewSandboxExecutor())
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
		sbOut := actionRawLog(t, sbEng, rSandbox, "//demo/p:vet")
		if rSandbox.Report.Summary.Status != "failed" || !strings.Contains(sbOut, "missingName") {
			t.Fatalf("sandbox vet MUST fail with missingName matching native go vet (not trim Replace value to backup.txt!), got summary=%+v out=%q",
				rSandbox.Report.Summary, sbOut)
		}
	})

	// 2. End-to-end sandbox execution skips seeding and preserves foreign cache ownership markers unchanged.
	t.Run("foreign_stdlib_cache_marker_preserved_end_to_end", func(t *testing.T) {
		cacheRoot := t.TempDir()
		ownedRoot := filepath.Join(cacheRoot, ".gs-stdlib-cache-v1")
		if err := os.MkdirAll(ownedRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		foreignMarker := filepath.Join(ownedRoot, ".gs-stdlib-cache-owner")
		foreignBody := "custom-foreign-owner\n"
		if err := os.WriteFile(foreignMarker, []byte(foreignBody), 0o600); err != nil {
			t.Fatal(err)
		}
		foreignFile := filepath.Join(ownedRoot, "important.txt")
		if err := os.WriteFile(foreignFile, []byte("do-not-touch\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		ws := filepath.Join(t.TempDir(), "ws")
		writeFile(t, ws, "go.mod", "module example.com/foreigncache\n\ngo 1.24\n")
		writeFile(t, ws, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")

		sb := buildexec.NewSandboxExecutor()
		sb.StdlibCacheRoot = cacheRoot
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
			t.Fatalf("expected sandbox vet to still succeed without seeding when cache ownership mismatches, got err=%v summary=%+v", err, res.Report.Summary)
		}

		st := sb.LastSeedStatus()
		if st.SeedState != "skipped" || st.SeedDir != "" || !strings.Contains(st.FallbackReason, "ownership mismatch") {
			t.Fatalf("expected skipped seed with ownership mismatch diagnostic, got %+v", st)
		}
		if got, err := os.ReadFile(foreignMarker); err != nil || string(got) != foreignBody {
			t.Fatalf("foreign owner marker was altered: err=%v got=%q want=%q", err, string(got), foreignBody)
		}
		if got, err := os.ReadFile(foreignFile); err != nil || string(got) != "do-not-touch\n" {
			t.Fatalf("foreign file was altered: err=%v got=%q", err, string(got))
		}
		for _, sub := range []string{"seeds", "staging"} {
			if _, err := os.Lstat(filepath.Join(ownedRoot, sub)); !os.IsNotExist(err) {
				t.Fatalf("expected %q NOT to be created in foreign cache directory", sub)
			}
		}
	})
}
