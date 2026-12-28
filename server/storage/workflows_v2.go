package storage

import (
	"context"
	"errors"
	"time"
)

// Workflow v2 domain errors.
var (
	ErrStaleEpoch        = errors.New("stale execution epoch or revoked lease")
	ErrFenceAborted      = errors.New("scheduler alarm claim fenced as aborted")
	ErrGrantRevoked      = errors.New("slice binding grant revoked or missing")
	ErrRetryBudgetSpent  = errors.New("invocation retry budget exhausted")
	ErrConcurrencyBusy   = errors.New("concurrency group reservation held")
	ErrPolicyStale       = errors.New("requirement set policy stale")
	ErrOwnershipMismatch = errors.New("check producer ownership violation")
)

// WorkflowRevisionRecord is an immutable compiled workflow revision.
type WorkflowRevisionRecord struct {
	RevisionDigest     string
	AccountID          string
	WorkflowID         string
	CompiledSpecJSON   string
	AuthorityDigest    string
	TemplatePinsJSON   string
	ServiceDigestsJSON string
	CreatedAt          time.Time
}

// WorkflowSliceGrantRecord binds a privileged cross-folder workflow to an exact
// slice version, checkout scope, and resolved authority_digest (C9).
type WorkflowSliceGrantRecord struct {
	AccountID           string
	WorkflowID          string
	TargetSliceID       string
	TargetSliceVersion  int64
	CheckoutScopeHash   string
	AuthorityDigest     string
	DefiningFolder      string
	ApprovedBySubjectID string
	ApprovedAt          time.Time
	RevokedAt           *time.Time
}

// WorkflowEventRecord is a durable trigger event row.
type WorkflowEventRecord struct {
	ID          string
	AccountID   string
	Kind        string
	RootEventID string
	CausalDepth int
	TrustLevel  string // "trusted" | "external" | "untrusted"
	ChangesetID string
	PatchsetID  string
	CommitID    string
	SliceID     string
	IssueID     string
	PayloadJSON string
	CreatedAt   time.Time
}

