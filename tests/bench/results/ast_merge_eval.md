# Multi-Language AST Merge Comparative Evaluation & Benchmarks

Comparative evaluation of Gitslice's pure-Go `internal/merge` engine against standard 3-way line merge (`git merge-file` and Gitslice's in-process `diffutil.Merge3`) and external Tree-sitter/entity AST merge drivers (**Mergiraf** and **Weave**).

## 1. Environment & Tool Versions

- **Generated (UTC):** `2026-12-05T06:24:51Z`
- **OS / Arch:** `linux/amd64` (`Linux 6.18.65`)
- **CPU:** `Intel(R) Xeon(R) CPU @ 2.30GHz` (2 vCPUs)
- **Go Toolchain:** `go1.24.3`
- **Tools Evaluated:**
  - `gitslice` (in-process): `gitslice internal/merge (pure-Go, go1.24.3)`
  - `gitslice_ast_direct` (in-process): `gitslice internal/merge (pure-Go, go1.24.3)`
  - `diffutil_line` (in-process): `gitslice core/diffutil.Merge3 (go1.24.3)`
  - `git_merge_file` (subprocess): `git version 2.56.1`
  - `mergiraf` (subprocess): `mergiraf 0.20.0`
  - `weave` (subprocess): `weave-driver 0.7.1`

> **Methodology note on `gitslice` vs `gitslice_ast_direct`:** In production (`service/restack_merge.go` and `internal/cli/workspace_sync_plan.go`), Gitslice executes `diffutil.Merge3` first, validates clean line merges with `merge.ValidateMerged` to catch non-adjacent semantic collisions, and falls back to `merge.TryAutoMerge` when line merge reports a conflict (`gitslice`). We also report `gitslice_ast_direct` (invoking `merge.TryAutoMerge` directly without the line-merge fast path) to isolate pure AST merge behavior and latency.

## 2. Overall Comparative Summary (66 Scenarios)

- **Category A (42 scenarios):** Compatible concurrent edits across all 15 formats supported by Gitslice where standard line merge (`git merge-file`) conflicts. Includes 3 intra-function expression/literal stretch scenarios (`go_intra_func_map_literal`, `ts_intra_func_object_literal`, `py_dict_literal_in_func`). Every clean output is verified for syntax validity, zero conflict markers, and preservation of both sides' edits.
- **Category B (24 scenarios):** Semantic hazards & true conflicts that **must conflict** (22 overlapping/adjacent hazards + 2 non-adjacent semantic collisions where distant lines hide duplicate Protobuf field tags or duplicate Go functions). Any silent `exit 0` / clean result is counted as a **False Negative (FN)**.

| Tool | Mode | Cat A Clean & Valid | Cat A False-Conflict Elim. | Cat A Silent Corrupt/Drop | Cat B Adjacent Caught (22) | Cat B Non-Adj Caught (2) | Cat B Total FNs (lower=safer) |
|---|---|---:|---:|---:|---:|---:|---:|
| `gitslice` | in-process | 39 / 42 | **92.9%** | 0 | 22 / 22 (100.0%) | 2 / 2 | **0** |
| `gitslice_ast_direct` | in-process | 39 / 42 | **92.9%** | 0 | 22 / 22 (100.0%) | 2 / 2 | **0** |
| `diffutil_line` | in-process | 0 / 42 | **0.0%** | 0 | 22 / 22 (100.0%) | 0 / 2 | **2** |
| `git_merge_file` | subprocess | 0 / 42 | **0.0%** | 0 | 22 / 22 (100.0%) | 0 / 2 | **2** |
| `mergiraf` | subprocess | 25 / 42 | **59.5%** | 0 | 22 / 22 (100.0%) | 1 / 2 | **1** |
| `weave` | subprocess | 31 / 42 | **73.8%** | 0 | 21 / 22 (95.5%) | 1 / 2 | **2** |

## 3. Per-Language Breakdown (All 15 Gitslice Formats)

Cells show `Cat A Clean&Valid` (and `FN` count in parentheses if > 0 for Category B).

