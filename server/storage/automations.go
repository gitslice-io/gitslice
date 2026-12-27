package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Trigger run states (design/34_triggers.md).
const (
	AutomationRunQueued    = "queued"
	AutomationRunRunning   = "running"
	AutomationRunWaiting   = "waiting"
	AutomationRunSucceeded = "succeeded"
	AutomationRunFailed    = "failed"
	AutomationRunErrored   = "errored"
	AutomationRunCanceled  = "canceled"
	AutomationRunTimedOut  = "timed_out"
)

// AutomationRunFinal reports whether a run status is final.
func AutomationRunFinal(status string) bool {
	switch status {
	case AutomationRunSucceeded, AutomationRunFailed, AutomationRunErrored, AutomationRunCanceled, AutomationRunTimedOut:
		return true
	}
	return false
}

// AutomationRunOpen are the statuses of a run that has not finished.
var AutomationRunOpen = []string{AutomationRunQueued, AutomationRunRunning, AutomationRunWaiting}

// AutomationRun is one firing of one trigger for one event.
type AutomationRun struct {
	ID string
	// Account is the account's name; AutomationID is relative to its root.
	Account      string
	AutomationID string
	// Folder is the canonical folder that holds the trigger's .gitslice.
	Folder string
	// Action is "http", "worker", "check", or "bash".
	Action    string
	EventID   string
	EventKind string
	// For manual runs: actor username or subject id, and kind ("human" or "agent").
	TriggeredBy     string
	TriggeredByKind string
	// What the event is about, when it is about these.
	ChangesetID string
	PatchsetID  string
	CommitID    string
	TargetRef   string
	// DefinitionCommitID is the commit the trigger was read from.
	DefinitionCommitID string
	// ConfigFile is the historical canonical config path that defined this automation.
	ConfigFile string
	// RunnerDaemonID is the claiming self-hosted runner daemon ID, when claimed.
	RunnerDaemonID string
	// RerunOf is the source run ID when created via RerunAutomationRun.
	RerunOf string
	// IsPreview marks runs executed from an unlanded changeset definition (--from-changeset).
	IsPreview          bool
	PreviewChangesetID string
	PreviewPatchsetID  string
	// Immutable target-slice binding provenance captured when a slice-bound
	// workflow run is created.
	TargetSliceID      string
	TargetSliceHandle  string
	TargetSliceVersion int64
	CheckoutPrefixes   []string
	CheckoutScopeHash  string
	PinnedCommitID     string
	// ConcurrencyGroup is the trigger's concurrency_group: no two runs of
	// the account's triggers in one group run at once.
	ConcurrencyGroup string
	// DetailsURL is an outside page about the run (gs.setDetailsUrl).
	DetailsURL string
	// Reusable template provenance when executed via action.uses.
	TemplateID       string
	TemplateCommitID string
	// Multi-step pipeline linkage (set on child step runs).
	ParentRunID string
	StepIndex   int
	StepID      string
	// Outputs stores named key/value outputs emitted by this run.
	Outputs map[string]string
	// RunsOn names the self-hosted runner label when a bash run executes on
	// an account runner daemon instead of a Cloudflare Container.
	RunsOn string
	// Spec is the trigger as resolved (JSON), Payload the event envelope
	// (JSON), State what the script kept between calls (JSON or nil).
	Spec    []byte
	Payload []byte
	State   []byte
	Status  string
	// Attempt counts starts; MaxAttempts is 1 + the trigger's retry (or the
	// HTTP retry schedule's length).
	Attempt        int
	MaxAttempts    int
	Error          string
	ResponseStatus int
	LeaseUntil     time.Time
	NextAttemptAt  time.Time
	Deadline       time.Time
	CreatedAt      time.Time
	StartedAt      time.Time
	FinishedAt     time.Time
	UpdatedAt      time.Time
	// Metrics stores execution timing and cache telemetry reported by the runner.
	Metrics *corev1.RunMetrics
}

