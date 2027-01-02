package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

// WorkflowV2Store implements storage.WorkflowV2Store portably across
// PostgreSQL, MySQL 8.0/8.4, and TiDB v8.5.1.
type WorkflowV2Store struct {
	db      *sql.DB
	dialect sqldb.Dialect
	objects objectstore.Store
}

// NewWorkflowV2Store constructs a WorkflowV2Store backed by db and dialect.
func NewWorkflowV2Store(db *sql.DB, dialect sqldb.Dialect) *WorkflowV2Store {
	if dialect == nil {
		dialect = defaultDialect
	}
	return &WorkflowV2Store{db: db, dialect: dialect}
}

// WorkflowsV2 returns a portable WorkflowV2Store bound to this DB and dialect.
func (d *DB) WorkflowsV2() *WorkflowV2Store {
	if d != nil && d.workflows != nil {
		return d.workflows
	}
	return NewWorkflowV2Store(d.db, d.dialect)
}

func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullInt64(v int64) sql.NullInt64 {
	if v == 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: v, Valid: true}
}

func nullIntPtr(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

func nullTimePtr(t *time.Time) sql.NullTime {
	if t == nil || t.IsZero() {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}

func (s *WorkflowV2Store) isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	kind := s.dialect.ClassifyError(err)
	if kind == sqldb.ErrKindUniqueViolation {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate key") || strings.Contains(msg, "duplicate entry") || strings.Contains(msg, "unique constraint")
}

// claimPendingSeqTx enforces Phase 2 of the monotonic-sequence PK-fenced
// scheduler protocol (docs/design/34_workflows_and_checks.md §3.3):
//   - On PostgreSQL / MySQL 8.4+: FOR SHARE on scheduler_watermarks
//   - On TiDB: pessimistic FOR UPDATE on scheduler_watermarks
//   - Rejects if pendingSeq <= pruned_through_seq
//   - Inserts (pendingSeq, 'committed') into scheduler_alarm_claims; PK failure
//     returns storage.ErrFenceAborted so the caller rolls back atomically.
func (s *WorkflowV2Store) ensureWatermarkRowTx(ctx context.Context, tx *sql.Tx) error {
	q := s.dialect.UpsertDoNothingSQL(
		"scheduler_watermarks",
		[]string{"singleton_id", "pruned_through_seq", "observed_alarm_gen"},
		[]string{"singleton_id"},
		1,
	)
	_, err := tx.ExecContext(ctx, q, "default", 0, 0)
	return err
}

func (s *WorkflowV2Store) claimPendingSeqTx(ctx context.Context, tx *sql.Tx, pendingSeq int64) error {
	if pendingSeq <= 0 {
		return nil
	}
	lockClause := s.dialect.RowLock(sqldb.RowLockKeyShare)
	var prunedThrough int64
	err := tx.QueryRowContext(ctx,
		`select pruned_through_seq from scheduler_watermarks where singleton_id = 'default' `+lockClause,
	).Scan(&prunedThrough)
	if errors.Is(err, sql.ErrNoRows) {
		if seedErr := s.ensureWatermarkRowTx(ctx, tx); seedErr != nil {
			return fmt.Errorf("seed scheduler watermark: %w", seedErr)
		}
		err = tx.QueryRowContext(ctx,
			`select pruned_through_seq from scheduler_watermarks where singleton_id = 'default' `+lockClause,
		).Scan(&prunedThrough)
	}
	if err != nil {
		return fmt.Errorf("read scheduler watermark: %w", err)
	}
	if pendingSeq <= prunedThrough {
		return storage.ErrFenceAborted
	}
	if _, err := tx.ExecContext(ctx,
		`insert into scheduler_alarm_claims(pending_seq, state, created_at) values ($1, 'committed', now())`,
		pendingSeq,
	); err != nil {
		if s.isUniqueViolation(err) {
			return storage.ErrFenceAborted
		}
		return fmt.Errorf("insert scheduler alarm claim: %w", err)
	}
	return nil
}

// beginWatermarkTx begins a transaction compatible with TiDB pessimistic mode
// when fencing against scheduler_watermarks.
func (s *WorkflowV2Store) beginWatermarkTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if s.dialect.Name() == "tidb" {
		// Ensure pessimistic mode even if cluster defaults to optimistic.
		_, _ = tx.ExecContext(ctx, `set @@tidb_txn_mode = 'pessimistic'`)
	}
	return tx, nil
}

// PutRevision inserts an immutable compiled workflow revision idempotently.
func (s *WorkflowV2Store) PutRevision(ctx context.Context, rev storage.WorkflowRevisionRecord) error {
	if rev.TemplatePinsJSON == "" {
		rev.TemplatePinsJSON = "[]"
	}
	if rev.ServiceDigestsJSON == "" {
		rev.ServiceDigestsJSON = "{}"
	}
	q := s.dialect.UpsertDoNothingSQL(
		"workflow_revisions",
		[]string{"revision_digest", "account_id", "workflow_id", "compiled_spec_json", "authority_digest", "template_pins_json", "service_digests_json"},
		[]string{"revision_digest"},
		1,
	)
	_, err := s.db.ExecContext(ctx, q,
		rev.RevisionDigest, rev.AccountID, rev.WorkflowID, rev.CompiledSpecJSON,
		rev.AuthorityDigest, rev.TemplatePinsJSON, rev.ServiceDigestsJSON,
	)
	return err
}

// GrantSliceBinding records an authority_digest-pinned admin grant for a cross-folder slice binding (C9).
func (s *WorkflowV2Store) GrantSliceBinding(ctx context.Context, g storage.WorkflowSliceGrantRecord) error {
	q := s.dialect.UpsertDoUpdateSQL(
		"workflow_slice_grants",
		[]string{"account_id", "workflow_id", "target_slice_id", "target_slice_version", "checkout_scope_hash", "authority_digest", "defining_folder", "approved_by_subject_id", "revoked_at"},
		[]string{"account_id", "workflow_id", "target_slice_id", "target_slice_version", "checkout_scope_hash", "authority_digest"},
		[]string{"approved_by_subject_id", "revoked_at"},
		1,
	)
	_, err := s.db.ExecContext(ctx, q,
		g.AccountID, g.WorkflowID, g.TargetSliceID, g.TargetSliceVersion,
		g.CheckoutScopeHash, g.AuthorityDigest, g.DefiningFolder, g.ApprovedBySubjectID, nil,
	)
	return err
}

// RevokeSliceBinding atomically revokes a slice grant, revokes all active leases
// on runs bound to that grant, and cancels those runs (C9).
func (s *WorkflowV2Store) RevokeSliceBinding(ctx context.Context, accountID, workflowID, sliceID string, sliceVersion int64, scopeHash, authorityDigest string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`update workflow_slice_grants set revoked_at = now()
		 where account_id = $1 and workflow_id = $2 and target_slice_id = $3
		   and target_slice_version = $4 and checkout_scope_hash = $5
		   and authority_digest = $6 and revoked_at is null`,
		accountID, workflowID, sliceID, sliceVersion, scopeHash, authorityDigest,
	)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, storage.ErrNotFound
	}

	rows, err := tx.QueryContext(ctx,
		`select id from workflow_runs
		 where account_id = $1 and workflow_id = $2 and target_slice_id = $3
		   and target_slice_version = $4 and checkout_scope_hash = $5
		   and authority_digest = $6 and phase in ('queued', 'running', 'waiting')`,
		accountID, workflowID, sliceID, sliceVersion, scopeHash, authorityDigest,
	)
	if err != nil {
		return nil, err
	}
	var affected []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		affected = append(affected, id)
	}
	_ = rows.Close()

	for _, rid := range affected {
		if _, err := tx.ExecContext(ctx,
			`update workflow_execution_leases set lease_state = 'revoked', updated_at = now() where run_id = $1`,
			rid,
		); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`update workflow_runs set phase = 'completed', waiting_reason = 'none', conclusion = 'canceled', reason = 'grant_revoked', callback_token_hash = null, finished_at = now(), updated_at = now() where id = $1 and phase in ('queued', 'running', 'waiting')`,
			rid,
		); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return affected, nil
}

// IngestDeduplicatedEvent inserts ev if no active (account_id, workflow_id, source_kind, dedupe_key)
// entry exists, returning the existing event_id when a duplicate delivery arrives across any timestamp boundary.
func (s *WorkflowV2Store) IngestDeduplicatedEvent(ctx context.Context, ev storage.WorkflowEventRecord, workflowID, sourceKind, dedupeKey string, dedupeTTL time.Duration) (string, bool, error) {
	if ev.PayloadJSON == "" {
		ev.PayloadJSON = "{}"
	}
	if ev.RootEventID == "" {
		ev.RootEventID = ev.ID
	}
	if ev.TrustLevel == "" {
		ev.TrustLevel = "trusted"
	}
	for attempt := 0; attempt < 8; attempt++ {
		effID, dedup, err := s.ingestDeduplicatedEventOnce(ctx, ev, workflowID, sourceKind, dedupeKey, dedupeTTL)
		if err != nil && s.dialect.ClassifyError(err) == sqldb.ErrKindRetryable {
			time.Sleep(time.Duration(attempt+1) * 5 * time.Millisecond)
			continue
		}
		return effID, dedup, err
	}
	return s.ingestDeduplicatedEventOnce(ctx, ev, workflowID, sourceKind, dedupeKey, dedupeTTL)
}

