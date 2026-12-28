-- Support pausing Git mirrors without deleting their configuration and
-- dismissing active mirror alerts per failure category.

ALTER TABLE slice_git_mirrors
    ADD COLUMN IF NOT EXISTS paused boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS alert_dismissed_reason text NOT NULL DEFAULT ''::text,
    ADD COLUMN IF NOT EXISTS alert_dismissed_at timestamp with time zone;
