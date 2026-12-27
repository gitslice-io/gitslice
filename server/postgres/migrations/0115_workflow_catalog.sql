-- Stage 2 workflow catalog projection (PostgreSQL):
--   - automation_definitions: current-state account-wide workflow catalog rows
--   - automation_definition_triggers: normalized event membership index
--   - automation_definition_checks: declared check names and required obligations
--   - automation_definition_problems: deterministic parse/duplicate diagnostics
--   - top-level automation_runs lookup indexes for latest-run rollups and cursor pagination

CREATE TABLE IF NOT EXISTS automation_definitions (
    account text NOT NULL,
    account_id text NOT NULL DEFAULT ''::text,
    automation_id text NOT NULL,
    name text NOT NULL DEFAULT ''::text,
    folder text NOT NULL,
    config_file text NOT NULL DEFAULT ''::text,
    source_origin text NOT NULL DEFAULT 'automations'::text,
    display_name text NOT NULL DEFAULT ''::text,
    description text NOT NULL DEFAULT ''::text,
    target_slice_id text NOT NULL DEFAULT ''::text,
    target_slice_handle text NOT NULL DEFAULT ''::text,
    target_slice_version bigint NOT NULL DEFAULT 0,
    binding_status text NOT NULL DEFAULT ''::text,
    action_kind text NOT NULL DEFAULT ''::text,
    runs_on_json text NOT NULL DEFAULT '[]'::text,
    filter_json text NOT NULL DEFAULT '{}'::text,
    paths_json text NOT NULL DEFAULT '[]'::text,
    refs_json text NOT NULL DEFAULT '[]'::text,
    concurrency text NOT NULL DEFAULT ''::text,
    timeout_ms bigint NOT NULL DEFAULT 0,
    retry integer NOT NULL DEFAULT 0,
    has_inputs boolean NOT NULL DEFAULT false,
    has_manual boolean NOT NULL DEFAULT false,
    has_schedule boolean NOT NULL DEFAULT false,
    is_check_producer boolean NOT NULL DEFAULT false,
    is_required boolean NOT NULL DEFAULT false,
    cron_expr text NOT NULL DEFAULT ''::text,
    timezone text NOT NULL DEFAULT ''::text,
    enabled boolean NOT NULL DEFAULT true,
    source_ref text NOT NULL DEFAULT ''::text,
    definition_commit text NOT NULL DEFAULT ''::text,
    config_hash text NOT NULL DEFAULT ''::text,
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (account, automation_id)
);

CREATE INDEX IF NOT EXISTS idx_automation_definitions_folder
    ON automation_definitions (account, folder);

CREATE INDEX IF NOT EXISTS idx_automation_definitions_target_slice
    ON automation_definitions (account, target_slice_id)
    WHERE (target_slice_id <> ''::text);

CREATE INDEX IF NOT EXISTS idx_automation_definitions_target_handle
    ON automation_definitions (account, target_slice_handle)
    WHERE (target_slice_handle <> ''::text);

CREATE TABLE IF NOT EXISTS automation_definition_triggers (
    account text NOT NULL,
    automation_id text NOT NULL,
    folder text NOT NULL,
    event_kind text NOT NULL,
    PRIMARY KEY (account, automation_id, event_kind)
);

CREATE INDEX IF NOT EXISTS idx_automation_definition_triggers_event
    ON automation_definition_triggers (account, event_kind, automation_id);

CREATE INDEX IF NOT EXISTS idx_automation_definition_triggers_folder
    ON automation_definition_triggers (account, folder);

CREATE TABLE IF NOT EXISTS automation_definition_checks (
    account text NOT NULL,
    automation_id text NOT NULL,
    folder text NOT NULL,
    check_name text NOT NULL,
    required boolean NOT NULL DEFAULT false,
    PRIMARY KEY (account, automation_id, check_name)
);

CREATE INDEX IF NOT EXISTS idx_automation_definition_checks_folder
    ON automation_definition_checks (account, folder);

CREATE INDEX IF NOT EXISTS idx_automation_definition_checks_name
    ON automation_definition_checks (account, check_name);

CREATE TABLE IF NOT EXISTS automation_definition_problems (
    account text NOT NULL,
    problem_key text NOT NULL,
    folder text NOT NULL,
    config_file text NOT NULL DEFAULT ''::text,
    name text NOT NULL DEFAULT ''::text,
    message text NOT NULL DEFAULT ''::text,
    definition_commit text NOT NULL DEFAULT ''::text,
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    PRIMARY KEY (account, problem_key)
);

CREATE INDEX IF NOT EXISTS idx_automation_definition_problems_folder
    ON automation_definition_problems (account, folder);

CREATE INDEX IF NOT EXISTS idx_automation_runs_top_level_account
    ON automation_runs (account_id, created_at DESC, id DESC)
    WHERE (parent_run_id = ''::text);

CREATE INDEX IF NOT EXISTS idx_automation_runs_top_level_auto
    ON automation_runs (account_id, automation_id, created_at DESC, id DESC)
    WHERE (parent_run_id = ''::text);
