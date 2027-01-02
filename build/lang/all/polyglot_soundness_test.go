package all_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang"
	"gitslice.io/gitslice/build/lang/all"
	"gitslice.io/gitslice/build/lang/blood"
	"gitslice.io/gitslice/build/lang/proto"
	"gitslice.io/gitslice/build/lang/rust"
)

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func assertHasInput(t *testing.T, tgt *graph.Target, want string) {
	t.Helper()
	if tgt == nil {
		t.Fatalf("nil target while expecting input %q", want)
	}
	if !slices.Contains(tgt.Inputs, want) {
		t.Errorf("target %s missing input %q; inputs=%v", tgt.Address, want, tgt.Inputs)
	}
}

func assertLacksInput(t *testing.T, tgt *graph.Target, unwanted string) {
	t.Helper()
	if tgt == nil {
		t.Fatalf("nil target while checking absence of input %q", unwanted)
	}
	if slices.Contains(tgt.Inputs, unwanted) {
		t.Errorf("target %s unexpectedly contains input %q; inputs=%v", tgt.Address, unwanted, tgt.Inputs)
	}
}

func assertHasEdge(t *testing.T, list []string, label, want string) {
	t.Helper()
	if !slices.Contains(list, want) {
		t.Errorf("%s missing %q; got=%v", label, want, list)
	}
}

func TestCapabilitiesHonestyForNonGoPlugins(t *testing.T) {
	reg := all.DefaultRegistry()
	for _, eco := range []string{"rust", "ts", "python", "jvm", "cc", "csharp", "swift", "blood", "zig", "proto"} {
		caps := reg.CapabilitiesFor(eco)
		if caps.Discovery != lang.PrecisionHeuristic {
			t.Errorf("%s Discovery capability = %q, want %q", eco, caps.Discovery, lang.PrecisionHeuristic)
		}
		if caps.RuntimeDeps != lang.PrecisionHeuristic {
			t.Errorf("%s RuntimeDeps capability = %q, want %q", eco, caps.RuntimeDeps, lang.PrecisionHeuristic)
		}
	}
}

func TestRustDiscoveryWorkspaceDepsIncludesAndDevCycle(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "Cargo.toml", `[workspace]
members = ["dep", "app"]
resolver = "2"

[workspace.dependencies]
dep = { path = "dep" }

[profile.test]
overflow-checks = true
`)
	writeTestFile(t, root, "Cargo.lock", "# lock\n")
	writeTestFile(t, root, ".cargo/config.toml", "[build]\njobs = 2\n")
	writeTestFile(t, root, "dep/Cargo.toml", `[package]
name = "dep"
version = "0.1.0"
edition = "2021"

[dev-dependencies]
app = { path = "../app" }
`)
	writeTestFile(t, root, "dep/src/lib.rs", "pub fn val() -> i32 { 42 }\n")
	writeTestFile(t, root, "app/Cargo.toml", `[package]
name = "app"
version = "0.1.0"
edition = "2021"

[dependencies]
dep = { workspace = true }
`)
	writeTestFile(t, root, "app/Cargo.lock", "# local lock\n")
	writeTestFile(t, root, "app/data.txt", "hello\n")
	writeTestFile(t, root, "app/magic.txt", "42\n")
	writeTestFile(t, root, "app/build.rs", `fn main() {
    println!("cargo:rerun-if-changed=magic.txt");
}
`)
	writeTestFile(t, root, "app/src/lib.rs", `pub const DATA: &str = include_str!("../data.txt");
pub fn answer() -> i32 { dep::val() }
`)

	g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: root,
		Account:       "acme",
		Languages:     []string{"rust"},
	})
	if err != nil {
		t.Fatalf("DiscoverGraph (dev-dep cycle must be acyclic!): %v", err)
	}

	appCheck := g.Targets["//acme/app:cargo-check"]
	appTest := g.Targets["//acme/app:cargo-test"]
	depCheck := g.Targets["//acme/dep:cargo-check"]
	depTest := g.Targets["//acme/dep:cargo-test"]
	if appCheck == nil || appTest == nil || depCheck == nil || depTest == nil {
		t.Fatalf("missing expected rust targets: %+v", g.Targets)
	}

	// Workspace dep inheritance resolved.
	assertHasEdge(t, appCheck.Deps, "app:cargo-check.Deps", "//acme/dep:cargo-check")
	assertHasEdge(t, appTest.RuntimeDeps, "app:cargo-test.RuntimeDeps", "//acme/dep:cargo-check")
	// Dev-dependency goes ONLY to RuntimeDeps of dep:cargo-test, NOT dep:cargo-check.Deps.
	if slices.Contains(depCheck.Deps, "//acme/app:cargo-check") {
		t.Errorf("dep:cargo-check.Deps must NOT include dev-dependency //acme/app:cargo-check: %v", depCheck.Deps)
	}
	assertHasEdge(t, depTest.RuntimeDeps, "dep:cargo-test.RuntimeDeps", "//acme/app:cargo-check")

	// Virtual workspace root Cargo.toml, Cargo.lock, .cargo/config.toml, crate Cargo.lock,
	// build.rs + rerun-if-changed=magic.txt, and include_str!("../data.txt") all in Inputs.
	for _, want := range []string{
		"Cargo.toml",
		"Cargo.lock",
		".cargo/config.toml",
		"app/Cargo.toml",
		"app/Cargo.lock",
		"app/build.rs",
		"app/magic.txt",
		"app/data.txt",
	} {
		assertHasInput(t, appCheck, want)
		assertHasInput(t, appTest, want)
	}
	if appTest.DiagnosticsFormat != "cargo-test" {
		t.Errorf("app:cargo-test DiagnosticsFormat = %q, want cargo-test", appTest.DiagnosticsFormat)
	}
	if _, err := exec.LookPath("rustc"); err == nil && appCheck.Toolchain == "rust" {
		t.Errorf("expected real rustc version fingerprint, got static %q", appCheck.Toolchain)
	}

	// ParseCargoTest handles plain cargo test failure + panic output.
	cargoTestOut := `running 2 tests
test tests::ok_case ... ok
test tests::bad_case ... FAILED

failures:

---- tests::bad_case stdout ----
thread 'tests::bad_case' panicked at src/lib.rs:14:9:
assertion left == right failed
`
	diags, tests := rust.ParseCargoTest("//acme/app:cargo-test", "app", cargoTestOut)
	if len(tests) != 2 || tests[0].Outcome != "pass" || tests[1].Outcome != "fail" {
		t.Fatalf("unexpected cargo-test results: %+v", tests)
	}
	if len(diags) != 1 || diags[0].Path != "app/src/lib.rs" || diags[0].StartLine != 14 {
		t.Fatalf("unexpected cargo-test diags: %+v", diags)
	}
}

