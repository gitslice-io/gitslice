package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

// ===========================================================================
// Starlark / Bazel / Buck tests
// ===========================================================================

func TestTryAutoMergeStarlarkLoadsAndTargets(t *testing.T) {
	base := `load("@rules_go//go:def.bzl", "go_library")

package(default_visibility = ["//visibility:public"])

go_library(
    name = "core",
    srcs = [
        "alpha.go",
        "beta.go",
    ],
    deps = [
        "//pkg/a",
    ],
)
`
	ours := `load("@rules_go//go:def.bzl", "go_library", "go_test")
load("@rules_proto//proto:defs.bzl", "proto_library")

package(default_visibility = ["//visibility:public"])

go_library(
    name = "core",
    srcs = [
        "alpha.go",
        "beta.go",
        "gamma.go",
    ],
    deps = [
        "//pkg/a",
        "//pkg/ours",
    ],
)

go_test(
    name = "core_test",
    srcs = ["core_test.go"],
    embed = [":core"],
)
`
	theirs := `load("@rules_go//go:def.bzl", "go_binary", "go_library")
load("@gazelle//:def.bzl", "gazelle")

package(default_visibility = ["//visibility:public"])

go_library(
    name = "core",
    srcs = [
        "alpha.go",
        "beta.go",
        "delta.go",
    ],
    deps = [
        "//pkg/a",
        "//pkg/theirs",
    ],
)

go_binary(
    name = "app",
    embed = [":core"],
)
`
	for _, p := range []string{"BUILD", "pkg/BUILD.bazel", "WORKSPACE", "WORKSPACE.bazel", "BUCK", "PACKAGE", "defs.bzl", "tool.bxl", "MODULE.bazel", "rules.star", "cfg.sky"} {
		got, ok := TryAutoMerge(p, []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("%s: expected clean Starlark auto-merge", p)
		}
		out := string(got)
		for _, want := range []string{
			`"go_binary"`, `"go_library"`, `"go_test"`,
			`@gazelle//:def.bzl`, `@rules_proto//proto:defs.bzl`,
			`"alpha.go"`, `"beta.go"`, `"delta.go"`, `"gamma.go"`,
			`"//pkg/a"`, `"//pkg/ours"`, `"//pkg/theirs"`,
			`name = "core"`, `name = "core_test"`, `name = "app"`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: merged output missing %q:\n%s", p, want, out)
			}
		}
		// Verify sorted srcs preserved alphabetical order.
		if strings.Index(out, `"delta.go"`) > strings.Index(out, `"gamma.go"`) {
			t.Errorf("%s: expected sorted srcs order (delta.go before gamma.go):\n%s", p, out)
		}
		// Idempotency check.
		idem, ok := TryAutoMerge(p, []byte(ours), got, got)
		if !ok || string(idem) != out {
			t.Fatalf("%s: merge not idempotent: ok=%v", p, ok)
		}
	}
}

