-- Durable commit-head watermarks for FileProjector SQL projections.
CREATE TABLE IF NOT EXISTS projector_checkpoints (
    projector_name VARCHAR(128) NOT NULL,
    ref VARCHAR(255) NOT NULL,
    schema_version INT NOT NULL DEFAULT 1,
    last_commit_id VARCHAR(128) NOT NULL DEFAULT '',
    last_error VARCHAR(1024) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (projector_name, ref)
);
