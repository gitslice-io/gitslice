-- Server-managed purpose labels (e.g. ci, deploy, prod-vm, gpu) assigned by
-- owners/admins on agent_daemons, kept separate from self-reported metadata.

ALTER TABLE agent_daemons
    ADD COLUMN IF NOT EXISTS runner_labels jsonb;
