-- Per-patchset CI compute approval for external proposers on public slices.
-- Authorizes CI checks, folder automations, and draft branch mirroring for a
-- specific patchset without granting standing contributor role or folder secrets.

CREATE TABLE IF NOT EXISTS patchset_ci_allowances (
    changeset_id text NOT NULL,
    patchset_id text NOT NULL,
    allowed_by_subject_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    acting_subject_id text DEFAULT ''::text NOT NULL,
    controller_subject_id text DEFAULT ''::text NOT NULL,
    key_id text DEFAULT ''::text NOT NULL,
    daemon_id text DEFAULT ''::text NOT NULL,
    conversation_id text DEFAULT ''::text NOT NULL,
    PRIMARY KEY (changeset_id, patchset_id),
    CONSTRAINT patchset_ci_allowances_allowed_by_subject_id_fkey
        FOREIGN KEY (allowed_by_subject_id) REFERENCES subjects(id),
    CONSTRAINT patchset_ci_allowances_changeset_id_fkey
        FOREIGN KEY (changeset_id) REFERENCES changesets(id) ON DELETE CASCADE
);
