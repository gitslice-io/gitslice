package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

// runNativeGoOracle executes clean `go vet ./...` and `go test -count=1 ./...`
// directly via the native Go toolchain across every go.mod under wsRoot.
// This independent oracle defines ground-truth pass/fail semantics for every
// differential soundness test.
func runNativeGoOracle(t *testing.T, wsRoot string, extraEnv map[string]string) (bool, string) {
	t.Helper()
	var modDirs []string
	err := filepath.WalkDir(wsRoot, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if d.Name() == "go.mod" {
			modDirs = append(modDirs, filepath.Dir(p))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk oracle modules: %v", err)
	}
	sort.Strings(modDirs)

	var combined strings.Builder
	for _, dir := range modDirs {
		for _, args := range [][]string{{"vet", "./..."}, {"test", "-count=1", "./..."}} {
			cmd := exec.Command("go", args...)
			cmd.Dir = dir
			env := append([]string(nil), os.Environ()...)
			for k, v := range extraEnv {
				env = append(env, k+"="+v)
			}
			cmd.Env = env
			out, runErr := cmd.CombinedOutput()
			combined.WriteString("[" + dir + " go " + strings.Join(args, " ") + "]\n")
			combined.Write(out)
			if runErr != nil {
				return false, combined.String()
			}
		}
	}
	return true, combined.String()
}

func assertMatchesNativeOracle(t *testing.T, label string, res *engine.RunResult, oraclePassed bool, oracleOut string) {
	t.Helper()
	engPassed := res.Report.Summary.Status == "passed"
	if engPassed != oraclePassed {
		t.Fatalf("%s: engine/oracle mismatch: engine=%s (failed=%d, coverage=%s) oraclePassed=%v\n--- oracle ---\n%s\n--- diagnostics ---\n%+v",
			label, res.Report.Summary.Status, res.Report.Summary.TargetsFailed, res.Report.Summary.Coverage,
			oraclePassed, oracleOut, res.Report.RootDiagnostics)
	}
}

type mockWorkspaceProvider struct {
	meta      workspace.Metadata
	baseBlobs map[string][]byte
}

func (m mockWorkspaceProvider) Name() string { return "mock" }
func (m mockWorkspaceProvider) LoadMetadata(string) (workspace.Metadata, error) {
	return m.meta, nil
}
func (m mockWorkspaceProvider) ReadBaseBlob(_ string, relPath, _ string) ([]byte, bool) {
	b, ok := m.baseBlobs[relPath]
	return b, ok
}

func sha256Hex(data []byte) string {
	s := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(s[:])
}

// TestDiff_ColdCacheAlwaysFailingTestNeverPoisonedByReaching verifies review
// thread #1: a cold cache plus an edit in a/a.go must never synthesize a
// passing definition-cutoff for an always-failing TestB in b, and partial
// reaching runs must never poison subsequent full (--reaching=false) runs.
func TestDiff_ColdCacheAlwaysFailingTestNeverPoisonedByReaching(t *testing.T) {
	for _, tc := range []struct {
		name  string
		editA string
	}{
		{
			name:  "comment_only_edit_cold_store",
			editA: "package a\n\n// comment only\nfunc Val() int { return 1 }\n",
		},
		{
			name:  "semantic_edit_cold_store",
			editA: "package a\n\nfunc Val() int { return 2 }\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			store, err := cache.OpenDiskStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			baseA := []byte("package a\n\nfunc Val() int { return 1 }\n")
			writeFile(t, ws, "go.mod", "module example.com/cold\n\ngo 1.24\n")
			writeFile(t, ws, "a/a.go", tc.editA)
			writeFile(t, ws, "b/b.go", "package b\n\nimport \"example.com/cold/a\"\n\nfunc Use() int { return a.Val() }\n")
			writeFile(t, ws, "b/b_test.go", "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { t.Fatal(\"always fails\") }\n")

			wsProv := mockWorkspaceProvider{
				meta:      workspace.Metadata{ChangedHint: map[string]bool{"a/a.go": true}},
				baseBlobs: map[string][]byte{"a/a.go": baseA},
			}
			eng := engine.New(all.DefaultRegistry(), wsProv, store, &buildexec.LocalExecutor{})
			ctx := context.Background()

			oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
			if oracleOK {
				t.Fatalf("expected native oracle to fail on TestB")
			}

			// Run 1: ReachingOnly=true on cold cache MUST fail and MUST NOT poison cache.
			res1, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "draft:cold",
				Tier:          1,
				AffectedOnly:  false,
				EarlyCutoff:   true,
				ReachingOnly:  true,
				ChangedPaths:  []string{"a/a.go"},
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil {
				t.Fatalf("run1: %v", err)
			}
			assertMatchesNativeOracle(t, "run1 reaching cold", res1, oracleOK, oracleOut)
			if res1.Reaching.CommentCutoffs != 0 {
				t.Fatalf("cold store must never emit CommentCutoff, got %+v", res1.Reaching)
			}

			// Run 2: ReachingOnly=false MUST also fail (zero cache poisoning).
			res2, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "draft:cold",
				Tier:          1,
				AffectedOnly:  false,
				EarlyCutoff:   true,
				ReachingOnly:  false,
				ChangedPaths:  []string{"a/a.go"},
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil {
				t.Fatalf("run2: %v", err)
			}
			assertMatchesNativeOracle(t, "run2 full after reaching", res2, oracleOK, oracleOut)
		})
	}

	// Partial reaching pass on TestPass must NOT poison a subsequent full run
	// containing an unreached always-failing sibling TestAlwaysFails.
	t.Run("partial_reaching_does_not_poison_full_test_run", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		baseP := []byte("package p\n\nfunc Foo() int { return 1 }\nfunc Bar() int { return 2 }\n")
		writeFile(t, ws, "go.mod", "module example.com/partial\n\ngo 1.24\n")
		writeFile(t, ws, "p/p.go", "package p\n\nfunc Foo() int { return 1 + 0 }\nfunc Bar() int { return 2 }\n")
		writeFile(t, ws, "p/p_test.go", `package p

import "testing"

func TestFoo(t *testing.T) {
	if Foo() != 1 { t.Fatal("bad foo") }
}

func TestAlwaysFails(t *testing.T) {
	_ = Bar()
	t.Fatal("unreached always fails")
}
`)
		wsProv := mockWorkspaceProvider{
			meta:      workspace.Metadata{ChangedHint: map[string]bool{"p/p.go": true}},
			baseBlobs: map[string][]byte{"p/p.go": baseP},
		}
		eng := engine.New(all.DefaultRegistry(), wsProv, store, &buildexec.LocalExecutor{})
		ctx := context.Background()

		// Run 1: Even with ReachingOnly=true (now a legacy no-op), native toolchain
		// orchestration executes the full package test target and catches TestAlwaysFails.
		oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
		resRun1, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "draft:partial",
			Tier:          1,
			AffectedOnly:  true,
			ReachingOnly:  true,
			ChangedPaths:  []string{"p/p.go"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("run 1: %v", err)
		}
		assertMatchesNativeOracle(t, "full run without reaching parser", resRun1, oracleOK, oracleOut)

		// Run 2: Full test run MUST NOT hit cache and MUST fail on TestAlwaysFails.
		resFull, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "draft:partial",
			Tier:          1,
			AffectedOnly:  false,
			ChangedPaths:  []string{"p/p.go"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("full run: %v", err)
		}
		assertMatchesNativeOracle(t, "second full run", resFull, oracleOK, oracleOut)
	})
}

// TestDiff_DeletedFileInvalidatesOwnerAndDependents verifies review thread #2:
// deleting p/gone.go while p/p.go still calls Gone() (or deleting an entire
// imported package) must invalidate owners/dependents and fail just like the
// native toolchain rather than passing with 0 actions.
func TestDiff_DeletedFileInvalidatesOwnerAndDependents(t *testing.T) {
	setup := func(t *testing.T) (string, *cache.DiskStore, map[string][]byte) {
		t.Helper()
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{
			"go.mod":          "module example.com/del\n\ngo 1.24\n",
			"p/p.go":          "package p\n\nfunc Call() int { return Gone() }\n",
			"p/gone.go":       "package p\n\nfunc Gone() int { return 42 }\n",
			"p/p_test.go":     "package p\n\nimport \"testing\"\n\nfunc TestCall(t *testing.T) {\n\tif Call() != 42 { t.Fatal(\"bad\") }\n}\n",
			"app/app.go":      "package app\n\nimport \"example.com/del/p\"\n\nfunc Run() int { return p.Call() }\n",
			"app/app_test.go": "package app\n\nimport \"testing\"\n\nfunc TestRun(t *testing.T) {\n\tif Run() != 42 { t.Fatal(\"bad\") }\n}\n",
		}
		blobs := make(map[string][]byte, len(files))
		for rel, content := range files {
			writeFile(t, ws, rel, content)
			blobs[rel] = []byte(content)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		seed, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot:       ws,
			Account:             "demo",
			Scope:               "main",
			Tier:                2,
			EarlyCutoff:         true,
			SaveBaseOnMainClean: true,
			ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil || seed.Report.Summary.Status != "passed" {
			t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
		}
		return ws, store, blobs
	}

	t.Run("deleted_file_detected_via_BaseFiles", func(t *testing.T) {
		ws, store, blobs := setup(t)
		if err := os.Remove(filepath.Join(ws, "p", "gone.go")); err != nil {
			t.Fatal(err)
		}
		baseFiles := make(map[string]workspace.BaseFile, len(blobs))
		for rel, b := range blobs {
			baseFiles[rel] = workspace.BaseFile{ContentHash: sha256Hex(b)}
		}
		eng := engine.New(all.DefaultRegistry(), mockWorkspaceProvider{
			meta:      workspace.Metadata{BaseFiles: baseFiles},
			baseBlobs: blobs,
		}, store, &buildexec.LocalExecutor{})

		oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "draft:del-base",
			Tier:          1,
			AffectedOnly:  true,
			EarlyCutoff:   true,
			ReachingOnly:  true,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		if res.Report.Summary.TargetsSelected == 0 {
			t.Fatalf("deleted file must select affected targets, got 0 selected")
		}
		assertMatchesNativeOracle(t, "deleted via BaseFiles", res, oracleOK, oracleOut)
	})

	t.Run("deleted_file_detected_via_ChangedHint", func(t *testing.T) {
		ws, store, blobs := setup(t)
		if err := os.Remove(filepath.Join(ws, "p", "gone.go")); err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), mockWorkspaceProvider{
			meta:      workspace.Metadata{ChangedHint: map[string]bool{"p/gone.go": true}},
			baseBlobs: blobs,
		}, store, &buildexec.LocalExecutor{})

		oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "draft:del-hint",
			Tier:          1,
			AffectedOnly:  true,
			EarlyCutoff:   true,
			ReachingOnly:  true,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		assertMatchesNativeOracle(t, "deleted via ChangedHint", res, oracleOK, oracleOut)
	})

	t.Run("deleted_entire_package_widens_and_catches_broken_importer", func(t *testing.T) {
		ws, store, blobs := setup(t)
		if err := os.RemoveAll(filepath.Join(ws, "p")); err != nil {
			t.Fatal(err)
		}
		baseFiles := make(map[string]workspace.BaseFile, len(blobs))
		for rel, b := range blobs {
			baseFiles[rel] = workspace.BaseFile{ContentHash: sha256Hex(b)}
		}
		eng := engine.New(all.DefaultRegistry(), mockWorkspaceProvider{
			meta:      workspace.Metadata{BaseFiles: baseFiles},
			baseBlobs: blobs,
		}, store, &buildexec.LocalExecutor{})

		oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "draft:del-pkg",
			Tier:          1,
			AffectedOnly:  true,
			Strict:        true,
			EarlyCutoff:   true,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		if res.Report.Summary.WidenedReason == "" {
			t.Fatalf("expected WidenedReason when owning package disappeared")
		}
		assertMatchesNativeOracle(t, "deleted entire package", res, oracleOK, oracleOut)
	})
}