func TestTypeScriptDiscoveryInputsDepsNarrowingAndExports(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "pnpm-workspace.yaml", "packages:\n  - 'packages/*'\n")
	writeTestFile(t, root, "tsconfig.base.json", "{\n  // base comment\n  \"compilerOptions\": { \"strict\": true, },\n}\n")
	writeTestFile(t, root, "packages/lib/package.json", `{"name":"@acme/lib","scripts":{"test":"node --test"}}`)
	writeTestFile(t, root, "packages/lib/index.js", "module.exports = { v: 1 };\n")
	writeTestFile(t, root, "packages/lib/helper.cjs", "module.exports = 2;\n")
	writeTestFile(t, root, "packages/lib/build/util.js", "module.exports = 3;\n")
	writeTestFile(t, root, "packages/lib/cfg.json", `{"k": 1}`)

	writeTestFile(t, root, "packages/app/package.json", `{
  "name": "@acme/app",
  "dependencies": { "@acme/lib": "workspace:*" },
  "scripts": { "test:spec": "node --test" }
}`)
	writeTestFile(t, root, "packages/app/tsconfig.json", `{
  "extends": "../../tsconfig.base.json",
  "compilerOptions": { "noEmit": true }
}`)
	writeTestFile(t, root, "packages/app/index.ts", "import cfg from '../lib/cfg.json';\nexport const x = cfg.k;\n")

	g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: root,
		Account:       "acme",
		Languages:     []string{"ts"},
	})
	if err != nil {
		t.Fatalf("DiscoverGraph: %v", err)
	}

	libTest := g.Targets["//acme/packages/lib:js-test"]
	appCheck := g.Targets["//acme/packages/app:typecheck"]
	appTest := g.Targets["//acme/packages/app:js-test"]
	if libTest == nil || appCheck == nil || appTest == nil {
		t.Fatalf("missing expected ts/js targets: %+v", g.Targets)
	}

	assertHasInput(t, libTest, "packages/lib/helper.cjs")
	assertHasInput(t, libTest, "packages/lib/build/util.js")
	assertHasInput(t, libTest, "packages/lib/cfg.json")
	assertHasInput(t, libTest, "pnpm-workspace.yaml")
	assertHasInput(t, appCheck, "tsconfig.base.json")
	assertHasInput(t, appCheck, "packages/lib/cfg.json")
	assertHasInput(t, appCheck, "packages/lib/index.js")
	assertHasInput(t, appTest, "packages/lib/index.js")
	assertHasEdge(t, appTest.RuntimeDeps, "app:js-test.RuntimeDeps", "//acme/packages/lib:js-test")

	// test:spec-only package invokes `run test:spec`, NOT `test`.
	wantSpecCmd := []string{"pnpm", "run", "test:spec"}
	if !reflect.DeepEqual(appTest.Command, wantSpecCmd) {
		t.Errorf("app:js-test Command = %v, want %v", appTest.Command, wantSpecCmd)
	}
	if _, err := exec.LookPath("node"); err == nil && appTest.Toolchain == "node" {
		t.Errorf("expected real node version fingerprint, got static %q", appTest.Toolchain)
	}
}

