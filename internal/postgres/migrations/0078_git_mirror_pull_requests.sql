alter table slice_git_mirrors
    add column if not exists open_pull_requests boolean not null default false;

alter table git_mirror_changeset_refs
    add column if not exists pr_number integer not null default 0,
    add column if not exists pr_url text not null default '',
    add column if not exists pr_state text not null default '',
    add column if not exists pr_merge_commit_sha text not null default '';

create index if not exists git_mirror_changeset_refs_changeset_idx
    on git_mirror_changeset_refs (changeset_id);
