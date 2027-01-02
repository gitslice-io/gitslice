package cc_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/cc"
	"gitslice.io/gitslice/build/workspace"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCCRealToolchainCMakeSoundness(t *testing.T) {
	if _, err := exec.LookPath("cmake"); err != nil {
		t.Skip("cmake not installed")
	}
	if _, err := exec.LookPath("ctest"); err != nil {
		t.Skip("ctest not installed")
	}
	ws := t.TempDir()
	writeFile(t, ws, "CMakeLists.txt", `cmake_minimum_required(VERSION 3.16)
project(demo C)
enable_testing()
add_subdirectory(sub)
`)
	writeFile(t, ws, "sub/CMakeLists.txt", `add_executable(demo_test main.c ../src/build/helper.c)
target_compile_definitions(demo_test PRIVATE EXPECTED=42)
add_test(NAME check_val COMMAND demo_test)
`)
	writeFile(t, ws, "src/build/helper.c", `int helper_offset(void) { return 0; }`+"\n")
	writeFile(t, ws, "sub/val.inl", `static int get_val(void) { return 42; }`+"\n")
	writeFile(t, ws, "sub/main.c", `#include "val.inl"
extern int helper_offset(void);
#ifdef BREAK_BUILD
#error broken by CFLAGS
#endif
int main(void) { return (get_val() + helper_offset()) == EXPECTED ? 0 : 1; }
`)

	newEng := func() *engine.Engine {
		reg := lang.NewRegistry(cc.New())
		store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "cas"))
		if err != nil {
			t.Fatal(err)
		}
		return engine.New(reg, workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	}
	run := func(eng *engine.Engine, tier int, extraEnv map[string]string) *engine.RunResult {
		t.Helper()
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "local",
			Languages:     []string{"cc"},
			Tier:          tier,
			Strict:        true,
			ExtraEnv:      extraEnv,
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		return res
	}

	eng := newEng()
	if s := run(eng, 1, nil); s.Report.Summary.Status != "passed" {
		t.Fatalf("initial CMake strict build failed: %+v", s.Report)
	}

	// 1. Mutate sub/CMakeLists.txt -> MUST fail.
	writeFile(t, ws, "sub/CMakeLists.txt", `add_executable(demo_test main.c ../src/build/helper.c)
target_compile_definitions(demo_test PRIVATE EXPECTED=999)
add_test(NAME check_val COMMAND demo_test)
`)
	if s := run(eng, 1, nil); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating sub/CMakeLists.txt: %+v", s.Report)
	}
	writeFile(t, ws, "sub/CMakeLists.txt", `add_executable(demo_test main.c ../src/build/helper.c)
target_compile_definitions(demo_test PRIVATE EXPECTED=42)
add_test(NAME check_val COMMAND demo_test)
`)

	// 2. Mutate sub/val.inl -> MUST fail.
	writeFile(t, ws, "sub/val.inl", `static int get_val(void) { return 7; }`+"\n")
	if s := run(eng, 1, nil); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating sub/val.inl: %+v", s.Report)
	}
	writeFile(t, ws, "sub/val.inl", `static int get_val(void) { return 42; }`+"\n")

	// 2b. Mutate nested src/build/helper.c (#26.14) -> MUST fail.
	writeFile(t, ws, "src/build/helper.c", `int helper_offset(void) { return 10; }`+"\n")
	if s := run(eng, 1, nil); s.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after mutating nested src/build/helper.c (#26.14): %+v", s.Report)
	}
	writeFile(t, ws, "src/build/helper.c", `int helper_offset(void) { return 0; }`+"\n")

	// 3. Tier 0 seed (cc-build cached) -> delete build/ -> Tier 1 strict run (#8.10).
	eng2 := newEng()
	if s0 := run(eng2, 0, nil); s0.Report.Summary.Status != "passed" {
		t.Fatalf("Tier 0 CMake seed failed: %+v", s0.Report)
	}
	if err := os.RemoveAll(filepath.Join(ws, "build")); err != nil {
		t.Fatal(err)
	}
	if s1 := run(eng2, 1, nil); s1.Report.Summary.Status != "passed" {
		t.Fatalf("Tier 1 CMake failed after deleting build/ with cached cc-build (#8.10): %+v", s1.Report)
	}

	// 4. Changing CFLAGS must reconfigure CMake (no stale CMakeCache.txt!) and FAIL.
	if sEnv := run(eng2, 1, map[string]string{"CFLAGS": "-DBREAK_BUILD"}); sEnv.Report.Summary.Status == "passed" {
		t.Fatalf("FALSE PASS after setting CFLAGS=-DBREAK_BUILD (stale CMakeCache.txt!): %+v", sEnv.Report)
	}
}

