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

// WorkflowDefinitionRecord is a projected workflow catalog row.
type WorkflowDefinitionRecord struct {
	AccountID             string
	WorkflowID            string
	Name                  string
	Folder                string
	ConfigFile            string
	SourceOrigin          string // config_workflows | config_checks | workflow_file
	DisplayName           string
	Description           string
	CurrentRevisionDigest string
	TargetSliceID         string
	TargetSliceHandle     string
	BindingStatus         string
	Enabled               bool
	HasManual             bool
	HasSchedule           bool
	IsCheckProducer       bool
	SourceRef             string
	DefinitionCommit      string
	UpdatedAt             time.Time
}

// WorkflowDefinitionTriggerRecord maps a workflow to an event kind it subscribes to.
type WorkflowDefinitionTriggerRecord struct {
	AccountID  string
	WorkflowID string
	EventKind  string
	Folder     string
}

// WorkflowDefinitionCheckRecord maps a workflow to a check it produces.
type WorkflowDefinitionCheckRecord struct {
	AccountID    string
	WorkflowID   string
	CheckKey     string
	Folder       string
	ProducerMode string // workflow | step | explicit
	Required     bool
	LocalCI      string // trusted | review | disabled
}

// WorkflowDefinitionProblemRecord captures a parse/validation error in a folder config.
type WorkflowDefinitionProblemRecord struct {
	AccountID        string
	ProblemKey       string
	Folder           string
	ConfigFile       string
	Name             string
	Message          string
	DefinitionCommit string
	UpdatedAt        time.Time
}

// WorkflowScheduleRecord tracks cron firing state for a scheduled workflow.
type WorkflowScheduleRecord struct {
	AccountID    string
	WorkflowID   string
	Folder       string
	CronExpr     string
	Timezone     string
	MissedPolicy string
	NextFireAt   time.Time
	LastFiredAt  *time.Time
	ScheduleGen  int64
	UpdatedAt    time.Time
}

// WorkflowInboundWebhookRecord configures an inbound webhook endpoint for a workflow.
type WorkflowInboundWebhookRecord struct {
	AccountID         string
	WorkflowID        string
	Folder            string
	SecretName        string
	SignatureHeader   string
	SignatureScheme   string
	DeliveryIDHeader  string
	RequireDeliveryID bool
	DedupeTTLSec      int
	UpdatedAt         time.Time
}

// WorkflowCatalogSnapshot holds the complete projected catalog for one account commit.
type WorkflowCatalogSnapshot struct {
	SourceRef        string
	DefinitionCommit string
	Revisions        []WorkflowRevisionRecord
	Definitions      []WorkflowDefinitionRecord
	Triggers         []WorkflowDefinitionTriggerRecord
	Checks           []WorkflowDefinitionCheckRecord
	Problems         []WorkflowDefinitionProblemRecord
	Schedules        []WorkflowScheduleRecord
	InboundWebhooks  []WorkflowInboundWebhookRecord
}

