-- Retention pruning indexes for bounded operational SQL cleanup in CompactSQLStorage
-- (sessions, notifications, check_runs, check_results, blame_snapshots).
-- MySQL 8.0 / TiDB omit CREATE INDEX IF NOT EXISTS and partial WHERE clauses.

CREATE INDEX idx_sessions_expires_at
    ON sessions (expires_at);

CREATE INDEX idx_notifications_created_at
    ON notifications (created_at, read_at);

CREATE INDEX idx_check_runs_finished_at
    ON check_runs (finished_at, updated_at);

CREATE INDEX idx_check_runs_superseded_by_run_id
    ON check_runs (superseded_by_run_id);

CREATE INDEX idx_check_results_updated_at
    ON check_results (updated_at);

CREATE INDEX idx_blame_snapshots_created_at
    ON blame_snapshots (created_at);
