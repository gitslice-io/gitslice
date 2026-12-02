alter table slices
    add column if not exists next_changeset_number bigint not null default 1;

update slices s
set next_changeset_number = c.max_num + 1
from (
    select authoring_slice_id, max(number) as max_num
    from changesets
    group by authoring_slice_id
) c
where s.id = c.authoring_slice_id
  and s.next_changeset_number <= c.max_num;

-- Drop foreign-key constraints pointing at the hot singleton refs/slices rows.
-- Under 1,000+ concurrent creates/submits on one slice/ref, PostgreSQL's
-- implicit FK `FOR KEY SHARE` locks create 40-60 member MultiXact chains on the
-- same tuple, overflowing MultiXactMemberSLRU and stalling readers of refs and
-- slices. Referential validity is already enforced in application transactions
-- (Slices.Resolve + reserveSliceChangesetNumbers on slices, refs lookup on
-- submit, and explicit changeset count check before hard-deleting a slice).
alter table pending_publish drop constraint if exists pending_publish_target_ref_fkey;
alter table changesets drop constraint if exists changesets_target_ref_fkey;
alter table changesets drop constraint if exists changesets_authoring_slice_id_fkey;