func (s *WorkflowV2Store) ingestDeduplicatedEventOnce(ctx context.Context, ev storage.WorkflowEventRecord, workflowID, sourceKind, dedupeKey string, dedupeTTL time.Duration) (string, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	// Check existing dedupe entry BEFORE any DELETE to avoid InnoDB gap-lock deadlocks on empty keys.
	if dedupeKey != "" {
		var existingEventID string
		var existingExp time.Time
		err := tx.QueryRowContext(ctx,
			`select event_id, expires_at from workflow_event_dedupes
			 where account_id = $1 and workflow_id = $2 and source_kind = $3 and dedupe_key = $4`,
			ev.AccountID, workflowID, sourceKind, dedupeKey,
		).Scan(&existingEventID, &existingExp)
		if err == nil {
			if existingExp.After(now) {
				_ = tx.Commit()
				return existingEventID, true, nil
			}
			if _, derr := tx.ExecContext(ctx,
				`delete from workflow_event_dedupes
				 where account_id = $1 and workflow_id = $2 and source_kind = $3 and dedupe_key = $4 and expires_at <= $5`,
				ev.AccountID, workflowID, sourceKind, dedupeKey, now,
			); derr != nil {
				return "", false, derr
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}

	var existingEventRow string
	evLookupErr := tx.QueryRowContext(ctx, `select id from workflow_events where id = $1`, ev.ID).Scan(&existingEventRow)
	if errors.Is(evLookupErr, sql.ErrNoRows) {
		// Direct workflow events inserted via IngestDeduplicatedEvent (manual, schedule,
		// webhook, allow_secrets, ci_approve) are already handled by their caller and
		// must be marked fanned_out_at = now() so EventStore.ClaimEvents never picks
		// them up for account-wide broadcast fan-out.
		if _, err := tx.ExecContext(ctx,
			`insert into workflow_events(
				id, account_id, kind, root_event_id, causal_depth, trust_level,
				actor_subject_id, changeset_id, patchset_id, commit_id, target_ref, tag_name,
				slice_id, issue_id, payload_json, fanned_out_at
			) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, now())`,
			ev.ID, ev.AccountID, ev.Kind, ev.RootEventID, ev.CausalDepth, ev.TrustLevel,
			ev.ActorSubjectID, nullStr(ev.ChangesetID), nullStr(ev.PatchsetID), nullStr(ev.CommitID),
			ev.TargetRef, ev.TagName, nullStr(ev.SliceID), nullStr(ev.IssueID), ev.PayloadJSON,
		); err != nil {
			return "", false, err
		}
	} else if evLookupErr == nil {
		// Domain events recorded via EventStore.AppendEvent share the unified workflow_events
		// table; enrich the existing row in place rather than failing on workflow_events_pkey.
		if _, err := tx.ExecContext(ctx,
			`update workflow_events
			 set account_id = $1, root_event_id = $2, causal_depth = $3, trust_level = $4,
			     changeset_id = coalesce(changeset_id, $5), patchset_id = coalesce(patchset_id, $6),
			     commit_id = coalesce(commit_id, $7), slice_id = coalesce(slice_id, $8),
			     issue_id = coalesce(issue_id, $9), payload_json = $10
			 where id = $11`,
			ev.AccountID, ev.RootEventID, ev.CausalDepth, ev.TrustLevel,
			nullStr(ev.ChangesetID), nullStr(ev.PatchsetID), nullStr(ev.CommitID),
			nullStr(ev.SliceID), nullStr(ev.IssueID), ev.PayloadJSON, ev.ID,
		); err != nil {
			return "", false, err
		}
	} else {
		return "", false, evLookupErr
	}

	if dedupeKey != "" {
		exp := now.Add(dedupeTTL)
		if _, err := tx.ExecContext(ctx,
			`insert into workflow_event_dedupes(account_id, workflow_id, source_kind, dedupe_key, event_id, expires_at)
			 values ($1, $2, $3, $4, $5, $6)`,
			ev.AccountID, workflowID, sourceKind, dedupeKey, ev.ID, exp,
		); err != nil {
			if s.isUniqueViolation(err) {
				_ = tx.Rollback()
				// Lost race to concurrent duplicate delivery: read winning event_id.
				var winner string
				if qerr := s.db.QueryRowContext(ctx,
					`select event_id from workflow_event_dedupes
					 where account_id = $1 and workflow_id = $2 and source_kind = $3 and dedupe_key = $4`,
					ev.AccountID, workflowID, sourceKind, dedupeKey,
				).Scan(&winner); qerr != nil {
					return "", false, qerr
				}
				return winner, true, nil
			}
			return "", false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return ev.ID, false, nil
}

// CreateOrGetInvocation creates a deduplicated logical invocation keyed by
// (account_id, workflow_id, event_id, invocation_key) (C1).
func (s *WorkflowV2Store) CreateOrGetInvocation(ctx context.Context, inv storage.WorkflowInvocationRecord) (storage.WorkflowInvocationRecord, bool, error) {
	if inv.InvocationKey == "" {
		inv.InvocationKey = "default"
	}
	if inv.MaxAttempts <= 0 {
		inv.MaxAttempts = 1
	}
	if inv.TrustLevel == "" {
		inv.TrustLevel = "trusted"
	}
	if inv.Status == "" {
		inv.Status = "active"
	}
	var err error
	for attempt := 0; attempt < 8; attempt++ {
		_, err = s.db.ExecContext(ctx,
			`insert into workflow_invocations(id, account_id, workflow_id, event_id, invocation_key, revision_digest, subject_id, requirement_set_id, current_run_id, attempts_used, max_attempts, manual_reruns, is_preview, preview_changeset_id, preview_patchset_id, trust_level, status)
			 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
			inv.ID, inv.AccountID, inv.WorkflowID, inv.EventID, inv.InvocationKey, inv.RevisionDigest,
			nullStr(inv.SubjectID), nullStr(inv.RequirementSetID), nullStr(inv.CurrentRunID),
			inv.AttemptsUsed, inv.MaxAttempts, inv.ManualReruns, inv.IsPreview,
			nullStr(inv.PreviewChangesetID), nullStr(inv.PreviewPatchsetID), inv.TrustLevel, inv.Status,
		)
		if err == nil {
			return inv, true, nil
		}
		if s.dialect.ClassifyError(err) == sqldb.ErrKindRetryable {
			time.Sleep(time.Duration(attempt+1) * 5 * time.Millisecond)
			continue
		}
		break
	}
	if !s.isUniqueViolation(err) {
		return storage.WorkflowInvocationRecord{}, false, err
	}
	var existing storage.WorkflowInvocationRecord
	var subj, reqSet, curRun, prevCS, prevPS sql.NullString
	err = s.db.QueryRowContext(ctx,
		`select id, account_id, workflow_id, event_id, invocation_key, revision_digest, subject_id, requirement_set_id, current_run_id, attempts_used, max_attempts, manual_reruns, is_preview, preview_changeset_id, preview_patchset_id, trust_level, status
		 from workflow_invocations
		 where account_id = $1 and workflow_id = $2 and event_id = $3 and invocation_key = $4`,
		inv.AccountID, inv.WorkflowID, inv.EventID, inv.InvocationKey,
	).Scan(
		&existing.ID, &existing.AccountID, &existing.WorkflowID, &existing.EventID, &existing.InvocationKey,
		&existing.RevisionDigest, &subj, &reqSet, &curRun, &existing.AttemptsUsed, &existing.MaxAttempts,
		&existing.ManualReruns, &existing.IsPreview, &prevCS, &prevPS, &existing.TrustLevel, &existing.Status,
	)
	if err != nil {
		return storage.WorkflowInvocationRecord{}, false, err
	}
	existing.SubjectID = subj.String
	existing.RequirementSetID = reqSet.String
	existing.CurrentRunID = curRun.String
	existing.PreviewChangesetID = prevCS.String
	existing.PreviewPatchsetID = prevPS.String
	return existing, false, nil
}

// CreateRootRun inserts the initial root run attempt and sets workflow_invocations.current_run_id.
func (s *WorkflowV2Store) CreateRootRun(ctx context.Context, run storage.WorkflowRunRecord) error {
	run.IsRoot = true
	run.ParentRunID = ""
	run.ParentScopeID = run.InvocationID
	run.RootRunID = run.ID
	run.ScopeKey = "root"
	if run.Attempt <= 0 {
		run.Attempt = 1
	}
	if run.Phase == "" {
		run.Phase = "queued"
	}
	if run.WaitingReason == "" {
		run.WaitingReason = "none"
	}
	if run.Conclusion == "" {
		run.Conclusion = "none"
	}
	if run.Reason == "" {
		run.Reason = "none"
	}
	if run.MetricsJSON == "" {
		run.MetricsJSON = "{}"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertWorkflowRunTx(ctx, tx, run); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_invocations set current_run_id = $1, attempts_used = attempts_used + 1, updated_at = now() where id = $2`,
		run.ID, run.InvocationID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateChildRun atomically locks invocation -> parent run, verifies the parent
// is the active root in phase='waiting', and inserts the child step run (H12).
func (s *WorkflowV2Store) CreateChildRun(ctx context.Context, parentRunID string, child storage.WorkflowRunRecord) error {
	child.IsRoot = false
	child.ParentRunID = parentRunID
	child.ParentScopeID = parentRunID
	child.ScopeKey = "step:" + child.StepKey
	if child.Attempt <= 0 {
		child.Attempt = 1
	}
	if child.Phase == "" {
		child.Phase = "queued"
	}
	if child.WaitingReason == "" {
		child.WaitingReason = "none"
	}
	if child.Conclusion == "" {
		child.Conclusion = "none"
	}
	if child.Reason == "" {
		child.Reason = "none"
	}
	if child.MetricsJSON == "" {
		child.MetricsJSON = "{}"
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Strict lock ordering: workflow_invocations -> parent workflow_runs.
	var curRoot sql.NullString
	if err := tx.QueryRowContext(ctx,
		`select current_run_id from workflow_invocations where id = $1 for update`,
		child.InvocationID,
	).Scan(&curRoot); err != nil {
		return err
	}
	if !curRoot.Valid || curRoot.String != parentRunID {
		return storage.ErrStaleEpoch
	}
	var parentPhase, rootID string
	if err := tx.QueryRowContext(ctx,
		`select phase, root_run_id from workflow_runs where id = $1 for update`,
		parentRunID,
	).Scan(&parentPhase, &rootID); err != nil {
		return err
	}
	if parentPhase != "waiting" {
		return storage.ErrStaleEpoch
	}
	child.RootRunID = rootID
	if err := insertWorkflowRunTx(ctx, tx, child); err != nil {
		return err
	}
	return tx.Commit()
}

func insertWorkflowRunTx(ctx context.Context, tx *sql.Tx, run storage.WorkflowRunRecord) error {
	if run.InputsJSON == "" {
		run.InputsJSON = "{}"
	}
	if run.CheckoutPrefixesJSON == "" {
		run.CheckoutPrefixesJSON = "[]"
	}
	_, err := tx.ExecContext(ctx,
		`insert into workflow_runs(
			id, account_id, workflow_id, invocation_id, parent_run_id, parent_scope_id, root_run_id,
			scope_key, step_key, step_index, is_root, attempt, execution_epoch, rerun_of, superseded_by_run_id,
			folder, action, event_id, event_kind,
			changeset_id, patchset_id, subject_id, commit_id, target_ref,
			definition_commit_id, config_file, template_id, template_commit_id, triggered_by, triggered_by_kind,
			inputs_json, state_json, callback_token_hash,
			phase, waiting_reason, conclusion, reason,
			error_message, response_status, queue_reason,
			execution_target, trust_class, assigned_runner_id, target_slice_id, target_slice_handle, target_slice_version,
			checkout_prefixes_json, checkout_scope_hash, authority_digest, pinned_commit_id,
			next_attempt_at, deadline, exit_code, details_url, metrics_json
		) values (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11, $12, $13, $14, $15,
			$16, $17, $18, $19,
			$20, $21, $22, $23, $24,
			$25, $26, $27, $28, $29, $30,
			$31, $32, $33,
			$34, $35, $36, $37,
			$38, $39, $40,
			$41, $42, $43, $44, $45, $46,
			$47, $48, $49, $50,
			$51, $52, $53, $54, $55
		)`,
		run.ID, run.AccountID, run.WorkflowID, run.InvocationID,
		nullStr(run.ParentRunID), run.ParentScopeID, run.RootRunID,
		run.ScopeKey, nullStr(run.StepKey), run.StepIndex, run.IsRoot, run.Attempt, run.ExecutionEpoch,
		nullStr(run.RerunOf), nullStr(run.SupersededByRunID),
		run.Folder, run.Action, run.EventID, run.EventKind,
		nullStr(run.ChangesetID), nullStr(run.PatchsetID), nullStr(run.SubjectID), run.CommitID, run.TargetRef,
		run.DefinitionCommitID, run.ConfigFile, run.TemplateID, run.TemplateCommitID, run.TriggeredBy, run.TriggeredByKind,
		run.InputsJSON, run.StateJSON, nullStr(run.CallbackTokenHash),
		run.Phase, run.WaitingReason, run.Conclusion, run.Reason,
		run.ErrorMessage, run.ResponseStatus, run.QueueReason,
		run.ExecutionTarget, run.TrustClass, nullStr(run.AssignedRunnerID),
		nullStr(run.TargetSliceID), run.TargetSliceHandle, nullInt64(run.TargetSliceVersion),
		run.CheckoutPrefixesJSON, nullStr(run.CheckoutScopeHash), nullStr(run.AuthorityDigest), run.PinnedCommitID,
		nullTimePtr(run.NextAttemptAt), nullTimePtr(run.Deadline),
		nullIntPtr(run.ExitCode), nullStr(run.DetailsURL), run.MetricsJSON,
	)
	return err
}

// ClaimRunnerRun implements the mutually exclusive execution_target='runner' claim
// transaction with durable dispatch intent and watermark PK fencing (H9, H26, C5).
func (s *WorkflowV2Store) ClaimRunnerRun(ctx context.Context, runID, runnerID, sessionID, leaseID string, pendingSeq int64, dispatchTTL, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	tx, err := s.beginWatermarkTx(ctx)
	if err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.claimPendingSeqTx(ctx, tx, pendingSeq); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}

	var curEpoch int
	var invID, execTarget, phase string
	var parentRun, targetSlice, scopeHash, authDigest, supBy sql.NullString
	var targetSliceVer sql.NullInt64
	var isRoot bool
	var createdAt time.Time
	var existingDeadline sql.NullTime
	if err := tx.QueryRowContext(ctx,
		`select invocation_id, execution_target, phase, execution_epoch, is_root, parent_run_id, superseded_by_run_id,
		        target_slice_id, target_slice_version, checkout_scope_hash, authority_digest,
		        created_at, deadline
		 from workflow_runs where id = $1 for update`,
		runID,
	).Scan(&invID, &execTarget, &phase, &curEpoch, &isRoot, &parentRun, &supBy, &targetSlice, &targetSliceVer, &scopeHash, &authDigest, &createdAt, &existingDeadline); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if execTarget != "runner" || phase != "queued" || supBy.Valid {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrConflict
	}

	if err := verifyActiveAttemptTx(ctx, tx, invID, runID, isRoot, parentRun); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if err := verifyActiveGrantTx(ctx, tx, runID, targetSlice, targetSliceVer, scopeHash, authDigest); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}

	now := time.Now().UTC()
	var updatedDeadline *time.Time
	if existingDeadline.Valid {
		dl := existingDeadline.Time.UTC()
		if origDur := dl.Sub(createdAt.UTC()); origDur > 0 {
			if shifted := now.Add(origDur); shifted.After(dl) {
				dl = shifted
			}
		}
		updatedDeadline = &dl
	}

	newEpoch := curEpoch + 1
	res, err := tx.ExecContext(ctx,
		`update workflow_runs
		 set phase = 'running', execution_epoch = $1, assigned_runner_id = $2, started_at = $3, deadline = $4, updated_at = now()
		 where id = $5 and execution_target = 'runner' and phase = 'queued' and execution_epoch = $6`,
		newEpoch, runnerID, now, nullTimePtr(updatedDeadline), runID, curEpoch,
	)
	if err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrConflict
	}

	dispExp := now.Add(dispatchTTL)
	leaseExp := now.Add(leaseTTL)
	qLease := s.dialect.UpsertDoUpdateSQL(
		"workflow_execution_leases",
		[]string{"run_id", "execution_epoch", "lease_id", "runner_id", "runner_session_id", "dispatch_state", "dispatch_expires_at", "lease_state", "lease_expires_at"},
		[]string{"run_id"},
		[]string{"execution_epoch", "lease_id", "runner_id", "runner_session_id", "dispatch_state", "dispatch_expires_at", "lease_state", "lease_expires_at"},
		1,
	)
	if _, err := tx.ExecContext(ctx, qLease,
		runID, newEpoch, leaseID, runnerID, sessionID, "claimed", dispExp, "active", leaseExp,
	); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}

	if err := tx.Commit(); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	leaseRec := storage.WorkflowLeaseRecord{
		RunID: runID, ExecutionEpoch: newEpoch, LeaseID: leaseID, RunnerID: runnerID,
		RunnerSessionID: sessionID, DispatchState: "claimed", DispatchExpiresAt: &dispExp,
		LeaseState: "active", LeaseExpiresAt: leaseExp,
	}
	if fullRun, gerr := s.GetRun(ctx, runID); gerr == nil {
		return fullRun, leaseRec, nil
	}
	return storage.WorkflowRunRecord{
		ID: runID, InvocationID: invID, Phase: "running", ExecutionEpoch: newEpoch,
		ExecutionTarget: "runner", AssignedRunnerID: runnerID,
	}, leaseRec, nil
}

// StartHostedRun implements the mutually exclusive execution_target='hosted' start transition.
func (s *WorkflowV2Store) StartHostedRun(ctx context.Context, runID, leaseID string, pendingSeq int64, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	tx, err := s.beginWatermarkTx(ctx)
	if err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.claimPendingSeqTx(ctx, tx, pendingSeq); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}

	var curEpoch int
	var invID, execTarget, phase string
	var parentRun, targetSlice, scopeHash, authDigest, supBy sql.NullString
	var targetSliceVer sql.NullInt64
	var isRoot bool
	var createdAt time.Time
	var existingDeadline sql.NullTime
	if err := tx.QueryRowContext(ctx,
		`select invocation_id, execution_target, phase, execution_epoch, is_root, parent_run_id, superseded_by_run_id,
		        target_slice_id, target_slice_version, checkout_scope_hash, authority_digest,
		        created_at, deadline
		 from workflow_runs where id = $1 for update`,
		runID,
	).Scan(&invID, &execTarget, &phase, &curEpoch, &isRoot, &parentRun, &supBy, &targetSlice, &targetSliceVer, &scopeHash, &authDigest, &createdAt, &existingDeadline); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if (execTarget != "hosted" && execTarget != "server") || phase != "queued" || supBy.Valid {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrConflict
	}
	if err := verifyActiveAttemptTx(ctx, tx, invID, runID, isRoot, parentRun); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if err := verifyActiveGrantTx(ctx, tx, runID, targetSlice, targetSliceVer, scopeHash, authDigest); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}

	now := time.Now().UTC()
	var updatedDeadline *time.Time
	if existingDeadline.Valid {
		dl := existingDeadline.Time.UTC()
		if origDur := dl.Sub(createdAt.UTC()); origDur > 0 {
			if shifted := now.Add(origDur); shifted.After(dl) {
				dl = shifted
			}
		}
		updatedDeadline = &dl
	}

	newEpoch := curEpoch + 1
	res, err := tx.ExecContext(ctx,
		`update workflow_runs
		 set phase = 'running', execution_epoch = $1, started_at = $2, deadline = $3, updated_at = now()
		 where id = $4 and execution_target in ('hosted', 'server') and phase = 'queued' and execution_epoch = $5`,
		newEpoch, now, nullTimePtr(updatedDeadline), runID, curEpoch,
	)
	if err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrConflict
	}

	leaseExp := now.Add(leaseTTL)
	qLease := s.dialect.UpsertDoUpdateSQL(
		"workflow_execution_leases",
		[]string{"run_id", "execution_epoch", "lease_id", "dispatch_state", "dispatch_expires_at", "lease_state", "lease_expires_at"},
		[]string{"run_id"},
		[]string{"execution_epoch", "lease_id", "dispatch_state", "dispatch_expires_at", "lease_state", "lease_expires_at"},
		1,
	)
	if _, err := tx.ExecContext(ctx, qLease, runID, newEpoch, leaseID, "acked", nil, "active", leaseExp); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	leaseRec := storage.WorkflowLeaseRecord{
		RunID: runID, ExecutionEpoch: newEpoch, LeaseID: leaseID, DispatchState: "acked",
		LeaseState: "active", LeaseExpiresAt: leaseExp,
	}
	if fullRun, gerr := s.GetRun(ctx, runID); gerr == nil {
		return fullRun, leaseRec, nil
	}
	return storage.WorkflowRunRecord{
		ID: runID, InvocationID: invID, Phase: "running", ExecutionEpoch: newEpoch, ExecutionTarget: execTarget,
	}, leaseRec, nil
}

// AckDispatch marks a claimed/dispatched runner assignment as acked and clears dispatch_expires_at.
func (s *WorkflowV2Store) AckDispatch(ctx context.Context, runID string, epoch int) error {
	res, err := s.db.ExecContext(ctx,
		`update workflow_execution_leases
		 set dispatch_state = 'acked', dispatch_expires_at = null, updated_at = now()
		 where run_id = $1 and execution_epoch = $2 and lease_state = 'active'`,
		runID, epoch,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return storage.ErrStaleEpoch
	}
	return nil
}

// ReleaseLeaseForCallback transitions an active run to phase='waiting' (waiting_reason='external_callback')
// and sets lease_state='released' while workflow_runs.deadline enforces callback timeout (H19).
func (s *WorkflowV2Store) ReleaseLeaseForCallback(ctx context.Context, runID string, epoch int, deadline time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveRunAccessTx(ctx, tx, runID, epoch); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_runs set phase = 'waiting', waiting_reason = 'external_callback', deadline = $1, updated_at = now()
		 where id = $2 and execution_epoch = $3`,
		deadline.UTC(), runID, epoch,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_execution_leases set lease_state = 'released', updated_at = now()
		 where run_id = $1 and execution_epoch = $2`,
		runID, epoch,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// StartCallback atomically reacquires an execution lease on a waiting callback run,
// incrementing execution_epoch and transitioning lease_state 'released' -> 'active' (H19).
func (s *WorkflowV2Store) StartCallback(ctx context.Context, runID, leaseID string, pendingSeq int64, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	return s.StartCallbackWithToken(ctx, runID, "", leaseID, pendingSeq, leaseTTL)
}

// VerifyActiveRunAccess enforces all 5 fencing invariants for both reads and writes (C5, C9).
func (s *WorkflowV2Store) VerifyActiveRunAccess(ctx context.Context, runID string, epoch int) error {
	// Avoid sql.TxOptions{ReadOnly: true}: TiDB v8.5 rejects START TRANSACTION READ ONLY unless noop functions are enabled.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return verifyActiveRunAccessTx(ctx, tx, runID, epoch)
}

func verifyActiveRunAccessTx(ctx context.Context, tx *sql.Tx, runID string, epoch int) error {
	var curEpoch int
	var invID, phase string
	var parentRun, supBy, targetSlice, scopeHash, authDigest sql.NullString
	var targetSliceVer sql.NullInt64
	var isRoot bool
	if err := tx.QueryRowContext(ctx,
		`select invocation_id, phase, execution_epoch, is_root, parent_run_id, superseded_by_run_id,
		        target_slice_id, target_slice_version, checkout_scope_hash, authority_digest
		 from workflow_runs where id = $1`,
		runID,
	).Scan(&invID, &phase, &curEpoch, &isRoot, &parentRun, &supBy, &targetSlice, &targetSliceVer, &scopeHash, &authDigest); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrNotFound
		}
		return err
	}
	if curEpoch != epoch || (phase != "running" && phase != "waiting") || supBy.Valid {
		return storage.ErrStaleEpoch
	}
	if err := verifyActiveAttemptTx(ctx, tx, invID, runID, isRoot, parentRun); err != nil {
		return err
	}
	var leaseEpoch int
	var leaseState string
	var leaseExp time.Time
	if err := tx.QueryRowContext(ctx,
		`select execution_epoch, lease_state, lease_expires_at from workflow_execution_leases where run_id = $1`,
		runID,
	).Scan(&leaseEpoch, &leaseState, &leaseExp); err != nil {
		return storage.ErrStaleEpoch
	}
	if leaseEpoch != epoch || leaseState != "active" || !leaseExp.After(time.Now().UTC()) {
		return storage.ErrStaleEpoch
	}
	return verifyActiveGrantTx(ctx, tx, runID, targetSlice, targetSliceVer, scopeHash, authDigest)
}

