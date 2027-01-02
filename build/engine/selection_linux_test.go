//go:build linux

package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

func TestRelativePathToolSelection(t *testing.T) {
	forEachToolExecutor(t, func(t *testing.T, executor buildexec.Executor) {
		root := t.TempDir()
		writeFile(t, root, "pyproject.toml", "[project]\nname='demo'\n")
		writeFile(t, root, "demo.py", "x = 1\n")
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, executor)
		opts := engine.RunOptions{
			WorkspaceRoot: root, Account: "demo", Tier: 1, Strict: true,
			ExtraEnv: map[string]string{"PATH": "tools:" + os.Getenv("PATH")},
		}
		run := func(exit, want string) string {
			t.Helper()
			writeFile(t, root, "tools/python3", "#!/bin/sh\nexit "+exit+"\n")
			if err := os.Chmod(filepath.Join(root, "tools/python3"), 0755); err != nil {
				t.Fatal(err)
			}
			r, err := eng.RunBuild(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			action := r.Plan.ByAddr["//demo:py-check"]
			if action == nil || r.Report.Summary.Status != want {
				t.Fatalf("wrapper exit %s: want %s, got %+v", exit, want, r.Report.Summary)
			}
			return action.ActionKey
		}
		before := run("0", "passed")
		if after := run("23", "failed"); before == after {
			t.Fatal("changing the selected wrapper must change the action key")
		}
	})
}

func TestMissingCommandDoesNotUseParentPath(t *testing.T) {
	root := t.TempDir()
	req := buildexec.CommandRequest{
		WorkspaceRoot: root, WorkDir: root,
		Argv:      []string{"sh", "-c", "exit 0"},
		TargetEnv: map[string]string{"PATH": t.TempDir()},
	}
	forEachToolExecutor(t, func(t *testing.T, ex buildexec.Executor) {
		if r := ex.Run(context.Background(), req); r.ExitCode == 0 || !strings.Contains(r.Output, "not found in $PATH") {
			t.Fatalf("%T used an unexpected lookup: %+v", ex, r)
		}
	})
}

func forEachToolExecutor(t *testing.T, check func(*testing.T, buildexec.Executor)) {
	t.Helper()
	t.Run("local", func(t *testing.T) { check(t, &buildexec.LocalExecutor{}) })
	t.Run("sandbox", func(t *testing.T) {
		if err := buildexec.ProbeSandbox(); err != nil {
			t.Skip(err)
		}
		check(t, buildexec.NewSandboxExecutor())
	})
}

func TestGoFlagsOverrideParity(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeFile(t, root, "demo.go", "package demo\nconst X = 1\n")
	t.Setenv("GOFLAGS", "-n")
	forEachToolExecutor(t, func(t *testing.T, ex buildexec.Executor) {
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, ex)
		run := func(flags map[string]string, noCache bool, want string) {
			t.Helper()
			r, err := eng.RunBuild(context.Background(), engine.RunOptions{
				WorkspaceRoot: root, Account: "demo", Tier: 0, Strict: true,
				ExtraEnv: flags, NoCache: noCache,
			})
			if err != nil {
				t.Fatal(err)
			}
			s := r.Report.Summary
			if s.Status != want || s.RequiredChecks == 0 || (want == "failed" && s.VerifiedChecks != 0) {
				t.Fatalf("overrides %v, noCache=%v: want %s, got %+v", flags, noCache, want, s)
			}
		}
		override := map[string]string{"GOFLAGS": "-buildvcs=false"}
		run(override, false, "passed")
		run(override, false, "passed")
		run(override, true, "passed")
		run(nil, false, "failed")
	})
}