func TestTryAutoMergeStarlarkDistinctDefsAndAliases(t *testing.T) {
	base := `"""Build helpers."""

load("//tools:base.bzl", "base_rule")

def helper_a(x):
    return x + 1
`
	ours := `"""Build helpers."""

load("//tools:base.bzl", "base_rule", my_alias = "extra_rule")

def helper_a(x):
    return x + 1

def helper_ours(x):
    return x * 2
`
	theirs := `"""Build helpers."""

load("//tools:base.bzl", "base_rule", "other_rule")

def helper_a(x):
    return x + 1

def helper_theirs(x):
    return x - 1
`
	got, ok := TryAutoMerge("tools/helpers.bzl", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected clean merge of distinct Starlark defs and load aliases")
	}
	out := string(got)
	for _, want := range []string{
		`"""Build helpers."""`,
		`"base_rule"`, `"other_rule"`, `my_alias = "extra_rule"`,
		"def helper_a(x):", "def helper_ours(x):", "def helper_theirs(x):",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// Positional args must precede keyword alias args in load(...).
	if strings.Index(out, `"other_rule"`) > strings.Index(out, `my_alias = "extra_rule"`) {
		t.Errorf("positional load arg must precede alias arg:\n%s", out)
	}
}

func TestTryAutoMergeStarlarkFailSafeCases(t *testing.T) {
	t.Run("conflicting scalar attribute on same target", func(t *testing.T) {
		base := "go_library(\n    name = \"core\",\n    importpath = \"example.com/a\",\n)\n"
		ours := "go_library(\n    name = \"core\",\n    importpath = \"example.com/ours\",\n)\n"
		theirs := "go_library(\n    name = \"core\",\n    importpath = \"example.com/theirs\",\n)\n"
		if got, ok := TryAutoMerge("BUILD.bazel", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on conflicting attribute, got:\n%s", got)
		}
	})

	t.Run("same def edited on both sides", func(t *testing.T) {
		base := "def f(x):\n    return x\n"
		ours := "def f(x):\n    return x + 1\n"
		theirs := "def f(x):\n    return x + 2\n"
		if got, ok := TryAutoMerge("rules.bzl", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same def edit, got:\n%s", got)
		}
	})

	t.Run("duplicate target name in input", func(t *testing.T) {
		base := "go_library(\n    name = \"dup\",\n)\n"
		ours := "go_library(\n    name = \"dup\",\n)\n\ngo_library(\n    name = \"dup\",\n)\n"
		theirs := "go_library(\n    name = \"dup\",\n)\n\ngo_library(\n    name = \"other\",\n)\n"
		if got, ok := TryAutoMerge("BUILD.bazel", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on duplicate target name, got:\n%s", got)
		}
	})

	t.Run("conflicting load local symbol across modules", func(t *testing.T) {
		base := "load(\"//a:a.bzl\", \"sym\")\n"
		ours := "load(\"//a:a.bzl\", \"sym\")\nload(\"//b:b.bzl\", \"clash\")\n"
		theirs := "load(\"//a:a.bzl\", \"sym\")\nload(\"//c:c.bzl\", \"clash\")\n"
		if got, ok := TryAutoMerge("BUILD.bazel", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on load symbol collision, got:\n%s", got)
		}
	})

	t.Run("non-string-list expression edited on both sides", func(t *testing.T) {
		base := "go_library(\n    name = \"core\",\n    srcs = glob([\"*.go\"]),\n)\n"
		ours := "go_library(\n    name = \"core\",\n    srcs = glob([\"*.go\"], exclude = [\"a.go\"]),\n)\n"
		theirs := "go_library(\n    name = \"core\",\n    srcs = glob([\"*.go\"], exclude = [\"b.go\"]),\n)\n"
		if got, ok := TryAutoMerge("BUILD.bazel", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on glob() edit, got:\n%s", got)
		}
	})

	t.Run("syntax error unbalanced paren", func(t *testing.T) {
		base := "go_library(name = \"a\")\n"
		ours := "go_library(name = \"a\"\n"
		theirs := "go_library(name = \"a\")\ngo_library(name = \"b\")\n"
		if got, ok := TryAutoMerge("BUILD", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on syntax error, got:\n%s", got)
		}
	})

	t.Run("post-line-merge validation catches distant duplicate Bazel target name", func(t *testing.T) {
		base := "go_library(\n    name = \"a\",\n)\n\ngo_library(\n    name = \"b\",\n)\n\ngo_library(\n    name = \"c\",\n)\n"
		ours := "go_library(\n    name = \"dup\",\n)\n\ngo_library(\n    name = \"a\",\n)\n\ngo_library(\n    name = \"b\",\n)\n\ngo_library(\n    name = \"c\",\n)\n"
		theirs := "go_library(\n    name = \"a\",\n)\n\ngo_library(\n    name = \"b\",\n)\n\ngo_library(\n    name = \"c\",\n)\n\ngo_library(\n    name = \"dup\",\n)\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge for test setup, got %d hunks", len(hunks))
		}
		if reason, valid := ValidateMerged("BUILD.bazel", []byte(base), []byte(ours), []byte(theirs), merged); valid {
			t.Fatalf("expected ValidateMerged to reject duplicate Bazel target name, merged:\n%s", merged)
		} else if !strings.Contains(reason, "duplicate target") {
			t.Errorf("unexpected reason: %q", reason)
		}
	})
}

