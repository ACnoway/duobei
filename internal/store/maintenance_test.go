package store_test

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/ACnoway/duobei/internal/store"
)

func maintenanceStore(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.SQL.Exec(`
		INSERT INTO users(id,login,password_hash) VALUES('u','admin','h');
		INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json) VALUES('n','u','local',X'01','{}');
		INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('e','u','node_local','n','{}');
		INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) VALUES
			('r','e','/r','local:/r','managed'), ('s','e','/s','local:/s','managed');
		INSERT INTO flows(id,owner_id,name) VALUES('f','u','F');
		INSERT INTO flow_versions(flow_id,rev,digest,created_at,author_id) VALUES('f',1,'d',0,'u');
		INSERT INTO flow_steps VALUES('f',1,'s','capture','n',NULL,'r','{}');
		INSERT INTO flow_runs VALUES('run','f',1,'k','running',0,NULL);
		INSERT INTO step_runs VALUES('sr','run','f',1,'s','running',0,NULL);
		INSERT INTO attempts VALUES('a','sr',1,'n',1,100,0,'running',NULL);
	`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestMaintenanceExclusion(t *testing.T) {
	ctx := t.Context()
	db := maintenanceStore(t)
	acquire := func(holder string) error {
		return db.WithTx(ctx, func(tx *sql.Tx) error {
			return store.AcquireMaintenanceTx(ctx, tx, "r", holder)
		})
	}
	if err := acquire("owner"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseMaintenance(ctx, db, "r", "other"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("wrong owner release: %v", err)
	}
	for _, holder := range []string{"owner", "other"} {
		if err := acquire(holder); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("second maintenance claim: %v", err)
		}
	}
	if _, err := db.SQL.Exec(`
		INSERT INTO repo_holds VALUES('s','a','R');
		INSERT INTO restore_jobs(id,repo_id,format,target_dir,state,created_at) VALUES
			('done','r','restic','/done','succeeded',0), ('other','s','restic','/other','running',0);
	`); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO repo_holds VALUES('r','a','R')`,
		`INSERT INTO repo_holds VALUES('r','a','W')`,
		`UPDATE repo_holds SET repo_id='r' WHERE repo_id='s'`,
		`INSERT INTO restore_jobs(id,repo_id,format,target_dir,state,created_at) VALUES('j','r','restic','/t','queued',0)`,
		`UPDATE restore_jobs SET state='running' WHERE id='done'`,
		`UPDATE restore_jobs SET repo_id='r' WHERE id='other'`,
		`INSERT OR REPLACE INTO maintenance_holds VALUES('r','other',0)`,
		`UPDATE maintenance_holds SET holder_id='other'`,
	} {
		if _, err := db.SQL.Exec(stmt); !store.IsRepoHoldConflict(fmt.Errorf("exec: %w", err)) {
			t.Fatalf("expected hold conflict from %s: %v", stmt, err)
		}
	}
	if err := store.ReleaseMaintenance(ctx, db, "r", "owner"); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"R", "W"} {
		if _, err := db.SQL.Exec(`INSERT INTO repo_holds VALUES('r','a',?)`, mode); err != nil {
			t.Fatal(err)
		}
		if err := acquire("other"); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("maintenance during %s: %v", mode, err)
		}
		if _, err := db.SQL.Exec(`DELETE FROM repo_holds WHERE repo_id='r'`); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRestoreExclusion(t *testing.T) {
	ctx := t.Context()
	db := maintenanceStore(t)
	if _, err := db.SQL.Exec(`
		INSERT INTO restore_jobs(id,repo_id,format,target_dir,state,created_at) VALUES('j','r','restic','/t','queued',0);
		INSERT INTO repo_holds VALUES('r','a','R');
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`UPDATE repo_holds SET mode='W'`); !store.IsRepoHoldConflict(err) {
		t.Fatalf("upgrade reader during restore: %v", err)
	}
	if _, err := db.SQL.Exec(`DELETE FROM repo_holds`); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"queued", "running", "unknown", "cancel_pending"} {
		if _, err := db.SQL.Exec(`UPDATE restore_jobs SET state=?`, state); err != nil {
			t.Fatal(err)
		}
		err := db.WithTx(ctx, func(tx *sql.Tx) error {
			return store.AcquireMaintenanceTx(ctx, tx, "r", "owner")
		})
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("maintenance during %s: %v", state, err)
		}
		err = db.WithTx(ctx, func(tx *sql.Tx) error {
			return store.AcquireRepoHoldsTx(ctx, tx, "a", map[string]string{"r": "W"})
		})
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("write during %s: %v", state, err)
		}
	}
	if _, err := db.SQL.Exec(`UPDATE restore_jobs SET state='failed'; INSERT INTO repo_holds VALUES('r','a','W');`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`UPDATE restore_jobs SET state='running'`); !store.IsRepoHoldConflict(err) {
		t.Fatalf("restore during write: %v", err)
	}
}

func TestMaintenanceRollbackAndStorageError(t *testing.T) {
	ctx := t.Context()
	db := maintenanceStore(t)
	stop := errors.New("abort plan")
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := store.AcquireMaintenanceTx(ctx, tx, "r", "one"); err != nil {
			return err
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		return store.AcquireMaintenanceTx(ctx, tx, "r", "two")
	}); err != nil {
		t.Fatalf("rollback leaked claim: %v", err)
	}
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		return store.AcquireMaintenanceTx(ctx, tx, "missing", "one")
	})
	if err == nil || store.IsRepoHoldConflict(err) {
		t.Fatalf("foreign key error hidden: %v", err)
	}
}