// WorkflowCatalogFilter filters projected workflow catalog queries.
type WorkflowCatalogFilter struct {
	AccountID       string
	TargetSliceID   string
	FolderPrefix    string
	ExactFolder     string
	EventKind       string
	HasSchedule     *bool
	HasManual       *bool
	IsCheckProducer *bool
	Query           string
	IncludeDisabled bool
	Limit           int
	Cursor          string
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
	ID               string
	AccountID        string
	Kind             string
	RootEventID      string
	CausalDepth      int
	TrustLevel       string // "trusted" | "external" | "untrusted"
	ActorSubjectID   string
	ChangesetID      string
	PatchsetID       string
	CommitID         string
	TargetRef        string
	TagName          string
	SliceID          string
	IssueID          string
	ChangedPathsJSON string
	PayloadJSON      string
	Attempts         int
	FannedOutAt      *time.Time
	LeaseUntil       *time.Time
	FailedAt         *time.Time
	LastError        string
	CreatedAt        time.Time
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
	ID                   string
	AccountID            string
	WorkflowID           string
	InvocationID         string
	ParentRunID          string
	ParentScopeID        string
	RootRunID            string
	ScopeKey             string // "root" or "step:<step_key>"
	StepKey              string
	StepIndex            int
	IsRoot               bool
	Attempt              int
	ExecutionEpoch       int
	RerunOf              string
	SupersededByRunID    string
	Folder               string
	Action               string
	EventID              string
	EventKind            string
	ChangesetID          string
	PatchsetID           string
	SubjectID            string
	CommitID             string
	TargetRef            string
	DefinitionCommitID   string
	ConfigFile           string
	TemplateID           string
	TemplateCommitID     string
	TriggeredBy          string
	TriggeredByKind      string
	InputsJSON           string
	StateJSON            string
	CallbackTokenHash    string
	Phase                string // queued | running | waiting | completed
	WaitingReason        string
	Conclusion           string // none | success | failure | infra_error | canceled | skipped | timed_out
	Reason               string
	ErrorMessage         string
	ResponseStatus       int
	QueueReason          string
	ExecutionTarget      string // runner | hosted | server
	TrustClass           string // hosted | pool | self_hosted
	AssignedRunnerID     string
	TargetSliceID        string
	TargetSliceHandle    string
	TargetSliceVersion   int64
	CheckoutPrefixesJSON string
	CheckoutScopeHash    string
	AuthorityDigest      string
	PinnedCommitID       string
	NextAttemptAt        *time.Time
	Deadline             *time.Time
	ExitCode             *int
	DetailsURL           string
	MetricsJSON          string
	LogObjectKey         string
	LogArchivedSeq       int64
	MinRetainedSeq       int64
	CreatedAt            time.Time
	StartedAt            *time.Time
	FinishedAt           *time.Time
	UpdatedAt            time.Time
}

// WorkflowRunFilter filters ListRuns queries BEFORE cursor pagination.
type WorkflowRunFilter struct {
	AccountID    string
	WorkflowID   string
	ChangesetID  string
	PatchsetID   string
	SubjectID    string
	ParentRunID  string
	Folder       string
	EventKind    string
	Phase        string
	Conclusion   string
	IncludeSteps bool
	Limit        int
	Cursor       string
}

// WorkflowRunLogRecord is one sequenced log chunk for a WorkflowRun.
type WorkflowRunLogRecord struct {
	RunID          string
	Seq            int64
	ExecutionEpoch int
	Stream         string
	Chunk          string
	CreatedAt      time.Time
}

