package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/storage"
)

// AutomationStore keeps automation runs (design/34_automations.md).
type AutomationStore struct {
	db      *sql.DB
	objects objectstore.Store
}

const automationRunColumns = `automation_runs.id, accounts.slug, automation_runs.automation_id, automation_runs.folder, automation_runs.action,
	automation_runs.event_id, automation_runs.event_kind, automation_runs.triggered_by, automation_runs.triggered_by_kind,
	automation_runs.changeset_id, automation_runs.patchset_id, automation_runs.commit_id,
	automation_runs.target_ref, automation_runs.definition_commit_id, automation_runs.spec, automation_runs.payload, automation_runs.state,
	automation_runs.status, automation_runs.attempt, automation_runs.max_attempts, coalesce(automation_runs.error, ''), automation_runs.response_status,
	automation_runs.lease_until, automation_runs.next_attempt_at, automation_runs.deadline, automation_runs.created_at,
	automation_runs.started_at, automation_runs.finished_at, automation_runs.updated_at,
	automation_runs.concurrency_group, coalesce(automation_runs.details_url, ''),
	automation_runs.template_id, automation_runs.template_commit_id,
	automation_runs.parent_run_id, automation_runs.step_index, automation_runs.step_id, automation_runs.outputs,
	automation_runs.runs_on, automation_runs.spec_object_key, automation_runs.data_object_key, automation_runs.metrics,
	automation_runs.config_file, automation_runs.runner_daemon_id, automation_runs.rerun_of,
	automation_runs.is_preview, automation_runs.preview_changeset_id, automation_runs.preview_patchset_id,
	automation_runs.target_slice_id, automation_runs.target_slice_handle, automation_runs.target_slice_version,
	coalesce(automation_runs.checkout_prefixes_json, '[]'), automation_runs.checkout_scope_hash, automation_runs.pinned_commit_id`

const automationRunFrom = ` from automation_runs join accounts on accounts.id = automation_runs.account_id `

type scannedAutomationRun struct {
	run     storage.AutomationRun
	specKey string
	dataKey string
}

