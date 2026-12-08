-- Speed up path-scoped blame snapshot lookups across commit pages.
CREATE INDEX IF NOT EXISTS blame_snapshots_path_commit_idx
    ON blame_snapshots (path, commit_id);