// TestDiff_BuildNamedModuleAndPackageNotSkipped verifies review thread #3:
// directories named "build" (both a nested Go module build/go.mod and a regular
// Go package internal/cmd/build) are discovered, verified, and wired to consumers.
func TestDiff_BuildNamedModuleAndPackageNotSkipped(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.work", "go 1.24\n\nuse (\n\t.\n\t./build\n)\n")
	writeFile(t, ws, "go.mod", "module example.com/root\n\ngo 1.24\n")
	writeFile(t, ws, "internal/cmd/build/cmd.go", "package build\n\nfunc Name() string { return \"build\" }\n")
	writeFile(t, ws, "internal/cmd/build/cmd_test.go", "package build\n\nimport \"testing\"\n\nfunc TestName(t *testing.T) {\n\tif Name() != \"build\" { t.Fatal(\"bad\") }\n}\n")
	writeFile(t, ws, "app/app.go", "package app\n\nimport \"example.com/root/internal/cmd/build\"\n\nfunc Title() string { return build.Name() }\n")
	writeFile(t, ws, "app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc TestTitle(t *testing.T) {\n\tif Title() != \"build\" { t.Fatal(\"bad\") }\n}\n")
	writeFile(t, ws, "build/go.mod", "module example.com/root/build\n\ngo 1.24\n")
	writeFile(t, ws, "build/engine/eng.go", "package engine\n\nfunc Version() int { return 1 }\n")
	writeFile(t, ws, "build/engine/eng_test.go", "package engine\n\nimport \"testing\"\n\nfunc TestVersion(t *testing.T) {\n\tif Version() != 1 { t.Fatal(\"bad\") }\n}\n")

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	res1, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          2,
		EarlyCutoff:   true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("clean RunBuild: %v", err)
	}
	for _, addr := range []string{
		"//demo/build/engine:vet",
		"//demo/build/engine:test",
		"//demo/internal/cmd/build:vet",
		"//demo/internal/cmd/build:test",
		"//demo/app:test",
	} {
		if res1.Graph.Targets[addr] == nil {
			t.Fatalf("missing target %s under build-named path", addr)
		}
	}
	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	assertMatchesNativeOracle(t, "clean build-named modules", res1, oracleOK, oracleOut)

	// Break nested build/engine module -> must be caught.
	writeFile(t, ws, "build/engine/eng.go", "package engine\n\nfunc Version() int { return 999 }\n")
	oracleOK, oracleOut = runNativeGoOracle(t, ws, nil)
	res2, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:break-build-mod",
		Tier:          1,
		AffectedOnly:  true,
		Strict:        true,
		EarlyCutoff:   true,
		ChangedPaths:  []string{"build/engine/eng.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("break nested build module: %v", err)
	}
	assertMatchesNativeOracle(t, "broken build/engine module", res2, oracleOK, oracleOut)

	// Restore build/engine and break internal/cmd/build -> must invalidate consumer app.
	writeFile(t, ws, "build/engine/eng.go", "package engine\n\nfunc Version() int { return 1 }\n")
	writeFile(t, ws, "internal/cmd/build/cmd.go", "package build\n\nfunc Name() string { return \"wrong\" }\n")
	oracleOK, oracleOut = runNativeGoOracle(t, ws, nil)
	res3, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:break-build-pkg",
		Tier:          1,
		AffectedOnly:  true,
		Strict:        true,
		EarlyCutoff:   true,
		ChangedPaths:  []string{"internal/cmd/build/cmd.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("break internal/cmd/build: %v", err)
	}
	if res3.Plan.ByAddr["//demo/app:test"] == nil || res3.Plan.ByAddr["//demo/app:test"].Status != graph.StatusMiss {
		t.Fatalf("expected consumer //demo/app:test to be invalidated when internal/cmd/build changes")
	}
	assertMatchesNativeOracle(t, "broken internal/cmd/build package", res3, oracleOK, oracleOut)
}

// TestDiff_TestdataFixtureEditInvalidatesTestCache verifies review thread #4:
// testdata fixtures (both in subpackages and at module root) are hashed as test
// inputs without creating bogus Go targets inside testdata/.
func TestDiff_TestdataFixtureEditInvalidatesTestCache(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/fixtures\n\ngo 1.24\n")
	writeFile(t, ws, "root.go", "package fixtures\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "testdata/root.txt", "root-ok")
	writeFile(t, ws, "root_test.go", `package fixtures

import (
	"os"
	"testing"
)

func TestRootFixture(t *testing.T) {
	b, err := os.ReadFile("testdata/root.txt")
	if err != nil || string(b) != "root-ok" {
		t.Fatalf("bad root fixture: %q %v", string(b), err)
	}
}
`)
	writeFile(t, ws, "p/p.go", "package p\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "p/testdata/fixture.txt", "sub-ok")
	writeFile(t, ws, "p/testdata/sample.go", "package sample\n// not a real package to compile!\nfunc Broken( {\n")
	writeFile(t, ws, "p/p_test.go", `package p

import (
	"os"
	"testing"
)

func TestSubFixture(t *testing.T) {
	b, err := os.ReadFile("testdata/fixture.txt")
	if err != nil || string(b) != "sub-ok" {
		t.Fatalf("bad sub fixture: %q %v", string(b), err)
	}
}
`)

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot:       ws,
		Account:             "demo",
		Scope:               "main",
		Tier:                2,
		EarlyCutoff:         true,
		SaveBaseOnMainClean: true,
		ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || seed.Report.Summary.Status != "passed" {
		t.Fatalf("seed failed: err=%v summary=%+v diags=%+v", err, seed.Report.Summary, seed.Report.RootDiagnostics)
	}
	for addr := range seed.Graph.Targets {
		if strings.Contains(addr, "testdata") {
			t.Fatalf("must not discover Go target inside testdata: %s", addr)
		}
	}

	// Edit ONLY p/testdata/fixture.txt -> must cache-miss and fail.
	writeFile(t, ws, "p/testdata/fixture.txt", "sub-broken")
	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	resSub, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:sub-fixture",
		Tier:          1,
		AffectedOnly:  true,
		EarlyCutoff:   true,
		ReachingOnly:  true,
		ChangedPaths:  []string{"p/testdata/fixture.txt"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("sub fixture run: %v", err)
	}
	assertMatchesNativeOracle(t, "subpackage testdata edit", resSub, oracleOK, oracleOut)

	// Restore subpackage fixture, edit ONLY root testdata/root.txt -> must cache-miss and fail.
	writeFile(t, ws, "p/testdata/fixture.txt", "sub-ok")
	writeFile(t, ws, "testdata/root.txt", "root-broken")
	oracleOK, oracleOut = runNativeGoOracle(t, ws, nil)
	resRoot, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:root-fixture",
		Tier:          1,
		AffectedOnly:  true,
		EarlyCutoff:   true,
		ReachingOnly:  true,
		ChangedPaths:  []string{"testdata/root.txt"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("root fixture run: %v", err)
	}
	assertMatchesNativeOracle(t, "root testdata edit", resRoot, oracleOK, oracleOut)
}

// TestDiff_GoEmbedAfterDeclarationInvalidatesCache verifies review thread #5:
// //go:embed directives appearing after package-level declarations are still
// tracked as inputs so asset-only edits invalidate the cache.
func TestDiff_GoEmbedAfterDeclarationInvalidatesCache(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/embedpkg\n\ngo 1.24\n")
	writeFile(t, ws, "assets/payload.txt", "expected-payload")
	writeFile(t, ws, "assets/assets.go", `package assets

import _ "embed"

var Header = "declared-before-embed"

//go:embed payload.txt
var Payload string
`)
	writeFile(t, ws, "assets/assets_test.go", `package assets

import "testing"

func TestPayload(t *testing.T) {
	if Payload != "expected-payload" {
		t.Fatalf("unexpected payload %q", Payload)
	}
}
`)

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot:       ws,
		Account:             "demo",
		Scope:               "main",
		Tier:                2,
		EarlyCutoff:         true,
		SaveBaseOnMainClean: true,
		ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || seed.Report.Summary.Status != "passed" {
		t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
	}

	// Edit ONLY the embedded asset file -> must invalidate cache and fail.
	writeFile(t, ws, "assets/payload.txt", "broken-payload")
	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	res, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:embed",
		Tier:          1,
		AffectedOnly:  true,
		EarlyCutoff:   true,
		ReachingOnly:  true,
		ChangedPaths:  []string{"assets/payload.txt"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("embed edit run: %v", err)
	}
	assertMatchesNativeOracle(t, "go:embed after var edit", res, oracleOK, oracleOut)
}

// TestDiff_RootModuleBatchFallbackPreservesWorkDir verifies review thread #6:
// when a batched go test run in a root module fails and falls back to individual
// package execution, WorkDir remains the workspace root rather than changing
// into t.Dir (which would run ./a/a instead of ./a).
func TestDiff_RootModuleBatchFallbackPreservesWorkDir(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/rootbatch\n\ngo 1.24\n")
	writeFile(t, ws, "a/a.go", "package a\n\nfunc V() int { return 1 }\n")
	writeFile(t, ws, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestAFails(t *testing.T) { t.Fatal(\"real failure in ./a\") }\n")
	// Nested ./a/a passes so an erroneous WorkDir=ws/a running `./a` would falsely pass!
	writeFile(t, ws, "a/a/nested.go", "package nested\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "a/a/nested_test.go", "package nested\n\nimport \"testing\"\n\nfunc TestNestedPasses(t *testing.T) {}\n")
	writeFile(t, ws, "b/b.go", "package b\n\nfunc OK() bool { return true }\n")
	writeFile(t, ws, "b/b_test.go", "package b\n\nimport \"testing\"\n\nfunc TestBPasses(t *testing.T) {}\n")

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	res, err := eng.RunBuild(context.Background(), engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		EarlyCutoff:   true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("RunBuild: %v", err)
	}
	assertMatchesNativeOracle(t, "root module batch fallback", res, oracleOK, oracleOut)
	if res.Report.Summary.TargetsFailed != 1 {
		t.Fatalf("expected exactly 1 failing target (//demo/a:test), got %+v", res.Report.Summary)
	}
	foundRealDiag := false
	for _, d := range res.Report.RootDiagnostics {
		if d.Target == "//demo/a:test" && strings.Contains(d.Message, "real failure in ./a") {
			foundRealDiag = true
		}
	}
	if !foundRealDiag {
		t.Fatalf("expected real TestAFails diagnostic from ./a, got %+v", res.Report.RootDiagnostics)
	}
}

// TestDiff_TransitiveDependencyBodyEdit_RustAndGo verifies review thread #7:
// in A -> B -> C, an internal body-only edit in C keeps intermediate B's compile
// check cached via early cutoff while invalidating A's runtime test target.
func TestDiff_TransitiveDependencyBodyEdit_RustAndGo(t *testing.T) {
	t.Run("rust_A_B_C_transitive_runtime_invalidation", func(t *testing.T) {
		ws := t.TempDir()
		writeFile(t, ws, "crates/c/Cargo.toml", "[package]\nname = \"c\"\nversion = \"0.1.0\"\n")
		writeFile(t, ws, "crates/c/src/lib.rs", "pub fn val() -> i32 { 1 }\n")
		writeFile(t, ws, "crates/b/Cargo.toml", "[package]\nname = \"b\"\nversion = \"0.1.0\"\n[dependencies]\nc = { path = \"../c\" }\n")
		writeFile(t, ws, "crates/b/src/lib.rs", "pub fn wrap() -> i32 { c::val() }\n")
		writeFile(t, ws, "crates/a/Cargo.toml", "[package]\nname = \"a\"\nversion = \"0.1.0\"\n[dependencies]\nb = { path = \"../b\" }\n")
		writeFile(t, ws, "crates/a/src/lib.rs", "pub fn top() -> i32 { b::wrap() }\n#[test]\nfn test_top() { assert_eq!(top(), 1); }\n")

		reg := all.DefaultRegistry()
		store := cache.NewMemoryStore()

		g1, err := reg.DiscoverGraph(lang.DiscoverOptions{WorkspaceRoot: ws, Account: "demo", Languages: []string{"rust"}})
		if err != nil {
			t.Fatalf("DiscoverGraph: %v", err)
		}
		snap1, err := workspace.CaptureSnapshot(ws, g1, store, workspace.LocalFSProvider{})
		if err != nil {
			t.Fatalf("CaptureSnapshot 1: %v", err)
		}
		// Mark synthetic Rust targets as toolchain-static for this transitive-invalidation unit test.
		for _, tgt := range g1.Targets {
			tgt.InputCompleteness = graph.InputsToolchainStatic
		}
		plan1, err := graph.PlanBuild(g1, graph.PlanOptions{
			Scope:                   "main",
			Platform:                "linux/amd64",
			FileDigests:             snap1.FileDigests,
			WorkspaceSnapshotDigest: snap1.WorkspaceSnapshotDigest,
			Cache:                   store,
		})
		if err != nil {
			t.Fatalf("PlanBuild 1: %v", err)
		}
		// Seed all targets as passing in main cache.
		for _, pa := range plan1.Actions {
			kc := pa.KeyInputs
			if err := store.Put("main", &graph.ActionResult{
				SchemaVersion:     graph.ActionResultSchemaVersion,
				ActionKey:         pa.ActionKey,
				Target:            pa.Target.Address,
				Kind:              pa.Target.Kind,
				ExitCode:          0,
				Coverage:          graph.CoverageFull,
				Evidence:          graph.EvidenceExecuted,
				InputCompleteness: graph.InputsToolchainStatic,
				KeyInputs:         &kc,
			}); err != nil {
				t.Fatalf("seed Put %s: %v", pa.Target.Address, err)
			}
		}

		// Body-only edit in C must invalidate transitive dependents conservatively.
		writeFile(t, ws, "crates/c/src/lib.rs", "pub fn val() -> i32 { 999 }\n")
		snap2, err := workspace.CaptureSnapshot(ws, g1, store, mockWorkspaceProvider{
			meta:      workspace.Metadata{ChangedHint: map[string]bool{"crates/c/src/lib.rs": true}},
			baseBlobs: map[string][]byte{"crates/c/src/lib.rs": []byte("pub fn val() -> i32 { 1 }\n")},
		})
		if err != nil {
			t.Fatalf("CaptureSnapshot 2: %v", err)
		}
		plan2, err := graph.PlanBuild(g1, graph.PlanOptions{
			Scope:                   "draft:rust-abc",
			Platform:                "linux/amd64",
			FileDigests:             snap2.FileDigests,
			WorkspaceSnapshotDigest: snap2.WorkspaceSnapshotDigest,
			ChangedPaths:            []string{"crates/c/src/lib.rs"},
			Cache:                   store,
		})
		if err != nil {
			t.Fatalf("PlanBuild 2: %v", err)
		}

		if got := plan2.ByAddr["//demo/crates/b:cargo-check"].Status; got != graph.StatusMiss {
			t.Fatalf("expected B:cargo-check cache miss on C edit without custom export parser, got %s", got)
		}
		if got := plan2.ByAddr["//demo/crates/a:cargo-test"].Status; got != graph.StatusMiss {
			t.Fatalf("expected A:cargo-test cache miss on transitive C body-only edit, got %s", got)
		}
		if plan2.ByAddr["//demo/crates/a:cargo-test"].ActionKey == plan1.ByAddr["//demo/crates/a:cargo-test"].ActionKey {
			t.Fatalf("A:cargo-test ActionKey must change when transitive dep C body changes")
		}
	})

	t.Run("go_A_B_C_real_execution_matches_oracle", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/abc\n\ngo 1.24\n")
		writeFile(t, ws, "c/c.go", "package c\n\nfunc Val() int { return 1 }\n")
		writeFile(t, ws, "b/b.go", "package b\n\nimport \"example.com/abc/c\"\n\nfunc Wrap() int { return c.Val() }\n")
		writeFile(t, ws, "a/a.go", "package a\n\nimport \"example.com/abc/b\"\n\nfunc Top() int { return b.Wrap() }\n")
		writeFile(t, ws, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestTop(t *testing.T) {\n\tif Top() != 1 { t.Fatalf(\"got %d\", Top()) }\n}\n")

		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		ctx := context.Background()

		seed, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot:       ws,
			Account:             "demo",
			Scope:               "main",
			Tier:                2,
			EarlyCutoff:         true,
			SaveBaseOnMainClean: true,
			ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil || seed.Report.Summary.Status != "passed" {
			t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
		}

		// Body-only edit in C:
		// - In fast mode (Strict=false), B:vet hits early_cutoff while A:test misses and FAILS.
		// - In strict mode (Strict=true), Go heuristic early cutoff is disabled so B:vet re-runs too, and A:test FAILS.
		writeFile(t, ws, "c/c.go", "package c\n\nfunc Val() int { return 999 }\n")
		oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)

		resFast, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "draft:go-abc-fast",
			Tier:          2,
			AffectedOnly:  false,
			Strict:        false,
			EarlyCutoff:   true,
			ChangedPaths:  []string{"c/c.go"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("fast RunBuild: %v", err)
		}
		if resFast.Plan.ByAddr["//demo/b:vet"].Status != graph.StatusMiss {
			t.Fatalf("expected //demo/b:vet miss without custom export parser, got %s", resFast.Plan.ByAddr["//demo/b:vet"].Status)
		}
		assertMatchesNativeOracle(t, "Go A->B->C fast mode", resFast, oracleOK, oracleOut)

		resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "draft:go-abc-strict",
			Tier:          1,
			AffectedOnly:  true,
			Strict:        true,
			EarlyCutoff:   true,
			ReachingOnly:  true, // --strict must override heuristic reaching & heuristic exports
			ChangedPaths:  []string{"c/c.go"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("strict RunBuild: %v", err)
		}
		if resStrict.Plan.ByAddr["//demo/b:vet"].Status != graph.StatusMiss {
			t.Fatalf("strict mode must disable Go heuristic early cutoff on //demo/b:vet, got %s", resStrict.Plan.ByAddr["//demo/b:vet"].Status)
		}
		assertMatchesNativeOracle(t, "Go A->B->C strict mode", resStrict, oracleOK, oracleOut)
	})
}

// TestDiff_EnvFlagChangeInvalidatesCacheAndVerifiedEquivalence verifies P0 #3
// and P1 #4: changing ExtraEnv invalidates both ActionKey cache hits and
// verified-equivalence cutoffs, and executes with the exact planned environment.
func TestDiff_EnvFlagChangeInvalidatesCacheAndVerifiedEquivalence(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/envtest\n\ngo 1.24\n")
	writeFile(t, ws, "envpkg/env.go", "package envpkg\n\nimport \"os\"\n\nfunc Mode() string { return os.Getenv(\"BUILD_TEST_MODE\") }\n")
	writeFile(t, ws, "envpkg/env_test.go", "package envpkg\n\nimport \"testing\"\n\nfunc TestMode(t *testing.T) {\n\tif Mode() != \"ok\" { t.Fatalf(\"unexpected mode %q\", Mode()) }\n}\n")

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	// Seed clean main with BUILD_TEST_MODE=ok.
	resOK, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot:       ws,
		Account:             "demo",
		Scope:               "main",
		Tier:                2,
		EarlyCutoff:         true,
		SaveBaseOnMainClean: true,
		ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false", "BUILD_TEST_MODE": "ok"},
	})
	if err != nil || resOK.Report.Summary.Status != "passed" {
		t.Fatalf("seed with ok env failed: err=%v summary=%+v", err, resOK.Report.Summary)
	}

	// Same files, changed ExtraEnv (BUILD_TEST_MODE=bad) -> MUST cache-miss and fail!
	badEnv := map[string]string{"GOFLAGS": "-buildvcs=false", "BUILD_TEST_MODE": "bad"}
	oracleOK, oracleOut := runNativeGoOracle(t, ws, badEnv)
	resBad, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          2,
		EarlyCutoff:   true,
		ExtraEnv:      badEnv,
	})
	if err != nil {
		t.Fatalf("bad env RunBuild: %v", err)
	}
	assertMatchesNativeOracle(t, "changed ExtraEnv cache invalidation", resBad, oracleOK, oracleOut)

	// Comment-only edit + changed ExtraEnv -> verifyEquivalentBaseline MUST reject
	// the "ok" baseline and execute with "bad" env (failing like the oracle).
	writeFile(t, ws, "envpkg/env.go", "package envpkg\n\n// comment only\nimport \"os\"\n\nfunc Mode() string { return os.Getenv(\"BUILD_TEST_MODE\") }\n")
	resCommentBadEnv, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:env-comment",
		Tier:          1,
		AffectedOnly:  true,
		EarlyCutoff:   true,
		ReachingOnly:  true,
		ChangedPaths:  []string{"envpkg/env.go"},
		ExtraEnv:      badEnv,
	})
	if err != nil {
		t.Fatalf("comment + bad env RunBuild: %v", err)
	}
	if resCommentBadEnv.Reaching.CommentCutoffs != 0 {
		t.Fatalf("changed env must prevent verified-equivalence CommentCutoff, got %+v", resCommentBadEnv.Reaching)
	}
	assertMatchesNativeOracle(t, "comment edit with changed ExtraEnv", resCommentBadEnv, oracleOK, oracleOut)
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

