alter table pending_publish
	add column if not exists claim_token text;

alter table outbox
	add column if not exists failed_at timestamptz,
	add column if not exists last_error text;
