---
title: "Fail-Safe AST Merge Across 48 Languages for Parallel Coding Agents"
dek: "Line-based diff3 turns parallel coding agents into a false-conflict factory. Gitslice now runs pure-Go AST merge across 48 languages on server and CLI — 42/42 clean, 0 false negatives."
date: 2026-12-05
category: Agents
tags:
  - agents
  - merge
  - benchmarks
keywords:
  - Gitslice
  - AST merge coding agents
  - semistructured merge benchmark
  - Mergiraf vs Weave vs Gitslice
  - pure Go AST merge
  - three-way merge conflict resolution
  - Protobuf merge conflict
  - parallel coding agents source control
  - gitslice merge.yaml
imageAlt: "Fail-Safe AST Merge Across 48 Languages for Parallel Coding Agents: 42/42 clean merges, 0 false negatives, pure-Go server and CLI execution in Gitslice"
highlights:
  - 42/42 Clean · 0 False Negatives
  - 48 Languages · Zero CGO
  - Server + CLI + merge.yaml
---

Spin up ten coding agents on the same repository and line-based `diff3` stops behaving like a safety net and starts behaving like a traffic jam. Agent A adds `"strings"` to an import block and appends `func Shout()` at the end of `handler.go`. Agent B adds `"time"` to the same import block and appends `func Timestamped()` at the end of the exact same file. Semantically, the two changes do not touch a single shared symbol. Textually, their hunks collide on adjacent lines — and standard three-way merge halts both changesets with `<<<<<<<` markers.

This is not an edge case. Empirical studies of agent-authored pull requests (AgenticFlict) found that **27.67% of agent PRs hit textual merge conflicts**, heavily concentrated in import blocks, barrel exports, registration tables, and end-of-file helper additions. At the other extreme, empirical evaluations of aggressive full-AST merging (such as MergirafSemi) surfaced the mirror-image trap: pushing syntax-tree merging too far lowers false positives at the cost of **spiking false negatives** — silently accepting merges that break compilation or corrupt program semantics.

External client-side Git merge drivers like **Mergiraf** and **Weave** are great steps forward for raw Git and Jujutsu repositories, but they only solve half the problem for agent fleets:

- Every developer machine, container image, and CI runner has to install and pin native Tree-sitter / Rust binaries and wire `.gitattributes` rules.
- Client-side drivers **do not run on the server** during concurrent `merge_on_submit` landing or stacked changeset `Restack` — which is precisely where parallel coding agents collide.