// WorkflowArtifactRecord is a staged or promoted run artifact.
type WorkflowArtifactRecord struct {
	ID           string
	AccountID    string
	RunID        string
	RootRunID    string
	Attempt      int
	Folder       string
	Name         string
	SHA256       string
	SizeBytes    int64
	Confidential bool
	State        string // staged | promoted
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// WorkflowCacheRecord tracks confidentiality-tiered workflow caches.
type WorkflowCacheRecord struct {
	AccountID              string
	Folder                 string
	CacheKey               string
	RuntimeArch            string
	SHA256                 string
	SizeBytes              int64
	Confidential           bool
	ShareWithUntrustedRead bool
	UpdatedAt              time.Time
	ExpiresAt              time.Time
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
	ProducerMode           string // workflow | step | explicit | external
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

// CheckVerdictSummaryRow is a compact projection for batch changeset list views.
type CheckVerdictSummaryRow struct {
	PatchsetID    string
	CheckKey      string
	Status        string
	Required      bool
	Applicability string
	EvidenceKind  string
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
	// Revisions & projected catalog.
	PutRevision(ctx context.Context, rev WorkflowRevisionRecord) error
	GetRevision(ctx context.Context, revisionDigest string) (WorkflowRevisionRecord, error)
	ReplaceAccountCatalog(ctx context.Context, accountID string, snap WorkflowCatalogSnapshot) error
	GetWorkflowDefinition(ctx context.Context, accountID, workflowID string) (WorkflowDefinitionRecord, error)
	ListWorkflowDefinitions(ctx context.Context, filter WorkflowCatalogFilter) ([]WorkflowDefinitionRecord, []WorkflowDefinitionProblemRecord, string, error)
	ListWorkflowDefinitionsByEvent(ctx context.Context, accountID, eventKind string) ([]WorkflowDefinitionRecord, error)
	ListWorkflowChecksAtFolder(ctx context.Context, accountID, folder string) ([]WorkflowDefinitionCheckRecord, error)
	GetInboundWebhook(ctx context.Context, accountID, workflowID string) (WorkflowInboundWebhookRecord, error)
	ListDueSchedules(ctx context.Context, now time.Time, limit int) ([]WorkflowScheduleRecord, error)
	AdvanceSchedule(ctx context.Context, accountID, workflowID string, expectedGen int64, firedAt, nextFireAt time.Time) (bool, error)

	// Slice binding grants.
	GrantSliceBinding(ctx context.Context, grant WorkflowSliceGrantRecord) error
	HasActiveSliceBinding(ctx context.Context, accountID, workflowID, sliceID string, sliceVersion int64, scopeHash, authorityDigest string) (bool, error)
	ListSliceBindings(ctx context.Context, accountID, workflowID, sliceID string, includeRevoked bool) ([]WorkflowSliceGrantRecord, error)
	RevokeSliceBinding(ctx context.Context, accountID, workflowID, sliceID string, sliceVersion int64, scopeHash, authorityDigest string) (revokedRunIDs []string, err error)

	// Deduplicated events, fan-out queue & invocations.
	IngestDeduplicatedEvent(ctx context.Context, ev WorkflowEventRecord, workflowID, sourceKind, dedupeKey string, dedupeTTL time.Duration) (effectiveEventID string, deduplicated bool, err error)
	GetWorkflowEvent(ctx context.Context, eventID string) (WorkflowEventRecord, error)
	ClaimPendingWorkflowEvents(ctx context.Context, limit int, lease time.Duration) ([]WorkflowEventRecord, error)
	MarkWorkflowEventFannedOut(ctx context.Context, eventID string) error
	MarkWorkflowEventFailed(ctx context.Context, eventID, errMsg string, terminal bool) error
	CountEventsByRoot(ctx context.Context, rootEventID string) (int, error)
	CreateOrGetInvocation(ctx context.Context, inv WorkflowInvocationRecord) (WorkflowInvocationRecord, bool, error)
	GetInvocation(ctx context.Context, invocationID string) (WorkflowInvocationRecord, error)
	GetInvocationsByIDs(ctx context.Context, invocationIDs []string) (map[string]WorkflowInvocationRecord, error)
	UpdateInvocationStatus(ctx context.Context, invocationID, status string) error

	// 24h RPC/MCP mutation idempotency deduplication (M5).
	GetIdempotencyKey(ctx context.Context, accountID, scope, key string) (resultRunID string, found bool, err error)
	PutIdempotencyKey(ctx context.Context, accountID, scope, key, resultRunID string, ttl time.Duration) (existingRunID string, inserted bool, err error)

	// Runs, queries, mutually exclusive starts, claims, fencing, retries, pipelines, cancellation.
	CreateRootRun(ctx context.Context, run WorkflowRunRecord) error
	CreateChildRun(ctx context.Context, parentRunID string, child WorkflowRunRecord) error
	GetRun(ctx context.Context, runID string) (WorkflowRunRecord, error)
	ListRuns(ctx context.Context, filter WorkflowRunFilter) ([]WorkflowRunRecord, string, error)
	ListChildRuns(ctx context.Context, parentRunID string) ([]WorkflowRunRecord, error)
	ListChildRunsByParentIDs(ctx context.Context, parentRunIDs []string) (map[string][]WorkflowRunRecord, error)
	ListRunnerRunsSince(ctx context.Context, runnerIDs []string, since time.Time, limit int) ([]WorkflowRunRecord, error)
	ListClaimableRunnerRuns(ctx context.Context, limit int) ([]WorkflowRunRecord, error)
	CountEligibleQueuedRuns(ctx context.Context, runnerID string) (int, error)
	ListHostedDispatchableRuns(ctx context.Context, limit int) ([]WorkflowRunRecord, error)
	ClaimRunnerRun(ctx context.Context, runID, runnerID, sessionID, leaseID string, pendingSeq int64, dispatchTTL, leaseTTL time.Duration) (WorkflowRunRecord, WorkflowLeaseRecord, error)
	StartHostedRun(ctx context.Context, runID, leaseID string, pendingSeq int64, leaseTTL time.Duration) (WorkflowRunRecord, WorkflowLeaseRecord, error)
	AckDispatch(ctx context.Context, runID string, epoch int) error
	RenewLease(ctx context.Context, runID string, epoch int, leaseTTL time.Duration) error
	ListActiveRunnerLeases(ctx context.Context, runnerID, sessionID string) ([]WorkflowLeaseRecord, error)
	ListExpiredLeases(ctx context.Context, now time.Time, limit int) ([]WorkflowLeaseRecord, error)
	ListExpiredDispatches(ctx context.Context, now time.Time, limit int) ([]WorkflowLeaseRecord, error)
	ListExpiredRunDeadlines(ctx context.Context, now time.Time, limit int) ([]WorkflowRunRecord, error)
	ExpireStaleLease(ctx context.Context, runID string, epoch int, reason string) (bool, error)
	ExpireLeaseIfStale(ctx context.Context, runID string, epoch int, reason string, now time.Time) (bool, error)
	SetRunDeadline(ctx context.Context, runID string, epoch int, deadline *time.Time) error
	SetRunWaitingForSteps(ctx context.Context, runID string, epoch int, deadline *time.Time) error
	ReleaseLeaseForCallback(ctx context.Context, runID string, epoch int, deadline time.Time) error
	SetRunCallbackTokenHash(ctx context.Context, runID string, epoch int, tokenHash string) error
	StartCallback(ctx context.Context, runID, leaseID string, pendingSeq int64, leaseTTL time.Duration) (WorkflowRunRecord, WorkflowLeaseRecord, error)
	StartCallbackWithToken(ctx context.Context, runID, callbackTokenHash, leaseID string, pendingSeq int64, leaseTTL time.Duration) (WorkflowRunRecord, WorkflowLeaseRecord, error)
	VerifyActiveRunAccess(ctx context.Context, runID string, epoch int) error
	ReplaceRootRun(ctx context.Context, invocationID, expectedCurrentRunID string, nextRun WorkflowRunRecord, isManualRerun bool) (WorkflowRunRecord, error)
	RetryChildStep(ctx context.Context, invocationID, parentRunID, oldChildRunID string, nextChild WorkflowRunRecord, stepMaxAttempts int) (WorkflowRunRecord, error)
	CancelRunTree(ctx context.Context, rootRunID, reason string) (canceledIDs []string, err error)
	CancelOpenRunsForChangesetBeforePatchset(ctx context.Context, changesetID, currentPatchsetID string) ([]string, error)
	FinishRunAndPromoteStaged(ctx context.Context, runID string, epoch int, conclusion, reason string, exitCode *int) (promotedCodeIntel []StagedCodeIntelRecord, err error)
	SetRunFailureDetails(ctx context.Context, runID string, epoch int, errMsg string, responseStatus int, metricsJSON string) error
	SetRunQueueReason(ctx context.Context, runID, queueReason string) error
	SetRunDetailsURL(ctx context.Context, runID string, epoch int, detailsURL string) error
	GetRunState(ctx context.Context, runID string, epoch int) (string, error)
	SetRunState(ctx context.Context, runID string, epoch int, stateJSON string) error
	SetRunOutput(ctx context.Context, runID string, epoch int, key, value string) error
	ListRunOutputs(ctx context.Context, runID string) (map[string]string, error)
	ListRunOutputsByRunIDs(ctx context.Context, runIDs []string) (map[string]map[string]string, error)
	AppendRunLog(ctx context.Context, runID string, epoch int, seq int64, stream, chunk string) (inserted bool, assignedSeq int64, err error)
	ListRunLogs(ctx context.Context, runID string, afterSeq int64, limit int) (logs []WorkflowRunLogRecord, minRetained, archivedSeq int64, hasMore bool, err error)

	// Artifacts, confidentiality-tiered caches, concurrency reservations & staged SCIP.
	StageArtifact(ctx context.Context, art WorkflowArtifactRecord, epoch int) error
	ListRunArtifacts(ctx context.Context, runID string, attempt int, promotedOnly bool) ([]WorkflowArtifactRecord, error)
	GetRunArtifact(ctx context.Context, runID string, attempt int, name string) (WorkflowArtifactRecord, error)
	GetWorkflowCache(ctx context.Context, accountID, folder, cacheKey, runtimeArch string) (WorkflowCacheRecord, error)
	UpsertWorkflowCache(ctx context.Context, cache WorkflowCacheRecord) error
	AcquireConcurrency(ctx context.Context, namespace, scopeKey, groupName, holderInvocationID string, ttl time.Duration, pendingSeq int64) error
	ReleaseConcurrency(ctx context.Context, namespace, scopeKey, groupName, holderInvocationID string) error
	StageCodeIntel(ctx context.Context, rec StagedCodeIntelRecord) error

	// PK-fenced deadline scheduler claims & watermark GC (H26).
	MaxSchedulerAlarmSeq(ctx context.Context) (int64, error)
	FenceExpiredPendingSeqs(ctx context.Context, expiredSeqs []int64) error
	GCAlarmClaims(ctx context.Context, minActiveSeq int64, olderThan time.Time) (newPrunedThrough int64, deleted int64, err error)
	NextEarliestDeadline(ctx context.Context) (*time.Time, error)

	// Validation subjects, immutable requirement sets, append-only evidence, verdicts & trust allowances.
	CreateOrGetValidationSubject(ctx context.Context, subj ValidationSubjectRecord) (ValidationSubjectRecord, error)
	GetValidationSubject(ctx context.Context, subjectID string) (ValidationSubjectRecord, error)
	GetValidationSubjectByPatchset(ctx context.Context, changesetID, patchsetID string) (ValidationSubjectRecord, error)
	SupersedeValidationSubjectsForChangeset(ctx context.Context, changesetID, activePatchsetID string) error
	CreateRequirementSet(ctx context.Context, set CheckRequirementSetRecord, reqs []CheckRequirementRecord) error
	GetRequirementSet(ctx context.Context, requirementSetID string) (CheckRequirementSetRecord, []CheckRequirementRecord, error)
	RecordCheckEvidenceAndVerdict(ctx context.Context, ev CheckEvidenceRecord, isOverride bool) (CheckVerdictRecord, error)
	GetCheckEvidence(ctx context.Context, evidenceID string) (CheckEvidenceRecord, error)
	ListCheckEvidence(ctx context.Context, subjectID, checkKey string) ([]CheckEvidenceRecord, error)
	FindReusableEvidenceByFingerprint(ctx context.Context, checkKey, fingerprint string) (CheckEvidenceRecord, error)
	ListCheckVerdicts(ctx context.Context, requirementSetID string) ([]CheckVerdictRecord, error)
	ListCheckVerdictsByPatchsets(ctx context.Context, patchsetIDs []string) (map[string][]CheckVerdictSummaryRow, error)
	EvaluateSubjectReadiness(ctx context.Context, subjectID string, expectedGeneration int, expectedPolicyCommit string) (ready bool, failing []string, pending []string, err error)
	AllowPatchsetSecrets(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (allowance PatchsetSecretAllowance, created bool, err error)
	GetPatchsetSecretAllowance(ctx context.Context, changesetID, patchsetID string) (PatchsetSecretAllowance, error)
	ApprovePatchsetCI(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (allowance PatchsetCIAllowance, created bool, err error)
	GetPatchsetCIAllowance(ctx context.Context, changesetID, patchsetID string) (PatchsetCIAllowance, error)
}
