-- Composite index supporting per-runner check throughput and latency rollups
-- (ListDaemons 24h summary and GetDaemonStats over 24h/7d/30d windows).
-- MySQL 8.0 / TiDB omit partial WHERE clauses.

CREATE INDEX check_runs_daemon_created_idx
    ON check_runs (daemon_id, created_at DESC);
