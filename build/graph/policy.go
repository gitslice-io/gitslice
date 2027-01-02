package graph

import (
	"fmt"
	"strings"
)

// InputCompleteness classifies how completely a target's static and runtime
// inputs are captured for Action CAS soundness.
type InputCompleteness string

const (
	// InputsToolchainAndTraced means the native toolchain declared static build
	// inputs AND live OS/VFS tracing captured runtime reads, directory listings,
	// and negative lookups.
	InputsToolchainAndTraced InputCompleteness = "toolchain_and_traced"
	// InputsToolchainStatic means the native toolchain (e.g. `go list -deps -json`)
	// authoritatively enumerated all inputs for a pure compile/vet/build action.
	InputsToolchainStatic InputCompleteness = "toolchain_static"
	// InputsWholeWorkspace means the action key binds a deterministic
	// whole-workspace content snapshot inside an isolated execution environment.
	InputsWholeWorkspace InputCompleteness = "whole_workspace_snapshot"
	// InputsUncertain means inputs may be incomplete (e.g. incomplete native
	// query, untraced dynamic runtime I/O without whole-workspace snapshot, or
	// external state). Trusted cache reuse is denied.
	InputsUncertain InputCompleteness = "uncertain"
)

// NormalizeInputCompleteness maps any missing or unrecognized value to
// InputsUncertain so omitted declarations and legacy cache entries fail closed.
func NormalizeInputCompleteness(c InputCompleteness) InputCompleteness {
	switch c {
	case InputsToolchainAndTraced, InputsToolchainStatic, InputsWholeWorkspace:
		return c
	default:
		return InputsUncertain
	}
}

// IsTrustedForReuse reports whether c is a recognized input-completeness
// declaration eligible for Action CAS reuse.
func (c InputCompleteness) IsTrustedForReuse() bool {
	switch c {
	case InputsToolchainAndTraced, InputsToolchainStatic, InputsWholeWorkspace:
		return true
	default:
		return false
	}
}

// ReuseDecision captures the outcome of the centralized cache-reuse policy
// shared by the planner (`PlanBuild`) and cache writer (`cache.ValidateFullActionPut`
// and `Engine.RunBuild`). Its Code and Reason are surfaced in `gs build explain`
// and human-readable intermediate result summaries.
type ReuseDecision struct {
	Allowed     bool     `json:"allowed"`
	Speculative bool     `json:"speculative,omitempty"`
	Code        string   `json:"code"`
	Reason      string   `json:"reason"`
	Missing     []string `json:"missing,omitempty"`
}

// ReuseReadRequest carries every signal required by the centralized reuse
// policy to decide whether a cached ActionResult may satisfy a planned action.
type ReuseReadRequest struct {
	RequestedScope          string
	Strict                  bool
	NoCache                 bool
	FilesystemIsolated      bool
	IsolationPolicy         string
	Target                  *Target
	ActionKey               string
	KeyInputs               ActionKeyInputs
	UnaccountedChange       bool
	UnaccountedPaths        []string
	TraceVerified           bool
	TraceIncomplete         bool
	WorkspaceSnapshotDigest string
	PinnedDepsRequired      bool
	Cached                  *ActionResult
}

