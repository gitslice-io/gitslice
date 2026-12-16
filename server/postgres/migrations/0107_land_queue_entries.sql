-- Durable multi-replica speculative land queue state.

CREATE TABLE IF NOT EXISTS land_queue_entries (
    id text PRIMARY KEY,
    account text NOT NULL,
    slice_name text NOT NULL,
    target_ref text NOT NULL,
    changeset_id text NOT NULL,
    expected_patchset_id text NOT NULL DEFAULT ''::text,
    edited_paths_json jsonb NOT NULL DEFAULT '[]'::jsonb,
    submitted_by text NOT NULL DEFAULT ''::text,
    state text NOT NULL,
    batch_id text NOT NULL DEFAULT ''::text,
    commit_id text NOT NULL DEFAULT ''::text,
    failure_reason text NOT NULL DEFAULT ''::text,
    last_error text NOT NULL DEFAULT ''::text,
    validation_attempts integer NOT NULL DEFAULT 0,
    infra_attempts integer NOT NULL DEFAULT 0,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    finished_at timestamp with time zone
);

CREATE INDEX IF NOT EXISTS idx_land_queue_entries_lane_state
    ON land_queue_entries (account, slice_name, target_ref, state, created_at);

CREATE INDEX IF NOT EXISTS idx_land_queue_entries_changeset
    ON land_queue_entries (changeset_id, created_at);

CREATE INDEX IF NOT EXISTS idx_land_queue_entries_finished_at
    ON land_queue_entries (finished_at)
    WHERE finished_at IS NOT NULL;
