-- Covering indexes on (account_id, entity_id) matching the PostgreSQL
-- migration 0111_entity_fk_indexes.sql for fs_entities foreign key checks and
-- account-scoped orphan entity cleanup during RebuildDerivedIndexes.

CREATE INDEX idx_current_path_entities_account_entity
    ON current_path_entities (account_id, entity_id);

CREATE INDEX idx_commit_entity_changes_account_entity
    ON commit_entity_changes (account_id, entity_id);