// ===========================================================================
// GNU Make tests
// ===========================================================================

func TestTryAutoMergeMakeVariablesTargetsAndPhony(t *testing.T) {
	base := `# Project Makefile

GO ?= go
LDFLAGS := -s \
	-w

.PHONY: build test

# Build binary
build:
	$(GO) build -ldflags "$(LDFLAGS)" ./cmd/app

test:
	$(GO) test ./...
`
	ours := `# Project Makefile

GO ?= go
LDFLAGS := -s \
	-w
LINT_FLAGS := --fast

.PHONY: build test lint

# Build binary
build:
	$(GO) build -ldflags "$(LDFLAGS)" ./cmd/app

test:
	$(GO) test ./...

# Run linter
lint:
	golangci-lint run $(LINT_FLAGS)
`
	theirs := `# Project Makefile

GO ?= go
LDFLAGS := -s \
	-w
FMT_CMD ?= gofmt

.PHONY: build test fmt

# Build binary
build:
	$(GO) build -ldflags "$(LDFLAGS)" ./cmd/app

test:
	$(GO) test ./...

fmt:
	$(FMT_CMD) -w .
`
	for _, p := range []string{"Makefile", "GNUmakefile", "mk/rules.mk"} {
		got, ok := TryAutoMerge(p, []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("%s: expected clean Makefile merge", p)
		}
		out := string(got)
		for _, want := range []string{
			"# Project Makefile",
			"LDFLAGS := -s \\\n\t-w",
			"LINT_FLAGS := --fast",
			"FMT_CMD ?= gofmt",
			".PHONY: build test fmt lint",
			"# Run linter\nlint:\n\tgolangci-lint run $(LINT_FLAGS)",
			"fmt:\n\t$(FMT_CMD) -w .",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: missing %q in:\n%s", p, want, out)
			}
		}
		idem, ok := TryAutoMerge(p, []byte(ours), got, got)
		if !ok || string(idem) != out {
			t.Fatalf("%s: not idempotent", p)
		}
	}
}

func TestTryAutoMergeMakeFailSafeCases(t *testing.T) {
	t.Run("ifeq block modified on both sides", func(t *testing.T) {
		base := "ifeq ($(OS),Windows_NT)\nEXT := .exe\nendif\n"
		ours := "ifeq ($(OS),Windows_NT)\nEXT := .exe\nCC := clang\nendif\n"
		theirs := "ifeq ($(OS),Windows_NT)\nEXT := .exe\nCC := gcc\nendif\n"
		if got, ok := TryAutoMerge("Makefile", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on ifeq block edited on both sides, got:\n%s", got)
		}
	})

	t.Run("same variable modified differently", func(t *testing.T) {
		base := "CFLAGS := -O2\n"
		ours := "CFLAGS := -O3\n"
		theirs := "CFLAGS := -Os\n"
		if got, ok := TryAutoMerge("Makefile", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same variable, got:\n%s", got)
		}
	})

	t.Run("same target recipe edited on both sides", func(t *testing.T) {
		base := "build:\n\tgo build .\n"
		ours := "build:\n\tgo build -race .\n"
		theirs := "build:\n\tgo build -v .\n"
		if got, ok := TryAutoMerge("Makefile", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same target, got:\n%s", got)
		}
	})

	t.Run("duplicate targets in merged output rejected by ValidateMerged", func(t *testing.T) {
		base := "a:\n\techo a\n\nb:\n\techo b\n\nc:\n\techo c\n"
		ours := "dup:\n\techo 1\n\na:\n\techo a\n\nb:\n\techo b\n\nc:\n\techo c\n"
		theirs := "a:\n\techo a\n\nb:\n\techo b\n\nc:\n\techo c\n\ndup:\n\techo 2\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		if _, valid := ValidateMerged("Makefile", []byte(base), []byte(ours), []byte(theirs), merged); valid {
			t.Fatalf("expected ValidateMerged to reject duplicate Make target:\n%s", merged)
		}
	})

	t.Run("unclosed ifdef fails safe", func(t *testing.T) {
		base := "all:\n\techo hi\n"
		ours := "ifdef DEBUG\nCFLAGS := -g\nall:\n\techo hi\n"
		theirs := "all:\n\techo hi\n\nclean:\n\trm -rf out\n"
		if _, ok := TryAutoMerge("Makefile", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on unclosed ifdef")
		}
	})
}

