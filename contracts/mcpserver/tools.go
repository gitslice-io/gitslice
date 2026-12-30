package mcpserver

import (
	"bytes"
	"context"
	"path"
	"strings"
	"unicode/utf8"

	"google.golang.org/grpc"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	mcpReadMaxBytes    = 512 << 10
	mcpListMaxEntries  = 2000
	mcpSearchMaxFiles  = 10000
	mcpSearchFileBytes = 1 << 20
	mcpSearchBatch     = 200
	mcpSearchLineChars = 300
	mcpDefaultMatches  = 100
	mcpMaxMatches      = 1000
	mcpDefaultHistory  = 20
	mcpMaxHistory      = 200
	mcpMaxEditsPerCall = 500
)

// ReadTarget names a remote file to prefetch into the object cache.
type ReadTarget struct {
	Path        string
	ContentHash string
	Size        int64
}

// BackendDeps configures an MCP tool Backend.
type BackendDeps struct {
	Conn              *grpc.ClientConn
	Slices            SliceClient
	Repo              RepositoryClient
	Changesets        ChangesetClient
	LandQueue         LandQueueClient // optional; enables queue-first land_changeset (also auto-detected on Changesets or Conn)
	Checks            CheckClient
	Workflows         WorkflowClient // optional; enables workflow inspection & control tools
	Stacks            StackClient
	CodeIntel         CodeIntelClient     // optional; enables go_to_definition, symbol_hover, and semantic find_references
	SymbolIndex       SymbolIndex         // optional; accelerates find_symbols and find_references via derived/sharded symbol indexes
	CodeSearchIndex   CodeSearchIndex     // optional; accelerates search_code via stateless range-read trigram shards
	DirectoryStats    DirectoryStatsIndex // optional; accelerates codebase_map with O(1) recursive fsnodes totals
	AuthCtx           func(ctx context.Context) context.Context
	DefaultSlice      string
	ResolveSliceRef   func(ctx context.Context, value string) (*corev1.SliceRef, error)
	FetchSingle       func(ctx context.Context, slice *corev1.SliceRef, commitID, path string) ([]byte, bool, error)
	FetchSingleAtTree func(ctx context.Context, slice *corev1.SliceRef, commitID, rootTreeID, path string) ([]byte, bool, error)
	PrefetchToCache   func(ctx context.Context, slice *corev1.SliceRef, commitID string, targets []ReadTarget) (map[string][]byte, error)
	HasCached         func(hash string) bool
	ReadCached        func(hash string) ([]byte, bool, error)
	WriteCached       func(data []byte) error
	UploadEdits       func(ctx context.Context, slice *corev1.SliceRef, edits []*corev1.FileEdit, byHash map[string][]byte) error
	WebResourceURL    func(path string) string
}

// Backend implements Gitslice's MCP tool suite against a gRPC connection and
// local object cache.
type Backend struct {
	deps BackendDeps
}

// NewBackend creates an MCP tool backend from deps.
func NewBackend(deps BackendDeps) *Backend {
	deps.DefaultSlice = strings.TrimSpace(deps.DefaultSlice)
	return &Backend{deps: deps}
}

func (b *Backend) ctx(ctx context.Context) context.Context {
	if b.deps.AuthCtx != nil {
		return b.deps.AuthCtx(ctx)
	}
	return ctx
}