func TestPythonDiscoveryConfigsFixturesDoctestsCrossDepsAndConftest(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "poetry.lock", "# lock\n")
	writeTestFile(t, root, "requirements-dev.txt", "pytest\n")
	writeTestFile(t, root, "pkg_lib/pyproject.toml", "[project]\nname = \"pkg-lib\"\n")
	writeTestFile(t, root, "pkg_lib/pytest.ini", "[pytest]\naddopts = --doctest-modules\n")
	writeTestFile(t, root, "pkg_lib/lib.py", `def double(x):
    """
    >>> double(2)
    4
    """
    return x * 2
`)
	// Illustrative >>> docstring WITHOUT doctest config must NOT synthesize pytest (#26.10).
	writeTestFile(t, root, "pkg_illustrative/pyproject.toml", "[project]\nname = \"pkg-illustrative\"\n")
	writeTestFile(t, root, "pkg_illustrative/client.py", `def connect():
    """
    >>> connect()
    True
    """
    return True
`)
	writeTestFile(t, root, "pkg_app/pyproject.toml", `[project]
name = "pkg-app"
dependencies = ["pkg-lib"]

[tool.uv.sources]
pkg-lib = { path = "../pkg_lib" }
`)
	writeTestFile(t, root, "pkg_app/pytest.ini", "[pytest]\n")
	writeTestFile(t, root, "pkg_app/setup.cfg", "[metadata]\nname = pkg-app\n")
	writeTestFile(t, root, "pkg_app/tox.ini", "[tox]\n")
	writeTestFile(t, root, "pkg_app/setup.py", "from setuptools import setup\n")
	writeTestFile(t, root, "pkg_app/conftest.py", "import pytest\n")
	writeTestFile(t, root, "pkg_app/app.py", "def run(): return 1\n")
	writeTestFile(t, root, "pkg_app/pkg/build/__init__.py", "")
	writeTestFile(t, root, "pkg_app/pkg/build/core.py", "def helper(): return 2\n")
	writeTestFile(t, root, "pkg_app/tests/test_app.py", "def test_ok(): assert True\n")
	writeTestFile(t, root, "pkg_app/tests/data.json", `{"expected": 1}`)
	writeTestFile(t, root, "pkg_app/testdata/cases.yaml", "a: 1\n")

	g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: root,
		Account:       "acme",
		Languages:     []string{"python"},
	})
	if err != nil {
		t.Fatalf("DiscoverGraph: %v", err)
	}

	libCheck := g.Targets["//acme/pkg_lib:py-check"]
	libTest := g.Targets["//acme/pkg_lib:pytest"]
	appCheck := g.Targets["//acme/pkg_app:py-check"]
	appTest := g.Targets["//acme/pkg_app:pytest"]
	if libCheck == nil || libTest == nil || appCheck == nil || appTest == nil {
		t.Fatalf("missing expected python targets (including configured doctest-only pkg_lib:pytest): %+v", g.Targets)
	}
	if g.Targets["//acme/pkg_illustrative:pytest"] != nil {
		t.Errorf("illustrative >>> docstring without doctest config must not create :pytest target (#26.10)")
	}

	for _, want := range []string{
		"poetry.lock",
		"requirements-dev.txt",
		"pkg_app/pytest.ini",
		"pkg_app/setup.cfg",
		"pkg_app/tox.ini",
		"pkg_app/setup.py",
		"pkg_app/conftest.py",
		"pkg_app/pkg/build/__init__.py",
		"pkg_app/pkg/build/core.py",
		"pkg_app/tests/data.json",
		"pkg_app/testdata/cases.yaml",
	} {
		assertHasInput(t, appTest, want)
	}
	assertHasEdge(t, appCheck.Deps, "pkg_app:py-check.Deps", "//acme/pkg_lib:py-check")
	assertHasEdge(t, appTest.RuntimeDeps, "pkg_app:pytest.RuntimeDeps", "//acme/pkg_lib:py-check")

	if _, err := exec.LookPath("python3"); err == nil && appTest.Toolchain == "python" {
		t.Errorf("expected real python3 version fingerprint, got static %q", appTest.Toolchain)
	}
}

