package storage

import (
	"context"
	"fmt"
	"time"
)

// MigrateAccountRefOptions controls MigrateAccountRef behavior.
type MigrateAccountRefOptions struct {
	// DryRun evaluates preflight checks and reports counts/IDs without mutating
	// any database rows or object-store trees.
	DryRun bool
	// PreMigrationGitHeads optionally records each slice's pre-migration
	// projected Git HEAD SHA into the migration journal for auditability.
	PreMigrationGitHeads map[string]string
}

// AccountRefMigrationResult summarizes a MigrateAccountRef or
// RollbackAccountRef invocation.
type AccountRefMigrationResult struct {
	MigrationID               string                       `json:"migration_id,omitempty"`
	AccountID                 string                       `json:"account_id"`
	AccountSlug               string                       `json:"account_slug"`
	SourceRef                 string                       `json:"source_ref"`
	TargetRef                 string                       `json:"target_ref"`
	State                     string                       `json:"state"`
	SourceHeadCommitID        string                       `json:"source_head_commit_id,omitempty"`
	SourceAccountTreeID       string                       `json:"source_account_tree_id,omitempty"`
	ForkCommitID              string                       `json:"fork_commit_id,omitempty"`
	BaselineMutationID        int64                        `json:"baseline_mutation_id"`
	RetargetedChangesetIDs    []string                     `json:"retargeted_changeset_ids,omitempty"`
	RetargetedStackIDs        []string                     `json:"retargeted_stack_ids,omitempty"`
	RetargetedGitImportIDs    []string                     `json:"retargeted_git_import_ids,omitempty"`
	GitImports                []AccountGitImportDiagnostic `json:"git_imports,omitempty"`
	PreMigrationGitHeads      map[string]string            `json:"pre_migration_git_heads,omitempty"`
	CopiedPathHeads           int64                        `json:"copied_path_heads,omitempty"`
	CopiedCurrentPathEntities int64                        `json:"copied_current_path_entities,omitempty"`
	CopiedCommitChangedPaths  int64                        `json:"copied_commit_changed_paths,omitempty"`
	CopiedCommitEntityChanges int64                        `json:"copied_commit_entity_changes,omitempty"`
	PreflightBlockers         []string                     `json:"preflight_blockers,omitempty"`
	VerificationStatus        string                       `json:"verification_status,omitempty"`
	VerificationError         string                       `json:"verification_error,omitempty"`
}

// AccountGitImportDiagnostic exposes full read-only metadata for a git_imports
// row on refs/global/main so operators can audit and remediate stale running
// imports safely before cutover.
type AccountGitImportDiagnostic struct {
	ID                 string `json:"id"`
	Source             string `json:"source"`
	NormalizedSource   string `json:"normalized_source"`
	MountPath          string `json:"mount_path"`
	AuthoringSlice     string `json:"authoring_slice"`
	AuthoringSliceID   string `json:"authoring_slice_id"`
	TargetRef          string `json:"target_ref"`
	Mode               string `json:"mode"`
	Status             string `json:"status"`
	ImportedCount      int    `json:"imported_count"`
	TotalCommits       int    `json:"total_commits"`
	RecordedCommitRows int    `json:"recorded_commit_rows"`
	LastGitCommitID    string `json:"last_git_commit_id,omitempty"`
	FinalNativeCommit  string `json:"final_native_commit_id,omitempty"`
	CreatedAt          string `json:"created_at,omitempty"`
	UpdatedAt          string `json:"updated_at,omitempty"`
	StaleAgeSeconds    int64  `json:"stale_age_seconds,omitempty"`
}

