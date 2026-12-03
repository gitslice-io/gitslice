-- Promote JSONB-queried fields to first-class columns for cross-database
-- portability (eliminates payload->>'target_ref' and parent_ids->>0 queries).
alter table outbox add column if not exists target_ref text not null default '';

update outbox
set target_ref = coalesce(payload->>'target_ref', '')
where target_ref = '' and payload ? 'target_ref';

create index if not exists idx_outbox_target_ref_pending
	on outbox(target_ref, id);

alter table commits add column if not exists first_parent_id text;

update commits
set first_parent_id = parent_ids->>0
where first_parent_id is null and jsonb_array_length(parent_ids) > 0;