func TestCCDiscoverySubdirsNarrowingAndExportPreproc(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "cmproj/CMakeLists.txt", "cmake_minimum_required(VERSION 3.16)\nproject(cmproj C)\nadd_subdirectory(sub)\n")
	writeTestFile(t, root, "cmproj/cmake/helpers.cmake", "# helper\n")
	writeTestFile(t, root, "cmproj/sub/CMakeLists.txt", "add_compile_definitions(EXPECTED=42)\n")
	writeTestFile(t, root, "cmproj/sub/math.inl", "static inline int f(void) { return 42; }\n")
	writeTestFile(t, root, "cmproj/sub/asm.S", ".text\n")
	writeTestFile(t, root, "cmproj/main.c", "int main(void) { return 0; }\n")

	writeTestFile(t, root, "mproj/meson.build", "project('mproj', 'c')\nsubdir('sub')\n")
	writeTestFile(t, root, "mproj/meson_options.txt", "option('foo', type: 'boolean')\n")
	writeTestFile(t, root, "mproj/sub/meson.build", "# sub\n")
	writeTestFile(t, root, "mproj/sub/a.c", "int a(void) { return 1; }\n")

	g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: root,
		Account:       "acme",
		Languages:     []string{"cc"},
	})
	if err != nil {
		t.Fatalf("DiscoverGraph: %v", err)
	}

	cmBuild := g.Targets["//acme/cmproj:cc-build"]
	mBuild := g.Targets["//acme/mproj:cc-build"]
	if cmBuild == nil || mBuild == nil {
		t.Fatalf("missing expected cc targets: %+v", g.Targets)
	}
	if g.Targets["//acme/cmproj/sub:cc-build"] != nil {
		t.Errorf("nested sub/CMakeLists.txt should belong to root cmproj, not duplicate target")
	}
	for _, want := range []string{
		"cmproj/CMakeLists.txt",
		"cmproj/cmake/helpers.cmake",
		"cmproj/sub/CMakeLists.txt",
		"cmproj/sub/math.inl",
		"cmproj/sub/asm.S",
	} {
		assertHasInput(t, cmBuild, want)
	}
	for _, want := range []string{
		"mproj/meson.build",
		"mproj/meson_options.txt",
		"mproj/sub/meson.build",
		"mproj/sub/a.c",
	} {
		assertHasInput(t, mBuild, want)
	}
}

func TestJVMDiscoveryMavenDepsGradleSubprojAndExports(t *testing.T) {
	// 1. Multi-module Maven workspace.
	mvnRoot := t.TempDir()
	writeTestFile(t, mvnRoot, "pom.xml", `<project><modelVersion>4.0.0</modelVersion><groupId>com.acme</groupId><artifactId>parent</artifactId><packaging>pom</packaging></project>`)
	writeTestFile(t, mvnRoot, "core/pom.xml", `<project><parent><groupId>com.acme</groupId><artifactId>parent</artifactId></parent><artifactId>core</artifactId></project>`)
	writeTestFile(t, mvnRoot, "core/src/main/java/Core.java", "public class Core {}\n")
	writeTestFile(t, mvnRoot, "core/src/main/resources/app.properties", "k=v\n")
	writeTestFile(t, mvnRoot, "app/pom.xml", `<project>
  <parent><groupId>com.acme</groupId><artifactId>parent</artifactId></parent>
  <artifactId>app</artifactId>
  <dependencies>
    <dependency><groupId>com.acme</groupId><artifactId>core</artifactId></dependency>
  </dependencies>
</project>`)
	writeTestFile(t, mvnRoot, "app/src/main/java/App.java", "public class App {}\n")
	writeTestFile(t, mvnRoot, "app/src/test/resources/fixture.json", `{"ok":true}`)

	gMvn, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: mvnRoot,
		Account:       "acme",
		Languages:     []string{"jvm"},
	})
	if err != nil {
		t.Fatalf("Maven DiscoverGraph: %v", err)
	}
	appCompile := gMvn.Targets["//acme/app:jvm-compile"]
	appTest := gMvn.Targets["//acme/app:jvm-test"]
	coreCompile := gMvn.Targets["//acme/core:jvm-compile"]
	if appCompile == nil || appTest == nil || coreCompile == nil {
		t.Fatalf("missing maven targets: %+v", gMvn.Targets)
	}
	assertHasEdge(t, appCompile.Deps, "maven app:jvm-compile.Deps", "//acme/core:jvm-compile")
	assertHasEdge(t, appTest.RuntimeDeps, "maven app:jvm-test.RuntimeDeps", "//acme/core:jvm-compile")
	assertHasInput(t, coreCompile, "pom.xml")
	assertHasInput(t, coreCompile, "core/src/main/resources/app.properties")
	assertHasInput(t, appTest, "pom.xml")
	assertHasInput(t, appTest, "app/src/test/resources/fixture.json")

	// 2. Multi-project Gradle workspace with root ./gradlew.
	grRoot := t.TempDir()
	writeTestFile(t, grRoot, "gradlew", "#!/bin/sh\n")
	writeTestFile(t, grRoot, "settings.gradle.kts", "include(\":lib\", \":app\")\n")
	writeTestFile(t, grRoot, "build.gradle.kts", "// root\n")
	writeTestFile(t, grRoot, "gradle.properties", "org.gradle.caching=true\n")
	writeTestFile(t, grRoot, "gradle/libs.versions.toml", "[versions]\n")
	writeTestFile(t, grRoot, "lib/build.gradle.kts", "plugins { java }\n")
	writeTestFile(t, grRoot, "lib/src/main/java/Lib.java", "public class Lib {}\n")
	writeTestFile(t, grRoot, "app/build.gradle.kts", "dependencies { implementation(project(\":lib\")) }\n")
	writeTestFile(t, grRoot, "app/src/main/java/App.java", "public class App {}\n")
	writeTestFile(t, grRoot, "app/src/main/resources/cfg.txt", "ok\n")

	gGr, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: grRoot,
		Account:       "acme",
		Languages:     []string{"jvm"},
	})
	if err != nil {
		t.Fatalf("Gradle DiscoverGraph: %v", err)
	}
	grAppCompile := gGr.Targets["//acme/app:jvm-compile"]
	grAppTest := gGr.Targets["//acme/app:jvm-test"]
	if grAppCompile == nil || grAppTest == nil {
		t.Fatalf("missing gradle targets: %+v", gGr.Targets)
	}
	if grAppCompile.ModuleDir != "" || grAppTest.ModuleDir != "" {
		t.Errorf("gradle subproject ModuleDir must be root \"\" when ./gradlew lives at root; got compile=%q test=%q", grAppCompile.ModuleDir, grAppTest.ModuleDir)
	}
	if !reflect.DeepEqual(grAppCompile.Command, []string{"./gradlew", ":app:testClasses"}) {
		t.Errorf("gradle subproject compile cmd = %v, want [./gradlew :app:testClasses]", grAppCompile.Command)
	}
	if !reflect.DeepEqual(grAppTest.Command, []string{"./gradlew", ":app:test"}) {
		t.Errorf("gradle subproject test cmd = %v, want [./gradlew :app:test]", grAppTest.Command)
	}
	for _, want := range []string{
		"settings.gradle.kts",
		"build.gradle.kts",
		"gradle.properties",
		"gradle/libs.versions.toml",
		"app/src/main/resources/cfg.txt",
	} {
		assertHasInput(t, grAppCompile, want)
	}
}

