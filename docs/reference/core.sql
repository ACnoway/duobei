-- 多备一份 设计验证用 SQLite DDL。仅在空的临时库运行，不是升级脚本。
PRAGMA foreign_keys = ON;
BEGIN;
CREATE TABLE users (
  id TEXT PRIMARY KEY NOT NULL, login TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL,
  disabled INTEGER NOT NULL DEFAULT 0 CHECK(disabled IN (0,1))
);
CREATE TABLE nodes (
  id TEXT PRIMARY KEY NOT NULL, owner_id TEXT NOT NULL REFERENCES users, name TEXT NOT NULL,
  public_key BLOB NOT NULL UNIQUE, generation INTEGER NOT NULL DEFAULT 1,
  capabilities_json TEXT NOT NULL, address TEXT, seen_at INTEGER, revoked_at INTEGER
);
CREATE TABLE credentials (
  id TEXT PRIMARY KEY NOT NULL, owner_id TEXT NOT NULL REFERENCES users, kind TEXT NOT NULL,
  version INTEGER NOT NULL, key_version INTEGER NOT NULL, wrapped_key BLOB NOT NULL,
  sealed_value BLOB NOT NULL, revoked_at INTEGER
);
CREATE TABLE endpoints (
  id TEXT PRIMARY KEY NOT NULL, owner_id TEXT NOT NULL REFERENCES users, kind TEXT NOT NULL,
  node_id TEXT REFERENCES nodes, config_json TEXT NOT NULL, probe_json TEXT,
  CHECK(kind <> 'node_local' OR node_id IS NOT NULL)
);
CREATE TABLE repositories (
  id TEXT PRIMARY KEY NOT NULL, endpoint_id TEXT NOT NULL REFERENCES endpoints,
  locator TEXT NOT NULL, physical_key TEXT NOT NULL UNIQUE, native_id TEXT,
  origin TEXT NOT NULL CHECK(origin IN ('managed','imported')),
  read_ref TEXT REFERENCES credentials, write_ref TEXT REFERENCES credentials,
  maintenance_ref TEXT REFERENCES credentials, secret_ref TEXT REFERENCES credentials,
  can_write INTEGER NOT NULL DEFAULT 0 CHECK(can_write IN (0,1)),
  can_maintain INTEGER NOT NULL DEFAULT 0 CHECK(can_maintain IN (0,1)),
  grant_rev INTEGER NOT NULL DEFAULT 1, detached_at INTEGER,
  UNIQUE(endpoint_id,locator)
);
CREATE TABLE flows (
  id TEXT PRIMARY KEY NOT NULL, owner_id TEXT NOT NULL REFERENCES users, name TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)), active_rev INTEGER,
  FOREIGN KEY(id,active_rev) REFERENCES flow_versions(flow_id,rev) DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE flow_versions (
  flow_id TEXT NOT NULL REFERENCES flows, rev INTEGER NOT NULL CHECK(rev>0),
  digest TEXT NOT NULL, created_at INTEGER NOT NULL, author_id TEXT NOT NULL REFERENCES users,
  PRIMARY KEY(flow_id,rev)
);
CREATE TABLE flow_layouts (
  flow_id TEXT PRIMARY KEY NOT NULL REFERENCES flows, layout_rev INTEGER NOT NULL, layout_json TEXT NOT NULL
);
CREATE TABLE flow_steps (
  flow_id TEXT NOT NULL, rev INTEGER NOT NULL, step_id TEXT NOT NULL,
  op TEXT NOT NULL, runner_id TEXT NOT NULL REFERENCES nodes,
  source_id TEXT REFERENCES repositories, target_id TEXT REFERENCES repositories,
  config_json TEXT NOT NULL, PRIMARY KEY(flow_id,rev,step_id),
  FOREIGN KEY(flow_id,rev) REFERENCES flow_versions
);
CREATE TABLE step_dependencies (
  flow_id TEXT NOT NULL, rev INTEGER NOT NULL, step_id TEXT NOT NULL, requires_id TEXT NOT NULL,
  PRIMARY KEY(flow_id,rev,step_id,requires_id), CHECK(step_id <> requires_id),
  FOREIGN KEY(flow_id,rev,step_id) REFERENCES flow_steps,
  FOREIGN KEY(flow_id,rev,requires_id) REFERENCES flow_steps
);
CREATE TABLE step_schedules (
  flow_id TEXT NOT NULL, rev INTEGER NOT NULL, step_id TEXT NOT NULL,
  rule_json TEXT NOT NULL, next_at INTEGER, cursor_at INTEGER,
  PRIMARY KEY(flow_id,rev,step_id), FOREIGN KEY(flow_id,rev,step_id) REFERENCES flow_steps
);
CREATE INDEX due_steps ON step_schedules(next_at) WHERE next_at IS NOT NULL;
CREATE TABLE flow_runs (
  id TEXT PRIMARY KEY NOT NULL, flow_id TEXT NOT NULL, rev INTEGER NOT NULL,
  trigger_key TEXT NOT NULL, state TEXT NOT NULL, started_at INTEGER NOT NULL, finished_at INTEGER,
  UNIQUE(flow_id,trigger_key), UNIQUE(id,flow_id,rev),
  FOREIGN KEY(flow_id,rev) REFERENCES flow_versions
);
CREATE TABLE step_runs (
  id TEXT PRIMARY KEY NOT NULL, run_id TEXT NOT NULL, flow_id TEXT NOT NULL,
  rev INTEGER NOT NULL, step_id TEXT NOT NULL, state TEXT NOT NULL, available_at INTEGER,
  input_digest TEXT, UNIQUE(run_id,step_id),
  FOREIGN KEY(run_id,flow_id,rev) REFERENCES flow_runs(id,flow_id,rev),
  FOREIGN KEY(flow_id,rev,step_id) REFERENCES flow_steps
);
CREATE INDEX ready_jobs ON step_runs(state,available_at);
CREATE TABLE batches (
  id TEXT PRIMARY KEY NOT NULL, flow_id TEXT REFERENCES flows,
  capture_run TEXT UNIQUE REFERENCES step_runs, captured_at INTEGER NOT NULL,
  complete INTEGER NOT NULL CHECK(complete IN (0,1)), provenance TEXT NOT NULL
);
CREATE INDEX batch_history ON batches(flow_id,captured_at,id);
CREATE TABLE replicas (
  id TEXT PRIMARY KEY NOT NULL, batch_id TEXT NOT NULL REFERENCES batches,
  repo_id TEXT NOT NULL REFERENCES repositories, format TEXT NOT NULL, locator TEXT NOT NULL,
  parent_replica TEXT REFERENCES replicas, digest TEXT, state TEXT NOT NULL,
  UNIQUE(repo_id,locator), UNIQUE(id,batch_id), UNIQUE(id,batch_id,repo_id),
  CHECK(parent_replica IS NULL OR parent_replica<>id)
);
CREATE INDEX replica_history ON replicas(batch_id,repo_id);
CREATE TABLE step_inputs (
  step_run_id TEXT NOT NULL REFERENCES step_runs, batch_id TEXT NOT NULL,
  replica_id TEXT NOT NULL, PRIMARY KEY(step_run_id,batch_id),
  FOREIGN KEY(replica_id,batch_id) REFERENCES replicas(id,batch_id)
);
CREATE TABLE deliveries (
  flow_id TEXT NOT NULL, rev INTEGER NOT NULL, step_id TEXT NOT NULL,
  target_id TEXT NOT NULL REFERENCES repositories, batch_id TEXT NOT NULL REFERENCES batches,
  state TEXT NOT NULL, output_id TEXT, required INTEGER NOT NULL CHECK(required IN (0,1)),
  PRIMARY KEY(flow_id,step_id,target_id,batch_id),
  FOREIGN KEY(flow_id,rev,step_id) REFERENCES flow_steps,
  FOREIGN KEY(output_id,batch_id,target_id) REFERENCES replicas(id,batch_id,repo_id)
);
CREATE INDEX pending_delivery ON deliveries(state,batch_id);
CREATE TABLE attempts (
  id TEXT PRIMARY KEY NOT NULL, step_run_id TEXT NOT NULL REFERENCES step_runs,
  attempt_no INTEGER NOT NULL, node_id TEXT NOT NULL REFERENCES nodes,
  epoch INTEGER NOT NULL, lease_until INTEGER NOT NULL, last_seq INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL, result_json TEXT, UNIQUE(step_run_id,attempt_no)
);
CREATE UNIQUE INDEX single_live_attempt ON attempts(step_run_id)
  WHERE state IN ('offered','running','cancel_pending','unknown');