Today, Gitslice ships **fail-safe, pure-Go semistructured AST merge across 48 language and format families (90+ file extensions and canonical filenames)** with **zero CGO and zero external parser dependencies**. The exact same engine runs in-process on both the Gitslice server (`merge_on_submit` and `Restack`) and the `gs sync` CLI, guarded by post-merge semantic validation and configurable per-folder in [`.gitslice/merge.yaml`](/doc/config#merge).

```metrics
title: Comparative Eval Results (66 Scenarios, 15 Core Evaluated Formats)
items:
  - label: Cat A False-Conflict Elim.
    value: "42 / 42"
    detail: "100.0% clean & syntax-valid (0 corrupt/dropped; vs 31/42 Weave, 25/42 Mergiraf, 0/42 git)"
    accent: emerald
  - label: Cat B Semantic Hazards Caught
    value: "24 / 24"
    detail: "0 false negatives (22/22 adjacent + 2/2 non-adjacent; only tool at 0 FNs)"
    accent: sky
  - label: Pure-Go Language Coverage
    value: "48 Families"
    detail: "90+ extensions & filenames, zero CGO, zero external parser binaries"
    accent: violet
  - label: In-Process Median Latency
    value: "0.48–53 ms"
    detail: "53–2,315 lines across Go, TS, JSON (4x–46x faster than external drivers on large files)"
    accent: amber
```

## 1. How the fail-safe merge pipeline works

Most merge tools treat structural merging as an all-or-nothing gamble: either stick with blind line diffing, or hand the entire file to a generic tree-reconciliation algorithm and hope nothing breaks. Gitslice uses a four-stage **fail-safe pipeline** that keeps the microsecond fast path for disjoint edits while refusing to trust *even a clean line merge* until language invariants hold:

```mermaid
flowchart LR
  Input["3-Way Inputs\nbase · ours · theirs"] --> Policy["Check .gitslice/merge.yaml\nfail | line | ast | union | newest | ours | regenerate"]
  Policy --> Line["Fast Path\n3-Way Line Merge"]
  Line -- "textually clean" --> Guard["ValidateMerged\nPost-Line-Merge Hazard Guard"]
  Line -- "line overlap" --> AST["TryAutoMerge\n48-Family Pure-Go AST Fallback"]
  AST -- "merged" --> Guard
  Guard -- "valid" --> Clean["Clean Merge\n(+ optional recheck CI)"]
  AST -- "ambiguous / unsafe" --> Hunks["Structured ConflictHunks\nstart_line · end_line · base · ours · theirs · symbol"]
  Guard -- "semantic hazard" --> Hunks
```

Each stage has a single, strict responsibility:

1. **Line-merge fast path:** Disjoint edits to the same file take microseconds in-process.
2. **Post-line-merge semantic hazard guard (`ValidateMerged`):** Even when 3-way line merge exits cleanly with zero overlapping lines, Gitslice validates that the combined output did not introduce a syntax error or file-wide semantic collision that was absent in `base` — such as distant duplicate Protobuf wire tags, duplicate top-level symbol declarations, duplicate config keys, or conflicting `go.sum` hashes. If a hazard is found, the clean line merge is **rejected** and converted into a structured conflict carrying the exact hazard reason.
3. **Fail-safe structural fallback (`TryAutoMerge`):** When lines overlap and `.gitslice/merge.yaml` allows AST merging (the default), Gitslice runs a deterministic pure-Go merger for that format covering:
   - **Imports & module headers:** Go `import (...)`, TypeScript/JS `import` / `import type` / barrel exports, Python `import` / `from ... import` (keeping `from __future__` first), Rust `use` trees, Java `import`, C# `using`, C/C++ unguarded `#include`s, and sibling language imports.
   - **Top-level declarations & container members:** Distinct functions, methods, structs, enums, traits, `class` / `interface` / `impl` / `namespace` / `contract` members, with attached doc comments, attributes, and decorators.
   - **Safe intra-function keyed literals:** Concurrent additions or edits of distinct keys inside a single Go map/struct literal, TypeScript/JS object literal, or Python dict literal — **only** when everything outside that single literal in the function is identical across `base`, `ours`, and `theirs` (rejecting spreads, computed keys, duplicate keys, reordering, or conflicting values).
   - **Schemas, build files, and configs:** Protobuf (`.proto`), JSON, JSONC (`tsconfig.json`, `.vscode/*.json`), YAML, TOML, `go.mod`, `go.sum`, HCL/Terraform, Starlark/Bazel/Buck (`BUILD`, `WORKSPACE`, `.bzl`), GNU Make, CMake, pip `requirements*.txt`, INI, Java `.properties`, XML/XHTML, HTML, and Markdown.
   - Every candidate output from `TryAutoMerge` is re-parsed and verified by `ValidateMerged` before returning clean. Anything ambiguous fails safe to conflict markers.
4. **Symbol-enriched structured `ConflictHunk`s:** When a genuine conflict remains, Gitslice does not force agents to scrape raw `<<<<<<<` text out of a 2,000-line file. Every unresolved conflict carries bounded, symbol-enriched `ConflictHunk` entries (`start_line`, `end_line`, `base`, `ours`, `theirs`, and enclosing `symbol`) across `PatchsetConflict`, `gs sync --json`, and the MCP `get_changeset` tool:

```json title=gs-sync-conflict.json
{
  "path": "pkg/auth/validate.go",
  "conflict_class": "content",
  "hunks": [
    {
      "start_line": 9,
      "end_line": 12,
      "symbol": "Validate",
      "base": "func Validate(token string) bool {\n\treturn len(token) > 8\n}",
      "ours": "func Validate(token string) bool {\n\treturn len(token) > 10\n}",
      "theirs": "func Validate(token string) bool {\n\treturn len(token) > 32\n}"
    }
  ]
}
```

### 48 language and format families — zero CGO, zero external binaries

Because Gitslice runs this engine inside both a multi-tenant server and a single static `gs` CLI binary across Linux, macOS, and Windows, dragging in C/Rust Tree-sitter shared libraries was a non-starter. Every parser and structural merger is written in **pure Go** (`CGO_ENABLED=0`), giving full parity with Mergiraf's 47 supported languages plus Weave's Swift, plus Protobuf and JSONC:

- **Core systems & app languages:** Go, TypeScript/TSX, JavaScript/JSX, Python (`.py`/`.pyi`), Rust, Java, C#, C/C++ (`.c`/`.h`/`.cc`/`.cpp`/`.hpp`).
- **Brace & JVM/mobile/contract languages:** Kotlin (`.kt`/`.kts`), Swift, Dart, Scala (`.scala`/`.sbt`), PHP, Solidity, Gleam, QML, SystemVerilog (`.sv`/`.svh`), Devicetree Source (`.dts`).
- **Scripting, scientific & functional languages:** Ruby, Elixir (`.ex`/`.exs`), Lua, Bash/Shell (`PKGBUILD`), R (`.Rprofile`), MATLAB, Fortran (`.f`/`.for`/`.f90`), Haskell, OCaml (`.ml`/`.mli`), Erlang (`.erl`/`.hrl`), Scheme, Nix.
- **Schemas, build systems, configs & markup:** Protobuf, JSON, JSONC, YAML, TOML, `go.mod`, `go.sum`/`go.work.sum`, HCL/Terraform (`.tf`/`.hcl`/`.tfvars`), Starlark/Bazel/Buck (`BUILD`, `WORKSPACE`, `BUCK`, `.bzl`), GNU Make, CMake, pip `requirements*.txt`, INI, Java `.properties`, XML/XHTML, HTML, and Markdown.

## 2. Five real failure modes that line merge and naive AST drivers miss

Reducing false conflicts is only impressive if you **never** increase silent corruptions. Here are five real failure modes from our safety suite that explain why Gitslice pairs conservative structural merging with `ValidateMerged`.

### 1. Distant Protobuf wire-tag collision (missed by `git`, Mergiraf, and Weave)

Two agents add new fields to the same `message Profile` — Agent A inserts `nickname = 15` near the top of the message, and Agent B appends `handle = 15` at the bottom:

```protobuf title=proto/acme/v1/profile.proto
message Profile {
  string id = 1;
  string nickname = 15; // ← added by Agent A (line 7)
  string email = 2;
  string name = 3;
  string org = 4;
  string role = 5;
  string timezone = 6;
  string locale = 7;
  string bio = 8;
  string handle = 15;   // ← added by Agent B (line 16)
}
```

Because lines 7 and 16 are nine lines apart, 3-way line merge succeeds cleanly with zero conflict markers. Neither Mergiraf `0.20.0` nor Weave `0.7.1` ships a Protobuf grammar, so **both fall back to textual `diff3` and exit `0`**, silently emitting an invalid `.proto` schema with duplicate wire tag `15`. Gitslice's `ValidateMerged` inspects the combined message, detects the duplicate field tag `= 15` (and also catches reused `reserved` tags, `oneof` tag collisions, and duplicate enum numbers without `allow_alias`), and refuses the merge.

### 2. Syntactically broken input silently accepted by Weave `0.7.1`

What happens if one agent accidentally introduces a syntax error in a file that overlaps with another agent's edit?

```go title=pkg/broken/parse.go
// Agent A (ours) — unclosed parameter list and brace
func Broken( int {
	return 2

// Agent B (theirs) — valid function appended at EOF
func Valid() int {
	return 3
}
```

In our evaluation (`haz_go_invalid_syntax_input`), `weave-driver 0.7.1` exited `0` (clean, with **zero warnings** on stderr) and silently emitted unparseable Go code combining both fragments. Gitslice (which parses with Go's standard `go/parser` and re-parses after merge) and Mergiraf both safely refused and returned a conflict.

### 3. Java JVM type-erasure overload clash

Two agents add sibling overloads to `Processor.java`:

```java title=src/main/java/com/acme/Processor.java
// Agent A (ours)
public int process(List<String> items) {
    return items.size();
}

// Agent B (theirs)
public int process(List<Integer> items) {
    return items.stream().mapToInt(Integer::intValue).sum();
}
```

To a naive source-text matcher, `process(List<String>)` and `process(List<Integer>)` look like distinct method signatures. On the JVM, generic type arguments erase to the exact same descriptor — `process(List)` — and `javac` fails the build. Gitslice keys Java methods by their **erased JVM signature** so valid overloads (`process(String)` vs `process(int)`) merge cleanly while erasure clashes safely conflict.

### 4. C/C++ `#ifdef`-guarded `#include` ordering hazard

Sorting or deduplicating `#include` lines works great in Go or Java, and quietly breaks C/C++ whenever preprocessor macros control header behavior:

```cpp title=src/platform.cpp
// Agent A (ours)
#define USE_CUSTOM_ALLOC 1
#ifdef USE_CUSTOM_ALLOC
#include <cstdlib>
#endif
#include <cstdint>

// Agent B (theirs)
#ifdef USE_FAST_PATH
#include <cstring>
#endif
#include <cstdint>
```

Reordering `#include` directives across `#define` / `#ifdef` blocks can silently change macro expansion or ABI layout. Gitslice merges contiguous unguarded `#include` runs cleanly and immediately refuses any header merge containing conditional preprocessor guards.

### 5. `go.sum` checksum disagreement

Blind line-union merging on `go.sum` handles disjoint module additions, until two branches disagree on the cryptographic hash for the **same** `(module, version)` pair:

```text title=go.sum
# Agent A (ours)
example.com/crypto v1.4.0 h1:AAA111...=

# Agent B (theirs)
example.com/crypto v1.4.0 h1:BBB222...=
```

A naive union emits both lines or picks one silently — a supply-chain hazard. Gitslice's structural `go.sum` merger sorts and deduplicates disjoint `(module, version)` entries cleanly, and strictly refuses whenever two branches disagree on the checksum for an identical module version.

## 3. Comparative evaluation: 66 scenarios against `git`, Mergiraf, and Weave

We built a reproducible 66-scenario benchmark harness (`tests/bench/merge_eval`) comparing Gitslice's pure-Go engine against standard 3-way line merge (`git merge-file` and Gitslice's in-process `diffutil.Merge3`) and external AST/entity drivers (**Mergiraf `0.20.0`** and **Weave `weave-driver 0.7.1`**):

- **Category A (42 scenarios):** Compatible concurrent edits across 15 core evaluated formats (Go, TypeScript/TSX, JavaScript, Python, Rust, Java, C#, C/C++, Protobuf, JSON, JSONC, YAML, TOML, `go.mod`, HCL/Terraform) where standard line merge conflicts **42/42 times**. Includes 3 intra-function keyed-literal stretch scenarios (`go_intra_func_map_literal`, `ts_intra_func_object_literal`, `py_dict_literal_in_func`). Every clean output is verified for syntax validity, zero conflict markers, and preservation of both sides' edits.
- **Category B (24 scenarios):** True conflicts and semantic hazards that **must conflict** — 22 overlapping/adjacent hazards plus 2 non-adjacent semantic collisions (distant duplicate Protobuf tag `= 15` and distant duplicate Go `func Helper()`). Any silent `exit 0` clean output counts as a **False Negative (FN)**.

```compare
title: Overall Comparative Summary (66 Scenarios — Linux amd64, Go 1.24.3)
columns: [Tool, Mode, Cat A Clean & Valid, False-Conflict Elim., Silent Corrupt, Cat B Adjacent (22), Cat B Non-Adj (2), Cat B Total FNs]
rows:
  - ["`gitslice` (full pipeline)", "in-process", "**42 / 42**", "**100.0%**", "0", "22 / 22 (100.0%)", "**2 / 2**", "**0**"]
  - ["`gitslice_ast_direct`", "in-process", "**42 / 42**", "**100.0%**", "0", "22 / 22 (100.0%)", "**2 / 2**", "**0**"]
  - ["`weave` (`weave-driver 0.7.1`)", "subprocess", "31 / 42", "73.8%", "0", "21 / 22 (95.5%)", "1 / 2", "2"]
  - ["`mergiraf` (`mergiraf 0.20.0`)", "subprocess", "25 / 42", "59.5%", "0", "22 / 22 (100.0%)", "1 / 2", "1"]
  - ["`git_merge_file` (`git 2.56.1`)", "subprocess", "0 / 42", "0.0%", "0", "22 / 22 (100.0%)", "0 / 2", "2"]
  - ["`diffutil_line`", "in-process", "0 / 42", "0.0%", "0", "22 / 22 (100.0%)", "0 / 2", "2"]
```

Three results stand out from the per-scenario matrix:

1. **42/42 clean with 0 silent drops and 0 false negatives:** Gitslice resolves all **39/39** declaration, import, class/`impl`/namespace, Protobuf, config, `go.mod`, and HCL scenarios *plus* all **3/3** intra-function keyed-literal stretch scenarios (`go_intra_func_map_literal`, `ts_intra_func_object_literal`, `py_dict_literal_in_func`) — while remaining the **only** tool to catch **24/24** Category B hazards (**0 FNs**).
2. **Six scenarios resolved exclusively by Gitslice:** `proto_message_distinct_tags`, `proto_service_imports_and_rpcs`, `proto_enum_and_nested_message`, `gomod_require_and_replace` (single-line-to-block `require` + `replace` merge), `cpp_namespace_funcs`, and `hcl_locals_and_variables`. Neither Mergiraf nor Weave resolved any of these six.
3. **Why Weave and Mergiraf differed on the remaining cases:** Mergiraf `0.20.0` was conservative on TypeScript/JS/Python EOF additions (`25/42`, `0` adjacent FNs, `1` non-adjacent FN on Protobuf). Weave `0.7.1` resolved more EOF and class-method cases (`31/42`), including all 3 keyed-literal stretch cases, but missed Java distinct overloads, C# block namespaces, `go.mod`, JSONC `tsconfig.json`, and Protobuf — and recorded **2 FNs** (`haz_go_invalid_syntax_input` and `haz_proto_nonadjacent_duplicate_tag`).

## 4. Performance and latency benchmarks

Server-side `merge_on_submit` and stacked `Restack` sit directly on the submit critical path. We measured per-file merge latency on realistic concurrent conflicts (concurrent imports + EOF functions for Go and TypeScript; concurrent nested keys for JSON) across **Small (~55 lines)**, **Medium (~400–460 lines)**, and **Large (~2,000–2,315 lines)** files on a 2-vCPU Linux `amd64` machine (`Intel Xeon @ 2.30GHz`, `go1.24.3`).

```callout
type: note
title: "Fairness Disclosure: In-Process vs. Subprocess Measurement"
body: "Gitslice (`gitslice`, `gitslice_ast_direct`, `diffutil_line`) runs **in-process** inside the Gitslice server and `gs sync` CLI with zero process spawn or temp-file I/O. `git merge-file`, `mergiraf`, and `weave-driver` are measured as **subprocesses** (how Git and Jujutsu invoke merge drivers), with fixture files pre-staged on disk before timing. Measured 30-iteration subprocess startup baselines (`--version`) were **1.340 ms** median for `mergiraf`, **3.159 ms** for `git`, and **3.161 ms** for `weave-driver`. On small files, startup accounts for part of the gap; on medium and large files (40–1,689 ms), parse and tree-reconciliation time dominates completely."
```

```bar-chart
title: Large-File Merge Latency (~2,000–2,315 Lines, Median ms — Log Scale)
subtitle: Realistic concurrent imports/EOF functions (Go, TS) and nested keys (JSON); lower is better
unit: ms
scale: log
items:
  - label: Go (2,315 lines) — Gitslice (in-process, clean)
    value: 53.323
    display: "53.3 ms (18.8 files/s)"
    highlight: true
    note: 5x faster than Weave (which conflicted) and 10.2x faster than Mergiraf
  - label: Go (2,315 lines) — Weave 0.7.1 (subprocess, conflict)
    value: 267.732
    display: "267.7 ms (3.7 files/s)"
    note: Includes ~3.2 ms startup; reported conflict on concurrent import + EOF
  - label: Go (2,315 lines) — Mergiraf 0.20.0 (subprocess, clean)
    value: 544.890
    display: "544.9 ms (1.8 files/s)"
    note: Includes ~1.3 ms startup; Tree-sitter parse + AST reconciliation
  - label: TypeScript (2,311 lines) — Gitslice (in-process, clean)
    value: 44.628
    display: "44.6 ms (22.4 files/s)"
    highlight: true
    note: 4.3x faster than Weave and 37.8x faster than Mergiraf
  - label: TypeScript (2,311 lines) — Weave 0.7.1 (subprocess, clean)
    value: 190.630
    display: "190.6 ms (5.2 files/s)"
    note: Clean merge via entity table
  - label: TypeScript (2,311 lines) — Mergiraf 0.20.0 (subprocess, conflict)
    value: 1688.622
    display: "1,688.6 ms (0.6 files/s)"
    note: Full Tree-sitter reconciliation before falling back to conflict
  - label: JSON (1,985 lines) — Gitslice (in-process, clean)
    value: 26.595
    display: "26.6 ms (37.6 files/s)"
    highlight: true
    note: 4.8x faster than Weave and 46.5x faster than Mergiraf
  - label: JSON (1,985 lines) — Weave 0.7.1 (subprocess, clean)
    value: 126.767
    display: "126.8 ms (7.9 files/s)"
    note: Clean merge
  - label: JSON (1,985 lines) — Mergiraf 0.20.0 (subprocess, clean)
    value: 1236.458
    display: "1,236.5 ms (0.8 files/s)"
    note: Clean merge
```

Here is the complete Small, Medium, and Large breakdown (median latency and throughput):

```compare
title: Per-File Merge Latency & Throughput Across File Sizes
columns: [File (Lines), Tool, Mode, Outcome, Median (ms), p95 (ms), Throughput]
rows:
  - ["Go small (61)", "`gitslice`", "in-process", "clean", "**1.232**", "3.090", "**811.4 /s**"]
  - ["Go small (61)", "`git merge-file`", "subprocess", "conflict", "3.529", "4.333", "283.3 /s"]
  - ["Go small (61)", "`weave`", "subprocess", "conflict", "16.063", "19.439", "62.3 /s"]
  - ["Go small (61)", "`mergiraf`", "subprocess", "clean", "25.370", "28.085", "39.4 /s"]
  - ["TS small (57)", "`gitslice`", "in-process", "clean", "**0.650**", "1.316", "**1,537.6 /s**"]
  - ["TS small (57)", "`git merge-file`", "subprocess", "conflict", "3.349", "3.569", "298.6 /s"]
  - ["TS small (57)", "`weave`", "subprocess", "clean", "13.124", "14.786", "76.2 /s"]
  - ["TS small (57)", "`mergiraf`", "subprocess", "conflict", "42.933", "49.424", "23.3 /s"]
  - ["JSON small (53)", "`gitslice`", "in-process", "clean", "**0.475**", "1.387", "**2,105.5 /s**"]
  - ["JSON small (53)", "`git merge-file`", "subprocess", "conflict", "3.448", "3.796", "290.0 /s"]
  - ["JSON small (53)", "`weave`", "subprocess", "clean", "11.412", "12.174", "87.6 /s"]
  - ["JSON small (53)", "`mergiraf`", "subprocess", "clean", "29.604", "36.192", "33.8 /s"]
  - ["Go medium (460)", "`gitslice`", "in-process", "clean", "**11.703**", "18.220", "**85.4 /s**"]
  - ["Go medium (460)", "`git merge-file`", "subprocess", "conflict", "4.210", "8.333", "237.5 /s"]
  - ["Go medium (460)", "`weave`", "subprocess", "conflict", "65.191", "77.313", "15.3 /s"]
  - ["Go medium (460)", "`mergiraf`", "subprocess", "clean", "101.202", "205.908", "9.9 /s"]
  - ["TS medium (456)", "`gitslice`", "in-process", "clean", "**8.385**", "16.798", "**119.3 /s**"]
  - ["TS medium (456)", "`git merge-file`", "subprocess", "conflict", "4.019", "7.609", "248.8 /s"]
  - ["TS medium (456)", "`weave`", "subprocess", "clean", "41.172", "46.435", "24.3 /s"]
  - ["TS medium (456)", "`mergiraf`", "subprocess", "conflict", "220.559", "302.707", "4.5 /s"]
  - ["JSON medium (395)", "`gitslice`", "in-process", "clean", "**5.351**", "7.723", "**186.9 /s**"]
  - ["JSON medium (395)", "`git merge-file`", "subprocess", "conflict", "4.008", "7.374", "249.5 /s"]
  - ["JSON medium (395)", "`weave`", "subprocess", "clean", "37.117", "41.070", "26.9 /s"]
  - ["JSON medium (395)", "`mergiraf`", "subprocess", "clean", "148.803", "177.731", "6.7 /s"]
  - ["Go large (2,315)", "`gitslice`", "in-process", "clean", "**53.323**", "65.251", "**18.8 /s**"]
  - ["Go large (2,315)", "`git merge-file`", "subprocess", "conflict", "4.435", "5.457", "225.5 /s"]
  - ["Go large (2,315)", "`weave`", "subprocess", "conflict", "267.732", "282.740", "3.7 /s"]
  - ["Go large (2,315)", "`mergiraf`", "subprocess", "clean", "544.890", "583.104", "1.8 /s"]
  - ["TS large (2,311)", "`gitslice`", "in-process", "clean", "**44.628**", "53.087", "**22.4 /s**"]
  - ["TS large (2,311)", "`git merge-file`", "subprocess", "conflict", "4.571", "6.022", "218.8 /s"]
  - ["TS large (2,311)", "`weave`", "subprocess", "clean", "190.630", "210.235", "5.2 /s"]
  - ["TS large (2,311)", "`mergiraf`", "subprocess", "conflict", "1,688.622", "1,776.090", "0.6 /s"]
  - ["JSON large (1,985)", "`gitslice`", "in-process", "clean", "**26.595**", "31.520", "**37.6 /s**"]
  - ["JSON large (1,985)", "`git merge-file`", "subprocess", "conflict", "4.307", "5.121", "232.2 /s"]
  - ["JSON large (1,985)", "`weave`", "subprocess", "clean", "126.767", "136.663", "7.9 /s"]
  - ["JSON large (1,985)", "`mergiraf`", "subprocess", "clean", "1,236.458", "1,316.206", "0.8 /s"]
```

Notice also how cheap Gitslice's line-merge fast path is: `diffutil_line` runs in **0.022–1.504 ms** in-process, so non-conflicting files barely notice the merge step, and `gitslice` (full pipeline) tracks within a couple milliseconds of `gitslice_ast_direct` even on 2,300-line files.

## 5. Per-folder merge policy control in `.gitslice/merge.yaml`

No single merge strategy fits every directory in a production monorepo. You want automatic AST merging for application code, deterministic regeneration for lockfiles, strict line-only merging for fragile legacy modules, and **zero** automatic merging on SQL migrations or security policies.

Gitslice lets you declare per-folder and per-path policies right beside your code in [`.gitslice/merge.yaml`](/doc/config#merge):

```yaml title=.gitslice/merge.yaml
version: 1
rules:
  # Never auto-merge SQL migrations when both sides touched the file
  - paths: ["migrations/**"]
    merge: fail

  # Opt out of AST fallback for directories that require strict line-only diff3
  - paths: ["crypto/**", "strict/**"]
    merge: line
    recheck: ["unit"]

  # Regenerate lockfiles instead of trusting text merges; re-check if base moves
  - paths: ["**/package-lock.json"]
    merge: regenerate:regen-lockfile
    command: "npm install --package-lock-only"
    recheck: ["web-build"]
    recheck_on_base_change: true

  # Hot-file strategies for generated artifacts and append-style manifests
  - paths: ["**/*.pb.go"]
    merge: newest
  - paths: ["docs/generated/**"]
    merge: ours
  - paths: ["testdata/snapshots.txt"]
    merge: union

  # Default: 3-way line merge + 48-language AST fallback + post-merge CI check
  - paths: ["**"]
    merge: ast
    recheck: ["unit"]
```

Four design rules keep merge policy safe under concurrent agent traffic:

- **Nearest `.gitslice/merge.yaml` wins, first matching rule applies:** A parent folder can set `merge: line` across an entire subtree while a specific subfolder overrides back to `merge: ast` (or vice versa).
- **Always read from the landed base:** A changeset can never edit `.gitslice/merge.yaml` to weaken the rules governing its own merge.
- **Identical semantics on server and CLI:** `merge: ast`, `merge: line`, `merge: fail`, `merge: regenerate`, `merge: union`, `merge: newest`, and `merge: ours` all execute consistently across `merge_on_submit`, `Restack`, and local `gs sync`.
- **CI `recheck` closes the semantic loop:** Pairing `merge: ast` or `merge: recheck` with `recheck: [...]` guarantees that [required CI checks](/doc/automations#check-actions) verify the combined post-merge tree before it lands on `main`.

## 6. Honest limitations (and where Mergiraf and Weave still shine)

We prefer being blunt about what structural merging cannot do:

- **Arbitrary intra-function logic edits (outside keyed literals):** While Gitslice safely merges concurrent edits inside uniquely keyed map, object, and dict literals when everything else in the function is unchanged, it **intentionally refuses** arbitrary intra-function statement or expression merges (two agents rewriting control flow inside the same function body). Fine-grained Tree-sitter tools like Mergiraf can attempt deeper statement-level merges, trading off higher false-negative risk.
- **Cross-file semantic conflicts:** No single-file AST merger — Gitslice, Mergiraf, or Weave — can detect when Agent A changes a function's parameter list in `auth.go` while Agent B adds a call using the old signature in `handler.go`. That is why Gitslice treats AST merge as a **conflict-reduction layer, never a replacement for CI**: required checks and `.gitslice/merge.yaml` `recheck: [...]` remain the final correctness gate.
- **Standalone Git/Jujutsu workflows and `weave explain`:** If your team is working directly on raw Git or Jujutsu without Gitslice, Mergiraf and Weave run as drop-in `.gitattributes` client drivers, and Weave additionally offers standalone CLI `weave explain` diagnostics and inline `refused_by:` / `weave-warning:` markers. Inside Gitslice, the same role is filled natively by symbol-enriched `ConflictHunk`s in `PatchsetConflict`, `gs sync --json`, and MCP `get_changeset`.

## 7. Try it and reproduce the benchmark

AST merge is **enabled by default** on both the Gitslice server (`merge_on_submit` and `Restack`) and the `gs` CLI (`gs sync`). No `.gitattributes`, no Tree-sitter installation, and no client-side plugins to configure:

```bash
# Enable server-side auto-merge on submit for an active multi-agent slice
gs slice update acme/backend --merge-on-submit on

# Validate your folder's .gitslice/merge.yaml before landing
gs validate --kind merge

# Inspect symbol-enriched conflict hunks as JSON when a true conflict remains
gs sync --json
```

Want to verify every number in this post on your own hardware? The entire 66-scenario corpus and latency harness live in the open-source Gitslice repository:

```bash
# Run all 66 corpus invariants (asserts 42/42 Cat A and 24/24 = 0 FNs Cat B)
go test -count=1 ./tests/bench/merge_eval/...

# Run in-process Go microbenchmarks
go test -bench=. -benchmem ./internal/merge

# Re-run the full comparative benchmark against Mergiraf and Weave
go run ./tests/bench/merge_eval \
  --mergiraf /path/to/mergiraf \
  --weave /path/to/weave-driver \
  --out-json tests/bench/results/ast_merge_eval.json \
  --out-md tests/bench/results/ast_merge_eval.md
```

Read the [`.gitslice/merge.yaml` Config Reference](/doc/config#merge), [Submit Lifecycle & Merge Policies](/doc/concepts#submit-lifecycle), [Automations & Required CI Checks](/doc/automations#check-actions), [Agents & MCP Guide](/doc/agents#mcp), and [CLI Changeset Reference](/doc/cli#changesets) — and pair AST merge with [Copy-on-Write Workspaces](/blogs/cow-shared-storage-workspaces) and [Coding Agents in Large Codebases](/blogs/agent-harnesses-in-large-codebases) to run parallel coding agents without drowning in false conflicts.