func TestCCNeverDeletesUserBuildOrBuilddir(t *testing.T) {
	runGit := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	assertBytes := func(t *testing.T, root, rel, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("sentinel file %s missing or unreadable: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("sentinel file %s corrupted: got %q, want %q", rel, string(got), want)
		}
	}

	t.Run("cmake_preserves_user_build_and_builddir_across_failures_fallbacks_and_gs_test", func(t *testing.T) {
		if _, err := exec.LookPath("cmake"); err != nil {
			t.Skip("cmake not installed")
		}
		if _, err := exec.LookPath("ctest"); err != nil {
			t.Skip("ctest not installed")
		}

		ws := t.TempDir()
		const keepBuildSrc = "int keep_from_build(void) { return 40; }\n"
		const localBuildTxt = "untracked-user-notes-in-build-dir\n"
		const keepBuilddirSrc = "int keep_from_builddir(void) { return 2; }\n"
		const localBuilddirTxt = "untracked-user-notes-in-builddir\n"

		writeFile(t, ws, "CMakeLists.txt", `cmake_minimum_required(VERSION 3.16)
project(safeout C)
enable_testing()
add_executable(app main.c build/keep.c builddir/keep.c)
add_test(NAME app_ok COMMAND app)
`)
		writeFile(t, ws, "build/keep.c", keepBuildSrc)
		writeFile(t, ws, "builddir/keep.c", keepBuilddirSrc)
		writeFile(t, ws, "main.c", `extern int keep_from_build(void);
extern int keep_from_builddir(void);
#ifdef FAIL_CFG
#error forced failure
#endif
int main(void) { return (keep_from_build() + keep_from_builddir()) == 42 ? 0 : 1; }
`)
		runGit(t, ws, "init", "-q")
		runGit(t, ws, "add", ".")
		runGit(t, ws, "commit", "-q", "-m", "init")

		// Add untracked local files inside build/ and builddir/ after git commit.
		writeFile(t, ws, "build/local.txt", localBuildTxt)
		writeFile(t, ws, "builddir/local.txt", localBuilddirTxt)

		checkSentinels := func(phase string) {
			t.Helper()
			assertBytes(t, ws, "build/keep.c", keepBuildSrc)
			assertBytes(t, ws, "build/local.txt", localBuildTxt)
			assertBytes(t, ws, "builddir/keep.c", keepBuilddirSrc)
			assertBytes(t, ws, "builddir/local.txt", localBuilddirTxt)
			if _, err := os.Stat(filepath.Join(ws, "build", "CMakeCache.txt")); err == nil {
				t.Fatalf("%s: CMake must not write CMakeCache.txt into user build/ dir", phase)
			}
		}

		cacheDir := filepath.Join(t.TempDir(), "cas")
		store, err := cache.OpenDiskStore(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(lang.NewRegistry(cc.New()), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})

		// 1. Force first attempt to fail via CFLAGS=-DFAIL_CFG.
		resFail, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "local",
			Languages:     []string{"cc"},
			Tier:          1,
			Strict:        true,
			ExtraEnv:      map[string]string{"CFLAGS": "-DFAIL_CFG"},
		})
		if err != nil {
			t.Fatalf("RunBuild (forced fail): %v", err)
		}
		if resFail.Report.Summary.Status == "passed" {
			t.Fatalf("expected forced-failure build to fail, got %+v", resFail.Report.Summary)
		}
		checkSentinels("after forced failure")

		// 2. Retry with a failing fake ninja on PATH to exercise the Ninja->default
		//    generator fallback in its own separate empty directory.
		fakeBin := t.TempDir()
		fakeNinja := filepath.Join(fakeBin, "ninja")
		if err := os.WriteFile(fakeNinja, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		resFallback, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "local",
			Languages:     []string{"cc"},
			Tier:          1,
			Strict:        true,
			ExtraEnv: map[string]string{
				"CFLAGS": "-DOK_FLAG=1",
				"PATH":   fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
			},
		})
		if err != nil || resFallback.Report.Summary.Status != "passed" {
			t.Fatalf("retry with ninja fallback failed: err=%v report=%+v", err, resFallback)
		}
		checkSentinels("after ninja fallback retry")

		// 3. Invoke `gs test` directly (Kinds=[KindTest]) with another flag change.
		resTestOnly, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "local",
			Languages:     []string{"cc"},
			Tier:          1,
			Kinds:         []graph.TargetKind{graph.KindTest},
			Strict:        true,
			ExtraEnv:      map[string]string{"CFLAGS": "-DOK_FLAG=2"},
		})
		if err != nil || resTestOnly.Report.Summary.Status != "passed" {
			t.Fatalf("direct KindTest run failed: err=%v report=%+v", err, resTestOnly)
		}
		checkSentinels("after direct gs test")
	})

	t.Run("meson_never_invokes_rm_and_preserves_user_builddir", func(t *testing.T) {
		ws := t.TempDir()
		const keepBuilddirSrc = "int meson_keep(void) { return 7; }\n"
		const localBuilddirTxt = "untracked-meson-builddir-file\n"

		writeFile(t, ws, "meson.build", "project('safe_meson', 'c')\nexecutable('demo', 'main.c', 'builddir/keep.c')\n")
		writeFile(t, ws, "main.c", "int main(void) { return 0; }\n")
		writeFile(t, ws, "builddir/keep.c", keepBuilddirSrc)
		runGit(t, ws, "init", "-q")
		runGit(t, ws, "add", ".")
		runGit(t, ws, "commit", "-q", "-m", "init")
		writeFile(t, ws, "builddir/local.txt", localBuilddirTxt)

		// Stub `meson` and poison `rm` on PATH to guarantee ZERO recursive deletion.
		fakeBin := t.TempDir()
		rmLog := filepath.Join(t.TempDir(), "rm.log")
		mesonLog := filepath.Join(t.TempDir(), "meson.log")
		writeExec := func(name, body string) {
			p := filepath.Join(fakeBin, name)
			if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		writeExec("rm", "#!/bin/sh\necho \"$@\" >> "+rmLog+"\nexit 99\n")
		writeExec("meson", `#!/bin/sh
echo "$@" >> `+mesonLog+`
case "$1" in
  --version)
    echo "1.5.0"
    exit 0
    ;;
  setup)
    if [ "${CFLAGS:-}" = "-DFAIL_MESON" ]; then
      echo "simulated meson setup failure" >&2
      exit 1
    fi
    bdir="$2"
    mkdir -p "$bdir/meson-private"
    echo "ok" > "$bdir/meson-private/coredata.dat"
    exit 0
    ;;
  compile|test)
    exit 0
    ;;
esac
exit 0
`)

		cacheDir := filepath.Join(t.TempDir(), "cas")
		store, err := cache.OpenDiskStore(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(lang.NewRegistry(cc.New()), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
		pathWithStubs := fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")

		// 1. Forced setup failure.
		resFail, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "local",
			Languages:     []string{"cc"},
			Tier:          1,
			Strict:        true,
			ExtraEnv:      map[string]string{"PATH": pathWithStubs, "CFLAGS": "-DFAIL_MESON"},
		})
		if err != nil || resFail.Report.Summary.Status == "passed" {
			t.Fatalf("expected forced meson failure, err=%v res=%+v", err, resFail)
		}
		assertBytes(t, ws, "builddir/keep.c", keepBuilddirSrc)
		assertBytes(t, ws, "builddir/local.txt", localBuilddirTxt)

		// 2. Retry with valid flags + direct KindTest.
		resPass, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "local",
			Languages:     []string{"cc"},
			Tier:          1,
			Strict:        true,
			ExtraEnv:      map[string]string{"PATH": pathWithStubs, "CFLAGS": "-DOK=1"},
		})
		if err != nil || resPass.Report.Summary.Status != "passed" {
			t.Fatalf("meson retry failed: err=%v res=%+v", err, resPass)
		}
		resTest, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "local",
			Languages:     []string{"cc"},
			Tier:          1,
			Kinds:         []graph.TargetKind{graph.KindTest},
			Strict:        true,
			ExtraEnv:      map[string]string{"PATH": pathWithStubs, "CFLAGS": "-DOK=2"},
		})
		if err != nil || resTest.Report.Summary.Status != "passed" {
			t.Fatalf("meson direct KindTest failed: err=%v res=%+v", err, resTest)
		}
		assertBytes(t, ws, "builddir/keep.c", keepBuilddirSrc)
		assertBytes(t, ws, "builddir/local.txt", localBuilddirTxt)

		if raw, err := os.ReadFile(rmLog); err == nil && len(raw) > 0 {
			t.Fatalf("meson build/test must NEVER invoke rm, saw: %s", string(raw))
		}
	})
}
