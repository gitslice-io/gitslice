-- Track copy/extraction lineage on fs_entities so file history and blame can
-- follow copied or two-phase-extracted files back through their source entity
-- strictly before the copy commit timestamp.

ALTER TABLE fs_entities
    ADD COLUMN IF NOT EXISTS parent_account_id text,
    ADD COLUMN IF NOT EXISTS parent_entity_id text,
    ADD COLUMN IF NOT EXISTS parent_cutoff_at timestamp with time zone;

CREATE INDEX IF NOT EXISTS idx_fs_entities_parent
    ON fs_entities (parent_account_id, parent_entity_id)
    WHERE parent_entity_id IS NOT NULL;

-- Idempotent backfill for files extracted out of /gitslice/src/<domain>/ into
-- standalone top-level /gitslice/<domain>/ slices via two-phase copy + delete.
-- Matches each extracted entity's initial 'added' path under /gitslice/<domain>/
-- to the latest prior file entity at /gitslice/src/<domain>/ strictly before
-- the extraction commit timestamp.
WITH extracted AS (
    SELECT
        e.account_id,
        e.entity_id,
        added.path AS added_path,
        '/gitslice/src/' || substring(added.path from length('/gitslice/') + 1) AS old_path,
        min(added.committed_at) AS created_committed_at
    FROM fs_entities e
    JOIN commit_entity_changes added
      ON added.target_ref = 'refs/global/main'
     AND added.account_id = e.account_id
     AND added.entity_id = e.entity_id
     AND added.kind = 'file'
     AND added.change_kind = 'added'
    WHERE e.kind = 'file'
      AND e.parent_entity_id IS NULL
      AND (
          added.path LIKE '/gitslice/core/%' OR
          added.path LIKE '/gitslice/vfs/%' OR
          added.path LIKE '/gitslice/client/%' OR
          added.path LIKE '/gitslice/web/%' OR
          added.path LIKE '/gitslice/workers/%' OR
          added.path LIKE '/gitslice/ops/%' OR
          added.path LIKE '/gitslice/plugins/%'
      )
    GROUP BY e.account_id, e.entity_id, added.path
),
old_candidates AS (
    SELECT
        ex.account_id,
        ex.entity_id,
        ex.created_committed_at,
        prev.account_id AS parent_account_id,
        prev.entity_id AS parent_entity_id,
        row_number() OVER (
            PARTITION BY ex.account_id, ex.entity_id
            ORDER BY max(prev.committed_at) DESC, prev.entity_id DESC
        ) AS rn
    FROM extracted ex
    JOIN commit_entity_changes prev
      ON prev.target_ref = 'refs/global/main'
     AND prev.account_id = ex.account_id
     AND prev.kind = 'file'
     AND prev.path = ex.old_path
     AND prev.entity_id <> ex.entity_id
     AND prev.committed_at < ex.created_committed_at
    GROUP BY ex.account_id, ex.entity_id, ex.created_committed_at, prev.account_id, prev.entity_id
)
UPDATE fs_entities e
SET parent_account_id = oc.parent_account_id,
    parent_entity_id = oc.parent_entity_id,
    parent_cutoff_at = oc.created_committed_at
FROM old_candidates oc
WHERE oc.rn = 1
  AND e.account_id = oc.account_id
  AND e.entity_id = oc.entity_id
  AND e.parent_entity_id IS NULL;