// TestDiff_DependencyBaselineDriftAcrossHEADCommits verifies v2 review finding #1:
// when a dependency B changes in a new commit without rerunning the engine, a
// comment-only edit in consumer A must NOT reuse A's older passing baseline.
func TestDiff_DependencyBaselineDriftAcrossHEADCommits(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, ws, "init", "-q")
	writeFile(t, ws, "go.mod", "module example.com/drift\n\ngo 1.24\n")
	writeFile(t, ws, "b/b.go", "package b\n\nfunc Val() int { return 1 }\n")
	writeFile(t, ws, "a/a.go", "package a\n\nimport \"example.com/drift/b\"\n\nfunc Top() int { return b.Val() }\n")
	writeFile(t, ws, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestTop(t *testing.T) {\n\tif Top() != 1 { t.Fatalf(\"got %d\", Top()) }\n}\n")
	runGitCmd(t, ws, "add", ".")
	runGitCmd(t, ws, "commit", "-q", "-m", "initial")

	eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	// Seed passing build on commit 1.
	seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          2,
		EarlyCutoff:   true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || seed.Report.Summary.Status != "passed" {
		t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
	}

	// Commit breaking change to B WITHOUT rerunning the engine.
	writeFile(t, ws, "b/b.go", "package b\n\nfunc Val() int { return 999 }\n")
	runGitCmd(t, ws, "add", "b/b.go")
	runGitCmd(t, ws, "commit", "-q", "-m", "break b")

	// Comment-only edit in A relative to new HEAD.
	writeFile(t, ws, "a/a.go", "package a\n\n// comment only\nimport \"example.com/drift/b\"\n\nfunc Top() int { return b.Val() }\n")

	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	if oracleOK {
		t.Fatalf("expected native oracle to fail after breaking commit in B")
	}

	// Fast verification MUST NOT reuse older passing baseline for A.
	resFast, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:drift",
		Tier:          1,
		AffectedOnly:  true,
		EarlyCutoff:   true,
		ReachingOnly:  true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("fast verify: %v", err)
	}
	if resFast.Reaching.CommentCutoffs != 0 || resFast.Report.Summary.TestsProvenEquivalent != 0 {
		t.Fatalf("HEAD drift in B must prevent verified-equivalence cutoff in A, got reaching=%+v summary=%+v",
			resFast.Reaching, resFast.Report.Summary)
	}
	assertMatchesNativeOracle(t, "HEAD drift fast verify", resFast, oracleOK, oracleOut)

	// Subsequent strict full run MUST also fail (no poisoned pass in cache).
	resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:drift",
		Tier:          1,
		AffectedOnly:  false,
		Strict:        true,
		EarlyCutoff:   true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("strict full verify: %v", err)
	}
	assertMatchesNativeOracle(t, "HEAD drift strict full after fast", resStrict, oracleOK, oracleOut)
}

// TestDiff_SwappedGoEmbedDirectivesNotCommentOnly verifies v2 review finding #2:
// swapping two //go:embed directives changes variable bindings and must never
// be classified as a comment-only edit.
func TestDiff_SwappedGoEmbedDirectivesNotCommentOnly(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/swapembed\n\ngo 1.24\n")
	writeFile(t, ws, "emb/one.txt", "one")
	writeFile(t, ws, "emb/two.txt", "two")
	writeFile(t, ws, "emb/emb.go", `package emb

import _ "embed"

//go:embed one.txt
var First string

//go:embed two.txt
var Second string
`)
	writeFile(t, ws, "emb/emb_test.go", `package emb

import "testing"

func TestFirst(t *testing.T) {
	if First != "one" {
		t.Fatalf("got First=%q, want one", First)
	}
}
`)

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot:       ws,
		Account:             "demo",
		Scope:               "main",
		Tier:                2,
		EarlyCutoff:         true,
		SaveBaseOnMainClean: true,
		ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || seed.Report.Summary.Status != "passed" {
		t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
	}

	// Swap ONLY the two //go:embed directives; asset files are untouched.
	writeFile(t, ws, "emb/emb.go", `package emb

import _ "embed"

//go:embed two.txt
var First string

//go:embed one.txt
var Second string
`)

	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	if oracleOK {
		t.Fatalf("expected native oracle to fail after swapping //go:embed directives")
	}

	// Fast reaching verification MUST fail closed and catch the swapped binding.
	resFast, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:swap-embed",
		Tier:          1,
		AffectedOnly:  true,
		EarlyCutoff:   true,
		ReachingOnly:  true,
		ChangedPaths:  []string{"emb/emb.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("fast verify: %v", err)
	}
	if resFast.Reaching.CommentCutoffs != 0 || resFast.Report.Summary.TestsProvenEquivalent != 0 {
		t.Fatalf("swapped //go:embed directives must NOT emit comment cutoff, got reaching=%+v summary=%+v",
			resFast.Reaching, resFast.Report.Summary)
	}
	assertMatchesNativeOracle(t, "swapped //go:embed fast verify", resFast, oracleOK, oracleOut)

	// Subsequent strict full run MUST also fail.
	resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:swap-embed",
		Tier:          1,
		AffectedOnly:  false,
		Strict:        true,
		EarlyCutoff:   true,
		ChangedPaths:  []string{"emb/emb.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("strict full verify: %v", err)
	}
	assertMatchesNativeOracle(t, "swapped //go:embed strict full", resStrict, oracleOK, oracleOut)
}