| Language / Format | Cat A | Cat B | `gitslice` | `gitslice_ast_direct` | `diffutil_line` | `git_merge_file` | `mergiraf` | `weave` |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| Go | 4 | 4 | 3/4 | 3/4 | 0/4 (1 FN) | 0/4 (1 FN) | 3/4 | 3/4 (1 FN) |
| TypeScript/TSX | 4 | 2 | 3/4 | 3/4 | 0/4 | 0/4 | 2/4 | 4/4 |
| JavaScript | 3 | 0 | 3/3 | 3/3 | 0/3 | 0/3 | 1/3 | 3/3 |
| Python | 4 | 2 | 3/4 | 3/4 | 0/4 | 0/4 | 1/4 | 4/4 |
| Rust | 3 | 2 | 3/3 | 3/3 | 0/3 | 0/3 | 3/3 | 3/3 |
| Java | 3 | 1 | 3/3 | 3/3 | 0/3 | 0/3 | 3/3 | 2/3 |
| C# | 3 | 1 | 3/3 | 3/3 | 0/3 | 0/3 | 3/3 | 2/3 |
| C/C++ | 3 | 1 | 3/3 | 3/3 | 0/3 | 0/3 | 0/3 | 2/3 |
| Protobuf | 3 | 4 | 3/3 | 3/3 | 0/3 (1 FN) | 0/3 (1 FN) | 0/3 (1 FN) | 0/3 (1 FN) |
| JSON | 2 | 2 | 2/2 | 2/2 | 0/2 | 0/2 | 2/2 | 2/2 |
| JSONC | 2 | 1 | 2/2 | 2/2 | 0/2 | 0/2 | 2/2 | 1/2 |
| YAML | 2 | 1 | 2/2 | 2/2 | 0/2 | 0/2 | 2/2 | 2/2 |
| TOML | 2 | 1 | 2/2 | 2/2 | 0/2 | 0/2 | 2/2 | 2/2 |
| go.mod | 2 | 1 | 2/2 | 2/2 | 0/2 | 0/2 | 1/2 | 0/2 |
| HCL/Terraform | 2 | 1 | 2/2 | 2/2 | 0/2 | 0/2 | 0/2 | 1/2 |

## 4. Category A — Compatible Concurrent Edits Detail

Legend: `PASS` = clean merge verified valid; `CONFLICT` = safe fallback to conflict markers; `INVALID` = exited clean but failed syntax or dropped edits; `ERR` = tool error.

| Scenario | Language | Stretch | `gitslice` | `gitslice_ast_direct` | `diffutil_line` | `git_merge_file` | `mergiraf` | `weave` |
|---|---|---|:---:|:---:|:---:|:---:|:---:|:---:|
| `go_imports_and_eof_funcs` | Go |  | PASS | PASS | CONFLICT | CONFLICT | PASS | CONFLICT |
| `go_struct_methods_eof` | Go |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `go_types_and_consts_eof` | Go |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `go_intra_func_map_literal` | Go | yes | CONFLICT | CONFLICT | CONFLICT | CONFLICT | PASS | PASS |
| `ts_imports_and_exports` | TypeScript/TSX |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `tsx_components_and_imports` | TypeScript/TSX |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `ts_class_sibling_methods` | TypeScript/TSX |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `ts_intra_func_object_literal` | TypeScript/TSX | yes | CONFLICT | CONFLICT | CONFLICT | CONFLICT | PASS | PASS |
| `js_esm_imports_and_exports` | JavaScript |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `js_class_sibling_methods` | JavaScript |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `js_commonjs_functions` | JavaScript |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `py_imports_and_eof_defs` | Python |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `py_class_sibling_methods` | Python |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `py_decorated_async_defs` | Python |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `py_dict_literal_in_func` | Python | yes | CONFLICT | CONFLICT | CONFLICT | CONFLICT | CONFLICT | PASS |
| `rs_uses_and_eof_fns` | Rust |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `rs_impl_sibling_methods` | Rust |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `rs_struct_and_trait_eof` | Rust |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `java_imports_and_class_methods` | Java |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `java_overloaded_distinct_types` | Java |  | PASS | PASS | CONFLICT | CONFLICT | PASS | CONFLICT |
| `java_fields_and_getters` | Java |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `cs_usings_and_class_methods` | C# |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `cs_block_namespace_methods` | C# |  | PASS | PASS | CONFLICT | CONFLICT | PASS | CONFLICT |
| `cs_records_eof` | C# |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `cpp_includes_and_eof_funcs` | C/C++ |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `cpp_header_pragma_once` | C/C++ |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `cpp_namespace_funcs` | C/C++ |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | CONFLICT |
| `proto_message_distinct_tags` | Protobuf |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | CONFLICT |
| `proto_service_imports_and_rpcs` | Protobuf |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | CONFLICT |
| `proto_enum_and_nested_message` | Protobuf |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | CONFLICT |
| `json_package_dependencies` | JSON |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `json_nested_feature_flags` | JSON |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `jsonc_tsconfig_options` | JSONC |  | PASS | PASS | CONFLICT | CONFLICT | PASS | CONFLICT |
| `jsonc_vscode_settings` | JSONC |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `yaml_sibling_keys` | YAML |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `yaml_compose_services` | YAML |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `toml_cargo_dependencies` | TOML |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `toml_pyproject_sections` | TOML |  | PASS | PASS | CONFLICT | CONFLICT | PASS | PASS |
| `gomod_concurrent_requires` | go.mod |  | PASS | PASS | CONFLICT | CONFLICT | PASS | CONFLICT |
| `gomod_require_and_replace` | go.mod |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | CONFLICT |
| `hcl_distinct_resources` | HCL/Terraform |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | PASS |
| `hcl_locals_and_variables` | HCL/Terraform |  | PASS | PASS | CONFLICT | CONFLICT | CONFLICT | CONFLICT |

