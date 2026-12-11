-- Migrate any legacy feedback rows into issues on the public gitslice/gitslice
-- slice and retire the dedicated feedback table.

CREATE TABLE IF NOT EXISTS feedback (
    id text NOT NULL,
    subject_id text NOT NULL,
    account text DEFAULT ''::text NOT NULL,
    body text NOT NULL,
    category text DEFAULT 'other'::text NOT NULL,
    context jsonb DEFAULT '{}'::jsonb NOT NULL,
    status text DEFAULT 'open'::text NOT NULL,
    resolution text DEFAULT ''::text NOT NULL,
    resolved_by text DEFAULT ''::text NOT NULL,
    resolved_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

INSERT INTO issues (
    id,
    slice_id,
    account,
    slice_name,
    number,
    title,
    body,
    status,
    author_subject_id,
    labels,
    assignees,
    closed_by_subject_id,
    closed_by_changeset_id,
    closed_at,
    created_at,
    updated_at
)
SELECT
    f.id,
    target.slice_id,
    'gitslice',
    'gitslice',
    target.base_number + ROW_NUMBER() OVER (ORDER BY f.created_at ASC, f.id ASC),
    COALESCE(NULLIF(LEFT(BTRIM(SPLIT_PART(f.body, E'\n', 1)), 120), ''), 'Feedback'),
    CASE
        WHEN f.context IS NOT NULL AND f.context <> '{}'::jsonb
            THEN f.body || E'\n\n---\nContext: `' || f.context::text || '`'
        ELSE f.body
    END,
    CASE WHEN f.status = 'resolved' THEN 'closed' ELSE 'open' END,
    f.subject_id,
    jsonb_build_array('feedback', COALESCE(NULLIF(LOWER(BTRIM(f.category)), ''), 'other')),
    '[]'::jsonb,
    COALESCE(f.resolved_by, ''),
    '',
    f.resolved_at,
    f.created_at,
    COALESCE(f.resolved_at, f.created_at)
FROM feedback f
CROSS JOIN (
    SELECT
        s.id AS slice_id,
        COALESCE((SELECT MAX(i.number) FROM issues i WHERE i.slice_id = s.id), 0) AS base_number
    FROM slices s
    JOIN accounts a ON a.id = s.account_id
    WHERE a.slug = 'gitslice' AND s.slug = 'gitslice' AND s.deleted_at IS NULL
    LIMIT 1
) target
ON CONFLICT (id) DO NOTHING;

INSERT INTO issue_comments (
    id,
    issue_id,
    author_subject_id,
    body,
    created_at,
    updated_at
)
SELECT
    'ic_' || f.id,
    f.id,
    COALESCE(NULLIF(BTRIM(f.resolved_by), ''), f.subject_id),
    f.resolution,
    COALESCE(f.resolved_at, f.created_at),
    COALESCE(f.resolved_at, f.created_at)
FROM feedback f
JOIN issues i ON i.id = f.id
WHERE BTRIM(COALESCE(f.resolution, '')) <> ''
ON CONFLICT (id) DO NOTHING;

DROP TABLE IF EXISTS feedback;