// ===========================================================================
// CMake tests
// ===========================================================================

func TestTryAutoMergeCMakeBlocksAndTargets(t *testing.T) {
	base := `cmake_minimum_required(VERSION 3.20)
project(demo LANGUAGES CXX)

find_package(Threads REQUIRED)

include(GNUInstallDirs)

add_subdirectory(core)

function(setup_base tgt)
  target_compile_features(${tgt} PUBLIC cxx_std_20)
endfunction()

add_library(core_lib src/core.cpp)
target_link_libraries(core_lib PUBLIC Threads::Threads)
`
	ours := `cmake_minimum_required(VERSION 3.20)
project(demo LANGUAGES CXX)

find_package(Threads REQUIRED)
find_package(OpenSSL REQUIRED)

include(GNUInstallDirs)
include(CTest)

add_subdirectory(core)
add_subdirectory(net)

function(setup_base tgt)
  target_compile_features(${tgt} PUBLIC cxx_std_20)
endfunction()

macro(enable_warnings tgt)
  target_compile_options(${tgt} PRIVATE -Wall)
endmacro()

add_library(core_lib src/core.cpp)
target_link_libraries(core_lib PUBLIC Threads::Threads)

add_library(net_lib src/net.cpp)
target_link_libraries(net_lib PUBLIC OpenSSL::SSL)
`
	theirs := `cmake_minimum_required(VERSION 3.20)
project(demo LANGUAGES CXX)

find_package(Threads REQUIRED)
find_package(ZLIB REQUIRED)

include(GNUInstallDirs)
include(FetchContent)

add_subdirectory(core)
add_subdirectory(cli)

function(setup_base tgt)
  target_compile_features(${tgt} PUBLIC cxx_std_20)
endfunction()

function(setup_cli tgt)
  target_link_libraries(${tgt} PRIVATE core_lib)
endfunction()

add_library(core_lib src/core.cpp)
target_link_libraries(core_lib PUBLIC Threads::Threads)

add_executable(demo_cli src/main.cpp)
target_link_libraries(demo_cli PRIVATE core_lib ZLIB::ZLIB)
`
	for _, p := range []string{"CMakeLists.txt", "cmake/helpers.cmake"} {
		got, ok := TryAutoMerge(p, []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("%s: expected clean CMake merge", p)
		}
		out := string(got)
		for _, want := range []string{
			"find_package(Threads REQUIRED)",
			"find_package(OpenSSL REQUIRED)",
			"find_package(ZLIB REQUIRED)",
			"include(CTest)",
			"include(FetchContent)",
			"add_subdirectory(net)",
			"add_subdirectory(cli)",
			"macro(enable_warnings tgt)",
			"function(setup_cli tgt)",
			"add_library(net_lib src/net.cpp)",
			"add_executable(demo_cli src/main.cpp)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: missing %q in:\n%s", p, want, out)
			}
		}
		idem, ok := TryAutoMerge(p, []byte(ours), got, got)
		if !ok || string(idem) != out {
			t.Fatalf("%s: not idempotent", p)
		}
	}
}

