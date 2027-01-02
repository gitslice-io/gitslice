package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/build/cache"
	"gitslice.io/gitslice/build/engine"
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/workspace"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunBuildEndToEndEarlyCutoffAndCausalDiagnostics(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})

	writeFile(t, ws, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeFile(t, ws, "lib/lib.go", "package lib\n\nfunc Double(x int) int { return x * 2 }\n")
	writeFile(t, ws, "lib/lib_test.go", "package lib\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n\tif Double(3) != 6 { t.Fatalf(\"got %d\", Double(3)) }\n}\n")
	writeFile(t, ws, "app/app.go", "package app\n\nimport \"example.com/demo/lib\"\n\nfunc Quad(x int) int { return lib.Double(lib.Double(x)) }\n")
	writeFile(t, ws, "app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc TestQuad(t *testing.T) {\n\tif Quad(3) != 12 { t.Fatalf(\"got %d\", Quad(3)) }\n}\n")
	writeFile(t, ws, "other/other.go", "package other\n\nfunc One() int { return 1 }\n")
	writeFile(t, ws, "other/other_test.go", "package other\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif One() != 1 { t.Fatal(\"bad\") }\n}\n")

	ctx := context.Background()
	baseOpts := engine.RunOptions{
		WorkspaceRoot:       ws,
		Account:             "demo",
		Scope:               "main",
		Tier:                2,
		EarlyCutoff:         true,
		AuditSpec:           true,
		SaveBaseOnMainClean: true,
		ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
	}

	res1, err := eng.RunBuild(ctx, baseOpts)
	if err != nil {
		t.Fatalf("cold RunBuild: %v", err)
	}
	if res1.Report.Summary.Status != "passed" || res1.Report.Summary.TargetsExecuted != 6 || res1.Report.Summary.TargetsCached != 0 {
		t.Fatalf("unexpected cold counts: %+v", res1.Report.Summary)
	}

	res2, err := eng.RunBuild(ctx, baseOpts)
	if err != nil {
		t.Fatalf("warm noop RunBuild: %v", err)
	}
	if res2.Report.Summary.TargetsExecuted != 0 || res2.Report.Summary.TargetsCached != 6 {
		t.Fatalf("expected 6/6 cache hits on noop, got %+v", res2.Report.Summary)
	}

	// Internal-only body edit in lib/lib.go (public API Double(int) int unchanged).
	writeFile(t, ws, "lib/lib.go", "package lib\n\nfunc Double(x int) int {\n\t// internal refactor\n\treturn x + x\n}\n")
	draftOpts := baseOpts
	draftOpts.Scope = "draft:cs_1"
	draftOpts.ChangedPaths = []string{"lib/lib.go"}

	res3, err := eng.RunBuild(ctx, draftOpts)
	if err != nil || res3.Report.Summary.Status != "passed" {
		t.Fatalf("internal edit RunBuild failed: err=%v report=%+v", err, res3)
	}
	if res3.Plan.ByAddr["//demo/other:vet"].Status != graph.StatusCached {
		t.Fatalf("expected unrelated //demo/other:vet cached, got %s", res3.Plan.ByAddr["//demo/other:vet"].Status)
	}
	if res3.Plan.ByAddr["//demo/app:vet"].Status != graph.StatusMiss {
		t.Fatalf("expected //demo/app:vet miss after upstream lib edit, got %s", res3.Plan.ByAddr["//demo/app:vet"].Status)
	}

	// Tier-0 semantic check after internal edit executes lib:vet and app:vet while keeping unrelated other:vet cached!
	writeFile(t, ws, "lib/lib.go", "package lib\n\nfunc Double(x int) int { v := x; return v + v }\n")
	tier0Opts := draftOpts
	tier0Opts.Tier = 0
	res4, err := eng.RunBuild(ctx, tier0Opts)
	if err != nil {
		t.Fatalf("tier0 RunBuild: %v", err)
	}
	if res4.Report.Summary.TargetsExecuted != 2 || res4.Report.Summary.TargetsCached != 1 {
		t.Fatalf("expected 2 executed (lib:vet, app:vet) + 1 cached (other:vet), got %+v", res4.Report.Summary)
	}

	exp, err := eng.ExplainAction("draft:cs_1", cache.ActionHandle(res4.Plan.ByAddr["//demo/lib:vet"].ActionKey), true)
	if err != nil {
		t.Fatalf("ExplainAction: %v", err)
	}
	if len(exp.InputDiffs) == 0 || exp.InputDiffs[0].Key != "lib/lib.go" {
		t.Fatalf("expected lib/lib.go input diff, got %+v", exp.InputDiffs)
	}
}

