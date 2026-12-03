package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/internal/storage"
)

func (s *AutomationStore) PutAutomationArtifact(ctx context.Context, artifact storage.AutomationArtifact) (*storage.AutomationArtifact, error) {
	id := strings.TrimSpace(artifact.ID)
	if id == "" {
		var err error
		if id, err = objectid.RandomID("art"); err != nil {
			return nil, err
		}
	}
	expiresAt := artifact.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = time.Now().UTC().Add(30 * 24 * time.Hour)
	}
	return inTx(ctx, s.db, func(tx *sql.Tx) (*storage.AutomationArtifact, error) {
		var accountID string
		err := tx.QueryRowContext(ctx, `select id from accounts where slug = $1`, artifact.Account).Scan(&accountID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, upsertDoUpdateValuesSQL(
			dialectForDB(s.db),
			"automation_artifacts",
			[]string{"id", "account_id", "run_id", "root_run_id", "folder", "name", "sha256", "size_bytes", "expires_at"},
			[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8", "$9"},
			[]string{"root_run_id", "name"},
			[]string{"run_id", "sha256", "size_bytes", "expires_at"},
			map[string]string{"created_at": "now()"},
		), id, accountID, artifact.RunID, artifact.RootRunID, artifact.Folder, artifact.Name, artifact.SHA256, artifact.SizeBytes, expiresAt); err != nil {
			return nil, err
		}
		var out storage.AutomationArtifact
		out.Account = artifact.Account
		if err := tx.QueryRowContext(ctx, `
			select id, run_id, root_run_id, folder, name, sha256, size_bytes, created_at, expires_at
			from automation_artifacts
			where root_run_id = $1 and name = $2
		`, artifact.RootRunID, artifact.Name).Scan(&out.ID, &out.RunID, &out.RootRunID, &out.Folder, &out.Name, &out.SHA256, &out.SizeBytes, &out.CreatedAt, &out.ExpiresAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, storage.ErrNotFound
			}
			return nil, err
		}
		return &out, nil
	})
}

func (s *AutomationStore) GetAutomationArtifact(ctx context.Context, rootRunID, name string) (*storage.AutomationArtifact, error) {
	row := s.db.QueryRowContext(ctx, `
		select a.id, accounts.slug, a.run_id, a.root_run_id, a.folder, a.name, a.sha256, a.size_bytes, a.created_at, a.expires_at
		from automation_artifacts a
		join accounts on accounts.id = a.account_id
		where a.root_run_id = $1 and a.name = $2 and a.expires_at > now()
	`, strings.TrimSpace(rootRunID), strings.TrimSpace(name))
	var out storage.AutomationArtifact
	if err := row.Scan(&out.ID, &out.Account, &out.RunID, &out.RootRunID, &out.Folder, &out.Name, &out.SHA256, &out.SizeBytes, &out.CreatedAt, &out.ExpiresAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	return &out, nil
}

func (s *AutomationStore) ListAutomationArtifacts(ctx context.Context, rootRunID string) ([]storage.AutomationArtifact, error) {
	rows, err := s.db.QueryContext(ctx, `
		select a.id, accounts.slug, a.run_id, a.root_run_id, a.folder, a.name, a.sha256, a.size_bytes, a.created_at, a.expires_at
		from automation_artifacts a
		join accounts on accounts.id = a.account_id
		where a.root_run_id = $1 and a.expires_at > now()
		order by a.name asc
	`, strings.TrimSpace(rootRunID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.AutomationArtifact
	for rows.Next() {
		var item storage.AutomationArtifact
		if err := rows.Scan(&item.ID, &item.Account, &item.RunID, &item.RootRunID, &item.Folder, &item.Name, &item.SHA256, &item.SizeBytes, &item.CreatedAt, &item.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *AutomationStore) PutAutomationCache(ctx context.Context, cache storage.AutomationCache) error {
	expiresAt := cache.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = time.Now().UTC().Add(14 * 24 * time.Hour)
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var accountID string
		err := tx.QueryRowContext(ctx, `select id from accounts where slug = $1`, cache.Account).Scan(&accountID)
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, upsertDoUpdateValuesSQL(
			dialectForDB(s.db),
			"automation_caches",
			[]string{"account_id", "folder", "cache_key", "sha256", "size_bytes", "updated_at", "expires_at"},
			[]string{"$1", "$2", "$3", "$4", "$5", "now()", "$6"},
			[]string{"account_id", "folder", "cache_key"},
			[]string{"sha256", "size_bytes", "expires_at"},
			map[string]string{"updated_at": "now()"},
		), accountID, cache.Folder, cache.Key, cache.SHA256, cache.SizeBytes, expiresAt)
		return err
	})
}

func (s *AutomationStore) LookupAutomationCache(ctx context.Context, account, folder, key string, restoreKeys []string) (*storage.AutomationCache, bool, error) {
	if key != "" {
		row := s.db.QueryRowContext(ctx, `
			select accounts.slug, c.folder, c.cache_key, c.sha256, c.size_bytes, c.updated_at, c.expires_at
			from automation_caches c
			join accounts on accounts.id = c.account_id
			where accounts.slug = $1 and c.folder = $2 and c.cache_key = $3 and c.expires_at > now()
		`, account, folder, key)
		var out storage.AutomationCache
		err := row.Scan(&out.Account, &out.Folder, &out.Key, &out.SHA256, &out.SizeBytes, &out.UpdatedAt, &out.ExpiresAt)
		if err == nil {
			return &out, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}
	for _, prefix := range restoreKeys {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			continue
		}
		escaped := escapeLikePrefix(prefix) + "%"
		row := s.db.QueryRowContext(ctx, `
			select accounts.slug, c.folder, c.cache_key, c.sha256, c.size_bytes, c.updated_at, c.expires_at
			from automation_caches c
			join accounts on accounts.id = c.account_id
			where accounts.slug = $1 and c.folder = $2 and c.cache_key like $3 escape '\' and c.expires_at > now()
			order by c.updated_at desc
			limit 1
		`, account, folder, escaped)
		var out storage.AutomationCache
		err := row.Scan(&out.Account, &out.Folder, &out.Key, &out.SHA256, &out.SizeBytes, &out.UpdatedAt, &out.ExpiresAt)
		if err == nil {
			return &out, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}
	return nil, false, storage.ErrNotFound
}

func (s *AutomationStore) ListQueuedRunnerRuns(ctx context.Context, account, runsOn string, limit int) ([]storage.AutomationRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	account = strings.TrimSpace(account)
	runsOn = strings.TrimSpace(runsOn)
	if runsOn == "" {
		return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
			where accounts.slug = $1 and automation_runs.runs_on <> '' and automation_runs.status = 'queued'
			order by automation_runs.created_at asc, automation_runs.id asc
			limit $2`, account, limit)
	}
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where accounts.slug = $1 and automation_runs.runs_on = $2 and automation_runs.status = 'queued'
		order by automation_runs.created_at asc, automation_runs.id asc
		limit $3`, account, runsOn, limit)
}

func escapeLikePrefix(prefix string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(prefix)
}
