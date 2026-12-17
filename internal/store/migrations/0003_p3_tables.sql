-- 0003_p3_tables.sql: P3 offline archive sets/parts, Ed25519 manifest signing keys, recovery kit exports, panel self-backups

CREATE TABLE signing_keys (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  public_key_b64 TEXT NOT NULL UNIQUE,
  key_version INTEGER NOT NULL,
  wrapped_key BLOB NOT NULL,
  sealed_private BLOB NOT NULL,
  created_at INTEGER NOT NULL
);

CREATE TABLE archive_sets (
  id TEXT PRIMARY KEY NOT NULL,
  batch_id TEXT NOT NULL REFERENCES batches(id),
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  format TEXT NOT NULL CHECK(format IN ('tar_zst','tar_zst_age','restic_tar')),
  source_snapshot_id TEXT NOT NULL,
  target_snapshot_id TEXT,
  signer_id TEXT NOT NULL REFERENCES signing_keys(id),
  recipient_id TEXT,
  manifest_path TEXT NOT NULL,
  sig_path TEXT NOT NULL,
  state TEXT NOT NULL,
  total_bytes INTEGER NOT NULL DEFAULT 0,
  part_count INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  verified_at INTEGER
);
CREATE INDEX archive_sets_batch ON archive_sets(batch_id, repo_id);

CREATE TABLE archive_parts (
  set_id TEXT NOT NULL REFERENCES archive_sets(id),
  ordinal INTEGER NOT NULL CHECK(ordinal > 0),
  name TEXT NOT NULL,
  bytes INTEGER NOT NULL,
  sha256 TEXT NOT NULL,
  remote_path TEXT NOT NULL,
  verified_at INTEGER,
  PRIMARY KEY(set_id, ordinal)
);

CREATE TABLE kit_exports (
  id TEXT PRIMARY KEY NOT NULL,
  repo_id TEXT NOT NULL REFERENCES repositories(id),
  key_ids_json TEXT NOT NULL,
  credential_version INTEGER NOT NULL DEFAULT 1,
  download_token_hash TEXT NOT NULL UNIQUE,
  file_path TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  downloaded_at INTEGER,
  actor TEXT NOT NULL,
  exported_at INTEGER NOT NULL
);

CREATE TABLE self_backups (
  id TEXT PRIMARY KEY NOT NULL,
  actor TEXT NOT NULL,
  file_path TEXT NOT NULL,
  sha256 TEXT NOT NULL,
  bytes INTEGER NOT NULL,
  schema_version INTEGER NOT NULL,
  vault_key_version INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
