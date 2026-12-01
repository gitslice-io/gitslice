-- Multi-replica HA coordination: singleton worker leases and distributed rate-limit buckets.
create table if not exists worker_leases (
	name text primary key,
	owner text not null,
	lease_until timestamptz not null,
	updated_at timestamptz not null default now()
);

create unlogged table if not exists rate_limit_buckets (
	bucket_key text primary key,
	tokens double precision not null,
	last_refill timestamptz not null,
	expires_at timestamptz not null,
	last_allowed boolean not null default true
);

create index if not exists idx_rate_limit_buckets_expires_at
	on rate_limit_buckets (expires_at);