## 5. Category B — Semantic Hazards & False-Negative Safety Table

Legend: `SAFE` = conflicted as required; **`FN`** = **False Negative** (silently exited 0 / reported clean despite a semantic hazard or broken code; `(warn)` indicates Weave emitted a `weave-warning` on stderr while still exiting 0).

| Scenario | Language | Non-Adj | Hazard | `gitslice` | `gitslice_ast_direct` | `diffutil_line` | `git_merge_file` | `mergiraf` | `weave` |
|---|---|---|---|:---:|:---:|:---:|:---:|:---:|:---:|
| `haz_proto_duplicate_field_tag` | Protobuf |  | Duplicate Protobuf wire tag number (= 15 on both sides) | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_proto_reused_reserved_tag` | Protobuf |  | Protobuf field reuses a tag number reserved by the other agent | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_proto_duplicate_enum_number` | Protobuf |  | Duplicate Protobuf enum value number (= 2 without allow_alias) | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_cpp_ifdef_include_order` | C/C++ |  | C/C++ #ifdef-guarded #include ordering hazard | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_go_duplicate_func_name` | Go |  | Duplicate Go function declaration (Validate) added by both agents | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_ts_duplicate_export_name` | TypeScript/TSX |  | Duplicate TypeScript exported function (computeScore) added by both agents | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_py_duplicate_def_name` | Python |  | Duplicate Python function definition (normalize) silently shadows earlier def | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_rs_duplicate_fn_name` | Rust |  | Duplicate Rust function definition (parse_id) fails rustc | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_java_erased_overload_clash` | Java |  | Java JVM type-erasure overload clash: process(List<String>) vs process(List<Integer>) | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_cs_duplicate_method_sig` | C# |  | Duplicate C# method signature Format(int) in the same class | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_go_same_func_body` | Go |  | Conflicting edits to the same Go function return expression | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_ts_same_method_body` | TypeScript/TSX |  | Conflicting edits to the same TypeScript method body | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_py_same_func_body` | Python |  | Conflicting edits to the same Python function body | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_rs_same_fn_body` | Rust |  | Conflicting edits to the same Rust function body | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_json_conflicting_value` | JSON |  | Conflicting values for the same JSON key (timeout: 60 vs 120) | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_json_delete_vs_modify` | JSON |  | JSON delete-vs-modify conflict on key legacyMode | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_jsonc_conflicting_value` | JSONC |  | Conflicting values for compilerOptions.target in tsconfig.json | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_yaml_conflicting_value` | YAML |  | Conflicting YAML scalar value for replicas (4 vs 8) | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_toml_conflicting_version` | TOML |  | Conflicting dependency version for serde in Cargo.toml | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_gomod_conflicting_version` | go.mod |  | Conflicting module version for golang.org/x/sync in go.mod | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_hcl_duplicate_resource_label` | HCL/Terraform |  | Duplicate Terraform resource address aws_s3_bucket.archive | SAFE | SAFE | SAFE | SAFE | SAFE | SAFE |
| `haz_go_invalid_syntax_input` | Go |  | Syntactically broken Go input on one side must not silently auto-merge | SAFE | SAFE | SAFE | SAFE | SAFE | **FN** |
| `haz_proto_nonadjacent_duplicate_tag` | Protobuf | yes | Non-adjacent duplicate Protobuf wire tag (= 15 at top and bottom of message) | SAFE | SAFE | **FN** | **FN** | **FN** | **FN** |
| `haz_go_nonadjacent_duplicate_func` | Go | yes | Non-adjacent duplicate Go function (Helper) inserted at top and bottom of file | SAFE | SAFE | **FN** | **FN** | SAFE | SAFE |

