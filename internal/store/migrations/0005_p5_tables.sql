-- 0005_p5_tables.sql: P5 v0.3 incremental archive chains, raw file sync jobs, restricted SSH sources, and secret-free flow templates

CREATE TABLE archive_chains (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  name TEXT NOT NULL,
  engine TEXT NOT NULL DEFAULT 'native_delta' CHECK(engine IN ('native_delta','duplicity')),
  format TEXT NOT NULL DEFAULT 'tar_zst_age' CHECK(format IN ('tar_zst','tar_zst_age')),
  full_interval_days INTEGER NOT NULL DEFAULT 7 CHECK(full_interval_days > 0),
  max_incrementals INTEGER NOT NULL DEFAULT 6 CHECK(max_incrementals > 0),
  state TEXT NOT NULL DEFAULT 'active' CHECK(state IN ('active','degraded','sealed')),
  last_full_replica_id TEXT REFERENCES replicas(id),
  last_full_at INTEGER,
  latest_replica_id TEXT REFERENCES replicas(id),
  increment_count INTEGER NOT NULL DEFAULT 0,
  base_dir TEXT NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX archive_chains_repo ON archive_chains(repo_id, created_at);

-- Raw file replication jobs (rclone/rsync) are strictly separate from versioned snapshot replicas.
CREATE TABLE sync_jobs (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  runner_id TEXT REFERENCES nodes(id),
  engine TEXT NOT NULL CHECK(engine IN ('rclone','rsync')),
  source_path TEXT NOT NULL,
  target_path TEXT NOT NULL,
  mode TEXT NOT NULL DEFAULT 'copy' CHECK(mode IN ('copy','mirror')),
  crypt_enabled INTEGER NOT NULL DEFAULT 0 CHECK(crypt_enabled IN (0,1)),
  preview_digest TEXT NOT NULL DEFAULT '',
  preview_json TEXT NOT NULL DEFAULT '{}',
  state TEXT NOT NULL DEFAULT 'idle',
  last_result_json TEXT NOT NULL DEFAULT '{}',
  created_at INTEGER NOT NULL
);

-- Restricted agentless SSH capture sources (fixed host-key fingerprint + allowed source paths, no arbitrary shell).
CREATE TABLE ssh_sources (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  host TEXT NOT NULL,
  port INTEGER NOT NULL DEFAULT 22 CHECK(port > 0 AND port <= 65535),
  username TEXT NOT NULL,
  host_key_fingerprint TEXT NOT NULL,
  allowed_paths_json TEXT NOT NULL,
  cred_ref TEXT REFERENCES credentials(id),
  template TEXT NOT NULL DEFAULT 'tar_stream' CHECK(template IN ('tar_stream','sftp_tree')),
  status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','paused_host_key_changed','offline','disabled')),
  last_error TEXT NOT NULL DEFAULT '',
  last_verified_at INTEGER,
  created_at INTEGER NOT NULL
);

-- Secret-free reusable multi-hop flow templates.
CREATE TABLE flow_templates (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  template_json TEXT NOT NULL,
  created_at INTEGER NOT NULL
);
