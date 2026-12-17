-- 0001_core.sql: Core schema + P1 supporting tables (aligned with docs/reference/core.sql and docs/02-data.md)

CREATE TABLE users (
  id TEXT PRIMARY KEY NOT NULL,
  login TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  disabled INTEGER NOT NULL DEFAULT 0 CHECK(disabled IN (0,1)),
  created_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE vault_meta (
  id INTEGER PRIMARY KEY CHECK(id = 1),
  mode TEXT NOT NULL CHECK(mode IN ('auto','manual')),
  active_key_version INTEGER NOT NULL DEFAULT 1,
  key_id TEXT NOT NULL,
  kdf_params_json TEXT,
  wrapped_master_key BLOB,
  verify_nonce BLOB NOT NULL,
  verify_ciphertext BLOB NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE sessions (
  token_hash TEXT PRIMARY KEY NOT NULL,
  user_id TEXT NOT NULL REFERENCES users(id),
  csrf_token TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  last_auth_at INTEGER NOT NULL,
  revoked_at INTEGER
);
CREATE INDEX sessions_user ON sessions(user_id);

CREATE TABLE request_keys (
  actor TEXT NOT NULL,
  route TEXT NOT NULL,
  key TEXT NOT NULL,
  body_hash TEXT NOT NULL,
  status_code INTEGER NOT NULL,
  result_ref TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY(actor, route, key)
);

CREATE TABLE nodes (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  public_key BLOB NOT NULL UNIQUE,
  generation INTEGER NOT NULL DEFAULT 1,
  capabilities_json TEXT NOT NULL,
  address TEXT,
  seen_at INTEGER,
  revoked_at INTEGER,
  is_local INTEGER NOT NULL DEFAULT 0 CHECK(is_local IN (0,1))
);

CREATE TABLE credentials (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,
  version INTEGER NOT NULL,
  key_version INTEGER NOT NULL,
  wrapped_key BLOB NOT NULL,
  sealed_value BLOB NOT NULL,
  revoked_at INTEGER,
  updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE credential_versions (
  credential_id TEXT NOT NULL REFERENCES credentials(id),
  version INTEGER NOT NULL,
  key_version INTEGER NOT NULL,
  wrapped_key BLOB NOT NULL,
  sealed_value BLOB NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY(credential_id, version)
);

CREATE TABLE endpoints (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,
  node_id TEXT REFERENCES nodes(id),
  config_json TEXT NOT NULL,
  probe_json TEXT,
  CHECK(kind <> 'node_local' OR node_id IS NOT NULL)
);

CREATE TABLE repositories (
  id TEXT PRIMARY KEY NOT NULL,
  endpoint_id TEXT NOT NULL REFERENCES endpoints(id),
  name TEXT NOT NULL DEFAULT '',
  locator TEXT NOT NULL,
  physical_key TEXT NOT NULL UNIQUE,
  native_id TEXT,
  origin TEXT NOT NULL CHECK(origin IN ('managed','imported')),
  read_ref TEXT REFERENCES credentials(id),
  write_ref TEXT REFERENCES credentials(id),
  maintenance_ref TEXT REFERENCES credentials(id),
  secret_ref TEXT REFERENCES credentials(id),
  can_write INTEGER NOT NULL DEFAULT 0 CHECK(can_write IN (0,1)),
  can_maintain INTEGER NOT NULL DEFAULT 0 CHECK(can_maintain IN (0,1)),
  grant_rev INTEGER NOT NULL DEFAULT 1,
  detached_at INTEGER,
  created_at INTEGER NOT NULL DEFAULT 0,
  UNIQUE(endpoint_id, locator)
);

CREATE TABLE repository_aliases (
  endpoint_id TEXT NOT NULL REFERENCES endpoints(id),
  locator TEXT NOT NULL,
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  created_at INTEGER NOT NULL,
  PRIMARY KEY(endpoint_id, locator)
);

CREATE TABLE maintenance_plans (
  id TEXT PRIMARY KEY NOT NULL,
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  digest TEXT NOT NULL,
  payload_json TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  actor TEXT NOT NULL,
  state TEXT NOT NULL,
  created_at INTEGER NOT NULL
);

CREATE TABLE flows (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)),
  active_rev INTEGER,
  FOREIGN KEY(id, active_rev) REFERENCES flow_versions(flow_id, rev) DEFERRABLE INITIALLY DEFERRED
);

CREATE TABLE flow_versions (
  flow_id TEXT NOT NULL REFERENCES flows(id),
  rev INTEGER NOT NULL CHECK(rev > 0),
  digest TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  author_id TEXT NOT NULL REFERENCES users(id),
  PRIMARY KEY(flow_id, rev)
);

CREATE TABLE flow_layouts (
  flow_id TEXT PRIMARY KEY NOT NULL REFERENCES flows(id),
  layout_rev INTEGER NOT NULL,
  layout_json TEXT NOT NULL
);

CREATE TABLE flow_steps (
  flow_id TEXT NOT NULL,
  rev INTEGER NOT NULL,
  step_id TEXT NOT NULL,
  op TEXT NOT NULL,
  runner_id TEXT NOT NULL REFERENCES nodes(id),
  source_id TEXT REFERENCES repositories(id),
  target_id TEXT REFERENCES repositories(id),
  config_json TEXT NOT NULL,
  PRIMARY KEY(flow_id, rev, step_id),
  FOREIGN KEY(flow_id, rev) REFERENCES flow_versions(flow_id, rev)
);

CREATE TABLE step_dependencies (
  flow_id TEXT NOT NULL,
  rev INTEGER NOT NULL,
  step_id TEXT NOT NULL,
  requires_id TEXT NOT NULL,
  PRIMARY KEY(flow_id, rev, step_id, requires_id),
  CHECK(step_id <> requires_id),
  FOREIGN KEY(flow_id, rev, step_id) REFERENCES flow_steps(flow_id, rev, step_id),
  FOREIGN KEY(flow_id, rev, requires_id) REFERENCES flow_steps(flow_id, rev, step_id)
);

CREATE TABLE step_schedules (
  flow_id TEXT NOT NULL,
  rev INTEGER NOT NULL,
  step_id TEXT NOT NULL,
  rule_json TEXT NOT NULL,
  next_at INTEGER,
  cursor_at INTEGER,
  PRIMARY KEY(flow_id, rev, step_id),
  FOREIGN KEY(flow_id, rev, step_id) REFERENCES flow_steps(flow_id, rev, step_id)
);
CREATE INDEX due_steps ON step_schedules(next_at) WHERE next_at IS NOT NULL;

CREATE TABLE flow_runs (
  id TEXT PRIMARY KEY NOT NULL,
  flow_id TEXT NOT NULL,
  rev INTEGER NOT NULL,
  trigger_key TEXT NOT NULL,
  state TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  UNIQUE(flow_id, trigger_key),
  UNIQUE(id, flow_id, rev),
  FOREIGN KEY(flow_id, rev) REFERENCES flow_versions(flow_id, rev)
);

CREATE TABLE step_runs (
  id TEXT PRIMARY KEY NOT NULL,
  run_id TEXT NOT NULL,
  flow_id TEXT NOT NULL,
  rev INTEGER NOT NULL,
  step_id TEXT NOT NULL,
  state TEXT NOT NULL,
  available_at INTEGER,
  input_digest TEXT,
  UNIQUE(run_id, step_id),
  FOREIGN KEY(run_id, flow_id, rev) REFERENCES flow_runs(id, flow_id, rev),
  FOREIGN KEY(flow_id, rev, step_id) REFERENCES flow_steps(flow_id, rev, step_id)
);
CREATE INDEX ready_jobs ON step_runs(state, available_at);

CREATE TABLE batches (
  id TEXT PRIMARY KEY NOT NULL,
  flow_id TEXT REFERENCES flows(id),
  capture_run TEXT UNIQUE REFERENCES step_runs(id),
  captured_at INTEGER NOT NULL,
  complete INTEGER NOT NULL CHECK(complete IN (0,1)),
  provenance TEXT NOT NULL
);
CREATE INDEX batch_history ON batches(flow_id, captured_at, id);

CREATE TABLE replicas (
  id TEXT PRIMARY KEY NOT NULL,
  batch_id TEXT NOT NULL REFERENCES batches(id),
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  format TEXT NOT NULL,
  locator TEXT NOT NULL,
  parent_replica TEXT REFERENCES replicas(id),
  digest TEXT,
  state TEXT NOT NULL,
  meta_json TEXT NOT NULL DEFAULT '{}',
  UNIQUE(repo_id, locator),
  UNIQUE(id, batch_id),
  UNIQUE(id, batch_id, repo_id),
  CHECK(parent_replica IS NULL OR parent_replica <> id)
);
CREATE INDEX replica_history ON replicas(batch_id, repo_id);

CREATE TABLE step_inputs (
  step_run_id TEXT NOT NULL REFERENCES step_runs(id),
  batch_id TEXT NOT NULL,
  replica_id TEXT NOT NULL,
  PRIMARY KEY(step_run_id, batch_id),
  FOREIGN KEY(replica_id, batch_id) REFERENCES replicas(id, batch_id)
);

CREATE TABLE deliveries (
  flow_id TEXT NOT NULL,
  rev INTEGER NOT NULL,
  step_id TEXT NOT NULL,
  target_id TEXT NOT NULL REFERENCES repositories(id),
  batch_id TEXT NOT NULL REFERENCES batches(id),
  state TEXT NOT NULL,
  output_id TEXT,
  required INTEGER NOT NULL CHECK(required IN (0,1)),
  PRIMARY KEY(flow_id, step_id, target_id, batch_id),
  FOREIGN KEY(flow_id, rev, step_id) REFERENCES flow_steps(flow_id, rev, step_id),
  FOREIGN KEY(output_id, batch_id, target_id) REFERENCES replicas(id, batch_id, repo_id)
);
CREATE INDEX pending_delivery ON deliveries(state, batch_id);

CREATE TABLE attempts (
  id TEXT PRIMARY KEY NOT NULL,
  step_run_id TEXT NOT NULL REFERENCES step_runs(id),
  attempt_no INTEGER NOT NULL,
  node_id TEXT NOT NULL REFERENCES nodes(id),
  epoch INTEGER NOT NULL,
  lease_until INTEGER NOT NULL,
  last_seq INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL,
  result_json TEXT,
  UNIQUE(step_run_id, attempt_no)
);
CREATE UNIQUE INDEX single_live_attempt ON attempts(step_run_id)
  WHERE state IN ('offered','running','cancel_pending','unknown');

CREATE TABLE attempt_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  attempt_id TEXT NOT NULL REFERENCES attempts(id),
  seq INTEGER NOT NULL,
  level TEXT NOT NULL,
  message TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE(attempt_id, seq)
);