// TestDiff_UnexportedReachableStructFieldBreaksNoTestConsumer verifies v2
// review finding #3: changing an exported field's type on an unexported struct
// returned by an exported function breaks a test-less consumer and must be
// caught by both strict verification and fast verification.
func TestDiff_UnexportedReachableStructFieldBreaksNoTestConsumer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		crossFile bool
	}{
		{"same_file", false},
		{"cross_file", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			store, err := cache.OpenDiskStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, ws, "go.mod", "module example.com/hidden\n\ngo 1.24\n")
			if tc.crossFile {
				writeFile(t, ws, "b/hidden.go", "package b\n\ntype hidden struct{ N int }\n")
				writeFile(t, ws, "b/api.go", "package b\n\nfunc Get() hidden { return hidden{N: 1} }\n")
			} else {
				writeFile(t, ws, "b/b.go", "package b\n\ntype hidden struct{ N int }\nfunc Get() hidden { return hidden{N: 1} }\n")
			}
			// Consumer a has NO tests so a separate test action cannot mask a stale vet hit.
			writeFile(t, ws, "a/a.go", "package a\n\nimport \"example.com/hidden/b\"\n\nvar N int = b.Get().N\n")

			eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
			ctx := context.Background()

			seed, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot:       ws,
				Account:             "demo",
				Scope:               "main",
				Tier:                2,
				EarlyCutoff:         true,
				SaveBaseOnMainClean: true,
				ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil || seed.Report.Summary.Status != "passed" {
				t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
			}

			var changed []string
			if tc.crossFile {
				writeFile(t, ws, "b/hidden.go", "package b\n\ntype hidden struct{ N string }\n")
				writeFile(t, ws, "b/api.go", "package b\n\nfunc Get() hidden { return hidden{N: \"x\"} }\n")
				changed = []string{"b/hidden.go", "b/api.go"}
			} else {
				writeFile(t, ws, "b/b.go", "package b\n\ntype hidden struct{ N string }\nfunc Get() hidden { return hidden{N: \"x\"} }\n")
				changed = []string{"b/b.go"}
			}

			oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
			if oracleOK {
				t.Fatalf("expected native go vet to reject var N int = b.Get().N")
			}

			// Fast verify (Tier 0) must catch it via expanded reachable unexported type surface.
			resFast, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "draft:hidden-fast",
				Tier:          0,
				AffectedOnly:  true,
				EarlyCutoff:   true,
				ChangedPaths:  changed,
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil {
				t.Fatalf("fast verify: %v", err)
			}
			assertMatchesNativeOracle(t, tc.name+" fast verify", resFast, oracleOK, oracleOut)

			// Strict verification must disable Go heuristic early cutoff and fail on a:vet.
			resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "draft:hidden-strict",
				Tier:          1,
				AffectedOnly:  true,
				Strict:        true,
				EarlyCutoff:   true,
				ChangedPaths:  changed,
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil {
				t.Fatalf("strict verify: %v", err)
			}
			assertMatchesNativeOracle(t, tc.name+" strict verify", resStrict, oracleOK, oracleOut)
		})
	}
}

// TestDiff_InheritedHostEnvNODE_ENVAndUntrackedIsolation verifies v2 review
// finding #4: changing only a tracked host env var (NODE_ENV via os.Environ,
// without ExtraEnv) invalidates cached actions, while untracked ambient host
// vars are isolated from strict-cached actions.
func TestDiff_InheritedHostEnvNODE_ENVAndUntrackedIsolation(t *testing.T) {
	t.Run("tracked_host_NODE_ENV_invalidates_strict_cache", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/hostenv\n\ngo 1.24\n")
		writeFile(t, ws, "envpkg/env.go", "package envpkg\n\nimport \"os\"\n\nfunc NodeEnv() string { return os.Getenv(\"NODE_ENV\") }\n")
		writeFile(t, ws, "envpkg/env_test.go", `package envpkg

import "testing"

func TestNodeEnv(t *testing.T) {
	if got := NodeEnv(); got != "development" {
		t.Fatalf("unexpected NODE_ENV=%q", got)
	}
}
`)

		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		ctx := context.Background()

		// Seed clean passing run with host NODE_ENV=development (no ExtraEnv).
		t.Setenv("NODE_ENV", "development")
		oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
		if !oracleOK {
			t.Fatalf("expected native oracle pass with NODE_ENV=development:\n%s", oracleOut)
		}
		res1, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          2,
			Strict:        true,
			EarlyCutoff:   true,
		})
		if err != nil {
			t.Fatalf("seed run: %v", err)
		}
		assertMatchesNativeOracle(t, "host NODE_ENV=development", res1, oracleOK, oracleOut)

		// Change ONLY host NODE_ENV=production -> strict full verify MUST cache-miss and FAIL.
		t.Setenv("NODE_ENV", "production")
		oracleOK, oracleOut = runNativeGoOracle(t, ws, nil)
		if oracleOK {
			t.Fatalf("expected native go test to fail with NODE_ENV=production")
		}
		res2, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          2,
			Strict:        true,
			EarlyCutoff:   true,
		})
		if err != nil {
			t.Fatalf("strict run with changed host NODE_ENV: %v", err)
		}
		if res2.Report.Summary.TargetsExecuted == 0 {
			t.Fatalf("changed host NODE_ENV must invalidate cache and execute actions, got %+v", res2.Report.Summary)
		}
		assertMatchesNativeOracle(t, "changed host NODE_ENV", res2, oracleOK, oracleOut)
	})

	t.Run("untracked_host_env_is_isolated_from_strict_cached_actions", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/isolated\n\ngo 1.24\n")
		writeFile(t, ws, "iso/iso.go", "package iso\n\nimport \"os\"\n\nfunc Leak() string { return os.Getenv(\"UNTRACKED_AMBIENT_LEAK\") }\n")
		writeFile(t, ws, "iso/iso_test.go", `package iso

import "testing"

func TestNoLeak(t *testing.T) {
	if got := Leak(); got != "" {
		t.Fatalf("untracked ambient host env leaked into cached action: %q", got)
	}
}
`)
		t.Setenv("UNTRACKED_AMBIENT_LEAK", "must-not-leak")
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
		})
		if err != nil || res.Report.Summary.Status != "passed" {
			t.Fatalf("expected isolated action to scrub untracked host env and pass, err=%v summary=%+v diags=%+v",
				err, res.Report.Summary, res.Report.RootDiagnostics)
		}
	})
}

// TestDiff_GitRenameSourceInvalidatesOwner verifies v2 review finding #5:
// `git mv a/gone.go a/gone.txt` retains a/gone.go so strict affected
// verification detects its deletion and fails like native go vet.
func TestDiff_GitRenameSourceInvalidatesOwner(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, ws, "init", "-q")
	writeFile(t, ws, "go.mod", "module example.com/gitmv\n\ngo 1.24\n")
	writeFile(t, ws, "a/a.go", "package a\n\nfunc Call() int { return Gone() }\n")
	writeFile(t, ws, "a/gone.go", "package a\n\nfunc Gone() int { return 7 }\n")
	writeFile(t, ws, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestCall(t *testing.T) {\n\tif Call() != 7 { t.Fatal(\"bad\") }\n}\n")
	runGitCmd(t, ws, "add", ".")
	runGitCmd(t, ws, "commit", "-q", "-m", "initial")

	eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          2,
		EarlyCutoff:   true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || seed.Report.Summary.Status != "passed" {
		t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
	}

	// Rename a/gone.go -> a/gone.txt while a/a.go still calls Gone().
	runGitCmd(t, ws, "mv", "a/gone.go", "a/gone.txt")

	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	if oracleOK {
		t.Fatalf("expected native go vet to fail with undefined: Gone after git mv")
	}

	resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:git-rename",
		Tier:          1,
		AffectedOnly:  true,
		Strict:        true,
		EarlyCutoff:   true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("strict affected verify after git mv: %v", err)
	}
	if resStrict.Report.Summary.TargetsSelected == 0 {
		t.Fatalf("git mv of Go source file must select owning targets, got 0 selected")
	}
	assertMatchesNativeOracle(t, "git mv a/gone.go a/gone.txt", resStrict, oracleOK, oracleOut)
}

type recordingExecutor struct {
	inner buildexec.Executor
	calls []buildexec.CommandRequest
}

func (r *recordingExecutor) Run(ctx context.Context, req buildexec.CommandRequest) buildexec.CommandResult {
	r.calls = append(r.calls, req)
	return r.inner.Run(ctx, req)
}

// TestDiff_NoCacheBypassesVerifiedEquivalenceBaseline verifies v2 review
// finding #6: --no-cache must bypass verifyEquivalentBaseline and actually
// execute the test command with TestsProvenEquivalent == 0.
func TestDiff_NoCacheBypassesVerifiedEquivalenceBaseline(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/nocache\n\ngo 1.24\n")
	writeFile(t, ws, "p/p.go", "package p\n\nfunc V() int { return 1 }\n")
	writeFile(t, ws, "p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) {\n\tif V() != 1 { t.Fatal(\"bad\") }\n}\n")

	rec := &recordingExecutor{inner: &buildexec.LocalExecutor{}}
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, rec)
	ctx := context.Background()

	seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot:       ws,
		Account:             "demo",
		Scope:               "main",
		Tier:                2,
		EarlyCutoff:         true,
		SaveBaseOnMainClean: true,
		ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || seed.Report.Summary.Status != "passed" {
		t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
	}

	// Comment-only edit on warm store.
	writeFile(t, ws, "p/p.go", "package p\n\n// comment only\nfunc V() int { return 1 }\n")

	// With NoCache=true, test MUST actually execute and TestsProvenEquivalent MUST be 0.
	rec.calls = nil
	resNoCache, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:nocache",
		Tier:          1,
		AffectedOnly:  true,
		EarlyCutoff:   true,
		ReachingOnly:  true,
		NoCache:       true,
		ChangedPaths:  []string{"p/p.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || resNoCache.Report.Summary.Status != "passed" {
		t.Fatalf("NoCache run failed: err=%v summary=%+v", err, resNoCache.Report.Summary)
	}
	if resNoCache.Reaching.CommentCutoffs != 0 || resNoCache.Report.Summary.TestsProvenEquivalent != 0 {
		t.Fatalf("--no-cache must report 0 proven-equivalent tests, got reaching=%+v summary=%+v",
			resNoCache.Reaching, resNoCache.Report.Summary)
	}
	ranGoTest := false
	for _, call := range rec.calls {
		if len(call.Argv) >= 2 && call.Argv[0] == "go" && call.Argv[1] == "test" {
			ranGoTest = true
		}
	}
	if !ranGoTest {
		t.Fatalf("expected --no-cache to actually execute go test, calls=%+v", rec.calls)
	}
}

// TestDiff_StrictCacheRejectsHeuristicEquivalenceIndependently verifies v3
// review finding #1 independently of any specific language analyzer bug:
// seeding a verified_equivalence pass (with a valid BaselineActionKey) under
// the exact ActionKey of a deliberately failing target alongside a genuine
// executed pass for an unchanged control target causes strict mode to reject
// the heuristic entry (re-executing and failing like --no-cache) while still
// hitting cache on the genuine executed pass.
func TestDiff_StrictCacheRejectsHeuristicEquivalenceIndependently(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/strictcache\n\ngo 1.24\n")
	writeFile(t, ws, "goodpkg/good.go", "package goodpkg\n\nfunc OK() int { return 1 }\n")
	writeFile(t, ws, "goodpkg/good_test.go", "package goodpkg\n\nimport \"testing\"\n\nfunc TestOK(t *testing.T) {\n\tif OK() != 1 { t.Fatal(\"bad\") }\n}\n")
	writeFile(t, ws, "badpkg/bad.go", "package badpkg\n\nfunc Bad() int { return 0 }\n")
	writeFile(t, ws, "badpkg/bad_test.go", "package badpkg\n\nimport \"testing\"\n\nfunc TestBad(t *testing.T) {\n\tt.Fatal(\"deliberate failure\")\n}\n")

	rec := &recordingExecutor{inner: &buildexec.LocalExecutor{}}
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, rec)
	ctx := context.Background()

	// 1. Seed a genuine executed pass for goodpkg.
	seedGood, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		Patterns:      []string{"//demo/goodpkg/..."},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || seedGood.Report.Summary.Status != "passed" {
		t.Fatalf("seed goodpkg failed: err=%v summary=%+v", err, seedGood.Report.Summary)
	}

	// 2. Plan badpkg in strict mode to obtain its exact current ActionKey, then
	// directly seed a passing verified_equivalence entry (with valid
	// BaselineActionKey) under that exact ActionKey.
	planOnly, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		Strict:        true,
		ListOnly:      true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("plan badpkg: %v", err)
	}
	badPA := planOnly.Plan.ByAddr["//demo/badpkg:test"]
	if badPA == nil {
		t.Fatalf("missing //demo/badpkg:test in plan")
	}
	keyCopy := badPA.KeyInputs
	synthEquiv := &graph.ActionResult{
		SchemaVersion:     graph.ActionResultSchemaVersion,
		ActionKey:         badPA.ActionKey,
		Target:            "//demo/badpkg:test",
		Kind:              graph.KindTest,
		ExitCode:          0,
		Coverage:          graph.CoverageFull,
		Evidence:          graph.EvidenceVerifiedEquivalence,
		InputCompleteness: graph.InputsWholeWorkspace,
		BaselineActionKey: "sha256:9999999999999999999999999999999999999999999999999999999999999999",
		Provenance:        "definition-cutoff",
		KeyInputs:         &keyCopy,
	}
	if !synthEquiv.IsVerifiedFullPass() || synthEquiv.IsStrictVerifiedFullPass() {
		t.Fatalf("unexpected validity flags on synthEquiv: fast=%v strict=%v",
			synthEquiv.IsVerifiedFullPass(), synthEquiv.IsStrictVerifiedFullPass())
	}
	if err := store.Put("main", synthEquiv); err != nil {
		t.Fatalf("store.Put verified_equivalence: %v", err)
	}

	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	if oracleOK {
		t.Fatalf("expected native oracle to fail on badpkg")
	}

	// 3. Strict full verification MUST reject the heuristic verified_equivalence
	// entry for badpkg (executing & failing it) while hitting exact cache for
	// unchanged toolchain-static goodpkg:vet (untraced goodpkg:test executes
	// under unisolated_runtime_inputs in strict mode unless --trace-deps is enabled).
	rec.calls = nil
	resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		AffectedOnly:  false,
		Strict:        true,
		EarlyCutoff:   true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("strict full run: %v", err)
	}
	if resStrict.Plan.ByAddr["//demo/badpkg:test"].Status != graph.StatusMiss {
		t.Fatalf("strict mode must reject verified_equivalence entry for //demo/badpkg:test, got %s",
			resStrict.Plan.ByAddr["//demo/badpkg:test"].Status)
	}
	if resStrict.Plan.ByAddr["//demo/goodpkg:vet"].Status != graph.StatusCached {
		t.Fatalf("strict mode must reuse genuine executed pass for //demo/goodpkg:vet, got %s (%+v)",
			resStrict.Plan.ByAddr["//demo/goodpkg:vet"].Status, resStrict.Plan.ByAddr["//demo/goodpkg:vet"].ReuseDecision)
	}
	if resStrict.Plan.ByAddr["//demo/goodpkg:test"].ReuseDecision.Code != "unisolated_runtime_inputs" {
		t.Fatalf("strict mode must deny untraced unisolated reuse for //demo/goodpkg:test, got %+v",
			resStrict.Plan.ByAddr["//demo/goodpkg:test"].ReuseDecision)
	}
	for _, call := range rec.calls {
		if len(call.Argv) >= 2 && call.Argv[1] == "vet" {
			for _, arg := range call.Argv {
				if strings.Contains(arg, "goodpkg") {
					t.Fatalf("unchanged goodpkg:vet with genuine executed cache pass must not re-execute, calls=%+v", rec.calls)
				}
			}
		}
	}
	assertMatchesNativeOracle(t, "strict warm cache rejecting verified_equivalence", resStrict, oracleOK, oracleOut)

	// 4. Uncached strict run must agree identically.
	resNoCache, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		AffectedOnly:  false,
		Strict:        true,
		NoCache:       true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("strict no-cache run: %v", err)
	}
	assertMatchesNativeOracle(t, "strict no-cache comparison", resNoCache, oracleOK, oracleOut)
}