func TestDiscoverAllMajorLanguagesAndWorkspaceDeps(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) { writeFile(t, root, rel, content) }

	write("crates/core/Cargo.toml", "[package]\nname = \"core\"\n")
	write("crates/core/src/lib.rs", "pub fn add(a: i32, b: i32) -> i32 { a + b }\n")
	write("crates/app/Cargo.toml", "[package]\nname = \"app\"\n[dependencies]\ncore = { path = \"../core\" }\n")
	write("crates/app/src/main.rs", "fn main() {}\n")

	write("packages/shared/package.json", `{"name":"@acme/shared"}`)
	write("packages/shared/tsconfig.json", `{}`)
	write("packages/shared/index.ts", "export function greet(): string { return 'hi'; }\n")
	write("packages/web/package.json", `{"name":"@acme/web","dependencies":{"@acme/shared":"workspace:*"},"scripts":{"test":"vitest"}}`)
	write("packages/web/tsconfig.json", `{}`)
	write("packages/web/app.ts", "import { greet } from '@acme/shared';\nexport const x = greet();\n")

	write("py/svc/pyproject.toml", "[project]\nname = \"svc\"\n")
	write("py/svc/app.py", "def add(a, b): return a + b\n")
	write("py/svc/test_app.py", "def test_add():\n    assert add(1, 2) == 3\n")

	write("jvm/core/build.gradle.kts", "plugins { kotlin(\"jvm\") }\n")
	write("jvm/core/src/Core.kt", "fun core(): Int = 1\n")
	write("jvm/app/build.gradle.kts", "dependencies { implementation(project(\":jvm:core\")) }\n")
	write("jvm/app/src/App.kt", "fun main() { println(core()) }\n")

	write("cpp/engine/CMakeLists.txt", "project(engine)\n")
	write("cpp/engine/math.cpp", "int add(int a, int b) { return a + b; }\n")

	write("dotnet/Lib/Lib.csproj", `<Project Sdk="Microsoft.NET.Sdk"></Project>`)
	write("dotnet/Lib/Math.cs", "public class MathLib { public int Add(int a, int b) => a + b; }\n")
	write("dotnet/Tests/Tests.csproj", `<Project Sdk="Microsoft.NET.Sdk"><ItemGroup><ProjectReference Include="../Lib/Lib.csproj"/><PackageReference Include="xunit" Version="2.9.0"/></ItemGroup></Project>`)
	write("dotnet/Tests/MathTests.cs", "public class MathTests {}\n")

	write("ios/Kit/Package.swift", "// swift-tools-version: 5.9\n")
	write("ios/Kit/Sources/Kit.swift", "public func hi() -> String { \"hi\" }\n")

	write("blood/calc/package.blood", "name: calc\n")
	write("blood/calc/calc.blood", "pub fn add(a: u64, b: u64) -> u64 { a + b }\n")

	write("zig/fast/build.zig", "pub fn build() void {}\n")
	write("zig/fast/src/main.zig", "pub fn add(a: u32, b: u32) u32 { return a + b; }\n")

	write("buf.yaml", "version: v1\n")
	write("proto/api.proto", "syntax = \"proto3\";\n")

	g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: root,
		Account:       "acme",
	})
	if err != nil {
		t.Fatalf("DiscoverGraph: %v", err)
	}

	wantTargets := []string{
		"//acme/crates/core:cargo-check",
		"//acme/crates/app:cargo-check",
		"//acme/packages/shared:typecheck",
		"//acme/packages/web:typecheck",
		"//acme/packages/web:js-test",
		"//acme/py/svc:py-check",
		"//acme/py/svc:pytest",
		"//acme/jvm/core:jvm-compile",
		"//acme/jvm/app:jvm-compile",
		"//acme/cpp/engine:cc-build",
		"//acme/dotnet/Lib:dotnet-build",
		"//acme/dotnet/Tests:dotnet-test",
		"//acme/ios/Kit:swift-build",
		"//acme/blood/calc:blood-check",
		"//acme/blood/calc:blood-test",
		"//acme/zig/fast:zig-build",
		"//acme/proto:proto-lint",
	}
	for _, addr := range wantTargets {
		if g.Targets[addr] == nil {
			t.Errorf("missing expected polyglot target %s", addr)
		}
	}

	assertHasDep := func(child, dep string) {
		t.Helper()
		tgt := g.Targets[child]
		if tgt == nil {
			t.Fatalf("missing child %s", child)
		}
		for _, d := range tgt.Deps {
			if d == dep {
				return
			}
		}
		t.Errorf("expected %s to depend on %s, got Deps=%v", child, dep, tgt.Deps)
	}
	assertHasDep("//acme/crates/app:cargo-check", "//acme/crates/core:cargo-check")
	assertHasDep("//acme/packages/web:typecheck", "//acme/packages/shared:typecheck")
	assertHasDep("//acme/jvm/app:jvm-compile", "//acme/jvm/core:jvm-compile")
	assertHasDep("//acme/dotnet/Tests:dotnet-build", "//acme/dotnet/Lib:dotnet-build")
}

