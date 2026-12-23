# Gitslice Conflict Resolution And Batched Submit Design

This document defines how Gitslice detects conflicts, tracks per-path base
predicates, batches independent changesets, restacks dependent changesets,
and applies merge-on-submit and `.gitslice/config.yaml` (`merge:`) rules.

Related documents:

- [01_gitslice_architecture_design.md](01_gitslice_architecture_design.md): system model and submit overview
- [02_storage.md](02_storage.md): commit publication, CAS, and storage transactions
- [03_core_api.md](03_core_api.md): patchset and submit proto shapes
- [06_indexing.md](06_indexing.md): changed-path and materialized-head indexes
- [15_stacked_changesets.md](15_stacked_changesets.md): dependent changesets workflow

## 1. Goals

The conflict model should:

- allow independent changesets to land without unnecessary full rebases
- keep one accepted target ref linear and easy to audit
- support batching multiple ready changesets into one target-ref update
- make every conflict reason explicit and reproducible
- keep semantic correctness delegated to required checks

The model does not introduce cross-slice changesets or atomic multi-slice
submission. Each changeset has exactly one authoring slice, and the server
rejects any patchset whose edits are outside that slice.

## 2. Core Idea

A patchset records the base predicate for every path it depends on.

For each relevant path, store a `PathBase` predicate:

```text
path
base_commit_id
check (check_kind)
exists
entry_kind
mode
blob_id
content_hash
tree_id
symlink_target
entry_fingerprint
```

At submit time, the server reads the current accepted path state and verifies:

```text
current path state satisfies patchset base predicate(path)
```

For a modified file, the predicate is an exact entry fingerprint match. For a
created file, the predicate is "destination is still missing" and "parent is
still a directory." This avoids false conflicts between independent creates in
the same directory while still catching parent deletes or file/directory
replacement.

If every predicate holds, the patchset can be applied without a user-visible
rebase for those paths.

The changeset-level `base_commit_id` is still useful for review and audit, but
the correctness predicate is path-level freshness expressed as base predicates.

## 3. Read Sets And Write Sets

Each patchset stores two sets:

```text
write_set
: Paths the patchset creates, modifies, deletes, renames, or changes mode for.

read_set
: Paths whose current state must satisfy the patchset's recorded base
  predicates.
```

Currently, the read set includes:

- every path in the write set
- old and new paths for renames
- parent directories for creates, deletes, and renames

Submit freshness also checks non-path inputs:

- the authoring slice definition hash (`source_slice_definition_hash`)

Write sets are compared with path-prefix semantics. A delete of `//acme/lib`
conflicts with a modify under `//acme/lib/a.go`, even though the exact strings
differ.

## 4. Conflict Classes

File content conflict:

```text
The current fingerprint for a modified file differs from the patchset's base
fingerprint.
```

Path existence conflict:

```text
The patchset expected a path to exist or not exist, but the current head has the
opposite state.
```

Directory conflict:

```text
A parent directory was deleted, replaced, or renamed while the changeset was
open.
```

Rename conflict:

```text
The old path, new path, or either parent directory no longer matches the
patchset's recorded base state.
```

Mode or symlink conflict:

```text
The entry still exists, but its mode, entry kind, or symlink target changed.
```

Requirement refresh:

```text
The authoring slice definition or submit settings changed.
```

Semantic conflict:

```text
The path-level predicates pass, but required checks fail because the combined
accepted state is behaviorally invalid.
```

Semantic conflicts are not solved by the storage layer. They are surfaced
through required checks.

## 5. Submit Admission With Path-Head CAS

The write-path correctness boundary is submit admission, not final root
publication. Admission uses a durable `path_heads` table that represents the
latest accepted logical state for each touched path. This can be ahead of
`refs/accounts/<account>/main` (or legacy `refs/global/main`) while accepted changes are waiting for batch publication.

For one changeset, submit admission runs:

```text
1. Load the current target-ref head H for audit and fallback path-head
   initialization.
2. Load the current patchset (rejecting patchsets with unresolved conflicts).
3. Recompute changed paths, read set, write set, coverage, and submit requirements.
4. Verify authoring slice containment and permissions.
5. Verify approvals and required checks are fresh for the current patchset.
6. For every read-set path, lock or initialize the corresponding `path_heads`
   row.
7. Verify every path-head row satisfies the patchset's recorded base predicate.
8. Update `path_heads` to the post-patch fingerprints for the write set.
9. Append a durable `pending_publish` row.
10. Mark the changeset `pending_publish` and clear `submit_blocked_reason` /
    `submit_blocked_code`.
11. Commit the admission transaction.
```

If admission fails (steps 2, 4, 5, or 7), the changeset remains `open` and the
server records the structured blocker in `changesets.submit_blocked_reason` and
`changesets.submit_blocked_code` (see §11).

`path_heads` stores tombstones for accepted deletes. That distinction matters:
absence of a row means the path has not been initialized in the path-head
index, while an existing tombstone means the accepted logical state is
definitely missing. This prevents a stale update from passing just because the
delete has not yet been published to the root/ref.

After admission, the change is accepted but not yet visible through root-based
reads, Git projection, or `refs/accounts/<account>/main`. Clients that need synchronous UX
(`gs submit` default) wait until the publisher marks the changeset `submitted`.

## 6. Batched Async Publish

Batching is an optimization for a hot target ref. It does not change the
changeset model or the admission correctness boundary.

A batch can contain independently accepted changesets from different authoring
slices, but the batch is not a user-visible cross-slice changeset. Each
changeset keeps its own authoring slice, approvals, checks, commit, and audit
record.

A publish worker groups pending changesets that share a `target_ref` when:

- every candidate already passed admission, review, approval, and required checks
- every candidate still has a durable `pending_publish` row in `pending` state
- candidates are ordered deterministically from their admission sequence

Normal same-path conflicts have already been rejected by path-head CAS. The
publisher still verifies operational invariants such as pending-row status,
target-ref identity, and target-ref CAS.

Inside the target-ref sequencer:

```text
1. Reload and lock current target-ref head H.
2. Select pending rows in admission sequence order.
3. Load each patchset and apply candidates in order, producing a commit chain:

   H -> C1 -> C2 -> C3

4. Publish the commit chain and CAS target_ref from H to C3 in one metadata
   transaction.
5. Mark each included changeset `submitted` with its corresponding commit id.
6. Mark each included `pending_publish` row `published`.
7. Write `commit_published` outbox rows (see design/06_indexing.md).
```

The target ref moves once, but each changeset still gets its own commit and
audit record. This preserves review traceability while reducing target-ref CAS
pressure.

## 7. Why Disjoint Writes Are Not Enough

Two changesets can write different files and still conflict semantically:

