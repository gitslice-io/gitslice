-- Follower mode settings on slice_git_mirrors (design/35_git_mirrors.md).
-- mode is 'push' (Gitslice -> Git, default) or 'follow' (Git -> Gitslice).
alter table slice_git_mirrors
	add column if not exists mode text not null default 'push';

alter table slice_git_mirrors
	add column if not exists webhook_secret text not null default '';

alter table slice_git_mirrors
	add column if not exists poll_interval_seconds integer not null default 0;