// AutomationRunUpdate changes a run's status. Zero times are left as they are.
type AutomationRunUpdate struct {
	Status         string
	Error          string
	ResponseStatus int
	NextAttemptAt  time.Time
	Deadline       time.Time
	LeaseUntil     time.Time
	Metrics        *corev1.RunMetrics
	RunnerDaemonID string
}

// AutomationRunFilter selects runs to list, newest first (or by step_index
// ascending when ParentRunID is set).
type AutomationRunFilter struct {
	Account         string
	AutomationID    string
	ChangesetID     string
	ParentRunID     string
	Folder          string
	FolderPrefixes  []string
	EventKind       string
	Status          string
	BeforeCreatedAt time.Time
	BeforeID        string
	Limit           int
}

// AutomationRunLog is one chunk of a run's log.
type AutomationRunLog struct {
	RunID     string
	Seq       int64
	Stream    string
	Chunk     string
	CreatedAt time.Time
}

// AutomationArtifact is metadata for a binary artifact stored in the server's
// object store and scoped to an automation run (or its pipeline root run).
type AutomationArtifact struct {
	ID        string
	Account   string
	RunID     string
	RootRunID string
	Folder    string
	Name      string
	SHA256    string
	SizeBytes int64
	CreatedAt time.Time
	ExpiresAt time.Time
}

// AutomationCache is metadata for a persistent build cache archive stored in
// the server's object store, scoped to an account and folder.
type AutomationCache struct {
	Account   string
	Folder    string
	Key       string
	SHA256    string
	SizeBytes int64
	UpdatedAt time.Time
	ExpiresAt time.Time
}

// AutomationArtifactObjectKey returns the canonical content-addressed
// object-store key for an automation artifact payload identified by its hex
// SHA-256 digest.
func AutomationArtifactObjectKey(sha256Hex string) string {
	return "automation-artifacts/" + strings.TrimSpace(sha256Hex)
}

// AutomationCacheObjectKey returns the canonical account-scoped,
// content-addressed object-store key for an automation build cache archive
// identified by its account slug and hex SHA-256 digest.
func AutomationCacheObjectKey(account, sha256Hex string) string {
	return "automation-caches/" + strings.TrimSpace(account) + "/" + strings.TrimSpace(sha256Hex)
}

// AutomationSchedule persists the next scheduled fire time for a cron automation.
type AutomationSchedule struct {
	Account            string
	Folder             string
	AutomationID       string
	CronExpr           string
	Timezone           string
	NextFireAt         time.Time
	LastFiredAt        time.Time
	DefinitionCommitID string
	ScheduleGen        int64
	UpdatedAt          time.Time
}

// ScheduleFireEventID derives a deterministic, globally unique webhook_events ID
// for one scheduled occurrence of (account, automationID, scheduleGen, cronExpr,
// timezone, scheduledAt) so transactional claims and deduplication survive
// process crashes and concurrent claimers.
func ScheduleFireEventID(account, automationID string, scheduleGen int64, cronExpr, timezone string, scheduledAt time.Time) string {
	if scheduleGen <= 0 {
		scheduleGen = 1
	}
	tz := strings.TrimSpace(timezone)
	if tz == "" {
		tz = "UTC"
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%s\x00%s",
		strings.TrimSpace(account),
		strings.TrimSpace(automationID),
		scheduleGen,
		strings.TrimSpace(cronExpr),
		tz,
		scheduledAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
	)))
	return "evt_sched_" + hex.EncodeToString(sum[:16])
}

// InboundWebhook persists a registered authenticated inbound webhook automation.
type InboundWebhook struct {
	Account            string
	Folder             string
	AutomationID       string
	SecretName         string
	SignatureHeader    string
	SignatureScheme    string
	DefinitionCommitID string
	UpdatedAt          time.Time
}

