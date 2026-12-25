-- The first activation anchors the interval/calendar even over pauses and DST.
-- Existing immediate copies and captures do not need a copy clock.
ALTER TABLE step_schedules ADD COLUMN armed_at INTEGER;
CREATE INDEX required_delivery_batch ON deliveries(batch_id)
  WHERE required=1 AND state<>'verified';
