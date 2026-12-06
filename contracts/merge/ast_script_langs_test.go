package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// 1. Ruby (.rb)
// ---------------------------------------------------------------------------

func TestTryAutoMergeRubyRequiresAndClassMethods(t *testing.T) {
	base := `# frozen_string_literal: true

require "json"
require_relative "base"

# class UserService < BaseService
class UserService < BaseService
  # Fetch user record.
  def fetch(id)
    return nil if id.nil?
    sql = <<~SQL
      SELECT * FROM users WHERE id = #{id}
    SQL
    { status: :end, sql: sql }
  end

  def active?
    @active && !@deleted
  end
end
`
	ours := `# frozen_string_literal: true

require "json"
require "logger"
require_relative "base"

# class UserService < BaseService
class UserService < BaseService
  # Fetch user record.
  def fetch(id)
    return nil if id.nil?
    sql = <<~SQL
      SELECT id, name FROM users WHERE id = #{id}
    SQL
    { status: :end, sql: sql }
  end

  def active?
    @active && !@deleted
  end

  def deactivate!
    @active = false unless @locked
  end
end
`
	theirs := `# frozen_string_literal: true

require "json"
require "time"
require_relative "base"

# class UserService < BaseService
class UserService < BaseService
  # Fetch user record.
  def fetch(id)
    return nil if id.nil?
    sql = <<~SQL
      SELECT * FROM users WHERE id = #{id}
    SQL
    { status: :end, sql: sql }
  end

  def active?
    @active && !@deleted
  end

  def reactivate! = (@active = true)
end
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Ruby requires & class methods")
	}
	got, ok := TryAutoMerge("/acme/rb/user_service.rb", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Ruby structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"# frozen_string_literal: true",
		`require "json"`,
		`require "logger"`,
		`require "time"`,
		`require_relative "base"`,
		"SELECT id, name FROM users",
		"def deactivate!",
		"def reactivate! = (@active = true)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Ruby missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeRubyNegativeCases(t *testing.T) {
	// 1. Same method body conflict -> fail safe.
	base := "class Foo\n  def bar\n    1\n  end\nend\n"
	ours := "class Foo\n  def bar\n    2\n  end\nend\n"
	theirs := "class Foo\n  def bar\n    3\n  end\nend\n"
	if _, ok := TryAutoMerge("foo.rb", []byte(base), []byte(ours), []byte(theirs)); ok {
		t.Fatal("expected Ruby same-method body conflict to fail safe")
	}

	// 2. Duplicate sibling method added on both sides -> fail safe.
	oursDup := "class Foo\n  def bar\n    1\n  end\n\n  def baz\n    2\n  end\nend\n"
	theirsDup := "class Foo\n  def bar\n    1\n  end\n\n  def baz\n    3\n  end\nend\n"
	if _, ok := TryAutoMerge("foo.rb", []byte(base), []byte(oursDup), []byte(theirsDup)); ok {
		t.Fatal("expected Ruby duplicate method name to fail safe")
	}

	// 3. Broken syntax (missing end) -> fail safe.
	broken := "class Foo\n  def bar\n    2\nend\n"
	if _, ok := TryAutoMerge("foo.rb", []byte(base), []byte(broken), []byte(theirs)); ok {
		t.Fatal("expected Ruby broken syntax to fail safe")
	}

	// 4. Visibility modifier hazard (one side adds bare `private` at bottom) -> fail safe.
	oursPriv := "class Foo\n  def bar\n    1\n  end\n\n  private\n\n  def helper_a\n    2\n  end\nend\n"
	theirsPub := "class Foo\n  def bar\n    1\n  end\n\n  def public_b\n    3\n  end\nend\n"
	if _, ok := TryAutoMerge("foo.rb", []byte(base), []byte(oursPriv), []byte(theirsPub)); ok {
		t.Fatal("expected Ruby bare private addition hazard to fail safe")
	}

	// 5. Post-line-merge distant duplicate method caught by ValidateMerged.
	baseDist := "class Foo\n  def a\n    1\n  end\n\n  def b\n    2\n  end\n\n  def c\n    3\n  end\nend\n"
	oDist := strings.Replace(baseDist, "  def a\n    1\n  end\n", "  def a\n    1\n  end\n\n  def dup_m\n    10\n  end\n", 1)
	tDist := strings.Replace(baseDist, "  def c\n    3\n  end\n", "  def c\n    3\n  end\n\n  def dup_m\n    20\n  end\n", 1)
	merged, clean := diffutil.Merge3([]byte(baseDist), []byte(oDist), []byte(tDist), "o", "t")
	if !clean {
		t.Fatal("expected distant Ruby edits to line-merge cleanly")
	}
	if _, valid := ValidateMerged("foo.rb", []byte(baseDist), []byte(oDist), []byte(tDist), merged); valid {
		t.Fatal("expected ValidateMerged to reject distant duplicate Ruby method")
	}
}

// ---------------------------------------------------------------------------
// 2. Elixir (.ex, .exs)
// ---------------------------------------------------------------------------

func TestTryAutoMergeElixirModuleDirectivesAndArityKeyedDefs(t *testing.T) {
	base := `defmodule Acme.Math do
  @moduledoc """
  Math helpers.
  """

  alias Acme.Types

  @doc "Add two values."
  def add(a, b) do
    a + b
  end

  def parse(x) when is_integer(x), do: {:ok, x}
  def parse(_), do: :error
end
`
	ours := `defmodule Acme.Math do
  @moduledoc """
  Math helpers.
  """

  alias Acme.Types
  import Enum, only: [map: 2]

  @doc "Add two values."
  def add(a, b) do
    a + b
  end

  def parse(x) when is_integer(x), do: {:ok, x}
  def parse(_), do: :error

  # Same name, different arity (parse/2 vs parse/1)
  def parse(x, default) do
    case parse(x) do
      {:ok, v} -> v
      :error -> default
    end
  end
end
`
	theirs := `defmodule Acme.Math do
  @moduledoc """
  Math helpers.
  """

  alias Acme.Types
  require Logger

  @doc "Add two values."
  def add(a, b) do
    a + b
  end

  def parse(x) when is_integer(x), do: {:ok, x}
  def parse(_), do: :error

  defp double(n) do
    f = fn x -> x * 2 end
    f.(n)
  end
end
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Elixir module edits")
	}
	got, ok := TryAutoMerge("/acme/lib/math.ex", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Elixir structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"alias Acme.Types",
		"import Enum, only: [map: 2]",
		"require Logger",
		"def parse(x, default) do",
		"defp double(n) do",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Elixir missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeElixirNegativeCases(t *testing.T) {
	base := "defmodule M do\n  def foo(x), do: x\nend\n"

	// 1. Same name/arity conflict on both sides -> fail safe.
	oDup := "defmodule M do\n  def foo(x), do: x\n\n  def bar(a, b), do: a + b\nend\n"
	tDup := "defmodule M do\n  def foo(x), do: x\n\n  def bar(a, b), do: a * b\nend\n"
	if _, ok := TryAutoMerge("m.ex", []byte(base), []byte(oDup), []byte(tDup)); ok {
		t.Fatal("expected Elixir duplicate bar/2 to fail safe")
	}

	// 2. Default arg arity collision (bar/1..2 vs bar/1) -> fail safe.
	oDef := "defmodule M do\n  def foo(x), do: x\n\n  def bar(a, b \\\\ 1), do: a + b\nend\n"
	tDef := "defmodule M do\n  def foo(x), do: x\n\n  def bar(a), do: a * 2\nend\n"
	if _, ok := TryAutoMerge("m.ex", []byte(base), []byte(oDef), []byte(tDef)); ok {
		t.Fatal("expected Elixir default-arg arity collision to fail safe")
	}

	// 3. Same body conflict -> fail safe.
	oBody := "defmodule M do\n  def foo(x), do: x + 1\nend\n"
	tBody := "defmodule M do\n  def foo(x), do: x + 2\nend\n"
	if _, ok := TryAutoMerge("m.ex", []byte(base), []byte(oBody), []byte(tBody)); ok {
		t.Fatal("expected Elixir same-body conflict to fail safe")
	}

	// 4. Broken syntax (missing end) -> fail safe.
	broken := "defmodule M do\n  def foo(x) do\n    x + 1\nend\n"
	if _, ok := TryAutoMerge("m.ex", []byte(base), []byte(broken), []byte(tBody)); ok {
		t.Fatal("expected Elixir broken syntax to fail safe")
	}
}

// ---------------------------------------------------------------------------
// 3. Lua (.lua)
// ---------------------------------------------------------------------------

func TestTryAutoMergeLuaRequiresAndFunctions(t *testing.T) {
	base := `--[[ Module header comment
     with multiple lines ]]
local json = require("cjson")

local M = {}

local function helper(x)
  local s = [[raw string with end keyword]]
  for i = 1, x do
    s = s .. tostring(i)
  end
  return s
end

function M.alpha(n)
  return helper(n)
end

return M
`
	ours := `--[[ Module header comment
     with multiple lines ]]
local json = require("cjson")
local http = require("socket.http")

local M = {}

local function helper(x)
  local s = [[raw string with end keyword]]
  for i = 1, x do
    s = s .. tostring(i)
  end
  return s
end

function M.alpha(n)
  return helper(n)
end

function M.beta(v)
  return json.encode(v)
end

return M
`
	theirs := `--[[ Module header comment
     with multiple lines ]]
local json = require("cjson")
local lfs = require("lfs")

local M = {}

local function helper(x)
  local s = [[raw string with end keyword]]
  for i = 1, x do
    s = s .. tostring(i)
  end
  return s
end

function M.alpha(n)
  return helper(n)
end

function M:gamma()
  local i = 0
  repeat
    i = i + 1
  until i >= 3
  return i
end

return M
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Lua edits")
	}
	got, ok := TryAutoMerge("/acme/lua/mod.lua", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Lua structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		`local http = require("socket.http")`,
		`local lfs = require("lfs")`,
		"function M.beta(v)",
		"function M:gamma()",
		"return M",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Lua missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeLuaNegativeCases(t *testing.T) {
	base := "local function a()\n  return 1\nend\n"
	// Duplicate function name
	oDup := base + "\nlocal function b()\n  return 2\nend\n"
	tDup := base + "\nlocal function b()\n  return 3\nend\n"
	if _, ok := TryAutoMerge("a.lua", []byte(base), []byte(oDup), []byte(tDup)); ok {
		t.Fatal("expected Lua duplicate function to fail safe")
	}
	// Same body conflict
	oBody := "local function a()\n  return 10\nend\n"
	tBody := "local function a()\n  return 20\nend\n"
	if _, ok := TryAutoMerge("a.lua", []byte(base), []byte(oBody), []byte(tBody)); ok {
		t.Fatal("expected Lua same-body conflict to fail safe")
	}
	// Broken syntax (missing end)
	broken := "local function a()\n  if true then\n    return 1\nend\n"
	if _, ok := TryAutoMerge("a.lua", []byte(base), []byte(broken), []byte(tBody)); ok {
		t.Fatal("expected Lua broken syntax to fail safe")
	}
}

// ---------------------------------------------------------------------------
// 4. Bash / Shell (.sh, .bash, PKGBUILD)
// ---------------------------------------------------------------------------

func TestTryAutoMergeBashFunctionsAndSourcesAndPKGBUILD(t *testing.T) {
	base := `#!/usr/bin/env bash
set -euo pipefail

source ./lib/common.sh

build() {
  case "${1:-all}" in
    fast) echo "fast" ;;
    *) echo "full" ;;
  esac
}

