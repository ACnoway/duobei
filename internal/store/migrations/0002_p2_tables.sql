-- 0002_p2_tables.sql: P2 cross-node enrollment, WSS sessions, hooks, branch scheduling, protections, notifications

ALTER TABLE nodes ADD COLUMN max_concurrency INTEGER NOT NULL DEFAULT 2;

CREATE TABLE enrollments (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  token_hash TEXT NOT NULL UNIQUE,
  name_hint TEXT NOT NULL DEFAULT '',
  allowed_roles_json TEXT NOT NULL DEFAULT '["source","storage","runner"]',
  expires_at INTEGER NOT NULL,
  used_at INTEGER,
  node_id TEXT REFERENCES nodes(id),
  created_at INTEGER NOT NULL
);

CREATE TABLE device_sessions (
  connection_id TEXT PRIMARY KEY NOT NULL,
  node_id TEXT NOT NULL REFERENCES nodes(id),
  generation INTEGER NOT NULL,
  remote_addr TEXT NOT NULL DEFAULT '',
  connected_at INTEGER NOT NULL,
  last_heartbeat_at INTEGER NOT NULL,
  disconnected_at INTEGER
);
CREATE INDEX device_sessions_node ON device_sessions(node_id, connected_at);

CREATE TABLE hooks (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  node_id TEXT NOT NULL REFERENCES nodes(id),
  phase TEXT NOT NULL CHECK(phase IN ('pre','post_success','finally')),
  active_rev INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL
);

CREATE TABLE hook_versions (
  hook_id TEXT NOT NULL REFERENCES hooks(id),
  rev INTEGER NOT NULL CHECK(rev > 0),
  digest TEXT NOT NULL,
  interpreter TEXT NOT NULL DEFAULT '/bin/sh',
  args_json TEXT NOT NULL DEFAULT '[]',
  workdir TEXT NOT NULL DEFAULT '',
  timeout_seconds INTEGER NOT NULL DEFAULT 60,
  run_as TEXT NOT NULL DEFAULT '',
  key_version INTEGER NOT NULL,
  wrapped_key BLOB NOT NULL,
  sealed_body BLOB NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY(hook_id, rev)
);

CREATE TABLE hook_runs (
  id TEXT PRIMARY KEY NOT NULL,
  attempt_id TEXT REFERENCES attempts(id),
  hook_id TEXT NOT NULL REFERENCES hooks(id),
  hook_rev INTEGER NOT NULL,
  node_id TEXT NOT NULL REFERENCES nodes(id),
  phase TEXT NOT NULL,
  state TEXT NOT NULL,
  exit_code INTEGER NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  output_excerpt TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  FOREIGN KEY(hook_id, hook_rev) REFERENCES hook_versions(hook_id, rev)
);

CREATE TABLE schedule_windows (
  flow_id TEXT NOT NULL,
  rev INTEGER NOT NULL,
  step_id TEXT NOT NULL,
  window_key TEXT NOT NULL,
  start_at INTEGER NOT NULL,
  end_at INTEGER NOT NULL,
  state TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY(flow_id, step_id, window_key),
  FOREIGN KEY(flow_id, rev, step_id) REFERENCES flow_steps(flow_id, rev, step_id)
);

CREATE TABLE protections (
  id TEXT PRIMARY KEY NOT NULL,
  replica_id TEXT NOT NULL REFERENCES replicas(id),
  reason TEXT NOT NULL,
  ref_id TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  released_at INTEGER,
  UNIQUE(replica_id, reason, ref_id)
);
CREATE INDEX protections_active ON protections(replica_id) WHERE released_at IS NULL;

CREATE TABLE delivery_attempts (
  delivery_key TEXT NOT NULL,
  attempt_id TEXT NOT NULL REFERENCES attempts(id),
  outcome TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY(delivery_key, attempt_id)
);

CREATE TABLE notifications (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  channel TEXT NOT NULL CHECK(channel IN ('webhook')),
  target_url TEXT NOT NULL,
  secret_ref TEXT REFERENCES credentials(id),
  events_json TEXT NOT NULL DEFAULT '["run_failed","step_failed","hook_failed"]',
  enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  created_at INTEGER NOT NULL
);

CREATE TABLE notification_deliveries (
  id TEXT PRIMARY KEY NOT NULL,
  notification_id TEXT NOT NULL REFERENCES notifications(id),
  dedupe_key TEXT NOT NULL UNIQUE,
  event_kind TEXT NOT NULL,
  payload_json TEXT NOT NULL,
  state TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  next_at INTEGER,
  created_at INTEGER NOT NULL
);
