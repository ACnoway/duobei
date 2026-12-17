-- 0004_p4_tables.sql: P4 v0.2 web restore jobs, incremental chain deps, self-backup schedule, managed receivers, patrol, multi-channel alerts & opt-in auto-cleanup

-- Upgrade default: auto_clean_enabled is strictly 0 (OFF) on all existing and new repositories!
ALTER TABLE repositories ADD COLUMN auto_clean_enabled INTEGER NOT NULL DEFAULT 0 CHECK(auto_clean_enabled IN (0,1));

CREATE TABLE system_state (
  id INTEGER PRIMARY KEY CHECK(id = 1),
  paused INTEGER NOT NULL DEFAULT 0 CHECK(paused IN (0,1)),
  pause_reason TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL
);

CREATE TABLE restore_jobs (
  id TEXT PRIMARY KEY NOT NULL,
  batch_id TEXT REFERENCES batches(id),
  replica_id TEXT REFERENCES replicas(id),
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  format TEXT NOT NULL,
  target_dir TEXT NOT NULL,
  state TEXT NOT NULL,
  estimated_bytes INTEGER NOT NULL DEFAULT 0,
  temp_dir TEXT NOT NULL DEFAULT '',
  expires_at INTEGER,
  created_at INTEGER NOT NULL,
  finished_at INTEGER
);
CREATE INDEX restore_jobs_active ON restore_jobs(replica_id, state);

CREATE TABLE chain_members (
  chain_id TEXT NOT NULL,
  replica_id TEXT NOT NULL REFERENCES replicas(id),
  version_no INTEGER NOT NULL CHECK(version_no > 0),
  predecessor_replica_id TEXT REFERENCES replicas(id),
  PRIMARY KEY(chain_id, replica_id),
  CHECK(predecessor_replica_id IS NULL OR predecessor_replica_id <> replica_id)
);

CREATE TABLE self_backup_schedules (
  id INTEGER PRIMARY KEY CHECK(id = 1),
  enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)),
  cron_expr TEXT NOT NULL DEFAULT '0 4 * * *',
  retain_count INTEGER NOT NULL DEFAULT 7,
  target_dir TEXT NOT NULL DEFAULT '',
  last_run_at INTEGER,
  updated_at INTEGER NOT NULL
);

CREATE TABLE managed_receivers (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  node_id TEXT REFERENCES nodes(id),
  name TEXT NOT NULL,
  listen_addr TEXT NOT NULL,
  data_dir TEXT NOT NULL UNIQUE,
  sentinel_file TEXT NOT NULL,
  append_only INTEGER NOT NULL DEFAULT 1 CHECK(append_only IN (0,1)),
  cred_version INTEGER NOT NULL DEFAULT 1,
  htpasswd_ref TEXT REFERENCES credentials(id),
  state TEXT NOT NULL DEFAULT 'active',
  last_mount_check_at INTEGER,
  last_mount_ok INTEGER NOT NULL DEFAULT 1 CHECK(last_mount_ok IN (0,1)),
  created_at INTEGER NOT NULL
);

CREATE TABLE patrol_policies (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  kind TEXT NOT NULL CHECK(kind IN ('structural','read_data')),
  interval_hours INTEGER NOT NULL DEFAULT 24,
  max_evidence_age_hours INTEGER NOT NULL DEFAULT 168,
  min_free_bytes INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  last_run_at INTEGER,
  last_state TEXT NOT NULL DEFAULT 'unknown',
  created_at INTEGER NOT NULL
);

CREATE TABLE notification_channels (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  channel TEXT NOT NULL CHECK(channel IN ('webhook','telegram','email')),
  config_json TEXT NOT NULL,
  secret_ref TEXT REFERENCES credentials(id),
  events_json TEXT NOT NULL DEFAULT '["run_failed","patrol_failed","patrol_recovered","mount_lost"]',
  enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  created_at INTEGER NOT NULL
);

CREATE TABLE alert_states (
  dedupe_key TEXT PRIMARY KEY NOT NULL,
  active INTEGER NOT NULL DEFAULT 0 CHECK(active IN (0,1)),
  last_triggered_at INTEGER NOT NULL,
  last_recovered_at INTEGER
);

CREATE TABLE cleanup_policies (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  name TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)),
  include_imported INTEGER NOT NULL DEFAULT 0 CHECK(include_imported IN (0,1)),
  require_verified_remote INTEGER NOT NULL DEFAULT 1,
  max_evidence_age_hours INTEGER NOT NULL DEFAULT 168,
  keep_latest_count INTEGER NOT NULL DEFAULT 1,
  run_prune INTEGER NOT NULL DEFAULT 0 CHECK(run_prune IN (0,1)),
  last_run_at INTEGER,
  last_result_json TEXT,
  created_at INTEGER NOT NULL
);