// AutomationStore keeps trigger runs and their logs.
type AutomationStore interface {
	// CreateAutomationRuns inserts runs, skipping any whose (account, trigger,
	// event) already exists, and returns the ones it inserted.
	CreateAutomationRuns(ctx context.Context, runs []AutomationRun) ([]AutomationRun, error)
	GetAutomationRun(ctx context.Context, id string) (*AutomationRun, error)
	ListAutomationRuns(ctx context.Context, filter AutomationRunFilter) ([]AutomationRun, error)
	// ClaimAutomationRun moves a queued run to running, counts an attempt and
	// leases it; ErrConflict when it is not queued.
	ClaimAutomationRun(ctx context.Context, id string, lease time.Duration) (*AutomationRun, error)
	// ClaimAutomationRunForRunner atomically claims a queued run and records the
	// claiming runner daemon ID when daemonID is non-empty.
	ClaimAutomationRunForRunner(ctx context.Context, id string, lease time.Duration, daemonID string) (*AutomationRun, error)
	// ExtendAutomationRunLease pushes the lease of a running run forward;
	// ErrConflict when it is not running.
	ExtendAutomationRunLease(ctx context.Context, id string, lease time.Duration) error
	// UpdateAutomationRun applies an update when the run's status is one of
	// from; ErrConflict otherwise. A final status sets finished_at, and any
	// status but running ends the lease.
	UpdateAutomationRun(ctx context.Context, id string, from []string, update AutomationRunUpdate) (*AutomationRun, error)
	// ClaimDueAutomationRuns returns up to limit queued runs whose next attempt
	// is due, oldest first, and moves their next attempt hold later so
	// other drains skip them meanwhile.
	ClaimDueAutomationRuns(ctx context.Context, limit int, hold time.Duration) ([]AutomationRun, error)
	// ExpiredAutomationRuns returns running runs whose lease ended and waiting
	// runs past their deadline.
	ExpiredAutomationRuns(ctx context.Context, limit int) ([]AutomationRun, error)
	// WaitingPipelineRuns returns open ActionSteps pipeline runs in waiting
	// status that have not passed their deadline, so the drain loop can advance
	// any pipeline whose child finished before a process crash.
	WaitingPipelineRuns(ctx context.Context, limit int) ([]AutomationRun, error)
	// OpenAutomationRuns lists the account's queued, running and waiting runs
	// of a trigger, for one changeset when changesetID is set.
	OpenAutomationRuns(ctx context.Context, account, triggerID, changesetID string) ([]AutomationRun, error)
	// OpenAutomationRunsInGroup lists the account's queued, running and waiting
	// runs of every trigger in a concurrency group, oldest first.
	OpenAutomationRunsInGroup(ctx context.Context, account, group string) ([]AutomationRun, error)
	// SetAutomationRunDetailsURL sets the details URL of an unfinished run.
	SetAutomationRunDetailsURL(ctx context.Context, id, url string) error
	// SetAutomationRunOutput sets a named output key/value on an unfinished run.
	SetAutomationRunOutput(ctx context.Context, id, key, value string) error
	// DeleteAutomationRunOutput removes a named output key from an unfinished run.
	DeleteAutomationRunOutput(ctx context.Context, id, key string) error
	// CountActiveAutomationRuns counts the account's running and waiting runs.
	CountActiveAutomationRuns(ctx context.Context, account string) (int, error)
	// CountActiveAutomationRunsByAction counts the account's running and waiting
	// runs of one action kind (for example, "bash").
	CountActiveAutomationRunsByAction(ctx context.Context, account, action string) (int, error)
	// SetAutomationRunState replaces the state of an unfinished run.
	SetAutomationRunState(ctx context.Context, id string, state []byte) error
	AppendAutomationRunLog(ctx context.Context, id, stream, chunk string) (int64, error)
	ListAutomationRunLogs(ctx context.Context, id string, afterSeq int64, limit int) ([]AutomationRunLog, error)
	// HasAutomationFiles reports whether any .gitslice/automations.yaml exists at
	// the head of any ref.
	HasAutomationFiles(ctx context.Context) (bool, error)
	// PruneAutomationRuns deletes finished runs older than before and expired
	// artifacts/caches.
	PruneAutomationRuns(ctx context.Context, before time.Time) error
	// PutAutomationArtifact upserts metadata for a run artifact.
	PutAutomationArtifact(ctx context.Context, artifact AutomationArtifact) (*AutomationArtifact, error)
	// GetAutomationArtifact returns a non-expired artifact for (rootRunID, name).
	GetAutomationArtifact(ctx context.Context, rootRunID, name string) (*AutomationArtifact, error)
	// ListAutomationArtifacts lists non-expired artifacts for rootRunID.
	ListAutomationArtifacts(ctx context.Context, rootRunID string) ([]AutomationArtifact, error)
	// PutAutomationCache upserts metadata for a folder-scoped build cache entry.
	PutAutomationCache(ctx context.Context, cache AutomationCache) error
	// LookupAutomationCache looks up an exact cache key first, then the newest
	// non-expired prefix match in restoreKeys order.
	LookupAutomationCache(ctx context.Context, account, folder, key string, restoreKeys []string) (*AutomationCache, bool, error)
	// ListQueuedRunnerRuns returns queued runs targeting a self-hosted runner
	// label in account, oldest first.
	ListQueuedRunnerRuns(ctx context.Context, account, runsOn string, limit int) ([]AutomationRun, error)
	// SyncFolderSchedules replaces the registered cron schedules owned by
	// (account, folder), preserving next_fire_at for unchanged cron/timezone
	// entries and removing schedules dropped from .gitslice/automations.yaml.
	SyncFolderSchedules(ctx context.Context, account, folder string, schedules []AutomationSchedule) error
	// ClaimDueSchedules returns up to limit schedules with next_fire_at <= now,
	// advancing each row's last_fired_at and next_fire_at via nextFireFn inside
	// a locked transaction so multi-replica servers fire each tick once.
	ClaimDueSchedules(ctx context.Context, now time.Time, limit int, nextFireFn func(AutomationSchedule) (time.Time, error)) ([]AutomationSchedule, error)
	// ClaimDueSchedulesWithEvents atomically advances each due schedule (using
	// conditional advancement on expected next_fire_at + schedule_gen) and
	// appends the durable Event built by buildEventFn in the same transaction.
	// Returning (nil, nil) or a non-nil error from buildEventFn skips advancing
	// that schedule without failing other schedules in the batch.
	ClaimDueSchedulesWithEvents(
		ctx context.Context,
		now time.Time,
		limit int,
		nextFireFn func(AutomationSchedule) (time.Time, error),
		buildEventFn func(ctx context.Context, sc AutomationSchedule) (*Event, error),
	) ([]Event, error)
	// SyncFolderInboundWebhooks replaces the registered inbound webhooks owned
	// by (account, folder).
	SyncFolderInboundWebhooks(ctx context.Context, account, folder string, webhooks []InboundWebhook) error
	// GetInboundWebhook looks up a registered inbound webhook by (account, automationID).
	GetInboundWebhook(ctx context.Context, account, automationID string) (*InboundWebhook, error)
	// ListTriggerFolders returns every distinct (account, folder) pair currently
	// registered in automation_schedules, inbound_webhooks,
	// automation_definitions, or automation_definition_problems (filtered to
	// account when non-empty) so full-reconcile projectors can prune deleted folders.
	ListTriggerFolders(ctx context.Context, account string) ([]TriggerFolder, error)
	// ReplaceFolderAutomationProjection atomically replaces a folder's projected
	// catalog definitions, triggers, checks, problems, schedules (preserving
	// unchanged next_fire_at/schedule_gen), and inbound webhooks in one
	// transaction guarded by any expected authoritative account ref in ctx.
	ReplaceFolderAutomationProjection(ctx context.Context, proj FolderAutomationProjection) error
	// ListAutomationDefinitions queries the account workflow catalog projection,
	// ordered deterministically by automation_id ASC.
	ListAutomationDefinitions(ctx context.Context, filter AutomationDefinitionFilter) ([]AutomationDefinitionRecord, error)
	// ListAutomationDefinitionProblems lists projected parse/duplicate problems
	// for an account, optionally narrowed to an exact folder or folder prefix.
	ListAutomationDefinitionProblems(ctx context.Context, account, folder, folderPrefix string) ([]AutomationDefinitionProblem, error)
	// LatestAutomationRunSummaries returns the latest top-level (parent_run_id = '')
	// run summary per automation_id, ordered by (created_at DESC, id DESC),
	// without hydrating offloaded spec or execution-data blobs.
	LatestAutomationRunSummaries(ctx context.Context, account string, automationIDs []string) (map[string]AutomationRunSummary, error)
	// UpsertAutomationSliceGrant records or reactivates an explicit account-admin
	// execution grant authorizing (account, automation_id) to run against
	// (target_slice_id, target_slice_version, checkout_scope_hash).
	UpsertAutomationSliceGrant(ctx context.Context, grant AutomationSliceGrant) (*AutomationSliceGrant, error)
	// GetActiveAutomationSliceGrant returns the active (non-revoked) grant matching
	// the exact binding tuple, or ErrNotFound when absent or revoked.
	GetActiveAutomationSliceGrant(ctx context.Context, account, automationID, targetSliceID string, targetSliceVersion int64, checkoutScopeHash string) (*AutomationSliceGrant, error)
	// RevokeAutomationSliceGrants marks matching active grants revoked and returns
	// the number of rows revoked.
	RevokeAutomationSliceGrants(ctx context.Context, filter AutomationSliceGrantFilter) (int, error)
	// ListAutomationSliceGrants lists grants matching filter, ordered deterministically.
	ListAutomationSliceGrants(ctx context.Context, filter AutomationSliceGrantFilter) ([]AutomationSliceGrant, error)
}

