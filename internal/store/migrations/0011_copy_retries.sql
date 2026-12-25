-- A deadline is an explicit opt-in, not implied by the failed state.
ALTER TABLE deliveries ADD COLUMN retry_count INTEGER NOT NULL DEFAULT 0 CHECK(retry_count BETWEEN 0 AND 3);
ALTER TABLE deliveries ADD COLUMN retry_at INTEGER CHECK(retry_at IS NULL OR
  (state='failed' AND source_replica_id IS NOT NULL AND required=1));
CREATE INDEX due_copy_retries ON deliveries(retry_at)
  WHERE state='failed' AND retry_at IS NOT NULL;
