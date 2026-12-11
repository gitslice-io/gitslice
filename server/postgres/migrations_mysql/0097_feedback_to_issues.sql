-- Migrate any legacy feedback rows into issues on the public gitslice/gitslice
-- slice and retire the dedicated feedback table.

CREATE TABLE IF NOT EXISTS feedback (
    id VARCHAR(255) NOT NULL,
    subject_id VARCHAR(255) NOT NULL,
    account VARCHAR(255) NOT NULL DEFAULT '',
    body LONGTEXT NOT NULL,
    category VARCHAR(255) NOT NULL DEFAULT 'other',
    context JSON,
    status VARCHAR(255) NOT NULL DEFAULT 'open',
    resolution LONGTEXT,
    resolved_by VARCHAR(255) NOT NULL DEFAULT '',
    resolved_at DATETIME(6),
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

INSERT IGNORE INTO issues (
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
    COALESCE(NULLIF(LEFT(TRIM(SUBSTRING_INDEX(f.body, '\n', 1)), 120), ''), 'Feedback'),
    CASE
        WHEN f.context IS NOT NULL AND CAST(f.context AS CHAR) <> '{}' AND CAST(f.context AS CHAR) <> ''
            THEN CONCAT(f.body, '\n\n---\nContext: `', CAST(f.context AS CHAR), '`')
        ELSE f.body
    END,
    CASE WHEN f.status = 'resolved' THEN 'closed' ELSE 'open' END,
    f.subject_id,
    CONCAT('["feedback","', COALESCE(NULLIF(LOWER(TRIM(f.category)), ''), 'other'), '"]'),
    '[]',
    COALESCE(f.resolved_by, ''),
    '',
    f.resolved_at,
    f.created_at,
    COALESCE(f.resolved_at, f.created_at)
FROM feedback f
JOIN (
    SELECT
        s.id AS slice_id,
        COALESCE(m.max_num, 0) AS base_number
    FROM slices s
    JOIN accounts a ON a.id = s.account_id
    LEFT JOIN (
        SELECT slice_id, MAX(number) AS max_num
        FROM issues
        GROUP BY slice_id
    ) m ON m.slice_id = s.id
    WHERE a.slug = 'gitslice' AND s.slug = 'gitslice' AND s.deleted_at IS NULL
    LIMIT 1
) target ON 1 = 1;

INSERT IGNORE INTO issue_comments (
    id,
    issue_id,
    author_subject_id,
    body,
    created_at,
    updated_at
)
SELECT
    CONCAT('ic_', f.id),
    f.id,
    COALESCE(NULLIF(TRIM(f.resolved_by), ''), f.subject_id),
    f.resolution,
    COALESCE(f.resolved_at, f.created_at),
    COALESCE(f.resolved_at, f.created_at)
FROM feedback f
JOIN issues i ON i.id = f.id
WHERE TRIM(COALESCE(f.resolution, '')) <> '';

DROP TABLE IF EXISTS feedback;
