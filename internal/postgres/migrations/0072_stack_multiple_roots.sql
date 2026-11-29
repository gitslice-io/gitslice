drop index if exists idx_changeset_stack_one_root;

create unique index if not exists idx_changeset_stack_root_sibling_order
	on changeset_stack_entries(stack_id, sibling_order)
	where parent_changeset_id is null;
