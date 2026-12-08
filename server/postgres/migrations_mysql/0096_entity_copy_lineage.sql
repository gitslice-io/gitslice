-- Track copy/extraction lineage on fs_entities so file history and blame can
-- follow copied or two-phase-extracted files back through their source entity
-- strictly before the copy commit timestamp.

ALTER TABLE fs_entities ADD COLUMN parent_account_id VARCHAR(96);
ALTER TABLE fs_entities ADD COLUMN parent_entity_id VARCHAR(80);
ALTER TABLE fs_entities ADD COLUMN parent_cutoff_at DATETIME(6);
CREATE INDEX idx_fs_entities_parent ON fs_entities (parent_account_id, parent_entity_id);