// TestDiff_GoExampleOutputCommentEdit verifies v3 review finding #2 (and fast
// -> strict -> uncached equivalence): editing single-line, multiline
// continuation, or unordered `// Output:` comments in Go Example* functions
// invalidates fast verification, strict verification, and uncached runs alike,
// while ordinary non-output comments remain comment-only cutoffs.
func TestDiff_GoExampleOutputCommentEdit(t *testing.T) {
	baseExTest := `package expkg

import "fmt"

// Ordinary doc comment.
func ExampleGreet() {
	fmt.Println(Greet())
	// Output: ok
}

func ExampleGreet_lines() {
	fmt.Println("alpha")
	fmt.Println("beta")
	// Output:
	// alpha
	// beta
}

func ExampleGreet_unordered() {
	fmt.Println("alpha")
	fmt.Println("beta")
	// Unordered output:
	// beta
	// alpha
}

func Example() {
	fmt.Println("root")
	// Output: root
}
`

	cases := []struct {
		name      string
		edited    string
		wantFail  bool
		wantCutOK bool
	}{
		{
			name:     "single_line_output_comment_mismatch",
			edited:   strings.Replace(baseExTest, "// Output: ok", "// Output: wrong", 1),
			wantFail: true,
		},
		{
			name:     "multiline_output_continuation_line_mismatch",
			edited:   strings.Replace(baseExTest, "// alpha\n\t// beta", "// alpha\n\t// gamma", 1),
			wantFail: true,
		},
		{
			name:     "unordered_output_continuation_line_mismatch",
			edited:   strings.Replace(baseExTest, "// Unordered output:\n\t// beta\n\t// alpha", "// Unordered output:\n\t// beta\n\t// delta", 1),
			wantFail: true,
		},
		{
			name:     "bare_Example_output_mismatch",
			edited:   strings.Replace(baseExTest, "// Output: root", "// Output: broken", 1),
			wantFail: true,
		},
		{
			name:      "ordinary_doc_comment_stays_equivalent",
			edited:    strings.Replace(baseExTest, "// Ordinary doc comment.", "// Updated ordinary doc comment.", 1),
			wantFail:  false,
			wantCutOK: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			store, err := cache.OpenDiskStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, ws, "go.mod", "module example.com/extest\n\ngo 1.24\n")
			writeFile(t, ws, "expkg/ex.go", "package expkg\n\nfunc Greet() string { return \"ok\" }\n")
			writeFile(t, ws, "expkg/ex_test.go", baseExTest)

			eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
			ctx := context.Background()

			seed, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot:       ws,
				Account:             "demo",
				Scope:               "main",
				Tier:                2,
				EarlyCutoff:         true,
				SaveBaseOnMainClean: true,
				ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil || seed.Report.Summary.Status != "passed" {
				t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
			}

			writeFile(t, ws, "expkg/ex_test.go", tc.edited)
			oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
			if tc.wantFail && oracleOK {
				t.Fatalf("expected native go test to fail for %s", tc.name)
			}
			if !tc.wantFail && !oracleOK {
				t.Fatalf("expected native go test to pass for %s:\n%s", tc.name, oracleOut)
			}

			// 1. Fast affected reaching verification.
			resFast, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "draft:ex",
				Tier:          1,
				AffectedOnly:  true,
				EarlyCutoff:   true,
				ReachingOnly:  true,
				ChangedPaths:  []string{"expkg/ex_test.go"},
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil {
				t.Fatalf("fast verify: %v", err)
			}
			assertMatchesNativeOracle(t, tc.name+" fast", resFast, oracleOK, oracleOut)
			if resFast.Reaching.CommentCutoffs != 0 {
				t.Fatalf("%s: native toolchain orchestration must not emit synthetic CommentCutoffs, got %+v", tc.name, resFast.Reaching)
			}

			// 2. Subsequent strict full verification on the SAME warm store.
			resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "draft:ex",
				Tier:          1,
				AffectedOnly:  false,
				Strict:        true,
				EarlyCutoff:   true,
				ChangedPaths:  []string{"expkg/ex_test.go"},
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil {
				t.Fatalf("strict full verify: %v", err)
			}
			assertMatchesNativeOracle(t, tc.name+" strict", resStrict, oracleOK, oracleOut)

			// 3. Uncached strict verification must match identically.
			resNoCache, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws,
				Account:       "demo",
				Scope:         "draft:ex",
				Tier:          1,
				AffectedOnly:  false,
				Strict:        true,
				NoCache:       true,
				ChangedPaths:  []string{"expkg/ex_test.go"},
				ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
			})
			if err != nil {
				t.Fatalf("uncached strict verify: %v", err)
			}
			assertMatchesNativeOracle(t, tc.name+" uncached", resNoCache, oracleOK, oracleOut)
		})
	}
}

// TestDiff_GoBuildTagCgoDisabled verifies v3 review finding #3: Go discovery
// evaluates //go:build constraints using the effective go/build.Context
// (CGO_ENABLED, GOOS, GOARCH, GOFLAGS -tags) so editing a //go:build !cgo file
// under CGO_ENABLED=0 triggers cache misses and matches native `go test`.
func TestDiff_GoBuildTagCgoDisabled(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/cgotag\n\ngo 1.24\n")
	writeFile(t, ws, "cgopkg/cgo.go", "//go:build cgo\n\npackage cgopkg\n\nfunc Impl() string { return \"cgo\" }\n")
	writeFile(t, ws, "cgopkg/nocgo.go", "//go:build !cgo\n\npackage cgopkg\n\nfunc Impl() string { return \"nocgo\" }\n")
	writeFile(t, ws, "cgopkg/cgo_test.go", `package cgopkg

import "testing"

func TestImpl(t *testing.T) {
	if got := Impl(); got != "nocgo" {
		t.Fatalf("got %q, want nocgo", got)
	}
}
`)

	t.Setenv("CGO_ENABLED", "0")
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	seedOracleOK, seedOracleOut := runNativeGoOracle(t, ws, nil)
	if !seedOracleOK {
		t.Fatalf("expected native CGO_ENABLED=0 pass:\n%s", seedOracleOut)
	}
	seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot:       ws,
		Account:             "demo",
		Scope:               "main",
		Tier:                2,
		Strict:              true,
		SaveBaseOnMainClean: true,
		ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || seed.Report.Summary.Status != "passed" {
		t.Fatalf("seed with CGO_ENABLED=0 failed: err=%v summary=%+v", err, seed.Report.Summary)
	}
	// Verify discovery included nocgo.go and excluded cgo.go under CGO_ENABLED=0.
	vetTarget := seed.Graph.Targets["//demo/cgopkg:vet"]
	if vetTarget == nil {
		t.Fatalf("missing //demo/cgopkg:vet target")
	}
	hasNoCgo, hasCgo := false, false
	for _, inp := range vetTarget.Inputs {
		if inp == "cgopkg/nocgo.go" {
			hasNoCgo = true
		}
		if inp == "cgopkg/cgo.go" {
			hasCgo = true
		}
	}
	if !hasNoCgo || hasCgo {
		t.Fatalf("expected nocgo.go included and cgo.go excluded under CGO_ENABLED=0, got inputs=%v", vetTarget.Inputs)
	}

	// Edit //go:build !cgo file so tests fail under CGO_ENABLED=0.
	writeFile(t, ws, "cgopkg/nocgo.go", "//go:build !cgo\n\npackage cgopkg\n\nfunc Impl() string { return \"broken\" }\n")
	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	if oracleOK {
		t.Fatalf("expected native CGO_ENABLED=0 go test to fail after editing nocgo.go")
	}

	// Strict affected verification must select cgopkg and fail.
	resAffected, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:nocgo",
		Tier:          1,
		AffectedOnly:  true,
		Strict:        true,
		ChangedPaths:  []string{"cgopkg/nocgo.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("strict affected run: %v", err)
	}
	if resAffected.Report.Summary.TargetsExecuted == 0 {
		t.Fatalf("editing //go:build !cgo file under CGO_ENABLED=0 must cause cache miss, got %+v", resAffected.Report.Summary)
	}
	assertMatchesNativeOracle(t, "CGO_ENABLED=0 strict affected", resAffected, oracleOK, oracleOut)

	// Strict full verification on warm store must also cache-miss and fail.
	resFull, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          1,
		AffectedOnly:  false,
		Strict:        true,
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("strict full run: %v", err)
	}
	assertMatchesNativeOracle(t, "CGO_ENABLED=0 strict full", resFull, oracleOK, oracleOut)
}

// TestDiff_ForwardedEnvLC_ALLAndCPATHInvalidation verifies v3 review finding #4:
// changing forwarded host env vars such as LC_ALL or CPATH invalidates warm
// Action CAS entries instead of silently serving stale passes.
func TestDiff_ForwardedEnvLC_ALLAndCPATHInvalidation(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/localeenv\n\ngo 1.24\n")
	writeFile(t, ws, "loc/loc.go", "package loc\n\nimport \"os\"\n\nfunc Locale() string { return os.Getenv(\"LC_ALL\") }\nfunc CPath() string { return os.Getenv(\"CPATH\") }\n")
	writeFile(t, ws, "loc/loc_test.go", `package loc

import "testing"

func TestEnv(t *testing.T) {
	if got := Locale(); got != "C" {
		t.Fatalf("unexpected LC_ALL=%q", got)
	}
	if got := CPath(); got != "/opt/inc-a" {
		t.Fatalf("unexpected CPATH=%q", got)
	}
}
`)

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	// Seed clean passing run with host LC_ALL=C and CPATH=/opt/inc-a.
	t.Setenv("LC_ALL", "C")
	t.Setenv("CPATH", "/opt/inc-a")
	oracleOK, oracleOut := runNativeGoOracle(t, ws, nil)
	if !oracleOK {
		t.Fatalf("expected native oracle pass with LC_ALL=C CPATH=/opt/inc-a:\n%s", oracleOut)
	}
	seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          2,
		Strict:        true,
		EarlyCutoff:   true,
	})
	if err != nil {
		t.Fatalf("seed run: %v", err)
	}
	assertMatchesNativeOracle(t, "seed LC_ALL=C CPATH=/opt/inc-a", seed, oracleOK, oracleOut)

	// Mutate ONLY host LC_ALL -> warm-cache strict MUST miss and fail like --no-cache.
	t.Setenv("LC_ALL", "C.UTF-8")
	oracleOK, oracleOut = runNativeGoOracle(t, ws, nil)
	if oracleOK {
		t.Fatalf("expected native oracle failure with LC_ALL=C.UTF-8")
	}
	resLC, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          2,
		Strict:        true,
		EarlyCutoff:   true,
	})
	if err != nil {
		t.Fatalf("strict warm run with LC_ALL=C.UTF-8: %v", err)
	}
	if resLC.Report.Summary.TargetsExecuted == 0 {
		t.Fatalf("changing host LC_ALL must invalidate cache, got %+v", resLC.Report.Summary)
	}
	assertMatchesNativeOracle(t, "changed host LC_ALL", resLC, oracleOK, oracleOut)

	// Restore LC_ALL=C and mutate ONLY host CPATH -> warm-cache strict MUST miss and fail.
	t.Setenv("LC_ALL", "C")
	t.Setenv("CPATH", "/opt/inc-b")
	oracleOK, oracleOut = runNativeGoOracle(t, ws, nil)
	if oracleOK {
		t.Fatalf("expected native oracle failure with CPATH=/opt/inc-b")
	}
	resCP, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "main",
		Tier:          2,
		Strict:        true,
		EarlyCutoff:   true,
	})
	if err != nil {
		t.Fatalf("strict warm run with CPATH=/opt/inc-b: %v", err)
	}
	if resCP.Report.Summary.TargetsExecuted == 0 {
		t.Fatalf("changing host CPATH must invalidate cache, got %+v", resCP.Report.Summary)
	}
	assertMatchesNativeOracle(t, "changed host CPATH", resCP, oracleOK, oracleOut)
}

