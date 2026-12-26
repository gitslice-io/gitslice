-- Covering indexes on (account_id, entity_id) for the composite foreign keys
-- from current_path_entities and commit_entity_changes to fs_entities.
-- Without these indexes (all existing indexes lead with target_ref), deleting
-- orphan rows from fs_entities during RebuildDerivedIndexes forces PostgreSQL
-- to sequentially scan both tables for every deleted entity.

CREATE INDEX IF NOT EXISTS idx_current_path_entities_account_entity
    ON current_path_entities (account_id, entity_id);

CREATE INDEX IF NOT EXISTS idx_commit_entity_changes_account_entity
    ON commit_entity_changes (account_id, entity_id);