func TestBloodStyleReachingTestsAndCommentCutoffEndToEnd(t *testing.T) {
	ws := t.TempDir()
	// Exercise MemoryStore + DiskStore via TieredStore!
	diskStore, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	tiered := cache.NewTieredStore(cache.NewMemoryStore(), diskStore)
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, tiered, &buildexec.LocalExecutor{})

	writeFile(t, ws, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeFile(t, ws, "calc/calc.go", `package calc

func Add(a, b int) int { return a + b }
func Mul(a, b int) int { return a * b }
func Sub(a, b int) int { return a - b }
`)
	writeFile(t, ws, "calc/calc_test.go", `package calc

import "testing"

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 { t.Fatal("bad add") }
}

func TestMul(t *testing.T) {
	if Mul(2, 3) != 6 { t.Fatal("bad mul") }
}

func TestSub(t *testing.T) {
	if Sub(5, 2) != 3 { t.Fatal("bad sub") }
}
`)

	ctx := context.Background()
	resMain, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot:       ws,
		Account:             "demo",
		Scope:               "main",
		Tier:                2,
		EarlyCutoff:         true,
		SaveBaseOnMainClean: true,
		ExtraEnv:            map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || resMain.Report.Summary.TargetsFailed != 0 {
		t.Fatalf("main seed failed: err=%v report=%+v", err, resMain)
	}

	// Comment edit triggers conservative re-execution (no custom AST comment cutoff).
	writeFile(t, ws, "calc/calc.go", `package calc

// Updated doc comment only!
func Add(a, b int) int { return a + b }
func Mul(a, b int) int { return a * b }
func Sub(a, b int) int { return a - b }
`)
	resComment, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:comment",
		Tier:          1,
		AffectedOnly:  true,
		ChangedPaths:  []string{"calc/calc.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || resComment.Report.Summary.TargetsFailed != 0 || resComment.Report.Summary.TestsExecuted != 3 {
		t.Fatalf("comment run failed or did not run full package tests: err=%v report=%+v", err, resComment)
	}

	// Edit Mul body -> executes full package test target (3/3 tests, full coverage).
	writeFile(t, ws, "calc/calc.go", `package calc

func Add(a, b int) int { return a + b }
func Mul(a, b int) int { return b * a }
func Sub(a, b int) int { return a - b }
`)
	resMul, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:mul",
		Tier:          1,
		AffectedOnly:  true,
		ChangedPaths:  []string{"calc/calc.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || resMul.Report.Summary.TargetsFailed != 0 {
		t.Fatalf("mul run failed: err=%v report=%+v", err, resMul)
	}
	if resMul.Report.Summary.Coverage != "full" || resMul.Report.Summary.TestsExecuted != 3 {
		t.Fatalf("expected full coverage with 3 executed tests, got %+v", resMul.Report.Summary)
	}

	// Repeat exact same draft run -> full Action CAS hit (0 executed, 3 cached tests).
	resMul2, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:mul",
		Tier:          1,
		AffectedOnly:  true,
		ChangedPaths:  []string{"calc/calc.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil || resMul2.Report.Summary.TargetsFailed != 0 {
		t.Fatalf("mul cached run failed: err=%v report=%+v", err, resMul2)
	}
	if resMul2.Report.Summary.TargetsExecuted != 0 || resMul2.Report.Summary.TestsCached != 3 {
		t.Fatalf("expected full Action CAS hit (0 executed, 3 cached tests), got %+v", resMul2.Report.Summary)
	}

	if last, ok := eng.LoadLastReport(ws, "draft:mul"); !ok || last.Report.Summary.Status != "passed" {
		t.Fatalf("LoadLastReport failed: ok=%v last=%+v", ok, last)
	}
	if pr, err := diskStore.Prune(0, true); err != nil || pr.RemovedFiles == 0 || !pr.DryRun {
		t.Fatalf("Prune dry-run unexpected: err=%v pr=%+v", err, pr)
	}
}