CREATE TABLE repo_holds (
  repo_id TEXT NOT NULL REFERENCES repositories, attempt_id TEXT NOT NULL REFERENCES attempts,
  mode TEXT NOT NULL CHECK(mode IN ('R','W')), PRIMARY KEY(repo_id,attempt_id)
);
CREATE UNIQUE INDEX one_writer ON repo_holds(repo_id) WHERE mode='W';
CREATE TABLE checks (
  id TEXT PRIMARY KEY NOT NULL, replica_id TEXT NOT NULL REFERENCES replicas,
  kind TEXT NOT NULL, passed INTEGER NOT NULL CHECK(passed IN (0,1)),
  checked_at INTEGER NOT NULL, evidence_json TEXT NOT NULL
);
CREATE INDEX checks_latest ON checks(replica_id,kind,checked_at);
CREATE TABLE events (
  seq INTEGER PRIMARY KEY, attempt_id TEXT REFERENCES attempts, local_seq INTEGER,
  kind TEXT NOT NULL, payload_json TEXT NOT NULL, created_at INTEGER NOT NULL,
  sent_at INTEGER, UNIQUE(attempt_id,local_seq)
);
CREATE INDEX outbox ON events(seq) WHERE sent_at IS NULL;
CREATE TABLE audit (
  seq INTEGER PRIMARY KEY, actor TEXT NOT NULL, action TEXT NOT NULL,
  resource TEXT NOT NULL, decision TEXT NOT NULL, request_id TEXT NOT NULL, at INTEGER NOT NULL
);
COMMIT;