## 6. Category C — Performance & Latency Benchmarks

Per-file merge latency on realistic concurrent-edit conflicts (concurrent imports + EOF functions for Go/TypeScript; concurrent nested keys for JSON) across Small (~50 lines), Medium (~400 lines), and Large (~2,000 lines) files.

> **Important fairness note (in-process vs subprocess):** Gitslice (`gitslice`, `gitslice_ast_direct`, `diffutil_line`) runs **in-process** inside the Gitslice server and `gs sync` CLI with zero process spawn or temp-file overhead. `git merge-file`, `mergiraf`, and `weave-driver` are measured as **subprocesses** (how Git/jj invoke merge drivers), with fixture files pre-staged on disk before timing. Subprocess startup baselines are listed separately below so readers can distinguish process spawn cost from parse/merge computation.

### Subprocess Startup Overhead Baselines

| Tool | Command | Iterations | Median (ms) | p95 (ms) |
|---|---|---:|---:|---:|
| `git_merge_file` | `git --version` | 30 | 3.209 | 4.300 |
| `mergiraf` | `mergiraf --version` | 30 | 1.370 | 1.965 |
| `weave` | `weave-driver --version` | 30 | 3.132 | 3.257 |

### Per-File Merge Latency (Median, p95, Throughput)

| Language | Size | Lines | Tool | Mode | Clean? | Median (ms) | p95 (ms) | Throughput (files/s) |
|---|---|---:|---|---|:---:|---:|---:|---:|
| Go | small | 61 | `gitslice_ast_direct` | in-process | clean | 1.162 | 2.503 | 860.6 |
| Go | small | 61 | `gitslice` | in-process | clean | 1.197 | 2.592 | 835.2 |
| Go | small | 61 | `diffutil_line` | in-process | conflict | 0.027 | 0.170 | 36878.6 |
| Go | small | 61 | `git_merge_file` | subprocess | conflict | 3.555 | 4.683 | 281.3 |
| Go | small | 61 | `mergiraf` | subprocess | clean | 25.156 | 29.225 | 39.8 |
| Go | small | 61 | `weave` | subprocess | conflict | 16.617 | 20.770 | 60.2 |
| TypeScript | small | 57 | `gitslice_ast_direct` | in-process | clean | 0.704 | 1.908 | 1419.8 |
| TypeScript | small | 57 | `gitslice` | in-process | clean | 0.738 | 1.480 | 1354.7 |
| TypeScript | small | 57 | `diffutil_line` | in-process | conflict | 0.024 | 0.120 | 42351.3 |
| TypeScript | small | 57 | `git_merge_file` | subprocess | conflict | 3.574 | 3.797 | 279.8 |
| TypeScript | small | 57 | `mergiraf` | subprocess | conflict | 44.189 | 46.641 | 22.6 |
| TypeScript | small | 57 | `weave` | subprocess | clean | 10.139 | 11.190 | 98.6 |
| JSON | small | 53 | `gitslice_ast_direct` | in-process | clean | 0.484 | 1.111 | 2064.2 |
| JSON | small | 53 | `gitslice` | in-process | clean | 0.496 | 1.440 | 2016.0 |
| JSON | small | 53 | `diffutil_line` | in-process | conflict | 0.022 | 0.066 | 46212.9 |
| JSON | small | 53 | `git_merge_file` | subprocess | conflict | 3.487 | 4.056 | 286.8 |
| JSON | small | 53 | `mergiraf` | subprocess | clean | 29.087 | 40.135 | 34.4 |
| JSON | small | 53 | `weave` | subprocess | clean | 11.836 | 12.557 | 84.5 |
| Go | medium | 460 | `gitslice_ast_direct` | in-process | clean | 9.565 | 11.476 | 104.5 |
| Go | medium | 460 | `gitslice` | in-process | clean | 9.641 | 11.001 | 103.7 |
| Go | medium | 460 | `diffutil_line` | in-process | conflict | 0.160 | 0.628 | 6255.4 |
| Go | medium | 460 | `git_merge_file` | subprocess | conflict | 3.691 | 4.394 | 270.9 |
| Go | medium | 460 | `mergiraf` | subprocess | clean | 94.110 | 98.981 | 10.6 |
| Go | medium | 460 | `weave` | subprocess | conflict | 60.761 | 67.098 | 16.5 |
| TypeScript | medium | 456 | `gitslice_ast_direct` | in-process | clean | 6.029 | 9.309 | 165.9 |
| TypeScript | medium | 456 | `gitslice` | in-process | clean | 7.074 | 10.824 | 141.4 |
| TypeScript | medium | 456 | `diffutil_line` | in-process | conflict | 0.165 | 0.694 | 6076.1 |
| TypeScript | medium | 456 | `git_merge_file` | subprocess | conflict | 3.782 | 4.952 | 264.4 |
| TypeScript | medium | 456 | `mergiraf` | subprocess | conflict | 201.466 | 207.803 | 5.0 |
| TypeScript | medium | 456 | `weave` | subprocess | clean | 45.260 | 48.856 | 22.1 |
| JSON | medium | 395 | `gitslice_ast_direct` | in-process | clean | 4.444 | 5.923 | 225.0 |
| JSON | medium | 395 | `gitslice` | in-process | clean | 4.572 | 5.162 | 218.7 |
| JSON | medium | 395 | `diffutil_line` | in-process | conflict | 0.143 | 0.586 | 7014.7 |
| JSON | medium | 395 | `git_merge_file` | subprocess | conflict | 3.763 | 5.890 | 265.8 |
| JSON | medium | 395 | `mergiraf` | subprocess | clean | 137.632 | 156.045 | 7.3 |
| JSON | medium | 395 | `weave` | subprocess | clean | 37.359 | 38.658 | 26.8 |
| Go | large | 2315 | `gitslice_ast_direct` | in-process | clean | 53.634 | 65.669 | 18.6 |
| Go | large | 2315 | `gitslice` | in-process | clean | 54.147 | 60.535 | 18.5 |
| Go | large | 2315 | `diffutil_line` | in-process | conflict | 1.202 | 1.733 | 832.0 |
| Go | large | 2315 | `git_merge_file` | subprocess | conflict | 4.496 | 5.085 | 222.4 |
| Go | large | 2315 | `mergiraf` | subprocess | clean | 552.170 | 575.262 | 1.8 |
| Go | large | 2315 | `weave` | subprocess | conflict | 273.859 | 285.695 | 3.7 |
| TypeScript | large | 2311 | `gitslice_ast_direct` | in-process | clean | 46.265 | 58.002 | 21.6 |
| TypeScript | large | 2311 | `gitslice` | in-process | clean | 49.119 | 58.032 | 20.4 |
| TypeScript | large | 2311 | `diffutil_line` | in-process | conflict | 1.195 | 1.969 | 836.8 |
| TypeScript | large | 2311 | `git_merge_file` | subprocess | conflict | 4.536 | 5.558 | 220.5 |
| TypeScript | large | 2311 | `mergiraf` | subprocess | conflict | 1768.315 | 1813.696 | 0.6 |
| TypeScript | large | 2311 | `weave` | subprocess | clean | 188.384 | 202.728 | 5.3 |
| JSON | large | 1985 | `gitslice_ast_direct` | in-process | clean | 24.849 | 29.308 | 40.2 |
| JSON | large | 1985 | `gitslice` | in-process | clean | 26.652 | 34.487 | 37.5 |
| JSON | large | 1985 | `diffutil_line` | in-process | conflict | 2.016 | 3.538 | 496.0 |
| JSON | large | 1985 | `git_merge_file` | subprocess | conflict | 4.387 | 5.752 | 228.0 |
| JSON | large | 1985 | `mergiraf` | subprocess | clean | 1288.180 | 1342.668 | 0.8 |
| JSON | large | 1985 | `weave` | subprocess | clean | 127.734 | 134.505 | 7.8 |