func scanAutomationRun(row scanner) (*scannedAutomationRun, error) {
	var out scannedAutomationRun
	run := &out.run
	var state, outputsRaw, metricsRaw []byte
	var checkoutPrefixesJSON string
	var lease, started, finished, deadline sql.NullTime
	if err := row.Scan(&run.ID, &run.Account, &run.AutomationID, &run.Folder, &run.Action,
		&run.EventID, &run.EventKind, &run.TriggeredBy, &run.TriggeredByKind,
		&run.ChangesetID, &run.PatchsetID, &run.CommitID,
		&run.TargetRef, &run.DefinitionCommitID, &run.Spec, &run.Payload, &state,
		&run.Status, &run.Attempt, &run.MaxAttempts, &run.Error, &run.ResponseStatus,
		&lease, &run.NextAttemptAt, &deadline, &run.CreatedAt,
		&started, &finished, &run.UpdatedAt,
		&run.ConcurrencyGroup, &run.DetailsURL,
		&run.TemplateID, &run.TemplateCommitID,
		&run.ParentRunID, &run.StepIndex, &run.StepID, &outputsRaw,
		&run.RunsOn, &out.specKey, &out.dataKey, &metricsRaw,
		&run.ConfigFile, &run.RunnerDaemonID, &run.RerunOf,
		&run.IsPreview, &run.PreviewChangesetID, &run.PreviewPatchsetID,
		&run.TargetSliceID, &run.TargetSliceHandle, &run.TargetSliceVersion,
		&checkoutPrefixesJSON, &run.CheckoutScopeHash, &run.PinnedCommitID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	run.CheckoutPrefixes = unmarshalStringSliceJSON(checkoutPrefixesJSON)
	run.State = state
	run.LeaseUntil = lease.Time
	run.StartedAt = started.Time
	run.FinishedAt = finished.Time
	run.Deadline = deadline.Time
	if len(outputsRaw) > 0 {
		var parsed map[string]string
		if err := json.Unmarshal(outputsRaw, &parsed); err == nil && len(parsed) > 0 {
			run.Outputs = parsed
		}
	}
	run.Metrics = storage.UnmarshalRunMetrics(metricsRaw)
	return &out, nil
}

func (s *AutomationStore) hydrateAutomationRun(ctx context.Context, scanned *scannedAutomationRun) (*storage.AutomationRun, error) {
	if scanned == nil {
		return nil, nil
	}
	run := scanned.run
	needsSpec := scanned.specKey != "" && scanned.specKey != storage.EmptyObjectKeySentinel
	needsData := scanned.dataKey != "" && scanned.dataKey != storage.EmptyObjectKeySentinel
	if (needsSpec || needsData) && s.objects == nil {
		return nil, fmt.Errorf("automation run %s has offloaded payload (spec=%q data=%q) but object store is not configured", run.ID, scanned.specKey, scanned.dataKey)
	}
	if needsSpec {
		spec, err := storage.ReadArchivedAutomationSpec(ctx, s.objects, scanned.specKey)
		if err != nil {
			return nil, err
		}
		if len(spec) > 0 {
			run.Spec = spec
		}
	}
	if needsData {
		data, err := storage.ReadArchivedAutomationData(ctx, s.objects, scanned.dataKey)
		if err != nil {
			return nil, err
		}
		if data != nil {
			if len(data.Payload) > 0 {
				run.Payload = data.Payload
			}
			if len(data.State) > 0 {
				run.State = data.State
			}
			if len(data.Outputs) > 0 {
				run.Outputs = data.Outputs
			}
		}
	}
	return &run, nil
}

func (s *AutomationStore) scanRunsRaw(ctx context.Context, q dbtx, query string, args ...any) ([]scannedAutomationRun, error) {
	return querySlice(ctx, q, func(rows *sql.Rows) (scannedAutomationRun, error) {
		scanned, err := scanAutomationRun(rows)
		if err != nil {
			return scannedAutomationRun{}, err
		}
		return *scanned, nil
	}, query, args...)
}

func (s *AutomationStore) hydrateRuns(ctx context.Context, scanned []scannedAutomationRun) ([]storage.AutomationRun, error) {
	if len(scanned) == 0 {
		return nil, nil
	}
	out := make([]storage.AutomationRun, 0, len(scanned))
	for i := range scanned {
		run, err := s.hydrateAutomationRun(ctx, &scanned[i])
		if err != nil {
			return nil, err
		}
		out = append(out, *run)
	}
	return out, nil
}

func (s *AutomationStore) queryRuns(ctx context.Context, q dbtx, query string, args ...any) ([]storage.AutomationRun, error) {
	scanned, err := s.scanRunsRaw(ctx, q, query, args...)
	if err != nil {
		return nil, err
	}
	return s.hydrateRuns(ctx, scanned)
}

func (s *AutomationStore) CreateAutomationRuns(ctx context.Context, runs []storage.AutomationRun) ([]storage.AutomationRun, error) {
	if len(runs) == 0 {
		return nil, nil
	}

	type preparedRun struct {
		run     storage.AutomationRun
		id      string
		status  string
		specKey string
		dataKey string
	}
	prepared := make([]preparedRun, len(runs))
	writtenSpecs := map[string]struct{}{}
	for i, run := range runs {
		id := run.ID
		if id == "" {
			var err error
			if id, err = objectid.RandomID("arun"); err != nil {
				return nil, err
			}
		}
		status := run.Status
		if status == "" {
			status = storage.AutomationRunQueued
		}
		specKey := ""
		dataKey := ""
		if s.objects != nil {
			if storage.IsEmptyJSONBytes(run.Spec) {
				specKey = storage.EmptyObjectKeySentinel
			} else {
				candidateKey := storage.AutomationSpecObjectKey(run.Spec)
				if _, already := writtenSpecs[candidateKey]; already {
					specKey = candidateKey
				} else if key, _, _, werr := storage.WriteArchivedAutomationSpec(ctx, s.objects, run.Spec); werr != nil {
					slog.Warn("automation spec object-store write failed; falling back to SQL",
						"run_id", id, "error", werr)
				} else {
					specKey = key
					writtenSpecs[key] = struct{}{}
				}
			}
			if storage.AutomationRunFinal(status) {
				key, _, _, werr := storage.WriteArchivedAutomationData(ctx, s.objects, id, storage.ArchivedAutomationData{
					Payload: run.Payload,
					State:   run.State,
					Outputs: run.Outputs,
				})
				if werr != nil {
					slog.Warn("automation data object-store write failed; falling back to SQL",
						"run_id", id, "error", werr)
				} else {
					dataKey = key
				}
			}
		}
		prepared[i] = preparedRun{
			run:     run,
			id:      id,
			status:  status,
			specKey: specKey,
			dataKey: dataKey,
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var ids []string
	insertSQL := upsertDoNothingValuesSQL(
		dialectForDB(s.db),
		"automation_runs",
		[]string{
			"id", "account_id", "automation_id", "folder", "action", "event_id", "event_kind", "triggered_by", "triggered_by_kind",
			"changeset_id", "patchset_id", "commit_id", "target_ref", "definition_commit_id", "spec", "payload", "state", "status", "max_attempts", "error", "finished_at",
			"concurrency_group", "details_url", "template_id", "template_commit_id", "parent_run_id", "step_index", "step_id", "outputs", "runs_on",
			"spec_object_key", "data_object_key",
			"config_file", "runner_daemon_id", "rerun_of", "is_preview", "preview_changeset_id", "preview_patchset_id",
			"target_slice_id", "target_slice_handle", "target_slice_version", "checkout_prefixes_json", "checkout_scope_hash", "pinned_commit_id",
		},
		[]string{
			"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8", "$9",
			"$10", "$11", "$12", "$13", "$14", "$15", "$16", "$17", "$18", "$19", "$20",
			"case when $18 in ('succeeded', 'failed', 'errored', 'canceled', 'timed_out') then now() end",
			"$21", "$22", "$23", "$24", "$25", "$26", "$27", "$28", "$29",
			"$30", "$31",
			"$32", "$33", "$34", "$35", "$36", "$37",
			"$38", "$39", "$40", "$41", "$42", "$43",
		},
		[]string{"account_id", "automation_id", "event_id"},
	)
	accountIDs := map[string]string{}
	insertedIDs := map[string]bool{}
	for _, item := range prepared {
		run := item.run
		accountID, cached := accountIDs[run.Account]
		if !cached {
			err := tx.QueryRowContext(ctx, `select id from accounts where slug = $1`, run.Account).Scan(&accountID)
			if errors.Is(err, sql.ErrNoRows) {
				accountIDs[run.Account] = ""
				continue
			}
			if err != nil {
				return nil, err
			}
			accountIDs[run.Account] = accountID
		}
		if accountID == "" {
			continue
		}
		maxAttempts := run.MaxAttempts
		if maxAttempts < 1 {
			maxAttempts = 1
		}
		specVal := jsonOrEmpty(run.Spec)
		if item.specKey != "" {
			specVal = []byte("{}")
		}
		payloadVal := jsonOrEmpty(run.Payload)
		var stateVal any
		if len(run.State) > 0 {
			stateVal = run.State
		}
		var outputsJSON []byte
		if len(run.Outputs) > 0 {
			outputsJSON, _ = json.Marshal(run.Outputs)
		}
		outputsVal := jsonOrEmpty(outputsJSON)
		if item.dataKey != "" {
			payloadVal = []byte("{}")
			stateVal = nil
			outputsVal = []byte("{}")
		}
		res, err := tx.ExecContext(ctx, insertSQL,
			item.id, accountID, run.AutomationID, run.Folder, run.Action, run.EventID, run.EventKind, run.TriggeredBy, run.TriggeredByKind,
			run.ChangesetID, run.PatchsetID, run.CommitID, run.TargetRef, run.DefinitionCommitID, specVal, payloadVal, stateVal, item.status, maxAttempts, run.Error,
			run.ConcurrencyGroup, run.DetailsURL, run.TemplateID, run.TemplateCommitID, run.ParentRunID, run.StepIndex, run.StepID, outputsVal, run.RunsOn,
			item.specKey, item.dataKey,
			run.ConfigFile, run.RunnerDaemonID, run.RerunOf, run.IsPreview, run.PreviewChangesetID, run.PreviewPatchsetID,
			strings.TrimSpace(run.TargetSliceID), strings.TrimSpace(run.TargetSliceHandle), run.TargetSliceVersion,
			marshalStringSliceJSON(run.CheckoutPrefixes), strings.TrimSpace(run.CheckoutScopeHash), strings.TrimSpace(run.PinnedCommitID))
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			ids = append(ids, item.id)
			insertedIDs[item.id] = true
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// Clean up any per-run data objects for runs skipped by ON CONFLICT DO NOTHING.
	if s.objects != nil {
		for _, item := range prepared {
			if !insertedIDs[item.id] && item.dataKey != "" && item.dataKey != storage.EmptyObjectKeySentinel {
				_ = s.objects.Delete(ctx, item.dataKey)
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	inSQL, inArgs := inClauseStrings(1, ids)
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`where automation_runs.id in (`+inSQL+`) order by automation_runs.automation_id`, inArgs...)
}

func jsonOrEmpty(data []byte) []byte {
	if len(data) == 0 {
		return []byte("{}")
	}
	return data
}

func (s *AutomationStore) GetAutomationRun(ctx context.Context, id string) (*storage.AutomationRun, error) {
	scanned, err := scanAutomationRun(s.db.QueryRowContext(ctx, `select `+automationRunColumns+automationRunFrom+`where automation_runs.id = $1`, strings.TrimSpace(id)))
	if err != nil {
		return nil, err
	}
	return s.hydrateAutomationRun(ctx, scanned)
}

func (s *AutomationStore) ListAutomationRuns(ctx context.Context, f storage.AutomationRunFilter) ([]storage.AutomationRun, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if f.ParentRunID != "" {
		return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
			where automation_runs.parent_run_id = $1
			order by automation_runs.step_index asc, automation_runs.created_at asc, automation_runs.id asc
			limit $2`, f.ParentRunID, limit)
	}
	var (
		clauses []string
		args    []any
	)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	clauses = append(clauses, "automation_runs.parent_run_id = ''")
	if acct := strings.TrimSpace(f.Account); acct != "" {
		clauses = append(clauses, "accounts.slug = "+nextArg(acct))
	}
	if aid := strings.TrimSpace(f.AutomationID); aid != "" {
		clauses = append(clauses, "automation_runs.automation_id = "+nextArg(aid))
	}
	if csid := strings.TrimSpace(f.ChangesetID); csid != "" {
		clauses = append(clauses, "automation_runs.changeset_id = "+nextArg(csid))
	}
	if folder := strings.TrimRight(strings.TrimSpace(f.Folder), "/"); folder != "" {
		clauses = append(clauses, "automation_runs.folder = "+nextArg(folder))
	}
	if len(f.FolderPrefixes) > 0 {
		orParts := make([]string, 0, len(f.FolderPrefixes))
		for _, prefix := range f.FolderPrefixes {
			p := strings.TrimRight(strings.TrimSpace(prefix), "/")
			if p == "" {
				continue
			}
			pEq := nextArg(p)
			pLike := nextArg(escapeSQLLike(p) + "/%")
			orParts = append(orParts, fmt.Sprintf("(automation_runs.folder = %s or automation_runs.folder like %s escape '!')", pEq, pLike))
		}
		if len(orParts) > 0 {
			clauses = append(clauses, "("+strings.Join(orParts, " or ")+")")
		}
	}
	if evKind := strings.TrimSpace(f.EventKind); evKind != "" {
		clauses = append(clauses, "automation_runs.event_kind = "+nextArg(evKind))
	}
	if st := strings.TrimSpace(f.Status); st != "" {
		clauses = append(clauses, "automation_runs.status = "+nextArg(st))
	}
	if !f.BeforeCreatedAt.IsZero() {
		tsArg := nextArg(f.BeforeCreatedAt.UTC())
		idArg := nextArg(strings.TrimSpace(f.BeforeID))
		clauses = append(clauses, fmt.Sprintf("(automation_runs.created_at < %s or (automation_runs.created_at = %s and automation_runs.id < %s))", tsArg, tsArg, idArg))
	}
	limitArg := nextArg(limit)
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where `+strings.Join(clauses, " and ")+`
		order by automation_runs.created_at desc, automation_runs.id desc
		limit `+limitArg, args...)
}

func (s *AutomationStore) ClaimAutomationRun(ctx context.Context, id string, lease time.Duration) (*storage.AutomationRun, error) {
	return s.ClaimAutomationRunForRunner(ctx, id, lease, "")
}

func (s *AutomationStore) ClaimAutomationRunForRunner(ctx context.Context, id string, lease time.Duration, daemonID string) (*storage.AutomationRun, error) {
	runID := strings.TrimSpace(id)
	daemonID = strings.TrimSpace(daemonID)
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	var deniedErr error
	scanned, err := inTx(ctx, s.db, func(tx *sql.Tx) (*scannedAutomationRun, error) {
		var (
			status            string
			accountSlug       string
			automationID      string
			folder            string
			targetSliceID     string
			targetSliceHandle string
			targetSliceVer    int64
			checkoutScopeHash string
			specBytes         []byte
			specKey           string
		)
		err := tx.QueryRowContext(ctx, `
			select automation_runs.status, accounts.slug, automation_runs.automation_id, automation_runs.folder,
			       automation_runs.target_slice_id, automation_runs.target_slice_handle, automation_runs.target_slice_version,
			       automation_runs.checkout_scope_hash, automation_runs.spec, automation_runs.spec_object_key
			from automation_runs
			join accounts on accounts.id = automation_runs.account_id
			where automation_runs.id = $1
			for update
		`, runID).Scan(&status, &accountSlug, &automationID, &folder,
			&targetSliceID, &targetSliceHandle, &targetSliceVer,
			&checkoutScopeHash, &specBytes, &specKey)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if status != "queued" {
			return nil, storage.ErrConflict
		}
		if strings.TrimSpace(targetSliceID) != "" {
			effectiveSpec := specBytes
			var denyReason string
			if specKey != "" && specKey != storage.EmptyObjectKeySentinel {
				if s.objects == nil {
					denyReason = "slice binding claim denied: offloaded run spec cannot be loaded (object store unavailable)"
				} else {
					loaded, lerr := storage.ReadArchivedAutomationSpec(ctx, s.objects, specKey)
					if lerr != nil {
						denyReason = fmt.Sprintf("slice binding claim denied: load offloaded run spec: %v", lerr)
					} else if strings.TrimSpace(string(loaded)) == "" {
						denyReason = "slice binding claim denied: offloaded run spec is empty"
					} else {
						effectiveSpec = loaded
					}
				}
			}
			if denyReason == "" {
				requiresGrant, serr := runSpecRequiresSliceGrant(effectiveSpec)
				if serr != nil {
					denyReason = fmt.Sprintf("slice binding claim denied: %v", serr)
				} else if requiresGrant {
					denyReason = verifySliceGrantForClaimTx(ctx, tx, accountSlug, automationID, folder, targetSliceID, targetSliceHandle, targetSliceVer, checkoutScopeHash)
				}
			}
			if denyReason != "" {
				if _, uerr := tx.ExecContext(ctx, `
					update automation_runs
					set status = 'errored', error = $2, lease_until = null, finished_at = $3, updated_at = $3
					where id = $1
				`, runID, denyReason, now); uerr != nil {
					return nil, uerr
				}
				deniedErr = fmt.Errorf("%w: %s", storage.ErrUnauthorized, denyReason)
				return nil, nil
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update automation_runs
			set status = 'running', attempt = attempt + 1, lease_until = $2,
			    started_at = coalesce(started_at, $3), error = '',
			    runner_daemon_id = case when $4 <> '' then $4 else runner_daemon_id end,
			    updated_at = $3
			where id = $1
		`, runID, leaseUntil, now, daemonID); err != nil {
			return nil, err
		}
		return scanAutomationRun(tx.QueryRowContext(ctx, `select `+automationRunColumns+automationRunFrom+`where automation_runs.id = $1`, runID))
	})
	if err != nil {
		return nil, err
	}
	if deniedErr != nil {
		return nil, deniedErr
	}
	return s.hydrateAutomationRun(ctx, scanned)
}

func (s *AutomationStore) ExtendAutomationRunLease(ctx context.Context, id string, lease time.Duration) error {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `
		update automation_runs set lease_until = $2, updated_at = $3
		where id = $1 and status = 'running'
	`, strings.TrimSpace(id), now.Add(lease), now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrConflict
	}
	return nil
}

func (s *AutomationStore) UpdateAutomationRun(ctx context.Context, id string, from []string, u storage.AutomationRunUpdate) (*storage.AutomationRun, error) {
	runID := strings.TrimSpace(id)
	var next, deadline, leaseUntil, metricsVal any
	if !u.NextAttemptAt.IsZero() {
		next = u.NextAttemptAt
	}
	if !u.Deadline.IsZero() {
		deadline = u.Deadline
	}
	if !u.LeaseUntil.IsZero() {
		leaseUntil = u.LeaseUntil
	}
	if raw, err := storage.MarshalRunMetrics(u.Metrics); err != nil {
		return nil, err
	} else if len(raw) > 0 {
		metricsVal = raw
	}
	scanned, err := inTx(ctx, s.db, func(tx *sql.Tx) (*scannedAutomationRun, error) {
		var currentStatus string
		err := tx.QueryRowContext(ctx, `select status from automation_runs where id = $1 for update`, runID).Scan(&currentStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		allowed := false
		for _, candidate := range from {
			if candidate == currentStatus {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, storage.ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `
			update automation_runs
			set status = $2,
			    error = $3,
			    response_status = case when $4 <> 0 then $4 else response_status end,
			    next_attempt_at = coalesce($5, next_attempt_at),
			    deadline = coalesce($6, deadline),
			    lease_until = case when $2 = 'running' then coalesce($7, lease_until) else null end,
			    metrics = coalesce($8, metrics),
			    runner_daemon_id = case when $9 <> '' then $9 else runner_daemon_id end,
			    finished_at = case when $2 in ('succeeded', 'failed', 'errored', 'canceled', 'timed_out') then now() else null end,
			    updated_at = now()
			where id = $1
		`, runID, u.Status, u.Error, u.ResponseStatus, next, deadline, leaseUntil, metricsVal, strings.TrimSpace(u.RunnerDaemonID)); err != nil {
			return nil, err
		}
		return scanAutomationRun(tx.QueryRowContext(ctx, `select `+automationRunColumns+automationRunFrom+`where automation_runs.id = $1`, runID))
	})
	if err != nil {
		return nil, err
	}
	run, err := s.hydrateAutomationRun(ctx, scanned)
	if err != nil {
		return nil, err
	}
	if s.objects != nil && storage.AutomationRunFinal(u.Status) {
		if _, _, _, _, cerr := s.compactAutomationRunLogs(ctx, runID); cerr != nil {
			slog.Warn("inline automation log compaction failed; will retry in background",
				"run_id", runID, "error", cerr)
		}
		if _, _, _, cerr := s.compactAutomationRunData(ctx, runID); cerr != nil {
			slog.Warn("inline automation data compaction failed; will retry in background",
				"run_id", runID, "error", cerr)
		}
	}
	return run, nil
}

func (s *AutomationStore) ClaimDueAutomationRuns(ctx context.Context, limit int, hold time.Duration) ([]storage.AutomationRun, error) {
	now := time.Now().UTC()
	holdUntil := now.Add(hold)
	scanned, err := inTx(ctx, s.db, func(tx *sql.Tx) ([]scannedAutomationRun, error) {
		ids, err := querySlice(ctx, tx, scanString, `
			select id from automation_runs
			where status = 'queued' and runs_on = '' and next_attempt_at <= $2
			order by next_attempt_at, created_at
			limit $1
			for update skip locked
		`, limit, now)
		if err != nil || len(ids) == 0 {
			return nil, err
		}
		updInSQL, updInArgs := inClauseStrings(3, ids)
		updArgs := append([]any{holdUntil, now}, updInArgs...)
		if _, err := tx.ExecContext(ctx, `
			update automation_runs set next_attempt_at = $1, updated_at = $2
			where id in (`+updInSQL+`)
		`, updArgs...); err != nil {
			return nil, err
		}
		selInSQL, selInArgs := inClauseStrings(1, ids)
		return s.scanRunsRaw(ctx, tx, `select `+automationRunColumns+automationRunFrom+`where automation_runs.id in (`+selInSQL+`) order by automation_runs.created_at`, selInArgs...)
	})
	if err != nil {
		return nil, err
	}
	return s.hydrateRuns(ctx, scanned)
}

func (s *AutomationStore) ExpiredAutomationRuns(ctx context.Context, limit int) ([]storage.AutomationRun, error) {
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where (automation_runs.status = 'running' and (automation_runs.lease_until is null or automation_runs.lease_until < now()))
		   or (automation_runs.status = 'waiting' and automation_runs.deadline < now())
		order by automation_runs.updated_at
		limit $1`, limit)
}

func (s *AutomationStore) WaitingPipelineRuns(ctx context.Context, limit int) ([]storage.AutomationRun, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where automation_runs.status = 'waiting'
		  and automation_runs.action = 'steps'
		  and (automation_runs.deadline is null or automation_runs.deadline >= now())
		order by automation_runs.updated_at
		limit $1`, limit)
}

func (s *AutomationStore) OpenAutomationRuns(ctx context.Context, account, automationID, changesetID string) ([]storage.AutomationRun, error) {
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where accounts.slug = $1 and automation_runs.automation_id = $2
		  and ($3 = '' or automation_runs.changeset_id = $3)
		  and automation_runs.status in ('queued', 'running', 'waiting')
		order by automation_runs.created_at`, account, automationID, changesetID)
}

func (s *AutomationStore) OpenAutomationRunsInGroup(ctx context.Context, account, group string) ([]storage.AutomationRun, error) {
	if group == "" {
		return nil, nil
	}
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where accounts.slug = $1 and automation_runs.concurrency_group = $2
		  and automation_runs.status in ('queued', 'running', 'waiting')
		order by automation_runs.created_at`, account, group)
}

func (s *AutomationStore) SetAutomationRunDetailsURL(ctx context.Context, id, url string) error {
	res, err := s.db.ExecContext(ctx, `
		update automation_runs set details_url = $2, updated_at = now()
		where id = $1 and status in ('queued', 'running', 'waiting')
	`, strings.TrimSpace(id), url)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrConflict
	}
	return nil
}

func (s *AutomationStore) SetAutomationRunOutput(ctx context.Context, id, key, value string) error {
	runID := strings.TrimSpace(id)
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var rawOutputs []byte
		err := tx.QueryRowContext(ctx, `
			select outputs
			from automation_runs
			where id = $1 and status in ('queued', 'running', 'waiting')
			for update
		`, runID).Scan(&rawOutputs)
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrConflict
		}
		if err != nil {
			return err
		}
		outputs := map[string]string{}
		if len(rawOutputs) > 0 {
			if err := json.Unmarshal(rawOutputs, &outputs); err != nil {
				return err
			}
		}
		if outputs == nil {
			outputs = map[string]string{}
		}
		outputs[key] = value
		encoded, err := json.Marshal(outputs)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			update automation_runs
			set outputs = $2, updated_at = $3
			where id = $1
		`, runID, encoded, time.Now().UTC())
		return err
	})
}

func (s *AutomationStore) DeleteAutomationRunOutput(ctx context.Context, id, key string) error {
	runID := strings.TrimSpace(id)
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var rawOutputs []byte
		err := tx.QueryRowContext(ctx, `
			select outputs
			from automation_runs
			where id = $1 and status in ('queued', 'running', 'waiting')
			for update
		`, runID).Scan(&rawOutputs)
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrConflict
		}
		if err != nil {
			return err
		}
		outputs := map[string]string{}
		if len(rawOutputs) > 0 {
			if err := json.Unmarshal(rawOutputs, &outputs); err != nil {
				return err
			}
		}
		if outputs == nil {
			return nil
		}
		if _, exists := outputs[key]; !exists {
			return nil
		}
		delete(outputs, key)
		encoded, err := json.Marshal(outputs)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			update automation_runs
			set outputs = $2, updated_at = $3
			where id = $1
		`, runID, encoded, time.Now().UTC())
		return err
	})
}

func (s *AutomationStore) CountActiveAutomationRuns(ctx context.Context, account string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		select count(*) from automation_runs join accounts on accounts.id = automation_runs.account_id
		where accounts.slug = $1 and automation_runs.status in ('running', 'waiting')
	`, account).Scan(&n)
	return n, err
}

func (s *AutomationStore) CountActiveAutomationRunsByAction(ctx context.Context, account, action string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		select count(*) from automation_runs join accounts on accounts.id = automation_runs.account_id
		where accounts.slug = $1 and automation_runs.action = $2 and automation_runs.status in ('running', 'waiting')
	`, account, action).Scan(&n)
	return n, err
}

func (s *AutomationStore) SetAutomationRunState(ctx context.Context, id string, state []byte) error {
	var value any
	if len(state) > 0 {
		value = state
	}
	res, err := s.db.ExecContext(ctx, `
		update automation_runs set state = $2, updated_at = now()
		where id = $1 and status in ('queued', 'running', 'waiting')
	`, strings.TrimSpace(id), value)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrConflict
	}
	return nil
}

func (s *AutomationStore) AppendAutomationRunLog(ctx context.Context, id, stream, chunk string) (int64, error) {
	id = strings.TrimSpace(id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("append automation run log: %w", err)
	}
	defer tx.Rollback()

	var (
		lockedID    string
		archivedSeq int64
	)
	if err := tx.QueryRowContext(ctx, `
		select id, log_archived_seq from automation_runs where id = $1 `+rowLockNoKeyUpdateDialect(dialectForDB(s.db)), id).Scan(&lockedID, &archivedSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("append automation run log: %w", storage.ErrNotFound)
		}
		return 0, fmt.Errorf("append automation run log: %w", err)
	}

	var maxSQLSeq int64
	if err := tx.QueryRowContext(ctx, `
		select coalesce(max(seq), 0) from automation_run_logs where run_id = $1
	`, id).Scan(&maxSQLSeq); err != nil {
		return 0, fmt.Errorf("append automation run log: %w", err)
	}
	seq := maxSQLSeq
	if archivedSeq > seq {
		seq = archivedSeq
	}
	seq++
	if _, err := tx.ExecContext(ctx, `
		insert into automation_run_logs(run_id, seq, stream, chunk)
		values ($1, $2, $3, $4)
	`, id, seq, stream, chunk); err != nil {
		return 0, fmt.Errorf("append automation run log: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("append automation run log: %w", err)
	}
	return seq, nil
}

func (s *AutomationStore) ListAutomationRunLogs(ctx context.Context, id string, afterSeq int64, limit int) ([]storage.AutomationRunLog, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	id = strings.TrimSpace(id)
	if logs, handled, err := s.listArchivedAndSQLAutomationRunLogs(ctx, id, afterSeq, limit); handled || err != nil {
		return logs, err
	}
	rows, err := s.db.QueryContext(ctx, `
		select run_id, seq, stream, chunk, created_at from automation_run_logs
		where run_id = $1 and seq > $2 order by seq limit $3
	`, id, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.AutomationRunLog
	for rows.Next() {
		var log storage.AutomationRunLog
		if err := rows.Scan(&log.RunID, &log.Seq, &log.Stream, &log.Chunk, &log.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, log)
	}
	return out, rows.Err()
}

func (s *AutomationStore) HasAutomationFiles(ctx context.Context) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
		select exists(
			select 1 from current_path_entities
			where path like '%/.gitslice/config.yaml'
			   or path like '%/.gitslice/automations/%.yaml'
			   or path like '%/.gitslice/automations/%.yml'
			   or path like '%/.gitslice/workflows/%.yaml'
			   or path like '%/.gitslice/workflows/%.yml'
		)
	`).Scan(&exists)
	return exists, err
}

const automationPruneSQLInChunkSize = 500

type expiredAutomationCacheCandidate struct {
	accountID   string
	accountSlug string
	sha256      string
}

func (s *AutomationStore) PruneAutomationRuns(ctx context.Context, before time.Time) error {
	var keysToDelete []string
	if s.objects != nil {
		defer func() {
			deleteAutomationObjectKeys(ctx, s.objects, keysToDelete)
		}()
	}

	var runObjectKeys []string
	if s.objects != nil {
		rows, err := s.db.QueryContext(ctx, `
			select log_object_key, data_object_key from automation_runs
			where status in ('succeeded', 'failed', 'errored', 'canceled', 'timed_out')
			  and finished_at < $1
			  and (log_object_key <> '' or data_object_key <> '')
		`, before)
		if err != nil {
			return err
		}
		for rows.Next() {
			var logKey, dataKey string
			if err := rows.Scan(&logKey, &dataKey); err != nil {
				_ = rows.Close()
				return err
			}
			if key := strings.TrimSpace(logKey); key != "" && key != storage.EmptyObjectKeySentinel {
				runObjectKeys = append(runObjectKeys, key)
			}
			if key := strings.TrimSpace(dataKey); key != "" && key != storage.EmptyObjectKeySentinel {
				runObjectKeys = append(runObjectKeys, key)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}
	if _, err := s.db.ExecContext(ctx, `
		delete from automation_runs
		where status in ('succeeded', 'failed', 'errored', 'canceled', 'timed_out') and finished_at < $1
	`, before); err != nil {
		return err
	}
	keysToDelete = append(keysToDelete, runObjectKeys...)

	now := time.Now().UTC()
	artifactKeys, err := s.pruneExpiredAutomationArtifacts(ctx, now)
	if err != nil {
		return err
	}
	keysToDelete = append(keysToDelete, artifactKeys...)

	cacheKeys, err := s.pruneExpiredAutomationCaches(ctx, now)
	if err != nil {
		return err
	}
	keysToDelete = append(keysToDelete, cacheKeys...)
	return nil
}

func (s *AutomationStore) pruneExpiredAutomationArtifacts(ctx context.Context, now time.Time) ([]string, error) {
	var candidates []string
	if s.objects != nil {
		rows, err := querySlice(ctx, s.db, scanString, `
			select distinct sha256
			from automation_artifacts
			where expires_at < $1 and sha256 <> ''
		`, now)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]struct{}, len(rows))
		for _, sha := range rows {
			if strings.TrimSpace(sha) == "" {
				continue
			}
			if _, dup := seen[sha]; dup {
				continue
			}
			seen[sha] = struct{}{}
			candidates = append(candidates, sha)
		}
	}
	if _, err := s.db.ExecContext(ctx, `delete from automation_artifacts where expires_at < $1`, now); err != nil {
		return nil, err
	}
	if s.objects == nil || len(candidates) == 0 {
		return nil, nil
	}

	stillReferenced := make(map[string]struct{}, len(candidates))
	for start := 0; start < len(candidates); start += automationPruneSQLInChunkSize {
		end := start + automationPruneSQLInChunkSize
		if end > len(candidates) {
			end = len(candidates)
		}
		inSQL, inArgs := inClauseStrings(1, candidates[start:end])
		liveSHAs, err := querySlice(ctx, s.db, scanString,
			`select distinct sha256 from automation_artifacts where sha256 in (`+inSQL+`)`,
			inArgs...,
		)
		if err != nil {
			return nil, err
		}
		for _, sha := range liveSHAs {
			stillReferenced[sha] = struct{}{}
		}
	}

	keys := make([]string, 0, len(candidates))
	for _, sha := range candidates {
		if _, live := stillReferenced[sha]; live {
			continue
		}
		keys = append(keys, storage.AutomationArtifactObjectKey(sha))
	}
	return keys, nil
}

func (s *AutomationStore) pruneExpiredAutomationCaches(ctx context.Context, now time.Time) ([]string, error) {
	var candidates []expiredAutomationCacheCandidate
	if s.objects != nil {
		var err error
		candidates, err = querySlice(ctx, s.db, func(rows *sql.Rows) (expiredAutomationCacheCandidate, error) {
			var c expiredAutomationCacheCandidate
			err := rows.Scan(&c.accountID, &c.accountSlug, &c.sha256)
			return c, err
		}, `
			select distinct c.account_id, accounts.slug, c.sha256
			from automation_caches c
			join accounts on accounts.id = c.account_id
			where c.expires_at < $1 and c.sha256 <> ''
		`, now)
		if err != nil {
			return nil, err
		}
	}
	if _, err := s.db.ExecContext(ctx, `delete from automation_caches where expires_at < $1`, now); err != nil {
		return nil, err
	}
	if s.objects == nil || len(candidates) == 0 {
		return nil, nil
	}

	type accountCacheGroup struct {
		slug string
		shas []string
		seen map[string]struct{}
	}
	byAccount := make(map[string]*accountCacheGroup)
	for _, c := range candidates {
		if strings.TrimSpace(c.accountID) == "" || strings.TrimSpace(c.accountSlug) == "" || strings.TrimSpace(c.sha256) == "" {
			continue
		}
		g, ok := byAccount[c.accountID]
		if !ok {
			g = &accountCacheGroup{
				slug: c.accountSlug,
				seen: make(map[string]struct{}),
			}
			byAccount[c.accountID] = g
		}
		if _, dup := g.seen[c.sha256]; dup {
			continue
		}
		g.seen[c.sha256] = struct{}{}
		g.shas = append(g.shas, c.sha256)
	}

	accountIDs := make([]string, 0, len(byAccount))
	for accountID := range byAccount {
		accountIDs = append(accountIDs, accountID)
	}
	sort.Strings(accountIDs)

	var keys []string
	for _, accountID := range accountIDs {
		g := byAccount[accountID]
		stillReferenced := make(map[string]struct{}, len(g.shas))
		for start := 0; start < len(g.shas); start += automationPruneSQLInChunkSize {
			end := start + automationPruneSQLInChunkSize
			if end > len(g.shas) {
				end = len(g.shas)
			}
			inSQL, inArgs := inClauseStrings(2, g.shas[start:end])
			args := append([]any{accountID}, inArgs...)
			liveSHAs, err := querySlice(ctx, s.db, scanString,
				`select distinct sha256 from automation_caches where account_id = $1 and sha256 in (`+inSQL+`)`,
				args...,
			)
			if err != nil {
				return nil, err
			}
			for _, sha := range liveSHAs {
				stillReferenced[sha] = struct{}{}
			}
		}
		for _, sha := range g.shas {
			if _, live := stillReferenced[sha]; live {
				continue
			}
			keys = append(keys, storage.AutomationCacheObjectKey(g.slug, sha))
		}
	}
	return keys, nil
}

func deleteAutomationObjectKeys(ctx context.Context, objects objectstore.Store, keys []string) {
	if objects == nil || len(keys) == 0 {
		return
	}
	uniqueKeys := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" || key == storage.EmptyObjectKeySentinel {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		uniqueKeys = append(uniqueKeys, key)
	}
	if len(uniqueKeys) == 0 {
		return
	}

	if batchDeleter, ok := objects.(storage.ObjectBatchDeleter); ok {
		for start := 0; start < len(uniqueKeys); start += storage.DefaultObjectGCBatchDeleteLimit {
			if ctx.Err() != nil {
				return
			}
			end := start + storage.DefaultObjectGCBatchDeleteLimit
			if end > len(uniqueKeys) {
				end = len(uniqueKeys)
			}
			chunk := uniqueKeys[start:end]
			if err := batchDeleter.DeleteBatch(ctx, chunk); err != nil {
				slog.Warn("automation prune batch object delete failed; falling back to per-key delete",
					"keys", len(chunk), "error", err)
				for _, key := range chunk {
					if ctx.Err() != nil {
						return
					}
					if derr := objects.Delete(ctx, key); derr != nil && !isAutomationObjectNotFound(derr) {
						slog.Warn("automation prune object delete failed", "key", key, "error", derr)
					}
				}
			}
		}
		return
	}

	for _, key := range uniqueKeys {
		if ctx.Err() != nil {
			return
		}
		if err := objects.Delete(ctx, key); err != nil && !isAutomationObjectNotFound(err) {
			slog.Warn("automation prune object delete failed", "key", key, "error", err)
		}
	}
}

func isAutomationObjectNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "nosuchkey")
}