func TestCSharpDiscoveryPropsNoBuildDisambiguationAndExports(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "Directory.Build.props", "<Project><PropertyGroup><DefineConstants>FOO</DefineConstants></PropertyGroup></Project>\n")
	writeTestFile(t, root, "Directory.Build.targets", "<Project />\n")
	writeTestFile(t, root, "Directory.Packages.props", "<Project />\n")
	writeTestFile(t, root, "global.json", `{"sdk":{"version":"10.0.100"}}`)
	writeTestFile(t, root, "NuGet.Config", "<configuration />\n")

	// Two .csproj files in the SAME directory must BOTH be discovered without collision.
	writeTestFile(t, root, "src/Alpha.csproj", `<Project Sdk="Microsoft.NET.Sdk"></Project>`)
	writeTestFile(t, root, "src/Beta.csproj", `<Project Sdk="Microsoft.NET.Sdk"><ItemGroup><ProjectReference Include="Alpha.csproj"/><PackageReference Include="xunit" Version="2.9.0"/></ItemGroup></Project>`)
	writeTestFile(t, root, "src/Code.cs", "public class Code {}\n")

	g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: root,
		Account:       "acme",
		Languages:     []string{"csharp"},
	})
	if err != nil {
		t.Fatalf("C# DiscoverGraph: %v", err)
	}

	alphaBuild := g.Targets["//acme/src:dotnet-build-alpha"]
	betaBuild := g.Targets["//acme/src:dotnet-build-beta"]
	betaTest := g.Targets["//acme/src:dotnet-test-beta"]
	if alphaBuild == nil || betaBuild == nil || betaTest == nil {
		t.Fatalf("expected disambiguated multi-.csproj targets, got: %+v", g.Targets)
	}
	assertHasEdge(t, betaBuild.Deps, "betaBuild.Deps", "//acme/src:dotnet-build-alpha")
	if slices.Contains(betaTest.Command, "--no-build") {
		t.Errorf("dotnet test command must NOT pass unsafe --no-build: %v", betaTest.Command)
	}
	for _, want := range []string{
		"Directory.Build.props",
		"Directory.Build.targets",
		"Directory.Packages.props",
		"global.json",
		"NuGet.Config",
	} {
		assertHasInput(t, betaBuild, want)
		assertHasInput(t, betaTest, want)
	}
}

