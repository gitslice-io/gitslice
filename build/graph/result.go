package graph

import (
	"encoding/json"
	"fmt"
)

const ActionResultSchemaVersion = 2

// CurrentTracePolicyVersion versions the soundness guarantees enforced by live
// dependency tracing (external read/ENOENT/execve confinement, mutable-root
// rejection, .git observation, chdir/fchdir directory dependency tracking,
// state-dependent write and non-ENOENT error detection, and read/neg-write
// overlap detection). Older or unversioned traced entries are rejected on read
// and in LatestPassing even if they carry InputCompleteness == toolchain_and_traced.
const CurrentTracePolicyVersion = 3

// CurrentExecutionPolicyVersion versions the execution isolation guarantees
// required for strict reuse of actions (immutable timestamp- and
// mode-normalized materialized input tree excluding VCS dirs mounted at stable
// /workspace, workspace-local env path translation such as GOWORK -> /workspace,
// content-verified staged external dependency tree mounted at /gomodcache with
// PinnedDepsDigest bound across all actions including vet/build/test, no raw
// host module cache or unkeyed ExtraReadOnlyPaths, deterministic umask 0022,
// fresh ephemeral scratch, loopback-only network, and backend-verified policy
// identity).
const CurrentExecutionPolicyVersion = 4

// VerificationCoverage separates how much of a target's scope was verified from
// whether the executed subset passed or failed.
type VerificationCoverage string

const (
	CoverageFull    VerificationCoverage = "full"
	CoveragePartial VerificationCoverage = "partial"
	CoverageSkipped VerificationCoverage = "skipped"
	CoverageUnknown VerificationCoverage = "unknown"
)

// VerificationEvidence records what proof backs an ActionResult's outcome.
type VerificationEvidence string

const (
	EvidenceExecuted            VerificationEvidence = "executed"
	EvidenceExactCache          VerificationEvidence = "exact_cache"
	EvidenceVerifiedEquivalence VerificationEvidence = "verified_equivalence"
	EvidenceUnverified          VerificationEvidence = "unverified"
)

// ActionResult is the immutable content-addressed outcome of executing one
// build/vet/test/codegen action.
type ActionResult struct {
	SchemaVersion           int                  `json:"schema_version"`
	ActionKey               string               `json:"action_key"`
	Target                  string               `json:"target"`
	Kind                    TargetKind           `json:"kind"`
	Scope                   string               `json:"scope"`
	ExitCode                int                  `json:"exit_code"`
	DurationMs              int64                `json:"duration_ms"`
	Coverage                VerificationCoverage `json:"coverage,omitempty"`
	Evidence                VerificationEvidence `json:"evidence,omitempty"`
	InputCompleteness       InputCompleteness    `json:"input_completeness,omitempty"`
	FilesystemIsolated      bool                 `json:"filesystem_isolated,omitempty"`
	IsolationPolicy         string               `json:"isolation_policy,omitempty"`
	ExecutionPolicyVersion  int                  `json:"execution_policy_version,omitempty"`
	TracePolicyVersion      int                  `json:"trace_policy_version,omitempty"`
	TraceIncomplete         bool                 `json:"trace_incomplete,omitempty"`
	TraceReason             string               `json:"trace_reason,omitempty"`
	ReuseCode               string               `json:"reuse_code,omitempty"`
	ReuseReason             string               `json:"reuse_reason,omitempty"`
	BaselineActionKey       string               `json:"baseline_action_key,omitempty"`
	DecisionChain           []string             `json:"decision_chain,omitempty"`
	IsTestCase              bool                 `json:"is_test_case,omitempty"`
	ExportSurfaceHash       string               `json:"export_surface_hash,omitempty"`
	OutputsTreeID           string               `json:"outputs_tree_id,omitempty"`
	OutputDigests           []FileDigest         `json:"output_digests,omitempty"`
	DiagnosticsJSON         json.RawMessage      `json:"diagnostics_json,omitempty"`
	TestResultsJSON         json.RawMessage      `json:"test_results_json,omitempty"`
	TestCount               int                  `json:"test_count,omitempty"`
	FailedTestCount         int                  `json:"failed_test_count,omitempty"`
	RawLog                  string               `json:"raw_log,omitempty"`
	ObservedReads           []FileDigest         `json:"observed_reads,omitempty"`
	ObservedReaddirs        []DirDigest          `json:"observed_readdirs,omitempty"`
	ObservedNegativeLookups []string             `json:"observed_negative_lookups,omitempty"`
	FlakyRetries            int                  `json:"flaky_retries,omitempty"`
	Provenance              string               `json:"provenance,omitempty"`
	KeyInputs               *ActionKeyInputs     `json:"key_inputs,omitempty"`
	CreatedAt               string               `json:"created_at,omitempty"`
}

