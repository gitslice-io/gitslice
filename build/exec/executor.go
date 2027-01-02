// Package exec defines the dependency-inverted action execution interface
// (Executor) and pluggable multi-action BatchStrategy interface, decoupling
// the build orchestrator from local subprocesses, VFS-traced sandboxes, and
// remote runner dispatch.
package exec

import (
	"context"

	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
)

const (
	// SandboxWorkspaceMount is the canonical checkout-independent path at which
	// SandboxExecutor mounts the workspace input tree inside the sandbox.
	SandboxWorkspaceMount = "/workspace"
	// SandboxModCacheMount is the canonical checkout-independent path at which
	// SandboxExecutor mounts the staged, content-verified external module tree
	// (or an empty read-only directory when no external modules are required).
	SandboxModCacheMount = "/gomodcache"
	// IsolationPolicyLinuxSandboxV4 identifies kernel-enforced Linux
	// user+mount+network namespace isolation backed by an immutable,
	// timestamp- and mode-normalized materialized input tree (excluding .gs/.git)
	// mounted at canonical /workspace, workspace-local env path translation
	// (GOWORK/GOENV -> /workspace), a content-verified staged dependency tree
	// mounted read-only at /gomodcache with PinnedDepsDigest bound on every
	// action (no raw host module cache or unkeyed ExtraReadOnlyPaths),
	// deterministic umask 0022, and fresh ephemeral scratch.
	IsolationPolicyLinuxSandboxV4 = "linux-mount-sandbox-v4"
	// IsolationPolicyExternalCaller identifies an external isolation boundary
	// declared by a non-IsolationReporter caller (e.g. an outer container or
	// test harness), kept strictly distinct from the Linux sandbox policy.
	IsolationPolicyExternalCaller = "external-caller-declared"
)

// CommandRequest describes a single action invocation.
type CommandRequest struct {
	WorkDir                   string
	WorkspaceRoot             string
	MaterializedWorkspaceRoot string
	MaterializedModCacheRoot  string
	Argv                      []string
	TargetEnv                 map[string]string
	ExtraEnv                  map[string]string
	IsolateEnv                bool
	TraceDeps                 bool
}

// TraceResult holds live filesystem observations captured during execution
// (file reads, directory listings, and ENOENT negative lookups) inside the
// workspace root.
type TraceResult struct {
	ReadPaths       []string `json:"read_paths,omitempty"`
	ReadDirs        []string `json:"read_dirs,omitempty"`
	NegativeLookups []string `json:"negative_lookups,omitempty"`
	Truncated       bool     `json:"truncated,omitempty"`
	Incomplete      bool     `json:"incomplete,omitempty"`
	Reason          string   `json:"reason,omitempty"`
}

// SandboxSeedStatus reports whether the Linux sandbox built or reused its
// read-only Go stdlib GOCACHE seed and how /tmp/gocache was mounted inside the
// sandbox (including any fallback reason when overlay mount or seed build failed).
type SandboxSeedStatus struct {
	SeedState      string `json:"seed_state,omitempty"` // built | reused | failed | skipped
	SeedDir        string `json:"seed_dir,omitempty"`
	SeedBuildError string `json:"seed_build_error,omitempty"`
	MountMode      string `json:"mount_mode,omitempty"` // overlay_userxattr | overlay | tmpfs_copy | persistent_host | empty | empty_fallback
	FallbackReason string `json:"fallback_reason,omitempty"`
}

// Summary formats a compact diagnostic string for action decision chains and logs.
func (s *SandboxSeedStatus) Summary() string {
	if s == nil {
		return ""
	}
	if s.FallbackReason != "" {
		return "sandbox-gocache[seed=" + s.SeedState + ",mount=" + s.MountMode + ",reason=" + s.FallbackReason + "]"
	}
	return "sandbox-gocache[seed=" + s.SeedState + ",mount=" + s.MountMode + "]"
}

// CommandResult captures the exit code, combined output, isolation status,
// policy identity, optional sandbox seed diagnostics, and optional live
// dependency trace of one command.
type CommandResult struct {
	ExitCode           int
	Output             string
	Trace              *TraceResult
	FilesystemIsolated bool
	IsolationPolicy    string
	SandboxDiag        *SandboxSeedStatus
}

// Executor runs build/test commands (e.g. local os/exec, kernel-isolated
// sandbox, VFS-traced sandbox, or remote distributed runner).
type Executor interface {
	Run(ctx context.Context, req CommandRequest) CommandResult
}

// IsolationReporter can be implemented by Executors that enforce kernel-level
// filesystem isolation (immutable read-only input tree, ephemeral scratch,
// hidden host paths) and declare a distinct isolation policy identity.
type IsolationReporter interface {
	FilesystemIsolated() bool
	IsolationPolicy() string
	RequiresMaterializedTree() bool
}

// Batch groups multiple independent PlannedActions that can share one native
// compiler/test invocation (e.g. `go vet ./a ./b` or `go test -json ./a ./b`).
type Batch struct {
	Language                  string
	ModuleDir                 string
	Kind                      graph.TargetKind
	MaterializedWorkspaceRoot string
	MaterializedModCacheRoot  string
	Actions                   []*graph.PlannedAction
}

// BatchOutcome captures the per-target ActionResult and parsed diagnostics
// produced by executing one Batch.
type BatchOutcome struct {
	Action *graph.PlannedAction
	Result *graph.ActionResult
	Diags  []diag.Diagnostic
	Tests  []diag.TestCaseResult
}

// BatchStrategy lets a language plugin optimize multi-package execution inside
// a wave without leaking language-specific logic into build/engine.
type BatchStrategy interface {
	// Language returns the canonical language identifier this strategy handles.
	Language() string
	// Group extracts batchable actions from wave, returning batches and any
	// unbatched actions that should run individually.
	Group(wave []*graph.PlannedAction) (batches []Batch, remaining []*graph.PlannedAction)
	// Execute runs one grouped Batch and maps its output back to per-target outcomes.
	Execute(
		ctx context.Context,
		runner Executor,
		workspaceRoot string,
		extraEnv map[string]string,
		b Batch,
		concurrency int,
	) []BatchOutcome
}