- one changes a public API and another changes a caller
- one changes a build manifest and another changes a generated file
- one changes a schema and another changes a migration

Currently, required checks catch these cases.

### 7.1 Approval Preservation Across Rebases (Unbuilt / Future Work)

Approvals are currently bound to a specific `patchset_id`. Creating a new
patchset via `gs sync`, `gs modify`, restack, or merge-on-submit does **not**
auto-forward existing approvals, so slices that require approvals need fresh
approval on the new patchset (matching §7.4).

Automatic approval forwarding for semantically identical rebase diffs (same
paths, content hashes, operations, and unchanged submit requirements/slice
definition) remains unbuilt future work.

### 7.2 Workspace Sync And Rebase Patchsets

`gs sync` rebases the current workspace and its associated draft changeset onto
the latest accepted target-ref head. It updates the workspace even when
conflicts exist, so the user has the latest remote context to resolve them.

Sync compares three states:

```text
B: the workspace base snapshot before sync
L: the current local workspace contents
R: the latest remote slice projection
```

The merge result is written back to the workspace. Non-conflicting remote
updates are applied, non-conflicting local edits are preserved, and conflicting
paths are materialized as explicit local conflicts. When a line-level merge
conflicts on a supported format (Go `.go`, TypeScript/JavaScript/TSX/JSX
`.ts`/`.tsx`/`.mts`/`.cts`/`.js`/`.jsx`/`.mjs`/`.cjs`, Python `.py`/`.pyi`,
Rust `.rs`, Java `.java`, C# `.cs`,
C/C++ `.c`/`.h`/`.cc`/`.cpp`/`.cxx`/`.hpp`/`.hh`/`.hxx`,
Kotlin `.kt`/`.kts`, Swift `.swift`, Dart `.dart`, Scala `.scala`/`.sbt`,
PHP `.php`/`.phtml`/`.php3`–`.php5`/`.phps`/`.phpt`, Solidity `.sol`,
Gleam `.gleam`, QML `.qml`, SystemVerilog `.sv`/`.svh`, Devicetree Source `.dts`,
Ruby `.rb`, Elixir `.ex`/`.exs`, Lua `.lua`, Bash/Shell `.sh`/`.bash`/`PKGBUILD`,
R `.R`/`.r`/`.Rprofile`, MATLAB `.m`, Fortran `.f`/`.for`/`.f90`, Haskell `.hs`,
OCaml `.ml`/`.mli`, Erlang `.erl`/`.hrl`/`.escript`, Scheme `.scm`, Nix `.nix`,
JSON `.json`, JSONC
`.jsonc`/`tsconfig*.json`/`jsconfig.json`/`.vscode/*.json`, YAML `.yaml`/`.yml`,
TOML `.toml`, Protobuf `.proto`, `go.mod`, `go.sum`/`go.work.sum`,
HCL/Terraform `.tf`/`.hcl`/`.tfvars`, Starlark/Bazel/Buck
`.bzl`/`.bxl`/`.bazel`/`.star`/`.sky`/`BUILD`/`BUILD.bazel`/`WORKSPACE`/`WORKSPACE.bazel`/`BUCK`/`PACKAGE`,
GNU Make `Makefile`/`GNUmakefile`/`.mk`, CMake `CMakeLists.txt`/`.cmake`,
pip requirements `requirements.txt`/`requirements-*.txt`/`requirements_*.txt`,
INI `.ini`/`.cfg`, Java `.properties`, XML/XHTML `.xml`/`.xhtml`, HTML
`.html`/`.htm`, or Markdown `.md`) and no explicit `.gitslice/config.yaml` (`merge:`) rule
overrides it (`fail` never auto-merges; `line` skips AST/structural fallback;
`ast` and `recheck` allow it; `regenerate` never trusts auto-merge;
`union`/`newest`/`ours` take precedence), `gs sync` attempts the same
deterministic structured auto-merge fallback (`contracts/merge`) used on the
server before declaring a conflict. Remaining conflicts record structured
per-hunk details in `.gs/conflicts.json` and `gs sync --json` (`conflicts[].hunks`):

- old base commit `B` and new base commit `R`
- path and conflict class
- local, remote, and base fingerprints/content hashes
- structured conflict hunks (`start_line`, `end_line`, `base`, `ours`, `theirs`,
  and enclosing `symbol` via `contracts/codesearch.ExtractSymbols`), bounded in
  count and payload bytes so large files never bloat metadata

If a draft changeset is associated with the workspace, sync creates a new
patchset on that changeset recording the cleanly rebased edits plus conflict
metadata:

```text
v1: user patchset on base A
v2: user patchset on base A
v3: sync/rebase patchset onto latest base B with conflicts
v4: user-resolved patchset on base B
```

Patchset review diffs use each patchset's nearest base as the canonical old
side (`v1`/`v2` diff against `A`; `v3`/`v4` diff against `B`).

A patchset with unresolved sync conflicts is not submittable. Submit admission
rejects it before path-head CAS and reports the unresolved paths. After the
user edits the workspace and runs `gs modify`, the CLI validates that conflict
markers or side metadata have been resolved, creates the next patchset, and
clears `.gs/conflicts.json`.

### 7.3 Restacking A Dependency Tree

`gs sync` of a workspace whose draft lives in a dependency tree (`gs create`)
restacks the tree on the server (`ChangesetStackService.Restack`): each
changeset gets a patchset on the new head (a root) or on its parent's new
patchset. Because a patchset's edits are whole files, restack compares each
edited path's recorded base (`PathBase.entry_fingerprint`) with the new base:

