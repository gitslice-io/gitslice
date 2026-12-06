package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

// ---------------------------------------------------------------------------
// 1. Haskell (.hs)
// ---------------------------------------------------------------------------

func TestTryAutoMergeHaskellImportsAndOffsideDefs(t *testing.T) {
	base := `{-# LANGUAGE OverloadedStrings #-}
module Acme.Calc
  ( Expr(..)
  , eval
  ) where

import Data.Map (Map)
import Data.Maybe (fromMaybe)
import qualified Data.Map as Map

{- Nested {- block -} comment -}
data Expr
  = Lit Int
  | Add Expr Expr
  deriving (Show, Eq)

eval :: Expr -> Int
eval (Lit n)   = n
eval (Add a b) = eval a + eval b
`
	ours := `{-# LANGUAGE OverloadedStrings #-}
{-# LANGUAGE DeriveGeneric #-}
module Acme.Calc
  ( Expr(..)
  , eval
  ) where

import Data.Map (Map)
import Data.Maybe (fromMaybe)
import qualified Data.Map as Map
import qualified Data.Set as Set

{- Nested {- block -} comment -}
data Expr
  = Lit Int
  | Add Expr Expr
  deriving (Show, Eq)

eval :: Expr -> Int
eval (Lit n)   = n
eval (Add a b) = eval a + eval b

eval' :: Expr -> Int
eval' e =
  let x = eval e
  in x + fromMaybe 0 (Map.lookup 'a' Map.empty)
`
	theirs := `{-# LANGUAGE OverloadedStrings #-}
{-# LANGUAGE ScopedTypeVariables #-}
module Acme.Calc
  ( Expr(..)
  , eval
  ) where

import Data.Map (Map)
import Data.Maybe (fromMaybe)
import qualified Data.Map as Map
import Data.Text (Text)

{- Nested {- block -} comment -}
data Expr
  = Lit Int
  | Add Expr Expr
  deriving (Show, Eq)

eval :: Expr -> Int
eval (Lit n)   = n
eval (Add a b) = eval a + eval b

newtype Score = Score Int
  deriving (Show, Eq)
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Haskell edits")
	}
	got, ok := TryAutoMerge("src/Acme/Calc.hs", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Haskell structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"{-# LANGUAGE DeriveGeneric #-}",
		"{-# LANGUAGE ScopedTypeVariables #-}",
		"module Acme.Calc",
		"import qualified Data.Set as Set",
		"import Data.Text (Text)",
		"eval' :: Expr -> Int",
		"newtype Score = Score Int",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Haskell missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeHaskellNegativeCases(t *testing.T) {
	base := "module M where\n\nfoo :: Int -> Int\nfoo x = x + 1\n"

	// 1. Duplicate top-level binding added on both sides -> fail safe.
	oDup := base + "\nbar :: Int -> Int\nbar x = x * 2\n"
	tDup := base + "\nbar :: Int -> Int\nbar x = x * 3\n"
	if _, ok := TryAutoMerge("M.hs", []byte(base), []byte(oDup), []byte(tDup)); ok {
		t.Fatal("expected Haskell duplicate definition to fail safe")
	}

	// 2. Same body conflict -> fail safe.
	oBody := "module M where\n\nfoo :: Int -> Int\nfoo x = x + 10\n"
	tBody := "module M where\n\nfoo :: Int -> Int\nfoo x = x + 20\n"
	if _, ok := TryAutoMerge("M.hs", []byte(base), []byte(oBody), []byte(tBody)); ok {
		t.Fatal("expected Haskell same-body conflict to fail safe")
	}

	// 3. Broken syntax (unclosed paren / block comment) -> fail safe.
	broken := "module M where\n\nfoo :: Int -> Int\nfoo x = (x + 1\n"
	if _, ok := TryAutoMerge("M.hs", []byte(base), []byte(broken), []byte(tBody)); ok {
		t.Fatal("expected Haskell broken syntax to fail safe")
	}

	// 4. Distant duplicate function caught by ValidateMerged.
	baseDist := "module M where\n\na = 1\n\nb = 2\n\nc = 3\n"
	oDist := strings.Replace(baseDist, "a = 1\n", "a = 1\n\nclash = 10\n", 1)
	tDist := strings.Replace(baseDist, "c = 3\n", "c = 3\n\nclash = 20\n", 1)
	merged, clean := diffutil.Merge3([]byte(baseDist), []byte(oDist), []byte(tDist), "o", "t")
	if !clean {
		t.Fatal("expected distant Haskell edits to line-merge cleanly")
	}
	if _, valid := ValidateMerged("M.hs", []byte(baseDist), []byte(oDist), []byte(tDist), merged); valid {
		t.Fatal("expected ValidateMerged to reject distant duplicate Haskell definition")
	}
}

// ---------------------------------------------------------------------------
// 2. OCaml (.ml, .mli)
// ---------------------------------------------------------------------------

func TestTryAutoMergeOCamlOpensAndBindingsAndMLI(t *testing.T) {
	base := `open Printf

(* Nested (* "(*" *) comment *)
type 'a box = { value : 'a }

