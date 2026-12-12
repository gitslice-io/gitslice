-- Phase 4 Software Factory: opt-in speculative path-disjoint merge queue mode on slices.

ALTER TABLE slices
    ADD COLUMN merge_queue_mode VARCHAR(48) NOT NULL DEFAULT 'off';
