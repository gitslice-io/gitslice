package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func escapeSQLLike(s string) string {
	s = strings.ReplaceAll(s, "!", "!!")
	s = strings.ReplaceAll(s, "%", "!%")
	s = strings.ReplaceAll(s, "_", "!_")
	return s
}

func marshalStringSliceJSON(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func unmarshalStringSliceJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

// ReplaceFolderAutomationProjection atomically replaces all projected catalog
// definitions, triggers, checks, problems, schedules, and inbound webhooks for
// (proj.Account, proj.Folder) in one transaction guarded by any expected
// authoritative account ref in ctx.
func (s *AutomationStore) ReplaceFolderAutomationProjection(ctx context.Context, proj storage.FolderAutomationProjection) error {
	account := strings.TrimSpace(proj.Account)
	folder := strings.TrimRight(strings.TrimSpace(proj.Folder), "/")
	if account == "" || folder == "" {
		return nil
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	d := dialectForDB(s.db)

	_, err := inTx(ctx, s.db, func(tx *sql.Tx) (struct{}, error) {
		if err := verifyExpectedAccountRefFromContextTx(ctx, tx, s.db, account); err != nil {
			return struct{}{}, err
		}

		var accountID string
		if err := tx.QueryRowContext(ctx, `select id from accounts where slug = $1`, account).Scan(&accountID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return struct{}{}, err
		}

		// Clear existing folder catalog projection rows before inserting the new snapshot.
		for _, stmt := range []string{
			`delete from automation_definition_triggers where account = $1 and folder = $2`,
			`delete from automation_definition_checks where account = $1 and folder = $2`,
			`delete from automation_definition_problems where account = $1 and folder = $2`,
			`delete from automation_definitions where account = $1 and folder = $2`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, account, folder); err != nil {
				return struct{}{}, err
			}
		}

		defUpsert := upsertDoUpdateValuesSQL(
			d,
			"automation_definitions",
			[]string{
				"account", "account_id", "automation_id", "name", "folder", "config_file",
				"source_origin", "display_name", "description",
				"target_slice_id", "target_slice_handle", "target_slice_version", "binding_status",
				"action_kind", "runs_on_json", "filter_json", "paths_json", "refs_json",
				"concurrency", "timeout_ms", "retry",
				"has_inputs", "has_manual", "has_schedule", "is_check_producer", "is_required",
				"cron_expr", "timezone", "enabled", "source_ref", "definition_commit", "config_hash", "updated_at",
			},
			[]string{
				"$1", "$2", "$3", "$4", "$5", "$6",
				"$7", "$8", "$9",
				"$10", "$11", "$12", "$13",
				"$14", "$15", "$16", "$17", "$18",
				"$19", "$20", "$21",
				"$22", "$23", "$24", "$25", "$26",
				"$27", "$28", "$29", "$30", "$31", "$32", "$33",
			},
			[]string{"account", "automation_id"},
			[]string{
				"account_id", "name", "folder", "config_file",
				"source_origin", "display_name", "description",
				"target_slice_id", "target_slice_handle", "target_slice_version", "binding_status",
				"action_kind", "runs_on_json", "filter_json", "paths_json", "refs_json",
				"concurrency", "timeout_ms", "retry",
				"has_inputs", "has_manual", "has_schedule", "is_check_producer", "is_required",
				"cron_expr", "timezone", "enabled", "source_ref", "definition_commit", "config_hash", "updated_at",
			},
			nil,
		)
		trigUpsert := upsertDoNothingValuesSQL(
			d,
			"automation_definition_triggers",
			[]string{"account", "automation_id", "folder", "event_kind"},
			[]string{"$1", "$2", "$3", "$4"},
			[]string{"account", "automation_id", "event_kind"},
		)
		checkUpsert := upsertDoUpdateValuesSQL(
			d,
			"automation_definition_checks",
			[]string{"account", "automation_id", "folder", "check_name", "required"},
			[]string{"$1", "$2", "$3", "$4", "$5"},
			[]string{"account", "automation_id", "check_name"},
			[]string{"folder", "required"},
			nil,
		)
		probUpsert := upsertDoUpdateValuesSQL(
			d,
			"automation_definition_problems",
			[]string{"account", "problem_key", "folder", "config_file", "name", "message", "definition_commit", "updated_at"},
			[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8"},
			[]string{"account", "problem_key"},
			[]string{"folder", "config_file", "name", "message", "definition_commit", "updated_at"},
			nil,
		)

		for _, def := range proj.Definitions {
			autoID := strings.TrimSpace(def.AutomationID)
			if autoID == "" {
				continue
			}
			defAccountID := strings.TrimSpace(def.AccountID)
			if defAccountID == "" {
				defAccountID = accountID
			}
			origin := strings.TrimSpace(def.SourceOrigin)
			if origin == "" {
				origin = "automations"
			}
			filterJSON := strings.TrimSpace(def.FilterJSON)
			if filterJSON == "" {
				filterJSON = "{}"
			}
			if _, err := tx.ExecContext(ctx, defUpsert,
				account, defAccountID, autoID, strings.TrimSpace(def.Name), folder, strings.TrimSpace(def.ConfigFile),
				origin, strings.TrimSpace(def.DisplayName), strings.TrimSpace(def.Description),
				strings.TrimSpace(def.TargetSliceID), strings.TrimSpace(def.TargetSliceHandle), def.TargetSliceVersion, strings.TrimSpace(def.BindingStatus),
				strings.TrimSpace(def.ActionKind), marshalStringSliceJSON(def.RunsOn), filterJSON, marshalStringSliceJSON(def.Paths), marshalStringSliceJSON(def.Refs),
				strings.TrimSpace(def.Concurrency), def.TimeoutMs, def.Retry,
				def.HasInputs, def.HasManual, def.HasSchedule, def.IsCheckProducer, def.IsRequired,
				strings.TrimSpace(def.CronExpr), strings.TrimSpace(def.Timezone), def.Enabled, strings.TrimSpace(def.SourceRef), strings.TrimSpace(def.DefinitionCommit), strings.TrimSpace(def.ConfigHash), now,
			); err != nil {
				return struct{}{}, err
			}

			for _, ev := range def.Triggers {
				ev = strings.TrimSpace(ev)
				if ev == "" {
					continue
				}
				if _, err := tx.ExecContext(ctx, trigUpsert, account, autoID, folder, ev); err != nil {
					return struct{}{}, err
				}
			}
			for _, chk := range def.Checks {
				chkName := strings.TrimSpace(chk.CheckName)
				if chkName == "" {
					continue
				}
				if _, err := tx.ExecContext(ctx, checkUpsert, account, autoID, folder, chkName, chk.Required); err != nil {
					return struct{}{}, err
				}
			}
		}

		for _, prob := range proj.Problems {
			msg := strings.TrimSpace(prob.Message)
			if msg == "" {
				continue
			}
			key := strings.TrimSpace(prob.ProblemKey)
			if key == "" {
				key = storage.AutomationProblemKey(folder, prob.ConfigFile, prob.Name, msg)
			}
			if _, err := tx.ExecContext(ctx, probUpsert,
				account, key, folder, strings.TrimSpace(prob.ConfigFile), strings.TrimSpace(prob.Name), msg, strings.TrimSpace(prob.DefinitionCommit), now,
			); err != nil {
				return struct{}{}, err
			}
		}

		if err := syncFolderSchedulesTx(ctx, tx, d, account, folder, proj.Schedules, now); err != nil {
			return struct{}{}, err
		}
		if err := syncFolderInboundWebhooksTx(ctx, tx, d, account, folder, proj.Webhooks, now); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
	return err
}

func (s *AutomationStore) ListAutomationDefinitions(ctx context.Context, filter storage.AutomationDefinitionFilter) ([]storage.AutomationDefinitionRecord, error) {
	account := strings.TrimSpace(filter.Account)
	if account == "" {
		return nil, nil
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}

	var (
		clauses []string
		args    []any
	)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	clauses = append(clauses, "d.account = "+nextArg(account))
	if !filter.IncludeDisabled {
		clauses = append(clauses, "d.enabled = true")
	}
	if folder := strings.TrimRight(strings.TrimSpace(filter.Folder), "/"); folder != "" {
		clauses = append(clauses, "d.folder = "+nextArg(folder))
	}
	if prefix := strings.TrimRight(strings.TrimSpace(filter.FolderPrefix), "/"); prefix != "" {
		pEq := nextArg(prefix)
		pLike := nextArg(escapeSQLLike(prefix) + "/%")
		clauses = append(clauses, fmt.Sprintf("(d.folder = %s or d.folder like %s escape '!')", pEq, pLike))
	}
	sliceID := strings.TrimSpace(filter.TargetSliceID)
	sliceHandle := strings.TrimSpace(filter.TargetSliceHandle)
	switch {
	case sliceID != "" && sliceHandle != "":
		clauses = append(clauses, fmt.Sprintf("(d.target_slice_id = %s or lower(d.target_slice_handle) = %s)", nextArg(sliceID), nextArg(strings.ToLower(sliceHandle))))
	case sliceID != "":
		clauses = append(clauses, "d.target_slice_id = "+nextArg(sliceID))
	case sliceHandle != "":
		clauses = append(clauses, "lower(d.target_slice_handle) = "+nextArg(strings.ToLower(sliceHandle)))
	}
	if len(filter.TargetSliceIDs) > 0 {
		var cleanIDs []string
		seenID := map[string]struct{}{}
		for _, id := range filter.TargetSliceIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, dup := seenID[id]; dup {
				continue
			}
			seenID[id] = struct{}{}
			cleanIDs = append(cleanIDs, id)
		}
		if len(cleanIDs) > 0 {
			placeholders := make([]string, len(cleanIDs))
			for i, id := range cleanIDs {
				placeholders[i] = nextArg(id)
			}
			clauses = append(clauses, "d.target_slice_id in ("+strings.Join(placeholders, ", ")+")")
		}
	}
	if trigger := strings.TrimSpace(filter.Trigger); trigger != "" {
		tArg := nextArg(trigger)
		clauses = append(clauses, fmt.Sprintf("exists (select 1 from automation_definition_triggers t where t.account = d.account and t.automation_id = d.automation_id and t.event_kind = %s)", tArg))
	}
	if filter.HasSchedule != nil {
		clauses = append(clauses, "d.has_schedule = "+nextArg(*filter.HasSchedule))
	}
	if filter.HasManual != nil {
		clauses = append(clauses, "d.has_manual = "+nextArg(*filter.HasManual))
	}
	if filter.IsCheck != nil {
		clauses = append(clauses, "d.is_check_producer = "+nextArg(*filter.IsCheck))
	}
	if q := strings.TrimSpace(filter.Query); q != "" {
		pat := nextArg("%" + escapeSQLLike(strings.ToLower(q)) + "%")
		clauses = append(clauses, fmt.Sprintf("(lower(d.automation_id) like %s escape '!' or lower(d.display_name) like %s escape '!' or lower(d.description) like %s escape '!' or lower(d.folder) like %s escape '!')", pat, pat, pat, pat))
	}
	if after := strings.TrimSpace(filter.AfterAutomationID); after != "" {
		clauses = append(clauses, "d.automation_id > "+nextArg(after))
	}
	limitArg := nextArg(limit)

	query := `
		select d.account, d.account_id, d.automation_id, d.name, d.folder, d.config_file,
		       d.source_origin, d.display_name, d.description,
		       d.target_slice_id, d.target_slice_handle, d.target_slice_version, d.binding_status,
		       d.action_kind, d.runs_on_json, d.filter_json, d.paths_json, d.refs_json,
		       d.concurrency, d.timeout_ms, d.retry,
		       d.has_inputs, d.has_manual, d.has_schedule, d.is_check_producer, d.is_required,
		       d.cron_expr, d.timezone, d.enabled, d.source_ref, d.definition_commit, d.config_hash, d.updated_at,
		       s.next_fire_at, s.last_fired_at
		from automation_definitions d
		left join automation_schedules s
		  on s.account = d.account and s.automation_id = d.automation_id
		where ` + strings.Join(clauses, " and ") + `
		order by d.automation_id asc
		limit ` + limitArg

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		out   []storage.AutomationDefinitionRecord
		ids   []string
		byIdx = map[string]int{}
	)
	for rows.Next() {
		var (
			rec                             storage.AutomationDefinitionRecord
			runsOnJSON, pathsJSON, refsJSON string
			nextFire, lastFired             sql.NullTime
		)
		if err := rows.Scan(
			&rec.Account, &rec.AccountID, &rec.AutomationID, &rec.Name, &rec.Folder, &rec.ConfigFile,
			&rec.SourceOrigin, &rec.DisplayName, &rec.Description,
			&rec.TargetSliceID, &rec.TargetSliceHandle, &rec.TargetSliceVersion, &rec.BindingStatus,
			&rec.ActionKind, &runsOnJSON, &rec.FilterJSON, &pathsJSON, &refsJSON,
			&rec.Concurrency, &rec.TimeoutMs, &rec.Retry,
			&rec.HasInputs, &rec.HasManual, &rec.HasSchedule, &rec.IsCheckProducer, &rec.IsRequired,
			&rec.CronExpr, &rec.Timezone, &rec.Enabled, &rec.SourceRef, &rec.DefinitionCommit, &rec.ConfigHash, &rec.UpdatedAt,
			&nextFire, &lastFired,
		); err != nil {
			return nil, err
		}
		rec.RunsOn = unmarshalStringSliceJSON(runsOnJSON)
		rec.Paths = unmarshalStringSliceJSON(pathsJSON)
		rec.Refs = unmarshalStringSliceJSON(refsJSON)
		if nextFire.Valid {
			rec.NextFireAt = nextFire.Time.UTC()
		}
		if lastFired.Valid {
			rec.LastFiredAt = lastFired.Time.UTC()
		}
		byIdx[rec.AutomationID] = len(out)
		ids = append(ids, rec.AutomationID)
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	// Hydrate normalized triggers and checks in chunks.
	const chunkSize = 200
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		inSQL, inArgs := inClauseStrings(2, batch)
		qArgs := append([]any{account}, inArgs...)

		tRows, err := s.db.QueryContext(ctx, `
			select automation_id, event_kind
			from automation_definition_triggers
			where account = $1 and automation_id in (`+inSQL+`)
			order by automation_id asc, event_kind asc
		`, qArgs...)
		if err != nil {
			return nil, err
		}
		for tRows.Next() {
			var aid, ev string
			if err := tRows.Scan(&aid, &ev); err != nil {
				_ = tRows.Close()
				return nil, err
			}
			if idx, ok := byIdx[aid]; ok {
				out[idx].Triggers = append(out[idx].Triggers, ev)
			}
		}
		if err := tRows.Err(); err != nil {
			_ = tRows.Close()
			return nil, err
		}
		_ = tRows.Close()

		cRows, err := s.db.QueryContext(ctx, `
			select automation_id, folder, check_name, required
			from automation_definition_checks
			where account = $1 and automation_id in (`+inSQL+`)
			order by automation_id asc, check_name asc
		`, qArgs...)
		if err != nil {
			return nil, err
		}
		for cRows.Next() {
			var chk storage.AutomationDefinitionCheck
			chk.Account = account
			if err := cRows.Scan(&chk.AutomationID, &chk.Folder, &chk.CheckName, &chk.Required); err != nil {
				_ = cRows.Close()
				return nil, err
			}
			if idx, ok := byIdx[chk.AutomationID]; ok {
				out[idx].Checks = append(out[idx].Checks, chk)
			}
		}
		if err := cRows.Err(); err != nil {
			_ = cRows.Close()
			return nil, err
		}
		_ = cRows.Close()
	}

	return out, nil
}

func (s *AutomationStore) ListAutomationDefinitionProblems(ctx context.Context, account, folder, folderPrefix string) ([]storage.AutomationDefinitionProblem, error) {
	account = strings.TrimSpace(account)
	if account == "" {
		return nil, nil
	}
	var (
		clauses []string
		args    []any
	)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	clauses = append(clauses, "account = "+nextArg(account))
	if f := strings.TrimRight(strings.TrimSpace(folder), "/"); f != "" {
		clauses = append(clauses, "folder = "+nextArg(f))
	}
	if p := strings.TrimRight(strings.TrimSpace(folderPrefix), "/"); p != "" {
		pEq := nextArg(p)
		pLike := nextArg(escapeSQLLike(p) + "/%")
		clauses = append(clauses, fmt.Sprintf("(folder = %s or folder like %s escape '!')", pEq, pLike))
	}

	rows, err := s.db.QueryContext(ctx, `
		select account, problem_key, folder, config_file, name, message, definition_commit, updated_at
		from automation_definition_problems
		where `+strings.Join(clauses, " and ")+`
		order by folder asc, config_file asc, name asc, problem_key asc
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []storage.AutomationDefinitionProblem
	for rows.Next() {
		var p storage.AutomationDefinitionProblem
		if err := rows.Scan(&p.Account, &p.ProblemKey, &p.Folder, &p.ConfigFile, &p.Name, &p.Message, &p.DefinitionCommit, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// LatestAutomationRunSummaries queries the latest top-level (parent_run_id = ”)
// run per automation_id ordered by (created_at DESC, id DESC) without reading
// or hydrating offloaded spec/data blobs.
func (s *AutomationStore) LatestAutomationRunSummaries(ctx context.Context, account string, automationIDs []string) (map[string]storage.AutomationRunSummary, error) {
	account = strings.TrimSpace(account)
	if account == "" || len(automationIDs) == 0 {
		return nil, nil
	}
	unique := make([]string, 0, len(automationIDs))
	seen := make(map[string]struct{}, len(automationIDs))
	for _, id := range automationIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil, nil
	}
	sort.Strings(unique)

	out := make(map[string]storage.AutomationRunSummary, len(unique))
	const chunkSize = 200
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		batch := unique[start:end]
		inSQL, inArgs := inClauseStrings(2, batch)
		args := append([]any{account}, inArgs...)

		rows, err := s.db.QueryContext(ctx, `
			select id, account_slug, automation_id, folder, action, event_kind, status,
			       changeset_id, commit_id, triggered_by, triggered_by_kind, error,
			       created_at, started_at, finished_at, is_preview
			from (
				select automation_runs.id,
				       accounts.slug as account_slug,
				       automation_runs.automation_id,
				       automation_runs.folder,
				       automation_runs.action,
				       automation_runs.event_kind,
				       automation_runs.status,
				       automation_runs.changeset_id,
				       automation_runs.commit_id,
				       automation_runs.triggered_by,
				       automation_runs.triggered_by_kind,
				       coalesce(automation_runs.error, '') as error,
				       automation_runs.created_at,
				       automation_runs.started_at,
				       automation_runs.finished_at,
				       automation_runs.is_preview,
				       row_number() over (
				           partition by automation_runs.automation_id
				           order by automation_runs.created_at desc, automation_runs.id desc
				       ) as rn
				from automation_runs
				join accounts on accounts.id = automation_runs.account_id
				where automation_runs.parent_run_id = ''
				  and accounts.slug = $1
				  and automation_runs.automation_id in (`+inSQL+`)
			) ranked
			where rn = 1
		`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				sum               storage.AutomationRunSummary
				started, finished sql.NullTime
			)
			if err := rows.Scan(
				&sum.ID, &sum.Account, &sum.AutomationID, &sum.Folder, &sum.Action, &sum.EventKind, &sum.Status,
				&sum.ChangesetID, &sum.CommitID, &sum.TriggeredBy, &sum.TriggeredByKind, &sum.Error,
				&sum.CreatedAt, &started, &finished, &sum.IsPreview,
			); err != nil {
				_ = rows.Close()
				return nil, err
			}
			sum.CreatedAt = sum.CreatedAt.UTC()
			if started.Valid {
				sum.StartedAt = started.Time.UTC()
			}
			if finished.Valid {
				sum.FinishedAt = finished.Time.UTC()
			}
			out[sum.AutomationID] = sum
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}