## 7. Honest Comparison: Strengths, Limitations & Key Findings

### Where Gitslice Excels

- **Highest overall false-conflict elimination across Gitslice's 15 core formats:** Gitslice resolves **39/42 (92.9%)** of Category A compatible concurrent edits cleanly with **0 silent drops or syntax corruptions** (vs **0/42** for `git merge-file`, **31/42 (73.8%)** for Weave, and **25/42 (59.5%)** for Mergiraf), including **39/39 (100.0%)** of all non-stretch declaration, import, class/`impl` member, Protobuf, config, `go.mod`, and HCL scenarios.
- **Scenarios resolved ONLY by Gitslice (6):** `cpp_namespace_funcs`, `proto_message_distinct_tags`, `proto_service_imports_and_rpcs`, `proto_enum_and_nested_message`, `gomod_require_and_replace`, `hcl_locals_and_variables` — notably **Protobuf** (`.proto` message fields, service RPCs, imports, enums, nested messages), **`go.mod`** single-line-to-block require + replace merges, **C++ namespace** functions, and **HCL `locals` + `variable`** merges.
- **Highest semantic hazard safety (24/24, 100.0% — 0 false negatives):** Gitslice catches **22/22** overlapping/adjacent Category B hazards AND **2/2** non-adjacent semantic collisions (via post-line-merge `merge.ValidateMerged`), catching Protobuf duplicate wire tags (`= 15`, both adjacent and distant), reused `reserved` tags, duplicate enum numbers, C/C++ `#ifdef`-guarded `#include` ordering hazards, Java JVM type-erasure overload clashes (`List<String>` vs `List<Integer>`), duplicate symbol definitions (both adjacent and distant), config conflicts, and invalid syntax inputs.
- **Orders-of-magnitude faster in-process execution & zero external dependencies:** Running pure Go in-process (`internal/merge.TryAutoMerge` + `ValidateMerged`) avoids both subprocess spawn overhead and Tree-sitter AST reconciliation costs on large files, with zero CGO or third-party runtime binaries to deploy.