func TestTryAutoMergeCMakeFailSafeCases(t *testing.T) {
	t.Run("if/endif modified on both sides", func(t *testing.T) {
		base := "if(BUILD_TESTS)\n  enable_testing()\nendif()\n"
		ours := "if(BUILD_TESTS)\n  enable_testing()\n  add_subdirectory(tests_a)\nendif()\n"
		theirs := "if(BUILD_TESTS)\n  enable_testing()\n  add_subdirectory(tests_b)\nendif()\n"
		if got, ok := TryAutoMerge("CMakeLists.txt", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on if/endif edited on both sides, got:\n%s", got)
		}
	})

	t.Run("duplicate target name on both sides", func(t *testing.T) {
		base := "project(demo)\n"
		ours := "project(demo)\nadd_library(shared a.cpp)\n"
		theirs := "project(demo)\nadd_executable(shared b.cpp)\n"
		if got, ok := TryAutoMerge("CMakeLists.txt", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on duplicate target name, got:\n%s", got)
		}
	})

	t.Run("conflicting find_package version", func(t *testing.T) {
		base := "find_package(Boost 1.80 REQUIRED)\n"
		ours := "find_package(Boost 1.82 REQUIRED)\n"
		theirs := "find_package(Boost 1.84 REQUIRED)\n"
		if got, ok := TryAutoMerge("CMakeLists.txt", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same find_package version, got:\n%s", got)
		}
	})

	t.Run("ValidateMerged rejects duplicate CMake function", func(t *testing.T) {
		base := "project(p)\n\nadd_library(a a.cpp)\n\nadd_library(b b.cpp)\n"
		ours := "function(helper)\nendfunction()\n\nproject(p)\n\nadd_library(a a.cpp)\n\nadd_library(b b.cpp)\n"
		theirs := "project(p)\n\nadd_library(a a.cpp)\n\nadd_library(b b.cpp)\n\nfunction(HELPER)\nendfunction()\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		if _, valid := ValidateMerged("CMakeLists.txt", []byte(base), []byte(ours), []byte(theirs), merged); valid {
			t.Fatalf("expected ValidateMerged to reject case-insensitive duplicate CMake function:\n%s", merged)
		}
	})
}

// ===========================================================================
// pip requirements tests
// ===========================================================================

func TestTryAutoMergePipRequirements(t *testing.T) {
	base := `# Base dependencies
--index-url https://pypi.org/simple

click==8.1.7
flask[async]==3.0.2 \
    --hash=sha256:aaaa
pytest==8.1.0
`
	ours := `# Base dependencies
--index-url https://pypi.org/simple

click==8.1.7
flask[async]==3.0.2 \
    --hash=sha256:aaaa
httpx>=0.27.0  # HTTP client
pytest==8.1.0
`
	theirs := `# Base dependencies
--index-url https://pypi.org/simple

click==8.1.7
flask[async]==3.0.2 \
    --hash=sha256:aaaa
pydantic>=2.6,<3.0
pytest==8.1.0
`
	for _, p := range []string{"requirements.txt", "requirements-dev.txt", "deploy/requirements_prod.txt"} {
		got, ok := TryAutoMerge(p, []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("%s: expected clean pip requirements merge", p)
		}
		out := string(got)
		for _, want := range []string{
			"# Base dependencies",
			"--index-url https://pypi.org/simple",
			"flask[async]==3.0.2 \\\n    --hash=sha256:aaaa",
			"httpx>=0.27.0  # HTTP client",
			"pydantic>=2.6,<3.0",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: missing %q in:\n%s", p, want, out)
			}
		}
		// Sorted order preserved.
		if strings.Index(out, "httpx") > strings.Index(out, "pydantic") {
			t.Errorf("%s: expected sorted order (httpx before pydantic):\n%s", p, out)
		}
		idem, ok := TryAutoMerge(p, []byte(ours), got, got)
		if !ok || string(idem) != out {
			t.Fatalf("%s: not idempotent", p)
		}
	}
}

