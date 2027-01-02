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

// SetObjectStore attaches object storage to WorkflowV2Store for archived logs.
func (s *WorkflowV2Store) SetObjectStore(store objectstore.Store) {
	if s != nil {
		s.objects = store
	}
}

// ---- Revisions & Catalog ----

func (s *WorkflowV2Store) GetRevision(ctx context.Context, revisionDigest string) (storage.WorkflowRevisionRecord, error) {
	var r storage.WorkflowRevisionRecord
	err := s.db.QueryRowContext(ctx, `
		select revision_digest, account_id, workflow_id, compiled_spec_json, authority_digest,
		       template_pins_json, service_digests_json, created_at
		from workflow_revisions where revision_digest = $1
	`, revisionDigest).Scan(
		&r.RevisionDigest, &r.AccountID, &r.WorkflowID, &r.CompiledSpecJSON,
		&r.AuthorityDigest, &r.TemplatePinsJSON, &r.ServiceDigestsJSON, &r.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.WorkflowRevisionRecord{}, storage.ErrNotFound
	}
	return r, err
}

func (s *WorkflowV2Store) ReplaceAccountCatalog(ctx context.Context, accountID string, snap storage.WorkflowCatalogSnapshot) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyExpectedAccountRefFromContextTx(ctx, tx, s.db, accountID); err != nil {
		return err
	}

	// Preserve existing schedule firing state so re-projecting the same cron doesn't lose next_fire_at / last_fired_at.
	type prevSched struct {
		cronExpr    string
		timezone    string
		nextFireAt  time.Time
		lastFiredAt sql.NullTime
		scheduleGen int64
	}
	prevSchedules := map[string]prevSched{}
	sRows, err := tx.QueryContext(ctx, `
		select workflow_id, cron_expr, timezone, next_fire_at, last_fired_at, schedule_gen
		from workflow_schedules where account_id = $1
	`, accountID)
	if err != nil {
		return err
	}
	for sRows.Next() {
		var wfID string
		var ps prevSched
		if err := sRows.Scan(&wfID, &ps.cronExpr, &ps.timezone, &ps.nextFireAt, &ps.lastFiredAt, &ps.scheduleGen); err != nil {
			_ = sRows.Close()
			return err
		}
		prevSchedules[wfID] = ps
	}
	_ = sRows.Close()

	revQ := s.dialect.UpsertDoNothingSQL(
		"workflow_revisions",
		[]string{"revision_digest", "account_id", "workflow_id", "compiled_spec_json", "authority_digest", "template_pins_json", "service_digests_json"},
		[]string{"revision_digest"},
		1,
	)
	for _, rev := range snap.Revisions {
		if rev.TemplatePinsJSON == "" {
			rev.TemplatePinsJSON = "[]"
		}
		if rev.ServiceDigestsJSON == "" {
			rev.ServiceDigestsJSON = "{}"
		}
		if _, err := tx.ExecContext(ctx, revQ,
			rev.RevisionDigest, accountID, rev.WorkflowID, rev.CompiledSpecJSON,
			rev.AuthorityDigest, rev.TemplatePinsJSON, rev.ServiceDigestsJSON,
		); err != nil {
			return err
		}
	}

	for _, tbl := range []string{
		"workflow_definitions",
		"workflow_definition_triggers",
		"workflow_definition_checks",
		"workflow_definition_problems",
		"workflow_schedules",
		"workflow_inbound_webhooks",
	} {
		if _, err := tx.ExecContext(ctx, `delete from `+tbl+` where account_id = $1`, accountID); err != nil {
			return err
		}
	}

	for _, d := range snap.Definitions {
		srcRef := d.SourceRef
		if srcRef == "" {
			srcRef = snap.SourceRef
		}
		defCommit := d.DefinitionCommit
		if defCommit == "" {
			defCommit = snap.DefinitionCommit
		}
		if _, err := tx.ExecContext(ctx, `
			insert into workflow_definitions(
				account_id, workflow_id, name, folder, config_file, source_origin, display_name, description,
				current_revision_digest, target_slice_id, target_slice_handle, binding_status,
				enabled, has_manual, has_schedule, is_check_producer, source_ref, definition_commit, updated_at
			) values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,now())
		`, accountID, d.WorkflowID, d.Name, d.Folder, d.ConfigFile, d.SourceOrigin, d.DisplayName, d.Description,
			d.CurrentRevisionDigest, nullStr(d.TargetSliceID), nullStr(d.TargetSliceHandle), d.BindingStatus,
			d.Enabled, d.HasManual, d.HasSchedule, d.IsCheckProducer, srcRef, defCommit,
		); err != nil {
			return err
		}
	}
	for _, tr := range snap.Triggers {
		if _, err := tx.ExecContext(ctx, `
			insert into workflow_definition_triggers(account_id, workflow_id, event_kind, folder)
			values ($1, $2, $3, $4)
		`, accountID, tr.WorkflowID, tr.EventKind, tr.Folder); err != nil {
			return err
		}
	}
	for _, c := range snap.Checks {
		if _, err := tx.ExecContext(ctx, `
			insert into workflow_definition_checks(account_id, workflow_id, check_key, folder, producer_mode, required, local_ci)
			values ($1, $2, $3, $4, $5, $6, $7)
		`, accountID, c.WorkflowID, c.CheckKey, c.Folder, c.ProducerMode, c.Required, c.LocalCI); err != nil {
			return err
		}
	}
	for _, p := range snap.Problems {
		if _, err := tx.ExecContext(ctx, `
			insert into workflow_definition_problems(account_id, problem_key, folder, config_file, name, message, definition_commit, updated_at)
			values ($1, $2, $3, $4, $5, $6, $7, now())
		`, accountID, p.ProblemKey, p.Folder, p.ConfigFile, p.Name, p.Message, p.DefinitionCommit); err != nil {
			return err
		}
	}
	for _, sc := range snap.Schedules {
		nextFire := sc.NextFireAt.UTC()
		var lastFired any
		gen := sc.ScheduleGen
		if prev, ok := prevSchedules[sc.WorkflowID]; ok {
			if prev.lastFiredAt.Valid {
				lastFired = prev.lastFiredAt.Time.UTC()
			}
			if prev.cronExpr == sc.CronExpr && prev.timezone == sc.Timezone {
				gen = prev.scheduleGen
				if nextFire.IsZero() {
					nextFire = prev.nextFireAt.UTC()
				}
			} else {
				gen = prev.scheduleGen + 1
			}
		}
		if nextFire.IsZero() {
			nextFire = time.Now().UTC().Add(time.Minute)
		}
		if _, err := tx.ExecContext(ctx, `
			insert into workflow_schedules(account_id, workflow_id, folder, cron_expr, timezone, missed_policy, next_fire_at, last_fired_at, schedule_gen, updated_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
		`, accountID, sc.WorkflowID, sc.Folder, sc.CronExpr, sc.Timezone, sc.MissedPolicy, nextFire, lastFired, gen); err != nil {
			return err
		}
	}
	for _, wh := range snap.InboundWebhooks {
		if wh.DedupeTTLSec <= 0 {
			wh.DedupeTTLSec = 86400
		}
		if _, err := tx.ExecContext(ctx, `
			insert into workflow_inbound_webhooks(account_id, workflow_id, folder, secret_name, signature_header, signature_scheme, delivery_id_header, require_delivery_id, dedupe_ttl_sec, updated_at)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
		`, accountID, wh.WorkflowID, wh.Folder, wh.SecretName, wh.SignatureHeader, wh.SignatureScheme, nullStr(wh.DeliveryIDHeader), wh.RequireDeliveryID, wh.DedupeTTLSec); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func scanWorkflowDefinition(row scanner) (storage.WorkflowDefinitionRecord, error) {
	var d storage.WorkflowDefinitionRecord
	var sliceID, sliceHandle sql.NullString
	err := row.Scan(
		&d.AccountID, &d.WorkflowID, &d.Name, &d.Folder, &d.ConfigFile, &d.SourceOrigin,
		&d.DisplayName, &d.Description, &d.CurrentRevisionDigest, &sliceID, &sliceHandle,
		&d.BindingStatus, &d.Enabled, &d.HasManual, &d.HasSchedule, &d.IsCheckProducer,
		&d.SourceRef, &d.DefinitionCommit, &d.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.WorkflowDefinitionRecord{}, storage.ErrNotFound
	}
	d.TargetSliceID = sliceID.String
	d.TargetSliceHandle = sliceHandle.String
	return d, err
}

const workflowDefCols = `account_id, workflow_id, name, folder, config_file, source_origin, display_name, description,
	current_revision_digest, target_slice_id, target_slice_handle, binding_status,
	enabled, has_manual, has_schedule, is_check_producer, source_ref, definition_commit, updated_at`

func (s *WorkflowV2Store) GetWorkflowDefinition(ctx context.Context, accountID, workflowID string) (storage.WorkflowDefinitionRecord, error) {
	return scanWorkflowDefinition(s.db.QueryRowContext(ctx,
		`select `+workflowDefCols+` from workflow_definitions where account_id = $1 and workflow_id = $2`,
		accountID, workflowID,
	))
}

func (s *WorkflowV2Store) ListWorkflowDefinitions(ctx context.Context, filter storage.WorkflowCatalogFilter) ([]storage.WorkflowDefinitionRecord, []storage.WorkflowDefinitionProblemRecord, string, error) {
	var where []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if filter.AccountID != "" {
		where = append(where, "d.account_id = "+addArg(filter.AccountID))
	}
	if !filter.IncludeDisabled {
		where = append(where, "d.enabled = true")
	}
	if filter.TargetSliceID != "" {
		where = append(where, "d.target_slice_id = "+addArg(filter.TargetSliceID))
	}
	if filter.ExactFolder != "" {
		where = append(where, "d.folder = "+addArg(filter.ExactFolder))
	}
	if filter.FolderPrefix != "" {
		p := strings.TrimSuffix(filter.FolderPrefix, "/")
		p1 := addArg(p)
		p2 := addArg(p + "/%")
		where = append(where, "(d.folder = "+p1+" or d.folder like "+p2+")")
	}
	if filter.EventKind != "" {
		ek := addArg(filter.EventKind)
		where = append(where, "exists (select 1 from workflow_definition_triggers t where t.account_id = d.account_id and t.workflow_id = d.workflow_id and t.event_kind = "+ek+")")
	}
	if filter.HasSchedule != nil {
		where = append(where, "d.has_schedule = "+addArg(*filter.HasSchedule))
	}
	if filter.HasManual != nil {
		where = append(where, "d.has_manual = "+addArg(*filter.HasManual))
	}
	if filter.IsCheckProducer != nil {
		where = append(where, "d.is_check_producer = "+addArg(*filter.IsCheckProducer))
	}
	if q := strings.ToLower(strings.TrimSpace(filter.Query)); q != "" {
		pat := addArg("%" + q + "%")
		where = append(where, "(lower(d.workflow_id) like "+pat+" or lower(d.display_name) like "+pat+" or lower(d.description) like "+pat+")")
	}
	if filter.Cursor != "" {
		where = append(where, "d.workflow_id > "+addArg(filter.Cursor))
	}
	sqlText := `select d.account_id, d.workflow_id, d.name, d.folder, d.config_file, d.source_origin, d.display_name, d.description,
		d.current_revision_digest, d.target_slice_id, d.target_slice_handle, d.binding_status,
		d.enabled, d.has_manual, d.has_schedule, d.is_check_producer, d.source_ref, d.definition_commit, d.updated_at
		from workflow_definitions d`
	if len(where) > 0 {
		sqlText += " where " + strings.Join(where, " and ")
	}
	sqlText += " order by d.workflow_id asc"
	limit := filter.Limit
	if limit > 0 {
		sqlText += " limit " + addArg(limit+1)
	}
	rows, err := s.db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, nil, "", err
	}
	defer rows.Close()
	var defs []storage.WorkflowDefinitionRecord
	for rows.Next() {
		d, err := scanWorkflowDefinition(rows)
		if err != nil {
			return nil, nil, "", err
		}
		defs = append(defs, d)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, "", err
	}
	nextCursor := ""
	if limit > 0 && len(defs) > limit {
		defs = defs[:limit]
		nextCursor = defs[limit-1].WorkflowID
	}

	var probs []storage.WorkflowDefinitionProblemRecord
	if filter.AccountID != "" {
		pRows, err := s.db.QueryContext(ctx, `
			select account_id, problem_key, folder, config_file, name, message, definition_commit, updated_at
			from workflow_definition_problems
			where account_id = $1
			order by folder asc, config_file asc, name asc
		`, filter.AccountID)
		if err != nil {
			return nil, nil, "", err
		}
		defer pRows.Close()
		for pRows.Next() {
			var p storage.WorkflowDefinitionProblemRecord
			if err := pRows.Scan(&p.AccountID, &p.ProblemKey, &p.Folder, &p.ConfigFile, &p.Name, &p.Message, &p.DefinitionCommit, &p.UpdatedAt); err != nil {
				return nil, nil, "", err
			}
			if filter.ExactFolder != "" && p.Folder != filter.ExactFolder {
				continue
			}
			if filter.FolderPrefix != "" && p.Folder != filter.FolderPrefix && !strings.HasPrefix(p.Folder, strings.TrimSuffix(filter.FolderPrefix, "/")+"/") {
				continue
			}
			probs = append(probs, p)
		}
		if err := pRows.Err(); err != nil {
			return nil, nil, "", err
		}
	}
	return defs, probs, nextCursor, nil
}

