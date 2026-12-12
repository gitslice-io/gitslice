-- RFC 45 Phase 3A: Warm build-cache slices metadata and snapshot retention.

CREATE TABLE IF NOT EXISTS build_cache_snapshots (
    id text PRIMARY KEY,
    account text NOT NULL,
    slice_id text NOT NULL,
    slice_name text NOT NULL DEFAULT ''::text,
    mount_name text NOT NULL,
    cache_key text NOT NULL,
    scope text NOT NULL DEFAULT 'main'::text,
    root_tree_id text NOT NULL,
    total_bytes bigint NOT NULL DEFAULT 0,
    file_count bigint NOT NULL DEFAULT 0,
    retention_seconds bigint NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    changeset_id text NOT NULL DEFAULT ''::text,
    created_by_subject_id text NOT NULL DEFAULT ''::text,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    last_accessed_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_build_cache_snapshots_resolve
    ON build_cache_snapshots (slice_id, mount_name, scope, cache_key, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_build_cache_snapshots_scope_created
    ON build_cache_snapshots (slice_id, mount_name, scope, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_build_cache_snapshots_expires
    ON build_cache_snapshots (expires_at);