// EvaluateReuseRead is the single centralized policy deciding whether a cached
// pass may be reused for a planned target. Both `PlanBuild` and strict baseline
// verification call this function so planning and caching never disagree.
func EvaluateReuseRead(req ReuseReadRequest) ReuseDecision {
	if req.Target == nil {
		return ReuseDecision{
			Allowed: false,
			Code:    "invalid_target",
			Reason:  "target is nil",
		}
	}
	if req.Target.EffectiveCacheMode() != CacheStrict {
		return ReuseDecision{
			Allowed: false,
			Code:    "cache_disabled",
			Reason:  "target disables caching (cache_mode=none or declares secrets)",
		}
	}
	if req.NoCache {
		return ReuseDecision{
			Allowed: false,
			Code:    "no_cache",
			Reason:  "cache reuse disabled by --no-cache",
		}
	}
	if req.UnaccountedChange {
		return ReuseDecision{
			Allowed: false,
			Code:    "unaccounted_change",
			Reason:  "changed or deleted file touches target outside declared inputs",
			Missing: append([]string(nil), req.UnaccountedPaths...),
		}
	}

	comp := req.Target.EffectiveInputCompleteness()
	if !comp.IsTrustedForReuse() {
		return ReuseDecision{
			Allowed: false,
			Code:    "uncertain_inputs",
			Reason:  "action input completeness is missing, unrecognized, or uncertain; executing without trusted cache reuse",
		}
	}
	if req.Target.TraceVFS {
		if req.TraceIncomplete {
			return ReuseDecision{
				Allowed: false,
				Code:    "trace_incomplete",
				Reason:  "live dependency trace was incomplete or truncated; bypassing trusted reuse",
			}
		}
		if !req.TraceVerified {
			return ReuseDecision{
				Allowed: false,
				Code:    "trace_missing",
				Reason:  "live dependency tracing is enabled but no verified prior trace exists",
			}
		}
	}
	speculativeUnisolated := false
	isRuntimeAction := comp == InputsWholeWorkspace || comp == InputsToolchainAndTraced
	effectiveIsolated := req.FilesystemIsolated && strings.TrimSpace(req.IsolationPolicy) != ""
	if isRuntimeAction && !effectiveIsolated {
		if req.Strict {
			return ReuseDecision{
				Allowed: false,
				Code:    "unisolated_runtime_inputs",
				Reason:  "strict cache reuse of runtime tests requires a verified filesystem isolation policy with an immutable input tree and fresh scratch space; executing fresh on unisolated host (live trace preserved for discovery and diagnostics)",
			}
		}
		speculativeUnisolated = true
	}
	if comp == InputsWholeWorkspace || (comp == InputsToolchainAndTraced && req.Strict) {
		if strings.TrimSpace(req.WorkspaceSnapshotDigest) == "" {
			return ReuseDecision{
				Allowed: false,
				Code:    "missing_workspace_snapshot",
				Reason:  "enforced workspace tree snapshot digest is unavailable for runtime target",
			}
		}
	}
	if req.PinnedDepsRequired && strings.TrimSpace(req.KeyInputs.PinnedDepsDigest) == "" {
		return ReuseDecision{
			Allowed: false,
			Code:    "pinned_deps_digest_missing",
			Reason:  "external module dependencies require a content-verified PinnedDepsDigest for reuse",
		}
	}

	if req.Cached == nil {
		return ReuseDecision{
			Allowed: false,
			Code:    "cache_miss",
			Reason:  "no cached ActionResult matches computed ActionKey",
		}
	}
	if !scopeReuseAllowed(req.RequestedScope, req.Cached.Scope) {
		return ReuseDecision{
			Allowed: false,
			Code:    "scope_mismatch",
			Reason:  fmt.Sprintf("cached result scope %q cannot satisfy requested scope %q", req.Cached.Scope, req.RequestedScope),
		}
	}
	if req.Cached.ActionKey != req.ActionKey {
		return ReuseDecision{
			Allowed: false,
			Code:    "action_key_mismatch",
			Reason:  "cached result ActionKey does not match planned ActionKey",
		}
	}
	if req.Cached.TraceIncomplete {
		return ReuseDecision{
			Allowed: false,
			Code:    "trace_incomplete",
			Reason:  "cached result was produced with an incomplete dependency trace",
		}
	}
	cachedComp := NormalizeInputCompleteness(req.Cached.InputCompleteness)
	if !cachedComp.IsTrustedForReuse() {
		return ReuseDecision{
			Allowed: false,
			Code:    "uncertain_inputs",
			Reason:  fmt.Sprintf("cached result has missing, unrecognized, or uncertain input completeness (%q)", req.Cached.InputCompleteness),
		}
	}
	if (comp == InputsToolchainAndTraced || cachedComp == InputsToolchainAndTraced) && req.Cached.TracePolicyVersion != CurrentTracePolicyVersion {
		return ReuseDecision{
			Allowed: false,
			Code:    "trace_policy_mismatch",
			Reason:  fmt.Sprintf("cached trace policy version %d is incompatible with required version %d", req.Cached.TracePolicyVersion, CurrentTracePolicyVersion),
		}
	}
	if isRuntimeAction && effectiveIsolated {
		if !req.Cached.FilesystemIsolated ||
			req.Cached.ExecutionPolicyVersion != CurrentExecutionPolicyVersion ||
			req.Cached.IsolationPolicy == "" ||
			req.Cached.IsolationPolicy != req.IsolationPolicy {
			return ReuseDecision{
				Allowed: false,
				Code:    "isolation_policy_mismatch",
				Reason: fmt.Sprintf(
					"cached runtime result lacks compatible isolation policy (isolated=%v policy=%q version=%d, required isolated=true policy=%q version=%d)",
					req.Cached.FilesystemIsolated, req.Cached.IsolationPolicy, req.Cached.ExecutionPolicyVersion,
					req.IsolationPolicy, CurrentExecutionPolicyVersion,
				),
			}
		}
	}
	if req.Cached.KeyInputs != nil {
		if req.Cached.KeyInputs.Platform != req.KeyInputs.Platform {
			return ReuseDecision{
				Allowed: false,
				Code:    "platform_mismatch",
				Reason:  fmt.Sprintf("cached platform %q differs from requested %q", req.Cached.KeyInputs.Platform, req.KeyInputs.Platform),
			}
		}
		if !stringMapsEqual(req.Cached.KeyInputs.Env, req.KeyInputs.Env) {
			return ReuseDecision{
				Allowed: false,
				Code:    "env_mismatch",
				Reason:  "cached execution environment differs from requested effective environment",
			}
		}
		if req.Cached.KeyInputs.PinnedDepsDigest != req.KeyInputs.PinnedDepsDigest {
			return ReuseDecision{
				Allowed: false,
				Code:    "pinned_deps_mismatch",
				Reason:  "cached pinned dependency digest differs from current resolved module tree",
			}
		}
	}
	if req.Strict {
		if !req.Cached.IsStrictVerifiedFullPass() {
			return ReuseDecision{
				Allowed: false,
				Code:    "evidence_unverified",
				Reason:  fmt.Sprintf("strict mode requires a directly executed full pass (got coverage=%q evidence=%q provenance=%q)", req.Cached.Coverage, req.Cached.Evidence, req.Cached.Provenance),
			}
		}
	} else if !req.Cached.IsVerifiedFullPass() {
		return ReuseDecision{
			Allowed: false,
			Code:    "evidence_unverified",
			Reason:  fmt.Sprintf("cached entry is not a verified full pass (coverage=%q evidence=%q exit=%d)", req.Cached.Coverage, req.Cached.Evidence, req.Cached.ExitCode),
		}
	}

	if speculativeUnisolated {
		return ReuseDecision{
			Allowed:     true,
			Speculative: true,
			Code:        "speculative_unisolated_hit",
			Reason:      fmt.Sprintf("reused speculative fast-mode pass on unisolated host (scope=%s, inputs=%s); run in an isolated sandbox or --strict for verified full coverage", effectiveScopeLabel(req.Cached.Scope), comp),
		}
	}

	return ReuseDecision{
		Allowed: true,
		Code:    "exact_hit",
		Reason:  fmt.Sprintf("reused verified full pass (scope=%s, inputs=%s, evidence=%s)", effectiveScopeLabel(req.Cached.Scope), comp, req.Cached.Evidence),
	}
}

