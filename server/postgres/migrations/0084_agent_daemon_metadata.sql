-- Structured runner metadata (OS, architecture, hardware specs, container
-- runtimes, concurrency, and labels) reported by automation/CI runners.

ALTER TABLE agent_daemons
    ADD COLUMN IF NOT EXISTS metadata jsonb;