func TestReachingFailsClosedOnDynamicDispatchBug(t *testing.T) {
	ws := t.TempDir()
	store, err := cache.OpenDiskStore(filepath.Join(t.TempDir(), "actions"))
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(all.DefaultRegistry(), workspace.LocalFSProvider{}, store, &buildexec.LocalExecutor{})

	writeFile(t, ws, "go.mod", "module example.com/dyn\n\ngo 1.24\n")
	writeFile(t, ws, "dyn/dyn.go", `package dyn

import "reflect"

type S struct{}

func (S) Compute(x int) int { return x + 1 }

func CallDynamic(x int) int {
	v := reflect.ValueOf(S{}).MethodByName("Com" + "pute")
	return int(v.Call([]reflect.Value{reflect.ValueOf(x)})[0].Int())
}
`)
	writeFile(t, ws, "dyn/dyn_test.go", `package dyn

import "testing"

func TestCallDynamic(t *testing.T) {
	if got := CallDynamic(2); got != 3 {
		t.Fatalf("got %d, want 3", got)
	}
}
`)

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
		t.Fatalf("seed failed: err=%v res=%+v", err, seed)
	}

	// Introduce a bug inside S.Compute, which is reached ONLY via dynamic reflection
	// (0 statically visible reaching tests). Engine MUST fail closed and catch the bug.
	writeFile(t, ws, "dyn/dyn.go", `package dyn

import "reflect"

type S struct{}

func (S) Compute(x int) int { return x + 99 }

func CallDynamic(x int) int {
	v := reflect.ValueOf(S{}).MethodByName("Com" + "pute")
	return int(v.Call([]reflect.Value{reflect.ValueOf(x)})[0].Int())
}
`)
	resBug, err := eng.RunBuild(ctx, engine.RunOptions{
		WorkspaceRoot: ws,
		Account:       "demo",
		Scope:         "draft:dynbug",
		Tier:          1,
		AffectedOnly:  true,
		EarlyCutoff:   true,
		ReachingOnly:  true,
		ChangedPaths:  []string{"dyn/dyn.go"},
		ExtraEnv:      map[string]string{"GOFLAGS": "-buildvcs=false"},
	})
	if err != nil {
		t.Fatalf("RunBuild returned unexpected error: %v", err)
	}
	if resBug.Reaching.CommentCutoffs != 0 {
		t.Fatalf("semantic edit with 0 static reaching tests must NOT trigger CommentCutoff, got %+v", resBug.Reaching)
	}
	if resBug.Report.Summary.Status != "failed" || resBug.Report.Summary.TargetsFailed != 1 {
		t.Fatalf("expected fail-closed execution to catch dynamic-dispatch bug, got summary=%+v", resBug.Report.Summary)
	}
}