// ReuseWriteRequest carries the signals checked before persisting a full-target
// ActionResult into the Action CAS.
type ReuseWriteRequest struct {
	TargetCacheMode    CacheMode
	InputCompleteness  InputCompleteness
	UnaccountedChange  bool
	TraceIncomplete    bool
	PinnedDepsRequired bool
	Result             *ActionResult
}

// EvaluateReuseWrite is the write-side half of the centralized reuse policy,
// shared by `Engine.RunBuild` and `cache.ValidateFullActionPut`.
func EvaluateReuseWrite(req ReuseWriteRequest) ReuseDecision {
	res := req.Result
	if res == nil || strings.TrimSpace(res.ActionKey) == "" {
		return ReuseDecision{
			Allowed: false,
			Code:    "invalid_result",
			Reason:  "ActionResult is nil or missing ActionKey",
		}
	}
	if res.IsTestCase {
		return ReuseDecision{
			Allowed: false,
			Code:    "per_test_entry",
			Reason:  "per-test ActionResult must use PutTestCase, not full-action Put",
		}
	}
	if req.TargetCacheMode == CacheNone {
		return ReuseDecision{
			Allowed: false,
			Code:    "cache_disabled",
			Reason:  "target disables caching (cache_mode=none)",
		}
	}
	if req.UnaccountedChange {
		return ReuseDecision{
			Allowed: false,
			Code:    "unaccounted_change",
			Reason:  "refusing to persist result produced under unaccounted workspace change",
		}
	}
	if res.ExitCode == 0 {
		if req.PinnedDepsRequired && (res.KeyInputs == nil || strings.TrimSpace(res.KeyInputs.PinnedDepsDigest) == "") {
			return ReuseDecision{
				Allowed: false,
				Code:    "pinned_deps_digest_missing",
				Reason:  "refusing to cache passing result consuming external modules without a content-verified PinnedDepsDigest",
			}
		}
		comp := req.InputCompleteness
		if comp == "" {
			comp = res.InputCompleteness
		}
		normComp := NormalizeInputCompleteness(comp)
		if !normComp.IsTrustedForReuse() {
			return ReuseDecision{
				Allowed: false,
				Code:    "uncertain_inputs",
				Reason:  fmt.Sprintf("refusing to cache passing result with missing, unrecognized, or uncertain input completeness (%q)", comp),
			}
		}
		if res.InputCompleteness != "" && !NormalizeInputCompleteness(res.InputCompleteness).IsTrustedForReuse() {
			return ReuseDecision{
				Allowed: false,
				Code:    "uncertain_inputs",
				Reason:  fmt.Sprintf("refusing to cache passing result with unrecognized or uncertain result input completeness (%q)", res.InputCompleteness),
			}
		}
		if req.TraceIncomplete || res.TraceIncomplete {
			return ReuseDecision{
				Allowed: false,
				Code:    "trace_incomplete",
				Reason:  "refusing to cache passing result with incomplete live dependency trace",
			}
		}
		if normComp == InputsToolchainAndTraced && res.TracePolicyVersion != CurrentTracePolicyVersion {
			return ReuseDecision{
				Allowed: false,
				Code:    "trace_policy_mismatch",
				Reason:  fmt.Sprintf("refusing to cache traced passing result with incompatible trace policy version %d (required %d)", res.TracePolicyVersion, CurrentTracePolicyVersion),
			}
		}
		switch res.Coverage {
		case "", CoverageFull:
		default:
			return ReuseDecision{
				Allowed: false,
				Code:    "partial_coverage",
				Reason:  fmt.Sprintf("refusing to cache non-full passing ActionResult (coverage=%s)", res.Coverage),
			}
		}
		if res.Evidence == EvidenceUnverified {
			return ReuseDecision{
				Allowed: false,
				Code:    "evidence_unverified",
				Reason:  "refusing to cache unverified passing ActionResult under full-action key",
			}
		}
		if res.Evidence == EvidenceVerifiedEquivalence && res.BaselineActionKey == "" {
			return ReuseDecision{
				Allowed: false,
				Code:    "missing_baseline",
				Reason:  "verified_equivalence ActionResult requires non-empty BaselineActionKey",
			}
		}
		if res.Evidence == "" && res.Provenance == "definition-cutoff" && res.BaselineActionKey == "" {
			return ReuseDecision{
				Allowed: false,
				Code:    "missing_baseline",
				Reason:  "definition-cutoff ActionResult requires BaselineActionKey",
			}
		}
		if res.Provenance == "per-test-cas" && res.BaselineActionKey == "" {
			return ReuseDecision{
				Allowed: false,
				Code:    "missing_baseline",
				Reason:  "per-test-cas ActionResult requires BaselineActionKey",
			}
		}
	}
	return ReuseDecision{
		Allowed: true,
		Code:    "cacheable",
		Reason:  "ActionResult satisfies centralized cache-reuse write policy",
	}
}

func scopeReuseAllowed(requestedScope, cachedScope string) bool {
	req := strings.TrimSpace(requestedScope)
	if req == "" {
		req = "main"
	}
	cached := strings.TrimSpace(cachedScope)
	if cached == "" {
		cached = "main"
	}
	if req == "main" {
		return cached == "main"
	}
	return cached == req || cached == "main"
}

func effectiveScopeLabel(scope string) string {
	s := strings.TrimSpace(scope)
	if s == "" {
		return "main"
	}
	return s
}

func stringMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}