func verifyRunEvidenceAuthTx(ctx context.Context, tx *sql.Tx, runID string, epoch int, reportedStatus string) error {
	if err := verifyActiveRunAccessTx(ctx, tx, runID, epoch); err == nil {
		return nil
	}
	if reportedStatus == "running" {
		return storage.ErrStaleEpoch
	}
	var invID, phase, conclusion string
	var curEpoch int
	var parentRun, supBy, targetSlice, scopeHash, authDigest sql.NullString
	var targetSliceVer sql.NullInt64
	var isRoot bool
	if err := tx.QueryRowContext(ctx,
		`select invocation_id, phase, conclusion, execution_epoch, is_root, parent_run_id, superseded_by_run_id,
		        target_slice_id, target_slice_version, checkout_scope_hash, authority_digest
		 from workflow_runs where id = $1`,
		runID,
	).Scan(&invID, &phase, &conclusion, &curEpoch, &isRoot, &parentRun, &supBy, &targetSlice, &targetSliceVer, &scopeHash, &authDigest); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrNotFound
		}
		return err
	}
	if curEpoch != epoch || phase != "completed" || supBy.Valid {
		return storage.ErrStaleEpoch
	}
	if conclusion == "canceled" && reportedStatus != "canceled" {
		return storage.ErrStaleEpoch
	}
	if reportedStatus == "passed" && conclusion != "success" {
		return storage.ErrStaleEpoch
	}
	if err := verifyActiveAttemptTx(ctx, tx, invID, runID, isRoot, parentRun); err != nil {
		return err
	}
	return verifyActiveGrantTx(ctx, tx, runID, targetSlice, targetSliceVer, scopeHash, authDigest)
}

