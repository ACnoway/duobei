-- Destructive maintenance runs outside the transaction that authorizes it.
-- Keep its claim until the owner explicitly releases it; age is not proof of exit.
CREATE TABLE maintenance_holds (
  repo_id TEXT PRIMARY KEY NOT NULL REFERENCES repositories(id),
  holder_id TEXT NOT NULL CHECK(length(trim(holder_id)) > 0),
  created_at INTEGER NOT NULL
);

-- Only known terminal states stop protecting a repository. New/unknown states
-- must default to active, even if a buggy caller populated finished_at.
CREATE INDEX restore_jobs_by_repo ON restore_jobs(repo_id, state);
CREATE VIEW active_restore_repos AS
  SELECT repo_id FROM restore_jobs
  WHERE state NOT IN ('succeeded', 'failed', 'canceled', 'cancelled');

CREATE TRIGGER maintenance_claim BEFORE INSERT ON maintenance_holds
WHEN EXISTS (SELECT 1 FROM maintenance_holds WHERE repo_id=NEW.repo_id)
  OR EXISTS (SELECT 1 FROM repo_holds WHERE repo_id=NEW.repo_id)
  OR EXISTS (SELECT 1 FROM active_restore_repos WHERE repo_id=NEW.repo_id)
BEGIN
  SELECT RAISE(ABORT, 'repository hold conflict');
END;

CREATE TRIGGER maintenance_claim_immutable BEFORE UPDATE ON maintenance_holds
BEGIN
  SELECT RAISE(ABORT, 'repository hold conflict');
END;

-- A restore is a reader. Existing R/W arbitration between ordinary attempts
-- stays in the scheduler, but neither R nor W can enter during maintenance.
CREATE TRIGGER repo_hold_claim BEFORE INSERT ON repo_holds
WHEN EXISTS (SELECT 1 FROM maintenance_holds WHERE repo_id=NEW.repo_id)
  OR (NEW.mode='W' AND EXISTS (SELECT 1 FROM active_restore_repos WHERE repo_id=NEW.repo_id))
BEGIN
  SELECT RAISE(ABORT, 'repository hold conflict');
END;

CREATE TRIGGER repo_hold_change BEFORE UPDATE OF repo_id, mode ON repo_holds
WHEN EXISTS (SELECT 1 FROM maintenance_holds WHERE repo_id=NEW.repo_id)
  OR (NEW.mode='W' AND EXISTS (SELECT 1 FROM active_restore_repos WHERE repo_id=NEW.repo_id))
BEGIN
  SELECT RAISE(ABORT, 'repository hold conflict');
END;

CREATE TRIGGER restore_claim BEFORE INSERT ON restore_jobs
WHEN NEW.state NOT IN ('succeeded', 'failed', 'canceled', 'cancelled') AND (
  EXISTS (SELECT 1 FROM maintenance_holds WHERE repo_id=NEW.repo_id)
  OR EXISTS (SELECT 1 FROM repo_holds WHERE repo_id=NEW.repo_id AND mode='W')
)
BEGIN
  SELECT RAISE(ABORT, 'repository hold conflict');
END;

CREATE TRIGGER restore_change BEFORE UPDATE OF repo_id, state ON restore_jobs
WHEN NEW.state NOT IN ('succeeded', 'failed', 'canceled', 'cancelled') AND (
  EXISTS (SELECT 1 FROM maintenance_holds WHERE repo_id=NEW.repo_id)
  OR EXISTS (SELECT 1 FROM repo_holds WHERE repo_id=NEW.repo_id AND mode='W')
)
BEGIN
  SELECT RAISE(ABORT, 'repository hold conflict');
END;
