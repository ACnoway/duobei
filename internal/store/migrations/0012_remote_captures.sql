-- Device-local profiles are not panel repositories. The active row is both
-- the device reservation and the write hold; unknown never expires by time.
CREATE TABLE remote_captures (
  id TEXT PRIMARY KEY NOT NULL,
  owner_id TEXT NOT NULL REFERENCES users(id),
  node_id TEXT NOT NULL REFERENCES nodes(id),
  generation INTEGER NOT NULL,
  connection_id TEXT NOT NULL REFERENCES device_sessions(connection_id),
  request_key TEXT NOT NULL,
  source TEXT NOT NULL,
  repo TEXT NOT NULL,
  native_id TEXT NOT NULL CHECK(length(native_id)=64 AND native_id NOT GLOB '*[^0-9a-f]*'),
  state TEXT NOT NULL CHECK(state IN ('offered','running','unknown','succeeded','failed')),
  last_seq INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  finished_at INTEGER,
  snapshot_id TEXT CHECK(length(snapshot_id)=64 AND snapshot_id NOT GLOB '*[^0-9a-f]*'),
  CHECK((state='succeeded')=(snapshot_id IS NOT NULL)),
  CHECK((state IN ('succeeded','failed'))=(finished_at IS NOT NULL)),
  UNIQUE(owner_id,node_id,request_key)
);
CREATE INDEX remote_history ON remote_captures(node_id,created_at DESC);
CREATE UNIQUE INDEX remote_busy_device ON remote_captures(node_id) WHERE finished_at IS NULL;
CREATE UNIQUE INDEX remote_busy_repo ON remote_captures(native_id) WHERE finished_at IS NULL;

-- Do not admit a local alias of an in-flight or uncertain remote repository.
CREATE TRIGGER remote_hold_insert BEFORE INSERT ON repositories
WHEN EXISTS (SELECT 1 FROM remote_captures WHERE finished_at IS NULL AND native_id=lower(NEW.native_id))
BEGIN SELECT RAISE(ABORT,'remote repository busy'); END;
CREATE TRIGGER remote_hold_update BEFORE UPDATE OF native_id,detached_at ON repositories
WHEN EXISTS (SELECT 1 FROM remote_captures WHERE finished_at IS NULL AND native_id=lower(NEW.native_id))
BEGIN SELECT RAISE(ABORT,'remote repository busy'); END;