func verifyActiveAttemptTx(ctx context.Context, tx *sql.Tx, invID, runID string, isRoot bool, parentRun sql.NullString) error {
	var curRoot sql.NullString
	if err := tx.QueryRowContext(ctx,
		`select current_run_id from workflow_invocations where id = $1`,
		invID,
	).Scan(&curRoot); err != nil {
		return storage.ErrStaleEpoch
	}
	if isRoot {
		if !curRoot.Valid || curRoot.String != runID {
			return storage.ErrStaleEpoch
		}
		return nil
	}
	if !parentRun.Valid || !curRoot.Valid || curRoot.String != parentRun.String {
		return storage.ErrStaleEpoch
	}
	var parentPhase string
	if err := tx.QueryRowContext(ctx,
		`select phase from workflow_runs where id = $1`,
		parentRun.String,
	).Scan(&parentPhase); err != nil || parentPhase != "waiting" {
		return storage.ErrStaleEpoch
	}
	return nil
}

func verifyActiveGrantTx(ctx context.Context, tx *sql.Tx, runID string, targetSlice sql.NullString, targetSliceVer sql.NullInt64, scopeHash, authDigest sql.NullString) error {
	if !targetSlice.Valid || targetSlice.String == "" || !authDigest.Valid || authDigest.String == "" {
		return nil
	}
	var accountID, workflowID string
	if err := tx.QueryRowContext(ctx, `select account_id, workflow_id from workflow_runs where id = $1`, runID).Scan(&accountID, &workflowID); err != nil {
		return err
	}
	var revokedAt sql.NullTime
	err := tx.QueryRowContext(ctx,
		`select revoked_at from workflow_slice_grants
		 where account_id = $1 and workflow_id = $2 and target_slice_id = $3
		   and target_slice_version = $4 and checkout_scope_hash = $5 and authority_digest = $6`,
		accountID, workflowID, targetSlice.String, targetSliceVer.Int64, scopeHash.String, authDigest.String,
	).Scan(&revokedAt)
	if err != nil || revokedAt.Valid {
		return storage.ErrGrantRevoked
	}
	return nil
}

