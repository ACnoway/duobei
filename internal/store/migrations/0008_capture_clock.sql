-- Earlier versions discarded timezone/missed policy and never ran the clock.
-- Do not start previously inert schedules until the operator reviews them.
ALTER TABLE flow_versions ADD COLUMN defaults_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE step_schedules ADD COLUMN dispatch_error TEXT;
UPDATE flows SET enabled=0 WHERE enabled=1;
UPDATE step_schedules SET next_at=NULL WHERE next_at IS NOT NULL;
INSERT OR IGNORE INTO system_state(id, paused, updated_at) VALUES(1, 0, 0);
