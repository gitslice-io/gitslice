package diag

// Severity classifies a normalized build or test diagnostic.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
	SeverityNotice  Severity = "notice"
)

// Diagnostic is the canonical polyglot diagnostic IR record emitted by
// compilers, linters, code generators, and test runners.
type Diagnostic struct {
	ActionID                    string   `json:"action_id,omitempty"`
	Target                      string   `json:"target"`
	Severity                    Severity `json:"severity"`
	Category                    string   `json:"category,omitempty"` // compile | vet | test | lint | codegen
	Code                        string   `json:"code,omitempty"`
	Path                        string   `json:"path,omitempty"`
	StartLine                   int      `json:"start_line,omitempty"`
	StartCol                    int      `json:"start_col,omitempty"`
	EndLine                     int      `json:"end_line,omitempty"`
	EndCol                      int      `json:"end_col,omitempty"`
	Message                     string   `json:"message"`
	Symbol                      string   `json:"symbol,omitempty"`
	TestName                    string   `json:"test_name,omitempty"`
	SuppressedDownstreamTargets []string `json:"suppressed_downstream_targets,omitempty"`
	SuppressedDownstreamErrors  int      `json:"suppressed_downstream_errors,omitempty"`
}

// TestCaseResult captures one normalized test outcome from a test runner.
type TestCaseResult struct {
	Target     string  `json:"target"`
	Package    string  `json:"package,omitempty"`
	Name       string  `json:"name"`
	Outcome    string  `json:"outcome"` // pass | fail | skip | flaky
	ElapsedSec float64 `json:"elapsed_sec,omitempty"`
	Output     string  `json:"output,omitempty"`
}

// TestDelta compares current test outcomes against base commit outcomes.
type TestDelta struct {
	NewlyFailing       []string `json:"newly_failing,omitempty"`
	NewlyPassing       []string `json:"newly_passing,omitempty"`
	PreExistingFailing []string `json:"pre_existing_failing,omitempty"`
	Flaky              []string `json:"flaky,omitempty"`
}

// AttestationWarning highlights edits that may weaken verification signals
// (deleted tests, added skips, or newly introduced lint/type suppressions).
type AttestationWarning struct {
	Kind    string `json:"kind"` // deleted_test | added_skip | added_suppression | weakened_assertions
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Symbol  string `json:"symbol,omitempty"`
	Message string `json:"message"`
}

// BuildAttestation is the tamper-evident verification receipt produced for a
// workspace or patchset run.
type BuildAttestation struct {
	Scope             string               `json:"scope"`
	ActionGraphDigest string               `json:"action_graph_digest"`
	VerifiedActions   int                  `json:"verified_actions"`
	CachedActions     int                  `json:"cached_actions"`
	EarlyCutoffHits   int                  `json:"early_cutoff_hits"`
	Warnings          []AttestationWarning `json:"warnings,omitempty"`
	Status            string               `json:"status"` // passed | failed
}

// BuildSummary aggregates execution, coverage, and cache performance metrics.
type BuildSummary struct {
	Status                string   `json:"status"`             // passed | failed | planned
	Coverage              string   `json:"coverage,omitempty"` // full | partial | skipped | unknown
	RequiredChecks        int      `json:"required_checks,omitempty"`
	VerifiedChecks        int      `json:"verified_checks,omitempty"`
	OmittedChecks         []string `json:"omitted_checks,omitempty"`
	TargetsTotal          int      `json:"targets_total"`
	TargetsSelected       int      `json:"targets_selected"`
	TargetsCached         int      `json:"targets_cached"`
	EarlyCutoffHits       int      `json:"early_cutoff_hits"`
	TargetsExecuted       int      `json:"targets_executed"`
	TargetsFailed         int      `json:"targets_failed"`
	TestsExecuted         int      `json:"tests_executed,omitempty"`
	TestsCached           int      `json:"tests_cached,omitempty"`
	TestsProvenEquivalent int      `json:"tests_proven_equivalent,omitempty"`
	TestsUnverified       int      `json:"tests_unverified,omitempty"`
	WidenedReason         string   `json:"widened_reason,omitempty"`
	DurationMs            int64    `json:"duration_ms"`
	CacheHitRatePct       int      `json:"cache_hit_rate_pct"`
}

// BuildReport is the compact, token-budgeted verification envelope returned by
// `gs verify`, `gs build`, `gs test`, and MCP build tools.
type BuildReport struct {
	Summary             BuildSummary         `json:"summary"`
	RootDiagnostics     []Diagnostic         `json:"root_diagnostics,omitempty"`
	TruncatedErrorCount int                  `json:"truncated_error_count,omitempty"`
	TestDelta           TestDelta            `json:"test_delta"`
	Attestation         *BuildAttestation    `json:"attestation,omitempty"`
	ActionHandles       []ActionHandleDigest `json:"action_handles,omitempty"`
}

// ActionHandleDigest exposes compact per-action handles so agents can inspect
// full logs, decision chains, reuse reasons, artifact bundles, or input diffs
// with `gs build explain <action-id>` and `gs build artifacts <action-id>`.
type ActionHandleDigest struct {
	ActionID         string   `json:"action_id"`
	Target           string   `json:"target"`
	Status           string   `json:"status"`             // cached | early_cutoff | passed | failed
	Coverage         string   `json:"coverage,omitempty"` // full | partial | skipped | unknown
	Evidence         string   `json:"evidence,omitempty"` // executed | exact_cache | verified_equivalence | unverified
	ReuseCode        string   `json:"reuse_code,omitempty"`
	ReuseReason      string   `json:"reuse_reason,omitempty"`
	ArtifactDir      string   `json:"artifact_dir,omitempty"`
	BaselineActionID string   `json:"baseline_action_id,omitempty"`
	DecisionChain    []string `json:"decision_chain,omitempty"`
	DurationMs       int64    `json:"duration_ms"`
	ExitCode         int      `json:"exit_code,omitempty"`
}