// ReplaceRootRun atomically locks workflow_invocations + old root, retires all
// non-terminal children of the old root, revokes all leases, checks retry budget,
// and advances current_run_id to nextRun (C5, H10).
func (s *WorkflowV2Store) ReplaceRootRun(ctx context.Context, invocationID, expectedCurrentRunID string, nextRun storage.WorkflowRunRecord, isManualRerun bool) (storage.WorkflowRunRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var curRun sql.NullString
	var attemptsUsed, maxAttempts, manualReruns int
	if err := tx.QueryRowContext(ctx,
		`select current_run_id, attempts_used, max_attempts, manual_reruns
		 from workflow_invocations where id = $1 for update`,
		invocationID,
	).Scan(&curRun, &attemptsUsed, &maxAttempts, &manualReruns); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if !curRun.Valid || curRun.String != expectedCurrentRunID {
		return storage.WorkflowRunRecord{}, storage.ErrConflict
	}
	if !isManualRerun && attemptsUsed >= maxAttempts {
		return storage.WorkflowRunRecord{}, storage.ErrRetryBudgetSpent
	}

	var oldAttempt int
	if err := tx.QueryRowContext(ctx,
		`select attempt from workflow_runs where id = $1 for update`,
		expectedCurrentRunID,
	).Scan(&oldAttempt); err != nil {
		return storage.WorkflowRunRecord{}, err
	}

	// Atomically retire the superseded root run (if still non-terminal) and ALL
	// non-terminal children of the old root, and revoke their leases (C5).
	if _, err := tx.ExecContext(ctx,
		`update workflow_execution_leases set lease_state = 'revoked', updated_at = now()
		 where run_id = $1 or run_id in (select id from workflow_runs where parent_run_id = $2)`,
		expectedCurrentRunID, expectedCurrentRunID,
	); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_runs set phase = 'completed', waiting_reason = 'none', conclusion = 'canceled', reason = 'superseded', finished_at = now(), updated_at = now()
		 where (id = $1 or parent_run_id = $2) and phase in ('queued', 'running', 'waiting')`,
		expectedCurrentRunID, expectedCurrentRunID,
	); err != nil {
		return storage.WorkflowRunRecord{}, err
	}

	nextRun.InvocationID = invocationID
	nextRun.IsRoot = true
	nextRun.ParentRunID = ""
	nextRun.ParentScopeID = invocationID
	nextRun.RootRunID = nextRun.ID
	nextRun.ScopeKey = "root"
	nextRun.Attempt = oldAttempt + 1
	nextRun.RerunOf = expectedCurrentRunID
	if nextRun.Phase == "" {
		nextRun.Phase = "queued"
	}
	if nextRun.WaitingReason == "" {
		nextRun.WaitingReason = "none"
	}
	if nextRun.Conclusion == "" {
		nextRun.Conclusion = "none"
	}
	if nextRun.Reason == "" {
		nextRun.Reason = "none"
	}
	if nextRun.MetricsJSON == "" {
		nextRun.MetricsJSON = "{}"
	}

	if err := insertWorkflowRunTx(ctx, tx, nextRun); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_runs set superseded_by_run_id = $1, updated_at = now() where id = $2`,
		nextRun.ID, expectedCurrentRunID,
	); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if isManualRerun {
		_, err = tx.ExecContext(ctx,
			`update workflow_invocations set current_run_id = $1, manual_reruns = manual_reruns + 1, updated_at = now() where id = $2`,
			nextRun.ID, invocationID,
		)
	} else {
		_, err = tx.ExecContext(ctx,
			`update workflow_invocations set current_run_id = $1, attempts_used = attempts_used + 1, updated_at = now() where id = $2`,
			nextRun.ID, invocationID,
		)
	}
	if err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	return nextRun, nil
}