// IsVerifiedFullPass reports whether r is a sound, complete, passing full-target
// verification result eligible for full-target cache reuse or equivalence proofs.
func (r *ActionResult) IsVerifiedFullPass() bool {
	if r == nil || r.ExitCode != 0 || r.IsTestCase || r.TraceIncomplete {
		return false
	}
	comp := NormalizeInputCompleteness(r.InputCompleteness)
	if !comp.IsTrustedForReuse() {
		return false
	}
	if comp == InputsToolchainAndTraced && r.TracePolicyVersion != CurrentTracePolicyVersion {
		return false
	}
	switch r.Coverage {
	case "", CoverageFull:
	default:
		return false
	}
	if r.Provenance == "per-test-cas" && r.BaselineActionKey == "" {
		return false
	}
	switch r.Evidence {
	case "", EvidenceExecuted, EvidenceExactCache:
		// Legacy entries without explicit Evidence are only trusted when they
		// did not originate from an unverified synthetic definition-cutoff.
		if r.Evidence == "" && r.Provenance == "definition-cutoff" && r.BaselineActionKey == "" {
			return false
		}
		return true
	case EvidenceVerifiedEquivalence:
		return r.BaselineActionKey != ""
	default:
		return false
	}
}

// IsStrictVerifiedFullPass reports whether r is backed by a direct, complete,
// passing full-target execution (never a heuristic verified_equivalence,
// definition-cutoff, or per-test-cas skip), and for runtime-I/O actions
// (whole_workspace_snapshot / toolchain_and_traced) was produced under a
// compatible filesystem isolation policy.
func (r *ActionResult) IsStrictVerifiedFullPass() bool {
	if !r.IsVerifiedFullPass() {
		return false
	}
	comp := NormalizeInputCompleteness(r.InputCompleteness)
	if comp == InputsWholeWorkspace || comp == InputsToolchainAndTraced {
		if !r.FilesystemIsolated || r.ExecutionPolicyVersion != CurrentExecutionPolicyVersion || r.IsolationPolicy == "" {
			return false
		}
	}
	if r.Evidence == EvidenceVerifiedEquivalence || r.BaselineActionKey != "" {
		return false
	}
	switch r.Provenance {
	case "", "local", "remote", "ci":
	default:
		return false
	}
	switch r.Evidence {
	case "", EvidenceExecuted, EvidenceExactCache:
		return true
	default:
		return false
	}
}

// MarshalActionResult encodes an ActionResult into deterministic JSON.
func MarshalActionResult(res *ActionResult) ([]byte, error) {
	if res == nil {
		return nil, fmt.Errorf("nil ActionResult")
	}
	cp := *res
	if cp.SchemaVersion == 0 {
		cp.SchemaVersion = ActionResultSchemaVersion
	}
	return json.Marshal(&cp)
}

// UnmarshalActionResult decodes a JSON ActionResult manifest.
func UnmarshalActionResult(data []byte) (*ActionResult, error) {
	var res ActionResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	if res.ActionKey == "" || res.Target == "" {
		return nil, fmt.Errorf("invalid ActionResult: missing action_key or target")
	}
	return &res, nil
}

// ActionCacheLookup queries cached ActionResults while respecting draft-vs-main
// isolation (draft:<id> checks draft:<id> first then read-only fallback to main;
// main checks main only).
type ActionCacheLookup interface {
	Lookup(scope, actionKey string) (*ActionResult, bool)
}
