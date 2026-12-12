-- Phase 1 Software Factory reactive triggers: issue_id on event log,
-- cron automation schedules, and registered inbound webhook endpoints.

ALTER TABLE webhook_events
    ADD COLUMN issue_id VARCHAR(96) NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS automation_schedules (
    account VARCHAR(255) NOT NULL,
    folder VARCHAR(512) NOT NULL,
    automation_id VARCHAR(255) NOT NULL,
    cron_expr VARCHAR(128) NOT NULL,
    timezone VARCHAR(64) NOT NULL DEFAULT 'UTC',
    next_fire_at DATETIME(6) NOT NULL,
    last_fired_at DATETIME(6) NULL,
    definition_commit_id VARCHAR(128) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account, automation_id),
    INDEX idx_automation_schedules_next_fire (next_fire_at ASC),
    INDEX idx_automation_schedules_folder (account, folder(255))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS inbound_webhooks (
    account VARCHAR(255) NOT NULL,
    folder VARCHAR(512) NOT NULL,
    automation_id VARCHAR(255) NOT NULL,
    secret_name VARCHAR(128) NOT NULL,
    signature_header VARCHAR(128) NOT NULL,
    signature_scheme VARCHAR(32) NOT NULL DEFAULT 'hmac-sha256',
    definition_commit_id VARCHAR(128) NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (account, automation_id),
    INDEX idx_inbound_webhooks_folder (account, folder(255))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