// LegacyAccountSummary describes an account still pointing at refs/global/main
// along with recent activity indicators so rollout batches classify accounts
// accurately instead of relying solely on drafts and mirrors.
type LegacyAccountSummary struct {
	AccountID                   string `json:"account_id"`
	Slug                        string `json:"slug"`
	DefaultTargetRef            string `json:"default_target_ref"`
	OpenDraftCount              int    `json:"open_draft_count"`
	OpenStackCount              int    `json:"open_stack_count"`
	RunningGitImportCount       int    `json:"running_git_import_count"`
	MirrorCount                 int    `json:"mirror_count"`
	RecentCommitCount14d        int    `json:"recent_commit_count_14d"`
	RecentChangesetCount14d     int    `json:"recent_changeset_count_14d"`
	RecentAutomationRunCount14d int    `json:"recent_automation_run_count_14d"`
	Tier                        string `json:"tier"`
}

// IntegrityFinding describes a single integrity verification issue.
type IntegrityFinding struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// IntegrityReport summarizes a full or account-scoped storage integrity check.
type IntegrityReport struct {
	RefCount            int                `json:"ref_count"`
	CommitCount         int                `json:"commit_count"`
	UniqueRootTreeCount int                `json:"unique_root_tree_count"`
	TreeCount           int                `json:"tree_count"`
	TreeFileCount       int                `json:"tree_file_count"`
	BlobCount           int                `json:"blob_count"`
	PathHeadCount       int                `json:"path_head_count"`
	PendingPublishCount int                `json:"pending_publish_count"`
	Findings            []IntegrityFinding `json:"findings,omitempty"`
}

// OK reports whether zero integrity findings were recorded.
func (r IntegrityReport) OK() bool {
	return len(r.Findings) == 0
}

// IntegrityError is returned when integrity verification records findings.
type IntegrityError struct {
	Findings []IntegrityFinding
}

func (e IntegrityError) Error() string {
	if len(e.Findings) == 0 {
		return "integrity verification failed"
	}
	if len(e.Findings) == 1 {
		return "integrity verification failed: " + e.Findings[0].Code + ": " + e.Findings[0].Detail
	}
	return fmt.Sprintf("integrity verification failed with %d findings: %s: %s", len(e.Findings), e.Findings[0].Code, e.Findings[0].Detail)
}

// ProjectorCheckpointDrift describes a missing, lagging, or errored background
// projector checkpoint for an account's authoritative target ref.
type ProjectorCheckpointDrift struct {
	Account          string `json:"account"`
	TargetRef        string `json:"target_ref"`
	RefHead          string `json:"ref_head,omitempty"`
	ProjectorName    string `json:"projector_name"`
	CheckpointCommit string `json:"checkpoint_commit,omitempty"`
	LastError        string `json:"last_error,omitempty"`
	Status           string `json:"status"`
}

// ProjectorCheckpointAudit summarizes projector checkpoint synchronization
// across all accounts in the database.
type ProjectorCheckpointAudit struct {
	TotalAccounts      int                        `json:"total_accounts"`
	SyncedAccounts     int                        `json:"synced_accounts"`
	RequiredProjectors []string                   `json:"required_projectors"`
	OutOfSync          []ProjectorCheckpointDrift `json:"out_of_sync,omitempty"`
}

// AccountRefMigrator is implemented by SQL backends that support per-account
// ref migration, rollback, legacy account inventory, and scoped verification.
type AccountRefMigrator interface {
	CurrentDatabaseName(ctx context.Context) (string, error)
	ListLegacyAccounts(ctx context.Context) ([]LegacyAccountSummary, error)
	AuditProjectorCheckpoints(ctx context.Context, requiredProjectors []string) (*ProjectorCheckpointAudit, error)
	MigrateAccountRef(ctx context.Context, account string, opts MigrateAccountRefOptions) (*AccountRefMigrationResult, error)
	RollbackAccountRef(ctx context.Context, account string, dryRun bool) (*AccountRefMigrationResult, error)
	RecordAccountRefMigrationVerification(ctx context.Context, migrationID string, verified bool, errMsg string) error
	VerifyAccountRef(ctx context.Context, account string, objects ObjectReader) (IntegrityReport, error)
	RebuildAccountDerivedIndexes(ctx context.Context, targetRef string) error
	FailStaleRunningGitImports(ctx context.Context, account string, minAge time.Duration, dryRun bool) ([]AccountGitImportDiagnostic, error)
}
