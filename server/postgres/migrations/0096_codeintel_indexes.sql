-- Slice-scoped Code Intelligence (SCIP) index metadata pointing to
-- content-addressed ObjectStore shards.

CREATE TABLE IF NOT EXISTS codeintel_indexes (
    id text PRIMARY KEY,
    slice_id text NOT NULL,
    account text NOT NULL DEFAULT ''::text,
    slice_name text NOT NULL DEFAULT ''::text,
    commit_id text NOT NULL,
    indexer_name text NOT NULL DEFAULT ''::text,
    indexer_version text NOT NULL DEFAULT ''::text,
    root_object_key text NOT NULL,
    document_count integer NOT NULL DEFAULT 0,
    symbol_count integer NOT NULL DEFAULT 0,
    occurrence_count integer NOT NULL DEFAULT 0,
    size_bytes bigint NOT NULL DEFAULT 0,
    uploaded_by_subject_id text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_codeintel_indexes_slice_commit
    ON codeintel_indexes (slice_id, commit_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_codeintel_indexes_slice_created
    ON codeintel_indexes (slice_id, created_at DESC, id DESC);
