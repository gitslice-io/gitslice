-- Draft changeset mirroring settings on slice_git_mirrors and durable
-- per-changeset push/delete queue.
alter table slice_git_mirrors
	add column if not exists mirror_changesets boolean not null default false;

alter table slice_git_mirrors
	add column if not exists changeset_ref_prefix text not null default '';

create table if not exists git_mirror_changeset_refs(
	slice_id text not null references slice_git_mirrors(slice_id) on delete cascade,
	changeset_id text not null,
	patchset_id text not null default '',
	action text not null default 'push',
	ref text not null default '',
	pending_seq bigint not null default 1,
	pushed_seq bigint not null default 0,
	next_attempt_at timestamptz not null default now(),
	lease_until timestamptz,
	failures integer not null default 0,
	last_git_sha text not null default '',
	last_patchset_id text not null default '',
	last_error text not null default '',
	updated_at timestamptz not null default now(),
	primary key (slice_id, changeset_id)
);

create index if not exists git_mirror_changeset_refs_due
	on git_mirror_changeset_refs(next_attempt_at, lease_until)
	where pending_seq > pushed_seq;