main "$@"
`
	ours := `#!/usr/bin/env bash
set -euo pipefail

source ./lib/common.sh
source ./lib/docker.sh

build() {
  case "${1:-all}" in
    fast) echo "fast" ;;
    *) echo "full" ;;
  esac
}

function deploy {
  echo "deploying ${#ARGS[@]}"
}

main "$@"
`
	theirs := `#!/usr/bin/env bash
set -euo pipefail

source ./lib/common.sh
. ./lib/metrics.sh

build() {
  case "${1:-all}" in
    fast) echo "fast" ;;
    *) echo "full" ;;
  esac
}

test_all() {
  echo done
  echo "testing"
}

main "$@"
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Bash edits")
	}
	got, ok := TryAutoMerge("/acme/scripts/release.sh", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Bash structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"#!/usr/bin/env bash",
		"set -euo pipefail",
		"source ./lib/docker.sh",
		". ./lib/metrics.sh",
		"function deploy {",
		"test_all() {",
		`main "$@"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Bash missing %q:\n%s", want, out)
		}
	}

	// PKGBUILD filename routing
	pkgBase := "pkgname=demo\npkgver=1.0\n\nbuild() {\n  make\n}\n"
	pkgOurs := "pkgname=demo\npkgver=1.0\n\nbuild() {\n  make\n}\n\ncheck() {\n  make test\n}\n"
	pkgTheirs := "pkgname=demo\npkgver=1.0\n\nbuild() {\n  make\n}\n\npackage() {\n  make install\n}\n"
	gotPkg, ok := TryAutoMerge("arch/PKGBUILD", []byte(pkgBase), []byte(pkgOurs), []byte(pkgTheirs))
	if !ok {
		t.Fatal("expected PKGBUILD structural auto-merge to succeed")
	}
	if !strings.Contains(string(gotPkg), "check()") || !strings.Contains(string(gotPkg), "package()") {
		t.Fatalf("merged PKGBUILD missing functions:\n%s", string(gotPkg))
	}
}

func TestTryAutoMergeBashNegativeImperativeAndHazards(t *testing.T) {
	// 1. Concurrent top-level imperative statement edits -> MUST fail safe!
	baseImp := "#!/usr/bin/env bash\nset -e\n\necho \"step 1\"\necho \"step 2\"\n"
	oursImp := "#!/usr/bin/env bash\nset -e\n\necho \"step 1a\"\necho \"step 2\"\n"
	theirsImp := "#!/usr/bin/env bash\nset -e\n\necho \"step 1b\"\necho \"step 2\"\n"
	if _, ok := TryAutoMerge("run.bash", []byte(baseImp), []byte(oursImp), []byte(theirsImp)); ok {
		t.Fatal("expected Bash concurrent imperative edits to fail safe")
	}

	// 2. Imperative statement changed alongside function addition -> MUST fail safe!
	baseMix := "#!/usr/bin/env bash\n\nfoo() {\n  echo foo\n}\n\nrun_now\n"
	oursMix := "#!/usr/bin/env bash\n\nfoo() {\n  echo foo\n}\n\nbar() {\n  echo bar\n}\n\nrun_now --fast\n"
	theirsMix := "#!/usr/bin/env bash\n\nfoo() {\n  echo foo\n}\n\nbaz() {\n  echo baz\n}\n\nrun_now\n"
	if _, ok := TryAutoMerge("run.sh", []byte(baseMix), []byte(oursMix), []byte(theirsMix)); ok {
		t.Fatal("expected Bash modified imperative statement to fail safe")
	}

	// 3. Duplicate function name -> fail safe.
	baseFn := "foo() {\n  echo 1\n}\n"
	oDup := baseFn + "\nbar() {\n  echo a\n}\n"
	tDup := baseFn + "\nbar() {\n  echo b\n}\n"
	if _, ok := TryAutoMerge("fn.sh", []byte(baseFn), []byte(oDup), []byte(tDup)); ok {
		t.Fatal("expected Bash duplicate function to fail safe")
	}

	// 4. Broken syntax (unclosed brace) -> fail safe.
	broken := "foo() {\n  echo 1\n"
	if _, ok := TryAutoMerge("fn.sh", []byte(baseFn), []byte(broken), []byte(tDup)); ok {
		t.Fatal("expected Bash broken syntax to fail safe")
	}
}

// ---------------------------------------------------------------------------
// 5. R (.R, .r, .Rprofile)
// ---------------------------------------------------------------------------

func TestTryAutoMergeRLibrariesAndFunctions(t *testing.T) {
	base := `library(stats)

compute_mean <- function(xs) {
  mean(xs, na.rm = TRUE)
}
`
	ours := `library(stats)
library(dplyr)

compute_mean <- function(xs) {
  mean(xs, na.rm = TRUE)
}

compute_median = function(xs) {
  median(xs, na.rm = TRUE)
}
`
	theirs := `library(stats)
require("ggplot2")

compute_mean <- function(xs) {
  mean(xs, na.rm = TRUE)
}

compute_sd <- function(xs) {
  sd(xs, na.rm = TRUE)
}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent R edits")
	}
	got, ok := TryAutoMerge("/acme/stats/analysis.R", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected R structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"library(dplyr)",
		`require("ggplot2")`,
		"compute_median = function(xs)",
		"compute_sd <- function(xs)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged R missing %q:\n%s", want, out)
		}
	}

	// .Rprofile routing
	if _, ok := TryAutoMerge("/home/user/.Rprofile", []byte(base), []byte(ours), []byte(theirs)); !ok {
		t.Fatal("expected .Rprofile structural auto-merge to succeed")
	}
}

