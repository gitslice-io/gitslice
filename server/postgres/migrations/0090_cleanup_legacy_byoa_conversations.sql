-- Remove deprecated Bring-Your-Own-Agent (BYOA) conversation tables, legacy
-- patchsets authoring_conversation columns, and orphaned per-conversation
-- API keys and attribution pointers. Scoped coding-agent conversations now
-- live in patchset_conversations + ObjectStore (0089_patchset_conversations.sql).

DROP TABLE IF EXISTS agent_conversation_events;
DROP TABLE IF EXISTS agent_conversations;

DROP INDEX IF EXISTS patchsets_conversation_idx;
ALTER TABLE patchsets DROP COLUMN IF EXISTS authoring_conversation_id;
ALTER TABLE patchsets DROP COLUMN IF EXISTS authoring_conversation_seq;

DELETE FROM api_keys WHERE conversation_id <> '' AND parent_key_id IS NOT NULL;
DELETE FROM api_keys WHERE conversation_id <> '';

UPDATE changesets SET conversation_id = '' WHERE conversation_id <> '';
UPDATE changesets SET submitted_conversation_id = '' WHERE submitted_conversation_id <> '';
UPDATE patchsets SET conversation_id = '' WHERE conversation_id <> '';
UPDATE approvals SET conversation_id = '' WHERE conversation_id <> '';
UPDATE patchset_secret_allowances SET conversation_id = '' WHERE conversation_id <> '';
UPDATE patchset_ci_allowances SET conversation_id = '' WHERE conversation_id <> '';
UPDATE slice_tags SET conversation_id = '' WHERE conversation_id <> '';
