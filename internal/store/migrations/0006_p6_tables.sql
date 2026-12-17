-- 0006_p6_tables.sql: P6 v0.4+ desktop node lifecycle/tray/permission states & user-authorized E2EE relay routes/sessions

CREATE TABLE desktop_node_states (
  node_id TEXT PRIMARY KEY NOT NULL REFERENCES nodes(id),
  platform TEXT NOT NULL CHECK(platform IN ('linux','windows','darwin')),
  service_mode TEXT NOT NULL DEFAULT 'systemd' CHECK(service_mode IN ('systemd','windows_service','macos_launch_agent','foreground')),
  tray_state TEXT NOT NULL DEFAULT 'idle' CHECK(tray_state IN ('idle','running','sleeping','network_changed','permission_revoked','offline')),
  sleep_epoch INTEGER NOT NULL DEFAULT 0,
  network_gen INTEGER NOT NULL DEFAULT 0,
  granted_paths_json TEXT NOT NULL DEFAULT '[]',
  revoked_paths_json TEXT NOT NULL DEFAULT '[]',
  pending_reconcile INTEGER NOT NULL DEFAULT 0 CHECK(pending_reconcile IN (0,1)),
  last_sleep_at INTEGER,
  last_wake_at INTEGER,
  last_reconciled_at INTEGER,
  updated_at INTEGER NOT NULL
);

CREATE TABLE relay_routes (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  name TEXT NOT NULL,
  source_node_id TEXT NOT NULL REFERENCES nodes(id),
  target_node_id TEXT NOT NULL REFERENCES nodes(id),
  target_addr TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)),
  only_on_direct_failure INTEGER NOT NULL DEFAULT 1 CHECK(only_on_direct_failure IN (0,1)),
  quota_bytes INTEGER NOT NULL CHECK(quota_bytes > 0),
  used_bytes INTEGER NOT NULL DEFAULT 0 CHECK(used_bytes >= 0),
  max_session_ttl_sec INTEGER NOT NULL DEFAULT 1800 CHECK(max_session_ttl_sec > 0),
  last_direct_probe_ok INTEGER,
  last_direct_probe_at INTEGER,
  last_direct_error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  CHECK(source_node_id <> target_node_id)
);

CREATE TABLE relay_sessions (
  id TEXT PRIMARY KEY NOT NULL,
  route_id TEXT NOT NULL REFERENCES relay_routes(id),
  owner_id TEXT NOT NULL REFERENCES users(id),
  source_node_id TEXT NOT NULL REFERENCES nodes(id),
  target_node_id TEXT NOT NULL REFERENCES nodes(id),
  target_addr TEXT NOT NULL,
  token_hash TEXT NOT NULL,
  e2ee_cipher TEXT NOT NULL DEFAULT 'x25519-aes256gcm',
  quota_bytes INTEGER NOT NULL,
  bytes_transferred INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL DEFAULT 'active' CHECK(state IN ('active','completed','interrupted','quota_exceeded','expired','revoked')),
  expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  closed_at INTEGER
);
CREATE INDEX relay_sessions_route ON relay_sessions(route_id, state);
CREATE INDEX relay_sessions_nodes ON relay_sessions(source_node_id, target_node_id, state);
