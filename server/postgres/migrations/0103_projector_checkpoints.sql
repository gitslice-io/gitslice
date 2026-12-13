-- Durable commit-head watermarks for FileProjector SQL projections.
CREATE TABLE IF NOT EXISTS projector_checkpoints (
    projector_name text NOT NULL,
    ref text NOT NULL,
    schema_version integer NOT NULL DEFAULT 1,
    last_commit_id text NOT NULL DEFAULT ''::text,
    last_error text NOT NULL DEFAULT ''::text,
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (projector_name, ref)
);