func TestTryAutoMergeRNegativeCases(t *testing.T) {
	base := "f <- function(x) {\n  x + 1\n}\n"
	// Duplicate function
	oDup := base + "\ng <- function(x) {\n  x + 2\n}\n"
	tDup := base + "\ng <- function(x) {\n  x + 3\n}\n"
	if _, ok := TryAutoMerge("a.r", []byte(base), []byte(oDup), []byte(tDup)); ok {
		t.Fatal("expected R duplicate function to fail safe")
	}
	// Same body conflict
	oBody := "f <- function(x) {\n  x + 10\n}\n"
	tBody := "f <- function(x) {\n  x + 20\n}\n"
	if _, ok := TryAutoMerge("a.R", []byte(base), []byte(oBody), []byte(tBody)); ok {
		t.Fatal("expected R same-body conflict to fail safe")
	}
	// Broken syntax
	broken := "f <- function(x) {\n  x + 1\n"
	if _, ok := TryAutoMerge("a.R", []byte(base), []byte(broken), []byte(tBody)); ok {
		t.Fatal("expected R broken syntax to fail safe")
	}
}

// ---------------------------------------------------------------------------
// 6. MATLAB (.m)
// ---------------------------------------------------------------------------

func TestTryAutoMergeMatlabFunctionsAndClassdef(t *testing.T) {
	// 1. Distinct function ... end blocks with A(1:end) and transpose A'.
	base := `function y = main_calc(A)
    v = A(1:end)';
    y = sum(v);
end
`
	ours := `function y = main_calc(A)
    v = A(1:end)';
    y = sum(v);
end

function z = helper_a(x)
    z = x * 2;
end
`
	theirs := `function y = main_calc(A)
    v = A(1:end)';
    y = sum(v);
end

function w = helper_b(x)
    w = x + 5;
end
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent MATLAB functions")
	}
	got, ok := TryAutoMerge("math/main_calc.m", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected MATLAB function auto-merge to succeed")
	}
	out := string(got)
	if !strings.Contains(out, "function z = helper_a(x)") || !strings.Contains(out, "function w = helper_b(x)") {
		t.Fatalf("merged MATLAB missing helpers:\n%s", out)
	}

	// 2. classdef / methods sibling merge.
	clsBase := `classdef Counter
    properties
        Value = 0
    end

    methods
        function obj = inc(obj)
            obj.Value = obj.Value + 1;
        end
    end
end
`
	clsOurs := `classdef Counter
    properties
        Value = 0
        Step = 1
    end

    methods
        function obj = inc(obj)
            obj.Value = obj.Value + 1;
        end

        function obj = reset(obj)
            obj.Value = 0;
        end
    end
end
`
	clsTheirs := `classdef Counter
    properties
        Value = 0
        Label = 'default'
    end

    methods
        function obj = inc(obj)
            obj.Value = obj.Value + 1;
        end

        function obj = dec(obj)
            obj.Value = obj.Value - 1;
        end
    end
end
`
	gotCls, ok := TryAutoMerge("Counter.m", []byte(clsBase), []byte(clsOurs), []byte(clsTheirs))
	if !ok {
		t.Fatal("expected MATLAB classdef auto-merge to succeed")
	}
	clsOut := string(gotCls)
	for _, want := range []string{"Step = 1", "Label = 'default'", "function obj = reset(obj)", "function obj = dec(obj)"} {
		if !strings.Contains(clsOut, want) {
			t.Fatalf("merged MATLAB classdef missing %q:\n%s", want, clsOut)
		}
	}
}

func TestTryAutoMergeMatlabNegativeCases(t *testing.T) {
	// 1. Script-style .m with conflicting top-level imperative statements -> fail safe!
	sBase := "x = 1;\ny = x + 2;\n"
	sOurs := "x = 10;\ny = x + 2;\n"
	sTheirs := "x = 20;\ny = x + 2;\n"
	if _, ok := TryAutoMerge("script.m", []byte(sBase), []byte(sOurs), []byte(sTheirs)); ok {
		t.Fatal("expected MATLAB script imperative conflict to fail safe")
	}

	// 2. Duplicate function name -> fail safe.
	fBase := "function a()\n  disp('a');\nend\n"
	fOurs := fBase + "\nfunction b()\n  disp('1');\nend\n"
	fTheirs := fBase + "\nfunction b()\n  disp('2');\nend\n"
	if _, ok := TryAutoMerge("f.m", []byte(fBase), []byte(fOurs), []byte(fTheirs)); ok {
		t.Fatal("expected MATLAB duplicate function to fail safe")
	}

	// 3. Unbalanced / missing end -> fail safe.
	broken := "function a()\n  if true\n    disp('a');\nend\n"
	if _, ok := TryAutoMerge("f.m", []byte(fBase), []byte(broken), []byte(fTheirs)); ok {
		t.Fatal("expected MATLAB missing end to fail safe")
	}
}

// ---------------------------------------------------------------------------
// 7. Fortran (.f, .for, .f90)
// ---------------------------------------------------------------------------

func TestTryAutoMergeFortranModuleUsesAndSubprograms(t *testing.T) {
	base := `MODULE vec_ops
  USE iso_fortran_env
  implicit none

CONTAINS

  SUBROUTINE scale(x, k)
    real, intent(inout) :: x
    real, intent(in) :: k
    if (k > 0.0) then
      x = x * k
    end if
  END SUBROUTINE scale

END MODULE vec_ops
`
	ours := `MODULE vec_ops
  USE iso_fortran_env
  USE math_utils
  implicit none

CONTAINS

  SUBROUTINE scale(x, k)
    real, intent(inout) :: x
    real, intent(in) :: k
    if (k > 0.0) then
      x = x * k
    end if
  END SUBROUTINE scale

  pure real FUNCTION square(v)
    real, intent(in) :: v
    square = v * v
  END FUNCTION square

END MODULE vec_ops
`
	theirs := `MODULE vec_ops
  USE iso_fortran_env
  use stats_mod
  implicit none

CONTAINS

  SUBROUTINE scale(x, k)
    real, intent(inout) :: x
    real, intent(in) :: k
    if (k > 0.0) then
      x = x * k
    end if
  END SUBROUTINE scale

  subroutine zero_out(x)
    real, intent(out) :: x
    x = 0.0
  end subroutine zero_out

END MODULE vec_ops
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Fortran edits")
	}
	got, ok := TryAutoMerge("src/vec_ops.f90", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Fortran structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"USE math_utils",
		"use stats_mod",
		"pure real FUNCTION square(v)",
		"subroutine zero_out(x)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Fortran missing %q:\n%s", want, out)
		}
	}

	// Fixed-form .f file with C comment line
	fBase := "C Fixed form comment\n      SUBROUTINE ALPHA()\n      END SUBROUTINE ALPHA\n"
	fOurs := fBase + "\n      SUBROUTINE BETA()\n      END SUBROUTINE BETA\n"
	fTheirs := fBase + "\n      SUBROUTINE GAMMA()\n      END SUBROUTINE GAMMA\n"
	gotF, ok := TryAutoMerge("legacy/ops.f", []byte(fBase), []byte(fOurs), []byte(fTheirs))
	if !ok {
		t.Fatal("expected Fortran fixed-form .f auto-merge to succeed")
	}
	if !strings.Contains(string(gotF), "SUBROUTINE BETA") || !strings.Contains(string(gotF), "SUBROUTINE GAMMA") {
		t.Fatalf("merged .f missing subroutines:\n%s", string(gotF))
	}
}