// AutomationSliceGrant represents an explicit account-admin execution approval
// for a cross-folder slice-bound workflow at a pinned slice definition version
// and normalized checkout scope hash.
type AutomationSliceGrant struct {
	Account            string
	AutomationID       string
	DefiningFolder     string
	TargetSliceID      string
	TargetSliceVersion int64
	CheckoutScopeHash  string
	ApprovedBy         string
	ApprovedAt         time.Time
	RevokedAt          time.Time
}

// IsActive reports whether the grant has not been revoked.
func (g AutomationSliceGrant) IsActive() bool {
	return g.RevokedAt.IsZero()
}

// AutomationSliceGrantFilter narrows list or revoke queries on automation_slice_grants.
type AutomationSliceGrantFilter struct {
	Account            string
	AutomationID       string
	TargetSliceID      string
	TargetSliceVersion int64
	CheckoutScopeHash  string
	IncludeRevoked     bool
}

// TriggerFolder identifies a folder that currently owns projected schedule or
// inbound webhook rows in SQL.
type TriggerFolder struct {
	Account string
	Folder  string
}

// CheckAnnotation points a check's finding at lines of a file.
type CheckAnnotation struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	// Level is notice, warning or failure.
	Level   string `json:"level,omitempty"`
	Message string `json:"message"`
}

