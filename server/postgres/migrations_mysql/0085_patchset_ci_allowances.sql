-- Per-patchset CI compute approval for external proposers on public slices.
-- Authorizes CI checks, folder automations, and draft branch mirroring for a
-- specific patchset without granting standing contributor role or folder secrets.

CREATE TABLE IF NOT EXISTS patchset_ci_allowances (
    changeset_id VARCHAR(96) NOT NULL,
    patchset_id VARCHAR(255) NOT NULL,
    allowed_by_subject_id VARCHAR(96) NOT NULL,
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    acting_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    controller_subject_id VARCHAR(255) NOT NULL DEFAULT '',
    key_id VARCHAR(255) NOT NULL DEFAULT '',
    daemon_id VARCHAR(255) NOT NULL DEFAULT '',
    conversation_id VARCHAR(255) NOT NULL DEFAULT '',
    PRIMARY KEY (changeset_id, patchset_id),
    CONSTRAINT patchset_ci_allowances_allowed_by_subject_id_fkey
        FOREIGN KEY (allowed_by_subject_id) REFERENCES subjects (id),
    CONSTRAINT patchset_ci_allowances_changeset_id_fkey
        FOREIGN KEY (changeset_id) REFERENCES changesets (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
