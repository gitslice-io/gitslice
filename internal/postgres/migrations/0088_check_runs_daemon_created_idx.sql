-- Composite index supporting per-runner check throughput and latency rollups
-- (ListDaemons 24h summary and GetDaemonStats over 24h/7d/30d windows).

CREATE INDEX IF NOT EXISTS check_runs_daemon_created_idx
    ON check_runs (daemon_id, created_at DESC)
    WHERE daemon_id IS NOT NULL;