// RetryChildStep retries a single pipeline child step while preserving the root
// workflow_invocations.current_run_id (H10, H12).
func (s *WorkflowV2Store) RetryChildStep(ctx context.Context, invocationID, parentRunID, oldChildRunID string, nextChild storage.WorkflowRunRecord, stepMaxAttempts int) (storage.WorkflowRunRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Lock order: workflow_invocations -> parent workflow_runs -> old child.
	var curRoot sql.NullString
	var attemptsUsed, maxAttempts int
	if err := tx.QueryRowContext(ctx,
		`select current_run_id, attempts_used, max_attempts from workflow_invocations where id = $1 for update`,
		invocationID,
	).Scan(&curRoot, &attemptsUsed, &maxAttempts); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if !curRoot.Valid || curRoot.String != parentRunID {
		return storage.WorkflowRunRecord{}, storage.ErrStaleEpoch
	}
	if attemptsUsed >= maxAttempts {
		return storage.WorkflowRunRecord{}, storage.ErrRetryBudgetSpent
	}

	var parentPhase, rootRunID string
	if err := tx.QueryRowContext(ctx,
		`select phase, root_run_id from workflow_runs where id = $1 for update`,
		parentRunID,
	).Scan(&parentPhase, &rootRunID); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if parentPhase != "waiting" {
		return storage.WorkflowRunRecord{}, storage.ErrStaleEpoch
	}

	var oldAttempt int
	var oldStepKey, oldSupBy sql.NullString
	if err := tx.QueryRowContext(ctx,
		`select attempt, step_key, superseded_by_run_id from workflow_runs where id = $1 and parent_run_id = $2 for update`,
		oldChildRunID, parentRunID,
	).Scan(&oldAttempt, &oldStepKey, &oldSupBy); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if oldSupBy.Valid {
		return storage.WorkflowRunRecord{}, storage.ErrConflict
	}
	if stepMaxAttempts > 0 && oldAttempt >= stepMaxAttempts {
		return storage.WorkflowRunRecord{}, storage.ErrRetryBudgetSpent
	}

	if _, err := tx.ExecContext(ctx,
		`update workflow_execution_leases set lease_state = 'revoked', updated_at = now() where run_id = $1`,
		oldChildRunID,
	); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_runs set phase = 'completed', waiting_reason = 'none', conclusion = 'canceled', reason = 'superseded', finished_at = now(), updated_at = now()
		 where id = $1 and phase in ('queued', 'running', 'waiting')`,
		oldChildRunID,
	); err != nil {
		return storage.WorkflowRunRecord{}, err
	}

	nextChild.InvocationID = invocationID
	nextChild.IsRoot = false
	nextChild.ParentRunID = parentRunID
	nextChild.ParentScopeID = parentRunID
	nextChild.RootRunID = rootRunID
	if nextChild.StepKey == "" {
		nextChild.StepKey = oldStepKey.String
	}
	nextChild.ScopeKey = "step:" + nextChild.StepKey
	nextChild.Attempt = oldAttempt + 1
	nextChild.RerunOf = oldChildRunID
	if nextChild.Phase == "" {
		nextChild.Phase = "queued"
	}
	if nextChild.WaitingReason == "" {
		nextChild.WaitingReason = "none"
	}
	if nextChild.Conclusion == "" {
		nextChild.Conclusion = "none"
	}
	if nextChild.Reason == "" {
		nextChild.Reason = "none"
	}
	if nextChild.MetricsJSON == "" {
		nextChild.MetricsJSON = "{}"
	}

	if err := insertWorkflowRunTx(ctx, tx, nextChild); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_runs set superseded_by_run_id = $1, updated_at = now() where id = $2`,
		nextChild.ID, oldChildRunID,
	); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_invocations set attempts_used = attempts_used + 1, updated_at = now() where id = $1`,
		invocationID,
	); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	return nextChild, nil
}

// CancelRunTree atomically cancels a root run and ALL non-terminal children
// (queued, running, AND waiting) and revokes all active leases (H11, H12).
func (s *WorkflowV2Store) CancelRunTree(ctx context.Context, rootRunID, reason string) ([]string, error) {
	if reason == "" {
		reason = "user_canceled"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`select id from workflow_runs where (id = $1 or parent_run_id = $2) and phase in ('queued', 'running', 'waiting') for update`,
		rootRunID, rootRunID,
	)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()

	for _, id := range ids {
		if _, err := tx.ExecContext(ctx,
			`update workflow_execution_leases set lease_state = 'revoked', updated_at = now() where run_id = $1`,
			id,
		); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`update workflow_runs set phase = 'completed', waiting_reason = 'none', conclusion = 'canceled', reason = $1, callback_token_hash = null, finished_at = now(), updated_at = now()
			 where id = $2 and phase in ('queued', 'running', 'waiting')`,
			reason, id,
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// FinishRunAndPromoteStaged settles a run with full epoch+lease fencing,
// promoting staged artifacts and staged SCIP uploads ONLY on conclusion='success'
// and discarding them otherwise (H28).
func (s *WorkflowV2Store) FinishRunAndPromoteStaged(ctx context.Context, runID string, epoch int, conclusion, reason string, exitCode *int) ([]storage.StagedCodeIntelRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveRunAccessTx(ctx, tx, runID, epoch); err != nil {
		return nil, err
	}
	if reason == "" {
		reason = "none"
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_runs set phase = 'completed', waiting_reason = 'none', conclusion = $1, reason = $2, exit_code = $3, finished_at = now(), updated_at = now()
		 where id = $4 and execution_epoch = $5`,
		conclusion, reason, nullIntPtr(exitCode), runID, epoch,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`update workflow_execution_leases set lease_state = 'released', updated_at = now()
		 where run_id = $1 and execution_epoch = $2`,
		runID, epoch,
	); err != nil {
		return nil, err
	}

	var promoted []storage.StagedCodeIntelRecord
	if conclusion == "success" {
		if _, err := tx.ExecContext(ctx,
			`update workflow_run_artifacts set state = 'promoted' where run_id = $1 and state = 'staged'`,
			runID,
		); err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx,
			`select id, run_id, execution_epoch, slice_id, commit_id, path_prefix, indexer, object_key
			 from staged_codeintel_uploads where run_id = $1 and execution_epoch = $2 and state = 'staged'`,
			runID, epoch,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r storage.StagedCodeIntelRecord
			if err := rows.Scan(&r.ID, &r.RunID, &r.ExecutionEpoch, &r.SliceID, &r.CommitID, &r.PathPrefix, &r.Indexer, &r.ObjectKey); err != nil {
				_ = rows.Close()
				return nil, err
			}
			r.State = "promoted"
			promoted = append(promoted, r)
		}
		_ = rows.Close()
		if len(promoted) > 0 {
			if _, err := tx.ExecContext(ctx,
				`update staged_codeintel_uploads set state = 'promoted' where run_id = $1 and execution_epoch = $2 and state = 'staged'`,
				runID, epoch,
			); err != nil {
				return nil, err
			}
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`update staged_codeintel_uploads set state = 'discarded' where run_id = $1 and state = 'staged'`,
			runID,
		); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return promoted, nil
}

// AcquireConcurrency acquires an isolated namespace concurrency reservation (H14).
func (s *WorkflowV2Store) AcquireConcurrency(ctx context.Context, namespace, scopeKey, groupName, holderInvocationID string, ttl time.Duration, pendingSeq int64) error {
	tx, err := s.beginWatermarkTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.claimPendingSeqTx(ctx, tx, pendingSeq); err != nil {
		return err
	}
	now := time.Now().UTC()
	var existingExp time.Time
	if qerr := tx.QueryRowContext(ctx,
		`select expires_at from concurrency_reservations where namespace = $1 and scope_key = $2 and group_name = $3`,
		namespace, scopeKey, groupName,
	).Scan(&existingExp); qerr == nil {
		if existingExp.After(now) {
			return storage.ErrConcurrencyBusy
		}
		if _, err := tx.ExecContext(ctx,
			`delete from concurrency_reservations where namespace = $1 and scope_key = $2 and group_name = $3 and expires_at <= $4`,
			namespace, scopeKey, groupName, now,
		); err != nil {
			return err
		}
	} else if !errors.Is(qerr, sql.ErrNoRows) {
		return qerr
	}
	exp := now.Add(ttl)
	if _, err := tx.ExecContext(ctx,
		`insert into concurrency_reservations(namespace, scope_key, group_name, holder_invocation_id, expires_at)
		 values ($1, $2, $3, $4, $5)`,
		namespace, scopeKey, groupName, holderInvocationID, exp,
	); err != nil {
		if s.isUniqueViolation(err) {
			return storage.ErrConcurrencyBusy
		}
		return err
	}
	return tx.Commit()
}

// ReleaseConcurrency releases a reservation held by holderInvocationID.
func (s *WorkflowV2Store) ReleaseConcurrency(ctx context.Context, namespace, scopeKey, groupName, holderInvocationID string) error {
	_, err := s.db.ExecContext(ctx,
		`delete from concurrency_reservations where namespace = $1 and scope_key = $2 and group_name = $3 and holder_invocation_id = $4`,
		namespace, scopeKey, groupName, holderInvocationID,
	)
	return err
}

// StageCodeIntel stages a private SCIP upload (promoted only on fenced success, H28).
func (s *WorkflowV2Store) StageCodeIntel(ctx context.Context, rec storage.StagedCodeIntelRecord) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyActiveRunAccessTx(ctx, tx, rec.RunID, rec.ExecutionEpoch); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`insert into staged_codeintel_uploads(id, run_id, execution_epoch, slice_id, commit_id, path_prefix, indexer, object_key, state)
		 values ($1, $2, $3, $4, $5, $6, $7, $8, 'staged')`,
		rec.ID, rec.RunID, rec.ExecutionEpoch, rec.SliceID, rec.CommitID, rec.PathPrefix, rec.Indexer, rec.ObjectKey,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// FenceExpiredPendingSeqs inserts ('aborted') fences for expired pending_seqs BEFORE