// CheckRunDetails are what a trigger adds to a check run beyond its status.
type CheckRunDetails struct {
	DetailsURL  string
	Summary     string
	Annotations []CheckAnnotation
}

// MaxCheckAnnotations bounds the annotations of one check run.
const MaxCheckAnnotations = 200

// MarshalCheckAnnotations stores annotations as JSON (nil for none).
func MarshalCheckAnnotations(annotations []CheckAnnotation) ([]byte, error) {
	if len(annotations) == 0 {
		return nil, nil
	}
	if len(annotations) > MaxCheckAnnotations {
		annotations = annotations[:MaxCheckAnnotations]
	}
	return json.Marshal(annotations)
}

// CheckAnnotationsProto reads stored annotations for the API.
func CheckAnnotationsProto(data []byte) []*corev1.CheckAnnotation {
	if len(data) == 0 {
		return nil
	}
	var annotations []CheckAnnotation
	if err := json.Unmarshal(data, &annotations); err != nil {
		return nil
	}
	out := make([]*corev1.CheckAnnotation, 0, len(annotations))
	for _, a := range annotations {
		out = append(out, &corev1.CheckAnnotation{Path: a.Path, StartLine: int32(a.StartLine), EndLine: int32(a.EndLine), Level: a.Level, Message: a.Message})
	}
	return out
}