CREATE TABLE repo_holds (
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  attempt_id TEXT NOT NULL REFERENCES attempts(id),
  mode TEXT NOT NULL CHECK(mode IN ('R','W')),
  PRIMARY KEY(repo_id, attempt_id)
);
CREATE UNIQUE INDEX one_writer ON repo_holds(repo_id) WHERE mode = 'W';

CREATE TABLE checks (
  id TEXT PRIMARY KEY NOT NULL,
  replica_id TEXT NOT NULL REFERENCES replicas(id),
  kind TEXT NOT NULL,
  passed INTEGER NOT NULL CHECK(passed IN (0,1)),
  checked_at INTEGER NOT NULL,
  evidence_json TEXT NOT NULL
);
CREATE INDEX checks_latest ON checks(replica_id, kind, checked_at);

CREATE TABLE events (
  seq INTEGER PRIMARY KEY,
  attempt_id TEXT REFERENCES attempts(id),
  local_seq INTEGER,
  kind TEXT NOT NULL,
  payload_json TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  sent_at INTEGER,
  UNIQUE(attempt_id, local_seq)
);
CREATE INDEX outbox ON events(seq) WHERE sent_at IS NULL;

CREATE TABLE audit (
  seq INTEGER PRIMARY KEY,
  actor TEXT NOT NULL,
  action TEXT NOT NULL,
  resource TEXT NOT NULL,
  decision TEXT NOT NULL,
  request_id TEXT NOT NULL,
  at INTEGER NOT NULL
);

CREATE TABLE jobs (
  id TEXT PRIMARY KEY NOT NULL,
  kind TEXT NOT NULL,
  state TEXT NOT NULL,
  ref_id TEXT,
  payload_json TEXT NOT NULL DEFAULT '{}',
  result_json TEXT,
  error_json TEXT,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX jobs_state ON jobs(state, created_at);
