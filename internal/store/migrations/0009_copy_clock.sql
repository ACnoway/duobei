-- Only new on-success deliveries have a pinned input. Never arm legacy rows.
ALTER TABLE deliveries ADD COLUMN source_replica_id TEXT REFERENCES replicas(id);
CREATE INDEX copy_queue ON deliveries(flow_id, rev, step_id, state)
  WHERE source_replica_id IS NOT NULL;