let rec fact n =
  let helper acc k =
    if k <= 1 then acc else acc * k
  in
  if n <= 1 then 1 else helper (fact (n - 1)) n
`
	ours := `open Printf
open List

(* Nested (* "(*" *) comment *)
type 'a box = { value : 'a }

let rec fact n =
  let helper acc k =
    if k <= 1 then acc else acc * k
  in
  if n <= 1 then 1 else helper (fact (n - 1)) n

exception Empty_box

let unwrap b =
  let v = b.value in
  v
`
	theirs := `open Printf
open String

(* Nested (* "(*" *) comment *)
type 'a box = { value : 'a }

let rec fact n =
  let helper acc k =
    if k <= 1 then acc else acc * k
  in
  if n <= 1 then 1 else helper (fact (n - 1)) n

module Helpers = struct
  let tag = 'x'
end
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent OCaml edits")
	}
	got, ok := TryAutoMerge("lib/calc.ml", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected OCaml .ml structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"open List",
		"open String",
		"exception Empty_box",
		"let unwrap b =",
		"module Helpers = struct",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged OCaml .ml missing %q:\n%s", want, out)
		}
	}

	// .mli interface file
	mliBase := "type t\n\nval create : int -> t\n"
	mliOurs := "type t\n\nval create : int -> t\n\nval to_string : t -> string\n"
	mliTheirs := "type t\n\nval create : int -> t\n\nval compare : t -> t -> int\n"
	gotMli, ok := TryAutoMerge("lib/calc.mli", []byte(mliBase), []byte(mliOurs), []byte(mliTheirs))
	if !ok {
		t.Fatal("expected OCaml .mli structural auto-merge to succeed")
	}
	if !strings.Contains(string(gotMli), "val to_string") || !strings.Contains(string(gotMli), "val compare") {
		t.Fatalf("merged OCaml .mli missing vals:\n%s", string(gotMli))
	}
}

func TestTryAutoMergeOCamlNegativeCases(t *testing.T) {
	base := "let a x = x + 1\n"
	// Duplicate binding
	oDup := base + "\nlet b x = x + 2\n"
	tDup := base + "\nlet b x = x + 3\n"
	if _, ok := TryAutoMerge("a.ml", []byte(base), []byte(oDup), []byte(tDup)); ok {
		t.Fatal("expected OCaml duplicate binding to fail safe")
	}
	// Same body conflict
	oBody := "let a x = x + 10\n"
	tBody := "let a x = x + 20\n"
	if _, ok := TryAutoMerge("a.ml", []byte(base), []byte(oBody), []byte(tBody)); ok {
		t.Fatal("expected OCaml same-body conflict to fail safe")
	}
	// Imperative `let () = ...` hazard -> fail safe
	oImp := base + "\nlet () = print_endline \"a\"\n"
	tImp := base + "\nlet () = print_endline \"b\"\n"
	if _, ok := TryAutoMerge("a.ml", []byte(base), []byte(oImp), []byte(tImp)); ok {
		t.Fatal("expected OCaml imperative let () hazard to fail safe")
	}
	// Broken syntax (unclosed comment / struct)
	broken := "module M = struct\n  let x = 1\n"
	if _, ok := TryAutoMerge("a.ml", []byte(base), []byte(broken), []byte(tBody)); ok {
		t.Fatal("expected OCaml broken syntax to fail safe")
	}
}

// ---------------------------------------------------------------------------
// 3. Erlang (.erl, .hrl, .escript)
// ---------------------------------------------------------------------------