func (s *WorkflowV2Store) ListWorkflowDefinitionsByEvent(ctx context.Context, accountID, eventKind string) ([]storage.WorkflowDefinitionRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		select d.account_id, d.workflow_id, d.name, d.folder, d.config_file, d.source_origin, d.display_name, d.description,
		       d.current_revision_digest, d.target_slice_id, d.target_slice_handle, d.binding_status,
		       d.enabled, d.has_manual, d.has_schedule, d.is_check_producer, d.source_ref, d.definition_commit, d.updated_at
		from workflow_definitions d
		join workflow_definition_triggers t on t.account_id = d.account_id and t.workflow_id = d.workflow_id
		where d.account_id = $1 and t.event_kind = $2 and d.enabled = true
		order by d.workflow_id asc
	`, accountID, eventKind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowDefinitionRecord
	for rows.Next() {
		d, err := scanWorkflowDefinition(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) ListWorkflowChecksAtFolder(ctx context.Context, accountID, folder string) ([]storage.WorkflowDefinitionCheckRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		select account_id, workflow_id, check_key, folder, producer_mode, required, local_ci
		from workflow_definition_checks
		where account_id = $1
		order by check_key asc
	`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowDefinitionCheckRecord
	for rows.Next() {
		var c storage.WorkflowDefinitionCheckRecord
		if err := rows.Scan(&c.AccountID, &c.WorkflowID, &c.CheckKey, &c.Folder, &c.ProducerMode, &c.Required, &c.LocalCI); err != nil {
			return nil, err
		}
		if folder == "" || c.Folder == folder || strings.HasPrefix(folder, strings.TrimSuffix(c.Folder, "/")+"/") {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) GetInboundWebhook(ctx context.Context, accountID, workflowID string) (storage.WorkflowInboundWebhookRecord, error) {
	var wh storage.WorkflowInboundWebhookRecord
	var deliv sql.NullString
	err := s.db.QueryRowContext(ctx, `
		select account_id, workflow_id, folder, secret_name, signature_header, signature_scheme, delivery_id_header, require_delivery_id, dedupe_ttl_sec, updated_at
		from workflow_inbound_webhooks
		where account_id = $1 and workflow_id = $2
	`, accountID, workflowID).Scan(
		&wh.AccountID, &wh.WorkflowID, &wh.Folder, &wh.SecretName, &wh.SignatureHeader,
		&wh.SignatureScheme, &deliv, &wh.RequireDeliveryID, &wh.DedupeTTLSec, &wh.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.WorkflowInboundWebhookRecord{}, storage.ErrNotFound
	}
	wh.DeliveryIDHeader = deliv.String
	return wh, err
}

func (s *WorkflowV2Store) ListDueSchedules(ctx context.Context, now time.Time, limit int) ([]storage.WorkflowScheduleRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		select account_id, workflow_id, folder, cron_expr, timezone, missed_policy, next_fire_at, last_fired_at, schedule_gen, updated_at
		from workflow_schedules
		where next_fire_at <= $1
		order by next_fire_at asc, account_id asc, workflow_id asc
		limit $2
	`, now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowScheduleRecord
	for rows.Next() {
		var sc storage.WorkflowScheduleRecord
		var lastFired sql.NullTime
		if err := rows.Scan(&sc.AccountID, &sc.WorkflowID, &sc.Folder, &sc.CronExpr, &sc.Timezone, &sc.MissedPolicy, &sc.NextFireAt, &lastFired, &sc.ScheduleGen, &sc.UpdatedAt); err != nil {
			return nil, err
		}
		if lastFired.Valid {
			t := lastFired.Time.UTC()
			sc.LastFiredAt = &t
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) AdvanceSchedule(ctx context.Context, accountID, workflowID string, expectedGen int64, firedAt, nextFireAt time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		update workflow_schedules
		set last_fired_at = $1, next_fire_at = $2, schedule_gen = schedule_gen + 1, updated_at = now()
		where account_id = $3 and workflow_id = $4 and schedule_gen = $5
	`, firedAt.UTC(), nextFireAt.UTC(), accountID, workflowID, expectedGen)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---- Slice Grants ----

func (s *WorkflowV2Store) HasActiveSliceBinding(ctx context.Context, accountID, workflowID, sliceID string, sliceVersion int64, scopeHash, authorityDigest string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
		select exists(
			select 1 from workflow_slice_grants
			where account_id = $1 and workflow_id = $2 and target_slice_id = $3
			  and target_slice_version = $4 and checkout_scope_hash = $5 and authority_digest = $6
			  and revoked_at is null
		)
	`, accountID, workflowID, sliceID, sliceVersion, scopeHash, authorityDigest).Scan(&exists)
	return exists, err
}

func (s *WorkflowV2Store) ListSliceBindings(ctx context.Context, accountID, workflowID, sliceID string, includeRevoked bool) ([]storage.WorkflowSliceGrantRecord, error) {
	var where []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if accountID != "" {
		where = append(where, "account_id = "+addArg(accountID))
	}
	if workflowID != "" {
		where = append(where, "workflow_id = "+addArg(workflowID))
	}
	if sliceID != "" {
		where = append(where, "target_slice_id = "+addArg(sliceID))
	}
	if !includeRevoked {
		where = append(where, "revoked_at is null")
	}
	q := `select account_id, workflow_id, target_slice_id, target_slice_version, checkout_scope_hash, authority_digest, defining_folder, approved_by_subject_id, approved_at, revoked_at from workflow_slice_grants`
	if len(where) > 0 {
		q += " where " + strings.Join(where, " and ")
	}
	q += " order by approved_at desc"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowSliceGrantRecord
	for rows.Next() {
		var g storage.WorkflowSliceGrantRecord
		var rev sql.NullTime
		if err := rows.Scan(&g.AccountID, &g.WorkflowID, &g.TargetSliceID, &g.TargetSliceVersion, &g.CheckoutScopeHash, &g.AuthorityDigest, &g.DefiningFolder, &g.ApprovedBySubjectID, &g.ApprovedAt, &rev); err != nil {
			return nil, err
		}
		if rev.Valid {
			t := rev.Time.UTC()
			g.RevokedAt = &t
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ---- Events & Invocations ----

func scanWorkflowEvent(row scanner) (storage.WorkflowEventRecord, error) {
	var ev storage.WorkflowEventRecord
	var csID, psID, commitID, sliceID, issueID sql.NullString
	var changedPaths, payload, lastErr sql.NullString
	var fannedOut, leaseUntil, failedAt sql.NullTime
	err := row.Scan(
		&ev.ID, &ev.AccountID, &ev.Kind, &ev.RootEventID, &ev.CausalDepth, &ev.TrustLevel,
		&ev.ActorSubjectID, &csID, &psID, &commitID, &ev.TargetRef, &ev.TagName, &sliceID, &issueID,
		&changedPaths, &payload, &ev.Attempts, &fannedOut, &leaseUntil, &failedAt, &lastErr, &ev.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.WorkflowEventRecord{}, storage.ErrNotFound
	}
	ev.ChangesetID = csID.String
	ev.PatchsetID = psID.String
	ev.CommitID = commitID.String
	ev.SliceID = sliceID.String
	ev.IssueID = issueID.String
	ev.ChangedPathsJSON = changedPaths.String
	ev.PayloadJSON = payload.String
	ev.LastError = lastErr.String
	if fannedOut.Valid {
		t := fannedOut.Time.UTC()
		ev.FannedOutAt = &t
	}
	if leaseUntil.Valid {
		t := leaseUntil.Time.UTC()
		ev.LeaseUntil = &t
	}
	if failedAt.Valid {
		t := failedAt.Time.UTC()
		ev.FailedAt = &t
	}
	return ev, err
}

const workflowEventCols = `id, account_id, kind, root_event_id, causal_depth, trust_level,
	actor_subject_id, changeset_id, patchset_id, commit_id, target_ref, tag_name, slice_id, issue_id,
	changed_paths_json, payload_json, attempts, fanned_out_at, lease_until, failed_at, last_error, created_at`

func (s *WorkflowV2Store) GetWorkflowEvent(ctx context.Context, eventID string) (storage.WorkflowEventRecord, error) {
	return scanWorkflowEvent(s.db.QueryRowContext(ctx, `select `+workflowEventCols+` from workflow_events where id = $1`, eventID))
}

func (s *WorkflowV2Store) ClaimPendingWorkflowEvents(ctx context.Context, limit int, lease time.Duration) ([]storage.WorkflowEventRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	return inTx(ctx, s.db, func(tx *sql.Tx) ([]storage.WorkflowEventRecord, error) {
		rows, err := tx.QueryContext(ctx, `
			select `+workflowEventCols+`
			from workflow_events
			where fanned_out_at is null and failed_at is null and (lease_until is null or lease_until < $2)
			order by created_at asc, id asc
			limit $1
			for update skip locked
		`, limit, now)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []storage.WorkflowEventRecord
		var ids []string
		for rows.Next() {
			ev, err := scanWorkflowEvent(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, ev)
			ids = append(ids, ev.ID)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, nil
		}
		inSQL, inArgs := inClauseStrings(2, ids)
		updArgs := append([]any{leaseUntil}, inArgs...)
		if _, err := tx.ExecContext(ctx, `update workflow_events set lease_until = $1 where id in (`+inSQL+`)`, updArgs...); err != nil {
			return nil, err
		}
		return out, nil
	})
}

func (s *WorkflowV2Store) MarkWorkflowEventFannedOut(ctx context.Context, eventID string) error {
	_, err := s.db.ExecContext(ctx, `update workflow_events set fanned_out_at = now(), lease_until = null where id = $1`, eventID)
	return err
}

func (s *WorkflowV2Store) MarkWorkflowEventFailed(ctx context.Context, eventID, errMsg string, terminal bool) error {
	if len(errMsg) > 2000 {
		errMsg = errMsg[:2000]
	}
	if terminal {
		_, err := s.db.ExecContext(ctx, `update workflow_events set attempts = attempts + 1, last_error = $2, failed_at = now(), lease_until = null where id = $1`, eventID, errMsg)
		return err
	}
	_, err := s.db.ExecContext(ctx, `update workflow_events set attempts = attempts + 1, last_error = $2, lease_until = null where id = $1`, eventID, errMsg)
	return err
}

func (s *WorkflowV2Store) CountEventsByRoot(ctx context.Context, rootEventID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `select count(*) from workflow_events where root_event_id = $1`, rootEventID).Scan(&n)
	return n, err
}

const workflowInvocationSelectCols = `
	id, account_id, workflow_id, event_id, invocation_key, revision_digest, subject_id, requirement_set_id,
	current_run_id, attempts_used, max_attempts, manual_reruns, is_preview, preview_changeset_id,
	preview_patchset_id, trust_level, status, created_at, updated_at`

func scanWorkflowInvocation(row scanner) (storage.WorkflowInvocationRecord, error) {
	var inv storage.WorkflowInvocationRecord
	var subj, reqSet, curRun, prevCS, prevPS sql.NullString
	err := row.Scan(
		&inv.ID, &inv.AccountID, &inv.WorkflowID, &inv.EventID, &inv.InvocationKey, &inv.RevisionDigest,
		&subj, &reqSet, &curRun, &inv.AttemptsUsed, &inv.MaxAttempts, &inv.ManualReruns,
		&inv.IsPreview, &prevCS, &prevPS, &inv.TrustLevel, &inv.Status, &inv.CreatedAt, &inv.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.WorkflowInvocationRecord{}, storage.ErrNotFound
	}
	if err != nil {
		return storage.WorkflowInvocationRecord{}, err
	}
	inv.SubjectID = subj.String
	inv.RequirementSetID = reqSet.String
	inv.CurrentRunID = curRun.String
	inv.PreviewChangesetID = prevCS.String
	inv.PreviewPatchsetID = prevPS.String
	return inv, nil
}

func (s *WorkflowV2Store) GetInvocation(ctx context.Context, invocationID string) (storage.WorkflowInvocationRecord, error) {
	return scanWorkflowInvocation(s.db.QueryRowContext(ctx, `
		select `+workflowInvocationSelectCols+`
		from workflow_invocations where id = $1
	`, invocationID))
}

func (s *WorkflowV2Store) GetInvocationsByIDs(ctx context.Context, invocationIDs []string) (map[string]storage.WorkflowInvocationRecord, error) {
	ids := dedupeNonEmptyStrings(invocationIDs)
	out := make(map[string]storage.WorkflowInvocationRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select `+workflowInvocationSelectCols+`
			from workflow_invocations
			where id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			inv, err := scanWorkflowInvocation(rows)
			if err != nil {
				return err
			}
			out[inv.ID] = inv
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *WorkflowV2Store) UpdateInvocationStatus(ctx context.Context, invocationID, status string) error {
	_, err := s.db.ExecContext(ctx, `update workflow_invocations set status = $2, updated_at = now() where id = $1`, invocationID, status)
	return err
}

// ---- Idempotency Keys ----

func (s *WorkflowV2Store) GetIdempotencyKey(ctx context.Context, accountID, scope, key string) (string, bool, error) {
	var runID string
	err := s.db.QueryRowContext(ctx, `
		select result_run_id from workflow_idempotency_keys
		where account_id = $1 and scope = $2 and idempotency_key = $3 and expires_at > now()
	`, accountID, scope, key).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return runID, true, nil
}

func (s *WorkflowV2Store) PutIdempotencyKey(ctx context.Context, accountID, scope, key, resultRunID string, ttl time.Duration) (string, bool, error) {
	exp := time.Now().UTC().Add(ttl)
	_, _ = s.db.ExecContext(ctx, `
		delete from workflow_idempotency_keys
		where account_id = $1 and scope = $2 and idempotency_key = $3 and expires_at <= now()
	`, accountID, scope, key)
	_, err := s.db.ExecContext(ctx, `
		insert into workflow_idempotency_keys(account_id, scope, idempotency_key, result_run_id, created_at, expires_at)
		values ($1, $2, $3, $4, now(), $5)
	`, accountID, scope, key, resultRunID, exp)
	if err == nil {
		return resultRunID, true, nil
	}
	if !s.isUniqueViolation(err) {
		return "", false, err
	}
	existing, found, qerr := s.GetIdempotencyKey(ctx, accountID, scope, key)
	if qerr != nil {
		return "", false, qerr
	}
	if !found {
		return resultRunID, false, nil
	}
	return existing, false, nil
}

// ---- Runs, Queries, Logs, Outputs, State ----

const workflowRunSelectCols = `
	id, account_id, workflow_id, invocation_id, parent_run_id, parent_scope_id, root_run_id,
	scope_key, step_key, step_index, is_root, attempt, execution_epoch, rerun_of, superseded_by_run_id,
	folder, action, event_id, event_kind, changeset_id, patchset_id, subject_id, commit_id, target_ref,
	definition_commit_id, config_file, template_id, template_commit_id, triggered_by, triggered_by_kind,
	inputs_json, state_json, callback_token_hash, phase, waiting_reason, conclusion, reason,
	error_message, response_status, queue_reason, execution_target, trust_class, assigned_runner_id,
	target_slice_id, target_slice_handle, target_slice_version, checkout_prefixes_json,
	checkout_scope_hash, authority_digest, pinned_commit_id, next_attempt_at, deadline, exit_code,
	details_url, metrics_json, log_object_key, log_archived_seq, min_retained_seq,
	created_at, started_at, finished_at, updated_at`

func scanWorkflowRun(row scanner) (storage.WorkflowRunRecord, error) {
	var r storage.WorkflowRunRecord
	var parentRun, stepKey, rerunOf, supBy, csID, psID, subjID sql.NullString
	var inputsJSON, stateJSON, cbHash, errMsg, queueReason, checkoutPrefixes sql.NullString
	var runnerID, targetSlice, scopeHash, authDigest, detailsURL, metricsJSON, logKey sql.NullString
	var sliceVer, exitCode sql.NullInt64
	var nextAttempt, deadline, startedAt, finishedAt sql.NullTime
	err := row.Scan(
		&r.ID, &r.AccountID, &r.WorkflowID, &r.InvocationID, &parentRun, &r.ParentScopeID, &r.RootRunID,
		&r.ScopeKey, &stepKey, &r.StepIndex, &r.IsRoot, &r.Attempt, &r.ExecutionEpoch, &rerunOf, &supBy,
		&r.Folder, &r.Action, &r.EventID, &r.EventKind, &csID, &psID, &subjID, &r.CommitID, &r.TargetRef,
		&r.DefinitionCommitID, &r.ConfigFile, &r.TemplateID, &r.TemplateCommitID, &r.TriggeredBy, &r.TriggeredByKind,
		&inputsJSON, &stateJSON, &cbHash, &r.Phase, &r.WaitingReason, &r.Conclusion, &r.Reason,
		&errMsg, &r.ResponseStatus, &queueReason, &r.ExecutionTarget, &r.TrustClass, &runnerID,
		&targetSlice, &r.TargetSliceHandle, &sliceVer, &checkoutPrefixes,
		&scopeHash, &authDigest, &r.PinnedCommitID, &nextAttempt, &deadline, &exitCode,
		&detailsURL, &metricsJSON, &logKey, &r.LogArchivedSeq, &r.MinRetainedSeq,
		&r.CreatedAt, &startedAt, &finishedAt, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.WorkflowRunRecord{}, storage.ErrNotFound
	}
	if err != nil {
		return storage.WorkflowRunRecord{}, err
	}
	r.ParentRunID = parentRun.String
	r.StepKey = stepKey.String
	r.RerunOf = rerunOf.String
	r.SupersededByRunID = supBy.String
	r.ChangesetID = csID.String
	r.PatchsetID = psID.String
	r.SubjectID = subjID.String
	r.InputsJSON = inputsJSON.String
	r.StateJSON = stateJSON.String
	r.CallbackTokenHash = cbHash.String
	r.ErrorMessage = errMsg.String
	r.QueueReason = queueReason.String
	r.AssignedRunnerID = runnerID.String
	r.TargetSliceID = targetSlice.String
	r.TargetSliceVersion = sliceVer.Int64
	r.CheckoutPrefixesJSON = checkoutPrefixes.String
	r.CheckoutScopeHash = scopeHash.String
	r.AuthorityDigest = authDigest.String
	r.DetailsURL = detailsURL.String
	r.MetricsJSON = metricsJSON.String
	r.LogObjectKey = logKey.String
	if nextAttempt.Valid {
		t := nextAttempt.Time.UTC()
		r.NextAttemptAt = &t
	}
	if deadline.Valid {
		t := deadline.Time.UTC()
		r.Deadline = &t
	}
	if exitCode.Valid {
		v := int(exitCode.Int64)
		r.ExitCode = &v
	}
	if startedAt.Valid {
		t := startedAt.Time.UTC()
		r.StartedAt = &t
	}
	if finishedAt.Valid {
		t := finishedAt.Time.UTC()
		r.FinishedAt = &t
	}
	return r, nil
}

func (s *WorkflowV2Store) GetRun(ctx context.Context, runID string) (storage.WorkflowRunRecord, error) {
	return scanWorkflowRun(s.db.QueryRowContext(ctx, `select `+workflowRunSelectCols+` from workflow_runs where id = $1`, runID))
}

func (s *WorkflowV2Store) ListRuns(ctx context.Context, filter storage.WorkflowRunFilter) ([]storage.WorkflowRunRecord, string, error) {
	var where []string
	var args []any
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if filter.AccountID != "" {
		where = append(where, "account_id = "+addArg(filter.AccountID))
	}
	if filter.WorkflowID != "" {
		where = append(where, "workflow_id = "+addArg(filter.WorkflowID))
	}
	if filter.ChangesetID != "" {
		where = append(where, "changeset_id = "+addArg(filter.ChangesetID))
	}
	if filter.PatchsetID != "" {
		where = append(where, "patchset_id = "+addArg(filter.PatchsetID))
	}
	if filter.SubjectID != "" {
		where = append(where, "subject_id = "+addArg(filter.SubjectID))
	}
	if filter.ParentRunID != "" {
		where = append(where, "parent_run_id = "+addArg(filter.ParentRunID))
	} else if !filter.IncludeSteps {
		where = append(where, "is_root = true")
	}
	if filter.Folder != "" {
		where = append(where, "folder = "+addArg(filter.Folder))
	}
	if filter.EventKind != "" {
		where = append(where, "event_kind = "+addArg(filter.EventKind))
	}
	if filter.Phase != "" {
		where = append(where, "phase = "+addArg(filter.Phase))
	}
	if filter.Conclusion != "" {
		where = append(where, "conclusion = "+addArg(filter.Conclusion))
	}
	if filter.Cursor != "" {
		var curTime time.Time
		if err := s.db.QueryRowContext(ctx, `select created_at from workflow_runs where id = $1`, filter.Cursor).Scan(&curTime); err == nil {
			tArg := addArg(curTime.UTC())
			idArg := addArg(filter.Cursor)
			where = append(where, "(created_at < "+tArg+" or (created_at = "+tArg+" and id < "+idArg+"))")
		}
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `select ` + workflowRunSelectCols + ` from workflow_runs`
	if len(where) > 0 {
		q += " where " + strings.Join(where, " and ")
	}
	q += " order by created_at desc, id desc limit " + addArg(limit+1)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []storage.WorkflowRunRecord
	for rows.Next() {
		r, err := scanWorkflowRun(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		nextCursor = out[limit-1].ID
	}
	return out, nextCursor, nil
}

func (s *WorkflowV2Store) ListChildRuns(ctx context.Context, parentRunID string) ([]storage.WorkflowRunRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		select `+workflowRunSelectCols+`
		from workflow_runs
		where parent_run_id = $1
		order by step_index asc, attempt asc
	`, parentRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowRunRecord
	for rows.Next() {
		r, err := scanWorkflowRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) ListChildRunsByParentIDs(ctx context.Context, parentRunIDs []string) (map[string][]storage.WorkflowRunRecord, error) {
	ids := dedupeNonEmptyStrings(parentRunIDs)
	out := make(map[string][]storage.WorkflowRunRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select `+workflowRunSelectCols+`
			from workflow_runs
			where parent_run_id in (`+inSQL+`)
			order by parent_run_id asc, step_index asc, attempt asc
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanWorkflowRun(rows)
			if err != nil {
				return err
			}
			out[r.ParentRunID] = append(out[r.ParentRunID], r)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *WorkflowV2Store) ListRunnerRunsSince(ctx context.Context, runnerIDs []string, since time.Time, limit int) ([]storage.WorkflowRunRecord, error) {
	ids := dedupeNonEmptyStrings(runnerIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 500
	}
	inSQL, inArgs := inClauseStrings(1, ids)
	args := append(inArgs, since.UTC(), limit)
	rows, err := s.db.QueryContext(ctx, `
		select `+workflowRunSelectCols+`
		from workflow_runs
		where assigned_runner_id in (`+inSQL+`)
		  and (
			(phase in ('queued', 'running') and superseded_by_run_id is null)
			or (phase not in ('queued', 'running') and created_at >= $`+fmt.Sprintf("%d", len(ids)+1)+`)
		  )
		order by created_at desc, id desc
		limit $`+fmt.Sprintf("%d", len(ids)+2), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowRunRecord
	for rows.Next() {
		r, err := scanWorkflowRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) ListClaimableRunnerRuns(ctx context.Context, limit int) ([]storage.WorkflowRunRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		select `+workflowRunSelectCols+`
		from workflow_runs
		where execution_target = 'runner'
		  and phase = 'queued'
		  and superseded_by_run_id is null
		  and (next_attempt_at is null or next_attempt_at <= now())
		order by created_at asc, id asc
		limit $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowRunRecord
	for rows.Next() {
		r, err := scanWorkflowRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) CountEligibleQueuedRuns(ctx context.Context, runnerID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		select count(*)
		from workflow_runs
		where execution_target = 'runner'
		  and phase = 'queued'
		  and superseded_by_run_id is null
		  and (next_attempt_at is null or next_attempt_at <= now())
		  and (assigned_runner_id is null or assigned_runner_id = $1)
	`, runnerID).Scan(&n)
	return n, err
}

func (s *WorkflowV2Store) ListHostedDispatchableRuns(ctx context.Context, limit int) ([]storage.WorkflowRunRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		select `+workflowRunSelectCols+`
		from workflow_runs
		where execution_target = 'hosted'
		  and phase = 'queued'
		  and superseded_by_run_id is null
		  and (next_attempt_at is null or next_attempt_at <= now())
		order by created_at asc, id asc
		limit $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowRunRecord
	for rows.Next() {
		r, err := scanWorkflowRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) RenewLease(ctx context.Context, runID string, epoch int, leaseTTL time.Duration) error {
	res, err := s.db.ExecContext(ctx, `
		update workflow_execution_leases
		set lease_expires_at = $1, updated_at = now()
		where run_id = $2 and execution_epoch = $3 and lease_state = 'active'
	`, time.Now().UTC().Add(leaseTTL), runID, epoch)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return storage.ErrStaleEpoch
	}
	return nil
}

func (s *WorkflowV2Store) ListActiveRunnerLeases(ctx context.Context, runnerID, sessionID string) ([]storage.WorkflowLeaseRecord, error) {
	runnerID = strings.TrimSpace(runnerID)
	if runnerID == "" {
		return nil, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	var (
		rows *sql.Rows
		err  error
	)
	if sessionID != "" {
		rows, err = s.db.QueryContext(ctx, `
			select l.run_id, l.execution_epoch, l.lease_id, coalesce(l.runner_id, ''), coalesce(l.runner_session_id, ''),
			       l.dispatch_state, l.dispatch_expires_at, l.lease_state, l.lease_expires_at, l.updated_at
			from workflow_execution_leases l
			join workflow_runs r on r.id = l.run_id and r.execution_epoch = l.execution_epoch
			where l.lease_state = 'active'
			  and l.runner_id = $1
			  and l.runner_session_id = $2
			  and r.phase in ('running', 'waiting')
			order by l.lease_expires_at asc
		`, runnerID, sessionID)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			select l.run_id, l.execution_epoch, l.lease_id, coalesce(l.runner_id, ''), coalesce(l.runner_session_id, ''),
			       l.dispatch_state, l.dispatch_expires_at, l.lease_state, l.lease_expires_at, l.updated_at
			from workflow_execution_leases l
			join workflow_runs r on r.id = l.run_id and r.execution_epoch = l.execution_epoch
			where l.lease_state = 'active'
			  and l.runner_id = $1
			  and r.phase in ('running', 'waiting')
			order by l.lease_expires_at asc
		`, runnerID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanWorkflowLeases(rows)
}

func (s *WorkflowV2Store) ListExpiredLeases(ctx context.Context, now time.Time, limit int) ([]storage.WorkflowLeaseRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		select run_id, execution_epoch, lease_id, coalesce(runner_id, ''), coalesce(runner_session_id, ''),
		       dispatch_state, dispatch_expires_at, lease_state, lease_expires_at, updated_at
		from workflow_execution_leases
		where lease_state = 'active' and lease_expires_at <= $1
		order by lease_expires_at asc
		limit $2
	`, now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanWorkflowLeases(rows)
}

func (s *WorkflowV2Store) ListExpiredDispatches(ctx context.Context, now time.Time, limit int) ([]storage.WorkflowLeaseRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		select run_id, execution_epoch, lease_id, coalesce(runner_id, ''), coalesce(runner_session_id, ''),
		       dispatch_state, dispatch_expires_at, lease_state, lease_expires_at, updated_at
		from workflow_execution_leases
		where lease_state = 'active' and dispatch_state in ('claimed', 'dispatched')
		  and dispatch_expires_at is not null and dispatch_expires_at <= $1
		order by dispatch_expires_at asc
		limit $2
	`, now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanWorkflowLeases(rows)
}

func scanWorkflowLeases(rows *sql.Rows) ([]storage.WorkflowLeaseRecord, error) {
	var out []storage.WorkflowLeaseRecord
	for rows.Next() {
		var l storage.WorkflowLeaseRecord
		var dispExp sql.NullTime
		if err := rows.Scan(&l.RunID, &l.ExecutionEpoch, &l.LeaseID, &l.RunnerID, &l.RunnerSessionID, &l.DispatchState, &dispExp, &l.LeaseState, &l.LeaseExpiresAt, &l.UpdatedAt); err != nil {
			return nil, err
		}
		if dispExp.Valid {
			t := dispExp.Time.UTC()
			l.DispatchExpiresAt = &t
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) ListExpiredRunDeadlines(ctx context.Context, now time.Time, limit int) ([]storage.WorkflowRunRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		select `+workflowRunSelectCols+`
		from workflow_runs
		where phase in ('queued', 'running', 'waiting')
		  and deadline is not null and deadline <= $1
		order by deadline asc
		limit $2
	`, now.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowRunRecord
	for rows.Next() {
		r, err := scanWorkflowRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) ExpireStaleLease(ctx context.Context, runID string, epoch int, reason string) (bool, error) {
	return s.expireLeaseTx(ctx, runID, epoch, reason, time.Time{})
}

func (s *WorkflowV2Store) ExpireLeaseIfStale(ctx context.Context, runID string, epoch int, reason string, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return s.expireLeaseTx(ctx, runID, epoch, reason, now.UTC())
}

func (s *WorkflowV2Store) expireLeaseTx(ctx context.Context, runID string, epoch int, reason string, checkNow time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	// Transactionally lock and revalidate the lease row before expiring the run,
	// preventing races where a concurrent RenewLease or AckDispatch arrived
	// after ListExpiredLeases / ListExpiredDispatches sampled the table.
	var (
		leaseState    string
		dispatchState string
		dispExp       sql.NullTime
		leaseExp      time.Time
	)
	leaseErr := tx.QueryRowContext(ctx, `
		select lease_state, dispatch_state, dispatch_expires_at, lease_expires_at
		from workflow_execution_leases
		where run_id = $1 and execution_epoch = $2
		for update
	`, runID, epoch).Scan(&leaseState, &dispatchState, &dispExp, &leaseExp)
	if leaseErr != nil {
		if errors.Is(leaseErr, sql.ErrNoRows) {
			if !checkNow.IsZero() {
				return false, nil
			}
		} else {
			return false, leaseErr
		}
	} else {
		if leaseState != "active" {
			return false, nil
		}
		if !checkNow.IsZero() {
			switch reason {
			case "lease_expired":
				if leaseExp.UTC().After(checkNow) {
					return false, nil
				}
			case "dispatch_timeout":
				if (dispatchState != "claimed" && dispatchState != "dispatched") ||
					!dispExp.Valid || dispExp.Time.UTC().After(checkNow) {
					return false, nil
				}
			}
		}
	}

	conclusion := "timed_out"
	if reason == "lease_expired" || reason == "dispatch_timeout" {
		conclusion = "infra_error"
	}
	res, err := tx.ExecContext(ctx, `
		update workflow_runs
		set phase = 'completed', waiting_reason = 'none', conclusion = $1, reason = $2, finished_at = now(), updated_at = now()
		where id = $3 and execution_epoch = $4 and phase in ('running', 'waiting')
	`, conclusion, reason, runID, epoch)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	_, _ = tx.ExecContext(ctx, `
		update workflow_execution_leases set lease_state = 'expired', updated_at = now()
		where run_id = $1 and execution_epoch = $2 and lease_state = 'active'
	`, runID, epoch)
	return true, tx.Commit()
}

func (s *WorkflowV2Store) SetRunDeadline(ctx context.Context, runID string, epoch int, deadline *time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyActiveRunAccessTx(ctx, tx, runID, epoch); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		update workflow_runs
		set deadline = $1, updated_at = now()
		where id = $2 and execution_epoch = $3
	`, nullTimePtr(deadline), runID, epoch); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *WorkflowV2Store) SetRunWaitingForSteps(ctx context.Context, runID string, epoch int, deadline *time.Time) error {
	res, err := s.db.ExecContext(ctx, `
		update workflow_runs
		set phase = 'waiting', waiting_reason = 'steps', deadline = $1, updated_at = now()
		where id = $2 and execution_epoch = $3
	`, nullTimePtr(deadline), runID, epoch)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return storage.ErrStaleEpoch
	}
	return nil
}

func (s *WorkflowV2Store) SetRunCallbackTokenHash(ctx context.Context, runID string, epoch int, tokenHash string) error {
	res, err := s.db.ExecContext(ctx, `
		update workflow_runs set callback_token_hash = $1, updated_at = now()
		where id = $2 and execution_epoch = $3
	`, nullStr(tokenHash), runID, epoch)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return storage.ErrStaleEpoch
	}
	return nil
}

func (s *WorkflowV2Store) StartCallbackWithToken(ctx context.Context, runID, callbackTokenHash, leaseID string, pendingSeq int64, leaseTTL time.Duration) (storage.WorkflowRunRecord, storage.WorkflowLeaseRecord, error) {
	tx, err := s.beginWatermarkTx(ctx)
	if err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.claimPendingSeqTx(ctx, tx, pendingSeq); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	var curEpoch int
	var invID, phase, waitReason string
	var parentRun, targetSlice, scopeHash, authDigest, supBy, storedHash sql.NullString
	var targetSliceVer sql.NullInt64
	var deadline sql.NullTime
	var isRoot bool
	if err := tx.QueryRowContext(ctx, `
		select invocation_id, phase, waiting_reason, execution_epoch, is_root, parent_run_id, superseded_by_run_id,
		       deadline, target_slice_id, target_slice_version, checkout_scope_hash, authority_digest, callback_token_hash
		from workflow_runs where id = $1 for update
	`, runID).Scan(&invID, &phase, &waitReason, &curEpoch, &isRoot, &parentRun, &supBy, &deadline, &targetSlice, &targetSliceVer, &scopeHash, &authDigest, &storedHash); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if phase != "waiting" || waitReason != "external_callback" || supBy.Valid {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrStaleEpoch
	}
	if deadline.Valid && !deadline.Time.After(time.Now().UTC()) {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrStaleEpoch
	}
	if storedHash.Valid && storedHash.String != "" && storedHash.String != callbackTokenHash {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrUnauthorized
	}
	if err := verifyActiveAttemptTx(ctx, tx, invID, runID, isRoot, parentRun); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if err := verifyActiveGrantTx(ctx, tx, runID, targetSlice, targetSliceVer, scopeHash, authDigest); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	var leaseState string
	if err := tx.QueryRowContext(ctx, `select lease_state from workflow_execution_leases where run_id = $1 for update`, runID).Scan(&leaseState); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if leaseState != "released" {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, storage.ErrStaleEpoch
	}
	newEpoch := curEpoch + 1
	leaseExp := time.Now().UTC().Add(leaseTTL)
	if _, err := tx.ExecContext(ctx, `
		update workflow_runs set phase = 'running', waiting_reason = 'none', execution_epoch = $1, callback_token_hash = null, updated_at = now()
		where id = $2 and execution_epoch = $3
	`, newEpoch, runID, curEpoch); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		update workflow_execution_leases set execution_epoch = $1, lease_id = $2, lease_state = 'active', lease_expires_at = $3, updated_at = now()
		where run_id = $4
	`, newEpoch, leaseID, leaseExp, runID); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return storage.WorkflowRunRecord{}, storage.WorkflowLeaseRecord{}, err
	}
	leaseRec := storage.WorkflowLeaseRecord{RunID: runID, ExecutionEpoch: newEpoch, LeaseID: leaseID, LeaseState: "active", LeaseExpiresAt: leaseExp}
	if fullRun, gerr := s.GetRun(ctx, runID); gerr == nil {
		return fullRun, leaseRec, nil
	}
	return storage.WorkflowRunRecord{ID: runID, InvocationID: invID, Phase: "running", ExecutionEpoch: newEpoch}, leaseRec, nil
}

func (s *WorkflowV2Store) CancelOpenRunsForChangesetBeforePatchset(ctx context.Context, changesetID, currentPatchsetID string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
		select id from workflow_runs
		where changeset_id = $1 and patchset_id is not null and patchset_id <> $2
		  and phase in ('queued', 'running', 'waiting')
		for update
	`, changesetID, currentPatchsetID)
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
		_, _ = tx.ExecContext(ctx, `update workflow_execution_leases set lease_state = 'revoked', updated_at = now() where run_id = $1`, id)
		if _, err := tx.ExecContext(ctx, `
			update workflow_runs set phase = 'completed', waiting_reason = 'none', conclusion = 'canceled', reason = 'patchset_superseded', callback_token_hash = null, finished_at = now(), updated_at = now()
			where id = $1 and phase in ('queued', 'running', 'waiting')
		`, id); err != nil {
			return nil, err
		}
	}
	return ids, tx.Commit()
}

func (s *WorkflowV2Store) SetRunFailureDetails(ctx context.Context, runID string, epoch int, errMsg string, responseStatus int, metricsJSON string) error {
	sets := []string{"updated_at = now()"}
	args := []any{runID}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if errMsg != "" {
		sets = append(sets, "error_message = "+addArg(errMsg))
	}
	if responseStatus != 0 {
		sets = append(sets, "response_status = "+addArg(responseStatus))
	}
	if metricsJSON != "" && metricsJSON != "{}" {
		sets = append(sets, "metrics_json = "+addArg(metricsJSON))
	}
	where := "where id = $1"
	if epoch != 0 {
		where += " and execution_epoch = " + addArg(epoch)
	}
	_, err := s.db.ExecContext(ctx, `update workflow_runs set `+strings.Join(sets, ", ")+` `+where, args...)
	return err
}

func (s *WorkflowV2Store) SetRunQueueReason(ctx context.Context, runID, queueReason string) error {
	_, err := s.db.ExecContext(ctx, `update workflow_runs set queue_reason = $2, updated_at = now() where id = $1`, runID, queueReason)
	return err
}

func (s *WorkflowV2Store) SetRunDetailsURL(ctx context.Context, runID string, epoch int, detailsURL string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyActiveRunAccessTx(ctx, tx, runID, epoch); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `update workflow_runs set details_url = $2, updated_at = now() where id = $1`, runID, detailsURL); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *WorkflowV2Store) GetRunState(ctx context.Context, runID string, epoch int) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyActiveRunAccessTx(ctx, tx, runID, epoch); err != nil {
		return "", err
	}
	var state sql.NullString
	err = tx.QueryRowContext(ctx, `select state_json from workflow_runs where id = $1`, runID).Scan(&state)
	return state.String, err
}

func (s *WorkflowV2Store) SetRunState(ctx context.Context, runID string, epoch int, stateJSON string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyActiveRunAccessTx(ctx, tx, runID, epoch); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `update workflow_runs set state_json = $2, updated_at = now() where id = $1`, runID, stateJSON); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *WorkflowV2Store) SetRunOutput(ctx context.Context, runID string, epoch int, key, value string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyActiveRunAccessTx(ctx, tx, runID, epoch); err != nil {
		return err
	}
	q := s.dialect.UpsertDoUpdateSQL(
		"workflow_run_outputs",
		[]string{"run_id", "output_key", "output_value"},
		[]string{"run_id", "output_key"},
		[]string{"output_value"},
		1,
	)
	if _, err := tx.ExecContext(ctx, q, runID, key, value); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *WorkflowV2Store) ListRunOutputs(ctx context.Context, runID string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `select output_key, output_value from workflow_run_outputs where run_id = $1`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) ListRunOutputsByRunIDs(ctx context.Context, runIDs []string) (map[string]map[string]string, error) {
	ids := dedupeNonEmptyStrings(runIDs)
	out := make(map[string]map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select run_id, output_key, output_value
			from workflow_run_outputs
			where run_id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var runID, k, v string
			if err := rows.Scan(&runID, &k, &v); err != nil {
				return err
			}
			if out[runID] == nil {
				out[runID] = map[string]string{}
			}
			out[runID][k] = v
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *WorkflowV2Store) AppendRunLog(ctx context.Context, runID string, epoch int, seq int64, stream, chunk string) (bool, int64, error) {
	if stream == "" {
		stream = "stdout"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyActiveRunAccessTx(ctx, tx, runID, epoch); err != nil {
		return false, 0, err
	}
	if seq <= 0 {
		var maxSeq int64
		if err := tx.QueryRowContext(ctx, `select coalesce(max(seq), 0) from workflow_run_logs where run_id = $1`, runID).Scan(&maxSeq); err != nil {
			return false, 0, err
		}
		var archivedSeq int64
		_ = tx.QueryRowContext(ctx, `select log_archived_seq from workflow_runs where id = $1`, runID).Scan(&archivedSeq)
		if archivedSeq > maxSeq {
			maxSeq = archivedSeq
		}
		seq = maxSeq + 1
	}
	q := s.dialect.UpsertDoNothingSQL(
		"workflow_run_logs",
		[]string{"run_id", "seq", "execution_epoch", "stream", "chunk"},
		[]string{"run_id", "seq"},
		1,
	)
	res, err := tx.ExecContext(ctx, q, runID, seq, epoch, stream, chunk)
	if err != nil {
		return false, 0, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, 0, err
	}
	return n > 0, seq, nil
}

func (s *WorkflowV2Store) ListRunLogs(ctx context.Context, runID string, afterSeq int64, limit int) ([]storage.WorkflowRunLogRecord, int64, int64, bool, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	var logKey sql.NullString
	var minRetained, archivedSeq int64
	if err := s.db.QueryRowContext(ctx, `
		select log_object_key, min_retained_seq, log_archived_seq
		from workflow_runs where id = $1
	`, runID).Scan(&logKey, &minRetained, &archivedSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, 0, false, storage.ErrNotFound
		}
		return nil, 0, 0, false, err
	}

	var out []storage.WorkflowRunLogRecord
	if s.objects != nil && logKey.Valid && logKey.String != "" && afterSeq < archivedSeq {
		entries, err := storage.ReadArchivedLogs(ctx, s.objects, logKey.String)
		if err != nil {
			return nil, minRetained, archivedSeq, false, err
		}
		for _, e := range entries {
			if e.Seq <= afterSeq {
				continue
			}
			out = append(out, storage.WorkflowRunLogRecord{
				RunID: runID, Seq: e.Seq, ExecutionEpoch: 1, Stream: e.Stream, Chunk: e.Chunk, CreatedAt: e.CreatedAt,
			})
			if len(out) > limit {
				return out[:limit], minRetained, archivedSeq, true, nil
			}
		}
	}

	sqlAfter := afterSeq
	if archivedSeq > sqlAfter {
		sqlAfter = archivedSeq
	}
	remaining := limit + 1 - len(out)
	if remaining > 0 {
		rows, err := s.db.QueryContext(ctx, `
			select run_id, seq, execution_epoch, stream, chunk, created_at
			from workflow_run_logs
			where run_id = $1 and seq > $2
			order by seq asc
			limit $3
		`, runID, sqlAfter, remaining)
		if err != nil {
			return nil, minRetained, archivedSeq, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var l storage.WorkflowRunLogRecord
			if err := rows.Scan(&l.RunID, &l.Seq, &l.ExecutionEpoch, &l.Stream, &l.Chunk, &l.CreatedAt); err != nil {
				return nil, minRetained, archivedSeq, false, err
			}
			out = append(out, l)
		}
		if err := rows.Err(); err != nil {
			return nil, minRetained, archivedSeq, false, err
		}
	}
	hasMore := false
	if len(out) > limit {
		out = out[:limit]
		hasMore = true
	}
	return out, minRetained, archivedSeq, hasMore, nil
}

// ---- Artifacts & Caches ----

func (s *WorkflowV2Store) StageArtifact(ctx context.Context, art storage.WorkflowArtifactRecord, epoch int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyActiveRunAccessTx(ctx, tx, art.RunID, epoch); err != nil {
		return err
	}
	q := s.dialect.UpsertDoUpdateSQL(
		"workflow_run_artifacts",
		[]string{"id", "account_id", "run_id", "root_run_id", "attempt", "folder", "name", "sha256", "size_bytes", "confidential", "state", "expires_at"},
		[]string{"run_id", "attempt", "name"},
		[]string{"sha256", "size_bytes", "confidential", "state", "expires_at"},
		1,
	)
	if _, err := tx.ExecContext(ctx, q,
		art.ID, art.AccountID, art.RunID, art.RootRunID, art.Attempt, art.Folder, art.Name,
		art.SHA256, art.SizeBytes, art.Confidential, "staged", art.ExpiresAt.UTC(),
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *WorkflowV2Store) ListRunArtifacts(ctx context.Context, runID string, attempt int, promotedOnly bool) ([]storage.WorkflowArtifactRecord, error) {
	where := []string{"run_id = $1"}
	args := []any{runID}
	if attempt > 0 {
		args = append(args, attempt)
		where = append(where, fmt.Sprintf("attempt = $%d", len(args)))
	}
	if promotedOnly {
		where = append(where, "state = 'promoted'")
	}
	rows, err := s.db.QueryContext(ctx, `
		select id, account_id, run_id, root_run_id, attempt, folder, name, sha256, size_bytes, confidential, state, created_at, expires_at
		from workflow_run_artifacts
		where `+strings.Join(where, " and ")+`
		order by name asc
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.WorkflowArtifactRecord
	for rows.Next() {
		var a storage.WorkflowArtifactRecord
		if err := rows.Scan(&a.ID, &a.AccountID, &a.RunID, &a.RootRunID, &a.Attempt, &a.Folder, &a.Name, &a.SHA256, &a.SizeBytes, &a.Confidential, &a.State, &a.CreatedAt, &a.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) GetRunArtifact(ctx context.Context, runID string, attempt int, name string) (storage.WorkflowArtifactRecord, error) {
	var a storage.WorkflowArtifactRecord
	err := s.db.QueryRowContext(ctx, `
		select id, account_id, run_id, root_run_id, attempt, folder, name, sha256, size_bytes, confidential, state, created_at, expires_at
		from workflow_run_artifacts
		where run_id = $1 and attempt = $2 and name = $3
	`, runID, attempt, name).Scan(&a.ID, &a.AccountID, &a.RunID, &a.RootRunID, &a.Attempt, &a.Folder, &a.Name, &a.SHA256, &a.SizeBytes, &a.Confidential, &a.State, &a.CreatedAt, &a.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.WorkflowArtifactRecord{}, storage.ErrNotFound
	}
	return a, err
}

func (s *WorkflowV2Store) GetWorkflowCache(ctx context.Context, accountID, folder, cacheKey, runtimeArch string) (storage.WorkflowCacheRecord, error) {
	if runtimeArch == "" {
		runtimeArch = "linux/amd64"
	}
	var c storage.WorkflowCacheRecord
	err := s.db.QueryRowContext(ctx, `
		select account_id, folder, cache_key, runtime_arch, sha256, size_bytes, confidential, share_with_untrusted_read, updated_at, expires_at
		from workflow_caches
		where account_id = $1 and folder = $2 and cache_key = $3 and runtime_arch = $4 and expires_at > now()
	`, accountID, folder, cacheKey, runtimeArch).Scan(
		&c.AccountID, &c.Folder, &c.CacheKey, &c.RuntimeArch, &c.SHA256, &c.SizeBytes,
		&c.Confidential, &c.ShareWithUntrustedRead, &c.UpdatedAt, &c.ExpiresAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.WorkflowCacheRecord{}, storage.ErrNotFound
	}
	return c, err
}

func (s *WorkflowV2Store) UpsertWorkflowCache(ctx context.Context, c storage.WorkflowCacheRecord) error {
	if c.RuntimeArch == "" {
		c.RuntimeArch = "linux/amd64"
	}
	q := s.dialect.UpsertDoUpdateSQL(
		"workflow_caches",
		[]string{"account_id", "folder", "cache_key", "runtime_arch", "sha256", "size_bytes", "confidential", "share_with_untrusted_read", "expires_at"},
		[]string{"account_id", "folder", "cache_key", "runtime_arch"},
		[]string{"sha256", "size_bytes", "confidential", "share_with_untrusted_read", "expires_at"},
		1,
	)
	_, err := s.db.ExecContext(ctx, q,
		c.AccountID, c.Folder, c.CacheKey, c.RuntimeArch, c.SHA256, c.SizeBytes,
		c.Confidential, c.ShareWithUntrustedRead, c.ExpiresAt.UTC(),
	)
	return err
}

// ---- Validation Subjects, Evidence, Verdicts & Trust Allowances ----

func scanValidationSubject(row scanner) (storage.ValidationSubjectRecord, error) {
	var subj storage.ValidationSubjectRecord
	var csID, psID, batchID, ordHash, ordJSON, reqSet sql.NullString
	var batchGen sql.NullInt64
	err := row.Scan(
		&subj.ID, &subj.AccountID, &subj.SliceID, &subj.SubjectKind, &subj.SubjectKey,
		&csID, &psID, &batchID, &batchGen, &ordHash, &ordJSON,
		&subj.BaseCommitID, &subj.ResultTreeID, &subj.ActiveGeneration, &reqSet, &subj.Status,
		&subj.CreatedAt, &subj.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.ValidationSubjectRecord{}, storage.ErrNotFound
	}
	subj.ChangesetID = csID.String
	subj.PatchsetID = psID.String
	subj.BatchID = batchID.String
	subj.BatchGeneration = batchGen.Int64
	subj.OrderedPatchsetsHash = ordHash.String
	subj.OrderedPatchsetsJSON = ordJSON.String
	subj.ActiveRequirementSetID = reqSet.String
	return subj, err
}

const validationSubjectCols = `id, account_id, slice_id, subject_kind, subject_key, changeset_id, patchset_id,
	batch_id, batch_generation, ordered_patchsets_hash, ordered_patchsets_json,
	base_commit_id, result_tree_id, active_generation, active_requirement_set_id, status, created_at, updated_at`

func (s *WorkflowV2Store) GetValidationSubject(ctx context.Context, subjectID string) (storage.ValidationSubjectRecord, error) {
	return scanValidationSubject(s.db.QueryRowContext(ctx, `select `+validationSubjectCols+` from validation_subjects where id = $1`, subjectID))
}

func (s *WorkflowV2Store) GetValidationSubjectByPatchset(ctx context.Context, changesetID, patchsetID string) (storage.ValidationSubjectRecord, error) {
	return scanValidationSubject(s.db.QueryRowContext(ctx, `
		select `+validationSubjectCols+`
		from validation_subjects
		where changeset_id = $1 and patchset_id = $2 and subject_kind = 'patchset'
		limit 1
	`, changesetID, patchsetID))
}

func (s *WorkflowV2Store) SupersedeValidationSubjectsForChangeset(ctx context.Context, changesetID, activePatchsetID string) error {
	_, err := s.db.ExecContext(ctx, `
		update validation_subjects set status = 'superseded', updated_at = now()
		where changeset_id = $1 and patchset_id is not null and patchset_id <> $2 and status = 'active'
	`, changesetID, activePatchsetID)
	return err
}

func (s *WorkflowV2Store) GetRequirementSet(ctx context.Context, requirementSetID string) (storage.CheckRequirementSetRecord, []storage.CheckRequirementRecord, error) {
	var set storage.CheckRequirementSetRecord
	var errMsg sql.NullString
	err := s.db.QueryRowContext(ctx, `
		select id, subject_id, policy_commit_id, policy_digest, evaluation_generation, evaluation_status, error_message, created_at
		from check_requirement_sets where id = $1
	`, requirementSetID).Scan(&set.ID, &set.SubjectID, &set.PolicyCommitID, &set.PolicyDigest, &set.EvaluationGeneration, &set.EvaluationStatus, &errMsg, &set.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.CheckRequirementSetRecord{}, nil, storage.ErrNotFound
	}
	if err != nil {
		return storage.CheckRequirementSetRecord{}, nil, err
	}
	set.ErrorMessage = errMsg.String

	rows, err := s.db.QueryContext(ctx, `
		select requirement_set_id, check_key, producer_workflow_id, producer_revision_digest,
		       producer_mode, producer_step_id, required, local_ci, applicability, applicability_reason
		from check_requirements where requirement_set_id = $1 order by check_key asc
	`, requirementSetID)
	if err != nil {
		return storage.CheckRequirementSetRecord{}, nil, err
	}
	defer rows.Close()
	var reqs []storage.CheckRequirementRecord
	for rows.Next() {
		var r storage.CheckRequirementRecord
		var wfID, revDig, stepID, appReason sql.NullString
		if err := rows.Scan(&r.RequirementSetID, &r.CheckKey, &wfID, &revDig, &r.ProducerMode, &stepID, &r.Required, &r.LocalCI, &r.Applicability, &appReason); err != nil {
			return storage.CheckRequirementSetRecord{}, nil, err
		}
		r.ProducerWorkflowID = wfID.String
		r.ProducerRevisionDigest = revDig.String
		r.ProducerStepID = stepID.String
		r.ApplicabilityReason = appReason.String
		reqs = append(reqs, r)
	}
	return set, reqs, rows.Err()
}

const checkEvidenceCols = `id, subject_id, requirement_set_id, check_key, evidence_kind, reported_status, conclusion, reason,
	invocation_id, run_id, execution_epoch, summary, details_url, annotations_json, log_object_key,
	local_proof_json, evidence_fingerprint, reused_from_subject_id, actor_subject_id, override_reason, created_at`

func scanCheckEvidence(row scanner) (storage.CheckEvidenceRecord, error) {
	var ev storage.CheckEvidenceRecord
	var reqSet, invID, runID, detailsURL, logKey, localProof, reusedFrom, actor, ovrReason sql.NullString
	var epoch sql.NullInt64
	err := row.Scan(
		&ev.ID, &ev.SubjectID, &reqSet, &ev.CheckKey, &ev.EvidenceKind, &ev.ReportedStatus, &ev.Conclusion, &ev.Reason,
		&invID, &runID, &epoch, &ev.Summary, &detailsURL, &ev.AnnotationsJSON, &logKey,
		&localProof, &ev.EvidenceFingerprint, &reusedFrom, &actor, &ovrReason, &ev.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.CheckEvidenceRecord{}, storage.ErrNotFound
	}
	ev.RequirementSetID = reqSet.String
	ev.InvocationID = invID.String
	ev.RunID = runID.String
	if epoch.Valid {
		v := int(epoch.Int64)
		ev.ExecutionEpoch = &v
	}
	ev.DetailsURL = detailsURL.String
	ev.LogObjectKey = logKey.String
	ev.LocalProofJSON = localProof.String
	ev.ReusedFromSubjectID = reusedFrom.String
	ev.ActorSubjectID = actor.String
	ev.OverrideReason = ovrReason.String
	return ev, err
}

func (s *WorkflowV2Store) GetCheckEvidence(ctx context.Context, evidenceID string) (storage.CheckEvidenceRecord, error) {
	return scanCheckEvidence(s.db.QueryRowContext(ctx, `select `+checkEvidenceCols+` from check_evidence where id = $1`, evidenceID))
}

func (s *WorkflowV2Store) ListCheckEvidence(ctx context.Context, subjectID, checkKey string) ([]storage.CheckEvidenceRecord, error) {
	q := `select ` + checkEvidenceCols + ` from check_evidence where subject_id = $1`
	args := []any{subjectID}
	if checkKey != "" {
		q += ` and check_key = $2`
		args = append(args, checkKey)
	}
	q += ` order by created_at desc`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.CheckEvidenceRecord
	for rows.Next() {
		ev, err := scanCheckEvidence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) FindReusableEvidenceByFingerprint(ctx context.Context, checkKey, fingerprint string) (storage.CheckEvidenceRecord, error) {
	if fingerprint == "" {
		return storage.CheckEvidenceRecord{}, storage.ErrNotFound
	}
	return scanCheckEvidence(s.db.QueryRowContext(ctx, `
		select `+checkEvidenceCols+`
		from check_evidence
		where check_key = $1 and evidence_fingerprint = $2
		  and reported_status = 'passed'
		  and evidence_kind in ('platform_execution', 'runner_execution')
		order by created_at desc
		limit 1
	`, checkKey, fingerprint))
}

func (s *WorkflowV2Store) ListCheckVerdicts(ctx context.Context, requirementSetID string) ([]storage.CheckVerdictRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		select requirement_set_id, subject_id, check_key, status, verdict_generation, active_evidence_id, override_evidence_id, updated_at
		from check_verdicts where requirement_set_id = $1 order by check_key asc
	`, requirementSetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.CheckVerdictRecord
	for rows.Next() {
		var v storage.CheckVerdictRecord
		var actEv, ovrEv sql.NullString
		if err := rows.Scan(&v.RequirementSetID, &v.SubjectID, &v.CheckKey, &v.Status, &v.VerdictGeneration, &actEv, &ovrEv, &v.UpdatedAt); err != nil {
			return nil, err
		}
		v.ActiveEvidenceID = actEv.String
		v.OverrideEvidenceID = ovrEv.String
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *WorkflowV2Store) ListCheckVerdictsByPatchsets(ctx context.Context, patchsetIDs []string) (map[string][]storage.CheckVerdictSummaryRow, error) {
	ids := dedupeNonEmptyStrings(patchsetIDs)
	out := map[string][]storage.CheckVerdictSummaryRow{}
	if len(ids) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(ids, 500, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select s.patchset_id, r.check_key, r.required, r.applicability,
			       coalesce(v.status, ''), coalesce(v.override_evidence_id, ''), coalesce(e.evidence_kind, '')
			from validation_subjects s
			join check_requirements r on r.requirement_set_id = s.active_requirement_set_id
			left join check_verdicts v on v.requirement_set_id = r.requirement_set_id and v.check_key = r.check_key
			left join check_evidence e on e.id = v.active_evidence_id
			where s.subject_kind = 'patchset' and s.patchset_id in (`+inSQL+`)
			order by r.check_key asc
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var psID, key, applicability, vStatus, ovrID, evKind string
			var required bool
			if err := rows.Scan(&psID, &key, &required, &applicability, &vStatus, &ovrID, &evKind); err != nil {
				return err
			}
			status := vStatus
			if applicability == "not_applicable" {
				status = "not_applicable"
			} else if ovrID != "" {
				status = "overridden"
				evKind = "administrative_override"
			} else if status == "" {
				status = "pending"
			}
			out[psID] = append(out[psID], storage.CheckVerdictSummaryRow{
				PatchsetID: psID, CheckKey: key, Status: status, Required: required, Applicability: applicability, EvidenceKind: evKind,
			})
		}
		return rows.Err()
	})
	return out, err
}

func (s *WorkflowV2Store) AllowPatchsetSecrets(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetSecretAllowance, bool, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	allowedBySubjectID = strings.TrimSpace(allowedBySubjectID)
	if changesetID == "" || patchsetID == "" || allowedBySubjectID == "" {
		return storage.PatchsetSecretAllowance{}, false, storage.ErrInvalid
	}
	var exists bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from patchsets where id = $1 and changeset_id = $2)`, patchsetID, changesetID).Scan(&exists); err != nil {
		return storage.PatchsetSecretAllowance{}, false, err
	}
	if !exists {
		return storage.PatchsetSecretAllowance{}, false, storage.ErrNotFound
	}
	attr := resolveAttributionQuery(ctx, s.db, allowedBySubjectID)
	q := s.dialect.UpsertDoNothingSQL(
		"patchset_secret_allowances",
		[]string{"changeset_id", "patchset_id", "allowed_by_subject_id", "acting_subject_id", "controller_subject_id", "key_id", "daemon_id", "conversation_id"},
		[]string{"changeset_id", "patchset_id"},
		1,
	)
	res, err := s.db.ExecContext(ctx, q, changesetID, patchsetID, allowedBySubjectID, attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID)
	if err != nil {
		return storage.PatchsetSecretAllowance{}, false, err
	}
	n, _ := res.RowsAffected()
	got, err := s.GetPatchsetSecretAllowance(ctx, changesetID, patchsetID)
	return got, n > 0, err
}

func (s *WorkflowV2Store) GetPatchsetSecretAllowance(ctx context.Context, changesetID, patchsetID string) (storage.PatchsetSecretAllowance, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" || patchsetID == "" {
		return storage.PatchsetSecretAllowance{}, storage.ErrInvalid
	}
	var a storage.PatchsetSecretAllowance
	err := s.db.QueryRowContext(ctx, `
		select changeset_id, patchset_id, allowed_by_subject_id, created_at,
		       coalesce(acting_subject_id, ''), coalesce(controller_subject_id, ''),
		       coalesce(key_id, ''), coalesce(daemon_id, ''), coalesce(conversation_id, '')
		from patchset_secret_allowances where changeset_id = $1 and patchset_id = $2
	`, changesetID, patchsetID).Scan(
		&a.ChangesetID, &a.PatchsetID, &a.AllowedBySubjectID, &a.CreatedAt,
		&a.Attribution.ActingSubjectID, &a.Attribution.ControllerSubjectID,
		&a.Attribution.KeyID, &a.Attribution.DaemonID, &a.Attribution.ConversationID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.PatchsetSecretAllowance{}, storage.ErrNotFound
	}
	return a, err
}

func (s *WorkflowV2Store) ApprovePatchsetCI(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetCIAllowance, bool, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	allowedBySubjectID = strings.TrimSpace(allowedBySubjectID)
	if changesetID == "" || patchsetID == "" || allowedBySubjectID == "" {
		return storage.PatchsetCIAllowance{}, false, storage.ErrInvalid
	}
	var exists bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from patchsets where id = $1 and changeset_id = $2)`, patchsetID, changesetID).Scan(&exists); err != nil {
		return storage.PatchsetCIAllowance{}, false, err
	}
	if !exists {
		return storage.PatchsetCIAllowance{}, false, storage.ErrNotFound
	}
	attr := resolveAttributionQuery(ctx, s.db, allowedBySubjectID)
	q := s.dialect.UpsertDoNothingSQL(
		"patchset_ci_allowances",
		[]string{"changeset_id", "patchset_id", "allowed_by_subject_id", "acting_subject_id", "controller_subject_id", "key_id", "daemon_id", "conversation_id"},
		[]string{"changeset_id", "patchset_id"},
		1,
	)
	res, err := s.db.ExecContext(ctx, q, changesetID, patchsetID, allowedBySubjectID, attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID)
	if err != nil {
		return storage.PatchsetCIAllowance{}, false, err
	}
	n, _ := res.RowsAffected()
	got, err := s.GetPatchsetCIAllowance(ctx, changesetID, patchsetID)
	return got, n > 0, err
}

func (s *WorkflowV2Store) GetPatchsetCIAllowance(ctx context.Context, changesetID, patchsetID string) (storage.PatchsetCIAllowance, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" || patchsetID == "" {
		return storage.PatchsetCIAllowance{}, storage.ErrInvalid
	}
	var a storage.PatchsetCIAllowance
	err := s.db.QueryRowContext(ctx, `
		select changeset_id, patchset_id, allowed_by_subject_id, created_at,
		       coalesce(acting_subject_id, ''), coalesce(controller_subject_id, ''),
		       coalesce(key_id, ''), coalesce(daemon_id, ''), coalesce(conversation_id, '')
		from patchset_ci_allowances where changeset_id = $1 and patchset_id = $2
	`, changesetID, patchsetID).Scan(
		&a.ChangesetID, &a.PatchsetID, &a.AllowedBySubjectID, &a.CreatedAt,
		&a.Attribution.ActingSubjectID, &a.Attribution.ControllerSubjectID,
		&a.Attribution.KeyID, &a.Attribution.DaemonID, &a.Attribution.ConversationID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.PatchsetCIAllowance{}, storage.ErrNotFound
	}
	return a, err
}
