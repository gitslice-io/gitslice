-- Self-hosted bash runner targeting (runs_on), run artifacts, and persistent
-- build caches for automations (design/34_automations.md).
alter table trigger_runs add column if not exists runs_on text not null default '';

create index if not exists trigger_runs_runs_on_queued_idx
  on trigger_runs (account_id, created_at)
  where status = 'queued' and runs_on <> '';

create table if not exists automation_artifacts(
  id text primary key,
  account_id text not null references accounts(id),
  run_id text not null,
  root_run_id text not null,
  folder text not null,
  name text not null,
  sha256 text not null,
  size_bytes bigint not null,
  created_at timestamptz not null default now(),
  expires_at timestamptz not null
);

create unique index if not exists automation_artifacts_root_name
  on automation_artifacts (root_run_id, name);

create index if not exists automation_artifacts_folder_lookup
  on automation_artifacts (account_id, folder, name, created_at desc);

create index if not exists automation_artifacts_expires
  on automation_artifacts (expires_at);

create table if not exists automation_caches(
  account_id text not null references accounts(id),
  folder text not null,
  cache_key text not null,
  sha256 text not null,
  size_bytes bigint not null,
  updated_at timestamptz not null default now(),
  expires_at timestamptz not null,
  primary key (account_id, folder, cache_key)
);

create index if not exists automation_caches_lookup
  on automation_caches (account_id, folder, updated_at desc);

create index if not exists automation_caches_expires
  on automation_caches (expires_at);