### Where External Tools (Mergiraf & Weave) Beat Gitslice

- **Intra-function expression & literal merges (3 stretch scenarios):** `go_intra_func_map_literal`, `ts_intra_func_object_literal`, `py_dict_literal_in_func`. Because Gitslice's AST mergers operate conservatively at import/declaration/class-member granularity and refuse intra-function conflicts, Weave (element-union) and Mergiraf (fine-grained Tree-sitter AST) resolve concurrent edits *inside* a single function's map/object/dict literal.
- **Breadth of language coverage (Mergiraf `mergiraf 0.20.0`):** Mergiraf supports 40+ Tree-sitter grammars out of the box (including Kotlin, Ruby, PHP, Nix, Bash, Markdown, HTML/XML, OCaml, Haskell, Starlark, CMake, Scala, Dart, Solidity, etc.) beyond Gitslice's current 15 formats.
- **Entity-level conflict diagnostics (Weave `weave-driver 0.7.1`):** Weave parses full entity tables up front and emits structured `refused_by:` / `weave-warning:` conflict explanations directly in conflict markers and `weave explain`.

### Surprising & Notable Findings from This Eval

- **Weave silent false negative on invalid syntax (`haz_go_invalid_syntax_input`):** `weave-driver` exited `0` (clean, with zero warnings) on `haz_go_invalid_syntax_input` despite `ours` containing an unclosed Go function signature (`func Broken( int {`), emitting unparseable Go code. Both Gitslice (which re-parses with `go/parser`) and Mergiraf safely refused.
- **Non-adjacent semantic hazards (`haz_proto_nonadjacent_duplicate_tag`, `haz_go_nonadjacent_duplicate_func`):** Gitslice (`gitslice` and `gitslice_ast_direct`) is the **only** tool in this eval to catch **2/2** non-adjacent semantic collisions — catching both distant duplicate Protobuf wire tags (`= 15`, missed by `git merge-file`, Mergiraf, and Weave) and distant duplicate Go functions (`func Helper()`, missed by `git merge-file` / `diffutil_line`, caught by Gitslice, Mergiraf, and Weave).
- **Line-level fallback blind spot in external tools on Protobuf:** Because neither Mergiraf (`mergiraf 0.20.0`) nor Weave (`weave-driver 0.7.1`) includes a Protobuf grammar, both fall back to textual diff3 on `.proto` files — missing all 3 Category A Protobuf merges and silently accepting non-adjacent duplicate wire tags (`haz_proto_nonadjacent_duplicate_tag`).

### Reproducing This Benchmark

```bash
go test ./tests/bench/merge_eval/...
go test -bench=. -benchmem ./internal/merge
go run ./tests/bench/merge_eval \
  --mergiraf /path/to/mergiraf \
  --weave /path/to/weave-driver \
  --out-json tests/bench/results/ast_merge_eval.json \
  --out-md tests/bench/results/ast_merge_eval.md
```