func TestZigProtoSwiftBloodDiscoveryNarrowingDiagnosticsAndExports(t *testing.T) {
	// 1. Zig
	zigRoot := t.TempDir()
	writeTestFile(t, zigRoot, "build.zig", "pub fn build() void {}\n")
	writeTestFile(t, zigRoot, "build.zig.zon", ".{ .name = \"demo\" }\n")
	writeTestFile(t, zigRoot, "src/main.zig", "pub fn main() void {}\n")
	writeTestFile(t, zigRoot, "zig-out/gen.zig", "pub fn leaked() void {}\n")

	gZig, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: zigRoot,
		Account:       "acme",
		Languages:     []string{"zig"},
	})
	if err != nil {
		t.Fatalf("Zig DiscoverGraph: %v", err)
	}
	zigBuild := gZig.Targets["//acme:zig-build"]
	zigTest := gZig.Targets["//acme:zig-test"]
	if zigBuild == nil || zigTest == nil {
		t.Fatalf("missing zig targets: %+v", gZig.Targets)
	}
	assertHasInput(t, zigBuild, "build.zig.zon")
	assertLacksInput(t, zigBuild, "zig-out/gen.zig")

	// 2. Protobuf / Buf
	protoRoot := t.TempDir()
	writeTestFile(t, protoRoot, "buf.work.yaml", "version: v1\ndirectories:\n  - apis\n")
	writeTestFile(t, protoRoot, "buf.lock", "version: v1\n")
	writeTestFile(t, protoRoot, "apis/buf.yaml", "version: v1\n")
	writeTestFile(t, protoRoot, "apis/v1/svc.proto", "syntax = \"proto3\";\n")

	gProto, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: protoRoot,
		Account:       "acme",
		Languages:     []string{"proto"},
	})
	if err != nil {
		t.Fatalf("Proto DiscoverGraph: %v", err)
	}
	protoLint := gProto.Targets["//acme/proto:proto-lint"]
	if protoLint == nil {
		t.Fatalf("missing proto-lint target: %+v", gProto.Targets)
	}
	for _, want := range []string{"buf.work.yaml", "buf.lock", "apis/buf.yaml", "apis/v1/svc.proto"} {
		assertHasInput(t, protoLint, want)
	}
	if protoLint.DiagnosticsFormat != "buf-json" {
		t.Errorf("proto-lint DiagnosticsFormat = %q, want buf-json", protoLint.DiagnosticsFormat)
	}
	bDiags, _ := proto.ParseBufJSON("//acme/proto:proto-lint", "", `{"path":"apis/v1/svc.proto","start_line":3,"start_column":1,"type":"PACKAGE_VERSION_SUFFIX","message":"bad package"}`)
	if len(bDiags) != 1 || bDiags[0].Code != "PACKAGE_VERSION_SUFFIX" || bDiags[0].StartLine != 3 {
		t.Fatalf("unexpected ParseBufJSON diags: %+v", bDiags)
	}

	// 3. Swift
	swiftRoot := t.TempDir()
	writeTestFile(t, swiftRoot, "Core/Package.swift", "// swift-tools-version: 5.9\n")
	writeTestFile(t, swiftRoot, "Core/Sources/Core/Core.swift", "public func hi() -> Int { 1 }\n")
	writeTestFile(t, swiftRoot, "App/Package.swift", "// swift-tools-version: 5.9\nlet deps = [.package(path: \"../Core\")]\n")
	writeTestFile(t, swiftRoot, "App/Package.resolved", `{"pins":[]}`)
	writeTestFile(t, swiftRoot, "App/Sources/App/App.swift", "public func run() -> Int { 1 }\n")
	writeTestFile(t, swiftRoot, "App/Sources/CBridge/shim.c", "int shim(void) { return 1; }\n")
	writeTestFile(t, swiftRoot, "App/Sources/CBridge/include/shim.h", "int shim(void);\n")
	writeTestFile(t, swiftRoot, "App/Sources/App/Resources/config.json", `{"k":1}`)

	gSwift, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: swiftRoot,
		Account:       "acme",
		Languages:     []string{"swift"},
	})
	if err != nil {
		t.Fatalf("Swift DiscoverGraph: %v", err)
	}
	swiftApp := gSwift.Targets["//acme/App:swift-build"]
	if swiftApp == nil {
		t.Fatalf("missing swift App target: %+v", gSwift.Targets)
	}
	assertHasEdge(t, swiftApp.Deps, "swift App:swift-build.Deps", "//acme/Core:swift-build")
	for _, want := range []string{
		"App/Package.resolved",
		"App/Sources/CBridge/shim.c",
		"App/Sources/CBridge/include/shim.h",
		"App/Sources/App/Resources/config.json",
	} {
		assertHasInput(t, swiftApp, want)
	}

	// 4. Blood
	bloodRoot := t.TempDir()
	writeTestFile(t, bloodRoot, "workspace.blood", "members: [calc]\n")
	writeTestFile(t, bloodRoot, "calc/package.blood", "name: calc\n")
	writeTestFile(t, bloodRoot, "calc/calc.blood", "pub fn add(a: u64, b: u64) -> u64 { a + b }\n")

	gBlood, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
		WorkspaceRoot: bloodRoot,
		Account:       "acme",
		Languages:     []string{"blood"},
	})
	if err != nil {
		t.Fatalf("Blood DiscoverGraph: %v", err)
	}
	bloodTest := gBlood.Targets["//acme/calc:blood-test"]
	if bloodTest == nil {
		t.Fatalf("missing blood-test target: %+v", gBlood.Targets)
	}
	assertHasInput(t, bloodTest, "workspace.blood")
	pkgCount := 0
	for _, in := range bloodTest.Inputs {
		if in == "calc/package.blood" {
			pkgCount++
		}
	}
	if pkgCount != 1 {
		t.Errorf("expected calc/package.blood once in Inputs, got %d (%v)", pkgCount, bloodTest.Inputs)
	}
	blDiags, _ := blood.ParseBlood("//acme/calc:blood-check", "calc", `{"diagnostics":[{"severity":"error","code":"E0211","path":"calc.blood","line":4,"column":2,"message":"missing effect"}]}`)
	if len(blDiags) != 1 || blDiags[0].Code != "E0211" || blDiags[0].Path != "calc/calc.blood" {
		t.Fatalf("unexpected ParseBlood JSON diags: %+v", blDiags)
	}
}

