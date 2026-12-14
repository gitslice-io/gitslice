-- Simplify agent control to filesystem-first governance (.gitslice/automations.yaml
-- enabled: false and .gitslice/owners.yaml). Drop legacy DB-backed HITL decisions
-- and agent kill-switch pause state tables.

DROP TABLE IF EXISTS decisions;
DROP TABLE IF EXISTS agent_pause_states;
