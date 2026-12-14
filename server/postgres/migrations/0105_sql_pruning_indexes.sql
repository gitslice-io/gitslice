-- Retention pruning indexes for bounded operational SQL cleanup in CompactSQLStorage
-- (sessions, notifications, check_runs, check_results, blame_snapshots).

CREATE INDEX IF NOT EXISTS idx_sessions_expires_at
    ON sessions (expires_at);

CREATE INDEX IF NOT EXISTS idx_notifications_created_at
    ON notifications (created_at);

CREATE INDEX IF NOT EXISTS idx_notifications_read_created_at
    ON notifications (created_at)
    WHERE read_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_check_runs_finished_at
    ON check_runs (finished_at, updated_at);

CREATE INDEX IF NOT EXISTS idx_check_runs_superseded_by_run_id
    ON check_runs (superseded_by_run_id)
    WHERE superseded_by_run_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_check_results_updated_at
    ON check_results (updated_at);

CREATE INDEX IF NOT EXISTS idx_blame_snapshots_created_at
    ON blame_snapshots (created_at);