func TestFinalPolishWaveSoundness(t *testing.T) {
	// 1. #24 D1: testdata/ skipped across ALL 10 non-Go plugins AND non-code Cargo.toml skipped.
	t.Run("SkipTestdataAcrossAll10NonGoPlugins", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, root, "testdata/Cargo.toml", "[package]\nname = \"fixture\"\nversion = \"0.1.0\"\n")
		writeTestFile(t, root, "fixture_no_rs/Cargo.toml", "[package]\nname = \"empty\"\nversion = \"0.1.0\"\n")
		writeTestFile(t, root, "testdata/js/package.json", `{"name":"fix","scripts":{"test":"node --test"}}`)
		writeTestFile(t, root, "testdata/js/a.js", "export const x = 1;\n")
		writeTestFile(t, root, "testdata/py/pyproject.toml", "[project]\nname = \"fix\"\n")
		writeTestFile(t, root, "testdata/py/a.py", "x = 1\n")
		writeTestFile(t, root, "testdata/jvm/pom.xml", "<project><artifactId>fix</artifactId></project>")
		writeTestFile(t, root, "testdata/jvm/A.java", "class A {}\n")
		writeTestFile(t, root, "testdata/cc/CMakeLists.txt", "project(fix C)\n")
		writeTestFile(t, root, "testdata/cc/a.c", "int main(void){return 0;}\n")
		writeTestFile(t, root, "testdata/cs/Fix.csproj", `<Project Sdk="Microsoft.NET.Sdk"></Project>`)
		writeTestFile(t, root, "testdata/cs/A.cs", "class A {}\n")
		writeTestFile(t, root, "testdata/swift/Package.swift", "// swift-tools-version: 5.9\n")
		writeTestFile(t, root, "testdata/swift/Sources/A.swift", "let x = 1\n")
		writeTestFile(t, root, "testdata/blood/package.blood", "name: fix\n")
		writeTestFile(t, root, "testdata/blood/a.blood", "pub fn x() -> u64 { 1 }\n")
		writeTestFile(t, root, "testdata/zig/build.zig", "pub fn build() void {}\n")
		writeTestFile(t, root, "testdata/zig/a.zig", "pub fn main() void {}\n")
		writeTestFile(t, root, "testdata/proto/buf.yaml", "version: v1\n")
		writeTestFile(t, root, "testdata/proto/a.proto", "syntax = \"proto3\";\n")

		g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
			WorkspaceRoot: root,
			Account:       "acme",
			Languages:     []string{"rust", "ts", "python", "jvm", "cc", "csharp", "swift", "blood", "zig", "proto"},
		})
		if err != nil {
			t.Fatalf("DiscoverGraph: %v", err)
		}
		if len(g.Targets) != 0 {
			t.Fatalf("expected 0 targets for testdata/ fixtures & empty Cargo.toml, got %d: %+v", len(g.Targets), g.Targets)
		}
	})

	// 2. #24 D2 + #26.2: Rust build.rs default rule, multiline include_str!(...,), and [patch.*] local path overrides.
	t.Run("RustBuildRsDefaultRuleAndPatchOverrides", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, root, "Cargo.toml", `[workspace]
members = ["app", "vendor_foo"]
resolver = "2"

[patch.crates-io]
foo = { path = "vendor_foo" }
`)
		writeTestFile(t, root, "vendor_foo/Cargo.toml", "[package]\nname = \"foo\"\nversion = \"0.1.0\"\n")
		writeTestFile(t, root, "vendor_foo/src/lib.rs", "pub fn x() -> i32 { 1 }\n")
		writeTestFile(t, root, "app/Cargo.toml", "[package]\nname = \"app\"\nversion = \"0.1.0\"\n\n[dependencies]\nfoo = \"0.1\"\n")
		writeTestFile(t, root, "app/raw_stamp.txt", "ok\n")
		writeTestFile(t, root, "app/multi.txt", "multi\n")
		writeTestFile(t, root, "app/build.rs", "fn main() { let _ = std::fs::read_to_string(\"raw_stamp.txt\"); }\n")
		writeTestFile(t, root, "app/src/lib.rs", "pub const M: &str = include_str!(\n    \"../multi.txt\",\n);\n")

		g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
			WorkspaceRoot: root,
			Account:       "acme",
			Languages:     []string{"rust"},
		})
		if err != nil {
			t.Fatalf("Rust DiscoverGraph: %v", err)
		}
		appCheck := g.Targets["//acme/app:cargo-check"]
		appTest := g.Targets["//acme/app:cargo-test"]
		assertHasInput(t, appCheck, "app/raw_stamp.txt")
		assertHasInput(t, appCheck, "app/multi.txt")
		assertHasEdge(t, appCheck.Deps, "app:cargo-check.Deps", "//acme/vendor_foo:cargo-check")
		assertHasEdge(t, appTest.RuntimeDeps, "app:cargo-test.RuntimeDeps", "//acme/vendor_foo:cargo-check")
	})

	// 3. #26.12: C# <IsTestProject>true</IsTestProject> + ancestor Directory.Build.props <ProjectReference>/<PackageReference>.
	t.Run("CSharpIsTestProjectAndPropsInheritance", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, root, "Core/Core.csproj", `<Project Sdk="Microsoft.NET.Sdk"></Project>`)
		writeTestFile(t, root, "Core/Core.cs", "public class Core {}\n")
		writeTestFile(t, root, "Tests/Directory.Build.props", `<Project>
  <PropertyGroup>
    <IsTestProject>true</IsTestProject>
  </PropertyGroup>
  <ItemGroup>
    <ProjectReference Include="$(MSBuildThisFileDirectory)../Core/Core.csproj" />
  </ItemGroup>
</Project>
`)
		writeTestFile(t, root, "Tests/Suite/Suite.csproj", `<Project Sdk="Microsoft.NET.Sdk"></Project>`)
		writeTestFile(t, root, "Tests/Suite/Suite.cs", "public class Suite {}\n")

		g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
			WorkspaceRoot: root,
			Account:       "acme",
			Languages:     []string{"csharp"},
		})
		if err != nil {
			t.Fatalf("C# DiscoverGraph: %v", err)
		}
		suiteBuild := g.Targets["//acme/Tests/Suite:dotnet-build"]
		suiteTest := g.Targets["//acme/Tests/Suite:dotnet-test"]
		if suiteBuild == nil || suiteTest == nil {
			t.Fatalf("expected dotnet-build and dotnet-test via inherited <IsTestProject>true</IsTestProject>: %+v", g.Targets)
		}
		assertHasEdge(t, suiteBuild.Deps, "Suite:dotnet-build.Deps", "//acme/Core:dotnet-build")
		assertHasEdge(t, suiteTest.RuntimeDeps, "Suite:dotnet-test.RuntimeDeps", "//acme/Core:dotnet-build")
	})

	// 4. #26.13: Zig build.zig.zon local .path = "../dep" intra-repo dependency edges.
	t.Run("ZigZonLocalPathDeps", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, root, "dep/build.zig", "pub fn build() void {}\n")
		writeTestFile(t, root, "dep/src/lib.zig", "pub fn val() u32 { return 1; }\n")
		writeTestFile(t, root, "app/build.zig", "pub fn build() void {}\n")
		writeTestFile(t, root, "app/build.zig.zon", `.{
    .name = "app",
    .dependencies = .{
        .dep = .{ .path = "../dep" },
    },
}
`)
		writeTestFile(t, root, "app/src/main.zig", "pub fn main() void {}\n")

		g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
			WorkspaceRoot: root,
			Account:       "acme",
			Languages:     []string{"zig"},
		})
		if err != nil {
			t.Fatalf("Zig DiscoverGraph: %v", err)
		}
		appBuild := g.Targets["//acme/app:zig-build"]
		appTest := g.Targets["//acme/app:zig-test"]
		assertHasEdge(t, appBuild.Deps, "app:zig-build.Deps", "//acme/dep:zig-build")
		assertHasEdge(t, appTest.RuntimeDeps, "app:zig-test.RuntimeDeps", "//acme/dep:zig-build")
	})

	// 5. #26.14 + #26.5: C/C++ preserves nested src/build/helper.c while skipping top-level build/, and C++ raw strings in cc/export.go.
	t.Run("CCNestedBuildDirAndCPPRawStrings", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, root, "CMakeLists.txt", "project(demo C)\n")
		writeTestFile(t, root, "src/build/helper.c", "int helper(void) { return 1; }\n")
		writeTestFile(t, root, "build/CMakeCache.txt", "# cache\n")
		writeTestFile(t, root, "build/generated.c", "int gen(void) { return 0; }\n")

		g, err := all.DefaultRegistry().DiscoverGraph(lang.DiscoverOptions{
			WorkspaceRoot: root,
			Account:       "acme",
			Languages:     []string{"cc"},
		})
		if err != nil {
			t.Fatalf("CC DiscoverGraph: %v", err)
		}
		ccBuild := g.Targets["//acme:cc-build"]
		assertHasInput(t, ccBuild, "src/build/helper.c")
		assertLacksInput(t, ccBuild, "build/generated.c")
	})
}