// TestDiff_GoVetTestOnlyImportInvalidationAndCycleSafety verifies v3 review
// finding #5: `:vet` targets account for `_test.go`-only intra-repo imports so
// breaking a helper imported only by tests invalidates affected and full tier-0
// `go vet`, without introducing DAG cycles on external `package a_test -> b -> a`
// graphs.
func TestDiff_GoVetTestOnlyImportInvalidationAndCycleSafety(t *testing.T) {
	runVetOracle := func(t *testing.T, ws string) (bool, string) {
		t.Helper()
		cmd := exec.Command("go", "vet", "./...")
		cmd.Dir = ws
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-buildvcs=false")
		out, err := cmd.CombinedOutput()
		return err == nil, string(out)
	}

	t.Run("acyclic_test_only_import", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/testonlyvet\n\ngo 1.24\n")
		writeFile(t, ws, "b/b.go", "package b\n\nfunc Get() int { return 1 }\n")
		writeFile(t, ws, "a/a.go", "package a\n\nfunc Own() int { return 2 }\n")
		writeFile(t, ws, "a/a_test.go", "package a\n\nimport (\n\t\"testing\"\n\t\"example.com/testonlyvet/b\"\n)\n\nfunc TestUsesB(t *testing.T) {\n\tif b.Get() != 1 { t.Fatal(\"bad\") }\n}\n")

		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		ctx := context.Background()

		// Seed clean strict tier 0.
		seed, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			EarlyCutoff:   true,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil || seed.Report.Summary.Status != "passed" {
			t.Fatalf("seed tier 0 failed: err=%v summary=%+v", err, seed.Report.Summary)
		}

		// Rename b.Get -> b.GetV2 so a/a_test.go fails `go vet ./...`.
		writeFile(t, ws, "b/b.go", "package b\n\nfunc GetV2() int { return 1 }\n")
		oracleOK, oracleOut := runVetOracle(t, ws)
		if oracleOK {
			t.Fatalf("expected native go vet to fail with undefined: b.Get")
		}

		// Affected tier 0 must select //demo/a:vet and fail.
		resAffected, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "draft:vet-testonly",
			Tier:          0,
			AffectedOnly:  true,
			Strict:        true,
			EarlyCutoff:   true,
			ChangedPaths:  []string{"b/b.go"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("affected tier 0: %v", err)
		}
		if resAffected.Plan.ByAddr["//demo/a:vet"] == nil || resAffected.Plan.ByAddr["//demo/a:vet"].Status != graph.StatusMiss {
			t.Fatalf("expected //demo/a:vet selected as cache miss, got %+v", resAffected.Plan.ByAddr["//demo/a:vet"])
		}
		assertMatchesNativeOracle(t, "test-only import affected tier 0", resAffected, oracleOK, oracleOut)

		// Full tier 0 on warm cache must also invalidate //demo/a:vet and fail.
		resFull, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			AffectedOnly:  false,
			Strict:        true,
			EarlyCutoff:   true,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("full tier 0: %v", err)
		}
		assertMatchesNativeOracle(t, "test-only import full tier 0", resFull, oracleOK, oracleOut)
	})

	t.Run("cyclic_external_test_package_a_test_to_b_to_a", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/cyclevet\n\ngo 1.24\n")
		writeFile(t, ws, "a/a.go", "package a\n\nfunc Base() int { return 1 }\n")
		writeFile(t, ws, "b/b.go", "package b\n\nimport \"example.com/cyclevet/a\"\n\nfunc Get() int { return a.Base() }\n")
		writeFile(t, ws, "a/a_test.go", "package a_test\n\nimport (\n\t\"testing\"\n\t\"example.com/cyclevet/a\"\n\t\"example.com/cyclevet/b\"\n)\n\nfunc TestCycle(t *testing.T) {\n\tif a.Base()+b.Get() != 2 { t.Fatal(\"bad\") }\n}\n")

		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		ctx := context.Background()

		// Seed clean strict tier 0: graph discovery and TopoSort must NOT cycle.
		seed, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			Strict:        true,
			EarlyCutoff:   true,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil || seed.Report.Summary.Status != "passed" {
			t.Fatalf("cyclic external test seed tier 0 failed: err=%v summary=%+v", err, seed.Report.Summary)
		}

		// Rename b.Get -> b.GetV2: must still select and invalidate //demo/a:vet cleanly.
		writeFile(t, ws, "b/b.go", "package b\n\nimport \"example.com/cyclevet/a\"\n\nfunc GetV2() int { return a.Base() }\n")
		oracleOK, oracleOut := runVetOracle(t, ws)
		if oracleOK {
			t.Fatalf("expected native go vet to fail on cyclic a_test after renaming b.Get")
		}

		resAffected, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "draft:vet-cycle",
			Tier:          0,
			AffectedOnly:  true,
			Strict:        true,
			EarlyCutoff:   true,
			ChangedPaths:  []string{"b/b.go"},
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("cyclic affected tier 0: %v", err)
		}
		if resAffected.Plan.ByAddr["//demo/a:vet"] == nil || resAffected.Plan.ByAddr["//demo/a:vet"].Status != graph.StatusMiss {
			t.Fatalf("expected //demo/a:vet selected as cache miss despite a_test->b->a cycle, got %+v", resAffected.Plan.ByAddr["//demo/a:vet"])
		}
		assertMatchesNativeOracle(t, "cyclic test-only import affected tier 0", resAffected, oracleOK, oracleOut)

		resFull, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          0,
			AffectedOnly:  false,
			Strict:        true,
			EarlyCutoff:   true,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("cyclic full tier 0: %v", err)
		}
		assertMatchesNativeOracle(t, "cyclic test-only import full tier 0", resFull, oracleOK, oracleOut)
	})
}

// TestDiff_BatchedGoTestFailDoesNotSilentlyRetry verifies v3 review finding #6:
// when a batched Go test package emits an explicit terminal `fail` status and
// RetryFlakes == 0, the failure is preserved directly without silently
// re-executing the failing package into a false pass. Retries happen only when
// RetryFlakes > 0.
func TestDiff_BatchedGoTestFailDoesNotSilentlyRetry(t *testing.T) {
	setupWorkspace := func(t *testing.T) (ws, markerPath string) {
		t.Helper()
		ws = t.TempDir()
		markerPath = filepath.Join(t.TempDir(), "invocations.txt")
		writeFile(t, ws, "go.mod", "module example.com/batchfail\n\ngo 1.24\n")
		writeFile(t, ws, "p1/p1.go", "package p1\n\nfunc A() int { return 1 }\n")
		writeFile(t, ws, "p1/p1_test.go", "package p1\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tif A() != 1 { t.Fatal(\"bad\") }\n}\n")
		writeFile(t, ws, "p2/p2.go", "package p2\n\nfunc B() int { return 2 }\n")
		writeFile(t, ws, "p2/p2_test.go", fmt.Sprintf(`package p2

import (
	"os"
	"strings"
	"testing"
)

func TestFailFirstPassSecond(t *testing.T) {
	marker := %q
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("run\n")
	_ = f.Close()

	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	runs := len(strings.Split(strings.TrimSpace(string(raw)), "\n"))
	if runs == 1 {
		t.Fatal("fail on first invocation")
	}
}
`, markerPath))
		return ws, markerPath
	}

	countInvocations := func(t *testing.T, markerPath string) int {
		t.Helper()
		raw, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatalf("read marker: %v", err)
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return 0
		}
		return len(strings.Split(trimmed, "\n"))
	}

	t.Run("retry_flakes_zero_preserves_batch_failure", func(t *testing.T) {
		ws, marker := setupWorkspace(t)
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			RetryFlakes:   0,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		if res.Report.Summary.Status != "failed" || res.Report.Summary.TargetsFailed != 1 {
			t.Fatalf("expected batched failure to be preserved with RetryFlakes=0, got %+v", res.Report.Summary)
		}
		if got := countInvocations(t, marker); got != 1 {
			t.Fatalf("batched failing test must execute exactly once when RetryFlakes=0, got %d invocations", got)
		}
	})

	t.Run("retry_flakes_one_retries_explicitly", func(t *testing.T) {
		ws, marker := setupWorkspace(t)
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws,
			Account:       "demo",
			Scope:         "main",
			Tier:          1,
			Strict:        true,
			RetryFlakes:   1,
			ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		if res.Report.Summary.Status != "passed" || res.Report.Summary.TargetsFailed != 0 {
			t.Fatalf("expected explicit RetryFlakes=1 to retry and pass, got %+v", res.Report.Summary)
		}
		if got := countInvocations(t, marker); got != 2 {
			t.Fatalf("expected 2 invocations with RetryFlakes=1, got %d", got)
		}
	})
}

// TestDiff_PerTestCASNeverPoisonsStrict verifies #7.1:
// 1. Editing non-code testdata/ invalidates per-test-case ActionKeys (ComputeTestCaseActionKeyFromInputs).
// 2. Even if a synthetic per-test-cas entry exists, strict mode rejects it and never false-passes.
func TestDiff_PerTestCASNeverPoisonsStrict(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/ptcas\n\ngo 1.24\n")
	writeFile(t, ws, "util/util.go", "package util\n\nimport \"os\"\n\nfunc ReadVal() string {\n\tb, _ := os.ReadFile(\"testdata/val.txt\")\n\treturn string(b)\n}\n")
	writeFile(t, ws, "p/p.go", "package p\n\nimport \"example.com/ptcas/util\"\n\nfunc Foo() string { return util.ReadVal() }\nfunc Bar() int { return 1 }\n")
	writeFile(t, ws, "p/testdata/val.txt", "OK")
	writeFile(t, ws, "p/p_test.go", `package p

import "testing"

func TestFoo(t *testing.T) {
	if Foo() != "OK" { t.Fatalf("got %q", Foo()) }
}
func TestBar(t *testing.T) {
	if Bar() != 1 { t.Fatal("bad") }
}
`)
	runGitCmd(t, ws, "init", "-q")
	runGitCmd(t, ws, "add", ".")
	runGitCmd(t, ws, "commit", "-q", "-m", "init")

	eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	// Populate per-test CAS for TestBar by editing Bar() harmlessly under ReachingOnly.
	writeFile(t, ws, "p/p.go", "package p\n\nimport \"example.com/ptcas/util\"\n\nfunc Foo() string { return util.ReadVal() }\nfunc Bar() int { return 1 + 0 }\n")
	if res, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "draft:pt", Tier: 1,
		AffectedOnly: true, EarlyCutoff: true, ReachingOnly: true,
		ExtraEnv: map[string]string{"GOFLAGS": "-buildvcs=false"},
	}); err != nil || res.Report.Summary.Status != "passed" {
		t.Fatalf("seed reaching TestBar failed: err=%v res=%+v", err, res)
	}
	// Now also populate per-test CAS for TestFoo by editing Foo() harmlessly while testdata/val.txt == "OK".
	writeFile(t, ws, "p/p.go", "package p\n\nimport \"example.com/ptcas/util\"\n\nfunc Foo() string { v := util.ReadVal(); return v }\nfunc Bar() int { return 1 + 0 }\n")
	if res, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "draft:pt", Tier: 1,
		AffectedOnly: true, EarlyCutoff: true, ReachingOnly: true,
		ExtraEnv: map[string]string{"GOFLAGS": "-buildvcs=false"},
	}); err != nil || res.Report.Summary.Status != "passed" {
		t.Fatalf("seed reaching TestFoo failed: err=%v res=%+v", err, res)
	}

	// Commit broken testdata/val.txt = "BROKEN", then re-edit Foo() & Bar() slightly.
	writeFile(t, ws, "p/testdata/val.txt", "BROKEN")
	runGitCmd(t, ws, "add", "p/testdata/val.txt")
	runGitCmd(t, ws, "commit", "-q", "-m", "break testdata")

	oracleOK, oracleOut := runNativeGoOracle(t, ws, map[string]string{"GOWORK": "off"})
	if oracleOK {
		t.Fatal("expected native go test to fail with BROKEN testdata")
	}

	// Fast reaching run MUST miss per-test-cas because testdata/val.txt is bound into per-test key, and FAIL.
	resFast, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "draft:pt", Tier: 1,
		AffectedOnly: true, EarlyCutoff: true, ReachingOnly: true,
		ExtraEnv: map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("fast reaching after broken testdata: %v", err)
	}
	assertMatchesNativeOracle(t, "per-test-cas after testdata break (fast)", resFast, oracleOK, oracleOut)

	// Strict full run MUST also FAIL (zero poisoning).
	resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "draft:pt", Tier: 1,
		AffectedOnly: false, Strict: true, EarlyCutoff: true,
		ExtraEnv: map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("strict full after broken testdata: %v", err)
	}
	assertMatchesNativeOracle(t, "per-test-cas after testdata break (strict)", resStrict, oracleOK, oracleOut)
}