- unchanged upstream: the edit is replayed;
- a text file both sides changed: a three-way line merge executed through
  `vfs.MergeFile` (`vfs/merge.go`, wrapping `diffutil.Merge3WithHunks` with
  binary/size checks via `vfs.ReadMergeableText` and pluggable `vfs.MergeHooks`
  for server rules). A clean merge is first checked by post-line-merge semantic
  hazard validation (`contracts/merge.ValidateMerged`) unless overridden by a
  non-AST `.gitslice/config.yaml` (`merge:`) rule (`line`, `union`, `newest`, `ours`,
  `regenerate`, or `fail`): if distant non-overlapping edits introduce a syntax
  error or
  semantic collision not present in base (such as duplicate Protobuf wire tags
  including across `oneof`s or reserved tag/range reuse, duplicate Go/TS/JS/
  Python/Rust/Java/C#/C++/Kotlin/Swift/Dart/Scala/PHP/Solidity/Gleam/QML/
  SystemVerilog/DTS declarations or container members while allowing valid
  constructs like Go `init()`/`_`, TS overloads/`interface` merging, Python
  `@overload`/`@property`+`@x.setter`, Rust inherent+trait `impl`s/`#[cfg]`,
  Java/C#/C++/Kotlin/Swift/Scala/Solidity distinct overloads, Kotlin `init`
  blocks, Swift `extension`s, QML unnamed child items, SystemVerilog unlabeled
  `always_*` blocks, or DTS `&ref` overlays, duplicate
  JSON/JSONC/YAML/TOML/`go.mod`/HCL/INI/`.properties` keys, `go.sum`
  conflicting checksums for the same `(module, version)`, duplicate
  Bazel/Starlark target names or Make targets or CMake functions/macros/targets,
  duplicate PEP-503 pip package pins, malformed XML/HTML or duplicate HTML
  `id`s, or unclosed Markdown code fences/invalid YAML frontmatter), the line
  merge is rejected and surfaced as a structured semantic conflict preserving
  both sides and the exact hazard reason (lexer/delimiter checks always act as
  hard gates, while conservative structural parsers only reject a failed
  structural parse when both sides parsed cleanly so valid out-of-subset
  constructs such as Python interleaved imports, HCL repeated `provider` blocks,
  mixed HTML/PHP templates, Scala 3 significant-indentation blocks, pip VCS
  URLs, or HTML5 optional closing tags never false-positive). A validated
  clean merge becomes the edit; if lines overlap:
  1. When no `.gitslice/config.yaml` (`merge:`) rule overrides it (or the rule is
     `ast` or `recheck`), a deterministic, fail-safe structured auto-merge
     (`contracts/merge.TryAutoMerge`, also guarded by `ValidateMerged`) is
     attempted:
     - **Go (`.go`)**: `go/parser` + `go/ast` + `go/format` merges concurrent
       additions/removals in `import (...)` blocks (deduplicated & sorted) and
       concurrent additions of distinct top-level declarations (functions,
       methods including generic receivers, types, vars, consts) that collided
       at EOF or adjacent lines, re-parsing and validating the formatted output
       to reject distant duplicate declarations and failing safe whenever both
       sides modify the same declaration body, use conflicting aliases/cgo, or
       fail to parse cleanly.
     - **TypeScript / JavaScript / TSX / JSX (`.ts`, `.tsx`, `.mts`, `.cts`, `.js`, `.jsx`, `.mjs`, `.cjs`)**:
       pure-Go lexer and structural top-level parser (handling single/double/backtick
       template strings with nested `${...}`, comments, regex vs division, and
       JSX/TSX tags) merges concurrent `import` / `import type` / side-effect
       import blocks (deduplicating identical imports, merging distinct named
       specifiers from the same module, preserving side-effect order),
       concurrent additions/removals/edits of distinct top-level declarations
       and barrel `export { ... } from '...'` statements, and distinct sibling
       members inside matching `class` / `interface` declarations (methods,
       `async`/`static`/`private`/`#private`/`abstract` methods, distinctly
       keyed `get`/`set` accessors, constructors, arrow/class fields, index
       signatures, and attached decorators/JSDoc), re-parsing the merged output
       and failing safe on same-declaration/member edits, duplicate member names,
       conflicting default/namespace/alias imports, inner specifier comments,
       unbalanced delimiters/tags, or ambiguous inter-declaration/member
       statements/comments.
     - **Python (`.py`, `.pyi`)**: pure-Go indentation- and token-aware logical
       line parser (handling single/double/triple-quoted/raw/f-strings, `#`
       comments, explicit `\` continuations, and parenthesized multiline
       imports/expressions) merges concurrent `import` / `from X import ...`
       blocks (including parenthesized multiline imports, deduplicating and
       merging distinct names from the same module, always keeping
       `from __future__` first after any module docstring), concurrent
       additions/removals/edits of distinct top-level `def`, `async def`,
       `class` (with attached `@decorator` stacks and leading comments), and
       simple top-level assignments, and distinct sibling members inside
       matching `class` bodies (`def`/`async def` with attached decorator stacks
       — keying `@property`, `@x.setter`, and `@x.deleter` distinctly — and
       simple class assignments), re-parsing the merged output and failing safe
       on alias conflicts, `*` imports, interleaved executable statements,
       same-symbol/method edits, mixed tabs/spaces indentation, or concurrent
       edits to control flow (`if`/`for`/`try`/`with`) at module or class scope.
     - **Rust (`.rs`)**: pure-Go lexer/parser (supporting nested `/* */`
       comments, raw/byte strings, char literals vs lifetimes, and attributes)
       merges concurrent top-level `use` trees (including grouped `use
       path::{a, b};`), distinct top-level items (`fn`, `async`/`const`/
       `unsafe`/`extern` `fn`, `struct`, `enum`, `trait`, `type`, `const`,
       `static`, `mod`, `impl` keyed by canonical `impl [Trait for] Type`
       header, with attached `///` docs and `#[...]` attributes), and distinct
       associated items (`fn`, `async fn`, `const`, `type` with attached `///`
       docs and `#[...]` attributes) inside matching `impl` or `trait` blocks,
       failing safe on `as`/local-name collisions, `*` glob conflicts,
       `#[cfg(...)]` `use` overlaps, same-item edits, duplicate names,
       concurrent macro invocation edits (at top level or inside `impl`/`trait`
       blocks), floating inter-item comments, or syntax errors.
     - **Java (`.java`) & C# (`.cs`)**: pure-Go lexer/parser (handling Java
       text blocks `"""`, C# verbatim `@"..."`/interpolated/raw strings,
       annotations/attributes, and C# preprocessor directives) merges
       contiguous `import`/`import static` (Java) and `using`/`global using`/
       `using static` (C#) blocks, distinct top-level and namespace types, and
       distinct members (fields, properties, constructors, methods keyed by
       erased/CLR `name(paramTypes)`, nested types) inside a matching type,
       failing safe on same-member edits, JVM erasure or C# `ref`/`out`/`in`
       overload collisions, ambiguous static initializers, `#if`/`#region`
       preprocessor directives inside modified blocks, or invalid syntax.
     - **C / C++ (`.c`, `.h`, `.cc`, `.cpp`, `.cxx`, `.hpp`, `.hh`, `.hxx`)**:
       pure-Go lexer/parser (handling `R"delim(...)delim"` raw strings, C++14
       digit separators, and `\` preprocessor continuations) unwraps single
       outer header include guards (`#ifndef`/`#define`...`#endif`,
       `#if !defined(...)`) and `#pragma once`, merges contiguous `#include`
       blocks only when free of `#if`/`#ifdef`/`#ifndef`/`#else`/`#elif`/
       `#endif`/`#define`/`#undef`/`#pragma` directives inside the changed
       region, and merges distinct top-level and namespace definitions
       (functions keyed by `name(paramTypes)` + cv/ref qualifiers, `struct`,
       `class`, `enum`, `namespace`, `using`, `typedef`), strictly failing safe
       on preprocessor hazards, same-signature conflicts, or unbalanced syntax.
     - **Brace-Delimited & Structured Language Family (`ast_brace_*.go`)**:
       pure-Go profile-driven structural lexer and 2-stage 3-way merger
       (Stage 1: import/use/include block merge + clean line-merged body;
       Stage 2: top-level declaration & recursive container member merge)
       supporting 10 languages with strict fail-safe and post-merge validation
       guards:
       - **Kotlin (`.kt`, `.kts`)**: `@file:` annotations, `package` + `import`
         block, top-level `fun`/`class`/`data class`/`sealed class`/`interface`/
         `object`/`enum class`/`typealias`/`val`/`var`, and recursive
         class/object/interface/companion-object/enum members (keying overloaded
         `fun` and `constructor` by parameter types, attaching custom `get`/`set`
         accessors).
       - **Swift (`.swift`)**: `import` (`@testable`/`@_exported`), top-level
         `func`/`class`/`struct`/`enum`/`protocol`/`extension`/`actor`/
         `typealias`/`let`/`var`, and recursive members (keying overloaded
         `func`/`init`/`subscript` by labels + types); fails safe on `#if`/
         `#elseif`/`#else`/`#endif` conditional compilation directives.
       - **Dart (`.dart`)**: `library`/`part of` header, grouped `import`/
         `export`/`part` directives, top-level `class`/`mixin`/`extension`/
         `extension type`/`enum`/`typedef`/functions/vars, and recursive class/
         mixin/extension/enum members (named constructors, getters, setters,
         operators, methods, fields).
       - **Scala (`.scala`, `.sbt`)**: `package` + `import` (including selective
         `import a.b.{C, D}` merging), top-level `class`/`case class`/`object`/
         `package object`/`trait`/`enum`/`def`/`val`/`type` (preserving
         companion `class` + `object` coexistence), and recursive members with
         curried overload keying; fails safe on Scala 3 significant-indentation
         blocks and wildcard overlaps.
       - **PHP (`.php`, `.phtml`, `.php3`–`.php5`, `.phps`, `.phpt`)**: requires
         a clean `<?php` envelope (strictly failing safe on mixed HTML/PHP
         templates), `declare(...)` + `namespace` header, `use` / `use function`
         / `use const` (including grouped `use A\{B, C};`), top-level
         `function`/`class`/`interface`/`trait`/`enum`/`const`, and recursive
         class/trait/enum members with PHP 8 `#[Attribute]` support and
         case-insensitive method/function collision detection.
       - **Solidity (`.sol`)**: preserves `// SPDX-License-Identifier:` and all
         `pragma` directives (strictly failing safe when `pragma` or SPDX
         differs on both sides), merges `import` blocks (including selective
         `import {A, B} from "...";`), top-level `contract`/`interface`/
         `library`/`struct`/`enum`/`function`/`error`/`event`/`type`/`using`,
         and recursive contract members (overloaded `function` by canonical
         parameter types, `modifier`, `event`, `error`, `constructor`,
         `receive`, `fallback`, state variables).
       - **Gleam (`.gleam`)**: `import` block (including selective
         `import mod.{a, b}` merging and module local-name collision detection)
         and top-level `pub`/`fn`/`type`/`const` items (including bodyless
         `@external` functions and opaque/alias types).
       - **QML (`.qml`)**: `pragma` (fail-safe on conflict) + `import` block +
         root component with recursive merging of properties, bindings, signals,
         functions, enums, grouped properties, value interceptors, inline
         components, and `id:`-keyed child items.
       - **SystemVerilog (`.sv`, `.svh`)**: `` `timescale ``/`` `default_nettype ``
         header, `` `include `` + `import` block (strictly failing safe on
         `` `ifdef ``/`` `ifndef ``/`` `elsif ``/`` `else ``/`` `endif ``/
         `` `define ``), and keyword-delimited `module`/`interface`/`package`/
         `class`/`program`/`checker`/`function`/`task` blocks with recursive
         member merging.
       - **Devicetree Source (`.dts`)**: `/dts-v1/;` + `/plugin/;` header,
         `#include` / `/include/` block (strictly failing safe on `#ifdef`/
         `#ifndef`/`#if`/`#elif`/`#else`/`#endif`/`#define`), top-level `/` /
         `&ref` / labeled node blocks, and recursive property + child node
         merging with label collision detection.
     - **Ruby (`.rb`)**: pure-Go `end`-balanced lexer/parser (handling
       `#` / `=begin`..`=end` comments, strings with `#{...}` interpolation,
       heredocs, percent literals, regexes, symbols, postfix `if`/`unless`, and
       endless `def`) preserves shebangs and magic comments
       (`# frozen_string_literal: true`), merges leading `require` /
       `require_relative` blocks, top-level `class`/`module`/`def`/constants,
       and distinct sibling methods/nested containers inside matching
       `class`/`module` blocks, failing safe on bare visibility-section changes
       (`private`/`protected`/`public`), same-method conflicts, duplicates, or
       imperative top-level hazards.
     - **Elixir (`.ex`, `.exs`)**: pure-Go `do`/`fn`..`end` lexer/parser
       (handling triple-quoted strings, sigils, `do:` keyword pairs, `?c`
       codepoints, and `@doc`/`@spec`/`@impl` attributes) merges leading
       `alias`/`import`/`require`/`use` blocks, `defmodule` containers, and
       sibling `def`/`defp`/`defmacro`/`defmacrop` definitions keyed by
       `name/arity` (grouping contiguous multi-clause heads and tracking default
       argument arity ranges), failing safe on arity collisions, same-body
       conflicts, or unbalanced blocks.
     - **Lua (`.lua`)**: pure-Go `end`/`repeat..until`-balanced lexer/parser
       (handling `--` / `--[=[...]=]` comments and long-bracket strings) merges
       leading `local X = require(...)` blocks and distinct top-level `function`
       / `local function` / `M.fn` / `M:fn` definitions (preserving `local M = {}`
       and trailing `return M`), failing safe on duplicate names, imperative
       top-level edits, or syntax errors.
     - **Bash / Shell (`.sh`, `.bash`, `PKGBUILD`)**: pure-Go shell scanner
       (handling `#` comments, single/double/ANSI-C quotes, `${...}`/`$(...)`,
       heredocs, `case..esac` patterns, `if..fi`, and `do..done`) preserves
       shebangs and `set -...`/`shopt` headers and merges leading `source`/`.`
       lines and distinct `name() { ... }` / `function name { ... }` functions
       **only** when top-level imperative statements outside functions are
       unchanged across all three sides.
     - **R (`.R`, `.r`, `.Rprofile`)**: pure-Go lexer/parser (handling `#`
       comments, raw strings `r"(...)"`, and backtick identifiers) merges
       leading `library(...)`/`require(...)` blocks and distinct top-level
       `name <- function(...) { ... }` / `name = function(...) { ... }`
       definitions only when top-level imperative statements are unchanged.
     - **MATLAB (`.m`)**: pure-Go `end`-balanced lexer/parser (handling
       `%` / `%{...%}` comments, `...` continuations, transpose `'` vs char
       vectors, and indexing `A(1:end)`) merges distinct `end`-terminated
       `function ... end` blocks and sibling `classdef`/`properties`/`methods`
       members, failing safe on script-style `.m` imperative edits or legacy
       un-ended functions.
     - **Fortran (`.f`, `.for`, `.f90`)**: pure-Go case-insensitive lexer/parser
       (supporting free-form `&` continuations and fixed-form `C`/`*` comments)
       merges `use` statements and distinct `module`/`subroutine`/`function`
       units (including `contains` subprograms inside matching modules), failing
       safe on case-insensitive duplicate unit names or unbalanced `end` blocks.
     - **Haskell (`.hs`)**: pure-Go offside-rule indentation-aware lexer/parser
       (handling `--` / nested `{- ... -}` comments, pragmas, string gaps, and
       identifier primes vs char literals) preserves `module ... where`, merges
       `{-# LANGUAGE ... #-}` pragmas, `import`/`import qualified` blocks, and
       distinct top-level `data`/`newtype`/`type`/`class`/`instance` and grouped
       function+type-signature definitions.
     - **OCaml (`.ml`, `.mli`)**: pure-Go lexer/parser (handling nested
       `(* ... *)` comments with embedded strings, `{|...|}` quoted strings,
       `'a` type variables vs char literals, and nested `let ... in`) merges
       leading `open` blocks and distinct top-level `let`/`let rec`/`type`/
       `module`/`val`/`exception`/`external` bindings, failing safe on
       imperative `let () =` / top-level `let ... in` expressions or duplicates.
     - **Erlang (`.erl`, `.hrl`, `.escript`)**: pure-Go dot-terminated form
       parser (handling `%` comments, `$c` char literals, quoted atoms, and
       multi-clause `;` functions) preserves `-module(...)`, merges
       `-include`/`-include_lib`/`-import` directives, merges `-export([...])`
       `fun/arity` lists cleanly, and merges distinct `-record(...)` definitions
       and function clause groups keyed by `name/arity` (with attached `-spec`),
       failing safe on conditional macros (`-ifdef`), duplicate exports, or
       missing full-stops.
     - **Scheme (`.scm`)**: pure-Go balanced S-expression parser (handling `;` /
       nested `#| ... |#` comments, `#\(` char literals, `[...]` brackets, and
       `|...|` symbols) merges `(import ...)` forms/library specs and distinct
       `(define ...)`, `(define-syntax ...)`, `(define-record-type ...)`, and
       `(define-values ...)` forms, failing safe on unbalanced parens,
       imperative top-level edits, or duplicate defined names.
     - **Nix (`.nix`)**: pure-Go Nix attribute-set structural merger (handling
       `#` and `/* */` comments, `"..."` and `''...''` multiline strings with
       `${...}` antiquotation, `{ inputs... }:` formal parameter sets,
       `let ... in`, `rec { ... }`, `inherit`, and dotted paths) merges distinct
       sibling attributes recursively across nested attrsets, failing safe on
       same-attribute conflicts, `a` vs `a.b` path collisions, `inherit`
       duplicates, or missing semicolons.
     - **JSON / YAML (`.json`, `.yaml`, `.yml`)**: key-level 3-way merge on
       JSON objects and YAML mappings for independent sibling key
       additions/modifications/deletions, failing safe on same-key value
       conflicts, modify/delete clashes, duplicate keys, anchors/aliases,
       multi-document streams, or invalid syntax.
     - **JSONC (`.jsonc`, `tsconfig.json`, `tsconfig.*.json`, `jsconfig.json`, `.vscode/*.json`)**:
       pure-Go JSONC object 3-way merge preserving `//` and `/* */` comments and
       trailing commas across non-overlapping key edits, failing safe on
       same-key or comment conflicts, detached floating comments inside modified
       objects, duplicate keys, or invalid syntax.
     - **TOML (`.toml`)**: pure-Go TOML v1.0 parser and section/key-level 3-way
       merger supporting `[table]`, `[a.b]`, dotted keys, inline tables, arrays,
       strings, numbers, booleans, and date-times while preserving section order;
       fails safe on same-key conflicts, delete/modify clashes, duplicate keys,
       cross-section key/table collisions, conflicting `[[array.of.tables]]`
       edits, floating comments in modified sections, or invalid syntax.
     - **Protobuf (`.proto`)**: pure-Go structural parser and 3-way merger for
       `syntax`/`edition`, `package`, deduplicated sorted `import` directives,
       options, `service` (`rpc`), `message` (fields, `map<...>`, `oneof`,
       nested `message`/`enum`, `reserved`, `extensions`), and `enum` values;
       fails safe on duplicate field/enum tag numbers (including across
       `oneof`s and concurrent `allow_alias` additions), reused `reserved` tags
       or names, overlapping `reserved` ranges, symbol collisions, floating
       comments inside modified blocks, or invalid syntax.
     - **`go.mod`**: pure-Go structural 3-way merger for `module`, `go`,
       `toolchain`, `godebug`, `require` (grouping direct and `// indirect`
       canonically and reconciling single-line vs block forms), `exclude`,
       `replace`, `retract`, and `tool` directives; fails safe on conflicting
       versions/targets/header directives, delete/modify clashes, duplicate
       keys, floating block comments, or invalid syntax.
     - **`go.sum` / `go.work.sum`**: pure-Go `(module, version)` checksum
       merger emitting canonical sorted lines for distinct additions/removals,
       failing safe whenever both sides carry differing checksums for the same
       `(module, version)` or any line is malformed (while respecting explicit
       `.gitslice/config.yaml` (`merge:`) overrides such as `union` or `regenerate`).
     - **HCL / Terraform (`.tf`, `.hcl`, `.tfvars`)**: pure-Go HCL2 structural
       parser (handling `#`, `//`, `/* */` comments, template-interpolated
       quoted strings, `<<EOF`/`<<-EOF` heredocs, and balanced delimiters)
       merging distinct top-level blocks (keyed by type + labels), distinct
       attributes inside matching `locals { ... }` blocks, and `.tfvars`
       attributes; fails safe on overlapping edits to the same block, duplicate
       block labels or attribute keys, floating comments, or syntax errors.
     - **Starlark / Bazel / Buck (`.bzl`, `.bxl`, `.bazel`, `.star`, `.sky`, `BUILD`, `BUILD.bazel`, `WORKSPACE`, `WORKSPACE.bazel`, `BUCK`, `PACKAGE`)**:
       pure-Go structural merger for `load("...", ...)` blocks (deduplicating
       and merging distinct loaded symbols from the same `.bzl` module while
       keeping positional args before aliases), distinct top-level `def`
       functions, and distinct named build targets keyed by `name = "..."`
       (including 3-way set/list merging of pure string-literal list attributes
       such as `srcs = [...]` and `deps = [...]` on the same target); fails safe
       on duplicate target `name`s, load local-symbol collisions, conflicting
       scalar/expression attributes, or unbalanced syntax.
     - **GNU Make (`Makefile`, `GNUmakefile`, `.mk`)**: pure-Go structural
       merger for distinct variable assignments (`VAR := ...`, `VAR ?= ...`,
       `define`..`endef`), `.PHONY` target lists, and distinct `target: deps` +
       tab-indented recipe blocks (preserving comments and `\` continuations);
       fails safe on `ifeq`/`ifdef` conditional blocks modified on both sides,
       duplicate targets, same-variable/same-target conflicts, or unbalanced
       conditionals.
     - **CMake (`CMakeLists.txt`, `.cmake`)**: pure-Go structural merger for
       contiguous `find_package`/`include`/`add_subdirectory` blocks, distinct
       `function(...)...endfunction()` and `macro(...)...endmacro()` blocks,
       and distinct `add_library`/`add_executable` targets (with attached
       companion `target_*` calls); fails safe on `if(...)...endif()` modified
       on both sides, duplicate definitions, or unbalanced blocks.
     - **pip requirements (`requirements.txt`, `requirements-*.txt`, `requirements_*.txt`)**:
       pure-Go PEP-503 normalized (`foo-bar` == `foo_bar` == `Foo.Bar`)
       requirement merger preserving constraints, extras, `\`-continued hashes,
       and comments; fails safe on differing version specs for the same
       normalized package, delete-vs-modify clashes, duplicate pins, or
       conflicting `-r`/`-c`/`--index-url` option flags.
     - **INI (`.ini`, `.cfg`) & Java `.properties` (`.properties`)**: pure-Go
       section/key 3-way merger preserving comments (`#`/`;`/`!`), delimiters
       (`=`/`:`), and multiline continuations (indented in INI/cfg, trailing
       `\` in `.properties`); fails safe on same-key value conflicts,
       delete-vs-modify clashes, duplicate sections/keys, or invalid syntax.
     - **XML / XHTML (`.xml`, `.xhtml`) & HTML (`.html`, `.htm`)**:
       stdlib `encoding/xml`-validated DOM 3-way merger for XML/XHTML merging
       distinct attributes and uniquely keyed child elements (Maven
       `<dependency>` by `groupId:artifactId`, MSBuild `<PackageReference
       Include="...">`, `id`/`name`/`key` attributes, and unique sibling tags),
       plus a strict pure-Go HTML5 parser handling void elements (`<meta>`,
       `<link>`, `<br>`, `<hr>`, `<img>`, `<input>`) to merge distinct
       `<link>`/`<meta>`/`<script>` additions in `<head>` and uniquely `id`-keyed
       elements; strictly fails safe on conflicting attributes/text, mixed
       content, duplicate keys, ambiguous unkeyed sibling order, or malformed
       markup.
     - **Markdown (`.md`)**: pure-Go ATX heading (`#`..`######`, ignoring `#`
       inside ```` ``` ```` / `~~~` fenced code blocks) section-tree 3-way
       merger with YAML frontmatter merged via `mergeYAML`; merges concurrent
       additions of or edits to distinct sections cleanly while falling back
       safely on overlapping edits inside the same section, conflicting
       frontmatter keys, or unclosed fenced code blocks.
     - `.gitslice/config.yaml` (`merge:`) rules take precedence: `fail` **never**
       auto-merges when both sides modified the file (emitting `restack_manual` /
       `sync_manual`, while still allowing identical changes); `line` runs strict
       3-way text merge only and explicitly skips `contracts/merge.TryAutoMerge`;
       `ast` runs 3-way line merge with AST/structural fallback (and honors any
       `recheck` / `recheck_on_base_change`); `regenerate` **never** runs line
       or structured auto-merge; `union`, `newest`, and `ours` apply when line
       merge conflicts; `recheck` still requires verification checks on any
       cleanly auto-merged file.
  2. If still unresolved, the merged file carries conflict markers
     (`<<<<<<< changeset`, `=======`, `>>>>>>> upstream`) and `PatchsetConflict`
     records bounded, symbol-enriched `ConflictHunk` entries (`start_line`,
     `end_line`, `base`, `ours`, `theirs`, `symbol`, surfaced in
     `PatchsetConflict.hunks`, `gs sync --json`, and MCP `get_changeset`'s
     `conflict_details`);
- anything else both sides changed (binary or over 4 MiB, deleted on one side,
  added on both, a move): a conflict that keeps the patchset's version (unless
  a merge rule resolves it).

Conflicts make the new patchset a `conflict` patchset: it keeps every edit so
the workspace shows the markers, and it cannot be submitted (`unresolved
patchset conflicts`) until a new patchset (`gs modify` or `gs restack
--continue`) replaces it. When `Restack` encounters a conflict on an entry, it
stops restacking descendants beneath that entry (leaving them in `needs_restack`
rather than cascading conflict patchsets onto a broken base). After editing out
the conflict markers in the workspace, `gs restack --continue` verifies no
markers remain, uploads the resolved patchset, clears `.gs/conflicts.json`, and
resumes restacking remaining descendants from bottom to top. `gs sync` lists any
conflicted paths and exits with code `3`.

### 7.4 Merge On Submit

A changeset whose base went stale is refused at submit (`stale_path_base`:
`path base conflict, refresh or rebase the changeset`): its author syncs, which
merges upstream in, and submits again. On a busy slice, agents bounce on this.
A slice with `merge_on_submit` (a slice setting outside the definition, so no
new definition version: `gs slice update --merge-on-submit on|off`, or Settings
in the web app; owners and admins) lets the server do that merge at submit
instead:

- The submit is tried as always. Only the stale-base refusal triggers a merge;
  a missing approval or check does not.
- The current patchset is taken onto the latest head of the target ref by the
  restack merge (§7.3, `rebaseEdits`, honoring `.gitslice/config.yaml` `merge:` rules in
  §7.5): unchanged-upstream edits are replayed, and text files both sides
  changed are merged line by line.
- Any conflict refuses the submit with the paths (up to five, then a count) and
  makes no patchset: overlapping changes need the author, in a workspace where
  they can be tested (`gs sync`).
- A clean merge becomes a new patchset of kind `submit_merge`, created via
  `UpdateChangeset`, so the slice's CI daemon runs the required checks on it.
  Because approvals belong to patchsets and §7.1 approval forwarding is not
  built, a slice that requires approvals needs them again — the merged code is
  not what was approved.
- The merge is then submitted. Its checks have usually not reported yet, so the
  usual answer is a pending check, reported after `"the server merged the
  changeset onto the latest base as patchset N, which runs CI again"`.
  `gs submit` waits for checks and submits again as usual; a submit that still
  names the patchset it started with is taken to mean the server's merge of it.
- Only a changeset that depends on no other (a plain changeset or the root of
  a dependency tree) is merged; dependents follow their root by restack. A
  patchset with unresolved conflicts is never auto-merged.

What lands includes upstream's changes, so the workspace's files are not the
new base: `gs submit` notes that the server merged the changeset and leaves the
workspace's base as it was, for `gs sync` to bring the merge in cleanly.

### 7.5 Per-Folder Merge Policies & Hot-File Rules (`.gitslice/config.yaml` `merge:`)

Folders can control both general merge policies (`ast`, `line`, `fail`) and
hot-file conflict resolution for files that merge poorly line by line or can
produce a textually "clean" 3-way merge that is still semantically wrong
(lockfiles, generated code, schemas). Configure per-folder and per-path rules
under `merge:` in `.gitslice/config.yaml`:

```yaml
version: 1
merge:
  rules:
    - paths: ["go.sum", "**/go.sum"]
      merge: union      # the new base's lines, minus those the change removed, plus those it added
    - paths: ["**/pnpm-lock.yaml"]
      merge: recheck    # never blindly trust a clean text merge; require checks on the merged tree
      recheck: ["lockfile-check"]
    - paths: ["**/package-lock.json"]
      merge: regenerate:regen-lockfile   # or `merge: regenerate` + `check: regen-lockfile`
      command: "npm install --package-lock-only"   # runs locally on `gs sync` (skip with --no-regenerate)
      recheck: ["lockfile-check"]
      recheck_on_base_change: true       # if this hot file moved on base, rebase & re-check before submit
    - paths: ["**/*.pb.go"]
      merge: newest     # the new base's version
    - paths: ["docs/generated/**"]
      merge: ours       # the change's version
    - paths: ["migrations/**"]
      merge: fail       # never auto-merge when both sides modified the file (not even disjoint edits)
    - paths: ["strict/**"]
      merge: line       # strict 3-way text merge only (disables AST/structural auto-merge)
    - paths: ["**"]
      merge: ast        # 3-way text merge + AST/structural fallback (implicit default)
      recheck: ["unit"] # optional checks required after merges under this rule
```

- Patterns are doublestar globs relative to the folder holding `.gitslice`.
  The nearest `.gitslice/config.yaml` with `merge:` rules above a path decides,
  and in it the first matching rule wins. A parent folder can set `paths: ["**"]`
  with `merge: line` to disable AST auto-merge across a subtree, while a
  subfolder's own `.gitslice/config.yaml` can override back to `merge: ast`.
- They are read from the new base, which has landed: a change cannot set the
  rules of its own merge.
- `ast` runs 3-way line merge with AST/structural auto-merge fallback
  (`contracts/merge.TryAutoMerge`), matching the implicit default when no rule
  matches. Rules with `merge: ast` may also specify optional `recheck: [...]`
  checks and `recheck_on_base_change: true` to verify merged trees in CI (and
  surface `recheck_paths`/`recheck_checks` in `gs sync`).
- `line` runs strict 3-way text merge only, explicitly skipping
  `contracts/merge.TryAutoMerge` on both server (`Restack` / `merge_on_submit`)
  and local `gs sync`. Optional `recheck: [...]` and `recheck_on_base_change`
  are also honored.
- `fail` **never** auto-merges when both sides modified the path — not even a
  clean disjoint 3-way text merge (identical changes where both sides wrote the
  exact same content still succeed cleanly). On the server, `Restack` emits a
  `restack_manual` conflict (preserving the patchset's copy and populating
  structured `ConflictHunk`s when edits overlap) and `merge_on_submit` refuses
  submit with an explicit `merge: fail` message directing the author to
  `gs sync`. Locally, `gs sync` emits a `sync_manual` conflict (with structured
  `Hunks` if overlapping) and materializes 3-way conflict markers for manual
  resolution.
- `union`, `newest`, and `ours` apply when a line merge would leave conflict
  markers, both on the server (restacking a dependency tree, merge on submit)
  and in `gs sync`. Any `recheck: [...]` checks listed on a rule are required
  and dispatched whenever a matching path is merged (even on a clean text merge).
- `recheck` never blindly trusts a clean 3-way text merge: overlapping edits
  still conflict, and a clean text merge requires the rule's `recheck` checks
  (or slice/folder required checks; submit blocks if zero checks are configured)
  to pass on the post-merge patchset. In `gs sync`, it surfaces `recheck_paths`
  and `recheck_checks` in output.
- `regenerate` (or shorthand `regenerate:<check>`) **never** trusts a 3-way
  text merge — even one without conflict markers. It starts from the new base's
  version and regenerates the matched path(s):
  - **Server (`merge_on_submit` / restack):** When `check` is set and the slice
    has a CI daemon defining that `action.bash` automation in
    `.gitslice/config.yaml`, the server creates the `submit_merge` patchset
    and dispatches the check with `capture_paths`. When the check passes, the
    daemon returns the regenerated file contents in `CheckRunUpdate.captured_files`
    and the server — after strictly validating every path against the landed
    `merge.yaml` — writes back a mechanical `submit_regenerate` patchset, which
    then runs normal and `recheck` checks before submit. Without a CI check/daemon,
    the server returns a `restack_regenerate` conflict directing the author to
    run `gs sync`.
  - **Local (`gs sync`):** When `command` is set (and `--no-regenerate` is not
    passed), `gs sync` applies the updated tree, runs `command` in the rule's
    folder, and uploads the regenerated file contents into the sync patchset.
- `recheck_on_base_change: true` marks hot dependency files (or folder globs
  like `**`): if any matching file changed on the target ref between a
  patchset's `base_commit_id` and `HEAD`, `SubmitChangeset` treats the base as
  stale (`stale_path_base`) even if the changeset did not touch that file —
  triggering `merge_on_submit` rebase + CI re-run (or prompting `gs sync`)
  without invalidating unrelated slices when the global root hash moves.
  Subfolder `.gitslice/config.yaml` (`merge:`) overrides are respected when evaluating base
  changes.

Code: `contracts/mergerules`; `server/service/merge_rules_eval.go`,
`server/service/merge_regenerate_writeback.go`, `server/service/restack_merge.go`,
`server/service/submit_merge.go` (server);
`cli/internal/runnerd/daemon_checks.go` (runner check capture);
`cli/internal/cmd/workspace/sync_plan.go`, `cli/internal/worktree/merge_rules.go` (`gs sync`).

### 7.6 Path-Disjoint Check Carryover, Transient Flake Auto-Retry & Speculative Land Queue

To keep high-velocity landing fast without weakening submit safety:

1. **Path-Disjoint Optimistic Check Carryover** (`server/service/check_reuse.go`,
   `server/service/submit_merge.go`):
   - When a clean mechanical rebase (`SubmitMergeKind` or `RestackKind`,
     including `UpdateChangeset{PatchsetKind: "sync"}` and `Restack`) advances a
     changeset onto a newer target head with identical edits and untouched path
     bases, `EvaluatePathDisjointCarryover` diffs the old and new base trees.
   - Passing checks from the immediate predecessor patchset are carried over
     (tagged with structured `CheckCarryoverMetadata`) **only** when:
     1. Every upstream changed path is strictly path-disjoint from the
        changeset's edited/renamed paths;
     2. Zero sensitive policy/CI/container/build/dependency files changed
        upstream (case-insensitive conservative list including `.gitslice/**`,
        `go.mod`/`go.sum`, `vendor/**`, `Dockerfile*`, `Containerfile*`,
        `Makefile`, `ci/**`, `.github/**`, `package.json`, `pnpm-lock.yaml`,
        etc., plus optional allowlist);
     3. No `.gitslice/config.yaml` (`merge:`) `recheck`/`regenerate` rule fired;
     4. Every required check on the new head passed on the prior patchset (and
        any `"self"` provenance check on a CI-daemon slice remains eligible
        under the check's landed `local_ci` configuration — `trusted` or
        `review`, never `off` — with `local_ci: review` still enforcing
        independent reviewer approval on submit); and
     5. No carried check's `paths:` trigger, subfolder scope, `working_dir`,
        `include:`, or `build:` inputs overlapped upstream changes.
2. **Transient Flake Classification & Bounded Auto-Retry** (`service/flake_retry.go`,
   `service/check_recovery.go`, `service/automation_run_checks.go`):
   - `ClassifyCheckFailure` separates transient infrastructure failures
     (`runner_lost`, `container_startup`, `external_ci_start_timeout` including
     GitHub Actions check-start timeouts, and `transient_network`) from
     deterministic compile/lint/test failures across Go, pytest, jest/vitest,
     tsc, and rustc (matching user log output only on `errored`, never on
     non-zero `failed` test exits).
   - Required checks failing with a classified transient flake enqueue at most
     `MaxAutoRetries` (default `1`) automatic retries per `(changeset, patchset,
     check)` on a bounded async pool off the daemon Connect loop (or via
     `Engine.Rerun` for external automation checks).
3. **Speculative Batched Land Queue with Auto-Bisect** (`service/land_queue.go`,
   `service/service.go`):
   - `ServiceLandQueue` exposes authorized per-`(account, slice, target_ref)`
     async landing (`Submit`, `Cancel`, `Status`, `Wait`, `List`), deriving the
     lane key, edited paths, and submitter from the authenticated context and
     stored changeset.
   - Each lane batches up to `MaxBatchSize` (default `6`) mutually
     path-disjoint changesets, validates the speculative tip, and lands them in
     order. On a real failure without a pinpointed culprit, the lane
     binary-searches `[0..mid)` before `[mid..n)` (landing healthy left entries
     so right validates on the updated head, catching pairwise semantic
     conflicts). Infrastructure errors requeue active entries with exponential
     backoff and never evict innocent changesets.

## 8. Interaction With Overlapping Slices

Overlapping slices do not duplicate files. They project the same global path.

If slice X and slice Y both include `//acme/lib/a.go`, a submit from slice X
that changes `//acme/lib/a.go` updates the accepted global target ref. Slice Y
sees the new content the next time it syncs or fetches its projection.

Conflict checks are path-based, not slice-based:

```text
same global path + stale path predicate -> conflict
different global paths + compatible read/write sets -> can batch
```

The authoring slice controls write authorization, reviewer selection, approvals,
and submit requirements for its changeset. Covering slices affect visibility,
projection invalidation, and conflict reporting only.

## 9. Index Support

Indexes accelerate lookups but do not decide submit correctness. Submit
admission always verifies `path_heads` rows and the latest authoritative slice
definition. `current_path_entities` (gated by `ref_materialized_heads`) can
accelerate initial path-base construction when fresh, falling back to tree
reads otherwise.

## 10. Storage Requirements

Storage supports publishing either one commit or a commit chain with a single
target-ref CAS update. For a batched submit, the metadata transaction is
all-or-nothing:

```text
verify ref still points at H
write C1, C2, C3 metadata
move target_ref from H to C3
write commit_published outbox rows
commit transaction
```

If the CAS compare fails, none of the commits in the batch become reachable
through the target ref.

## 11. User-Facing Blocked States (`submit_blocked_reason` & `submit_blocked_code`)

A changeset's lifecycle `status` stays one of `open`, `pending_publish`,
`submitted`, or `abandoned`. When submit admission is refused, the changeset
remains `open` and records a human-readable `submit_blocked_reason` (exposed on
`Changeset.submit_blocked_reason` in `proto/core/v1/changeset.proto`) alongside
a structured `submit_blocked_code` in PostgreSQL:

| `submit_blocked_code` | Meaning |
|---|---|
| `stale_path_base` | One or more touched paths changed on the target ref since the patchset's base (`path base conflict`). User runs `gs sync` (or slice uses `merge_on_submit`). |
| `requirements_changed` | Authoring slice definition or submit settings changed since the patchset was created, or paths are outside the latest slice definition. |
| `approvals_missing` | Required approvals, required human approvals, path owners, or `.gitslice` approval rules are not yet satisfied on the current patchset. |
| `checks_missing` | One or more required checks have no passing result on the current patchset. |
| `blocked_on_parent` | Dependent changeset cannot submit before its base changeset (`BlockedOnBaseChangeset`). |

When a patchset has unresolved sync/restack conflicts, submit admission also
refuses before path-head CAS (`unresolved patchset conflicts`) until `gs modify`
replaces the patchset.

## 12. Future Work

- **Path locks (`path_locks`)**: explicit administrative path-lock records and `source_path_lock_set_hash` validation during submit admission (the proto fields exist as placeholders, but path-lock enforcement is not yet built).
- **Dependency-derived read sets**: expanding patchset read sets from build/test dependency graphs (generated file inputs, build manifests, API/schema consumers) to turn semantic conflicts into deterministic freshness checks.
- **Approval forwarding across clean rebases**: §7.1 auto-forwarding when a rebase patchset has an identical diff and unchanged submit requirements.