func TestTryAutoMergeFortranNegativeCases(t *testing.T) {
	base := "module m\ncontains\n  subroutine a()\n  end subroutine a\nend module m\n"
	// Case-insensitive duplicate symbol refusal (`subroutine Foo` vs `SUBROUTINE foo`)
	oDup := "module m\ncontains\n  subroutine a()\n  end subroutine a\n\n  subroutine Foo()\n    integer :: x\n  end subroutine Foo\nend module m\n"
	tDup := "module m\ncontains\n  subroutine a()\n  end subroutine a\n\n  SUBROUTINE foo()\n    integer :: y\n  END SUBROUTINE foo\nend module m\n"
	if _, ok := TryAutoMerge("m.f90", []byte(base), []byte(oDup), []byte(tDup)); ok {
		t.Fatal("expected Fortran case-insensitive duplicate subroutine to fail safe")
	}
	// Same body conflict
	oBody := "module m\ncontains\n  subroutine a()\n    integer :: x = 1\n  end subroutine a\nend module m\n"
	tBody := "module m\ncontains\n  subroutine a()\n    integer :: x = 2\n  end subroutine a\nend module m\n"
	if _, ok := TryAutoMerge("m.f90", []byte(base), []byte(oBody), []byte(tBody)); ok {
		t.Fatal("expected Fortran same-body conflict to fail safe")
	}
	// Broken syntax (missing end subroutine)
	broken := "module m\ncontains\n  subroutine a()\nend module m\n"
	if _, ok := TryAutoMerge("m.f90", []byte(base), []byte(broken), []byte(tBody)); ok {
		t.Fatal("expected Fortran broken syntax to fail safe")
	}
}