// TestDiff_TransitiveEarlyCutoffABCTypeBreakNoTestConsumer verifies #7.4:
// in A -> B -> C where C exports struct T{X int}, B exports Get() c.T, and A
// (with NO tests) has var V int = b.Get().X, changing C's T.X to string keeps
// B's own syntax unchanged yet MUST invalidate A:vet even in non-strict EarlyCutoff=true Tier-2 builds.
func TestDiff_TransitiveEarlyCutoffABCTypeBreakNoTestConsumer(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/abctype\n\ngo 1.24\n")
	writeFile(t, ws, "c/c.go", "package c\n\ntype T struct{ X int }\n")
	writeFile(t, ws, "b/b.go", "package b\n\nimport \"example.com/abctype/c\"\n\nfunc Get() c.T { var z c.T; return z }\n")
	writeFile(t, ws, "a/a.go", "package a\n\nimport \"example.com/abctype/b\"\n\nvar V int = b.Get().X\n")

	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 2,
		EarlyCutoff: true, SaveBaseOnMainClean: true,
		ExtraEnv: map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || seed.Report.Summary.Status != "passed" {
		t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
	}

	// Mutate C's exported struct field type: B still compiles with identical own export surface, A fails to compile!
	writeFile(t, ws, "c/c.go", "package c\n\ntype T struct{ X string }\n")
	oracleOK, oracleOut := runNativeGoOracle(t, ws, map[string]string{"GOWORK": "off"})
	if oracleOK {
		t.Fatal("expected native go vet to fail on A")
	}

	resFast, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "draft:abctype", Tier: 2,
		EarlyCutoff: true, Strict: false, ChangedPaths: []string{"c/c.go"},
		ExtraEnv: map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("fast tier2 run: %v", err)
	}
	assertMatchesNativeOracle(t, "A->B->C transitive type break (fast Tier 2)", resFast, oracleOK, oracleOut)
}

// TestDiff_CachedUpstreamPreservesImpactedByOnRepeatReachingRun verifies #7.6:
// running ReachingOnly=true twice in a row with no edits between runs must NOT
// flip from FAIL to PASS once upstream b:vet enters the draft cache.
func TestDiff_CachedUpstreamPreservesImpactedByOnRepeatReachingRun(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/repeatreach\n\ngo 1.24\n")
	writeFile(t, ws, "b/b.go", "package b\n\nfunc Val() int { return 1 }\n")
	writeFile(t, ws, "a/a.go", "package a\n\nimport \"example.com/repeatreach/b\"\n\nfunc Top() int { return b.Val() }\nfunc Other() int { return 2 }\n")
	writeFile(t, ws, "a/a_test.go", `package a

import "testing"

func TestTop(t *testing.T) {
	if Top() != 1 { t.Fatalf("got %d", Top()) }
}
func TestOther(t *testing.T) {
	if Other() != 2 { t.Fatal("bad") }
}
`)
	runGitCmd(t, ws, "init", "-q")
	runGitCmd(t, ws, "add", ".")
	runGitCmd(t, ws, "commit", "-q", "-m", "init")

	eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	if seed, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 2, EarlyCutoff: true,
		ExtraEnv: map[string]string{"GOFLAGS": "-buildvcs=false"},
	}); err != nil || seed.Report.Summary.Status != "passed" {
		t.Fatalf("seed failed: err=%v seed=%+v", err, seed)
	}

	// Break b.Val() and harmlessly edit a.Other().
	writeFile(t, ws, "b/b.go", "package b\n\nfunc Val() int { return 999 }\n")
	writeFile(t, ws, "a/a.go", "package a\n\nimport \"example.com/repeatreach/b\"\n\nfunc Top() int { return b.Val() }\nfunc Other() int { return 2 + 0 }\n")

	opts := engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "draft:rep", Tier: 1,
		AffectedOnly: false, EarlyCutoff: true, ReachingOnly: true,
		ExtraEnv: map[string]string{"GOFLAGS": "-buildvcs=false"},
	}
	res1, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("run1: %v", err)
	}
	if res1.Report.Summary.Status != "failed" {
		t.Fatalf("expected run1 to fail, got %+v", res1.Report.Summary)
	}
	// Run 2 (identical workspace; b:vet is now cached in draft:rep) MUST STILL FAIL!
	res2, err := eng.RunBuild(ctx, opts)
	if err != nil {
		t.Fatalf("run2: %v", err)
	}
	if res2.Report.Summary.Status != "failed" {
		t.Fatalf("repeat ReachingOnly run flipped FAIL->PASS when b:vet was cached: %+v", res2.Report.Summary)
	}
}

type topoOrderPlugin struct {
	lang.BasePlugin
	targets []*graph.Target
}

func (p topoOrderPlugin) Name() string { return "topotest" }
func (p topoOrderPlugin) Discover(_ lang.DiscoverContext, g *graph.Graph) error {
	for _, t := range p.targets {
		if err := g.AddTarget(t); err != nil {
			return err
		}
	}
	return nil
}

type orderRecordingExec struct {
	order []string
	fail  map[string]bool
}

func (o *orderRecordingExec) Run(_ context.Context, req buildexec.CommandRequest) buildexec.CommandResult {
	name := strings.Join(req.Argv, " ")
	o.order = append(o.order, name)
	if o.fail[name] {
		return buildexec.CommandResult{ExitCode: 1, Output: "boom"}
	}
	return buildexec.CommandResult{ExitCode: 0, Output: "ok"}
}

// TestDiff_ExecutionWavesPreserveTopoOrderAndTransitiveKeepGoing verifies #7.11:
// 1. A KindCompile depending on KindBuild executes strictly AFTER KindBuild.
// 2. With KeepGoing=false, failure of C skips B AND transitively skips A (which depends only on B).
func TestDiff_ExecutionWavesPreserveTopoOrderAndTransitiveKeepGoing(t *testing.T) {
	t.Run("compile_depending_on_build_runs_after_build", func(t *testing.T) {
		ws := t.TempDir()
		writeFile(t, ws, "a.txt", "a")
		reg := lang.NewRegistry()
		reg.Register(topoOrderPlugin{targets: []*graph.Target{
			{Address: "//demo/gen:build", Language: "topotest", Kind: graph.KindBuild, Dir: "gen", Command: []string{"step-build"}, Inputs: []string{"a.txt"}},
			{Address: "//demo/app:compile", Language: "topotest", Kind: graph.KindCompile, Dir: "app", Deps: []string{"//demo/gen:build"}, Command: []string{"step-compile"}, Inputs: []string{"a.txt"}},
		}})
		rec := &orderRecordingExec{}
		eng := engine.New(reg, workspace.LocalFSProvider{}, cache.NewMemoryStore(), rec)
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 2, Strict: true, Concurrency: 1,
		})
		if err != nil || res.Report.Summary.Status != "passed" {
			t.Fatalf("RunBuild failed: err=%v res=%+v", err, res)
		}
		if len(rec.order) != 2 || rec.order[0] != "step-build" || rec.order[1] != "step-compile" {
			t.Fatalf("topological order violated: got %v, want [step-build step-compile]", rec.order)
		}
	})

	t.Run("keep_going_false_propagates_transitively_through_skipped_intermediate", func(t *testing.T) {
		ws := t.TempDir()
		writeFile(t, ws, "a.txt", "a")
		reg := lang.NewRegistry()
		reg.Register(topoOrderPlugin{targets: []*graph.Target{
			{Address: "//demo/c:compile", Language: "topotest", Kind: graph.KindCompile, Dir: "c", Command: []string{"step-c"}, Inputs: []string{"a.txt"}},
			{Address: "//demo/b:compile", Language: "topotest", Kind: graph.KindCompile, Dir: "b", Deps: []string{"//demo/c:compile"}, Command: []string{"step-b"}, Inputs: []string{"a.txt"}},
			{Address: "//demo/a:compile", Language: "topotest", Kind: graph.KindCompile, Dir: "a", Deps: []string{"//demo/b:compile"}, Command: []string{"step-a"}, Inputs: []string{"a.txt"}},
		}})
		rec := &orderRecordingExec{fail: map[string]bool{"step-c": true}}
		eng := engine.New(reg, workspace.LocalFSProvider{}, cache.NewMemoryStore(), rec)
		res, err := eng.RunBuild(context.Background(), engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 2, Strict: true, KeepGoing: false, Concurrency: 1,
		})
		if err != nil || res.Report.Summary.Status != "failed" {
			t.Fatalf("expected failed run, err=%v res=%+v", err, res)
		}
		if len(rec.order) != 1 || rec.order[0] != "step-c" {
			t.Fatalf("expected both step-b and transitive step-a skipped when step-c fails, executed=%v", rec.order)
		}
	})
}

// TestDiff_ToolchainPATHSwitchInvalidatesWarmStrictCache verifies #7.5b:
// switching the resolved executable in PATH invalidates ActionKey via ToolchainDigests.
func TestDiff_ToolchainPATHSwitchInvalidatesWarmStrictCache(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, ws, "probe.txt", "hello")
	binA := t.TempDir()
	binB := t.TempDir()
	writeFile(t, binA, "mytool", "#!/bin/sh\nexit 0\n")
	writeFile(t, binB, "mytool", "#!/bin/sh\necho broken >&2\nexit 1\n")
	_ = os.Chmod(filepath.Join(binA, "mytool"), 0o755)
	_ = os.Chmod(filepath.Join(binB, "mytool"), 0o755)

	reg := lang.NewRegistry()
	reg.Register(topoOrderPlugin{targets: []*graph.Target{
		{Address: "//demo/tool:test", Language: "topotest", Kind: graph.KindTest, Dir: "tool", Command: []string{"mytool"}, Inputs: []string{"probe.txt"}, Toolchain: "mytool"},
	}})
	store := cache.NewMemoryStore()
	eng := engine.New(reg, workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	resA, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 1, Strict: true,
		HostEnv: map[string]string{"PATH": binA + ":" + os.Getenv("PATH")},
	})
	if err != nil || resA.Report.Summary.Status != "passed" {
		t.Fatalf("seed with binA failed: err=%v summary=%+v", err, resA.Report.Summary)
	}
	resB, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 1, Strict: true,
		HostEnv: map[string]string{"PATH": binB + ":" + os.Getenv("PATH")},
	})
	if err != nil {
		t.Fatalf("run with binB errored: %v", err)
	}
	if resB.Report.Summary.Status != "failed" || resB.Report.Summary.TargetsExecuted != 1 {
		t.Fatalf("switching PATH executable must invalidate cache and fail, got %+v", resB.Report.Summary)
	}
}

// TestDiff_UnknownLangAndFailingReachingExplain verifies #7.12 and #7.14.
func TestDiff_UnknownLangAndFailingReachingExplain(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ws, "go.mod", "module example.com/explainreach\n\ngo 1.24\n")
	writeFile(t, ws, "p/p.go", "package p\n\nfunc Foo() int { return 1 }\nfunc Bar() int { return 2 }\n")
	writeFile(t, ws, "p/p_test.go", `package p

import "testing"

func TestFoo(t *testing.T) { if Foo() != 1 { t.Fatal("foo broke") } }
func TestBar(t *testing.T) { if Bar() != 2 { t.Fatal("bar broke") } }
`)
	runGitCmd(t, ws, "init", "-q")
	runGitCmd(t, ws, "add", ".")
	runGitCmd(t, ws, "commit", "-q", "-m", "init")

	eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
	ctx := context.Background()

	// Unknown language must fail with a clear error instead of returning 0-target PASS.
	if _, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "main", Languages: []string{"nosuchlang"},
	}); err == nil {
		t.Fatal("expected error for unknown language filter")
	}

	// Break Foo() -> failing reaching test MUST be stored so ExplainAction works,
	// without updating LatestPassing.
	writeFile(t, ws, "p/p.go", "package p\n\nfunc Foo() int { return 999 }\nfunc Bar() int { return 2 }\n")
	resFail, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws, Account: "demo", Scope: "draft:rf", Tier: 1,
		AffectedOnly: true, EarlyCutoff: true, ReachingOnly: true,
		ExtraEnv: map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || resFail.Report.Summary.Status != "failed" {
		t.Fatalf("expected failing reaching test, err=%v summary=%+v", err, resFail.Report.Summary)
	}
	pa := resFail.Plan.ByAddr["//demo/p:test"]
	if pa == nil {
		t.Fatal("missing //demo/p:test in plan")
	}
	exp, err := eng.ExplainAction("draft:rf", cache.ActionHandle(pa.ActionKey), false)
	if err != nil || exp.ExitCode == 0 {
		t.Fatalf("ExplainAction must find failing reaching test: exp=%+v err=%v", exp, err)
	}
	if _, ok := store.LatestPassing("draft:rf", "//demo/p:test"); ok {
		t.Fatal("failing reaching test must not populate LatestPassing")
	}
}