func TestTryAutoMergePipRequirementsFailSafeCases(t *testing.T) {
	t.Run("PEP-503 normalized package name version conflict", func(t *testing.T) {
		base := "requests==2.31.0\n"
		ours := "requests==2.31.0\nfoo-bar==1.0.0\n"
		theirs := "requests==2.31.0\nFoo_Bar==2.0.0\n"
		if got, ok := TryAutoMerge("requirements.txt", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected PEP-503 normalized conflict for foo-bar vs Foo_Bar, got:\n%s", got)
		}
	})

	t.Run("PEP-503 dot vs dash version conflict", func(t *testing.T) {
		base := "zope.interface==6.0\n"
		ours := "zope-interface==6.1\n"
		theirs := "Zope_Interface==6.2\n"
		if got, ok := TryAutoMerge("requirements.txt", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on zope.interface version pins, got:\n%s", got)
		}
	})

	t.Run("conflicting -r/-c/--index-url flags", func(t *testing.T) {
		base := "-r base.txt\nclick==8.1.7\n"
		ours := "-r base.txt\n-c constraints-a.txt\nclick==8.1.7\n"
		theirs := "-r base.txt\n--index-url https://internal.example/simple\nclick==8.1.7\n"
		if got, ok := TryAutoMerge("requirements.txt", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on differing pip option flags, got:\n%s", got)
		}
	})

	t.Run("delete vs modify conflict", func(t *testing.T) {
		base := "click==8.1.7\npytest==8.0.0\n"
		ours := "click==8.1.7\n"
		theirs := "click==8.1.7\npytest==8.1.0\n"
		if got, ok := TryAutoMerge("requirements.txt", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on delete vs modify, got:\n%s", got)
		}
	})

	t.Run("ValidateMerged catches distant duplicate PEP-503 package pins", func(t *testing.T) {
		base := "alpha==1.0\nbeta==1.0\ngamma==1.0\n"
		ours := "Foo.Bar==1.0\nalpha==1.0\nbeta==1.0\ngamma==1.0\n"
		theirs := "alpha==1.0\nbeta==1.0\ngamma==1.0\nfoo_bar==2.0\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		if reason, valid := ValidateMerged("requirements.txt", []byte(base), []byte(ours), []byte(theirs), merged); valid {
			t.Fatalf("expected ValidateMerged to reject duplicate PEP-503 package pin:\n%s", merged)
		} else if !strings.Contains(reason, "foo-bar") {
			t.Errorf("expected normalized package name in reason, got %q", reason)
		}
	})

	t.Run("ValidateMerged does not false-positive on VCS URL or distinct env markers", func(t *testing.T) {
		base := "alpha==1.0\nbeta==1.0\ngamma==1.0\n"
		ours := "git+https://github.com/example/repo.git@v1\nalpha==1.0\nbeta==1.0\ngamma==1.0\n"
		theirs := "alpha==1.0\nbeta==1.0\ngamma==1.0\nrequests==2.31.0\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		if reason, valid := ValidateMerged("requirements.txt", []byte(base), []byte(ours), []byte(theirs), merged); !valid {
			t.Fatalf("ValidateMerged false-positived on valid VCS URL: %q", reason)
		}

		oursM := "foo==1.0; sys_platform == \"win32\"\nalpha==1.0\nbeta==1.0\ngamma==1.0\n"
		theirsM := "alpha==1.0\nbeta==1.0\ngamma==1.0\nfoo==2.0; sys_platform == \"linux\"\n"
		mergedM, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(oursM), []byte(theirsM), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		if reason, valid := ValidateMerged("requirements.txt", []byte(base), []byte(oursM), []byte(theirsM), mergedM); !valid {
			t.Fatalf("ValidateMerged false-positived on distinct env markers: %q", reason)
		}
	})
}

// ===========================================================================
// go.sum / go.work.sum tests
// ===========================================================================