// scanning deadlines (Phase 4.1 of H26).
func (s *WorkflowV2Store) FenceExpiredPendingSeqs(ctx context.Context, expiredSeqs []int64) error {
	if len(expiredSeqs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	q := s.dialect.UpsertDoNothingSQL("scheduler_alarm_claims", []string{"pending_seq", "state"}, []string{"pending_seq"}, 1)
	for _, seq := range expiredSeqs {
		if _, err := tx.ExecContext(ctx, q, seq, "aborted"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MaxSchedulerAlarmSeq returns the highest pending_seq observed across both
// scheduler_watermarks.pruned_through_seq and scheduler_alarm_claims so fresh
// or restarted alarm coordinators never collide with persisted fence rows.
func (s *WorkflowV2Store) MaxSchedulerAlarmSeq(ctx context.Context) (int64, error) {
	var pruned int64
	if err := s.db.QueryRowContext(ctx,
		`select pruned_through_seq from scheduler_watermarks where singleton_id = 'default'`,
	).Scan(&pruned); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	var maxClaim sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`select max(pending_seq) from scheduler_alarm_claims`,
	).Scan(&maxClaim); err != nil {
		return 0, err
	}
	if maxClaim.Valid && maxClaim.Int64 > pruned {
		return maxClaim.Int64, nil
	}
	return pruned, nil
}

// GCAlarmClaims advances scheduler_watermarks.pruned_through_seq under FOR UPDATE
// and deletes fenced rows <= pruned_through_seq so late stalled writers always abort (H26).
func (s *WorkflowV2Store) GCAlarmClaims(ctx context.Context, minActiveSeq int64, olderThan time.Time) (int64, int64, error) {
	tx, err := s.beginWatermarkTx(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var currentPruned int64
	err = tx.QueryRowContext(ctx,
		`select pruned_through_seq from scheduler_watermarks where singleton_id = 'default' for update`,
	).Scan(&currentPruned)
	if errors.Is(err, sql.ErrNoRows) {
		if seedErr := s.ensureWatermarkRowTx(ctx, tx); seedErr != nil {
			return 0, 0, seedErr
		}
		err = tx.QueryRowContext(ctx,
			`select pruned_through_seq from scheduler_watermarks where singleton_id = 'default' for update`,
		).Scan(&currentPruned)
	}
	if err != nil {
		return 0, 0, err
	}

	var maxOldSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`select max(pending_seq) from scheduler_alarm_claims where created_at < $1`,
		olderThan.UTC(),
	).Scan(&maxOldSeq); err != nil {
		return 0, 0, err
	}
	cutoff := currentPruned
	if maxOldSeq.Valid {
		cand := maxOldSeq.Int64
		if minActiveSeq > 0 && minActiveSeq-1 < cand {
			cand = minActiveSeq - 1
		}
		if cand > cutoff {
			cutoff = cand
		}
	}
	if cutoff == currentPruned {
		_ = tx.Commit()
		return currentPruned, 0, nil
	}

	if _, err := tx.ExecContext(ctx,
		`update scheduler_watermarks set pruned_through_seq = $1, updated_at = now() where singleton_id = 'default'`,
		cutoff,
	); err != nil {
		return 0, 0, err
	}
	res, err := tx.ExecContext(ctx,
		`delete from scheduler_alarm_claims where pending_seq <= $1`,
		cutoff,
	)
	if err != nil {
		return 0, 0, err
	}
	deleted, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return cutoff, deleted, nil
}

// NextEarliestDeadline returns the earliest upcoming deadline across all 5 durable sources (H26).
func (s *WorkflowV2Store) NextEarliestDeadline(ctx context.Context) (*time.Time, error) {
	queries := []string{
		`select min(lease_expires_at) from workflow_execution_leases where lease_state = 'active'`,
		`select min(dispatch_expires_at) from workflow_execution_leases where lease_state = 'active' and dispatch_state in ('claimed', 'dispatched') and dispatch_expires_at is not null`,
		`select min(next_fire_at) from workflow_schedules`,
		`select min(deadline) from workflow_runs where phase in ('queued', 'running', 'waiting') and deadline is not null`,
		`select min(next_attempt_at) from workflow_runs where phase = 'queued' and next_attempt_at is not null`,
		`select min(expires_at) from concurrency_reservations`,
	}
	var earliest *time.Time
	for _, q := range queries {
		var nt sql.NullTime
		if err := s.db.QueryRowContext(ctx, q).Scan(&nt); err != nil {
			return nil, err
		}
		if nt.Valid {
			t := nt.Time.UTC()
			if earliest == nil || t.Before(*earliest) {
				earliest = &t
			}
		}
	}
	return earliest, nil
}

// CreateOrGetValidationSubject registers a patchset, speculative_batch, or merge_candidate subject (C7).
func (s *WorkflowV2Store) CreateOrGetValidationSubject(ctx context.Context, subj storage.ValidationSubjectRecord) (storage.ValidationSubjectRecord, error) {
	if subj.ActiveGeneration <= 0 {
		subj.ActiveGeneration = 1
	}
	if subj.Status == "" {
		subj.Status = "active"
	}
	_, err := s.db.ExecContext(ctx,
		`insert into validation_subjects(
			id, account_id, slice_id, subject_kind, subject_key, changeset_id, patchset_id,
			batch_id, batch_generation, ordered_patchsets_hash, ordered_patchsets_json,
			base_commit_id, result_tree_id, active_generation, active_requirement_set_id, status
		) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
		subj.ID, subj.AccountID, subj.SliceID, subj.SubjectKind, subj.SubjectKey,
		nullStr(subj.ChangesetID), nullStr(subj.PatchsetID),
		nullStr(subj.BatchID), nullInt64(subj.BatchGeneration),
		nullStr(subj.OrderedPatchsetsHash), nullStr(subj.OrderedPatchsetsJSON),
		subj.BaseCommitID, subj.ResultTreeID, subj.ActiveGeneration,
		nullStr(subj.ActiveRequirementSetID), subj.Status,
	)
	if err == nil {
		return subj, nil
	}
	if !s.isUniqueViolation(err) {
		return storage.ValidationSubjectRecord{}, err
	}
	var existing storage.ValidationSubjectRecord
	var reqSet sql.NullString
	err = s.db.QueryRowContext(ctx,
		`select id, account_id, slice_id, subject_kind, subject_key, base_commit_id, result_tree_id, active_generation, active_requirement_set_id, status
		 from validation_subjects where account_id = $1 and subject_kind = $2 and subject_key = $3`,
		subj.AccountID, subj.SubjectKind, subj.SubjectKey,
	).Scan(&existing.ID, &existing.AccountID, &existing.SliceID, &existing.SubjectKind, &existing.SubjectKey,
		&existing.BaseCommitID, &existing.ResultTreeID, &existing.ActiveGeneration, &reqSet, &existing.Status)
	if err != nil {
		return storage.ValidationSubjectRecord{}, err
	}
	existing.ActiveRequirementSetID = reqSet.String
	return existing, nil
}

// CreateRequirementSet snapshots an immutable CheckRequirementSet + CheckRequirements
// and atomically points validation_subjects.active_requirement_set_id to it (C3).
func (s *WorkflowV2Store) CreateRequirementSet(ctx context.Context, set storage.CheckRequirementSetRecord, reqs []storage.CheckRequirementRecord) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`insert into check_requirement_sets(id, subject_id, policy_commit_id, policy_digest, evaluation_generation, evaluation_status, error_message)
		 values ($1, $2, $3, $4, $5, $6, $7)`,
		set.ID, set.SubjectID, set.PolicyCommitID, set.PolicyDigest,
		set.EvaluationGeneration, set.EvaluationStatus, nullStr(set.ErrorMessage),
	); err != nil {
		return err
	}
	for _, r := range reqs {
		if r.ProducerMode == "" {
			r.ProducerMode = "workflow"
		}
		if r.LocalCI == "" {
			r.LocalCI = "review"
		}
		if r.Applicability == "" {
			r.Applicability = "applicable"
		}
		if _, err := tx.ExecContext(ctx,
			`insert into check_requirements(requirement_set_id, check_key, producer_workflow_id, producer_revision_digest, producer_mode, producer_step_id, required, local_ci, applicability, applicability_reason)
			 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			set.ID, r.CheckKey, nullStr(r.ProducerWorkflowID), nullStr(r.ProducerRevisionDigest),
			r.ProducerMode, nullStr(r.ProducerStepID), r.Required, r.LocalCI, r.Applicability, nullStr(r.ApplicabilityReason),
		); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`update validation_subjects set active_requirement_set_id = $1, active_generation = $2, updated_at = now() where id = $3`,
		set.ID, set.EvaluationGeneration, set.SubjectID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordCheckEvidenceAndVerdict appends immutable CheckEvidence and updates the
// requirement-set-bound CheckVerdict, enforcing evidence-kind authorization and
// preserving underlying evidence on administrative overrides (C2, C3, C8, H2).
func (s *WorkflowV2Store) RecordCheckEvidenceAndVerdict(ctx context.Context, ev storage.CheckEvidenceRecord, isOverride bool) (storage.CheckVerdictRecord, error) {
	if ev.AnnotationsJSON == "" {
		ev.AnnotationsJSON = "[]"
	}
	if ev.Conclusion == "" {
		ev.Conclusion = "none"
	}
	if ev.Reason == "" {
		ev.Reason = "none"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storage.CheckVerdictRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Verify subject is active and requirement_set_id matches active_requirement_set_id.
	var activeReqSet sql.NullString
	var subjStatus string
	if err := tx.QueryRowContext(ctx,
		`select active_requirement_set_id, status from validation_subjects where id = $1 for update`,
		ev.SubjectID,
	).Scan(&activeReqSet, &subjStatus); err != nil {
		return storage.CheckVerdictRecord{}, err
	}
	if subjStatus != "active" {
		return storage.CheckVerdictRecord{}, storage.ErrPolicyStale
	}
	// Pre-evaluation user_attestation uploaded during UpdateChangeset may arrive
	// before EvaluateValidationSubject snapshots the initial CheckRequirementSet.
	// Store the immutable CheckEvidence row with requirement_set_id = NULL so
	// EvaluateValidationSubject can promote it into the snapshotted CheckVerdict.
	preEvalLocalAttestation := ev.EvidenceKind == "user_attestation" && ev.RequirementSetID == "" && !activeReqSet.Valid
	if !preEvalLocalAttestation {
		if !activeReqSet.Valid || activeReqSet.String != ev.RequirementSetID {
			return storage.CheckVerdictRecord{}, storage.ErrPolicyStale
		}
	}

	// Evidence-kind-specific authorization (C2, C8).
	switch ev.EvidenceKind {
	case "platform_execution", "runner_execution":
		if ev.ReusedFromSubjectID != "" && ev.EvidenceFingerprint != "" {
			// Verified semantic carryover from prior winning execution evidence.
		} else {
			if ev.RunID == "" || ev.ExecutionEpoch == nil {
				return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
			}
			if err := verifyRunEvidenceAuthTx(ctx, tx, ev.RunID, *ev.ExecutionEpoch, ev.ReportedStatus); err != nil {
				return storage.CheckVerdictRecord{}, err
			}
			var runWF string
			var runStep, runSubj sql.NullString
			var runIsRoot bool
			if rerr := tx.QueryRowContext(ctx,
				`select workflow_id, step_key, is_root, subject_id from workflow_runs where id = $1`,
				ev.RunID,
			).Scan(&runWF, &runStep, &runIsRoot, &runSubj); rerr != nil {
				return storage.CheckVerdictRecord{}, rerr
			}
			// A run can NEVER write check evidence to a different ValidationSubject (C3, Row 5).
			if !runSubj.Valid || runSubj.String != ev.SubjectID {
				return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
			}
			// Verify single authorized producer ownership against check_requirements.
			var prodWF, prodStep sql.NullString
			var prodMode string
			if err := tx.QueryRowContext(ctx,
				`select producer_workflow_id, producer_mode, producer_step_id
				 from check_requirements where requirement_set_id = $1 and check_key = $2`,
				ev.RequirementSetID, ev.CheckKey,
			).Scan(&prodWF, &prodMode, &prodStep); err == nil {
				if prodWF.Valid && prodWF.String != "" && runWF != prodWF.String {
					return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
				}
				if prodMode == "step" && (!runStep.Valid || runStep.String != prodStep.String) {
					// Parent workflow completion cannot overwrite a step-owned check verdict (C2)!
					return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
				}
			}
		}
	case "user_attestation":
		// Local gs ci uploads MUST NEVER attach a server WorkflowRun (C8).
		if ev.RunID != "" || ev.InvocationID != "" {
			return storage.CheckVerdictRecord{}, storage.ErrOwnershipMismatch
		}
	case "external_attestation", "administrative_override":
	default:
		return storage.CheckVerdictRecord{}, fmt.Errorf("unknown evidence_kind %q", ev.EvidenceKind)
	}

	if _, err := tx.ExecContext(ctx,
		`insert into check_evidence(
			id, subject_id, requirement_set_id, check_key, evidence_kind, reported_status, conclusion, reason,
			invocation_id, run_id, execution_epoch, summary, details_url, annotations_json, log_object_key,
			local_proof_json, evidence_fingerprint, reused_from_subject_id, actor_subject_id, override_reason
		) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)`,
		ev.ID, ev.SubjectID, nullStr(ev.RequirementSetID), ev.CheckKey, ev.EvidenceKind, ev.ReportedStatus,
		ev.Conclusion, ev.Reason, nullStr(ev.InvocationID), nullStr(ev.RunID), nullIntPtr(ev.ExecutionEpoch),
		ev.Summary, nullStr(ev.DetailsURL), ev.AnnotationsJSON, nullStr(ev.LogObjectKey),
		nullStr(ev.LocalProofJSON), ev.EvidenceFingerprint, nullStr(ev.ReusedFromSubjectID),
		nullStr(ev.ActorSubjectID), nullStr(ev.OverrideReason),
	); err != nil {
		return storage.CheckVerdictRecord{}, err
	}

	if preEvalLocalAttestation {
		if err := tx.Commit(); err != nil {
			return storage.CheckVerdictRecord{}, err
		}
		return storage.CheckVerdictRecord{
			SubjectID:        ev.SubjectID,
			CheckKey:         ev.CheckKey,
			Status:           ev.ReportedStatus,
			ActiveEvidenceID: ev.ID,
		}, nil
	}

	var curGen int
	var curActiveEv, curOverrideEv sql.NullString
	err = tx.QueryRowContext(ctx,
		`select verdict_generation, active_evidence_id, override_evidence_id
		 from check_verdicts where requirement_set_id = $1 and check_key = $2 for update`,
		ev.RequirementSetID, ev.CheckKey,
	).Scan(&curGen, &curActiveEv, &curOverrideEv)

	verdictStatus := ev.ReportedStatus
	if isOverride && ev.ReportedStatus == "passed" {
		verdictStatus = "overridden"
	}
	verdict := storage.CheckVerdictRecord{
		RequirementSetID:  ev.RequirementSetID,
		SubjectID:         ev.SubjectID,
		CheckKey:          ev.CheckKey,
		Status:            verdictStatus,
		VerdictGeneration: curGen + 1,
	}
	if errors.Is(err, sql.ErrNoRows) {
		if isOverride {
			verdict.OverrideEvidenceID = ev.ID
		} else {
			verdict.ActiveEvidenceID = ev.ID
		}
		if _, err := tx.ExecContext(ctx,
			`insert into check_verdicts(requirement_set_id, subject_id, check_key, status, verdict_generation, active_evidence_id, override_evidence_id)
			 values ($1, $2, $3, $4, $5, $6, $7)`,
			verdict.RequirementSetID, verdict.SubjectID, verdict.CheckKey, verdict.Status, verdict.VerdictGeneration,
			nullStr(verdict.ActiveEvidenceID), nullStr(verdict.OverrideEvidenceID),
		); err != nil {
			return storage.CheckVerdictRecord{}, err
		}
	} else if err != nil {
		return storage.CheckVerdictRecord{}, err
	} else {
		if isOverride {
			// Preserve prior active_evidence_id while recording override_evidence_id (H2).
			verdict.ActiveEvidenceID = curActiveEv.String
			verdict.OverrideEvidenceID = ev.ID
		} else {
			verdict.ActiveEvidenceID = ev.ID
			verdict.OverrideEvidenceID = curOverrideEv.String
		}
		if _, err := tx.ExecContext(ctx,
			`update check_verdicts set status = $1, verdict_generation = $2, active_evidence_id = $3, override_evidence_id = $4, updated_at = now()
			 where requirement_set_id = $5 and check_key = $6`,
			verdict.Status, verdict.VerdictGeneration, nullStr(verdict.ActiveEvidenceID), nullStr(verdict.OverrideEvidenceID),
			verdict.RequirementSetID, verdict.CheckKey,
		); err != nil {
			return storage.CheckVerdictRecord{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return storage.CheckVerdictRecord{}, err
	}
	return verdict, nil
}

// EvaluateSubjectReadiness performs atomic fail-fast readiness evaluation against
// the subject's active immutable requirement set (C3, H16).
func (s *WorkflowV2Store) EvaluateSubjectReadiness(ctx context.Context, subjectID string, expectedGeneration int, expectedPolicyCommit string) (bool, []string, []string, error) {
	var activeGen int
	var activeReqSet sql.NullString
	var status string
	if err := s.db.QueryRowContext(ctx,
		`select active_generation, active_requirement_set_id, status from validation_subjects where id = $1`,
		subjectID,
	).Scan(&activeGen, &activeReqSet, &status); err != nil {
		return false, nil, nil, err
	}
	if status != "active" || activeGen != expectedGeneration || !activeReqSet.Valid {
		return false, nil, nil, storage.ErrPolicyStale
	}
	var policyCommit, evalStatus string
	if err := s.db.QueryRowContext(ctx,
		`select policy_commit_id, evaluation_status from check_requirement_sets where id = $1`,
		activeReqSet.String,
	).Scan(&policyCommit, &evalStatus); err != nil {
		return false, nil, nil, err
	}
	if expectedPolicyCommit != "" && policyCommit != expectedPolicyCommit {
		return false, nil, nil, storage.ErrPolicyStale
	}
	if evalStatus != "ok" {
		return false, []string{"config_error"}, nil, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`select r.check_key, r.required, r.applicability, coalesce(v.status, '')
		 from check_requirements r
		 left join check_verdicts v on v.requirement_set_id = r.requirement_set_id and v.check_key = r.check_key
		 where r.requirement_set_id = $1
		 order by r.check_key asc`,
		activeReqSet.String,
	)
	if err != nil {
		return false, nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	var failing, pending []string
	for rows.Next() {
		var key, applicability, verdictStatus string
		var required bool
		if err := rows.Scan(&key, &required, &applicability, &verdictStatus); err != nil {
			return false, nil, nil, err
		}
		if !required || applicability == "not_applicable" {
			continue
		}
		switch verdictStatus {
		case "passed", "overridden":
		case "failed", "errored", "canceled", "skipped":
			// Execution-level 'skipped' or 'canceled' NEVER satisfies a required applicable check (H16)!
			failing = append(failing, key)
		default:
			pending = append(pending, key)
		}
	}
	return len(failing) == 0 && len(pending) == 0, failing, pending, nil
}
