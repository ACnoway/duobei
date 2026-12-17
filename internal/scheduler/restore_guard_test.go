package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func restoreFixture(t *testing.T) (*Runner, string) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.SQL.Exec(`
		INSERT INTO users(id,login,password_hash) VALUES('u','admin','hash');
		INSERT INTO endpoints(id,owner_id,kind,config_json) VALUES('e','u','local','{}');
		INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) VALUES('r','e','repo','local:repo','managed');
		INSERT INTO batches(id,captured_at,complete,provenance) VALUES('b',1,1,'captured');
		INSERT INTO replicas(id,batch_id,repo_id,format,locator,state) VALUES('p','b','r','restic','12345678','verified');
	`); err != nil {
		t.Fatal(err)
	}
	v := vault.New(db, filepath.Join(root, "key"))
	if err := v.InitAuto(ctx); err != nil {
		t.Fatal(err)
	}
	cred, err := v.CreateCredential(ctx, "u", "test", "restic_password", []byte("password"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`UPDATE repositories SET secret_ref=? WHERE id='r'`, cred.ID); err != nil {
		t.Fatal(err)
	}
	cfg := agent.Config{AllowedRestores: []string{root}, WorkDir: filepath.Join(root, "work")}
	return NewRunner(db, v, &engine.ResticEngine{Binary: filepath.Join(root, "missing-restic")}, cfg), root
}

func TestRestoreGuardSerializesMaintenanceAndFinishesAfterCancellation(t *testing.T) {
	r, root := restoreFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	read := RestoreRead{OwnerID: "u", RepoID: "r", ReplicaID: "p", Format: "restic", Locator: "12345678"}
	id, err := r.BeginRestoreRead(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	claim := func() error {
		return r.db.WithTx(t.Context(), func(tx *sql.Tx) error {
			return store.AcquireMaintenanceTx(t.Context(), tx, "r", "maintenance")
		})
	}
	if err := claim(); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("maintenance while restoring: %v", err)
	}
	if err := r.FinishRestoreRead(id, false, 12); err != nil {
		t.Fatal(err)
	}
	if err := claim(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.BeginRestoreRead(t.Context(), read); !errors.Is(err, ErrRestoreBusy) {
		t.Fatalf("read during maintenance: %v", err)
	}
	if _, err := r.StartRestoreJob(t.Context(), "u", RestoreRequest{ReplicaID: "p", TargetDir: filepath.Join(root, "target")}, ""); !errors.Is(err, ErrRestoreBusy) {
		t.Fatalf("restore during maintenance: %v", err)
	}
	var count int
	if err := r.db.SQL.QueryRow(`SELECT count(*) FROM jobs`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rejected restore left %d jobs: %v", count, err)
	}
}

func TestRestoreGuardCommitsJobAndReadTogether(t *testing.T) {
	r, root := restoreFixture(t)
	ctx := t.Context()
	req := RestoreRequest{RepoID: "r", SnapshotID: "12345678", TargetDir: filepath.Join(root, "target")}
	job, err := r.StartRestoreJob(ctx, "u", req, "")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var jobState, readState, batchID, replicaID string
		var finished sql.NullInt64
		err := r.db.SQL.QueryRow(`
			SELECT j.state, r.state, r.batch_id, r.replica_id, r.finished_at
			FROM jobs j JOIN restore_jobs r ON r.id=j.id WHERE j.id=?
		`, job.ID).Scan(&jobState, &readState, &batchID, &replicaID, &finished)
		if err != nil || jobState != readState || replicaID != "p" || batchID != "b" {
			t.Fatalf("inconsistent restore: job=%s read=%s replica=%s batch=%s err=%v", jobState, readState, replicaID, batchID, err)
		}
		if jobState == "failed" && finished.Valid {
			break // Missing restic binary must not strand a read guard.
		}
		if time.Now().After(deadline) {
			t.Fatalf("restore did not finalize: %s", jobState)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRestoreGuardTerminalErrorRollsBackBothRows(t *testing.T) {
	r, _ := restoreFixture(t)
	if _, err := r.db.SQL.Exec(`
		INSERT INTO jobs(id,kind,state,created_at,updated_at) VALUES('j','restore','running',1,1);
		INSERT INTO restore_jobs(id,repo_id,format,target_dir,state,created_at) VALUES('j','r','restic','target','running',1);
		CREATE TRIGGER fail_restore BEFORE UPDATE ON restore_jobs BEGIN SELECT RAISE(ABORT,'write failed'); END;
	`); err != nil {
		t.Fatal(err)
	}
	if err := r.finishRestore("j", true, 0, &store.Job{}); err == nil {
		t.Fatal("terminal write failure ignored")
	}
	var n int
	if err := r.db.SQL.QueryRow(`SELECT count(*) FROM jobs j JOIN restore_jobs r ON j.id=r.id WHERE j.state='running' AND r.state='running'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("failed terminal write released protection or reported success: n=%d err=%v", n, err)
	}
}