func TestTryAutoMergeGoSumAndGoWorkSum(t *testing.T) {
	base := `example.com/a v1.0.0 h1:aaaa=
example.com/a v1.0.0/go.mod h1:bbbb=
example.com/old v0.1.0 h1:old1=
`
	ours := `example.com/a v1.0.0 h1:aaaa=
example.com/a v1.0.0/go.mod h1:bbbb=
example.com/c v1.2.0 h1:cccc=
example.com/c v1.2.0/go.mod h1:dddd=
`
	theirs := `example.com/a v1.0.0 h1:aaaa=
example.com/a v1.0.0/go.mod h1:bbbb=
example.com/b v1.1.0 h1:eeee=
example.com/b v1.1.0/go.mod h1:ffff=
example.com/old v0.1.0 h1:old1=
`
	want := `example.com/a v1.0.0 h1:aaaa=
example.com/a v1.0.0/go.mod h1:bbbb=
example.com/b v1.1.0 h1:eeee=
example.com/b v1.1.0/go.mod h1:ffff=
example.com/c v1.2.0 h1:cccc=
example.com/c v1.2.0/go.mod h1:dddd=
`
	for _, p := range []string{"go.sum", "sub/go.sum", "go.work.sum"} {
		got, ok := TryAutoMerge(p, []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("%s: expected clean go.sum merge", p)
		}
		if string(got) != want {
			t.Fatalf("%s: mismatch\ngot:\n%s\nwant:\n%s", p, got, want)
		}
		idem, ok := TryAutoMerge(p, []byte(ours), got, got)
		if !ok || string(idem) != want {
			t.Fatalf("%s: not idempotent", p)
		}
	}
}

func TestTryAutoMergeGoSumSecurityFailSafe(t *testing.T) {
	t.Run("different checksums for same newly added module version", func(t *testing.T) {
		base := "example.com/a v1.0.0 h1:aaaa=\n"
		ours := "example.com/a v1.0.0 h1:aaaa=\nexample.com/x v1.0.0 h1:hashOURS=\n"
		theirs := "example.com/a v1.0.0 h1:aaaa=\nexample.com/x v1.0.0 h1:hashTHEIRS=\n"
		if got, ok := TryAutoMerge("go.sum", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("SECURITY: must reject conflicting checksums, got:\n%s", got)
		}
	})

	t.Run("checksum mutated on one side for existing module version", func(t *testing.T) {
		base := "example.com/a v1.0.0 h1:aaaa=\n"
		ours := "example.com/a v1.0.0 h1:aaaa=\nexample.com/b v1.0.0 h1:bbbb=\n"
		theirs := "example.com/a v1.0.0 h1:TAMPERED=\nexample.com/c v1.0.0 h1:cccc=\n"
		if got, ok := TryAutoMerge("go.sum", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("SECURITY: must reject mismatched checksum across branches, got:\n%s", got)
		}
	})

	t.Run("malformed go.sum line fails safe", func(t *testing.T) {
		base := "example.com/a v1.0.0 h1:aaaa=\n"
		ours := "example.com/a v1.0.0 NOT_A_HASH\n"
		theirs := "example.com/a v1.0.0 h1:aaaa=\nexample.com/b v1.0.0 h1:bbbb=\n"
		if _, ok := TryAutoMerge("go.sum", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on malformed go.sum line")
		}
	})

	t.Run("ValidateMerged catches conflicting checksums after clean line merge", func(t *testing.T) {
		base := "example.com/a v1.0.0 h1:aaaa=\nexample.com/m v1.0.0 h1:mmmm=\nexample.com/z v1.0.0 h1:zzzz=\n"
		ours := "example.com/x v1.0.0 h1:hashONE=\nexample.com/a v1.0.0 h1:aaaa=\nexample.com/m v1.0.0 h1:mmmm=\nexample.com/z v1.0.0 h1:zzzz=\n"
		theirs := "example.com/a v1.0.0 h1:aaaa=\nexample.com/m v1.0.0 h1:mmmm=\nexample.com/z v1.0.0 h1:zzzz=\nexample.com/x v1.0.0 h1:hashTWO=\n"
		merged, hunks := diffutil.Merge3WithHunks([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs")
		if len(hunks) != 0 {
			t.Fatalf("expected clean line merge, got %d hunks", len(hunks))
		}
		for _, p := range []string{"go.sum", "go.work.sum"} {
			if reason, valid := ValidateMerged(p, []byte(base), []byte(ours), []byte(theirs), merged); valid {
				t.Fatalf("%s: expected ValidateMerged to catch conflicting checksum:\n%s", p, merged)
			} else if !strings.Contains(reason, "conflicting checksums") {
				t.Errorf("%s: unexpected reason: %q", p, reason)
			}
		}
	})
}