// TestDiff_V6SoundnessRegressions verifies real-toolchain differential soundness
// for all Go discovery, filter, data-file, vendor, and cross-OS review findings.
func TestDiff_V6SoundnessRegressions(t *testing.T) {
	ctx := context.Background()

	t.Run("goamd64_v2_edit_invalidates_and_matches_oracle", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/amd64v2\n\ngo 1.24\n")
		writeFile(t, ws, "p/base.go", "package p\n\nfunc Val() int { return v2Val() }\n")
		writeFile(t, ws, "p/v2.go", "//go:build amd64.v2\n\npackage p\n\nfunc v2Val() int { return 42 }\n")
		writeFile(t, ws, "p/v1.go", "//go:build !amd64.v2\n\npackage p\n\nfunc v2Val() int { return 1 }\n")
		writeFile(t, ws, "p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestVal(t *testing.T) {\n\tif Val() != 42 { t.Fatalf(\"got %d\", Val()) }\n}\n")
		runGitCmd(t, ws, "init", "-q")
		runGitCmd(t, ws, "add", ".")
		runGitCmd(t, ws, "commit", "-q", "-m", "init")

		eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
		envV2 := map[string]string{"GOOS": "linux", "GOARCH": "amd64", "GOAMD64": "v2"}

		seed, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 1, Strict: true, ExtraEnv: envV2,
		})
		if err != nil || seed.Report.Summary.Status != "passed" {
			t.Fatalf("seed GOAMD64=v2 failed: err=%v summary=%+v", err, seed.Report.Summary)
		}

		// Break p/v2.go (guarded by //go:build amd64.v2) -> strict affected & full must fail.
		writeFile(t, ws, "p/v2.go", "//go:build amd64.v2\n\npackage p\n\nfunc v2Val() int { return 999 }\n")
		resAff, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "draft:v2", Tier: 1, AffectedOnly: true, Strict: true, ExtraEnv: envV2,
		})
		if err != nil || resAff.Report.Summary.Status == "passed" {
			t.Fatalf("expected GOAMD64=v2 affected strict failure, err=%v summary=%+v", err, resAff.Report.Summary)
		}
		resFull, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "draft:v2", Tier: 1, AffectedOnly: false, Strict: true, ExtraEnv: envV2,
		})
		if err != nil || resFull.Report.Summary.Status == "passed" {
			t.Fatalf("expected GOAMD64=v2 full strict failure, err=%v summary=%+v", err, resFull.Report.Summary)
		}
	})

	t.Run("goenv_goflags_tags_consistent_between_discovery_and_execution", func(t *testing.T) {
		ws := t.TempDir()
		t.Setenv("GOFLAGS", "")
		goenvPath := filepath.Join(t.TempDir(), "go.env")
		if err := os.WriteFile(goenvPath, []byte("GOFLAGS=-tags=custom\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/goenvcons\n\ngo 1.24\n")
		writeFile(t, ws, "p/custom.go", "//go:build custom\n\npackage p\n\nfunc Mode() string { return \"custom\" }\n")
		writeFile(t, ws, "p/default.go", "//go:build !custom\n\npackage p\n\nfunc Mode() string { return \"default\" }\n")
		writeFile(t, ws, "p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestMode(t *testing.T) {\n\tif Mode() != \"custom\" { t.Fatalf(\"got %q\", Mode()) }\n}\n")
		runGitCmd(t, ws, "init", "-q")
		runGitCmd(t, ws, "add", ".")
		runGitCmd(t, ws, "commit", "-q", "-m", "init")

		eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
		env := map[string]string{"GOENV": goenvPath}

		seed, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 1, Strict: true, ExtraEnv: env,
		})
		if err != nil || seed.Report.Summary.Status != "passed" {
			t.Fatalf("seed with GOENV GOFLAGS=-tags=custom failed: err=%v summary=%+v", err, seed.Report.Summary)
		}

		// Break p/custom.go -> must fail; editing unused p/default.go must still pass!
		writeFile(t, ws, "p/default.go", "//go:build !custom\n\npackage p\n\nfunc Mode() string { return \"broken-unused\" }\n")
		resUnused, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "draft:unused", Tier: 1, AffectedOnly: true, Strict: true, ExtraEnv: env,
		})
		if err != nil || resUnused.Report.Summary.Status != "passed" {
			t.Fatalf("editing !custom file under GOENV GOFLAGS=-tags=custom should pass, err=%v summary=%+v", err, resUnused.Report.Summary)
		}

		writeFile(t, ws, "p/custom.go", "//go:build custom\n\npackage p\n\nfunc Mode() string { return \"broken-custom\" }\n")
		resBroken, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "draft:broken", Tier: 1, AffectedOnly: true, Strict: true, ExtraEnv: env,
		})
		if err != nil || resBroken.Report.Summary.Status == "passed" {
			t.Fatalf("editing custom file under GOENV GOFLAGS=-tags=custom must fail, err=%v summary=%+v", err, resBroken.Report.Summary)
		}
	})

	t.Run("testdata_hidden_subdir_and_package_local_config_json_invalidate", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/localdata\n\ngo 1.24\n")
		writeFile(t, ws, "a/a.go", "package a\n\nfunc OK() bool { return true }\n")
		writeFile(t, ws, "a/testdata/.cases/input.txt", "good-hidden\n")
		writeFile(t, ws, "a/config.json", `{"expected":"good-cfg"}`)
		writeFile(t, ws, "a/a_test.go", `package a

import (
	"os"
	"strings"
	"testing"
)

func TestHiddenTestdata(t *testing.T) {
	b, err := os.ReadFile("testdata/.cases/input.txt")
	if err != nil || strings.TrimSpace(string(b)) != "good-hidden" {
		t.Fatalf("bad hidden testdata: %q err=%v", string(b), err)
	}
}

func TestConfigJSON(t *testing.T) {
	b, err := os.ReadFile("config.json")
	if err != nil || !strings.Contains(string(b), "good-cfg") {
		t.Fatalf("bad config.json: %q err=%v", string(b), err)
	}
}
`)
		runGitCmd(t, ws, "init", "-q")
		runGitCmd(t, ws, "add", ".")
		runGitCmd(t, ws, "commit", "-q", "-m", "init")

		eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
		seed, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 1, Strict: true,
		})
		if err != nil || seed.Report.Summary.Status != "passed" {
			t.Fatalf("seed failed: err=%v summary=%+v", err, seed.Report.Summary)
		}

		// 1. Mutate a/testdata/.cases/input.txt -> affected + full must fail.
		writeFile(t, ws, "a/testdata/.cases/input.txt", "bad-hidden\n")
		resH, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "draft:h", Tier: 1, AffectedOnly: true, Strict: true,
		})
		if err != nil || resH.Report.Summary.Status == "passed" {
			t.Fatalf("mutating a/testdata/.cases/input.txt must fail, err=%v summary=%+v", err, resH.Report.Summary)
		}
		writeFile(t, ws, "a/testdata/.cases/input.txt", "good-hidden\n")

		// 2. Mutate a/config.json -> affected + subsequent full must fail.
		writeFile(t, ws, "a/config.json", `{"expected":"bad-cfg"}`)
		resCAff, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "draft:c", Tier: 1, AffectedOnly: true, Strict: true,
		})
		if err != nil || resCAff.Report.Summary.Status == "passed" {
			t.Fatalf("mutating a/config.json must fail on affected strict, err=%v summary=%+v", err, resCAff.Report.Summary)
		}
		resCFull, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "draft:c", Tier: 1, AffectedOnly: false, Strict: true,
		})
		if err != nil || resCFull.Report.Summary.Status == "passed" {
			t.Fatalf("mutating a/config.json must fail on full strict, err=%v summary=%+v", err, resCFull.Report.Summary)
		}
	})

	t.Run("mod_vendor_edit_invalidates_and_matches_oracle", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/vmod\n\ngo 1.24\n\nrequire example.com/vdep v1.0.0\n")
		writeFile(t, ws, "a/a.go", "package a\n\nimport \"example.com/vdep/lib\"\n\nfunc V() int { return lib.Val() }\n")
		writeFile(t, ws, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestV(t *testing.T) {\n\tif V() != 7 { t.Fatalf(\"got %d\", V()) }\n}\n")
		writeFile(t, ws, "vendor/modules.txt", "# example.com/vdep v1.0.0\n## explicit; go 1.24\nexample.com/vdep/lib\n")
		writeFile(t, ws, "vendor/example.com/vdep/lib/lib.go", "package lib\n\nfunc Val() int { return 7 }\n")
		runGitCmd(t, ws, "init", "-q")
		runGitCmd(t, ws, "add", ".")
		runGitCmd(t, ws, "commit", "-q", "-m", "init")

		eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
		env := map[string]string{"GOFLAGS": "-mod=vendor"}

		seed, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "main", Tier: 1, Strict: true, ExtraEnv: env,
		})
		if err != nil || seed.Report.Summary.Status != "passed" {
			t.Fatalf("seed -mod=vendor failed: err=%v summary=%+v", err, seed.Report.Summary)
		}

		// Edit vendored dependency -> must invalidate cache and fail!
		writeFile(t, ws, "vendor/example.com/vdep/lib/lib.go", "package lib\n\nfunc Val() int { return 999 }\n")
		resAff, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot: ws, Account: "demo", Scope: "draft:v", Tier: 1, AffectedOnly: true, Strict: true, ExtraEnv: env,
		})
		if err != nil || resAff.Report.Summary.Status == "passed" {
			t.Fatalf("editing vendor/example.com/vdep/lib/lib.go under -mod=vendor must fail, err=%v summary=%+v", err, resAff.Report.Summary)
		}
	})

	t.Run("ambient_goflags_test_filters_never_mask_failing_tests", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.mod", "module example.com/testfilter\n\ngo 1.24\n")
		writeFile(t, ws, "p/p.go", "package p\n\nfunc Val() int { return 999 }\n")
		writeFile(t, ws, "p/p_test.go", `package p

import "testing"

func TestUse(t *testing.T) {
	if Val() != 1 {
		t.Fatalf("broken Val=%d", Val())
	}
}

func TestOther(t *testing.T) {}
`)
		runGitCmd(t, ws, "init", "-q")
		runGitCmd(t, ws, "add", ".")
		runGitCmd(t, ws, "commit", "-q", "-m", "init")

		eng := engine.New(all.DefaultRegistry(), workspace.GitProvider{}, store, &buildexec.LocalExecutor{})
		for _, filterFlags := range []string{"-run=TestOther", "-skip=TestUse", "-short"} {
			hostEnv := graph.ParseEnviron(os.Environ())
			hostEnv["GOFLAGS"] = filterFlags

			resStrict, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws, Account: "demo", Scope: "draft:filt", Tier: 1,
				Strict: true, HostEnv: hostEnv,
			})
			if err != nil || resStrict.Report.Summary.Status == "passed" {
				t.Fatalf("ambient GOFLAGS=%q masked failing TestUse in strict mode: err=%v summary=%+v",
					filterFlags, err, resStrict.Report.Summary)
			}

			resNoCache, err := eng.RunBuild(ctx, engine.RunOptions{
				WorkspaceRoot: ws, Account: "demo", Scope: "draft:filt", Tier: 1,
				Strict: true, NoCache: true, ExtraEnv: map[string]string{"GOFLAGS": filterFlags},
			})
			if err != nil || resNoCache.Report.Summary.Status == "passed" {
				t.Fatalf("ExtraEnv GOFLAGS=%q masked failing TestUse in uncached strict mode: err=%v summary=%+v",
					filterFlags, err, resNoCache.Report.Summary)
			}
		}
	})

	t.Run("cross_os_catches_windows_breakage_in_nested_go_module", func(t *testing.T) {
		ws := t.TempDir()
		store, err := cache.OpenDiskStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, ws, "go.work", "go 1.24\n\nuse (\n\t.\n\t./cli\n)\n")
		writeFile(t, ws, "go.mod", "module example.com/nestedcross\n\ngo 1.24\n")
		writeFile(t, ws, "cmd/rootbin/main.go", "package main\nfunc main() {}\n")
		writeFile(t, ws, "cli/go.mod", "module example.com/nestedcross/cli\n\ngo 1.24\n")
		writeFile(t, ws, "cli/cmd/gs/main.go", "package main\nfunc main() { platformHook() }\n")
		writeFile(t, ws, "cli/cmd/gs/hook_unix.go", "//go:build !windows\n\npackage main\nfunc platformHook() {}\n")
		writeFile(t, ws, "cli/cmd/gs/hook_windows.go", "//go:build windows\n\npackage main\nfunc platformHook() { undefinedWinSymbol() }\n")

		eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})
		res, err := eng.RunBuild(ctx, engine.RunOptions{
			WorkspaceRoot:   ws,
			Account:         "demo",
			Scope:           "main",
			Tier:            2,
			Strict:          true,
			DiscoverOptions: map[string]string{"go.cross_os_targets": "*"},
		})
		if err != nil {
			t.Fatalf("RunBuild: %v", err)
		}
		if res.Report.Summary.Status != "failed" {
			t.Fatalf("expected --cross-os on nested module cli/cmd/gs to fail on broken windows file, got %+v", res.Report.Summary)
		}
		foundWinFail := false
		for _, h := range res.Report.ActionHandles {
			if h.Target == "//demo/cli/cmd/gs:build-windows-arm64" && h.ExitCode != 0 {
				foundWinFail = true
			}
		}
		if !foundWinFail {
			t.Fatalf("expected failing //demo/cli/cmd/gs:build-windows-arm64 handle, got %+v", res.Report.ActionHandles)
		}
	})
}