// WorkflowInvocationRecord is a deduplicated logical execution invocation (C1).
type WorkflowInvocationRecord struct {
	ID                 string
	AccountID          string
	WorkflowID         string
	EventID            string
	InvocationKey      string
	RevisionDigest     string
	SubjectID          string
	RequirementSetID   string
	CurrentRunID       string
	AttemptsUsed       int
	MaxAttempts        int
	ManualReruns       int
	IsPreview          bool
	PreviewChangesetID string
	PreviewPatchsetID  string
	TrustLevel         string
	Status             string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// WorkflowRunRecord is a concrete root or child-step execution attempt (C1).
type WorkflowRunRecord struct {
	ID                 string
	AccountID          string
	WorkflowID         string
	InvocationID       string
	ParentRunID        string
	ParentScopeID      string
	RootRunID          string
	ScopeKey           string // "root" or "step:<step_key>"
	StepKey            string
	StepIndex          int
	IsRoot             bool
	Attempt            int
	ExecutionEpoch     int
	RerunOf            string
	SupersededByRunID  string
	ChangesetID        string
	PatchsetID         string
	SubjectID          string
	Phase              string // queued | running | waiting | completed
	WaitingReason      string
	Conclusion         string // none | success | failure | error | canceled | skipped | timed_out
	Reason             string
	ExecutionTarget    string // runner | hosted | server
	TrustClass         string // hosted | pool | self_hosted
	AssignedRunnerID   string
	TargetSliceID      string
	TargetSliceVersion int64
	CheckoutScopeHash  string
	AuthorityDigest    string
	NextAttemptAt      *time.Time
	Deadline           *time.Time
	ExitCode           *int
	DetailsURL         string
	MetricsJSON        string
	LogObjectKey       string
	LogArchivedSeq     int64
	MinRetainedSeq     int64
	CreatedAt          time.Time
	StartedAt          *time.Time
	FinishedAt         *time.Time
	UpdatedAt          time.Time
}

// WorkflowLeaseRecord tracks epoch-fenced active execution leases (C5, H9).
type WorkflowLeaseRecord struct {
	RunID             string
	ExecutionEpoch    int
	LeaseID           string
	RunnerID          string
	RunnerSessionID   string
	DispatchState     string // claimed | dispatched | acked
	DispatchExpiresAt *time.Time
	LeaseState        string // active | released | revoked | expired
	LeaseExpiresAt    time.Time
	UpdatedAt         time.Time
}

// ValidationSubjectRecord represents a patchset, speculative_batch, or merge_candidate (C7).
type ValidationSubjectRecord struct {
	ID                     string
	AccountID              string
	SliceID                string
	SubjectKind            string // patchset | speculative_batch | merge_candidate
	SubjectKey             string
	ChangesetID            string
	PatchsetID             string
	BatchID                string
	BatchGeneration        int64
	OrderedPatchsetsHash   string
	OrderedPatchsetsJSON   string
	BaseCommitID           string
	ResultTreeID           string
	ActiveGeneration       int
	ActiveRequirementSetID string
	Status                 string // active | superseded | landed | abandoned
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// CheckRequirementSetRecord is an immutable policy evaluation snapshot (C3).
type CheckRequirementSetRecord struct {
	ID                   string
	SubjectID            string
	PolicyCommitID       string
	PolicyDigest         string
	EvaluationGeneration int
	EvaluationStatus     string // ok | config_error
	ErrorMessage         string
	CreatedAt            time.Time
}

// CheckRequirementRecord is one declared requirement within a requirement set.
type CheckRequirementRecord struct {
	RequirementSetID       string
	CheckKey               string
	ProducerWorkflowID     string
	ProducerRevisionDigest string
	ProducerMode           string // workflow | step | explicit
	ProducerStepID         string
	Required               bool
	LocalCI                string
	Applicability          string // applicable | not_applicable
	ApplicabilityReason    string
}

// CheckEvidenceRecord is an append-only verdict report with strict provenance (H2, C8).
type CheckEvidenceRecord struct {
	ID                  string
	SubjectID           string
	RequirementSetID    string
	CheckKey            string
	EvidenceKind        string // platform_execution | runner_execution | user_attestation | external_attestation | administrative_override
	ReportedStatus      string // queued | running | passed | failed | errored | skipped | canceled
	Conclusion          string
	Reason              string
	InvocationID        string
	RunID               string
	ExecutionEpoch      *int
	Summary             string
	DetailsURL          string
	AnnotationsJSON     string
	LogObjectKey        string
	LocalProofJSON      string
	EvidenceFingerprint string
	ReusedFromSubjectID string
	ActorSubjectID      string
	OverrideReason      string
	CreatedAt           time.Time
}

// CheckVerdictRecord is the requirement-set-bound materialized verdict (C2, C3).
type CheckVerdictRecord struct {
	RequirementSetID   string
	SubjectID          string
	CheckKey           string
	Status             string
	VerdictGeneration  int
	ActiveEvidenceID   string
	OverrideEvidenceID string
	UpdatedAt          time.Time
}

// StagedCodeIntelRecord represents a private staged SCIP upload promoted only on fenced success (H28).
type StagedCodeIntelRecord struct {
	ID             string
	RunID          string
	ExecutionEpoch int
	SliceID        string
	CommitID       string
	PathPrefix     string
	Indexer        string
	ObjectKey      string
	State          string // staged | promoted | discarded
	CreatedAt      time.Time
}

// SchedulerWatermarkRecord tracks durable next-deadline and monotonic fence GC state (H26).
type SchedulerWatermarkRecord struct {
	SingletonID        string
	PrunedThroughSeq   int64
	EarliestDeadlineAt *time.Time
	ObservedAlarmGen   int64
	UpdatedAt          time.Time
}

// WorkflowV2Store is the unified portable persistence contract for Workflows & Checks v2.
type WorkflowV2Store interface {
	// Revisions & slice grants.
	PutRevision(ctx context.Context, rev WorkflowRevisionRecord) error
	GrantSliceBinding(ctx context.Context, grant WorkflowSliceGrantRecord) error
	RevokeSliceBinding(ctx context.Context, accountID, workflowID, sliceID string, sliceVersion int64, scopeHash, authorityDigest string) (revokedRunIDs []string, err error)

	// Deduplicated events & invocations.
	IngestDeduplicatedEvent(ctx context.Context, ev WorkflowEventRecord, workflowID, sourceKind, dedupeKey string, dedupeTTL time.Duration) (effectiveEventID string, deduplicated bool, err error)
	CreateOrGetInvocation(ctx context.Context, inv WorkflowInvocationRecord) (WorkflowInvocationRecord, bool, error)

	// Runs, mutually exclusive starts, claims, fencing, retries, pipelines, cancellation.
	CreateRootRun(ctx context.Context, run WorkflowRunRecord) error
	CreateChildRun(ctx context.Context, parentRunID string, child WorkflowRunRecord) error
	ClaimRunnerRun(ctx context.Context, runID, runnerID, sessionID, leaseID string, pendingSeq int64, dispatchTTL, leaseTTL time.Duration) (WorkflowRunRecord, WorkflowLeaseRecord, error)
	StartHostedRun(ctx context.Context, runID, leaseID string, pendingSeq int64, leaseTTL time.Duration) (WorkflowRunRecord, WorkflowLeaseRecord, error)
	AckDispatch(ctx context.Context, runID string, epoch int) error
	ReleaseLeaseForCallback(ctx context.Context, runID string, epoch int, deadline time.Time) error
	StartCallback(ctx context.Context, runID, leaseID string, pendingSeq int64, leaseTTL time.Duration) (WorkflowRunRecord, WorkflowLeaseRecord, error)
	VerifyActiveRunAccess(ctx context.Context, runID string, epoch int) error
	ReplaceRootRun(ctx context.Context, invocationID, expectedCurrentRunID string, nextRun WorkflowRunRecord, isManualRerun bool) (WorkflowRunRecord, error)
	RetryChildStep(ctx context.Context, invocationID, parentRunID, oldChildRunID string, nextChild WorkflowRunRecord, stepMaxAttempts int) (WorkflowRunRecord, error)
	CancelRunTree(ctx context.Context, rootRunID, reason string) (canceledIDs []string, err error)
	FinishRunAndPromoteStaged(ctx context.Context, runID string, epoch int, conclusion, reason string, exitCode *int) (promotedCodeIntel []StagedCodeIntelRecord, err error)

	// Concurrency reservations & staged SCIP.
	AcquireConcurrency(ctx context.Context, namespace, scopeKey, groupName, holderInvocationID string, ttl time.Duration, pendingSeq int64) error
	ReleaseConcurrency(ctx context.Context, namespace, scopeKey, groupName, holderInvocationID string) error
	StageCodeIntel(ctx context.Context, rec StagedCodeIntelRecord) error

	// PK-fenced deadline scheduler claims & watermark GC (H26).
	FenceExpiredPendingSeqs(ctx context.Context, expiredSeqs []int64) error
	GCAlarmClaims(ctx context.Context, minActiveSeq int64, olderThan time.Time) (newPrunedThrough int64, deleted int64, err error)
	NextEarliestDeadline(ctx context.Context) (*time.Time, error)

	// Validation subjects, immutable requirement sets, append-only evidence, verdicts.
	CreateOrGetValidationSubject(ctx context.Context, subj ValidationSubjectRecord) (ValidationSubjectRecord, error)
	CreateRequirementSet(ctx context.Context, set CheckRequirementSetRecord, reqs []CheckRequirementRecord) error
	RecordCheckEvidenceAndVerdict(ctx context.Context, ev CheckEvidenceRecord, isOverride bool) (CheckVerdictRecord, error)
	EvaluateSubjectReadiness(ctx context.Context, subjectID string, expectedGeneration int, expectedPolicyCommit string) (ready bool, failing []string, pending []string, err error)
}