// Schema builds a JSON Schema object definition for an MCP tool.
func Schema(required []string, properties map[string]any) map[string]any {
	out := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

// Str builds a JSON Schema string property definition.
func Str(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

const sliceArg = "The slice, as account/slice. Defaults to gs mcp's --slice, or the workspace's."

// Tools returns the full set of Gitslice MCP tools backed by b.
func (b *Backend) Tools() []Tool {
	return []Tool{
		{
			Name:        "read_file",
			Description: "Read a file from a slice at its latest commit. Text comes back as text (up to 512 KiB, truncated beyond, with start_line/end_line to read a part); a binary file is reported, not returned.",
			InputSchema: Schema([]string{"path"}, map[string]any{
				"path":       Str("Depot path, such as //acme/app/main.go (or /acme/app/main.go), or relative to the slice's folder."),
				"slice":      Str(sliceArg),
				"start_line": map[string]any{"type": "integer", "description": "First line to return, 1-based."},
				"end_line":   map[string]any{"type": "integer", "description": "Last line to return."},
			}),
			Call: b.readFile,
		},
		{
			Name:        "list_directory",
			Description: "List a folder in a slice: names, kinds and sizes. recursive lists everything under it (up to 2000 entries).",
			InputSchema: Schema(nil, map[string]any{
				"path":      Str("Folder path; defaults to the slice's folder."),
				"slice":     Str(sliceArg),
				"recursive": map[string]any{"type": "boolean", "description": "List everything under the folder."},
			}),
			Call: b.listDirectory,
		},
		{
			Name:        "search",
			Description: "Search file contents in a slice with a regular expression (RE2 syntax), like grep -n. Files are fetched once and kept in the local cache, so later searches are fast.",
			InputSchema: Schema([]string{"pattern"}, map[string]any{
				"pattern":     Str("Regular expression (RE2), matched per line."),
				"path":        Str("Folder to search; defaults to the slice's folder."),
				"slice":       Str(sliceArg),
				"glob":        Str("Only files whose path relative to the searched folder matches, such as **/*.go."),
				"ignore_case": map[string]any{"type": "boolean"},
				"max_results": map[string]any{"type": "integer", "description": "Matches to return, default 100, at most 1000."},
			}),
			Call: b.search,
		},
		{
			Name:        "codebase_map",
			Description: "Return a commit-exact, structured directory map of a slice (zero disk hydration, no stale index) with per-folder file counts, byte totals, language breakdown, and spotted AGENTS.md/CLAUDE.md/README.md/.gitslice guide files.",
			InputSchema: Schema(nil, map[string]any{
				"slice":       Str(sliceArg),
				"commit":      Str("Optional commit id to pin the map to; defaults to current HEAD."),
				"path":        Str("Optional subtree folder prefix; defaults to the slice's included folder(s)."),
				"max_depth":   map[string]any{"type": "integer", "description": "Maximum directory depth below path (default 3, max 8)."},
				"max_entries": map[string]any{"type": "integer", "description": "Maximum directory entries returned (default 200, max 2000)."},
			}),
			Call: b.codebaseMap,
		},
		{
			Name:        "search_code",
			Description: "Commit-exact bounded code search across a slice (literal by default, or RE2 regex when regex: true). Skips binary/huge files and noisy generated directories by default, returning path, 1-based line and column, line text, commit_id, truncated flag, and scan stats.",
			InputSchema: Schema([]string{"query"}, map[string]any{
				"slice":             Str(sliceArg),
				"commit":            Str("Optional commit id to search at; defaults to current HEAD."),
				"query":             Str("Literal substring to match, or RE2 regular expression when regex is true."),
				"regex":             map[string]any{"type": "boolean", "description": "Treat query as an RE2 regular expression (default false)."},
				"path_prefix":       Str("Optional folder or file prefix inside the slice to narrow the search."),
				"glob":              Str("Optional file filter glob such as *.go or **/*.ts."),
				"case_sensitive":    map[string]any{"type": "boolean", "description": "Match case strictly (default false)."},
				"max_results":       map[string]any{"type": "integer", "description": "Maximum matches to return (default 50, max 500)."},
				"max_files_scanned": map[string]any{"type": "integer", "description": "Safety cap on files scanned (default 500, max 2000)."},
				"include_ignored":   map[string]any{"type": "boolean", "description": "Include normally skipped generated/vendored paths such as node_modules and vendor (default false)."},
			}),
			Call: b.searchCode,
		},
		{
			Name:        "find_symbols",
			Description: "Find symbol declarations (functions, methods, structs, interfaces, traits, classes, enums, types, consts) across a slice. Queries compiler-precise SCIP indexes via CodeIntelService.SearchSymbols first (returning precision, canonical SCIP symbol, 1-based line/col, signature, and reference counts across all indexed languages), falling back cleanly to commit-exact searchshard/derived syntax indexes for unindexed slices or languages.",
			InputSchema: Schema(nil, map[string]any{
				"slice":             Str(sliceArg),
				"commit":            Str("Optional commit id to inspect; defaults to current HEAD."),
				"query":             Str("Optional symbol name or substring filter (case-insensitive; exact, prefix, and camelCase/snake_case matches rank first)."),
				"kind":              map[string]any{"type": "string", "enum": []string{"function", "type", "struct", "interface", "class", "method", "const"}, "description": "Optional symbol kind filter."},
				"path_prefix":       Str("Optional folder or file prefix inside the slice to narrow the search."),
				"max_results":       map[string]any{"type": "integer", "description": "Maximum symbols to return (default 50, max 500)."},
				"max_files_scanned": map[string]any{"type": "integer", "description": "Safety cap on source files scanned during live fallback (default 500, max 2000)."},
			}),
			Call: b.findSymbols,
		},
		{
			Name:        "go_to_definition",
			Description: "Jump to the definition(s) and implementation(s) of the symbol at a 1-based (path, line, col) position. Uses compiler-exact SCIP indexes when uploaded (precision=\"precise\"), ancestor diff-mapping on newer commits or draft changesets (\"precise_mapped\"), and zero-config import/scope-aware fallback (\"heuristic\").",
			InputSchema: Schema([]string{"path", "line", "col"}, map[string]any{
				"slice":        Str(sliceArg),
				"commit":       Str("Optional commit id; defaults to current HEAD."),
				"path":         Str("Depot path, such as //acme/app/main.go (or /acme/app/main.go), or relative to the slice's folder."),
				"line":         map[string]any{"type": "integer", "description": "1-based line number."},
				"col":          map[string]any{"type": "integer", "description": "1-based column number."},
				"symbol_hint":  Str("Optional identifier hint at (line, col)."),
				"changeset_id": Str("Optional draft changeset id for review navigation."),
				"patchset_id":  Str("Optional draft patchset id (defaults to changeset's current patchset)."),
			}),
			Call: b.goToDefinition,
		},
		{
			Name:        "symbol_hover",
			Description: "Return type signature, documentation markdown, symbol kind, definitions, and reference count for the symbol at a 1-based (path, line, col) position (SCIP precise, ancestor diff-mapped, or zero-config import/scope-aware fallback).",
			InputSchema: Schema([]string{"path", "line", "col"}, map[string]any{
				"slice":        Str(sliceArg),
				"commit":       Str("Optional commit id; defaults to current HEAD."),
				"path":         Str("Depot path, such as //acme/app/main.go (or /acme/app/main.go), or relative to the slice's folder."),
				"line":         map[string]any{"type": "integer", "description": "1-based line number."},
				"col":          map[string]any{"type": "integer", "description": "1-based column number."},
				"symbol_hint":  Str("Optional identifier hint at (line, col)."),
				"changeset_id": Str("Optional draft changeset id for review navigation."),
				"patchset_id":  Str("Optional draft patchset id (defaults to changeset's current patchset)."),
			}),
			Call: b.symbolHover,
		},
		{
			Name:        "find_references",
			Description: "Find references of a symbol across a slice. Pass (path, line, col) for semantic SCIP/diff-mapped/import-aware resolution via CodeIntelService, or pass symbol name to resolve unambiguous SCIP symbols precisely with automatic fallback to commit-exact searchshard/derived lookup.",
			InputSchema: Schema(nil, map[string]any{
				"slice":             Str(sliceArg),
				"commit":            Str("Optional commit id to inspect; defaults to current HEAD."),
				"symbol":            Str("Symbol or imported package/identifier name to find references for (required unless path+line+col are given)."),
				"path":              Str("Optional file path for position-based semantic reference resolution (use with line and col)."),
				"line":              map[string]any{"type": "integer", "description": "Optional 1-based line number for position-based semantic resolution."},
				"col":               map[string]any{"type": "integer", "description": "Optional 1-based column number for position-based semantic resolution."},
				"symbol_hint":       Str("Optional identifier hint at (line, col)."),
				"changeset_id":      Str("Optional draft changeset id for position-based review navigation."),
				"patchset_id":       Str("Optional draft patchset id (defaults to changeset's current patchset)."),
				"kind":              map[string]any{"type": "string", "enum": []string{"declaration", "reference", "import"}, "description": "Optional occurrence kind filter for name-based lookup (default: all kinds)."},
				"path_prefix":       Str("Optional folder or file prefix inside the slice to narrow name-based lookup."),
				"case_sensitive":    map[string]any{"type": "boolean", "description": "Match symbol name case-sensitively (default true)."},
				"max_results":       map[string]any{"type": "integer", "description": "Maximum references to return (default 100, max 500)."},
				"max_files_scanned": map[string]any{"type": "integer", "description": "Safety cap on source files scanned during live fallback (default 500, max 2000)."},
				"include_ignored":   map[string]any{"type": "boolean", "description": "Include normally skipped generated/vendored paths such as node_modules and vendor (default false)."},
			}),
			Call: b.findReferences,
		},
		{
			Name:        "changeset_impact",
			Description: "Analyze language-agnostic semantic impact of a changeset patchset: per-file classification, changed declarations (added/deleted/signature_changed/implementation_changed), authorized base-index references and implementations, downstream directories, explicit completeness/limitations, and optional peer open-changeset overlaps.",
			InputSchema: Schema([]string{"changeset_id"}, map[string]any{
				"changeset_id":              Str("Changeset ID or short handle."),
				"patchset_id":               Str("Optional patchset ID (defaults to current patchset)."),
				"max_changed_symbols":       map[string]any{"type": "integer", "description": "Maximum changed symbols to return (default 50, max 200)."},
				"max_references_per_symbol": map[string]any{"type": "integer", "description": "Maximum authorized references per symbol (default 20, max 100)."},
				"include_open_conflicts":    map[string]any{"type": "boolean", "description": "Check peer open draft changesets in the same slice for referencing-file overlaps (default false)."},
				"include_previews":          map[string]any{"type": "boolean", "description": "Hydrate single-line previews for returned reference sites (default false)."},
			}),
			Call: b.changesetImpact,
		},
		{
			Name:        "code_map",
			Description: "Return a compact, directory-scoped declaration and signature outline across supported languages (Go, TypeScript/JS, Python, Rust, Java, C#, Kotlin, Swift, C/C++, Protobuf), enriched with exact-commit SCIP symbols when indexed.",
			InputSchema: Schema(nil, map[string]any{
				"slice":                Str(sliceArg),
				"commit":               Str("Optional commit ID; defaults to current HEAD."),
				"path_prefix":          Str("Optional directory or file prefix inside the slice."),
				"skip_signatures":      map[string]any{"type": "boolean", "description": "Omit declaration signatures (default false)."},
				"include_docs":         map[string]any{"type": "boolean", "description": "Include 1-line doc comment summaries (default false)."},
				"public_only":          map[string]any{"type": "boolean", "description": "Return only confirmed public declarations (default false)."},
				"max_files":            map[string]any{"type": "integer", "description": "Maximum files to return (default 60, max 200)."},
				"max_symbols_per_file": map[string]any{"type": "integer", "description": "Maximum symbols per file (default 30, max 100)."},
			}),
			Call: b.codeMap,
		},
		{
			Name:        "history",
			Description: "Commits that changed a path (or the slice), newest first, with the changeset that landed each.",
			InputSchema: Schema(nil, map[string]any{
				"path":  Str("File or folder; defaults to the whole slice."),
				"slice": Str(sliceArg),
				"limit": map[string]any{"type": "integer", "description": "Default 20, at most 200."},
			}),
			Call: b.history,
		},
		{
			Name:        "blame",
			Description: "Who last changed each line of a file: runs of lines with their commit, author, time and changeset.",
			InputSchema: Schema([]string{"path"}, map[string]any{
				"path":  Str("File path."),
				"slice": Str(sliceArg),
			}),
			Call: b.blame,
		},
		{
			Name: "create_changeset",
			Description: "Make a changeset of edits on the latest commit (or stacked on parent_changeset), and submit it with submit: true. Each edit is " +
				`{"op":"write","path":...,"content":...}, {"op":"patch","path":...,"replacements":[{"old_text":...,"new_text":...,"replace_all":false}]}, ` +
				`{"op":"delete","path":...}, {"op":"move","from":...,"path":...}, {"op":"copy","from":...,"path":...} or {"op":"mkdir","path":...}. ` +
				"Prefer op: \"patch\" for partial edits on existing files so you do not rewrite entire files. A submit that is refused leaves the " +
				"changeset open and says why (status blocked, blocked_reason); a required check without a result yet is the usual reason, and submit_changeset tries again.",
			InputSchema: Schema([]string{"title", "edits"}, map[string]any{
				"title":            Str("Changeset title: one line, like a commit subject."),
				"description":      Str("What and why, in Markdown. Shown on the changeset's page and, after the title, in the commit message."),
				"slice":            Str(sliceArg),
				"parent_changeset": Str("Optional parent changeset id or handle to stack this changeset on top of (starts parallel CI without waiting on the parent)."),
				"submit":           map[string]any{"type": "boolean", "description": "Submit after creating it."},
				"edits": map[string]any{
					"type":  "array",
					"items": editItemsSchema(),
				},
			}),
			Call: b.createChangeset,
		},
		{
			Name: "update_changeset",
			Description: "Push a new patchset to an existing open draft changeset without a local checkout. " +
				"In default mode \"overlay\", new edits are overlaid onto the changeset's current patchset so untouched edits from earlier patchsets are preserved " +
				"(and op: \"patch\" reads from the current patchset's tree). In mode \"replace\", edits replace the entire patchset against the changeset's base commit or parent patchset. " +
				"Supports optional expected_patchset optimistic concurrency check and submit: true.",
			InputSchema: Schema([]string{"changeset", "edits"}, map[string]any{
				"changeset": Str("Existing open draft changeset id or handle, such as 8b4ee46085."),
				"mode": map[string]any{
					"type":        "string",
					"enum":        []string{"overlay", "replace"},
					"description": "How to apply edits: \"overlay\" (default) preserves untouched edits from the current patchset; \"replace\" replaces all edits against the base commit/parent patchset.",
				},
				"expected_patchset": Str("Optional optimistic concurrency guard: expected current patchset id, handle, or patchset number (e.g. \"2\"). Fails if another patchset was pushed."),
				"submit":            map[string]any{"type": "boolean", "description": "Submit after pushing the new patchset."},
				"edits": map[string]any{
					"type":  "array",
					"items": editItemsSchema(),
				},
			}),
			Call: b.updateChangeset,
		},
		{
			Name: "validate_changeset",
			Description: "Dry-run validate either an existing open changeset, a candidate set of edits, or both (dry-run overlay on an existing changeset) without mutating server state. " +
				"Runs v2 .gitslice/config.yaml, .gitslice/workflows/*.yaml, reusable template, and .gitslice/slices/<slice>.yaml schema validation, checks slice path bounds and peer open-draft path overlaps, " +
				"and reports current submit readiness (approvals, checks, conflicts, submit_blocked_reason) for an existing changeset.",
			InputSchema: Schema(nil, map[string]any{
				"changeset":        Str("Optional existing changeset id or handle to validate (and report submit readiness for)."),
				"slice":            Str(sliceArg + " Optional when changeset is given (inferred from the changeset's authoring slice)."),
				"parent_changeset": Str("Optional parent changeset id or handle when dry-run validating stacked edits."),
				"edits": map[string]any{
					"type":        "array",
					"description": "Optional candidate edits to dry-run validate (write, patch, delete, move, copy, mkdir) without creating a patchset or uploading blobs.",
					"items":       editItemsSchema(),
				},
			}),
			Call: b.validateChangeset,
		},
		{
			Name:        "get_changeset",
			Description: "Where a changeset stands: status, why a submit was refused, its checks, and its conflicts.",
			InputSchema: Schema([]string{"changeset"}, map[string]any{
				"changeset": Str("Changeset id or handle, such as 8b4ee46085."),
			}),
			Call: b.getChangeset,
		},
		{
			Name: "land_changeset",
			Description: "Queue-first land for a changeset: enqueues it in the land queue to auto-merge as soon as required checks and approvals pass (with status and cancel queries). " +
				"Falls back to direct submit_changeset on older servers that do not expose the land queue.",
			InputSchema: Schema([]string{"changeset"}, map[string]any{
				"changeset":       Str("Changeset id or handle."),
				"auto_merge":      map[string]any{"type": "boolean", "description": "Allow automatic merge/rebase onto the latest base if stale (default true)."},
				"wait_for_checks": map[string]any{"type": "boolean", "description": "Keep queued while required checks are still running (default true)."},
				"status":          map[string]any{"type": "boolean", "description": "Query the changeset's current land queue status instead of enqueueing."},
				"cancel":          map[string]any{"type": "boolean", "description": "Cancel an active land queue entry for this changeset."},
			}),
			Call: b.landChangeset,
		},
		{
			Name:        "submit_changeset",
			Description: "Submit a changeset directly. Prefer land_changeset for queue-first auto-merge. If refused, the answer says why (status blocked, blocked_reason) and the changeset stays open.",
			InputSchema: Schema([]string{"changeset"}, map[string]any{
				"changeset": Str("Changeset id or handle."),
			}),
			Call: b.submitChangeset,
		},
		{
			Name:        "get_stack",
			Description: "Inspect a stacked changeset chain (layers, statuses, parent links, and URLs) by stack id or any changeset in it; omit both to list open stacks on the slice.",
			InputSchema: Schema(nil, map[string]any{
				"stack":     Str("Optional stack id (stk_...)."),
				"changeset": Str("Optional changeset id or handle whose stack to inspect."),
				"slice":     Str(sliceArg),
			}),
			Call: b.getStack,
		},
		{
			Name:        "restack",
			Description: "Replay dependent changesets in a stack onto their current base patchsets or target commit on the server.",
			InputSchema: Schema(nil, map[string]any{
				"stack":            Str("Stack id (stk_...); optional when changeset is given."),
				"changeset":        Str("Optional changeset id or handle; resolves its stack and starts restacking from it when start_changeset is omitted."),
				"start_changeset":  Str("Optional changeset id or handle to begin restacking from."),
				"include_siblings": map[string]any{"type": "boolean", "description": "Restack sibling branches in the stack too."},
			}),
			Call: b.restack,
		},
		{
			Name:        "submit_stack",
			Description: "Submit all ready changesets in a stack from base to top, auto-restacking children as parents land.",
			InputSchema: Schema(nil, map[string]any{
				"stack":        Str("Stack id (stk_...); optional when changeset is given."),
				"changeset":    Str("Optional changeset id or handle whose stack to submit."),
				"subtree_root": Str("Optional changeset id or handle to limit submission to one subtree."),
			}),
			Call: b.submitStack,
		},
		{
			Name:        "list_workflows",
			Description: "List projected workflow definitions for an account, slice, or folder (with server-computed allowed_actions).",
			InputSchema: Schema(nil, map[string]any{
				"account":          Str("Account slug."),
				"slice":            Str(sliceArg),
				"path":             Str("Optional canonical folder path."),
				"scope":            Str("Optional scope: account_catalog, slice_related, folder_defined, or folder_effective_checks."),
				"trigger":          Str("Optional event trigger filter (e.g. manual, schedule, push, changeset.updated)."),
				"query":            Str("Optional substring filter."),
				"include_disabled": map[string]any{"type": "boolean"},
				"limit":            map[string]any{"type": "integer"},
				"cursor":           Str("Pagination cursor from previous response."),
			}),
			Call: b.listWorkflows,
		},
		{
			Name:        "list_runs",
			Description: "List workflow runs filtered by account, workflow_id, changeset, patchset_id (applied before pagination), parent_run_id, phase, or conclusion.",
			InputSchema: Schema(nil, map[string]any{
				"account":       Str("Account slug."),
				"workflow_id":   Str("Canonical workflow ID (<folder>/<name>)."),
				"changeset":     Str("Changeset ID or handle."),
				"patchset_id":   Str("Optional patchset ID filter (applied before cursor pagination)."),
				"parent_run_id": Str("Optional parent pipeline run ID to list child step runs."),
				"phase":         Str("Optional phase filter: queued, running, waiting, completed."),
				"conclusion":    Str("Optional conclusion filter: success, failure, canceled, timed_out, infra_error, skipped."),
				"limit":         map[string]any{"type": "integer"},
				"cursor":        Str("Pagination cursor from previous response."),
			}),
			Call: b.listRuns,
		},
		{
			Name:        "get_run",
			Description: "Inspect one workflow run (root or pipeline step), including phase, conclusion, attempt, execution_epoch, outputs, and error.",
			InputSchema: Schema([]string{"run_id"}, map[string]any{
				"run_id": Str("Workflow run ID (run_...)."),
			}),
			Call: b.getRun,
		},
		{
			Name:        "get_run_logs",
			Description: "Fetch bounded, secret-redacted log chunks for a workflow run.",
			InputSchema: Schema([]string{"run_id"}, map[string]any{
				"run_id":    Str("Workflow run ID (run_...)."),
				"after_seq": map[string]any{"type": "integer", "description": "Exclusive resume cursor sequence number."},
				"limit":     map[string]any{"type": "integer", "description": "Max log frames (default/max 500, capped at 64 KiB)."},
			}),
			Call: b.getRunLogs,
		},
		{
			Name:        "trigger_workflow",
			Description: "Trigger a manual workflow with typed input validation, mandatory idempotency_key (24h dedup), server-enforced require_human, and two-step confirm_token for confirmed workflows.",
			InputSchema: Schema([]string{"account", "workflow_id"}, map[string]any{
				"account":         Str("Account slug."),
				"workflow_id":     Str("Canonical workflow ID (<folder>/<name>)."),
				"ref":             Str("Optional target ref."),
				"changeset":       Str("Optional changeset ID or handle."),
				"inputs":          map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"idempotency_key": Str("Unique client idempotency key required on non-dry-run triggers (deduplicated for 24h)."),
				"confirm_token":   Str("Two-step confirmation token returned by a prior dry_run or confirmation challenge."),
				"dry_run":         map[string]any{"type": "boolean"},
			}),
			Call: b.triggerWorkflow,
		},
		{
			Name:        "rerun",
			Description: "Rerun a workflow run (or a single pipeline step via step_key) with mandatory idempotency_key and two-step confirm_token for privileged runs.",
			InputSchema: Schema([]string{"run_id"}, map[string]any{
				"run_id":          Str("Workflow run ID (run_...) to rerun."),
				"step_key":        Str("Optional pipeline step key to retry only that child step."),
				"idempotency_key": Str("Unique client idempotency key required on non-dry-run reruns (deduplicated for 24h)."),
				"confirm_token":   Str("Two-step confirmation token returned by a prior dry_run or confirmation challenge."),
				"dry_run":         map[string]any{"type": "boolean"},
			}),
			Call: b.rerunWorkflow,
		},
		{
			Name:        "cancel_run",
			Description: "Cancel an active workflow run and its descendants, with mandatory idempotency_key and two-step confirm_token for privileged/post-submit runs.",
			InputSchema: Schema([]string{"run_id"}, map[string]any{
				"run_id":          Str("Workflow run ID (run_...) to cancel."),
				"reason":          Str("Optional human-readable cancellation reason."),
				"idempotency_key": Str("Unique client idempotency key required on non-dry-run cancellations."),
				"confirm_token":   Str("Two-step confirmation token returned by a prior dry_run or confirmation challenge."),
				"dry_run":         map[string]any{"type": "boolean"},
			}),
			Call: b.cancelWorkflowRun,
		},
	}
}

func editItemsSchema() map[string]any {
	return Schema([]string{"op", "path"}, map[string]any{
		"op":      map[string]any{"type": "string", "enum": []string{"write", "patch", "delete", "move", "copy", "mkdir"}},
		"path":    Str("The path written, patched, deleted, made, or moved/copied to."),
		"from":    Str("For move and copy: the source path."),
		"content": Str("For write: the whole new file, as text."),
		"replacements": map[string]any{
			"type":        "array",
			"description": "For patch: ordered search-and-replace hunks applied to the current file text.",
			"items": Schema([]string{"old_text", "new_text"}, map[string]any{
				"old_text":    Str("Exact substring to find in the file. Must be non-empty and match unambiguously unless replace_all is true."),
				"new_text":    Str("Replacement text (may be empty to delete old_text)."),
				"replace_all": map[string]any{"type": "boolean", "description": "Replace every occurrence of old_text instead of requiring a unique match (default false)."},
			}),
		},
	})
}

// Slice holds a resolved slice reference and its included repository folders.
type Slice struct {
	Ref      *corev1.SliceRef
	Included []string
}

func (b *Backend) slice(ctx context.Context, name string) (Slice, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = b.deps.DefaultSlice
	}
	if name == "" {
		return Slice{}, newUserError("slice_required", "no slice given", "Pass slice (account/slice) in the call, or start gs mcp with --slice.")
	}
	ref, err := b.deps.ResolveSliceRef(b.ctx(ctx), name)
	if err != nil {
		return Slice{}, err
	}
	return b.sliceFromRef(ctx, ref)
}

func (b *Backend) sliceFromRef(ctx context.Context, ref *corev1.SliceRef) (Slice, error) {
	if ref == nil || (strings.TrimSpace(ref.GetAccount()) == "" && strings.TrimSpace(ref.GetSlice()) == "") {
		return Slice{}, newUserError("slice_required", "no slice given", "Pass slice (account/slice) in the call, or start gs mcp with --slice.")
	}
	resolved, err := b.slices().ResolveSlice(b.ctx(ctx), &corev1.ResolveSliceRequest{Ref: ref})
	if err != nil {
		return Slice{}, err
	}
	return Slice{Ref: resolved.GetRef(), Included: resolved.GetDefinition().GetIncludedPaths()}, nil
}

func (b *Backend) fetchSingle(ctx context.Context, slice *corev1.SliceRef, commitID, rootTreeID, p string) ([]byte, bool, error) {
	if b.deps.FetchSingleAtTree != nil && (rootTreeID != "" || b.deps.FetchSingle == nil) {
		return b.deps.FetchSingleAtTree(b.ctx(ctx), slice, commitID, rootTreeID, p)
	}
	if b.deps.FetchSingle != nil {
		return b.deps.FetchSingle(b.ctx(ctx), slice, commitID, p)
	}
	return nil, false, newUserError("file_read_unavailable", "file reads are not configured on this MCP server", "")
}

// RepoPath makes p an internal canonical repository path: accepting either
// //account/path or /account/path as given, or joining relative paths inside
// the slice's single included folder.
func (s Slice) RepoPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "/") {
		return path.Clean(p), nil
	}
	if len(s.Included) != 1 {
		formatted := model.FormatDepotPaths(s.Included)
		if p == "" {
			return "", newUserError("path_required", "this slice has several folders; name one", "Use a depot path such as "+strings.Join(formatted, " or ")+".")
		}
		return "", newUserError("absolute_path_required", "use a depot path in a slice with several folders", "Such as "+strings.Join(formatted, " or ")+".")
	}
	return path.Clean(path.Join(s.Included[0], p)), nil
}

func (b *Backend) head(ctx context.Context, sliceRef *corev1.SliceRef) (string, error) {
	req := &corev1.GetRefRequest{
		RefName: model.DefaultTargetRef,
		Slice:   sliceRef,
	}
	ref, err := b.repo().GetRef(b.ctx(ctx), req)
	if err != nil {
		return "", err
	}
	return ref.GetCommitId(), nil
}

func commitSummary(commit *corev1.Commit) map[string]any {
	if commit == nil {
		return map[string]any{}
	}
	out := map[string]any{"commit": commit.GetId(), "message": commit.GetMessage(), "author": commit.GetAuthor(), "created_at": commit.GetCreatedAt()}
	if commit.GetChangesetId() != "" {
		out["changeset"] = model.ShortChangesetID(commit.GetChangesetId())
	}
	return out
}

func isBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 || !utf8.Valid(data[:min(len(data), 8000)])
}

func badArgs(err error) error {
	return newUserError("invalid_arguments", "arguments: "+err.Error(), "")
}
