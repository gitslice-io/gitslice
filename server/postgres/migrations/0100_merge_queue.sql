-- Phase 4 Software Factory: opt-in speculative path-disjoint merge queue mode on slices.

ALTER TABLE slices
    ADD COLUMN IF NOT EXISTS merge_queue_mode text NOT NULL DEFAULT 'off'::text;
