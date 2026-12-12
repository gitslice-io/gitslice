-- Phase 1 Software Factory reactive triggers: issue_id on event log,
-- cron automation schedules, and registered inbound webhook endpoints.

ALTER TABLE webhook_events
    ADD COLUMN IF NOT EXISTS issue_id text NOT NULL DEFAULT ''::text;

CREATE TABLE IF NOT EXISTS automation_schedules (
    account text NOT NULL,
    folder text NOT NULL,
    automation_id text NOT NULL,
    cron_expr text NOT NULL,
    timezone text NOT NULL DEFAULT 'UTC'::text,
    next_fire_at timestamp with time zone NOT NULL,
    last_fired_at timestamp with time zone,
    definition_commit_id text NOT NULL DEFAULT ''::text,
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (account, automation_id)
);

CREATE INDEX IF NOT EXISTS idx_automation_schedules_next_fire
    ON automation_schedules (next_fire_at ASC);

CREATE INDEX IF NOT EXISTS idx_automation_schedules_folder
    ON automation_schedules (account, folder);

CREATE TABLE IF NOT EXISTS inbound_webhooks (
    account text NOT NULL,
    folder text NOT NULL,
    automation_id text NOT NULL,
    secret_name text NOT NULL,
    signature_header text NOT NULL,
    signature_scheme text NOT NULL DEFAULT 'hmac-sha256'::text,
    definition_commit_id text NOT NULL DEFAULT ''::text,
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (account, automation_id)
);

CREATE INDEX IF NOT EXISTS idx_inbound_webhooks_folder
    ON inbound_webhooks (account, folder);