func TestTryAutoMergeErlangExportsIncludesRecordsAndArityFunctions(t *testing.T) {
	base := `-module(worker).
-include("common.hrl").
-export([start/1, handle/1]).

-record(state, {count = 0}).

-spec start(integer()) -> #state{}.
start(N) ->
    #state{count = N}.

handle(0) ->
    $%;
handle(N) ->
    $. + N.
`
	ours := `-module(worker).
-include("common.hrl").
-include_lib("kernel/include/logger.hrl").
-export([start/1, handle/1, handle/2]).

-record(state, {count = 0}).

-record(metrics, {hits = 0}).

-spec start(integer()) -> #state{}.
start(N) ->
    #state{count = N}.

handle(0) ->
    $%;
handle(N) ->
    $. + N.

%% Same function name, different arity: handle/2!
handle(N, Scale) ->
    N * Scale.
`
	theirs := `-module(worker).
-include("common.hrl").
-import(lists, [reverse/1]).
-export([start/1, handle/1, stop/1]).

-record(state, {count = 0}).

-spec start(integer()) -> #state{}.
start(N) ->
    #state{count = N}.

handle(0) ->
    $%;
handle(N) ->
    $. + N.

stop(State) ->
    {ok, State}.
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Erlang edits")
	}
	got, ok := TryAutoMerge("src/worker.erl", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Erlang structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		`-include_lib("kernel/include/logger.hrl").`,
		`-import(lists, [reverse/1]).`,
		"start/1",
		"handle/1",
		"handle/2",
		"stop/1",
		"-record(metrics, {hits = 0}).",
		"handle(N, Scale) ->",
		"stop(State) ->",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Erlang missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeErlangNegativeCases(t *testing.T) {
	base := "-module(m).\n-export([a/1]).\n\na(X) -> X.\n"
	// Duplicate function name/arity
	oDup := "-module(m).\n-export([a/1, b/1]).\n\na(X) -> X.\n\nb(X) -> X + 1.\n"
	tDup := "-module(m).\n-export([a/1, b/1]).\n\na(X) -> X.\n\nb(X) -> X + 2.\n"
	if _, ok := TryAutoMerge("m.erl", []byte(base), []byte(oDup), []byte(tDup)); ok {
		t.Fatal("expected Erlang duplicate b/1 to fail safe")
	}
	// Same body conflict
	oBody := "-module(m).\n-export([a/1]).\n\na(X) -> X + 1.\n"
	tBody := "-module(m).\n-export([a/1]).\n\na(X) -> X + 2.\n"
	if _, ok := TryAutoMerge("m.erl", []byte(base), []byte(oBody), []byte(tBody)); ok {
		t.Fatal("expected Erlang same-body conflict to fail safe")
	}
	// Broken syntax (missing trailing full-stop period)
	broken := "-module(m).\n-export([a/1]).\n\na(X) -> X + 1\n"
	if _, ok := TryAutoMerge("m.erl", []byte(base), []byte(broken), []byte(tBody)); ok {
		t.Fatal("expected Erlang missing trailing dot to fail safe")
	}
	// Distant duplicate function caught by ValidateMerged
	baseDist := "-module(m).\n\na(X) -> X.\n\nb(X) -> X.\n\nc(X) -> X.\n"
	oDist := strings.Replace(baseDist, "a(X) -> X.\n", "a(X) -> X.\n\nclash(X) -> X + 1.\n", 1)
	tDist := strings.Replace(baseDist, "c(X) -> X.\n", "c(X) -> X.\n\nclash(X) -> X + 2.\n", 1)
	merged, clean := diffutil.Merge3([]byte(baseDist), []byte(oDist), []byte(tDist), "o", "t")
	if !clean {
		t.Fatal("expected distant Erlang edits to line-merge cleanly")
	}
	if _, valid := ValidateMerged("m.erl", []byte(baseDist), []byte(oDist), []byte(tDist), merged); valid {
		t.Fatal("expected ValidateMerged to reject distant duplicate Erlang function")
	}
}

// ---------------------------------------------------------------------------
// 4. Scheme (.scm)
// ---------------------------------------------------------------------------

func TestTryAutoMergeSchemeImportsDefinesAndSyntax(t *testing.T) {
	base := `#| Block #| nested |# comment |#
(import (scheme base) (scheme write))

(define (square x)
  (* x x))
`
	ours := `#| Block #| nested |# comment |#
(import (scheme base) (scheme write) (scheme char))

(define (square x)
  (* x x))

(define (open-paren? c)
  (char=? c #\())
`
	theirs := `#| Block #| nested |# comment |#
(import (scheme base) (scheme write) (scheme cxr))

(define (square x)
  (* x x))

(define-syntax when-pos
  (syntax-rules ()
    [(when-pos x body ...)
     (if (> x 0) (begin body ...))]))
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Scheme edits")
	}
	got, ok := TryAutoMerge("lib/math.scm", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Scheme structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"(scheme base)",
		"(scheme write)",
		"(scheme char)",
		"(scheme cxr)",
		"(define (open-paren? c)",
		"(define-syntax when-pos",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Scheme missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeSchemeNegativeCases(t *testing.T) {
	base := "(define (a x) (+ x 1))\n"
	// Duplicate defined name
	oDup := base + "\n(define (b x) (+ x 2))\n"
	tDup := base + "\n(define (b x) (+ x 3))\n"
	if _, ok := TryAutoMerge("a.scm", []byte(base), []byte(oDup), []byte(tDup)); ok {
		t.Fatal("expected Scheme duplicate define to fail safe")
	}
	// Same body conflict
	oBody := "(define (a x) (+ x 10))\n"
	tBody := "(define (a x) (+ x 20))\n"
	if _, ok := TryAutoMerge("a.scm", []byte(base), []byte(oBody), []byte(tBody)); ok {
		t.Fatal("expected Scheme same-body conflict to fail safe")
	}
	// Unbalanced parens -> fail safe
	broken := "(define (a x) (+ x 1)\n"
	if _, ok := TryAutoMerge("a.scm", []byte(base), []byte(broken), []byte(tBody)); ok {
		t.Fatal("expected Scheme unbalanced parens to fail safe")
	}
	// Distant duplicate define caught by ValidateMerged
	baseDist := "(define a 1)\n\n(define b 2)\n\n(define c 3)\n"
	oDist := strings.Replace(baseDist, "(define a 1)\n", "(define a 1)\n\n(define dup 10)\n", 1)
	tDist := strings.Replace(baseDist, "(define c 3)\n", "(define c 3)\n\n(define dup 20)\n", 1)
	merged, clean := diffutil.Merge3([]byte(baseDist), []byte(oDist), []byte(tDist), "o", "t")
	if !clean {
		t.Fatal("expected distant Scheme edits to line-merge cleanly")
	}
	if _, valid := ValidateMerged("a.scm", []byte(baseDist), []byte(oDist), []byte(tDist), merged); valid {
		t.Fatal("expected ValidateMerged to reject distant duplicate Scheme define")
	}
}

// ---------------------------------------------------------------------------
// 5. Nix (.nix)
// ---------------------------------------------------------------------------

func TestTryAutoMergeNixAttrSetsLetInInheritAndMultilineStrings(t *testing.T) {
	base := `# Service module
{ pkgs, lib, ... }:
let
  version = "1.0.0";
in
{
  inherit (pkgs) curl;

  /* Multiline script with antiquotation */
  setupScript = ''
    echo "running ${version}"
    echo ''${ESCAPED}
  '';

  services = {
    nginx = {
      enable = true;
    };
  };
}
`
	ours := `# Service module
{ pkgs, lib, config, ... }:
let
  version = "1.0.0";
  port = 8080;
in
{
  inherit (pkgs) curl jq;

  /* Multiline script with antiquotation */
  setupScript = ''
    echo "running ${version}"
    echo ''${ESCAPED}
  '';

  services = {
    nginx = {
      enable = true;
      recommendedProxySettings = true;
    };
    redis = {
      enable = true;
    };
  };

  networking.firewall.enable = true;
}
`
	theirs := `# Service module
{ pkgs, lib, stdenv, ... }:
let
  version = "1.0.0";
  host = "127.0.0.1";
in
{
  inherit (pkgs) curl git;

  /* Multiline script with antiquotation */
  setupScript = ''
    echo "running ${version}"
    echo ''${ESCAPED}
  '';

  services = {
    nginx = {
      enable = true;
      recommendedTlsSettings = true;
    };
    postgresql = {
      enable = true;
    };
  };

  networking.hostName = "builder";
}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on concurrent Nix edits")
	}
	got, ok := TryAutoMerge("nixos/module.nix", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected Nix structural auto-merge to succeed")
	}
	out := string(got)
	for _, want := range []string{
		"config",
		"stdenv",
		"port = 8080;",
		`host = "127.0.0.1";`,
		"jq",
		"git",
		"recommendedProxySettings = true;",
		"recommendedTlsSettings = true;",
		"redis = {",
		"postgresql = {",
		"networking.firewall.enable = true;",
		`networking.hostName = "builder";`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("merged Nix missing %q:\n%s", want, out)
		}
	}
}

func TestTryAutoMergeNixNegativeCases(t *testing.T) {
	base := "{\n  a = 1;\n}\n"

	// 1. Same attribute conflict -> fail safe.
	oSame := "{\n  a = 2;\n}\n"
	tSame := "{\n  a = 3;\n}\n"
	if _, ok := TryAutoMerge("default.nix", []byte(base), []byte(oSame), []byte(tSame)); ok {
		t.Fatal("expected Nix same-attribute conflict to fail safe")
	}

	// 2. Dotted path vs nested attrset collision (`b = { x = 1; };` vs `b.y = 2;`) -> fail safe.
	oDot := "{\n  a = 1;\n  b = {\n    x = 1;\n  };\n}\n"
	tDot := "{\n  a = 1;\n  b.y = 2;\n}\n"
	if _, ok := TryAutoMerge("default.nix", []byte(base), []byte(oDot), []byte(tDot)); ok {
		t.Fatal("expected Nix dotted-path vs attrset collision to fail safe")
	}

	// 3. `inherit foo;` + `foo = 2;` duplicate attribute -> fail safe.
	oInh := "{\n  a = 1;\n  inherit foo;\n}\n"
	tAttr := "{\n  a = 1;\n  foo = 2;\n}\n"
	if _, ok := TryAutoMerge("default.nix", []byte(base), []byte(oInh), []byte(tAttr)); ok {
		t.Fatal("expected Nix inherit vs explicit attribute duplicate to fail safe")
	}

	// 4. Broken syntax (missing semicolon) -> fail safe.
	broken := "{\n  a = 1;\n  b = 2\n}\n"
	if _, ok := TryAutoMerge("default.nix", []byte(base), []byte(broken), []byte(tAttr)); ok {
		t.Fatal("expected Nix missing semicolon to fail safe")
	}

	// 5. Distant duplicate attribute caught by ValidateMerged.
	baseDist := "{\n  a = 1;\n\n  b = 2;\n\n  c = 3;\n}\n"
	oDist := strings.Replace(baseDist, "  a = 1;\n", "  a = 1;\n  dup = 10;\n", 1)
	tDist := strings.Replace(baseDist, "  c = 3;\n", "  c = 3;\n  dup = 20;\n", 1)
	merged, clean := diffutil.Merge3([]byte(baseDist), []byte(oDist), []byte(tDist), "o", "t")
	if !clean {
		t.Fatal("expected distant Nix edits to line-merge cleanly")
	}
	if _, valid := ValidateMerged("default.nix", []byte(baseDist), []byte(oDist), []byte(tDist), merged); valid {
		t.Fatal("expected ValidateMerged to reject distant duplicate Nix attribute")
	}

	// 6. Conservative-parser guard: valid nested attrset with dynamic `${dynKey} = 1;`
	// must NOT false-positive in ValidateMerged on a clean distant line merge.
	oDyn := strings.Replace(baseDist, "  a = 1;\n", "  a = 1;\n  dyn = {\n    ${dynKey} = 1;\n  };\n", 1)
	tDyn := strings.Replace(baseDist, "  c = 3;\n", "  c = 30;\n", 1)
	mergedDyn, clean := diffutil.Merge3([]byte(baseDist), []byte(oDyn), []byte(tDyn), "o", "t")
	if !clean {
		t.Fatal("expected distant Nix edits with dynamic nested key to line-merge cleanly")
	}
	if reason, valid := ValidateMerged("default.nix", []byte(baseDist), []byte(oDyn), []byte(tDyn), mergedDyn); !valid {
		t.Fatalf("expected ValidateMerged to accept valid Nix dynamic nested key, got: %s", reason)
	}
}
